package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestSubscriptionMonitorRecoversWithoutDashboard(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	_, err := m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	retry := 72 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{AuthID: t.Name(), Provider: "claude", Model: "claude-opus-5-5", CredentialScope: true, RetryAfter: &retry, Error: &coreauth.Error{HTTPStatus: 429}})
	calls := 0
	monitor := newSubscriptionQuotaMonitor(m, func(context.Context, *coreauth.Auth) ([]byte, error) {
		calls++
		return []byte(fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":50,"resets_at":%q}}`, time.Now().Add(72*time.Hour).Format(time.RFC3339))), nil
	})
	now := time.Now()
	monitor.check(context.Background(), now)
	if calls != 0 {
		t.Fatal("new rejection was probed immediately")
	}
	monitor.check(context.Background(), now.Add(2*time.Minute))
	a, _ := m.GetByID(t.Name())
	if calls != 1 || a.Quota.Exceeded || a.Unavailable {
		t.Fatalf("calls=%d unavailable=%v quota=%+v", calls, a.Unavailable, a.Quota)
	}
	monitor.check(context.Background(), now.Add(10*time.Minute))
	if calls != 1 {
		t.Fatal("healthy credential kept polling")
	}
}

func TestSubscriptionMonitorBoundsRetries(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	_, _ = m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "fixture"}})
	retry := 72 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{AuthID: t.Name(), Provider: "claude", Model: "claude-opus-5-5", CredentialScope: true, RetryAfter: &retry, Error: &coreauth.Error{HTTPStatus: 429}})
	var calls atomic.Int32
	monitor := newSubscriptionQuotaMonitor(m, func(context.Context, *coreauth.Auth) ([]byte, error) { calls.Add(1); return nil, errors.New("offline") })
	now := time.Now().Add(2 * time.Minute)
	monitor.check(context.Background(), now)
	monitor.check(context.Background(), now.Add(time.Minute))
	if calls.Load() != 1 {
		t.Fatal("failure retry was not throttled")
	}
	monitor.check(context.Background(), now.Add(6*time.Minute))
	if calls.Load() != 2 {
		t.Fatal("failure was never retried")
	}
	a, _ := m.GetByID(t.Name())
	if !a.Quota.Exceeded {
		t.Fatal("failed probe cleared quota")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	monitor.check(ctx, now.Add(time.Hour))
	if calls.Load() != 2 {
		t.Fatal("cancelled monitor dispatched a read")
	}
}

func TestSubscriptionMonitorProbesCopilotOnceAtStartupAndRecovers(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	_, err := m.Register(context.Background(), &coreauth.Auth{
		ID:       "copilot-healthy",
		Provider: "copilot",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"refresh_token": "gho-healthy", "access_token": "tid-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Register(context.Background(), &coreauth.Auth{
		ID:       "copilot-exhausted",
		Provider: "copilot",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"refresh_token": "gho-exhausted", "access_token": "tid-2"},
	})
	if err != nil {
		t.Fatal(err)
	}

	healthyCalls := 0
	exhaustedCalls := 0
	exhausted := true
	reset := time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)

	monitor := newSubscriptionQuotaMonitor(m, func(_ context.Context, a *coreauth.Auth) ([]byte, error) {
		if a.ID == "copilot-healthy" {
			healthyCalls++
			return []byte(fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":true,"overage_permitted":true,"has_quota":true,"percent_remaining":100.0}}}`, reset)), nil
		}
		exhaustedCalls++
		if exhausted {
			return []byte(fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":false,"overage_permitted":false,"has_quota":false,"percent_remaining":0.0,"remaining":0,"entitlement":50000}}}`, reset)), nil
		}
		return []byte(fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":false,"overage_permitted":false,"has_quota":true,"percent_remaining":100.0,"remaining":50000,"entitlement":50000}}}`, reset)), nil
	})

	now := time.Now()
	monitor.check(context.Background(), now)
	if healthyCalls != 1 || exhaustedCalls != 1 {
		t.Fatalf("startup probe calls healthy=%d exhausted=%d, want 1/1", healthyCalls, exhaustedCalls)
	}
	exhaustedAuth, _ := m.GetByID("copilot-exhausted")
	if !exhaustedAuth.Quota.Exceeded || exhaustedAuth.Quota.Reason != "credential_quota" {
		t.Fatalf("exhausted Copilot seat was not cooled at startup: %+v", exhaustedAuth.Quota)
	}
	healthyAuth, _ := m.GetByID("copilot-healthy")
	if healthyAuth.Quota.Exceeded || healthyAuth.Unavailable {
		t.Fatalf("healthy Copilot seat was wrongly cooled: %+v", healthyAuth)
	}

	// Token refresh on the healthy seat must not trigger another initial probe.
	refreshed := healthyAuth.Clone()
	refreshed.Metadata["access_token"] = "tid-1-refreshed"
	if _, errUpd := m.Update(context.Background(), refreshed); errUpd != nil {
		t.Fatal(errUpd)
	}
	exhausted = false
	monitor.check(context.Background(), now.Add(2*time.Minute))
	if healthyCalls != 1 {
		t.Fatalf("healthy Copilot seat was re-probed after access_token refresh: calls=%d", healthyCalls)
	}
	if exhaustedCalls != 2 {
		t.Fatalf("cooled Copilot seat was not rechecked for recovery: calls=%d", exhaustedCalls)
	}
	recoveredAuth, _ := m.GetByID("copilot-exhausted")
	if recoveredAuth.Quota.Exceeded || recoveredAuth.Unavailable {
		t.Fatalf("restored Copilot seat remained blocked: unavailable=%v quota=%+v", recoveredAuth.Unavailable, recoveredAuth.Quota)
	}

	// Replacing a failing Copilot credential clears stale initial-probe backoff immediately.
	failingCalls := 0
	failFirst := true
	_, _ = m.Register(context.Background(), &coreauth.Auth{
		ID:       "copilot-replace",
		Provider: "copilot",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"refresh_token": "gho-old"},
	})
	replaceMonitor := newSubscriptionQuotaMonitor(m, func(_ context.Context, a *coreauth.Auth) ([]byte, error) {
		if a.ID != "copilot-replace" {
			return []byte(fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":true,"has_quota":true}}}`, reset)), nil
		}
		failingCalls++
		if failFirst {
			return nil, errors.New("offline")
		}
		return []byte(fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":false,"overage_permitted":false,"has_quota":false,"percent_remaining":0.0,"remaining":0,"entitlement":50000}}}`, reset)), nil
	})
	replaceMonitor.check(context.Background(), now)
	if failingCalls != 1 {
		t.Fatalf("initial failure calls = %d, want 1", failingCalls)
	}
	failFirst = false
	cur, _ := m.GetByID("copilot-replace")
	replaced := cur.Clone()
	replaced.Metadata["refresh_token"] = "gho-new"
	if _, errUpd := m.Update(context.Background(), replaced); errUpd != nil {
		t.Fatal(errUpd)
	}
	replaceMonitor.check(context.Background(), now.Add(10*time.Second))
	if failingCalls != 2 {
		t.Fatalf("replacement Copilot credential inherited old backoff: calls=%d, want 2", failingCalls)
	}
	replacedAuth, _ := m.GetByID("copilot-replace")
	if !replacedAuth.Quota.Exceeded || replacedAuth.Quota.Reason != "credential_quota" {
		t.Fatalf("replacement exhausted Copilot credential was not cooled immediately: %+v", replacedAuth.Quota)
	}
}

type testSubscriptionRefreshExecutor struct {
	provider   string
	refreshCnt atomic.Int32
	refreshFn  func(context.Context, *coreauth.Auth) (*coreauth.Auth, error)
}

func (e *testSubscriptionRefreshExecutor) Identifier() string { return e.provider }

func (e *testSubscriptionRefreshExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	e.refreshCnt.Add(1)
	if e.refreshFn != nil {
		return e.refreshFn(ctx, auth)
	}
	return auth, nil
}

func (e *testSubscriptionRefreshExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *testSubscriptionRefreshExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *testSubscriptionRefreshExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *testSubscriptionRefreshExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestSubscriptionMonitorRefreshesOn401AndRecovers(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	exec := &testSubscriptionRefreshExecutor{
		provider: "codex",
		refreshFn: func(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
			updated := auth.Clone()
			updated.Metadata["access_token"] = "fresh-pro-token"
			updated.Metadata["plan_type"] = "prolite"
			updated.Metadata["expired"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
			return updated, nil
		},
	}
	m.RegisterExecutor(exec)

	_, err := m.Register(context.Background(), &coreauth.Auth{
		ID:       t.Name(),
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "stale-plus-token",
			"refresh_token": "rt-fixture",
			"account_id":    "acct-1",
			"plan_type":     "plus",
			"expired":       time.Now().Add(9 * 24 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	retry := 4 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{
		AuthID:          t.Name(),
		Provider:        "codex",
		Model:           "gpt-6.2-sol",
		CredentialScope: true,
		RetryAfter:      &retry,
		Error:           &coreauth.Error{HTTPStatus: 429},
	})

	resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
	var fetchCalls atomic.Int32
	monitor := newSubscriptionQuotaMonitor(m, func(_ context.Context, a *coreauth.Auth) ([]byte, error) {
		fetchCalls.Add(1)
		tok, _ := a.Metadata["access_token"].(string)
		if tok == "stale-plus-token" {
			return nil, &helps.SubscriptionQuotaError{Status: http.StatusUnauthorized}
		}
		if tok != "fresh-pro-token" {
			t.Fatalf("unexpected token on retry: %q", tok)
		}
		return []byte(fmt.Sprintf(`{"plan_type":"prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":604800,"reset_at":%d}}}`, resetAt)), nil
	})

	now := time.Now().Add(2 * time.Minute)
	monitor.check(context.Background(), now)

	if exec.refreshCnt.Load() != 1 || fetchCalls.Load() != 2 {
		t.Fatalf("refresh=%d fetch=%d, want 1/2", exec.refreshCnt.Load(), fetchCalls.Load())
	}
	a, _ := m.GetByID(t.Name())
	if a.Quota.Exceeded || a.Unavailable || a.Status != coreauth.StatusActive {
		t.Fatalf("credential did not recover after 401 refresh: status=%s unavailable=%v quota=%+v", a.Status, a.Unavailable, a.Quota)
	}
	if tok, _ := a.Metadata["access_token"].(string); tok != "fresh-pro-token" {
		t.Fatalf("stored access_token = %q, want fresh-pro-token", tok)
	}
}

func TestSubscriptionMonitor401RefreshTerminalFailureStopsPolling(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	exec := &testSubscriptionRefreshExecutor{
		provider: "codex",
		refreshFn: func(_ context.Context, _ *coreauth.Auth) (*coreauth.Auth, error) {
			return nil, &coreauth.Error{Code: "invalid_grant", HTTPStatus: http.StatusBadRequest, Message: "invalid_grant"}
		},
	}
	m.RegisterExecutor(exec)

	_, err := m.Register(context.Background(), &coreauth.Auth{
		ID:       t.Name(),
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "stale-plus-token",
			"refresh_token": "rt-dead",
			"account_id":    "acct-1",
			"expired":       time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	retry := 4 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{
		AuthID:          t.Name(),
		Provider:        "codex",
		Model:           "gpt-6.2-sol",
		CredentialScope: true,
		RetryAfter:      &retry,
		Error:           &coreauth.Error{HTTPStatus: 429},
	})

	var fetchCalls atomic.Int32
	monitor := newSubscriptionQuotaMonitor(m, func(_ context.Context, _ *coreauth.Auth) ([]byte, error) {
		fetchCalls.Add(1)
		return nil, &helps.SubscriptionQuotaError{Status: http.StatusUnauthorized}
	})

	now := time.Now().Add(2 * time.Minute)
	monitor.check(context.Background(), now)
	if exec.refreshCnt.Load() != 1 || fetchCalls.Load() != 1 {
		t.Fatalf("refresh=%d fetch=%d, want 1/1", exec.refreshCnt.Load(), fetchCalls.Load())
	}
	a, _ := m.GetByID(t.Name())
	if !a.RequiresSignIn || !a.Unavailable {
		t.Fatalf("terminal invalid_grant on rejected token should mark requires_sign_in: requires_sign_in=%v unavailable=%v", a.RequiresSignIn, a.Unavailable)
	}

	// Subsequent ticks must not keep polling a credential that requires sign-in.
	monitor.check(context.Background(), now.Add(20*time.Minute))
	if fetchCalls.Load() != 1 || exec.refreshCnt.Load() != 1 {
		t.Fatalf("monitor kept polling sign-in-required auth: refresh=%d fetch=%d", exec.refreshCnt.Load(), fetchCalls.Load())
	}
}

func TestSubscriptionMonitor401SkipsCopilotAndNonRotatingRefresh(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	copilotExec := &testSubscriptionRefreshExecutor{provider: "copilot"}
	codexExec := &testSubscriptionRefreshExecutor{
		provider: "codex",
		refreshFn: func(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
			return auth.Clone(), nil // unchanged access_token
		},
	}
	m.RegisterExecutor(copilotExec)
	m.RegisterExecutor(codexExec)

	_, _ = m.Register(context.Background(), &coreauth.Auth{
		ID:       "copilot-401",
		Provider: "copilot",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"refresh_token": "gho-1", "access_token": "tid-1"},
	})
	_, _ = m.Register(context.Background(), &coreauth.Auth{
		ID:       "codex-same-token",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"refresh_token": "rt-1", "access_token": "same-tok", "account_id": "acct-1"},
	})
	retry := 4 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{AuthID: "copilot-401", Provider: "copilot", Model: "copilot/gpt-4.1", CredentialScope: true, RetryAfter: &retry, Error: &coreauth.Error{HTTPStatus: 402}})
	m.MarkResult(context.Background(), coreauth.Result{AuthID: "codex-same-token", Provider: "codex", Model: "gpt-6.2-sol", CredentialScope: true, RetryAfter: &retry, Error: &coreauth.Error{HTTPStatus: 429}})

	var copilotFetches, codexFetches atomic.Int32
	monitor := newSubscriptionQuotaMonitor(m, func(_ context.Context, a *coreauth.Auth) ([]byte, error) {
		if a.Provider == "copilot" {
			copilotFetches.Add(1)
		} else {
			codexFetches.Add(1)
		}
		return nil, &helps.SubscriptionQuotaError{Status: http.StatusUnauthorized}
	})

	monitor.check(context.Background(), time.Now().Add(2*time.Minute))
	if copilotExec.refreshCnt.Load() != 0 || copilotFetches.Load() != 1 {
		t.Fatalf("copilot refresh=%d fetch=%d, want 0/1", copilotExec.refreshCnt.Load(), copilotFetches.Load())
	}
	if codexExec.refreshCnt.Load() != 1 || codexFetches.Load() != 1 {
		t.Fatalf("non-rotating codex refresh=%d fetch=%d, want 1/1", codexExec.refreshCnt.Load(), codexFetches.Load())
	}
}

func TestSubscriptionMonitor401RefreshFencesSupersededCredential(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	exec := &testSubscriptionRefreshExecutor{
		provider: "codex",
		refreshFn: func(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
			updated := auth.Clone()
			updated.Metadata["access_token"] = "should-not-run"
			return updated, nil
		},
	}
	m.RegisterExecutor(exec)

	orig, err := m.Register(context.Background(), &coreauth.Auth{
		ID:       t.Name(),
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "old-tok", "refresh_token": "rt-old", "account_id": "acct-old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	retry := 4 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{AuthID: orig.ID, Provider: "codex", Model: "gpt-6.2-sol", CredentialScope: true, RetryAfter: &retry, Error: &coreauth.Error{HTTPStatus: 429}})

	var fetchCalls atomic.Int32
	monitor := newSubscriptionQuotaMonitor(m, func(ctx context.Context, a *coreauth.Auth) ([]byte, error) {
		fetchCalls.Add(1)
		cur, _ := m.GetByID(a.ID)
		replacement := cur.Clone()
		replacement.Metadata["access_token"] = "replacement-tok"
		replacement.Metadata["refresh_token"] = "rt-new"
		replacement.Metadata["account_id"] = "acct-new"
		if _, errUpd := m.Update(ctx, replacement); errUpd != nil {
			t.Fatal(errUpd)
		}
		return nil, &helps.SubscriptionQuotaError{Status: http.StatusUnauthorized}
	})

	monitor.check(context.Background(), time.Now().Add(2*time.Minute))
	if exec.refreshCnt.Load() != 0 || fetchCalls.Load() != 1 {
		t.Fatalf("superseded credential should not refresh: refresh=%d fetch=%d", exec.refreshCnt.Load(), fetchCalls.Load())
	}
	stored, _ := m.GetByID(orig.ID)
	if tok, _ := stored.Metadata["access_token"].(string); tok != "replacement-tok" {
		t.Fatalf("replacement token was overwritten: %q", tok)
	}
}

func TestSubscriptionMonitorProbesClaudeAndCodexOncePerSignIn(t *testing.T) {
	reset := time.Now().Add(72 * time.Hour)
	for _, tc := range []struct{ provider, healthy, exhausted string }{
		{"claude",
			fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":5,"resets_at":%q}}`, reset.Format(time.RFC3339)),
			fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":100,"resets_at":%q}}`, reset.Format(time.RFC3339))},
		{"codex",
			fmt.Sprintf(`{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":5,"reset_at":%d}}}`, reset.Unix()),
			fmt.Sprintf(`{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"reset_at":%d}}}`, reset.Unix())},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			m.RegisterExecutor(&testSubscriptionRefreshExecutor{provider: tc.provider, refreshFn: func(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
				a.Metadata["access_token"], a.Metadata["refresh_token"] = "access-2", "refresh-2"
				return a, nil
			}})
			if _, err := m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: tc.provider, Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "access-1", "refresh_token": "refresh-1"}}); err != nil {
				t.Fatal(err)
			}
			calls, body, routable := 0, tc.healthy, false
			monitor := newSubscriptionQuotaMonitor(m, func(context.Context, *coreauth.Auth) ([]byte, error) { calls++; return []byte(body), nil })
			monitor.routable = func(string) bool { return routable }
			now := time.Now()
			monitor.check(context.Background(), now)
			if calls != 0 {
				t.Fatal("probed before the seat had models to cool")
			}
			routable = true
			monitor.check(context.Background(), now)
			monitor.check(context.Background(), now.Add(time.Hour))
			if calls != 1 {
				t.Fatalf("startup probes = %d, want 1", calls)
			}
			if _, err := m.ForceRefreshAuth(context.Background(), t.Name()); err != nil {
				t.Fatal(err)
			}
			monitor.check(context.Background(), now.Add(2*time.Hour))
			if calls != 1 {
				t.Fatal("a routine token renewal triggered a probe")
			}
			body = tc.exhausted
			current, _ := m.GetByID(t.Name())
			current.Metadata["access_token"], current.Metadata["refresh_token"] = "access-3", "refresh-3"
			if _, err := m.Update(context.Background(), current); err != nil {
				t.Fatal(err)
			}
			monitor.check(context.Background(), now.Add(3*time.Hour))
			a, _ := m.GetByID(t.Name())
			if calls != 2 || !a.Quota.Exceeded || a.Quota.NextRecoverAt.Unix() != reset.Unix() {
				t.Fatalf("after a new sign-in: calls=%d quota=%+v", calls, a.Quota)
			}
		})
	}
}
