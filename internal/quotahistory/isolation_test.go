package quotahistory

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func TestOneBadAccountDoesNotFailThePoll(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	started := now
	var mu sync.Mutex
	probes := map[string]int{}
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v8/management/credentials" {
			_, _ = w.Write([]byte(`{"files":[
				{"provider":"codex","auth_index":"good","disabled":false},
				{"provider":"codex","auth_index":"limited","disabled":false},
				{"provider":"claude","auth_index":"dead","disabled":false,"requires_sign_in":true},
				{"provider":"codex","auth_index":"person@example.com","disabled":false}]}`))
			return
		}
		var req probeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		probes[req.AuthIndex]++
		mu.Unlock()
		if req.AuthIndex == "limited" {
			_ = json.NewEncoder(w).Encode(probeResponse{StatusCode: 429, Body: `{}`})
			return
		}
		_ = json.NewEncoder(w).Encode(probeResponse{StatusCode: 200, Body: `{"rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_at":1798000000}}}`})
	}))
	defer native.Close()
	s := openTestStore(t)
	c, err := NewCollector(s, native.URL, "secret", Options{Now: func() time.Time { return now }, Jitter: func(time.Duration) time.Duration { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err = c.Poll(context.Background()); err != nil {
			t.Fatalf("one bad account failed the poll: %v", err)
		}
		status := c.Status()
		if status.Stale || status.ConsecutiveFailures != 0 || status.LastError != nil || status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(now) {
			t.Fatalf("status = %+v", status)
		}
		codes := map[string]string{}
		for _, account := range status.FailingAccounts {
			codes[account.AuthIndex] = account.Code
			if !account.Since.Equal(started) {
				t.Fatalf("%s failing since %v, want %v", account.AuthIndex, account.Since, started)
			}
		}
		if len(codes) != 3 || codes["limited"] != "upstream_http_429" || codes["dead"] != "sign_in_required" || codes[""] != "credential_index_invalid" {
			t.Fatalf("failing accounts = %v", codes)
		}
		now = now.Add(PollInterval)
	}
	if probes["good"] != 5 || probes["dead"] != 0 || probes["limited"] >= 5 {
		t.Fatalf("probes = %v", probes)
	}
}
