package management

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"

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

// fetchSubscriptionQuotaWithRefresh reads provider subscription usage and, on a
// 401 from an OAuth access token (Claude or Codex), rotates the credential once
// and retries the usage GET with the refreshed snapshot.
func (h *Handler) fetchSubscriptionQuotaWithRefresh(ctx context.Context, a *coreauth.Auth, includeSpend bool) (*coreauth.Auth, []byte, error) {
	fetch := helps.FetchSubscriptionQuota
	if includeSpend {
		fetch = helps.FetchSubscriptionUsage
	}
	body, errFetch := fetch(ctx, h.cfg, a)
	var upstream *helps.SubscriptionQuotaError
	if errors.As(errFetch, &upstream) && upstream.Status == http.StatusUnauthorized &&
		h.authManager != nil && coreauth.CanRefreshSubscriptionQuotaAuth(a) {
		refreshed, errRefresh := h.authManager.RefreshSubscriptionQuotaAuth(ctx, a)
		if errors.Is(errRefresh, coreauth.ErrStaleSubscriptionObservation) {
			return a, nil, errRefresh
		}
		if errRefresh == nil && refreshed != nil {
			if coreauth.SubscriptionQuotaTokenRotated(a, refreshed) {
				bodyRetry, errRetry := fetch(ctx, h.cfg, refreshed)
				return refreshed, bodyRetry, errRetry
			}
			// A partial refresh (e.g. SIWC-only rotation) can commit a new
			// CredentialVersion without rotating the outer access token. Carry
			// the committed snapshot forward so downstream freshness checks do
			// not report a false 409 credential_changed.
			return refreshed, nil, errFetch
		}
	}
	return a, body, errFetch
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
	a, body, errFetch := h.fetchSubscriptionQuotaWithRefresh(c.Request.Context(), a, false)
	if errFetch != nil {
		current, exists := h.authManager.GetByID(a.ID)
		if errors.Is(errFetch, coreauth.ErrStaleSubscriptionObservation) || !exists || !coreauth.SubscriptionObservationMatchesCredential(current, a) || current.Disabled || current.Status == coreauth.StatusDisabled {
			c.JSON(http.StatusConflict, gin.H{"error": "credential_changed"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "provider quota could not be refreshed"})
		return
	}
	recovered, errReconcile := h.authManager.ReconcileCredentialQuotaObservation(c.Request.Context(), a, body)
	if errReconcile != nil {
		if errors.Is(errReconcile, coreauth.ErrStaleSubscriptionObservation) {
			c.JSON(http.StatusConflict, gin.H{"error": "credential_changed"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "quota recovery could not be saved"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": a.EnsureIndex(), "recovered": recovered})
}
