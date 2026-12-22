package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	subscriptionReadingFresh   = 2 * time.Minute
	subscriptionReadingMinimum = 30 * time.Second
	subscriptionReadTimeout    = time.Minute
	subscriptionReadBackoffMax = 15 * time.Minute
)

// SubscriptionQuotaError contains no upstream body or credential material.
type SubscriptionQuotaError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *SubscriptionQuotaError) Error() string { return "subscription quota read failed" }

// SubscriptionFetch performs one provider read. It returns the credential
// snapshot the reading belongs to, which differs from its argument after a renewal.
type SubscriptionFetch func(context.Context, *Auth) (*Auth, []byte, error)

// SubscriptionReadOptions selects how recent a shared reading must be.
type SubscriptionReadOptions struct {
	// Refresh asks for a new read, at most once per 30 seconds.
	Refresh bool
	// Now overrides the clock when set.
	Now time.Time
}

// SubscriptionReading is one provider reading shared by every caller.
type SubscriptionReading struct {
	Auth       *Auth
	Body       []byte
	ObservedAt time.Time
	// Recovered reports whether this reading released a routing cooldown.
	Recovered bool
	// SaveError reports a routing change that could not be persisted.
	SaveError error
	// Stale marks a reading that a later attempt failed to replace.
	Stale          bool
	UpstreamStatus int
	RetryAt        time.Time
}

// SubscriptionReadError reports a failed read with no earlier reading to return.
type SubscriptionReadError struct {
	Cause          error
	UpstreamStatus int
	RetryAt        time.Time
}

func (e *SubscriptionReadError) Error() string { return e.Cause.Error() }
func (e *SubscriptionReadError) Unwrap() error { return e.Cause }

type subscriptionReadCall struct {
	auth      *Auth
	done      chan struct{}
	reading   SubscriptionReading
	err       error
	discarded bool
}

type subscriptionReadEntry struct {
	mu   sync.Mutex
	call *subscriptionReadCall
	// generation changes when a reset is claimed, so a read already on the wire
	// cannot be stored or returned afterwards.
	generation uint64
	claimedAt  time.Time
	auth       *Auth
	reading    SubscriptionReading
	failure    *SubscriptionReadError
	failures   int
}

// SameSubscriptionGrant treats renewed tokens of one sign-in as the same grant.
func SameSubscriptionGrant(a, b *Auth) bool {
	if a == nil || b == nil || a.ID != b.ID || a.Provider != b.Provider || a.RegistrationEpoch != b.RegistrationEpoch || !sameCodexAccountScope(a, b) {
		return false
	}
	return SubscriptionGrantKey(a) == SubscriptionGrantKey(b)
}

// SubscriptionGrantKey identifies the sign-in behind a credential. It survives
// token renewal and changes when the credential is replaced.
func SubscriptionGrantKey(a *Auth) string {
	if a == nil {
		return ""
	}
	if a.Provider == "claude" || a.Provider == "codex" {
		if a.AdoptedGrantHash != "" {
			return a.AdoptedGrantHash
		}
		return AuthGrantFingerprint(a)
	}
	// Other providers keep one refresh token while their access token rotates.
	project := authMetadataString(a, "project_id") + "\x00" + authMetadataString(a, "projectId")
	return OAuthGrantFingerprint("", authRefreshToken(a), project, authMetadataString(a, "account_id"))
}

func (m *Manager) subscriptionReadEntry(id string) *subscriptionReadEntry {
	value, _ := m.subscriptionReads.LoadOrStore(id, &subscriptionReadEntry{})
	return value.(*subscriptionReadEntry)
}

// ReadSubscriptionUsage returns the shared usage reading for a credential.
// Concurrent callers join one provider request, recent readings are reused, and
// a provider's retry time is honored for every caller. A fresh reading updates
// routing cooldowns before it is returned.
func (m *Manager) ReadSubscriptionUsage(ctx context.Context, a *Auth, opts SubscriptionReadOptions, fetch SubscriptionFetch) (SubscriptionReading, error) {
	if m == nil || a == nil || fetch == nil {
		return SubscriptionReading{}, errors.New("subscription quota unsupported")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	entry := m.subscriptionReadEntry(a.ID)
	for {
		if errContext := ctx.Err(); errContext != nil {
			return SubscriptionReading{}, errContext
		}
		entry.mu.Lock()
		call := entry.call
		if call == nil {
			if reading, err, ok := entry.reuseLocked(a, now, opts.Refresh); ok {
				entry.mu.Unlock()
				return reading, err
			}
			call = &subscriptionReadCall{auth: a, done: make(chan struct{})}
			entry.call = call
			// A closed dashboard tab must not cancel the read other callers share.
			go m.runSubscriptionRead(context.WithoutCancel(ctx), entry, call, entry.generation, now, fetch)
		}
		entry.mu.Unlock()
		select {
		case <-ctx.Done():
			return SubscriptionReading{}, ctx.Err()
		case <-call.done:
		}
		if !call.discarded && SameSubscriptionGrant(call.auth, a) {
			return call.reading, call.err
		}
		if current, ok := m.GetByID(a.ID); !ok || !SameSubscriptionGrant(current, a) {
			return SubscriptionReading{}, ErrStaleSubscriptionObservation
		} else {
			// A reset claimed meanwhile changed routing state; read again from here.
			a = current
		}
	}
}

func (e *subscriptionReadEntry) reuseLocked(a *Auth, now time.Time, refresh bool) (SubscriptionReading, error, bool) {
	if !SameSubscriptionGrant(e.auth, a) {
		e.auth, e.reading, e.failure, e.failures = nil, SubscriptionReading{}, nil, 0
		return SubscriptionReading{}, nil, false
	}
	if e.failure != nil {
		if e.failure.RetryAt.After(now) {
			reading, err := e.failedLocked()
			return reading, err, true
		}
		return SubscriptionReading{}, nil, false
	}
	limit := subscriptionReadingFresh
	if refresh {
		limit = subscriptionReadingMinimum
	}
	return e.reading, nil, e.reading.Body != nil && now.Sub(e.reading.ObservedAt) < limit
}

func (e *subscriptionReadEntry) failedLocked() (SubscriptionReading, error) {
	if e.reading.Body == nil {
		return SubscriptionReading{}, e.failure
	}
	reading := e.reading
	reading.Stale, reading.Recovered, reading.SaveError = true, false, nil
	reading.UpstreamStatus, reading.RetryAt = e.failure.UpstreamStatus, e.failure.RetryAt
	return reading, nil
}

func (m *Manager) runSubscriptionRead(ctx context.Context, entry *subscriptionReadEntry, call *subscriptionReadCall, generation uint64, now time.Time, fetch SubscriptionFetch) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionReadTimeout)
	defer cancel()
	started := time.Now()
	used, err := call.auth, errors.New("subscription usage read ended early")
	var reading SubscriptionReading
	// Waiters must be released even if the read panics or its goroutine exits.
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("subscription usage read panicked: %v", recovered)
			err = errors.New("subscription usage read panicked")
		}
		entry.finish(call, generation, used, reading, err, now.Add(time.Since(started)).UTC())
	}()
	fetched, body, errFetch := fetch(ctx, call.auth)
	if fetched != nil {
		used = fetched
	}
	err = errFetch
	if err == nil {
		var object map[string]json.RawMessage
		if json.Unmarshal(body, &object) != nil || object == nil {
			err = errors.New("invalid subscription observation")
		}
	}
	reading = SubscriptionReading{Auth: used, Body: body, ObservedAt: now.Add(time.Since(started)).UTC()}
	if err == nil && (used.Provider == "claude" || used.Provider == "codex" || used.Provider == "copilot") {
		var errReconcile error
		reading.Recovered, errReconcile = m.ReconcileCredentialQuotaObservation(ctx, used, body)
		if errors.Is(errReconcile, ErrStaleSubscriptionObservation) {
			err = errReconcile
		} else {
			reading.SaveError = errReconcile
		}
	}
}

func (e *subscriptionReadEntry) finish(call *subscriptionReadCall, generation uint64, used *Auth, reading SubscriptionReading, err error, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer close(call.done)
	e.call = nil
	var final interface{ SubscriptionReadFinal() bool }
	switch {
	case e.generation != generation:
		call.discarded = true
		// The provider's rate limit outlives the claim; its numbers do not.
		if upstream := (*SubscriptionQuotaError)(nil); errors.As(err, &upstream) {
			e.recordFailureLocked(used, err, at)
		}
	case err == nil:
		call.auth = used
		e.auth, e.reading, e.failure, e.failures = used, reading, nil, 0
		call.reading = reading
	case errors.Is(err, ErrStaleSubscriptionObservation), errors.As(err, &final) && final.SubscriptionReadFinal():
		call.err = err
	default:
		if !SameSubscriptionGrant(e.auth, used) {
			e.reading, e.failures = SubscriptionReading{}, 0
		}
		call.auth = used
		e.recordFailureLocked(used, err, at)
		call.reading, call.err = e.failedLocked()
	}
}

func (e *subscriptionReadEntry) recordFailureLocked(a *Auth, err error, at time.Time) {
	failure := &SubscriptionReadError{Cause: err}
	delay := subscriptionReadingMinimum
	var upstream *SubscriptionQuotaError
	if errors.As(err, &upstream) {
		failure.UpstreamStatus = upstream.Status
		if upstream.Status == http.StatusTooManyRequests {
			// The usage endpoint can answer 429 with "Retry-After: 0" for minutes.
			delay = subscriptionReadingFresh
		}
	}
	delay = min(delay<<min(e.failures, 5), subscriptionReadBackoffMax)
	if upstream != nil && upstream.RetryAfter > delay {
		delay = upstream.RetryAfter
	}
	failure.RetryAt = at.Add(delay).Truncate(time.Second)
	e.auth, e.failure = a, failure
	e.failures++
}

// BeginSubscriptionReset drops the shared reading before a reset claim is sent,
// because the outcome of a claim can be lost. It returns the usage windows the
// last reading listed for that grant, or nil when unknown.
func (m *Manager) BeginSubscriptionReset(id, grantID string) []string {
	if m == nil {
		return nil
	}
	entry := m.subscriptionReadEntry(id)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	windows := claudeResetWindows(entry.reading.Body, grantID)
	entry.claimedAt = time.Now()
	entry.dropLocked()
	return windows
}

// DropSubscriptionReading makes the next caller read usage again, unless the
// provider's retry time forbids it.
func (m *Manager) DropSubscriptionReading(id string) {
	if m == nil {
		return
	}
	entry := m.subscriptionReadEntry(id)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.dropLocked()
}

func (e *subscriptionReadEntry) dropLocked() {
	e.generation++
	e.reading = SubscriptionReading{}
}

// SubscriptionResetClaimedSince reports whether a reset was claimed recently.
func (m *Manager) SubscriptionResetClaimedSince(id string, since time.Time) bool {
	if m == nil {
		return false
	}
	entry := m.subscriptionReadEntry(id)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.claimedAt.After(since)
}

func claudeResetWindows(body []byte, grantID string) []string {
	var payload struct {
		Block struct {
			Grants []struct {
				ID     string   `json:"id"`
				Clears []string `json:"clears"`
			} `json:"grants"`
		} `json:"cedar_ember"`
	}
	if grantID == "" || json.Unmarshal(body, &payload) != nil {
		return nil
	}
	for _, grant := range payload.Block.Grants {
		if grant.ID == grantID && len(grant.Clears) > 0 {
			return grant.Clears
		}
	}
	return nil
}
