package management

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const googleDailyQuotaHost = "https://daily-cloudcode-pa.googleapis.com"

var googleQuotaHosts = [...]string{googleDailyQuotaHost, "https://daily-cloudcode-pa.sandbox.googleapis.com", "https://cloudcode-pa.googleapis.com"}

var googleQuotaBucketFields = scalarFields("bucketId bucket_id displayName display_name window resetTime reset_time remainingFraction remaining_fraction description")
var googleQuotaGroupFields = quotaFields{"displayName": nil, "display_name": nil, "description": nil, "buckets": googleQuotaBucketFields}
var googleQuotaSummaryFields = quotaFields{"groups": googleQuotaGroupFields}
var googleTierFields = scalarFields("id name")
var googleSubscriptionFields = quotaFields{"paidTier": googleTierFields, "currentTier": googleTierFields, "paid_tier": googleTierFields, "current_tier": googleTierFields}

type googleVerificationError struct{ url string }

func (*googleVerificationError) Error() string { return "verification_required" }

// SubscriptionReadFinal keeps a verification demand visible instead of hiding it
// behind an older reading.
func (*googleVerificationError) SubscriptionReadFinal() bool { return true }

func googleVerification(raw map[string]any) *googleVerificationError {
	detail, _ := raw["error"].(map[string]any)
	details, _ := detail["details"].([]any)
	for _, item := range details {
		info, _ := item.(map[string]any)
		if info["reason"] != "VALIDATION_REQUIRED" {
			continue
		}
		meta, _ := info["metadata"].(map[string]any)
		return &googleVerificationError{url: googleValidationURL(meta)}
	}
	return nil
}

func googleValidationURL(metadata map[string]any) string {
	for _, key := range []string{"validation_url", "validationUrl"} {
		raw, _ := metadata[key].(string)
		u, err := url.Parse(raw)
		if err == nil && u.Scheme == "https" && u.Host == "accounts.google.com" && u.User == nil && u.Path != "" && u.Fragment == "" {
			return raw
		}
	}
	return ""
}

func sameGoogleQuotaGrant(a, b *coreauth.Auth) bool {
	return a != nil && b != nil && a.Provider == b.Provider && a.RegistrationEpoch == b.RegistrationEpoch &&
		googleProjectID(a) == googleProjectID(b) && strings.EqualFold(authEmail(a), authEmail(b)) &&
		stringValue(a.Metadata, "refresh_token") == stringValue(b.Metadata, "refresh_token")
}

func googleProjectID(a *coreauth.Auth) string {
	if project := authProjectID(a); project != "" {
		return project
	}
	if id := strings.TrimSpace(stringValue(a.Metadata, "projectId")); id != "" {
		return id
	}
	for _, key := range []string{"projectId", "gemini_virtual_project"} {
		if id := strings.TrimSpace(a.Attributes[key]); id != "" {
			return id
		}
	}
	for _, key := range []string{"installed", "web"} {
		nested, _ := a.Metadata[key].(map[string]any)
		for _, idKey := range []string{"project_id", "projectId"} {
			if id, _ := nested[idKey].(string); strings.TrimSpace(id) != "" {
				return strings.TrimSpace(id)
			}
		}
	}
	return ""
}

func googleQuotaPost(ctx context.Context, client *http.Client, endpoint, token, userAgent string, body []byte) (map[string]any, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", userAgent)
	res, err := client.Do(req)
	if err != nil {
		return nil, time.Time{}, errors.New("quota read failed")
	}
	defer func() { _ = res.Body.Close() }()
	const maxBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil, time.Time{}, errors.New("quota response unreadable")
	}
	var raw map[string]any
	parseErr := json.Unmarshal(data, &raw)
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if res.StatusCode == 403 {
			if required := googleVerification(raw); required != nil {
				return nil, time.Time{}, required
			}
		}
		return nil, time.Time{}, &helps.SubscriptionQuotaError{Status: res.StatusCode}
	}
	if parseErr != nil || raw == nil {
		return nil, time.Time{}, errors.New("invalid Google quota response")
	}
	date, _ := http.ParseTime(res.Header.Get("Date"))
	return raw, date, nil
}

// fetchGoogleQuota renews an expiring token, then reads and projects the quota.
func (h *Handler) fetchGoogleQuota(ctx context.Context, a *coreauth.Auth) (*coreauth.Auth, []byte, error) {
	if antigravityTokenNeedsRefresh(a.Metadata) {
		refreshed, errRefresh := h.authManager.ForceRefreshAuth(ctx, a.ID)
		if errRefresh != nil {
			return a, nil, errRefresh
		}
		if !sameGoogleQuotaGrant(refreshed, a) || refreshed.Disabled || refreshed.Status == coreauth.StatusDisabled || refreshed.RequiresSignIn {
			return a, nil, coreauth.ErrStaleSubscriptionObservation
		}
		a = refreshed
	}
	quota, err := h.observeGoogleQuota(ctx, a)
	if current, ok := h.authManager.GetByID(a.ID); !ok || !coreauth.SubscriptionObservationMatchesCredential(current, a) {
		return a, nil, coreauth.ErrStaleSubscriptionObservation
	}
	if err != nil {
		return a, nil, err
	}
	body, err := json.Marshal(quota)
	return a, body, err
}

func (h *Handler) observeGoogleQuota(ctx context.Context, a *coreauth.Auth) (map[string]any, error) {
	project := googleProjectID(a)
	token := strings.TrimSpace(tokenValueFromMetadata(a.Metadata))
	if project == "" || token == "" {
		return nil, errors.New("quota credentials unavailable")
	}
	body, err := json.Marshal(map[string]string{"project": project})
	if err != nil {
		return nil, err
	}
	client := helps.NewProxyAwareHTTPClient(ctx, h.cfg, a, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ua := misc.AntigravityRequestUserAgent(stringValue(a.Metadata, "user_agent"))
	inspect := func(host, method string, body []byte) (map[string]any, time.Time, error) {
		return googleQuotaPost(ctx, client, host+"/v1internal:"+method, token, ua, body)
	}
	sub, _, _ := inspect(googleDailyQuotaHost, "loadCodeAssist", []byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`))
	summaries := make([]map[string]any, 0, len(googleQuotaHosts))
	result := map[string]any{"subscription": googleSubscriptionFields.project(sub)}
	var firstErr error
	var validation *googleVerificationError
	var serverTime time.Time
	var hasUsableSummary bool
	for _, host := range googleQuotaHosts {
		raw, observed, probeErr := inspect(host, "retrieveUserQuotaSummary", body)
		if probeErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if firstErr == nil {
				firstErr = probeErr
			}
			var v *googleVerificationError
			if errors.As(probeErr, &v) && (validation == nil || validation.url == "") {
				validation = v
			}
			continue
		}
		summary := googleQuotaSummaryFields.project(raw)
		summaries = append(summaries, summary)
		hasBuckets, hasGemini := googleQuotaCoverage(summary)
		if hasBuckets && !hasUsableSummary {
			hasUsableSummary = true
			serverTime = observed
		}
		if hasGemini {
			break
		}
	}
	if !hasUsableSummary && validation != nil {
		if validation.url == "" {
			tiers, _ := sub["ineligibleTiers"].([]any)
			for _, item := range tiers {
				tier, _ := item.(map[string]any)
				if link := googleValidationURL(tier); link != "" {
					validation.url = link
					break
				}
			}
		}
		return nil, validation
	}
	if len(summaries) == 0 {
		return nil, firstErr
	}
	result["summaries"] = summaries
	if !serverTime.IsZero() {
		result["server_time"] = serverTime.UTC().Format(time.RFC3339)
	}
	return result, nil
}

func googleQuotaCoverage(summary map[string]any) (hasBuckets bool, hasGemini bool) {
	groups, _ := summary["groups"].([]map[string]any)
	for _, g := range groups {
		buckets, _ := g["buckets"].([]map[string]any)
		for _, b := range buckets {
			fraction := b["remainingFraction"]
			if fraction == nil {
				fraction = b["remaining_fraction"]
			}
			if !validGoogleQuotaFraction(fraction) {
				continue
			}
			hasBuckets = true
			id, _ := b["bucketId"].(string)
			if id == "" {
				id, _ = b["bucket_id"].(string)
			}
			if strings.HasPrefix(strings.ToLower(id), "gemini-") {
				return true, true
			}
		}
	}
	return hasBuckets, false
}

func validGoogleQuotaFraction(value any) bool {
	switch v := value.(type) {
	case float64:
		return true
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "%")), 64)
		return err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
	default:
		return false
	}
}
