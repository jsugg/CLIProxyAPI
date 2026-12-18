package management

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ObserveSubscriptionQuota reads provider quota for one credential. Credentials and
// raw provider payloads stay on the hub, including on error and redirect paths.
func (h *Handler) ObserveSubscriptionQuota(c *gin.Context) {
	var request struct {
		AuthIndex string `json:"auth_index"`
	}
	c.Header("Cache-Control", "no-store")
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "auth_manager_unavailable"})
		return
	}
	if c.ShouldBindJSON(&request) != nil || strings.TrimSpace(request.AuthIndex) == "" {
		c.JSON(400, gin.H{"error": "auth_index_required"})
		return
	}
	if h.authManager.HomeEnabled() {
		c.JSON(http.StatusConflict, gin.H{"error": "quota_managed_by_home", "managed_by": "home"})
		return
	}
	a := h.authByIndex(strings.TrimSpace(request.AuthIndex))
	if a == nil {
		c.JSON(404, gin.H{"error": "credential_not_found"})
		return
	}
	if a.Disabled || a.Status == coreauth.StatusDisabled || a.RequiresSignIn || a.Attributes["api_key"] != "" || a.Attributes["base_url"] != "" {
		c.JSON(400, gin.H{"error": "credential_unavailable"})
		return
	}
	ctx := c.Request.Context()
	var quota any
	var err error
	switch a.Provider {
	case "antigravity":
		if antigravityTokenNeedsRefresh(a.Metadata) {
			refreshed, refreshErr := h.authManager.ForceRefreshAuth(ctx, a.ID)
			if refreshErr != nil {
				c.JSON(502, gin.H{"error": "quota_read_failed"})
				return
			}
			if !sameGoogleQuotaGrant(refreshed, a) || refreshed.Disabled || refreshed.Status == coreauth.StatusDisabled || refreshed.RequiresSignIn {
				c.JSON(409, gin.H{"error": "credential_changed"})
				return
			}
			a = refreshed
		}
		quota, err = h.observeGoogleQuota(ctx, a)
	case "claude", "codex", "copilot":
		var body []byte
		a, body, err = h.fetchSubscriptionQuotaWithRefresh(ctx, a, true)
		if err == nil {
			quota, err = displaySubscriptionUsage(a.Provider, body)
		}
		if err == nil {
			_, err = h.authManager.ReconcileCredentialQuotaObservation(ctx, a, body)
		}
	default:
		c.JSON(400, gin.H{"error": "quota_unsupported"})
		return
	}
	current, exists := h.authManager.GetByID(a.ID)
	if errors.Is(err, coreauth.ErrStaleSubscriptionObservation) || !exists || (a.Provider == "antigravity" && !sameGoogleQuotaGrant(a, current)) || !coreauth.SubscriptionObservationMatchesCredential(current, a) || current.Disabled || current.Status == coreauth.StatusDisabled || (err == nil && current.RequiresSignIn) {
		c.JSON(409, gin.H{"error": "credential_changed"})
		return
	}
	if err != nil {
		var confirmation *googleVerificationError
		if errors.As(err, &confirmation) {
			detail := gin.H{"error": "verification_required"}
			if confirmation.url != "" {
				detail["validation_url"] = confirmation.url
			}
			c.JSON(http.StatusForbidden, detail)
			return
		}
		detail := gin.H{"error": "quota_read_failed"}
		var upstream *helps.SubscriptionQuotaError
		if errors.As(err, &upstream) {
			detail["upstream_status"] = upstream.Status
		}
		c.JSON(http.StatusBadGateway, detail)
		return
	}
	c.JSON(http.StatusOK, gin.H{"provider": a.Provider, "auth_index": a.EnsureIndex(), "observed_at": time.Now().UTC(), "quota": quota})
}

type quotaFields map[string]quotaFields

func scalarFields(names string) quotaFields {
	fields := quotaFields{}
	for _, name := range strings.Fields(names) {
		fields[name] = nil
	}
	return fields
}

// Project objects and lists of objects through the same allowlist. A scalar
// field never admits a nested object or array.
func (fields quotaFields) project(value any) map[string]any {
	source, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]any)
	for name, sub := range fields {
		v, present := source[name]
		if !present {
			continue
		}
		if v == nil {
			out[name] = nil
			continue
		}
		if sub == nil {
			switch v.(type) {
			case string, bool, float64:
				out[name] = v
			}
			continue
		}
		switch typed := v.(type) {
		case map[string]any:
			out[name] = sub.project(typed)
		case []any:
			items := make([]map[string]any, 0, len(typed))
			for _, item := range typed {
				if selected := sub.project(item); selected != nil {
					items = append(items, selected)
				}
			}
			out[name] = items
		}
	}
	return out
}

var usageFields = map[string]quotaFields{
	"copilot": copilotUsageFields(),
	"codex":   codexUsageFields(),
	"claude":  claudeUsageFields(),
}

func copilotUsageFields() quotaFields {
	bucket := scalarFields("unlimited overage_permitted has_quota percent_remaining quota_remaining remaining entitlement credits_used")
	fields := scalarFields("login copilot_plan chat_enabled quota_reset_date quota_reset_date_utc")
	fields["quota_snapshots"] = quotaFields{"premium_interactions": bucket, "chat": bucket, "completions": bucket}
	return fields
}

func codexUsageFields() quotaFields {
	window := scalarFields("used_percent usedPercent limit_window_seconds limitWindowSeconds reset_after_seconds resetAfterSeconds reset_at resetAt")
	rate := scalarFields("allowed limit_reached limitReached")
	for _, key := range strings.Fields("primary_window primaryWindow secondary_window secondaryWindow") {
		rate[key] = window
	}
	extra := scalarFields("limit_name limitName metered_feature meteredFeature")
	extra["rate_limit"] = rate
	extra["rateLimit"] = rate
	fields := scalarFields("plan_type planType")
	fields["credits"] = scalarFields("has_credits unlimited balance")
	for _, key := range strings.Fields("rate_limit rateLimit code_review_rate_limit codeReviewRateLimit") {
		fields[key] = rate
	}
	for _, key := range strings.Fields("additional_rate_limits additionalRateLimits") {
		fields[key] = extra
	}
	for _, key := range strings.Fields("rate_limit_reset_credits rateLimitResetCredits") {
		fields[key] = scalarFields("available_count availableCount applicable_available_count applicableAvailableCount")
	}
	return fields
}

var claudeWindowFields = scalarFields("utilization resets_at limit_dollars remaining_dollars used_dollars")

func claudeUsageFields() quotaFields {
	fields := quotaFields{}
	for _, name := range strings.Fields("five_hour seven_day seven_day_oauth_apps seven_day_opus seven_day_sonnet seven_day_cowork iguana_necktie") {
		fields[name] = claudeWindowFields
	}
	limit := scalarFields("kind group percent resets_at is_active")
	limit["scope"] = quotaFields{"model": scalarFields("id display_name")}
	fields["limits"] = limit
	fields["extra_usage"] = scalarFields("is_enabled monthly_limit used_credits utilization currency disabled_reason user_disabled spend_limit_reached")
	return fields
}

func displaySubscriptionUsage(provider string, body []byte) (map[string]any, error) {
	var raw map[string]any
	if json.Unmarshal(body, &raw) != nil || raw == nil {
		return nil, errors.New("invalid subscription observation")
	}
	observation := usageFields[provider].project(raw)
	if provider == "claude" {
		for name, val := range raw {
			window, ok := val.(map[string]any)
			if !ok || !validDollarWindowName(name) {
				continue
			}
			_, limit := window["limit_dollars"].(float64)
			_, used := window["used_dollars"].(float64)
			_, remaining := window["remaining_dollars"].(float64)
			if limit && used && remaining {
				observation[name] = claudeWindowFields.project(window)
			}
		}
	}
	return observation, nil
}

func validDollarWindowName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, ch := range name {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}
