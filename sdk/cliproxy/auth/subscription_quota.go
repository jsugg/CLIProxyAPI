package auth

import (
	"context"
	"errors"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const (
	subscriptionQuotaMaxResetDelay        = 45 * 24 * time.Hour
	copilotSubscriptionQuotaFallbackDelay = 30 * time.Minute
	// subscriptionResetSettleDelay ignores exhausted usage readings right after a
	// claimed reset, in case the provider still reports the window it cleared.
	// A real rejection during that time still cools the seat.
	subscriptionResetSettleDelay = 2 * time.Minute
)

type copilotQuotaVerdict int

const (
	copilotQuotaUnknown copilotQuotaVerdict = iota
	copilotQuotaAvailable
	copilotQuotaExhausted
)

type copilotQuotaSnapshotBody struct {
	Unlimited        bool     `json:"unlimited"`
	OveragePermitted bool     `json:"overage_permitted"`
	HasQuota         *bool    `json:"has_quota"`
	PercentRemaining *float64 `json:"percent_remaining"`
	QuotaRemaining   *float64 `json:"quota_remaining"`
	Remaining        *float64 `json:"remaining"`
	Entitlement      *float64 `json:"entitlement"`
}

func copilotSnapshotExhausted(s *copilotQuotaSnapshotBody) bool {
	if s == nil || s.Unlimited || s.OveragePermitted {
		return false
	}
	if s.HasQuota != nil && !*s.HasQuota {
		return true
	}
	if validSubscriptionPercent(s.PercentRemaining) && *s.PercentRemaining <= 0 {
		if (s.QuotaRemaining != nil && !math.IsNaN(*s.QuotaRemaining) && !math.IsInf(*s.QuotaRemaining, 0) && *s.QuotaRemaining > 0) ||
			(s.Remaining != nil && !math.IsNaN(*s.Remaining) && !math.IsInf(*s.Remaining, 0) && *s.Remaining > 0) {
			return false
		}
		return true
	}
	return false
}

func copilotSnapshotAvailable(s *copilotQuotaSnapshotBody) bool {
	if s == nil {
		return false
	}
	if s.Unlimited || s.OveragePermitted {
		return true
	}
	if s.HasQuota != nil && !*s.HasQuota {
		return false
	}
	if validSubscriptionPercent(s.PercentRemaining) && *s.PercentRemaining > 0 {
		if s.Entitlement != nil && !math.IsNaN(*s.Entitlement) && !math.IsInf(*s.Entitlement, 0) && *s.Entitlement > 0 {
			quotaRemZero := s.QuotaRemaining != nil && !math.IsNaN(*s.QuotaRemaining) && !math.IsInf(*s.QuotaRemaining, 0) && *s.QuotaRemaining <= 0
			remZero := s.Remaining == nil || (!math.IsNaN(*s.Remaining) && !math.IsInf(*s.Remaining, 0) && *s.Remaining <= 0)
			if quotaRemZero && remZero {
				return false
			}
		}
		return true
	}
	return false
}

func parseCopilotResetAt(resetUTC, resetDate string) time.Time {
	for _, raw := range []string{resetUTC, resetDate} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC()
		}
		if len(raw) == len("2006-01-02") {
			if t, err := time.Parse("2006-01-02", raw); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}

type copilotUsage struct {
	ChatEnabled       *bool  `json:"chat_enabled"`
	QuotaResetDateUTC string `json:"quota_reset_date_utc"`
	QuotaResetDate    string `json:"quota_reset_date"`
	QuotaSnapshots    struct {
		PremiumInteractions *copilotQuotaSnapshotBody `json:"premium_interactions"`
		Chat                *copilotQuotaSnapshotBody `json:"chat"`
	} `json:"quota_snapshots"`
}

func (payload *copilotUsage) quotaStatus() (copilotQuotaVerdict, time.Time) {
	premium := payload.QuotaSnapshots.PremiumInteractions
	chat := payload.QuotaSnapshots.Chat
	if premium == nil {
		return copilotQuotaUnknown, time.Time{}
	}
	resetAt := parseCopilotResetAt(payload.QuotaResetDateUTC, payload.QuotaResetDate)
	if copilotSnapshotExhausted(premium) || copilotSnapshotExhausted(chat) {
		return copilotQuotaExhausted, resetAt
	}
	if copilotSnapshotAvailable(premium) {
		return copilotQuotaAvailable, resetAt
	}
	return copilotQuotaUnknown, time.Time{}
}

// CopilotChatDisabled reports an explicit denial by GitHub, independently of metered quota.
func (a *Auth) CopilotChatDisabled() bool {
	if a == nil || a.Provider != "copilot" {
		return false
	}
	disabled, _ := a.Metadata["copilot_chat_disabled"].(bool)
	return disabled
}

type subscriptionUsageWindow struct {
	Utilization      *float64 `json:"utilization"`
	ResetsAt         string   `json:"resets_at"`
	LimitDollars     *float64 `json:"limit_dollars"`
	UsedDollars      *float64 `json:"used_dollars"`
	RemainingDollars *float64 `json:"remaining_dollars"`
}

type subscriptionAvailability struct {
	shared bool
	models map[string]bool
	claude bool
	// extraResets are deadlines of exhausted limits that name no model. They
	// cannot vouch for a cooldown that ends when they do.
	extraResets []time.Time
}

// coversDeadline reports whether shared capacity explains a cooldown ending at
// next, rather than an unmapped extra limit that is still exhausted.
func (a subscriptionAvailability) coversDeadline(next time.Time) bool {
	return !slices.ContainsFunc(a.extraResets, func(reset time.Time) bool {
		return next.Sub(reset).Abs() <= time.Minute
	})
}

func validSubscriptionPercent(n *float64) bool {
	return n != nil && !math.IsNaN(*n) && !math.IsInf(*n, 0) && *n >= 0 && *n <= 100
}

func subscriptionAvailabilityFromBody(provider string, body []byte, now time.Time) subscriptionAvailability {
	result := subscriptionAvailability{models: map[string]bool{}}
	if provider == "claude" {
		result.claude = true
		var payload struct {
			FiveHour json.RawMessage          `json:"five_hour"`
			SevenDay *subscriptionUsageWindow `json:"seven_day"`
			Opus     *subscriptionUsageWindow `json:"seven_day_opus"`
			Sonnet   *subscriptionUsageWindow `json:"seven_day_sonnet"`
			Fable    *subscriptionUsageWindow `json:"iguana_necktie"`
			Limits   []struct {
				Kind    string   `json:"kind"`
				Percent *float64 `json:"percent"`
				Active  bool     `json:"is_active"`
				Scope   struct {
					Model struct {
						Name string `json:"display_name"`
					} `json:"model"`
				} `json:"scope"`
			} `json:"limits"`
		}
		if json.Unmarshal(body, &payload) != nil || len(payload.FiveHour) == 0 || payload.SevenDay == nil {
			return result
		}
		healthy := func(w *subscriptionUsageWindow) bool {
			if w == nil || !validSubscriptionPercent(w.Utilization) || *w.Utilization >= 100 {
				return false
			}
			if *w.Utilization == 0 && w.ResetsAt == "" {
				return true
			}
			reset, err := time.Parse(time.RFC3339Nano, w.ResetsAt)
			return err == nil && reset.After(now)
		}
		if !healthy(payload.SevenDay) {
			return result
		}
		if string(payload.FiveHour) != "null" {
			var w subscriptionUsageWindow
			if json.Unmarshal(payload.FiveHour, &w) != nil || !healthy(&w) {
				return result
			}
		}
		result.shared = true
		for name, w := range map[string]*subscriptionUsageWindow{"opus": payload.Opus, "sonnet": payload.Sonnet, "fable": payload.Fable} {
			if name == "fable" && w != nil && (w.LimitDollars != nil || w.UsedDollars != nil || w.RemainingDollars != nil) {
				continue
			}
			if w != nil {
				result.models[name] = healthy(w)
			}
		}
		for _, limit := range payload.Limits {
			if !validSubscriptionPercent(limit.Percent) {
				result.shared = false
				return result
			}
			if limit.Kind == "weekly_all" && *limit.Percent >= 100 {
				result.shared = false
			}
			if limit.Kind == "weekly_scoped" {
				name := strings.ToLower(strings.TrimSpace(limit.Scope.Model.Name))
				if strings.HasPrefix(name, "fable ") {
					name = "fable"
				}
				if name == "fable" || name == "opus" || name == "sonnet" {
					prior, known := result.models[name]
					result.models[name] = (!known || prior) && *limit.Percent < 100
				} else if limit.Active && *limit.Percent >= 100 {
					result.shared = false
				}
			} else if limit.Kind != "weekly_all" && limit.Active && *limit.Percent >= 100 {
				result.shared = false
			}
		}
		return result
	}
	if provider == "codex" {
		type window struct {
			Used  *float64 `json:"used_percent"`
			Reset int64    `json:"reset_at"`
		}
		type rate struct {
			Allowed   *bool   `json:"allowed"`
			Reached   *bool   `json:"limit_reached"`
			Primary   *window `json:"primary_window"`
			Secondary *window `json:"secondary_window"`
		}
		var payload struct {
			Rate       *rate `json:"rate_limit"`
			Additional []struct {
				Rate *rate `json:"rate_limit"`
			} `json:"additional_rate_limits"`
		}
		if json.Unmarshal(body, &payload) != nil {
			return result
		}
		healthy := func(r *rate) bool {
			if r == nil || r.Allowed == nil || !*r.Allowed || r.Reached == nil || *r.Reached || r.Primary == nil && r.Secondary == nil {
				return false
			}
			for _, w := range []*window{r.Primary, r.Secondary} {
				if w != nil && (!validSubscriptionPercent(w.Used) || *w.Used >= 100 || !time.Unix(w.Reset, 0).After(now)) {
					return false
				}
			}
			return true
		}
		result.shared = healthy(payload.Rate)
		// Unknown resource-to-model mappings cannot prove that a model recovered.
		for _, extra := range payload.Additional {
			if healthy(extra.Rate) {
				continue
			}
			known := false
			if extra.Rate != nil {
				for _, w := range []*window{extra.Rate.Primary, extra.Rate.Secondary} {
					if w != nil && w.Used != nil && *w.Used >= 100 && time.Unix(w.Reset, 0).After(now) {
						result.extraResets = append(result.extraResets, time.Unix(w.Reset, 0))
						known = true
					}
				}
			}
			if !known {
				result.shared = false
			}
		}
	}

	return result
}

// subscriptionExhaustion holds the reset deadlines of limits a provider reports
// as fully used. A limit without a credible deadline is left out: the seat stays
// routable until the provider rejects a request.
type subscriptionExhaustion struct {
	shared time.Time
	models map[string]time.Time
}

func subscriptionModelFamily(name string) string {
	name = strings.ToLower(name)
	for _, family := range []string{"fable", "opus", "sonnet"} {
		if strings.Contains(name, family) {
			return family
		}
	}
	return ""
}

func subscriptionExhaustionFromBody(provider string, body []byte, now time.Time) subscriptionExhaustion {
	result := subscriptionExhaustion{models: map[string]time.Time{}}
	credible := func(reset time.Time) bool {
		return reset.After(now) && reset.Sub(now) <= subscriptionQuotaMaxResetDelay
	}
	full := func(percent *float64) bool {
		return percent != nil && !math.IsNaN(*percent) && !math.IsInf(*percent, 0) && *percent >= 100
	}
	switch provider {
	case "claude":
		var payload struct {
			FiveHour *subscriptionUsageWindow `json:"five_hour"`
			SevenDay *subscriptionUsageWindow `json:"seven_day"`
			Opus     *subscriptionUsageWindow `json:"seven_day_opus"`
			Sonnet   *subscriptionUsageWindow `json:"seven_day_sonnet"`
			Fable    *subscriptionUsageWindow `json:"iguana_necktie"`
			Limits   []struct {
				Kind     string   `json:"kind"`
				Percent  *float64 `json:"percent"`
				ResetsAt string   `json:"resets_at"`
				Scope    struct {
					Model struct {
						Name string `json:"display_name"`
					} `json:"model"`
				} `json:"scope"`
			} `json:"limits"`
			Extra struct {
				Enabled bool `json:"is_enabled"`
				Spent   bool `json:"spend_limit_reached"`
			} `json:"extra_usage"`
		}
		// Paid extra usage keeps serving requests past every included limit.
		if json.Unmarshal(body, &payload) != nil || payload.Extra.Enabled && !payload.Extra.Spent {
			return result
		}
		add := func(family string, percent *float64, resetsAt string) {
			reset, err := time.Parse(time.RFC3339Nano, resetsAt)
			if err != nil || !full(percent) || !credible(reset) {
				return
			}
			if family == "" {
				if reset.After(result.shared) {
					result.shared = reset
				}
			} else if reset.After(result.models[family]) {
				result.models[family] = reset
			}
		}
		for family, w := range map[string]*subscriptionUsageWindow{"opus": payload.Opus, "sonnet": payload.Sonnet, "fable": payload.Fable} {
			// Dollar windows are credit balances, not limits.
			if w != nil && w.LimitDollars == nil && w.UsedDollars == nil && w.RemainingDollars == nil {
				add(family, w.Utilization, w.ResetsAt)
			}
		}
		for _, w := range []*subscriptionUsageWindow{payload.FiveHour, payload.SevenDay} {
			if w != nil {
				add("", w.Utilization, w.ResetsAt)
			}
		}
		for _, limit := range payload.Limits {
			switch limit.Kind {
			case "weekly_all":
				add("", limit.Percent, limit.ResetsAt)
			case "weekly_scoped":
				if family := subscriptionModelFamily(limit.Scope.Model.Name); family != "" {
					add(family, limit.Percent, limit.ResetsAt)
				}
			}
		}
	case "codex":
		type window struct {
			Used  *float64 `json:"used_percent"`
			Reset int64    `json:"reset_at"`
		}
		var payload struct {
			Rate struct {
				Allowed   *bool   `json:"allowed"`
				Reached   bool    `json:"limit_reached"`
				Primary   *window `json:"primary_window"`
				Secondary *window `json:"secondary_window"`
			} `json:"rate_limit"`
		}
		// Credits can keep a plan at its limit usable, so the verdict comes first.
		if json.Unmarshal(body, &payload) != nil || payload.Rate.Allowed == nil || *payload.Rate.Allowed || !payload.Rate.Reached {
			return result
		}
		for _, w := range []*window{payload.Rate.Primary, payload.Rate.Secondary} {
			if w != nil && full(w.Used) {
				if reset := time.Unix(w.Reset, 0); credible(reset) && reset.After(result.shared) {
					result.shared = reset
				}
			}
		}
	}
	return result
}

func (a subscriptionAvailability) allows(model string) bool {
	if !a.shared {
		return false
	}
	model = strings.ToLower(model)
	for family, allowed := range a.models {
		if strings.Contains(model, family) {
			return allowed
		}
	}
	return true
}

func (a subscriptionAvailability) allowsModelQuota(model string, q QuotaState) bool {
	if !a.allows(model) || !a.coversDeadline(q.NextRecoverAt) {
		return false
	}
	if !a.claude {
		return true
	}
	for _, family := range []string{"fable", "opus", "sonnet"} {
		if !strings.Contains(strings.ToLower(model), family) {
			continue
		}
		if allowed, known := a.models[family]; known {
			return allowed
		}
		// Shared subscription rejections can be cleared from shared usage. A
		// model-only rejection requires that model's own returned observation.
		for key, value := range q.cooldownSignals {
			if (strings.EqualFold(key, "Anthropic-Ratelimit-Unified-5h-Status") || strings.EqualFold(key, "Anthropic-Ratelimit-Unified-7d-Status")) && value == "rejected" {
				return true
			}
		}
		return false
	}
	return true
}

func subscriptionQuotaFailure(q QuotaState, err *Error) bool {
	if !q.Exceeded || q.Reason != "quota" && q.Reason != "credential_quota" || err != nil && (!isQuotaCooldownResultError(err) || isForceCooldownError(err)) {
		return false
	}
	if err != nil {
		text := strings.ToLower(err.Message)
		for _, s := range []string{"per minute", "concurrent", "capacity"} {
			if strings.Contains(text, s) {
				return false
			}
		}
	}
	return true
}

func subscriptionQuotaToken(a *Auth) string {
	if a == nil {
		return ""
	}
	if a.Provider == "copilot" {
		return authMetadataString(a, "refresh_token")
	}
	return authMetadataString(a, "access_token")
}

// subscriptionQuotaEligible excludes disabled credentials, API keys, forced
// cooldowns, and failures a usage read cannot repair.
func subscriptionQuotaEligible(a *Auth, now time.Time) bool {
	if a == nil || a.Disabled || a.Status == StatusDisabled || a.SignInExpired(now) || hasUnauthorizedAuthFailure(a) || (a.Provider != "claude" && a.Provider != "codex" && a.Provider != "copilot") || subscriptionQuotaToken(a) == "" || strings.TrimSpace(a.Attributes["api_key"]) != "" {
		return false
	}
	return !a.credQuotaForceUntil.After(now) && !effectiveAuthForceUntil(a).After(now) && a.Attributes["base_url"] == ""
}

// ChatGPT subscription usage does not describe the separate SIWC grant.
func subscriptionUsageCoversGrant(a *Auth) bool {
	if a.Provider != "codex" {
		return true
	}
	useSIWC, _ := parseBoolAny(a.Metadata["use_siwc"])
	return !useSIWC
}

// SubscriptionQuotaNeedsRefresh reports whether a usage read could release a
// cooldown. Healthy credentials incur no recurring background requests.
func SubscriptionQuotaNeedsRefresh(a *Auth, now time.Time) bool {
	if !subscriptionQuotaEligible(a, now) {
		return false
	}
	if a.CopilotChatDisabled() {
		return true
	}
	return subscriptionUsageCoversGrant(a) && subscriptionQuotaCooled(a, now)
}

func subscriptionQuotaCooled(a *Auth, now time.Time) bool {
	if subscriptionCredentialFailure(a) && isAuthActiveCooldown(a, now) {
		return true
	}
	for _, s := range a.ModelStates {
		if s != nil && subscriptionQuotaFailure(s.Quota, s.LastError) && isModelStateActiveCooldown(s, now) {
			return true
		}
	}
	return false
}

// SubscriptionQuotaNeedsInitialProbe reports whether an OAuth subscription should
// be probed once after startup or credential replacement, so an exhausted seat is
// cooled before it is offered inference traffic.
func SubscriptionQuotaNeedsInitialProbe(a *Auth, now time.Time) bool {
	return subscriptionQuotaEligible(a, now) && subscriptionUsageCoversGrant(a) && !QuotaCooldownDisabledForAuth(a) &&
		!(a.Quota.Exceeded && a.Quota.Reason == "credential_quota" && a.Quota.NextRecoverAt.After(now))
}

func subscriptionCredentialFailure(a *Auth) bool {
	// Model results also replace LastError; the credential quota owns its own layer.
	if a.Quota.Reason == "credential_quota" {
		return subscriptionQuotaFailure(a.Quota, nil)
	}
	return subscriptionQuotaFailure(a.Quota, a.LastError)
}

func sameSubscriptionQuotaCooldown(a, b QuotaState) bool {
	return a.Exceeded == b.Exceeded && a.Reason == b.Reason && a.NextRecoverAt.Equal(b.NextRecoverAt) && a.BackoffLevel == b.BackoffLevel && maps.Equal(a.cooldownSignals, b.cooldownSignals)
}

func subscriptionCooldownSnapshotCurrent(a, base *Auth) bool {
	if a.subscriptionQuotaRevision != base.subscriptionQuotaRevision || !sameSubscriptionQuotaCooldown(a.Quota, base.Quota) || !a.credentialRetryAfter.Equal(base.credentialRetryAfter) {
		return false
	}
	for model, state := range a.ModelStates {
		before := base.ModelStates[model]
		if state == nil || !state.Quota.Exceeded {
			continue
		}
		if before == nil || !sameSubscriptionQuotaCooldown(state.Quota, before.Quota) || !state.UpdatedAt.Equal(before.UpdatedAt) {
			return false
		}
	}
	return true
}

type expectedCodexAccountIDContextKey struct{}

// WithExpectedCodexAccountID binds a refresh context to a specific Codex account
// scope so executors reject and avoid persisting tokens for a different account.
func WithExpectedCodexAccountID(ctx context.Context, accountID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedCodexAccountIDContextKey{}, strings.TrimSpace(accountID))
}

// ExpectedCodexAccountIDFromContext returns the bound Codex account scope, if any.
func ExpectedCodexAccountIDFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	accountID, ok := ctx.Value(expectedCodexAccountIDContextKey{}).(string)
	return accountID, ok
}

// CodexEffectiveAccountID resolves the ChatGPT account identifier using the same
// precedence as subscription usage reads: account_id, chatgpt_account_id, then
// the chatgpt_account_id claim in id_token.
func CodexEffectiveAccountID(a *Auth) string {
	if a == nil {
		return ""
	}
	for _, key := range []string{"account_id", "chatgpt_account_id"} {
		if value := authMetadataString(a, key); value != "" {
			return value
		}
	}
	if idToken := authMetadataString(a, "id_token"); idToken != "" {
		if claims, err := codex.ParseJWTToken(idToken); err == nil {
			return strings.TrimSpace(claims.CodexAuthInfo.ChatgptAccountID)
		}
	}
	return ""
}

func sameCodexAccountScope(a, base *Auth) bool {
	if a == nil || base == nil {
		return false
	}
	if a.Provider != "codex" && base.Provider != "codex" {
		return true
	}
	return CodexEffectiveAccountID(a) == CodexEffectiveAccountID(base)
}

// SubscriptionObservationMatchesCredential checks that a provider read still refers to the same grant.
func SubscriptionObservationMatchesCredential(a, base *Auth) bool {
	if a == nil || base == nil || a.ID != base.ID || a.Provider != base.Provider || a.RegistrationEpoch != base.RegistrationEpoch {
		return false
	}
	if a.Provider == "copilot" {
		// Copilot quota reads use refresh_token (GitHub OAuth grant); rotating the
		// short-lived inference access_token must not invalidate an in-flight probe.
		cur := authMetadataString(a, "refresh_token")
		return cur != "" && cur == authMetadataString(base, "refresh_token")
	}
	if a.Provider == "codex" && !sameCodexAccountScope(a, base) {
		return false
	}
	return a.CredentialVersion == base.CredentialVersion && !CredentialsChanged(a, base)
}

// CanRefreshSubscriptionQuotaAuth reports whether a subscription usage 401 on this
// credential can be retried after rotating its OAuth access token. Copilot usage
// reads authenticate with the GitHub refresh_token directly and are excluded.
func CanRefreshSubscriptionQuotaAuth(a *Auth) bool {
	if a == nil || (a.Provider != "claude" && a.Provider != "codex") || a.Disabled || a.Status == StatusDisabled || a.RequiresSignIn || hasUnauthorizedAuthFailure(a) {
		return false
	}
	if strings.TrimSpace(a.Attributes["api_key"]) != "" || strings.TrimSpace(a.Attributes["base_url"]) != "" {
		return false
	}
	return authMetadataString(a, "access_token") != "" && authRefreshToken(a) != ""
}

// SubscriptionQuotaTokenRotated reports whether a refresh rotated the OAuth
// access token for the same credential registration and account scope.
func SubscriptionQuotaTokenRotated(before, after *Auth) bool {
	if before == nil || after == nil || after.ID != before.ID || after.Provider != before.Provider || after.RegistrationEpoch != before.RegistrationEpoch {
		return false
	}
	if after.Disabled || after.Status == StatusDisabled || after.RequiresSignIn || hasUnauthorizedAuthFailure(after) {
		return false
	}
	if after.Provider == "codex" && !sameCodexAccountScope(after, before) {
		return false
	}
	oldToken := authMetadataString(before, "access_token")
	newToken := authMetadataString(after, "access_token")
	return newToken != "" && newToken != oldToken
}

// RefreshSubscriptionQuotaAuth refreshes a Claude or Codex OAuth credential whose
// access token was rejected with 401 by a subscription usage read. It fences on
// registration epoch, credential version, live eligibility, and effective account
// scope under the refresh lock and mutation gate so a replaced or disabled
// credential is never rotated, and honors transient refresh-failure backoff.
func (m *Manager) RefreshSubscriptionQuotaAuth(ctx context.Context, base *Auth) (*Auth, error) {
	if m == nil || base == nil || m.HomeEnabled() || !CanRefreshSubscriptionQuotaAuth(base) {
		return nil, errors.New("subscription quota refresh unavailable")
	}
	failedToken := authMetadataString(base, "access_token")
	refreshed, errRefresh := m.refreshAuthForRequestWithOptions(
		ctx,
		base.ID,
		failedToken,
		base.RegistrationEpoch,
		base.CredentialVersion,
		refreshRequestOptions{subscriptionQuotaBase: base},
	)
	if errRefresh != nil {
		if errors.Is(errRefresh, errVerifyCredentialRemoved) || errors.Is(errRefresh, errVerifyCredentialSuperseded) {
			return nil, ErrStaleSubscriptionObservation
		}
		return nil, errRefresh
	}
	if refreshed == nil {
		return nil, ErrStaleSubscriptionObservation
	}
	if refreshed.RegistrationEpoch != base.RegistrationEpoch ||
		(refreshed.Provider == "codex" && !sameCodexAccountScope(refreshed, base)) {
		return nil, ErrStaleSubscriptionObservation
	}
	return refreshed, nil
}

// ErrStaleSubscriptionObservation means the grant or routing state changed during the read.
var ErrStaleSubscriptionObservation = errors.New("stale subscription observation")

// ReconcileSubscriptionQuota consumes only a provider usage GET performed by the
// host. The pre-request snapshot fences delayed responses and replacement accounts.
// It never redeems a reset, renews credentials, or marks inference as verified.
func (m *Manager) ReconcileSubscriptionQuota(ctx context.Context, base *Auth, body []byte) (bool, error) {
	recovered, err := m.ReconcileCredentialQuotaObservation(ctx, base, body)
	if errors.Is(err, ErrStaleSubscriptionObservation) {
		return false, nil
	}
	return recovered, err
}

// ReconcileCredentialQuotaObservation rejects obsolete reads so a management caller
// can discard their display data as well as their routing effects.
func (m *Manager) ReconcileCredentialQuotaObservation(ctx context.Context, base *Auth, body []byte) (bool, error) {
	if m == nil || base == nil || m.HomeEnabled() {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := time.Now()
	var available subscriptionAvailability
	var chatEnabled *bool
	var exhausted subscriptionExhaustion
	if base.Provider == "copilot" {
		var usage copilotUsage
		if json.Unmarshal(body, &usage) != nil {
			return false, nil
		}
		chatEnabled = usage.ChatEnabled
		verdict, reset := usage.quotaStatus()
		available.shared = verdict == copilotQuotaAvailable
		if verdict == copilotQuotaExhausted {
			exhausted.shared = now.Add(copilotSubscriptionQuotaFallbackDelay)
			if reset.After(now) && reset.Sub(now) <= subscriptionQuotaMaxResetDelay {
				exhausted.shared = reset
			}
		}
	} else {
		available = subscriptionAvailabilityFromBody(base.Provider, body, now)
		exhausted = subscriptionExhaustionFromBody(base.Provider, body, now)
	}
	var registered []string
	if len(exhausted.models) > 0 {
		registered = modelsForRegisteredAuth(base.ID)
	}
	release := m.lockAuthMutation(base.ID)
	defer release()
	m.mu.Lock()
	a := m.auths[base.ID]
	if a == nil || m.HomeEnabled() || a.Disabled || a.Status == StatusDisabled || a.SignInExpired(now) || !SubscriptionObservationMatchesCredential(a, base) || !subscriptionCooldownSnapshotCurrent(a, base) {
		m.mu.Unlock()
		return false, ErrStaleSubscriptionObservation
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return false, err
	}
	entitlementChanged := chatEnabled != nil && a.CopilotChatDisabled() == *chatEnabled
	if entitlementChanged {
		if *chatEnabled {
			delete(a.Metadata, "copilot_chat_disabled")
		} else {
			a.Metadata["copilot_chat_disabled"] = true
		}
		a.subscriptionQuotaRevision++
	}
	recovered := available.shared && SubscriptionQuotaNeedsRefresh(a, now) && recoverSubscriptionQuotaLocked(a, available, now)
	cooled := false
	if subscriptionQuotaEligible(a, now) && subscriptionUsageCoversGrant(a) && !m.cooldownDisabledForAuth(a) && now.Sub(a.subscriptionResetAt) >= subscriptionResetSettleDelay {
		cooled = applySubscriptionExhaustionLocked(a, exhausted, registered, now, m.currentExecutionSeq())
	}
	if !cooled && !recovered && !entitlementChanged {
		m.mu.Unlock()
		return false, nil
	}
	return recovered, m.publishSubscriptionQuotaLocked(ctx, a, now, release)
}

// publishSubscriptionQuotaLocked saves and publishes a changed cooldown. It is
// called with m.mu and the credential's mutation gate held and releases both.
func (m *Manager) publishSubscriptionQuotaLocked(ctx context.Context, a *Auth, now time.Time, release func()) error {
	a.Generation++
	a.UpdatedAt = now
	snapshot := a.Clone()
	err := m.persistLocked(ctx, a)
	m.mu.Unlock()
	release()
	models, epoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(snapshot.ID)
	projections := make([]registry.ClientModelProjection, 0, len(models))
	for _, model := range models {
		if model != nil {
			projections = append(projections, m.clientModelProjectionForAuth(snapshot, model.ID, now))
		}
	}
	registry.GetGlobalRegistry().ApplyClientModelProjections(snapshot.ID, epoch, snapshot.Generation, projections)
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	m.persistCooldownStates(context.Background())
	return err
}

func recoverSubscriptionQuotaLocked(a *Auth, available subscriptionAvailability, now time.Time) bool {
	changed := false
	if available.coversDeadline(a.Quota.NextRecoverAt) && subscriptionCredentialFailure(a) && (a.Quota.Reason == "credential_quota" || len(a.ModelStates) == 0) {
		applyCooldownFields(&a.Quota, QuotaState{})
		a.credQuotaForceUntil = time.Time{}
		a.Unavailable = false
		a.NextRetryAfter = time.Time{}
		for model, s := range a.ModelStates {
			if s == nil || s.Status == StatusDisabled || !(s.credentialQuotaPropagated || s.Quota.Reason == "credential_quota") {
				continue
			}
			if shadow := s.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
				*s = *shadow.cloneShallow()
			} else if available.allows(model) {
				resetModelState(s, now)
			} else {
				s.credentialQuotaPropagated = false
				s.credentialQuotaShadow = nil
				s.Quota.Reason = "quota"
			}
		}
		changed = true
	}
	for model, s := range a.ModelStates {
		if s != nil && s.Status != StatusDisabled && !s.credentialQuotaPropagated && subscriptionQuotaFailure(s.Quota, s.LastError) && !effectiveModelForceUntil(s).After(now) && available.allowsModelQuota(model, s.Quota) {
			resetModelState(s, now)
			changed = true
		}
	}
	if !changed {
		return false
	}
	updateAggregatedAvailability(a, now)
	if !hasModelError(a, now) && !effectiveAuthForceUntil(a).After(now) && !a.credentialRetryAfter.After(now) {
		a.Status = StatusActive
		a.StatusMessage = ""
		a.LastError = nil
	}
	return true
}

// applySubscriptionExhaustionLocked cools what a usage reading reports as fully
// used until the provider's own reset. It only extends cooldowns, and keeps a
// model-scoped limit off the seat's other models.
func applySubscriptionExhaustionLocked(a *Auth, exhausted subscriptionExhaustion, registered []string, now time.Time, cooldownSeq uint64) bool {
	changed := false
	if len(exhausted.models) > 0 {
		models := registered
		for model := range a.ModelStates {
			models = append(models, model)
		}
		for _, model := range models {
			reset := exhausted.models[subscriptionModelFamily(model)].UTC().Round(0)
			if !reset.After(now) {
				continue
			}
			state := ensureModelState(a, model)
			if state == nil || state.Status == StatusDisabled || state.credentialQuotaPropagated ||
				isModelStateActiveCooldown(state, now) && !state.NextRetryAfter.Before(reset) {
				continue
			}
			state.Unavailable = true
			state.Status = StatusError
			state.StatusMessage = "quota_exceeded"
			state.LastError = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "subscription model limit exhausted"}
			state.NextRetryAfter = reset
			applyCooldownFields(&state.Quota, QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: reset, BackoffLevel: state.Quota.BackoffLevel})
			state.UpdatedAt = now
			state.cooldownRecordedSeq = cooldownSeq
			changed = true
		}
		if changed {
			updateAggregatedAvailability(a, now)
		}
	}
	if !exhausted.shared.IsZero() && applySharedSubscriptionExhaustionLocked(a, exhausted.shared.UTC().Round(0), now, cooldownSeq) {
		changed = true
	}
	if changed {
		a.subscriptionQuotaRevision++
	}
	return changed
}

func applySharedSubscriptionExhaustionLocked(a *Auth, next, now time.Time, cooldownSeq uint64) bool {
	prevAuthCredActive := a.Quota.Exceeded && a.Quota.Reason == "credential_quota" && a.Quota.NextRecoverAt.After(now)
	prevAuthCredRecoverAt := a.Quota.NextRecoverAt
	if prevAuthCredActive && !prevAuthCredRecoverAt.Before(next) {
		return false
	}
	propagateCredentialQuotaToModelStatesLocked(a, nil, next, a.Quota.BackoffLevel, nil, prevAuthCredActive, prevAuthCredRecoverAt, now)
	a.Unavailable = true
	a.Status = StatusError
	a.StatusMessage = "quota_exceeded"
	a.LastError = &Error{Code: ErrorCodeCredentialQuota, HTTPStatus: http.StatusTooManyRequests, Message: "subscription limit exhausted"}
	if a.Provider == "copilot" {
		a.LastError.HTTPStatus = http.StatusPaymentRequired
		a.LastError.Message = "copilot monthly quota exhausted"
	}
	applyCooldownFields(&a.Quota, QuotaState{
		Exceeded:      true,
		Reason:        "credential_quota",
		NextRecoverAt: next,
		BackoffLevel:  a.Quota.BackoffLevel,
	})
	if a.NextRetryAfter.Before(next) {
		a.NextRetryAfter = next
	}
	a.cooldownRecordedSeq = cooldownSeq
	for _, otherState := range a.ModelStates {
		if otherState != nil {
			otherState.cooldownRecordedSeq = cooldownSeq
		}
	}
	return true
}

// ApplySubscriptionReset releases the quota cooldowns covered by a reset the
// provider confirmed. windows lists the usage windows that reset clears; nil
// means unknown and covers all of them, since a limit that still applies is
// restored by the next rejection. Usage read before the reset can no longer
// change the seat's state.
func (m *Manager) ApplySubscriptionReset(ctx context.Context, id string, windows []string) (bool, error) {
	if m == nil || m.HomeEnabled() {
		return false, nil
	}
	now := time.Now()
	release := m.lockAuthMutation(id)
	defer release()
	m.mu.Lock()
	a := m.auths[id]
	if a == nil {
		m.mu.Unlock()
		return false, nil
	}
	a.subscriptionQuotaRevision++
	a.subscriptionResetAt = now
	weekly := windows == nil || slices.Contains(windows, "seven_day")
	scoped := weekly || slices.Contains(windows, "seven_day_overage_included")
	// A cooldown longer than the session window belongs to the weekly limit.
	shared := weekly || slices.Contains(windows, "five_hour") && a.Quota.NextRecoverAt.Sub(now) <= 5*time.Hour
	credentialCooled := a.Quota.Exceeded && a.Quota.Reason == "credential_quota" && a.Quota.NextRecoverAt.After(now)
	available := subscriptionAvailability{shared: true, claude: a.Provider == "claude", models: map[string]bool{"fable": scoped, "opus": scoped, "sonnet": scoped}}
	if credentialCooled && !shared || !SubscriptionQuotaNeedsRefresh(a, now) || !recoverSubscriptionQuotaLocked(a, available, now) {
		m.mu.Unlock()
		return false, nil
	}
	return true, m.publishSubscriptionQuotaLocked(ctx, a, now, release)
}
