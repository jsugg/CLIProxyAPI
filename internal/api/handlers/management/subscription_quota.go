package management

import (
	"context"
	"crypto/subtle"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func copilotAuthorizationMatchesRefreshToken(a *coreauth.Auth, authHeader string) bool {
	if a == nil || a.Provider != "copilot" {
		return false
	}
	refreshToken, _ := a.Metadata["refresh_token"].(string)
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return false
	}
	provided, ok := strings.CutPrefix(strings.TrimSpace(authHeader), "Bearer ")
	if !ok {
		return false
	}
	provided = strings.TrimSpace(provided)
	return len(provided) == len(refreshToken) && subtle.ConstantTimeCompare([]byte(provided), []byte(refreshToken)) == 1
}

func trustedSubscriptionUsageHeaders(a *coreauth.Auth, headers map[string]string) bool {
	if a == nil {
		return false
	}
	bearers := 0
	account := ""
	accountHeaders := 0
	for name, value := range headers {
		switch strings.ToLower(name) {
		case "authorization":
			if a.Provider == "copilot" {
				if !copilotAuthorizationMatchesRefreshToken(a, value) {
					return false
				}
			} else if value != "Bearer $TOKEN$" {
				return false
			}
			bearers++
		case "chatgpt-account-id":
			accountHeaders++
			account = value
		case "accept", "content-type", "user-agent", "anthropic-beta":
		default:
			return false
		}
	}
	if bearers != 1 {
		return false
	}
	if a.Provider == "codex" {
		expected := helps.SubscriptionQuotaAccountID(a)
		return expected != "" && accountHeaders == 1 && account == expected
	}
	return account == ""
}

func trustedSubscriptionUsageRequest(provider, method, target string) bool {
	if method != http.MethodGet {
		return false
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return false
	}
	if provider == "claude" {
		if u.Host != "api.anthropic.com" || u.Path != "/api/oauth/usage" {
			return false
		}
		q, errQuery := url.ParseQuery(u.RawQuery)
		if errQuery != nil {
			return false
		}
		for key, values := range q {
			if key != "cedar_ember" && key != "skip_spend" || len(values) != 1 || values[0] != "1" {
				return false
			}
		}
		return true
	}
	if provider == "copilot" {
		return u.Host == "api.github.com" && u.Path == "/copilot_internal/user" && u.RawQuery == ""
	}
	return provider == "codex" && u.Host == "chatgpt.com" && u.Path == "/backend-api/wham/usage" && u.RawQuery == ""
}

// readSubscriptionUsage returns the hub's shared usage reading for a Claude,
// Codex or Copilot credential. On a 401 from an OAuth access token it renews the
// credential once and retries with the renewed snapshot.
func (h *Handler) readSubscriptionUsage(ctx context.Context, a *coreauth.Auth, refresh bool) (coreauth.SubscriptionReading, error) {
	return h.authManager.ReadSubscriptionUsage(ctx, a, coreauth.SubscriptionReadOptions{Refresh: refresh}, func(ctx context.Context, a *coreauth.Auth) (*coreauth.Auth, []byte, error) {
		body, errFetch := helps.FetchSubscriptionQuota(ctx, h.cfg, a)
		var upstream *helps.SubscriptionQuotaError
		if !errors.As(errFetch, &upstream) || upstream.Status != http.StatusUnauthorized || !coreauth.CanRefreshSubscriptionQuotaAuth(a) {
			return a, body, errFetch
		}
		refreshed, errRefresh := h.authManager.RefreshSubscriptionQuotaAuth(ctx, a)
		if errors.Is(errRefresh, coreauth.ErrStaleSubscriptionObservation) {
			return a, nil, errRefresh
		}
		if errRefresh != nil || refreshed == nil {
			return a, nil, errFetch
		}
		if coreauth.SubscriptionQuotaTokenRotated(a, refreshed) {
			body, errFetch = helps.FetchSubscriptionQuota(ctx, h.cfg, refreshed)
			return refreshed, body, errFetch
		}
		// A partial refresh (e.g. SIWC-only rotation) can commit a new
		// CredentialVersion without rotating the outer access token. Carry
		// the committed snapshot forward so downstream freshness checks do
		// not report a false 409 credential_changed.
		return refreshed, nil, errFetch
	})
}

// sharedUsageRequest reports whether an api-call asks for the usage reading the
// hub already shares for this credential.
func (h *Handler) sharedUsageRequest(a *coreauth.Auth, method, target string, headers map[string]string) bool {
	return a != nil && !h.authManager.HomeEnabled() && !a.Disabled && a.Status != coreauth.StatusDisabled && !a.RequiresSignIn &&
		a.Attributes["api_key"] == "" && a.Attributes["base_url"] == "" &&
		trustedSubscriptionUsageRequest(a.Provider, method, target) && trustedSubscriptionUsageHeaders(a, headers)
}

// respondSharedUsage answers a usage api-call from the shared reading. Callers
// record the body as current, so a stale reading is reported as the failure it is.
func (h *Handler) respondSharedUsage(c *gin.Context, a *coreauth.Auth) {
	reading, err := h.readSubscriptionUsage(c.Request.Context(), a, false)
	status, retryAt := reading.UpstreamStatus, reading.RetryAt
	var failed *coreauth.SubscriptionReadError
	switch {
	case errors.Is(err, coreauth.ErrStaleSubscriptionObservation):
		c.JSON(http.StatusConflict, gin.H{"error": "credential_changed"})
		return
	case errors.As(err, &failed):
		status, retryAt = failed.UpstreamStatus, failed.RetryAt
	case err == nil && !reading.Stale:
		c.JSON(http.StatusOK, apiCallResponse{
			StatusCode: http.StatusOK,
			Header:     map[string][]string{"Content-Type": {"application/json"}, "Date": {reading.ObservedAt.Format(http.TimeFormat)}},
			Body:       string(reading.Body),
		})
		return
	}
	if status == 0 {
		c.JSON(http.StatusBadGateway, gin.H{"error": "request failed"})
		return
	}
	wait := max(1, int(math.Ceil(time.Until(retryAt).Seconds())))
	c.JSON(http.StatusOK, apiCallResponse{
		StatusCode: status,
		Header:     map[string][]string{"Content-Type": {"application/json"}, "Retry-After": {strconv.Itoa(wait)}},
		Body:       `{"error":{"type":"quota_read_failed","message":"The provider did not return usage. The hub will retry after the Retry-After delay."}}`,
	})
}

// subscriptionResetClaim recognizes a management request that spends a usage
// reset for this credential, and the grant it spends when the request names one.
func subscriptionResetClaim(a *coreauth.Auth, method, target, body string) (grantID string, ok bool) {
	if a == nil || method != http.MethodPost {
		return "", false
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" {
		return "", false
	}
	switch a.Provider {
	case "claude":
		org, found := strings.CutPrefix(u.Path, "/api/organizations/")
		org, isClaim := strings.CutSuffix(org, "/reset_rate_limits")
		if u.Host != "api.anthropic.com" || !found || !isClaim || org == "" || strings.Contains(org, "/") {
			return "", false
		}
		var claim struct {
			GrantID string `json:"grant_id"`
		}
		_ = json.Unmarshal([]byte(body), &claim)
		return claim.GrantID, true
	case "codex":
		return "", u.Host == "chatgpt.com" && u.Path == "/backend-api/wham/rate-limit-reset-credits/consume"
	}
	return "", false
}

// subscriptionResetConfirmed reports whether the provider says usage was reset.
func subscriptionResetConfirmed(provider string, status int, body []byte) bool {
	if status < 200 || status >= 300 {
		return false
	}
	var answer struct {
		Result string `json:"result"`
		Code   string `json:"code"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return false
	}
	if provider == "codex" {
		return answer.Code == "reset" || answer.Code == "already_redeemed"
	}
	return answer.Result == "reset"
}

// RefreshSubscriptionQuota checks provider usage without spending a reset. A
// remaining exhausted window or an unrelated error retains its routing block.
func (h *Handler) RefreshSubscriptionQuota(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	var req struct {
		AuthIndex string `json:"auth_index"`
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.AuthIndex) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "auth_index is required"})
		return
	}
	if h.authManager.HomeEnabled() {
		// A confirmed provider reset must not be reported as failed merely
		// because Home, rather than this process, owns routing cooldowns.
		c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": strings.TrimSpace(req.AuthIndex), "recovered": false, "managed_by": "home"})
		return
	}
	a := h.authByIndex(strings.TrimSpace(req.AuthIndex))
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth not found"})
		return
	}
	if a.Disabled || a.RequiresSignIn || a.Attributes["api_key"] != "" || a.Attributes["base_url"] != "" || (a.Provider != "claude" && a.Provider != "codex" && a.Provider != "copilot") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "subscription quota unavailable for this credential"})
		return
	}
	// Callers use this route after a reset, possibly one claimed outside the hub,
	// so a reading from before this request cannot answer it.
	claimed := h.authManager.SubscriptionResetClaimedSince(a.ID, time.Now().Add(-10*time.Minute))
	h.authManager.DropSubscriptionReading(a.ID)
	reading, errRead := h.readSubscriptionUsage(c.Request.Context(), a, true)
	if errRead != nil {
		current, exists := h.authManager.GetByID(a.ID)
		if errors.Is(errRead, coreauth.ErrStaleSubscriptionObservation) || !exists || !coreauth.SameSubscriptionGrant(current, a) || current.Disabled || current.Status == coreauth.StatusDisabled {
			c.JSON(http.StatusConflict, gin.H{"error": "credential_changed"})
			return
		}
		if claimed && !current.RequiresSignIn && !coreauth.SubscriptionQuotaNeedsRefresh(current, time.Now()) {
			// The confirmed claim already released the seat; only the numbers are late.
			c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": a.EnsureIndex(), "recovered": true})
			return
		}
		c.JSON(http.StatusBadGateway, quotaReadFailure("provider quota could not be refreshed", errRead))
		return
	}
	if reading.SaveError != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "quota recovery could not be saved"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": a.EnsureIndex(), "recovered": reading.Recovered})
}

// quotaReadFailure adds why a read failed and when the hub will try again.
func quotaReadFailure(message string, err error) gin.H {
	detail := gin.H{"error": message, "retry_at": nil}
	var failed *coreauth.SubscriptionReadError
	if errors.As(err, &failed) {
		if failed.UpstreamStatus != 0 {
			detail["upstream_status"] = failed.UpstreamStatus
		}
		detail["retry_at"] = failed.RetryAt.UTC().Format(time.RFC3339)
	}
	return detail
}
