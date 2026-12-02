package management

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
