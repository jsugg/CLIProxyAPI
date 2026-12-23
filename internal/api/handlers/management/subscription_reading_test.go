package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type usageUpstream struct {
	calls  atomic.Int32
	answer func(*http.Request) (int, http.Header, string)
}

func (u *usageUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/oauth/usage" || r.URL.Path == "/backend-api/wham/usage" {
		u.calls.Add(1)
	}
	status, header, body := u.answer(r)
	if status == 0 {
		return nil, errors.New("offline")
	}
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func usageHandler(t *testing.T, provider string) (*Handler, *coreauth.Manager, *coreauth.Auth) {
	t.Helper()
	m := coreauth.NewManager(nil, nil, nil)
	a, err := m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: provider, Status: coreauth.StatusActive, Metadata: map[string]any{
		"access_token": "secret-access", "refresh_token": "secret-refresh", "account_id": "acct", "expired": time.Now().Add(time.Hour).Format(time.RFC3339),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return NewHandlerWithoutConfigFilePath(&config.Config{}, m), m, a
}

func postManagement(t *testing.T, serve gin.HandlerFunc, rt http.RoundTripper, payload any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Set(ConfigV8ContextKey, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", rt))
	serve(c)
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("credential leaked: %s", rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response %d %q: %v", rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

func claudeUsage(used int) string {
	return fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":%d,"resets_at":%q},"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_total":1,"resets_left":1,"clears":["five_hour","seven_day"]}]}}`, used, time.Now().Add(72*time.Hour).UTC().Format(time.RFC3339))
}

func TestQuotaReadingIsSharedAndKeepsLastKnownNumbers(t *testing.T) {
	h, _, a := usageHandler(t, "claude")
	limited := atomic.Bool{}
	up := &usageUpstream{answer: func(*http.Request) (int, http.Header, string) {
		if limited.Load() {
			return 429, http.Header{"Retry-After": {"0"}}, `{"error":"private"}`
		}
		time.Sleep(20 * time.Millisecond)
		return 200, nil, claudeUsage(40)
	}}
	index := a.EnsureIndex()
	observe := func(refresh bool) (int, map[string]any) {
		return postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": index, "refresh": refresh})
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if code, body := observe(false); code != 200 || body["stale"] != false {
				t.Errorf("shared read = %d %v", code, body)
			}
		})
	}
	wg.Wait()
	code, first := observe(true)
	if code != 200 || up.calls.Load() != 1 {
		t.Fatalf("status %d after %d provider reads, want one shared read", code, up.calls.Load())
	}
	if grants, _ := first["reset_grants"].(map[string]any); grants["eligible"] != true {
		t.Fatalf("reset_grants = %v, want the raw block", first["reset_grants"])
	}

	// The usage api-call other clients make is answered from the same reading.
	code, call := postManagement(t, h.APICall, up, map[string]any{"authIndex": a.EnsureIndex(), "method": "GET", "url": "https://api.anthropic.com/api/oauth/usage", "header": map[string]string{"Authorization": "Bearer $TOKEN$"}})
	if code != 200 || call["status_code"] != float64(200) || !strings.Contains(fmt.Sprint(call["body"]), `"utilization":40`) || up.calls.Load() != 1 {
		t.Fatalf("api-call = %d %v after %d reads", code, call, up.calls.Load())
	}
}

func TestQuotaReadFailureReportsRetryAndStaleReading(t *testing.T) {
	h, m, a := usageHandler(t, "claude")
	status := 200
	up := &usageUpstream{answer: func(*http.Request) (int, http.Header, string) {
		return status, http.Header{"Retry-After": {"2975"}}, claudeUsage(40)
	}}
	read := func(at time.Time) (coreauth.SubscriptionReading, error) {
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(up))
		return m.ReadSubscriptionUsage(ctx, a, coreauth.SubscriptionReadOptions{Refresh: true, Now: at}, func(ctx context.Context, a *coreauth.Auth) (*coreauth.Auth, []byte, error) {
			response, err := up.RoundTrip(httptest.NewRequest("GET", "https://api.anthropic.com/api/oauth/usage", nil))
			if err != nil {
				return a, nil, err
			}
			body, _ := io.ReadAll(response.Body)
			if response.StatusCode != 200 {
				return a, nil, &coreauth.SubscriptionQuotaError{Status: response.StatusCode, RetryAfter: 2975 * time.Second}
			}
			return a, body, nil
		})
	}
	start := time.Now().Add(-time.Minute)
	if _, err := read(start); err != nil {
		t.Fatal(err)
	}
	status = 429
	if reading, err := read(start.Add(time.Minute)); err != nil || !reading.Stale || reading.UpstreamStatus != 429 {
		t.Fatalf("failed refresh = %+v %v, want the previous reading marked stale", reading, err)
	}
	code, body := postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": a.EnsureIndex(), "refresh": true})
	retry, errParse := time.Parse(time.RFC3339, fmt.Sprint(body["retry_at"]))
	if code != 200 || body["stale"] != true || body["upstream_status"] != float64(429) || errParse != nil || time.Until(retry) < 45*time.Minute || up.calls.Load() != 2 {
		t.Fatalf("stale reading = %d %v after %d reads", code, body, up.calls.Load())
	}
	// Recorders must not store old numbers as a new sample.
	_, call := postManagement(t, h.APICall, up, map[string]any{"authIndex": a.EnsureIndex(), "method": "GET", "url": "https://api.anthropic.com/api/oauth/usage", "header": map[string]string{"Authorization": "Bearer $TOKEN$"}})
	if call["status_code"] != float64(429) || up.calls.Load() != 2 {
		t.Fatalf("api-call during backoff = %v after %d reads", call, up.calls.Load())
	}

	// A new sign-in never sees the previous account's numbers or its backoff.
	replaced := a.Clone()
	replaced.Metadata["access_token"], replaced.Metadata["refresh_token"] = "secret-access-2", "secret-refresh-2"
	if _, err := m.Update(context.Background(), replaced); err != nil {
		t.Fatal(err)
	}
	code, body = postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": a.EnsureIndex()})
	if code != 502 || body["error"] != "quota_read_failed" || body["upstream_status"] != float64(429) || body["retry_at"] == nil || up.calls.Load() != 3 {
		t.Fatalf("new grant = %d %v after %d reads", code, body, up.calls.Load())
	}
}

func TestClaimedResetReleasesSeatEvenWhenUsageIsRateLimited(t *testing.T) {
	const org = "11111111-1111-1111-1111-111111111111"
	for _, tc := range []struct {
		provider, model, url, data, result string
		usage                              func() string
		confirmed                          bool
	}{
		{"claude", "claude-opus-5-5", "https://api.anthropic.com/api/organizations/" + org + "/reset_rate_limits", `{"program":"cedar_ember","grant_id":"g1","request_id":"r1"}`, `{"result":"reset"}`, func() string { return claudeUsage(100) }, true},
		{"claude", "claude-opus-5-5", "https://api.anthropic.com/api/organizations/" + org + "/reset_rate_limits", `{"program":"cedar_ember","grant_id":"g1","request_id":"r1"}`, `{"result":"cooldown"}`, func() string { return claudeUsage(100) }, false},
		{"codex", "gpt-6.1-sol", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume", `{"redeem_request_id":"r1"}`, `{"code":"reset"}`, func() string {
			return fmt.Sprintf(`{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"reset_at":%d}}}`, time.Now().Add(72*time.Hour).Unix())
		}, true},
	} {
		t.Run(tc.provider+tc.result, func(t *testing.T) {
			h, m, a := usageHandler(t, tc.provider)
			limited := false
			up := &usageUpstream{answer: func(r *http.Request) (int, http.Header, string) {
				if limited {
					return 429, nil, `{}`
				}
				return 200, nil, tc.usage()
			}}
			index := a.EnsureIndex()
			if code, _ := postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": index}); code != 200 {
				t.Fatalf("first read = %d", code)
			}
			if stored, _ := m.GetByID(a.ID); !stored.Quota.Exceeded {
				t.Fatal("exhausted seat was not cooled")
			}

			// A local server stands in for the provider's claim endpoint.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !strings.HasSuffix(tc.url, r.URL.Path) {
					t.Errorf("unexpected claim %s %s", r.Method, r.URL)
				}
				_, _ = io.WriteString(w, tc.result)
			}))
			defer server.Close()
			original := http.DefaultTransport
			defer func() { http.DefaultTransport = original }()
			http.DefaultTransport = &http.Transport{DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}}
			limited = true
			if code, call := postManagement(t, h.APICall, up, map[string]any{"authIndex": index, "method": "POST", "url": tc.url, "header": map[string]string{"Authorization": "Bearer $TOKEN$"}, "data": tc.data}); code != 200 || call["body"] != tc.result {
				t.Fatalf("claim = %d %v", code, call)
			}

			if stored, _ := m.GetByID(a.ID); stored.Quota.Exceeded == tc.confirmed || stored.Unavailable == tc.confirmed {
				t.Fatalf("cooled=%v after claim, confirmed=%v", stored.Quota.Exceeded, tc.confirmed)
			}
			code, body := postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": index})
			if code != 502 || body["upstream_status"] != float64(429) {
				t.Fatalf("read after claim = %d %v, must not show pre-reset numbers", code, body)
			}
			if tc.confirmed {
				code, body = postManagement(t, h.RefreshSubscriptionQuota, up, map[string]any{"auth_index": index})
				if code != 200 || body["recovered"] != true {
					t.Fatalf("cooldown refresh after a confirmed claim = %d %v", code, body)
				}
			}
		})
	}
}

func TestSubscriptionResetClaimMatchesOnlyClaimRequests(t *testing.T) {
	claude, codex := &coreauth.Auth{Provider: "claude"}, &coreauth.Auth{Provider: "codex"}
	const claim = "https://api.anthropic.com/api/organizations/org/reset_rate_limits"
	for _, tc := range []struct {
		auth        *coreauth.Auth
		method, url string
		want        bool
	}{
		{claude, "POST", claim, true},
		{claude, "GET", claim, false},
		{codex, "POST", claim, false},
		{nil, "POST", claim, false},
		{claude, "POST", "https://api.anthropic.com.evil.test/api/organizations/org/reset_rate_limits", false},
		{claude, "POST", "https://api.anthropic.com/api/organizations/a/b/reset_rate_limits", false},
		{claude, "POST", "https://api.anthropic.com/api/organizations/org/reset_rate_limits/x", false},
		{codex, "POST", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume", true},
		{codex, "POST", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits", false},
	} {
		if _, got := subscriptionResetClaim(tc.auth, tc.method, tc.url, "{}"); got != tc.want {
			t.Errorf("%s %s = %v, want %v", tc.method, tc.url, got, tc.want)
		}
	}
}

func TestSignInRequiredIsExplicit(t *testing.T) {
	h, m, a := usageHandler(t, "claude")
	since := time.Now().Add(-9 * 24 * time.Hour).UTC().Truncate(time.Second)
	dead := a.Clone()
	dead.RequiresSignIn, dead.RenewalEventAt = true, since
	dead.RefreshError = &coreauth.Error{Code: "invalid_grant", Message: "invalid_grant", HTTPStatus: 400}
	dead.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	if entry := h.buildAuthFileEntryLocked(func() *coreauth.Auth {
		d := dead.Clone()
		d.Attributes = map[string]string{"runtime_only": "true"}
		return d
	}(), authFileQuotaContext{v8: true}); entry["sign_in_required_since"] != since.Format(time.RFC3339) {
		t.Fatalf("sign_in_required_since = %v, want %v", entry["sign_in_required_since"], since)
	}
	m.Remove(context.Background(), a.ID)
	if _, err := m.Register(context.Background(), dead); err != nil {
		t.Fatal(err)
	}
	up := &usageUpstream{answer: func(*http.Request) (int, http.Header, string) { return 200, nil, claudeUsage(1) }}
	code, body := postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": a.EnsureIndex()})
	if code != 400 || body["error"] != "sign_in_required" || up.calls.Load() != 0 {
		t.Fatalf("dead credential = %d %v after %d reads", code, body, up.calls.Load())
	}
}

func TestRefusedRenewalKeepsQuotaReadableWhileAccessWorks(t *testing.T) {
	read := func(status int) (int, map[string]any) {
		h, m, a := usageHandler(t, "claude")
		refused := a.Clone()
		refused.RequiresSignIn, refused.RenewalEventAt = true, time.Now()
		refused.RefreshError = &coreauth.Error{Code: "invalid_grant", Message: "invalid_grant", HTTPStatus: 400}
		m.Remove(context.Background(), a.ID)
		if _, err := m.Register(context.Background(), refused); err != nil {
			t.Fatal(err)
		}
		up := &usageUpstream{answer: func(*http.Request) (int, http.Header, string) { return status, nil, claudeUsage(1) }}
		return postManagement(t, h.ObserveSubscriptionQuota, up, map[string]any{"auth_index": a.EnsureIndex()})
	}
	if code, body := read(200); code != 200 || body["quota"] == nil || body["reset_grants"] == nil {
		t.Fatalf("working access token = %d %v, want quota and resets", code, body)
	}
	if code, body := read(401); code != 400 || body["error"] != "sign_in_required" {
		t.Fatalf("rejected access token = %d %v, want sign_in_required", code, body)
	}
}

func TestSignInEndIsListed(t *testing.T) {
	h, _, a := usageHandler(t, "claude")
	a.Attributes = map[string]string{"runtime_only": "true"}
	if entry := h.buildAuthFileEntryLocked(a, authFileQuotaContext{v8: true}); entry["sign_in_expires_at"] != nil {
		t.Fatalf("sign_in_expires_at = %v without a known end", entry["sign_in_expires_at"])
	}
	a.Metadata["sign_in_expires_at"] = "2027-01-01T00:00:00-03:00"
	if entry := h.buildAuthFileEntryLocked(a, authFileQuotaContext{v8: true}); entry["sign_in_expires_at"] != "2027-01-01T03:00:00Z" {
		t.Fatalf("sign_in_expires_at = %v", entry["sign_in_expires_at"])
	}
}
