package management

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// ObserveSubscriptionQuota returns provider quota for one credential. Credentials
// and raw provider payloads stay on the hub, including on error and redirect paths.
func (h *Handler) ObserveSubscriptionQuota(c *gin.Context) {
	var request struct {
		AuthIndex string `json:"auth_index"`
		Refresh   bool   `json:"refresh"`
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
	if a.Disabled || a.Status == coreauth.StatusDisabled || a.Attributes["api_key"] != "" || a.Attributes["base_url"] != "" {
		c.JSON(400, gin.H{"error": "credential_unavailable"})
		return
	}
	if a.SignInExpired(time.Now()) {
		respondSignInRequired(c, a)
		return
	}
	ctx := c.Request.Context()
	var reading coreauth.SubscriptionReading
	var err error
	switch a.Provider {
	case "antigravity":
		reading, err = h.authManager.ReadSubscriptionUsage(ctx, a, coreauth.SubscriptionReadOptions{Refresh: request.Refresh}, h.fetchGoogleQuota)
	case "claude", "codex", "copilot":
		reading, err = h.readSubscriptionUsage(ctx, a, request.Refresh)
	default:
		c.JSON(400, gin.H{"error": "quota_unsupported"})
		return
	}
	used := a
	if err == nil {
		used = reading.Auth
	}
	current, exists := h.authManager.GetByID(a.ID)
	if errors.Is(err, coreauth.ErrStaleSubscriptionObservation) || !exists || !coreauth.SameSubscriptionGrant(current, used) || (a.Provider == "antigravity" && !sameGoogleQuotaGrant(used, current)) || current.Disabled || current.Status == coreauth.StatusDisabled {
		c.JSON(409, gin.H{"error": "credential_changed"})
		return
	}
	if current.RequiresSignIn && (err != nil || current.SignInExpired(time.Now())) {
		respondSignInRequired(c, current)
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
		c.JSON(http.StatusBadGateway, quotaReadFailure("quota_read_failed", err))
		return
	}
	response, errDisplay := displaySubscriptionReading(a.Provider, reading)
	if errDisplay != nil {
		c.JSON(http.StatusBadGateway, quotaReadFailure("quota_read_failed", errDisplay))
		return
	}
	if reading.SaveError != nil {
		log.Warn("subscription quota reconciliation could not be saved")
	}
	response["auth_index"] = a.EnsureIndex()
	c.JSON(http.StatusOK, response)
}

func respondSignInRequired(c *gin.Context, a *coreauth.Auth) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "sign_in_required", "sign_in_required_since": a.SignInRequiredSince().UTC().Format(time.RFC3339)})
}

func displaySubscriptionReading(provider string, reading coreauth.SubscriptionReading) (gin.H, error) {
	response := gin.H{"provider": provider, "observed_at": reading.ObservedAt, "stale": reading.Stale}
	if reading.Stale {
		response["upstream_status"] = reading.UpstreamStatus
		response["retry_at"] = reading.RetryAt.UTC().Format(time.RFC3339)
	}
	if provider == "antigravity" {
		// fetchGoogleQuota already projected the provider payload.
		response["quota"] = json.RawMessage(reading.Body)
		return response, nil
	}
	quota, err := displaySubscriptionUsage(provider, reading.Body)
	if err != nil {
		return nil, err
	}
	response["quota"] = quota
	if provider == "claude" {
		var grants struct {
			Block json.RawMessage `json:"cedar_ember"`
		}
		if err = json.Unmarshal(reading.Body, &grants); err != nil {
			return nil, err
		}
		response["reset_grants"] = nil
		if len(grants.Block) > 0 {
			response["reset_grants"] = grants.Block
		}
	}
	return response, nil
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
