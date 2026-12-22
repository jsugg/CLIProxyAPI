package auth

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func uncooledSubscription(t *testing.T, provider string, metadata map[string]any) (*Manager, *Auth) {
	t.Helper()
	m := NewManager(nil, nil, nil)
	models := []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-fable-5-2"}, {ID: "claude-haiku-5-5"}}
	if provider == "codex" {
		models = []*registry.ModelInfo{{ID: "gpt-6.1-sol"}}
	}
	registry.GetGlobalRegistry().RegisterClient(t.Name(), provider, models)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(t.Name()) })
	merged := map[string]any{"access_token": "token"}
	for key, value := range metadata {
		merged[key] = value
	}
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive, Metadata: merged})
	if err != nil {
		t.Fatal(err)
	}
	return m, a
}

func reconcile(t *testing.T, m *Manager, body string) *Auth {
	t.Helper()
	base, _ := m.GetByID(t.Name())
	if _, err := m.ReconcileCredentialQuotaObservation(context.Background(), base, []byte(body)); err != nil {
		t.Fatal(err)
	}
	a, _ := m.GetByID(t.Name())
	return a
}

func blockedUntil(a *Auth, model string) time.Time {
	blocked, _, next := isAuthBlockedForModel(a, model, time.Now())
	if !blocked {
		return time.Time{}
	}
	return next
}

func TestExhaustedReadingCoolsSeatUntilProviderReset(t *testing.T) {
	weekly := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	session := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	w, s := weekly.Format(time.RFC3339), session.Format(time.RFC3339)
	for _, tc := range []struct {
		name, provider, body string
		metadata             map[string]any
		want                 time.Time
	}{
		{"claude weekly", "claude", fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":100,"resets_at":%q},"extra_usage":{"is_enabled":false}}`, w), nil, weekly},
		{"claude session", "claude", fmt.Sprintf(`{"five_hour":{"utilization":100,"resets_at":%q},"seven_day":{"utilization":40,"resets_at":%q}}`, s, w), nil, session},
		{"claude both uses the later reset", "claude", fmt.Sprintf(`{"five_hour":{"utilization":100,"resets_at":%q},"seven_day":{"utilization":100,"resets_at":%q}}`, s, w), nil, weekly},
		{"claude limits list", "claude", fmt.Sprintf(`{"five_hour":null,"seven_day":null,"limits":[{"kind":"weekly_all","percent":100,"resets_at":%q}]}`, w), nil, weekly},
		{"claude paid extra usage still serves", "claude", fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":100,"resets_at":%q},"extra_usage":{"is_enabled":true}}`, w), nil, time.Time{}},
		{"claude spent extra usage", "claude", fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":100,"resets_at":%q},"extra_usage":{"is_enabled":true,"spend_limit_reached":true}}`, w), nil, weekly},
		{"claude without a reset time", "claude", `{"five_hour":null,"seven_day":{"utilization":100,"resets_at":null}}`, nil, time.Time{}},
		{"claude past reset", "claude", `{"five_hour":null,"seven_day":{"utilization":100,"resets_at":"2020-01-01T00:00:00Z"}}`, nil, time.Time{}},
		{"codex", "codex", fmt.Sprintf(`{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"reset_at":%d},"secondary_window":null}}`, weekly.Unix()), nil, weekly},
		{"codex still allowed", "codex", fmt.Sprintf(`{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":100,"reset_at":%d}}}`, weekly.Unix()), nil, time.Time{}},
		{"codex SIWC grant is separate", "codex", fmt.Sprintf(`{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"reset_at":%d}}}`, weekly.Unix()), map[string]any{"use_siwc": true}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := uncooledSubscription(t, tc.provider, tc.metadata)
			model := "claude-opus-5-5"
			if tc.provider == "codex" {
				model = "gpt-6.1-sol"
			}
			if got := blockedUntil(reconcile(t, m, tc.body), model); !got.Equal(tc.want) {
				t.Fatalf("blocked until %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExhaustedModelLimitStaysModelScopedAndClears(t *testing.T) {
	reset := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	usage := func(fable int) string {
		return fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":40,"resets_at":%q},"limits":[{"kind":"weekly_scoped","percent":%d,"resets_at":%q,"scope":{"model":{"display_name":"Fable"}}}]}`, reset.Format(time.RFC3339), fable, reset.Format(time.RFC3339))
	}
	m, _ := uncooledSubscription(t, "claude", nil)
	a := reconcile(t, m, usage(100))
	if got := blockedUntil(a, "claude-fable-5-2"); !got.Equal(reset) {
		t.Fatalf("Fable blocked until %v, want %v", got, reset)
	}
	for _, model := range []string{"claude-opus-5-5", "claude-haiku-5-5"} {
		if got := blockedUntil(a, model); !got.IsZero() || len(a.ModelStates) != 1 {
			t.Fatalf("Fable's limit reached %s: until %v, states %d", model, got, len(a.ModelStates))
		}
	}
	if !SubscriptionQuotaNeedsRefresh(a, time.Now()) {
		t.Fatal("cooled model would not be rechecked")
	}
	if a = reconcile(t, m, usage(3)); !blockedUntil(a, "claude-fable-5-2").IsZero() || a.Unavailable || a.Status != StatusActive {
		t.Fatalf("healthy reading left the seat cooled: %+v", a)
	}
}

func TestExhaustedReadingNeverShortensOrOverridesACooldown(t *testing.T) {
	m, base := subscriptionFixture(t)
	before := base.Quota.NextRecoverAt
	body := fmt.Sprintf(`{"five_hour":{"utilization":100,"resets_at":%q},"seven_day":{"utilization":10,"resets_at":%q}}`, time.Now().Add(time.Hour).Format(time.RFC3339), time.Now().Add(72*time.Hour).Format(time.RFC3339))
	if a := reconcile(t, m, body); !a.Quota.NextRecoverAt.Equal(before) {
		t.Fatalf("cooldown moved from %v to %v", before, a.Quota.NextRecoverAt)
	}
}

func TestClaimedResetReleasesWhatItCoversAndFencesOldReadings(t *testing.T) {
	weekly := time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)
	session := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	weeklyFull := fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":100,"resets_at":%q}}`, weekly)
	sessionFull := fmt.Sprintf(`{"five_hour":{"utilization":100,"resets_at":%q},"seven_day":{"utilization":10,"resets_at":%q}}`, session, weekly)
	for _, tc := range []struct {
		name, body string
		windows    []string
		released   bool
	}{
		{"unknown grant", weeklyFull, nil, true},
		{"weekly grant", weeklyFull, []string{"seven_day"}, true},
		{"session grant keeps the weekly limit", weeklyFull, []string{"five_hour"}, false},
		{"session grant", sessionFull, []string{"five_hour"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, before := uncooledSubscription(t, "claude", nil)
			if blockedUntil(reconcile(t, m, tc.body), "claude-opus-5-5").IsZero() {
				t.Fatal("seat was not cooled")
			}
			cooled, _ := m.GetByID(t.Name())
			released, err := m.ApplySubscriptionReset(context.Background(), t.Name(), tc.windows)
			if err != nil || released != tc.released {
				t.Fatalf("released=%v err=%v, want %v", released, err, tc.released)
			}
			if !tc.released {
				return
			}
			// Readings that started before the claim, and a lagging one after it.
			for _, base := range []*Auth{before, cooled} {
				if _, err = m.ReconcileCredentialQuotaObservation(context.Background(), base, []byte(tc.body)); err != ErrStaleSubscriptionObservation {
					t.Fatalf("pre-claim reading accepted: %v", err)
				}
			}
			if a := reconcile(t, m, tc.body); !blockedUntil(a, "claude-opus-5-5").IsZero() || a.Unavailable {
				t.Fatal("pre-reset numbers put the seat back on cooldown")
			}
			m.mu.Lock()
			m.auths[t.Name()].subscriptionResetAt = time.Now().Add(-subscriptionResetSettleDelay)
			m.mu.Unlock()
			if blockedUntil(reconcile(t, m, tc.body), "claude-opus-5-5").IsZero() {
				t.Fatal("a genuinely exhausted seat stayed routable")
			}
		})
	}
}

func TestSavedCooldownDoesNotOutliveRecovery(t *testing.T) {
	store := NewFileCooldownStateStore(t.TempDir())
	body := func(used int) string {
		return fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":%d,"resets_at":%q}}`, used, time.Now().Add(72*time.Hour).Format(time.RFC3339))
	}
	m, _ := uncooledSubscription(t, "claude", nil)
	m.SetCooldownStateStore(store)
	reconcile(t, m, body(100))

	restarted := NewManager(nil, nil, nil)
	restarted.SetCooldownStateStore(store)
	if _, err := restarted.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive, Metadata: map[string]any{"access_token": "token"}}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.RestoreCooldownStates(context.Background()); err != nil {
		t.Fatal(err)
	}
	a, _ := restarted.GetByID(t.Name())
	if blockedUntil(a, "claude-opus-5-5").IsZero() || !SubscriptionQuotaNeedsRefresh(a, time.Now()) {
		t.Fatal("restart lost the cooldown or its recheck")
	}
	if a = reconcile(t, restarted, body(5)); !blockedUntil(a, "claude-opus-5-5").IsZero() || a.Unavailable {
		t.Fatal("restored cooldown outlived the recovery")
	}
	if records, err := store.Load(context.Background()); err != nil || len(records) != 0 {
		t.Fatalf("recovered cooldown is still saved: %v %v", records, err)
	}
	if left, _ := filepath.Glob(filepath.Join(store.dir, "*.cds")); len(left) != 0 {
		t.Fatalf("stale cooldown files: %v", left)
	}
}

func TestCodexExtraLimitOnlyHoldsItsOwnCooldown(t *testing.T) {
	main, extra := time.Now().Add(72*time.Hour).Unix(), time.Now().Add(24*time.Hour).Unix()
	usage := func(allowed bool, used int) string {
		return fmt.Sprintf(`{"rate_limit":{"allowed":%v,"limit_reached":%v,"primary_window":{"used_percent":%d,"reset_at":%d}},"additional_rate_limits":[{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"reset_at":%d}}}]}`, allowed, !allowed, used, main, extra)
	}
	m, _ := uncooledSubscription(t, "codex", nil)
	if blockedUntil(reconcile(t, m, usage(false, 100)), "gpt-6.1-sol").IsZero() {
		t.Fatal("exhausted plan was not cooled")
	}
	if a := reconcile(t, m, usage(true, 2)); !blockedUntil(a, "gpt-6.1-sol").IsZero() {
		t.Fatal("an unrelated extra limit kept a recovered plan on cooldown")
	}
	retry := time.Until(time.Unix(extra, 0))
	m.MarkResult(context.Background(), Result{AuthID: t.Name(), Provider: "codex", Model: "gpt-6.1-sol", RetryAfter: &retry, Error: &Error{HTTPStatus: 429, Message: "usage_limit_reached"}})
	if a := reconcile(t, m, usage(true, 2)); blockedUntil(a, "gpt-6.1-sol").IsZero() {
		t.Fatal("a model held by the exhausted extra limit was released")
	}
}
