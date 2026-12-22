package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func readUsage(m *Manager, a *Auth, at time.Time, refresh bool, answer func() (string, error)) (SubscriptionReading, error) {
	return m.ReadSubscriptionUsage(context.Background(), a, SubscriptionReadOptions{Now: at, Refresh: refresh}, func(_ context.Context, a *Auth) (*Auth, []byte, error) {
		body, err := answer()
		return a, []byte(body), err
	})
}

func TestUsageReadingReuseAndBackoffWindows(t *testing.T) {
	m, a := uncooledSubscription(t, "claude", nil)
	calls := 0
	healthy := func() (string, error) { calls++; return string(subscriptionUsage(10, 10)), nil }
	limited := func() (string, error) {
		calls++
		return "", &SubscriptionQuotaError{Status: http.StatusTooManyRequests}
	}
	start := time.Now()
	for _, step := range []struct {
		after   time.Duration
		refresh bool
		answer  func() (string, error)
		calls   int
		stale   bool
	}{
		{0, false, healthy, 1, false},
		{29 * time.Second, true, healthy, 1, false},
		{31 * time.Second, true, healthy, 2, false},
		{2 * time.Minute, false, healthy, 2, false},
		{152 * time.Second, false, limited, 3, true},
		// "Retry-After: 0" still backs off, for forced reads too, and then doubles.
		{4 * time.Minute, true, limited, 3, true},
		{5 * time.Minute, false, limited, 4, true},
		{8 * time.Minute, true, healthy, 4, true},
		{10 * time.Minute, false, healthy, 5, false},
	} {
		reading, err := readUsage(m, a, start.Add(step.after), step.refresh, step.answer)
		if err != nil || calls != step.calls || reading.Stale != step.stale {
			t.Fatalf("at %v: calls=%d stale=%v err=%v, want calls=%d stale=%v", step.after, calls, reading.Stale, err, step.calls, step.stale)
		}
	}
}

func TestUsageReadingSurvivesTokenRenewalOnly(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(&mockOAuthErrorExecutor{id: "claude"})
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive, Metadata: map[string]any{"access_token": "access-1", "refresh_token": "refresh-1"}})
	if err != nil {
		t.Fatal(err)
	}
	limited := func() (string, error) { return "", &SubscriptionQuotaError{Status: http.StatusTooManyRequests} }
	start := time.Now()
	if _, err = readUsage(m, a, start, false, func() (string, error) { return string(subscriptionUsage(10, 10)), nil }); err != nil {
		t.Fatal(err)
	}
	renewed, err := m.refreshAuthForRequest(context.Background(), a.ID, "")
	if err != nil || authAccessToken(renewed) == "access-1" {
		t.Fatalf("renewal failed: %v", err)
	}
	if reading, errRead := readUsage(m, renewed, start.Add(3*time.Minute), false, limited); errRead != nil || !reading.Stale {
		t.Fatalf("renewed token lost the last reading: %+v %v", reading, errRead)
	}
	replaced := renewed.Clone()
	replaced.Metadata["access_token"], replaced.Metadata["refresh_token"] = "other", "other"
	if replaced, err = m.Update(context.Background(), replaced); err != nil {
		t.Fatal(err)
	}
	var failed *SubscriptionReadError
	if _, err = readUsage(m, replaced, start.Add(3*time.Minute), false, limited); !errors.As(err, &failed) || failed.UpstreamStatus != http.StatusTooManyRequests {
		t.Fatalf("new sign-in was shown the old account's reading: %v", err)
	}
}

func TestClaimDuringReadDiscardsPreResetNumbers(t *testing.T) {
	m, a := uncooledSubscription(t, "claude", nil)
	full := fmt.Sprintf(`{"five_hour":null,"seven_day":{"utilization":100,"resets_at":%q}}`, time.Now().Add(72*time.Hour).Format(time.RFC3339))
	calls := 0
	reading, err := readUsage(m, a, time.Now(), false, func() (string, error) {
		calls++
		if calls > 1 {
			return string(subscriptionUsage(0, 0)), nil
		}
		windows := m.BeginSubscriptionReset(a.ID, "g1")
		if _, errApply := m.ApplySubscriptionReset(context.Background(), a.ID, windows); errApply != nil {
			t.Error(errApply)
		}
		return full, nil
	})
	if err != nil || calls != 2 || string(reading.Body) == full {
		t.Fatalf("calls=%d err=%v body=%s, want a second read after the claim", calls, err, reading.Body)
	}
	if current, _ := m.GetByID(a.ID); current.Quota.Exceeded || current.Unavailable {
		t.Fatal("pre-reset reading cooled the seat after the claim")
	}
}

func TestUsageReadReleasesWaitersAfterPanic(t *testing.T) {
	m, a := uncooledSubscription(t, "claude", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := m.ReadSubscriptionUsage(ctx, a, SubscriptionReadOptions{}, func(context.Context, *Auth) (*Auth, []byte, error) { panic("boom") })
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("panicking read returned %v", err)
	}
}

func TestCancelledCallerDoesNotCancelTheSharedRead(t *testing.T) {
	m, a := uncooledSubscription(t, "claude", nil)
	started, release := make(chan struct{}), make(chan struct{})
	fetch := func(ctx context.Context, a *Auth) (*Auth, []byte, error) {
		close(started)
		<-release
		return a, subscriptionUsage(10, 10), ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan error, 1)
	go func() {
		_, err := m.ReadSubscriptionUsage(ctx, a, SubscriptionReadOptions{}, fetch)
		left <- err
	}()
	<-started
	cancel()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller that left got %v", err)
	}
	close(release)
	if _, err := readUsage(m, a, time.Now(), false, func() (string, error) { return "", errors.New("second provider read") }); err != nil {
		t.Fatal(err)
	}
}
