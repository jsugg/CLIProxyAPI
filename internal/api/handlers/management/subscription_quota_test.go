package management

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type subscriptionTransport func(*http.Request) (*http.Response, error)

func (f subscriptionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRefreshSubscriptionQuota(t *testing.T) {
	for _, used := range []int{0, 50, 100} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			a := &coreauth.Auth{ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "fixture"}}
			idx := a.EnsureIndex()
			_, _ = m.Register(context.Background(), a)
			retry := 72 * time.Hour
			m.MarkResult(context.Background(), coreauth.Result{AuthID: a.ID, Provider: "claude", Model: "claude-opus-5-5", CredentialScope: true, RetryAfter: &retry, Error: &coreauth.Error{HTTPStatus: 429}})
			rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Path != "/api/oauth/usage" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				body := fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":%d,"resets_at":%q}}`, used, time.Now().Add(retry).Format(time.RFC3339))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v8/management/routing/cooldown/refresh", strings.NewReader(`{"auth_index":"`+idx+`"}`))
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
			c.Request.Header.Set("Content-Type", "application/json")
			h.RefreshSubscriptionQuota(c)
			if rec.Code != 200 {
				t.Fatalf("status=%d %s", rec.Code, rec.Body.String())
			}
			stored, _ := m.GetByID(a.ID)
			if stored.Quota.Exceeded != (used == 100) {
				t.Fatalf("quota=%+v", stored.Quota)
			}
			if strings.Contains(rec.Body.String(), "fixture") {
				t.Fatal("credential leaked")
			}
		})
	}
}

func TestSubscriptionAPICallRequiresTrustedRequest(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{"GET", "https://api.anthropic.com/api/oauth/usage", true},
		{"GET", "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1", true},
		{"POST", "https://api.anthropic.com/api/oauth/usage", false},
		{"GET", "http://api.anthropic.com/api/oauth/usage", false},
		{"GET", "https://api.anthropic.com.evil.test/api/oauth/usage", false},
		{"GET", "https://api.anthropic.com/api/oauth/usage?at_wall=1", false},
		{"GET", "https://chatgpt.com/backend-api/wham/usage", false},
	} {
		t.Run(tc.target+tc.method, func(t *testing.T) {
			if got := trustedSubscriptionUsageRequest("claude", tc.method, tc.target); got != tc.want {
				t.Fatalf("trusted=%v want %v", got, tc.want)
			}
		})
	}
}

func TestSubscriptionUsageHeadersBindCredential(t *testing.T) {
	a := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{"account_id": "expected"}}
	for _, tc := range []struct {
		header map[string]string
		want   bool
	}{
		{map[string]string{"Authorization": "Bearer $TOKEN$", "Chatgpt-Account-Id": "expected"}, true},
		{map[string]string{"Authorization": "Bearer $TOKEN$", "Chatgpt-Account-Id": "other"}, false},
		{map[string]string{"Authorization": "Bearer $TOKEN$"}, false},
		{map[string]string{"Authorization": "Bearer $TOKEN$", "Chatgpt-Account-Id": "expected", "Host": "other"}, false},
		{map[string]string{"Authorization": "Bearer $TOKEN$", "authorization": "Bearer other", "Chatgpt-Account-Id": "expected"}, false},
		{map[string]string{"Authorization": "Bearer other", "Chatgpt-Account-Id": "expected"}, false},
		{map[string]string{"Authorization": "Bearer $TOKEN$", "Chatgpt-Account-Id": "expected", "chatgpt-account-id": "other"}, false},
	} {
		if got := trustedSubscriptionUsageHeaders(a, tc.header); got != tc.want {
			t.Fatalf("trusted=%v want %v", got, tc.want)
		}
	}
}

func TestRefreshSubscriptionQuotaDefersToHome(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Home.Enabled = true
	m.SetConfig(cfg)
	h := NewHandlerWithoutConfigFilePath(cfg, m)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/refresh", strings.NewReader(`{"auth_index":"remote-index"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.RefreshSubscriptionQuota(c)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"managed_by":"home"`) || !strings.Contains(rec.Body.String(), `"recovered":false`) {
		t.Fatalf("home ownership acknowledgement: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCopilotSubscriptionQuotaManagementAndTrustedAPICall(t *testing.T) {
	if !trustedSubscriptionUsageRequest("copilot", http.MethodGet, "https://api.github.com/copilot_internal/user") {
		t.Fatal("expected copilot_internal/user GET to be trusted")
	}
	if trustedSubscriptionUsageRequest("copilot", http.MethodPost, "https://api.github.com/copilot_internal/user") {
		t.Fatal("POST must not be trusted")
	}
	if trustedSubscriptionUsageRequest("copilot", http.MethodGet, "https://api.github.com.evil.test/copilot_internal/user") {
		t.Fatal("untrusted host accepted")
	}

	a := &coreauth.Auth{ID: t.Name(), Provider: "copilot", Status: coreauth.StatusActive, Metadata: map[string]any{"refresh_token": "gho-secret-fixture"}}
	if !trustedSubscriptionUsageHeaders(a, map[string]string{"Authorization": "Bearer gho-secret-fixture", "Accept": "application/json", "User-Agent": "copilot/1.0.114"}) {
		t.Fatal("matching Copilot refresh_token header rejected")
	}
	if trustedSubscriptionUsageHeaders(a, map[string]string{"Authorization": "Bearer wrong-token"}) {
		t.Fatal("mismatched Copilot token accepted")
	}

	m := coreauth.NewManager(nil, nil, nil)
	idx := a.EnsureIndex()
	_, _ = m.Register(context.Background(), a)
	reset := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	exhausted := true
	rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.github.com/copilot_internal/user" || r.Header.Get("Authorization") != "Bearer gho-secret-fixture" {
			t.Fatalf("unexpected Copilot quota request: %s %v", r.URL, r.Header)
		}
		body := fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":false,"overage_permitted":false,"has_quota":false,"percent_remaining":0.0,"remaining":0,"entitlement":50000}}}`, reset)
		if !exhausted {
			body = fmt.Sprintf(`{"quota_reset_date_utc":%q,"quota_snapshots":{"premium_interactions":{"unlimited":true,"overage_permitted":true,"has_quota":true,"percent_remaining":100.0}}}`, reset)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)

	invoke := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/refresh", strings.NewReader(`{"auth_index":"`+idx+`"}`))
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
		c.Request.Header.Set("Content-Type", "application/json")
		h.RefreshSubscriptionQuota(c)
		return rec
	}

	rec := invoke()
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"recovered":false`) {
		t.Fatalf("exhausted refresh = %d %s", rec.Code, rec.Body.String())
	}
	stored, _ := m.GetByID(a.ID)
	if !stored.Quota.Exceeded || stored.Quota.Reason != "credential_quota" {
		t.Fatalf("exhausted refresh did not cool Copilot seat: %+v", stored.Quota)
	}

	exhausted = false
	rec = invoke()
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"recovered":true`) {
		t.Fatalf("restored refresh = %d %s", rec.Code, rec.Body.String())
	}
	stored, _ = m.GetByID(a.ID)
	if stored.Quota.Exceeded || stored.Unavailable {
		t.Fatalf("restored refresh did not release Copilot seat: unavailable=%v quota=%+v", stored.Unavailable, stored.Quota)
	}
}

func TestCredentialQuotaObservation(t *testing.T) {
	for _, tc := range []struct{ provider, body, want string }{
		{"copilot", `{"chat_enabled":false,"login":"test","secret":"sensitive","quota_snapshots":{"chat":{"unlimited":true,"secret":"sensitive"},"unrelated":{"remaining":1}}}`, `"chat_enabled":false`},
		{"claude", `{"five_hour":null,"new_dollar_window":{"limit_dollars":10,"used_dollars":2,"remaining_dollars":8,"utilization":20,"resets_at":null,"secret":"sensitive"},"secret":"sensitive"}`, `"remaining_dollars":8`},
		{"codex", `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":26,"secret":"sensitive"}},"secret":"sensitive"}`, `"used_percent":26`},
		{"antigravity", `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.5,"secret":"sensitive"}]}],"secret":"sensitive"}`, `"bucketId":"gemini-weekly"`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			a, err := m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: tc.provider, Status: coreauth.StatusActive, Metadata: map[string]any{"refresh_token": "secret-grant", "access_token": "secret-inference", "expired": time.Now().Add(time.Hour).Format(time.RFC3339), "project_id": "test-project"}})
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				want := "Bearer secret-inference"
				if tc.provider == "copilot" {
					want = "Bearer secret-grant"
				}
				if r.Header.Get("Authorization") != want {
					t.Fatal("wrong credential type")
				}
				body := tc.body
				if r.URL.Path == "/v1internal:loadCodeAssist" {
					body = `{"paidTier":{"id":"g1-pro-tier","secret":"sensitive"}}`
				}
				if tc.provider == "claude" && r.URL.RawQuery != "" {
					t.Fatal("display usage must include spend")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			rec := requestObservation(t, h, a.EnsureIndex(), rt)
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "sensitive") {
				t.Fatalf("observation %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
func requestObservation(t *testing.T, h *Handler, idx string, rt http.RoundTripper) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v8/management/credentials/quota", strings.NewReader(`{"auth_index":"`+idx+`"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", rt))
	h.ObserveSubscriptionQuota(c)
	return rec
}

func TestGoogleQuotaObservationFallbacks(t *testing.T) {
	const valid = "https://accounts.google.com/v3/signin/continue?flow=challenge"
	const blocked = `{"error":{"details":[{"reason":"VALIDATION_REQUIRED"}]}}`
	const partial = `{"groups":[{"buckets":[{"bucketId":"claude-weekly","remainingFraction":0.3}]}]}`
	const gemini = `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]}]}`
	for _, tc := range []struct {
		name     string
		statuses []int
		bodies   []string
		status   int
		want     []string
		replace  bool
	}{
		{"malformed Gemini fraction tries next host", []int{200, 200}, []string{`{"groups":[{"buckets":[{"bucketId":"gemini-malformed","remainingFraction":"unknown"}]}]}`, gemini}, 200, []string{"gemini-weekly", "2026-12-02T09:00:00Z"}, false},
		{"merge partial and stop", []int{200, 200}, []string{partial, gemini}, 200, []string{"claude-weekly", "gemini-weekly", "2026-12-02T08:00:00Z"}, false},
		{"preserve partial despite later denial", []int{200, 403, 403}, []string{partial, blocked, blocked}, 200, []string{"claude-weekly"}, false},
		{"empty result cannot hide verification", []int{200, 403, 403}, []string{`{"groups":[]}`, blocked, blocked}, 403, []string{"verification_required"}, false},
		{"tier validation link", []int{403, 403, 403}, []string{blocked, blocked, blocked}, 403, []string{"verification_required", valid}, false},
		{"provider authentication failure", []int{401, 401, 401}, []string{"private", "private", "private"}, 502, []string{`"upstream_status":401`}, false},
		{"ignore old grant challenge", []int{403, 403, 403}, []string{blocked, blocked, blocked}, 409, []string{"credential_changed"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			a, err := m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"access_token": "private", "refresh_token": "old", "expired": time.Now().Add(time.Hour).Format(time.RFC3339), "projectId": "owned-project"}})
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			calls := 0
			rec := requestObservation(t, h, a.EnsureIndex(), subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1internal:loadCodeAssist" {
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ineligibleTiers":[{"reasonCode":"VALIDATION_REQUIRED","validationUrl":"` + valid + `"}]}`))}, nil
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || !strings.Contains(string(body), "owned-project") {
					t.Fatal("missing selected credential's project")
				}
				if calls >= len(tc.statuses) {
					t.Fatal("extra Google quota probe")
				}
				if tc.replace && calls == 0 {
					replacement := a.Clone()
					replacement.Metadata["access_token"] = "new"
					if _, err := m.Update(context.Background(), replacement); err != nil {
						t.Fatal(err)
					}
				}
				i := calls
				calls++
				return &http.Response{StatusCode: tc.statuses[i], Header: http.Header{"Date": []string{time.Date(2026, 12, 2, 8+i, 0, 0, 0, time.UTC).Format(http.TimeFormat)}}, Body: io.NopCloser(strings.NewReader(tc.bodies[i]))}, nil
			}))
			if calls != len(tc.statuses) || rec.Code != tc.status || strings.Contains(rec.Body.String(), "private") || (tc.replace && strings.Contains(rec.Body.String(), valid)) {
				t.Fatalf("calls=%d status=%d observation=%s", calls, rec.Code, rec.Body.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(rec.Body.String(), w) {
					t.Errorf("observation missing %s: %s", w, rec.Body.String())
				}
			}
		})
	}
}
func TestObservationURLAndDollarFieldFiltering(t *testing.T) {
	for _, link := range []string{"http://accounts.google.com/login", "https://user@accounts.google.com/login", "https://accounts.google.com.evil.test/login", "https://accounts.google.com/login#secret"} {
		if got := googleValidationURL(map[string]any{"validationUrl": link}); got != "" {
			t.Errorf("accepted %q", got)
		}
	}
	q, err := displaySubscriptionUsage("claude", []byte(`{"new_window":{"limit_dollars":10,"used_dollars":5,"remaining_dollars":5},"arbitrary text":{"limit_dollars":1,"used_dollars":0,"remaining_dollars":1},"invalid_value":{"limit_dollars":"secret","used_dollars":2,"remaining_dollars":3}}`))
	if err != nil || q["new_window"] == nil || q["arbitrary text"] != nil || q["invalid_value"] != nil {
		t.Fatalf("unexpected projected windows: %v", q)
	}
}
func TestQuotaObservationHomeOwnership(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Home.Enabled = true
	m.SetConfig(cfg)
	h := NewHandlerWithoutConfigFilePath(cfg, m)
	rec := requestObservation(t, h, "remote", subscriptionTransport(func(*http.Request) (*http.Response, error) { t.Fatal("Home credential read locally"); return nil, nil }))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"managed_by":"home"`) {
		t.Fatalf("home response %d %s", rec.Code, rec.Body.String())
	}
}

func TestQuotaObservationRejectsSupersededEntitlement(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	ctx := context.Background()
	a, err := m.Register(ctx, &coreauth.Auth{ID: t.Name(), Provider: "copilot", Metadata: map[string]any{"refresh_token": "grant"}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
	rec := requestObservation(t, h, a.EnsureIndex(), subscriptionTransport(func(r *http.Request) (*http.Response, error) {
		if _, err := m.ReconcileSubscriptionQuota(ctx, a, []byte(`{"chat_enabled":false}`)); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"chat_enabled":true}`))}, nil
	}))
	if rec.Code != 409 || strings.Contains(rec.Body.String(), "chat_enabled") {
		t.Fatalf("returned superseded entitlement: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCredentialQuotaObservationRejectsAccountScopeChange(t *testing.T) {
	for _, tc := range []struct{ provider, key string }{{"antigravity", "projectId"}, {"codex", "account_id"}} {
		t.Run(tc.provider, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			ctx := context.Background()
			a, err := m.Register(ctx, &coreauth.Auth{ID: t.Name(), Provider: tc.provider, Metadata: map[string]any{"access_token": "fixture", "expired": time.Now().Add(time.Hour).Format(time.RFC3339), tc.key: "old"}})
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rec := requestObservation(t, h, a.EnsureIndex(), subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				current := a.Clone()
				current.Metadata[tc.key] = "new"
				if _, err := m.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"groups":[{"buckets":[{"bucketId":"gemini-old","remainingFraction":1}]}],"plan_type":"old"}`))}, nil
			}))
			if rec.Code != 409 {
				t.Fatalf("returned data for previous scope: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

type codexUpgradeRefreshExecutor struct {
	refreshCnt atomic.Int32
}

func (e *codexUpgradeRefreshExecutor) Identifier() string { return "codex" }

func (e *codexUpgradeRefreshExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	e.refreshCnt.Add(1)
	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = map[string]any{}
	}
	updated.Metadata["access_token"] = "secret-fresh-pro"
	updated.Metadata["plan_type"] = "prolite"
	updated.Metadata["expired"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	return updated, nil
}

func (e *codexUpgradeRefreshExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *codexUpgradeRefreshExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *codexUpgradeRefreshExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *codexUpgradeRefreshExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestSubscriptionQuotaEndpointsRefreshOn401AndRecover(t *testing.T) {
	for _, endpoint := range []string{"observe", "cooldown_refresh"} {
		t.Run(endpoint, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			exec := &codexUpgradeRefreshExecutor{}
			m.RegisterExecutor(exec)

			a, err := m.Register(context.Background(), &coreauth.Auth{
				ID:       t.Name(),
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{
					"access_token":  "secret-stale-plus",
					"refresh_token": "secret-rt",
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
				AuthID:          a.ID,
				Provider:        "codex",
				Model:           "gpt-6.2-sol",
				CredentialScope: true,
				RetryAfter:      &retry,
				Error:           &coreauth.Error{HTTPStatus: 429},
			})

			resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
			var usageCalls atomic.Int32
			rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				usageCalls.Add(1)
				if r.Header.Get("Authorization") == "Bearer secret-stale-plus" {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"token_expired"}}`)),
					}, nil
				}
				if r.Header.Get("Authorization") != "Bearer secret-fresh-pro" {
					t.Fatalf("unexpected Authorization header on retry: %q", r.Header.Get("Authorization"))
				}
				body := fmt.Sprintf(`{"plan_type":"prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":604800,"reset_at":%d}}}`, resetAt)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})

			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			var rec *httptest.ResponseRecorder
			if endpoint == "observe" {
				rec = requestObservation(t, h, a.EnsureIndex(), rt)
			} else {
				rec = httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/refresh", strings.NewReader(`{"auth_index":"`+a.EnsureIndex()+`"}`))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
				h.RefreshSubscriptionQuota(c)
			}

			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("response leaked credential: %s", rec.Body.String())
			}
			if exec.refreshCnt.Load() != 1 || usageCalls.Load() != 2 {
				t.Fatalf("refresh=%d usage=%d, want 1/2", exec.refreshCnt.Load(), usageCalls.Load())
			}
			if endpoint == "observe" && !strings.Contains(rec.Body.String(), `"plan_type":"prolite"`) {
				t.Fatalf("missing refreshed plan_type in observation: %s", rec.Body.String())
			}
			if endpoint == "cooldown_refresh" && !strings.Contains(rec.Body.String(), `"recovered":true`) {
				t.Fatalf("expected recovered=true: %s", rec.Body.String())
			}
			stored, _ := m.GetByID(a.ID)
			if stored.Quota.Exceeded || stored.Unavailable || stored.Status != coreauth.StatusActive {
				t.Fatalf("stored auth did not clear cooldown: status=%s unavailable=%v quota=%+v", stored.Status, stored.Unavailable, stored.Quota)
			}
		})
	}
}

func TestRefreshAuthFilesV8ReconcilesCooledSubscriptionQuota(t *testing.T) {
	authDir := t.TempDir()
	cooledPath := filepath.Join(authDir, "codex-cooled.json")
	healthyPath := filepath.Join(authDir, "codex-healthy.json")
	if errWrite := os.WriteFile(cooledPath, []byte(`{"type":"codex","access_token":"secret-stale-plus","refresh_token":"secret-rt"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errWrite := os.WriteFile(healthyPath, []byte(`{"type":"codex","access_token":"secret-ok","refresh_token":"secret-rt-2"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	m := coreauth.NewManager(nil, nil, nil)
	exec := &codexUpgradeRefreshExecutor{}
	m.RegisterExecutor(exec)

	cooled, err := m.Register(context.Background(), &coreauth.Auth{
		ID:         "codex-cooled.json",
		FileName:   "codex-cooled.json",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"path": cooledPath, "source": cooledPath},
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "secret-stale-plus",
			"refresh_token": "secret-rt",
			"account_id":    "acct-1",
			"plan_type":     "plus",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := m.Register(context.Background(), &coreauth.Auth{
		ID:         "codex-healthy.json",
		FileName:   "codex-healthy.json",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"path": healthyPath, "source": healthyPath},
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "secret-ok",
			"refresh_token": "secret-rt-2",
			"account_id":    "acct-2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	retry := 4 * time.Hour
	m.MarkResult(context.Background(), coreauth.Result{
		AuthID:          cooled.ID,
		Provider:        "codex",
		Model:           "gpt-6.2-sol",
		CredentialScope: true,
		RetryAfter:      &retry,
		Error:           &coreauth.Error{HTTPStatus: 429},
	})

	resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
	var usageCalls atomic.Int32
	rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
		usageCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret-fresh-pro" {
			t.Fatalf("unexpected Authorization on post-refresh quota read: %q", r.Header.Get("Authorization"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"plan_type":"prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":604800,"reset_at":%d}}}`, resetAt))),
		}, nil
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, m)
	invokeV8Refresh := func(name string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set(ConfigV8ContextKey, true)
		c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/credentials/refresh", strings.NewReader(`{"name":"`+name+`"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
		h.RefreshAuthFiles(c)
		return rec
	}

	// 1. Healthy credential refresh must not trigger an extra quota probe.
	recHealthy := invokeV8Refresh(healthy.FileName)
	if recHealthy.Code != http.StatusOK || usageCalls.Load() != 0 {
		t.Fatalf("healthy refresh status=%d usageCalls=%d body=%s", recHealthy.Code, usageCalls.Load(), recHealthy.Body.String())
	}

	// 2. Cooled credential refresh must probe and immediately clear the stale cooldown.
	recCooled := invokeV8Refresh(cooled.FileName)
	if recCooled.Code != http.StatusOK {
		t.Fatalf("cooled refresh status=%d body=%s", recCooled.Code, recCooled.Body.String())
	}
	if usageCalls.Load() != 1 {
		t.Fatalf("usageCalls=%d, want 1", usageCalls.Load())
	}
	if !strings.Contains(recCooled.Body.String(), `"quota_blocked":false`) || !strings.Contains(recCooled.Body.String(), `"status":"active"`) {
		t.Fatalf("v8 refresh response still shows blocked credential: %s", recCooled.Body.String())
	}
	stored, _ := m.GetByID(cooled.ID)
	if stored.Quota.Exceeded || stored.Unavailable || stored.Status != coreauth.StatusActive {
		t.Fatalf("cooled credential did not clear cooldown on v8 refresh: status=%s unavailable=%v quota=%+v", stored.Status, stored.Unavailable, stored.Quota)
	}
}

func TestObserveSubscriptionQuota401TerminalRefreshReturnsBadGateway(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	exec := &failingRefreshManagementExecutor{
		provider: "codex",
		err:      &coreauth.Error{Code: "invalid_grant", HTTPStatus: http.StatusBadRequest, Message: "invalid_grant"},
	}
	m.RegisterExecutor(exec)

	a, err := m.Register(context.Background(), &coreauth.Auth{
		ID:       t.Name(),
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "secret-stale",
			"refresh_token": "secret-dead-rt",
			"account_id":    "acct-1",
			"expired":       time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
	rt := subscriptionTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"token_expired"}}`)),
		}, nil
	})

	rec := requestObservation(t, h, a.EnsureIndex(), rt)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"upstream_status":401`) {
		t.Fatalf("expected 502 with upstream_status=401, got %d %s", rec.Code, rec.Body.String())
	}
	stored, _ := m.GetByID(a.ID)
	if !stored.RequiresSignIn {
		t.Fatalf("expected RequiresSignIn=true after terminal refresh failure")
	}
}

type customRefreshExecutor struct {
	provider   string
	refreshCnt atomic.Int32
	fn         func(context.Context, *coreauth.Auth) (*coreauth.Auth, error)
}

func (e *customRefreshExecutor) Identifier() string { return e.provider }

func (e *customRefreshExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	e.refreshCnt.Add(1)
	return e.fn(ctx, auth)
}

func (e *customRefreshExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *customRefreshExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *customRefreshExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *customRefreshExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func makeManagementCodexIDToken(accountID string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
		},
	})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
}

func TestSubscriptionQuota401LiveEligibilityAndAccountScopeRecheck(t *testing.T) {
	for _, mutation := range []string{"disable", "account_id_only"} {
		t.Run(mutation, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			exec := &customRefreshExecutor{
				provider: "codex",
				fn: func(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
					updated := auth.Clone()
					updated.Metadata["access_token"] = "should-not-rotate"
					return updated, nil
				},
			}
			m.RegisterExecutor(exec)

			a, err := m.Register(context.Background(), &coreauth.Auth{
				ID:       t.Name(),
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{
					"access_token":  "stale-tok",
					"refresh_token": "rt-1",
					"account_id":    "acct-before",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rt := subscriptionTransport(func(*http.Request) (*http.Response, error) {
				// Mutate live credential without changing secret tokens (CredentialVersion stays intact).
				cur, _ := m.GetByID(a.ID)
				edited := cur.Clone()
				if mutation == "disable" {
					edited.Disabled = true
					edited.Status = coreauth.StatusDisabled
				} else {
					edited.Metadata["account_id"] = "acct-after"
				}
				if _, errUpd := m.Update(context.Background(), edited); errUpd != nil {
					t.Fatal(errUpd)
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"token_expired"}}`)),
				}, nil
			})

			rec := requestObservation(t, h, a.EnsureIndex(), rt)
			if rec.Code != http.StatusConflict {
				t.Fatalf("expected 409 credential_changed, got %d %s", rec.Code, rec.Body.String())
			}
			if exec.refreshCnt.Load() != 0 {
				t.Fatalf("refresh was called %d times despite %s mutation", exec.refreshCnt.Load(), mutation)
			}
		})
	}
}

func TestSubscriptionQuota401CodexAccountAliasBackfillVsAccountChange(t *testing.T) {
	resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
	okUsage := fmt.Sprintf(`{"plan_type":"prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":604800,"reset_at":%d}}}`, resetAt)

	cases := []struct {
		name           string
		initialMeta    map[string]any
		refreshedAcct  string
		wantStatusCode int
		wantRecovered  bool
	}{
		{
			name: "backfill account_id from chatgpt_account_id succeeds",
			initialMeta: map[string]any{
				"access_token":       "stale-plus",
				"refresh_token":      "rt-1",
				"chatgpt_account_id": "acct-same",
			},
			refreshedAcct:  "acct-same",
			wantStatusCode: http.StatusOK,
			wantRecovered:  true,
		},
		{
			name: "backfill account_id from id_token claim succeeds",
			initialMeta: map[string]any{
				"access_token":  "stale-plus",
				"refresh_token": "rt-2",
				"id_token":      makeManagementCodexIDToken("acct-jwt"),
			},
			refreshedAcct:  "acct-jwt",
			wantStatusCode: http.StatusOK,
			wantRecovered:  true,
		},
		{
			name: "genuine account change returns 409",
			initialMeta: map[string]any{
				"access_token":       "stale-plus",
				"refresh_token":      "rt-3",
				"chatgpt_account_id": "acct-old",
			},
			refreshedAcct:  "acct-different",
			wantStatusCode: http.StatusConflict,
			wantRecovered:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			exec := &customRefreshExecutor{
				provider: "codex",
				fn: func(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
					updated := auth.Clone()
					updated.Metadata["access_token"] = "fresh-pro"
					updated.Metadata["account_id"] = tc.refreshedAcct
					return updated, nil
				},
			}
			m.RegisterExecutor(exec)

			a, err := m.Register(context.Background(), &coreauth.Auth{
				ID:       t.Name(),
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Metadata: tc.initialMeta,
			})
			if err != nil {
				t.Fatal(err)
			}
			retry := 4 * time.Hour
			m.MarkResult(context.Background(), coreauth.Result{
				AuthID:          a.ID,
				Provider:        "codex",
				Model:           "gpt-6.2-sol",
				CredentialScope: true,
				RetryAfter:      &retry,
				Error:           &coreauth.Error{HTTPStatus: 429},
			})

			rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") == "Bearer stale-plus" {
					return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(okUsage))}, nil
			})
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rec := requestObservation(t, h, a.EnsureIndex(), rt)
			if rec.Code != tc.wantStatusCode {
				t.Fatalf("status=%d want %d body=%s", rec.Code, tc.wantStatusCode, rec.Body.String())
			}
			stored, _ := m.GetByID(a.ID)
			if tc.wantRecovered && (stored.Quota.Exceeded || stored.Unavailable) {
				t.Fatalf("expected cooldown cleared after alias backfill: unavailable=%v quota=%+v", stored.Unavailable, stored.Quota)
			}
			if !tc.wantRecovered {
				if !stored.Quota.Exceeded {
					t.Fatalf("expected cooldown preserved on account change")
				}
				if tok, _ := stored.Metadata["access_token"].(string); tok != "stale-plus" {
					t.Fatalf("stored access_token overwritten on wrong-account refresh: %q", tok)
				}
				if acct := coreauth.CodexEffectiveAccountID(stored); acct != "acct-old" {
					t.Fatalf("stored account_id overwritten on wrong-account refresh: %q", acct)
				}
			}
		})
	}
}

func TestSubscriptionQuota401HonorsTransientRefreshBackoff(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	exec := &customRefreshExecutor{
		provider: "codex",
		fn: func(_ context.Context, _ *coreauth.Auth) (*coreauth.Auth, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return nil, &coreauth.Error{Code: "upstream_unavailable", HTTPStatus: http.StatusServiceUnavailable, Message: "temporary failure"}
		},
	}
	m.RegisterExecutor(exec)

	a, err := m.Register(context.Background(), &coreauth.Auth{
		ID:               t.Name(),
		Provider:         "codex",
		Status:           coreauth.StatusActive,
		NextRefreshAfter: time.Now().Add(48 * time.Hour), // ordinary future expiry schedule must NOT block first 401
		Metadata: map[string]any{
			"access_token":  "stale-tok",
			"refresh_token": "rt-transient",
			"account_id":    "acct-1",
			"expired":       time.Now().Add(48 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
	var usageCalls atomic.Int32
	secondSaw401 := make(chan struct{})
	rt := subscriptionTransport(func(*http.Request) (*http.Response, error) {
		if usageCalls.Add(1) == 2 {
			close(secondSaw401)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})

	// Launch two concurrent quota 401 requests: first holds the refresh lock inside exec.Refresh,
	// second hits 401 and blocks on the refresh lock until release, then must honor backoff.
	var wg sync.WaitGroup
	wg.Add(2)
	rec1 := httptest.NewRecorder()
	rec2 := httptest.NewRecorder()
	secondDone := make(chan struct{})
	go func() {
		defer wg.Done()
		c, _ := gin.CreateTestContext(rec1)
		c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/credentials/quota", strings.NewReader(`{"auth_index":"`+a.EnsureIndex()+`"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
		h.ObserveSubscriptionQuota(c)
	}()
	<-started
	go func() {
		defer wg.Done()
		defer close(secondDone)
		c, _ := gin.CreateTestContext(rec2)
		c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/credentials/quota", strings.NewReader(`{"auth_index":"`+a.EnsureIndex()+`"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
		h.ObserveSubscriptionQuota(c)
	}()
	<-secondSaw401
	select {
	case <-secondDone:
		t.Fatal("second caller completed before first caller released the refresh lock")
	default:
	}
	close(release)
	wg.Wait()

	// A third sequential request while NextRefreshAfter is still in the future must also honor backoff.
	rec3 := requestObservation(t, h, a.EnsureIndex(), rt)
	if rec1.Code != http.StatusBadGateway || rec2.Code != http.StatusBadGateway || rec3.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on all three transient failures: %d %d %d", rec1.Code, rec2.Code, rec3.Code)
	}
	if exec.refreshCnt.Load() != 1 {
		t.Fatalf("refreshCnt = %d, want 1 (subsequent/concurrent callers bypassed transient backoff)", exec.refreshCnt.Load())
	}
}

func TestRefreshSubscriptionQuotaReturns409OnCredentialChangeDuringRetryGET(t *testing.T) {
	for _, retryStatus := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("retry_%d", retryStatus), func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			exec := &codexUpgradeRefreshExecutor{}
			m.RegisterExecutor(exec)

			a, err := m.Register(context.Background(), &coreauth.Auth{
				ID:       t.Name(),
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{
					"access_token":  "secret-stale-plus",
					"refresh_token": "secret-rt",
					"account_id":    "acct-1",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			retry := 4 * time.Hour
			m.MarkResult(context.Background(), coreauth.Result{
				AuthID:          a.ID,
				Provider:        "codex",
				Model:           "gpt-6.2-sol",
				CredentialScope: true,
				RetryAfter:      &retry,
				Error:           &coreauth.Error{HTTPStatus: 429},
			})

			resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
			rt := subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") == "Bearer secret-stale-plus" {
					return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
				}
				// Replace credential while the retry GET is in flight.
				cur, _ := m.GetByID(a.ID)
				replaced := cur.Clone()
				replaced.Metadata["access_token"] = "concurrent-replacement-token"
				if _, errUpd := m.Update(context.Background(), replaced); errUpd != nil {
					t.Fatal(errUpd)
				}
				body := fmt.Sprintf(`{"plan_type":"prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":604800,"reset_at":%d}}}`, resetAt)
				return &http.Response{StatusCode: retryStatus, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})

			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/refresh", strings.NewReader(`{"auth_index":"`+a.EnsureIndex()+`"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
			h.RefreshSubscriptionQuota(c)

			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"credential_changed"`) {
				t.Fatalf("expected 409 credential_changed when auth changed during retry GET (%d), got %d %s", retryStatus, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRefreshAuthFilesV8RedactsProviderErrorSecrets(t *testing.T) {
	const syntheticSecret = "tok-synthetic-upstream-secret-777"
	m := coreauth.NewManager(nil, nil, nil)
	exec := &customRefreshExecutor{
		provider: "codex",
		fn: func(_ context.Context, _ *coreauth.Auth) (*coreauth.Auth, error) {
			return nil, fmt.Errorf(`token refresh failed with status 400: {"error":"invalid_grant","secret":"%s"}`, syntheticSecret)
		},
	}
	m.RegisterExecutor(exec)

	_, err := m.Register(context.Background(), &coreauth.Auth{
		ID:       "codex-err.json",
		FileName: "codex-err.json",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "tok-1", "refresh_token": "rt-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)

	// Single credential refresh on v8 returns stable error code and never leaks raw body.
	recSingle := httptest.NewRecorder()
	cSingle, _ := gin.CreateTestContext(recSingle)
	cSingle.Set(ConfigV8ContextKey, true)
	cSingle.Request = httptest.NewRequest(http.MethodPost, "/v8/management/credentials/refresh", strings.NewReader(`{"name":"codex-err.json"}`))
	cSingle.Request.Header.Set("Content-Type", "application/json")
	h.RefreshAuthFiles(cSingle)
	if recSingle.Code != http.StatusInternalServerError || !strings.Contains(recSingle.Body.String(), `"credential_refresh_failed"`) || strings.Contains(recSingle.Body.String(), syntheticSecret) {
		t.Fatalf("v8 single refresh error response = %d %s", recSingle.Code, recSingle.Body.String())
	}

	// Bulk refresh on v8 also redacts raw error bodies.
	recAll := httptest.NewRecorder()
	cAll, _ := gin.CreateTestContext(recAll)
	cAll.Set(ConfigV8ContextKey, true)
	cAll.Request = httptest.NewRequest(http.MethodPost, "/v8/management/credentials/refresh?all=true", nil)
	h.RefreshAuthFiles(cAll)
	if recAll.Code != http.StatusOK || !strings.Contains(recAll.Body.String(), `"credential_refresh_failed"`) || strings.Contains(recAll.Body.String(), syntheticSecret) {
		t.Fatalf("v8 bulk refresh error response = %d %s", recAll.Code, recAll.Body.String())
	}
}

func TestSubscriptionQuota401SIWCOnlyRotationReturns502Not409(t *testing.T) {
	for _, endpoint := range []string{"observe", "cooldown_refresh"} {
		t.Run(endpoint, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			exec := &customRefreshExecutor{
				provider: "codex",
				fn: func(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
					updated := auth.Clone()
					// Rotate only SIWC access_token (bumping CredentialVersion) while outer access_token stays unchanged.
					updated.Metadata["siwc"] = map[string]any{
						"access_token":  "siwc-rotated",
						"refresh_token": "siwc-rt-rotated",
					}
					return updated, nil
				},
			}
			m.RegisterExecutor(exec)

			a, err := m.Register(context.Background(), &coreauth.Auth{
				ID:       t.Name(),
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{
					"access_token":  "unchanged-outer-token",
					"refresh_token": "outer-rt",
					"account_id":    "acct-1",
					"siwc": map[string]any{
						"access_token":  "siwc-old",
						"refresh_token": "siwc-rt-old",
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{}, m)
			rt := subscriptionTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"token_expired"}}`)),
				}, nil
			})

			var rec *httptest.ResponseRecorder
			if endpoint == "observe" {
				rec = requestObservation(t, h, a.EnsureIndex(), rt)
			} else {
				rec = httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/refresh", strings.NewReader(`{"auth_index":"`+a.EnsureIndex()+`"}`))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
				h.RefreshSubscriptionQuota(c)
			}
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("expected 502 after SIWC-only rotation on 401, got %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
