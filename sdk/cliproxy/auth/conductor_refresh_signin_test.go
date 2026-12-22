package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

const genericInvalidGrant = `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}`

func deadGrantFixture(t *testing.T, expiry time.Time) (*Manager, *mockOAuthErrorExecutor, string) {
	t.Helper()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &mockOAuthErrorExecutor{id: "claude", errToReturn: errors.New(genericInvalidGrant)}
	m.RegisterExecutor(exec)
	if _, err := m.Register(context.Background(), &Auth{
		ID: t.Name(), Provider: "claude", Status: StatusActive,
		Metadata: map[string]any{"access_token": "access-1", "refresh_token": "refresh-1", "expired": expiry.Format(time.RFC3339)},
	}); err != nil {
		t.Fatal(err)
	}
	return m, exec, t.Name()
}

func TestRepeatedInvalidGrantWithExpiredTokenRequiresSignIn(t *testing.T) {
	expiry := time.Now().Add(-9 * 24 * time.Hour).Truncate(time.Second)
	m, exec, id := deadGrantFixture(t, expiry)

	for attempt := 1; attempt < invalidGrantSignInThreshold; attempt++ {
		_, _ = m.refreshAuthForRequest(context.Background(), id, "")
		if a, _ := m.GetByID(id); a.RequiresSignIn || !a.SignInRequiredSince().IsZero() {
			t.Fatalf("attempt %d already demanded a sign-in", attempt)
		}
	}
	_, _ = m.refreshAuthForRequest(context.Background(), id, "")

	a, _ := m.GetByID(id)
	if !a.RequiresSignIn || !hasUnauthorizedAuthFailure(a) || a.RefreshError == nil || a.RefreshError.Retryable {
		t.Fatalf("dead grant still looks recoverable: requires=%v status=%q error=%+v", a.RequiresSignIn, a.StatusMessage, a.RefreshError)
	}
	if got := a.SignInRequiredSince(); !got.Equal(expiry) {
		t.Fatalf("SignInRequiredSince() = %v, want the token expiry %v that no refresh followed", got, expiry)
	}
	_, _ = m.refreshAuthForRequest(context.Background(), id, "")
	if calls := int(exec.refreshCalls.Load()); calls != invalidGrantSignInThreshold {
		t.Fatalf("dead grant was submitted %d times, want %d", calls, invalidGrantSignInThreshold)
	}

	replacement := a.Clone()
	replacement.Metadata["access_token"], replacement.Metadata["refresh_token"] = "access-2", "refresh-2"
	replacement.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	if _, err := m.Update(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	if a, _ = m.GetByID(id); a.RequiresSignIn || a.Unavailable || !a.SignInRequiredSince().IsZero() {
		t.Fatalf("new sign-in did not clear the old failure: %+v", a)
	}
}

func TestInvalidGrantKeepsServingUntilTokenExpires(t *testing.T) {
	m, _, id := deadGrantFixture(t, time.Now().Add(time.Hour))
	started := time.Now()
	for range invalidGrantSignInThreshold + 1 {
		_, _ = m.refreshAuthForRequest(context.Background(), id, "")
	}
	a, _ := m.GetByID(id)
	if a.RequiresSignIn || a.Unavailable {
		t.Fatalf("working access token was taken out of service: requires=%v unavailable=%v", a.RequiresSignIn, a.Unavailable)
	}

	m.mu.Lock()
	m.auths[id].Metadata["expired"] = time.Now().Add(-time.Second).Format(time.RFC3339)
	m.auths[id].NextRefreshAfter = time.Time{}
	m.mu.Unlock()
	_, _ = m.refreshAuthForRequest(context.Background(), id, "")
	if a, _ = m.GetByID(id); !a.RequiresSignIn {
		t.Fatal("expired token with a rejected grant did not demand a sign-in")
	}
	if since := a.SignInRequiredSince(); since.Before(started.Add(-2*time.Second)) || since.After(time.Now()) {
		t.Fatalf("SignInRequiredSince() = %v, want the first rejection", since)
	}
}

func TestRejectedAccessTokenWithInvalidGrantRequiresSignIn(t *testing.T) {
	m, _, id := deadGrantFixture(t, time.Now().Add(time.Hour))
	_, _ = m.refreshAuthForRequest(context.Background(), id, "access-1")
	a, _ := m.GetByID(id)
	if !hasUnauthorizedAuthFailure(a) || !a.RequiresSignIn {
		t.Fatalf("both tokens rejected but requires_sign_in=%v", a.RequiresSignIn)
	}
}

func TestTransientRefreshFailureRestartsInvalidGrantCount(t *testing.T) {
	m, exec, id := deadGrantFixture(t, time.Now().Add(-time.Hour))
	for range invalidGrantSignInThreshold - 1 {
		_, _ = m.refreshAuthForRequest(context.Background(), id, "")
	}
	exec.errToReturn = &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}
	_, _ = m.refreshAuthForRequest(context.Background(), id, "")
	exec.errToReturn = errors.New(genericInvalidGrant)
	_, _ = m.refreshAuthForRequest(context.Background(), id, "")
	if a, _ := m.GetByID(id); a.RequiresSignIn {
		t.Fatal("non-consecutive rejections were counted together")
	}
}

type blockingRefreshExecutor struct {
	mockOAuthErrorExecutor
	rotated, release chan struct{}
}

func (e *blockingRefreshExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	close(e.rotated)
	<-e.release
	a.Metadata["access_token"], a.Metadata["refresh_token"] = "access-2", "refresh-2"
	return a, nil
}

func TestWaitForRefreshesCoversRotationUntilSaved(t *testing.T) {
	m := NewManager(nil, nil, nil)
	exec := &blockingRefreshExecutor{mockOAuthErrorExecutor{id: "claude"}, make(chan struct{}), make(chan struct{})}
	m.RegisterExecutor(exec)
	if _, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Metadata: map[string]any{"access_token": "access-1", "refresh_token": "refresh-1"}}); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = m.refreshAuthForRequest(context.Background(), t.Name(), "") }()
	<-exec.rotated

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.WaitForRefreshes(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForRefreshes() = %v while a rotated token was unsaved", err)
	}
	close(exec.release)
	if err := m.WaitForRefreshes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a, _ := m.GetByID(t.Name()); authRefreshToken(a) != "refresh-2" {
		t.Fatalf("refresh token = %q after wait, want the rotated one", authRefreshToken(a))
	}
}

type flakyGrantStore struct {
	mu     sync.Mutex
	failed bool
	saved  string
}

func (s *flakyGrantStore) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *flakyGrantStore) Delete(context.Context, string) error  { return nil }
func (s *flakyGrantStore) Save(_ context.Context, a *Auth) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return "", errors.New("no space left on device")
	}
	s.saved = authRefreshToken(a)
	return "", nil
}

func (s *flakyGrantStore) set(failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = failed
}

func TestRenewedGrantIsSavedAfterAFailedWrite(t *testing.T) {
	store := &flakyGrantStore{}
	m := NewManager(store, nil, nil)
	exec := &blockingRefreshExecutor{mockOAuthErrorExecutor{id: "claude"}, make(chan struct{}), make(chan struct{})}
	close(exec.release)
	m.RegisterExecutor(exec)
	path := filepath.Join(t.TempDir(), "claude.json")
	onDisk := []byte(`{"type":"claude","access_token":"access-1","refresh_token":"refresh-1"}`)
	if err := os.WriteFile(path, onDisk, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive, Metadata: map[string]any{"type": "claude", "access_token": "access-1", "refresh_token": "refresh-1"}}); err != nil {
		t.Fatal(err)
	}
	store.set(true)
	if _, err := m.refreshAuthForRequest(context.Background(), t.Name(), ""); err != nil {
		t.Fatal(err)
	}

	// Reloading the file, which still has the spent token, must not undo the renewal.
	snapshot := &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive, Metadata: map[string]any{"type": "claude", "access_token": "access-1", "refresh_token": "refresh-1"}}
	snapshot.BindFileSnapshot(path, onDisk)
	if _, err := m.Update(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if a, _ := m.GetByID(t.Name()); authRefreshToken(a) != "refresh-2" {
		t.Fatalf("file reload restored the spent token %q", authRefreshToken(a))
	}

	if err := m.WaitForRefreshes(context.Background()); err == nil {
		t.Fatal("shutdown reported an unsaved credential as saved")
	}
	store.set(false)
	if err := m.WaitForRefreshes(context.Background()); err != nil || store.saved != "refresh-2" {
		t.Fatalf("saved %q, err %v; want the renewed grant", store.saved, err)
	}
	if _, pending := m.unsavedGrants.Load(t.Name()); pending {
		t.Fatal("saved grant is still queued")
	}
}
