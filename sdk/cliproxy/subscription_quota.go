package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type subscriptionQuotaCheck struct {
	next     time.Time
	failures int
}

type initialProbeIdentity struct {
	epoch uint64
	grant string
}

type initialProbeCheck struct {
	identity initialProbeIdentity
	next     time.Time
	failures int
}

type subscriptionQuotaMonitor struct {
	manager       *coreauth.Manager
	fetch         func(context.Context, *coreauth.Auth) ([]byte, error)
	refresh       func(context.Context, *coreauth.Auth) (*coreauth.Auth, error)
	checks        map[string]subscriptionQuotaCheck
	initialChecks map[string]initialProbeCheck
	probed        map[string]initialProbeIdentity
	// routable reports whether a seat has registered models yet. Probing earlier
	// would leave a model-scoped limit with no model to cool.
	routable func(id string) bool
}

func newSubscriptionQuotaMonitor(m *coreauth.Manager, fetch func(context.Context, *coreauth.Auth) ([]byte, error)) *subscriptionQuotaMonitor {
	var refresh func(context.Context, *coreauth.Auth) (*coreauth.Auth, error)
	if m != nil {
		refresh = m.RefreshSubscriptionQuotaAuth
	}
	return &subscriptionQuotaMonitor{
		manager:       m,
		fetch:         fetch,
		refresh:       refresh,
		checks:        make(map[string]subscriptionQuotaCheck),
		initialChecks: make(map[string]initialProbeCheck),
		probed:        make(map[string]initialProbeIdentity),
	}
}

func (s *Service) monitorSubscriptionQuota(ctx context.Context) {
	monitor := newSubscriptionQuotaMonitor(s.coreManager, func(ctx context.Context, a *coreauth.Auth) ([]byte, error) {
		return helps.FetchSubscriptionQuota(ctx, s.currentConfig(), a)
	})
	monitor.routable = func(id string) bool {
		return len(registry.GetGlobalRegistry().GetModelsForClient(id)) > 0
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	monitor.check(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			monitor.check(ctx, now)
		}
	}
}

// read performs one usage read, renewing a rejected access token once.
func (m *subscriptionQuotaMonitor) read(ctx context.Context, a *coreauth.Auth) (*coreauth.Auth, []byte, error) {
	body, err := m.fetch(ctx, a)
	var upstream *helps.SubscriptionQuotaError
	if errors.As(err, &upstream) && upstream.Status == http.StatusUnauthorized &&
		m.refresh != nil && coreauth.CanRefreshSubscriptionQuotaAuth(a) {
		refreshed, errRefresh := m.refresh(ctx, a)
		if errRefresh == nil && coreauth.SubscriptionQuotaTokenRotated(a, refreshed) {
			body, err = m.fetch(ctx, refreshed)
			return refreshed, body, err
		}
		if errors.Is(errRefresh, coreauth.ErrStaleSubscriptionObservation) {
			err = errRefresh
		}
	}
	return a, body, err
}

// nextCheck spaces rechecks by failure count, never before the provider allows.
func nextCheck(now time.Time, failures int, err error) time.Time {
	next := now.Add(5 * time.Minute * time.Duration(max(1, min(failures, 6))))
	var failed *coreauth.SubscriptionReadError
	if errors.As(err, &failed) && failed.RetryAt.After(next) {
		next = failed.RetryAt
	}
	return next
}

// Cooled OAuth accounts are rechecked at most once per five minutes. Uncooled
// seats are probed once at startup or after credential replacement so exhausted
// seats are cooled before routing sends inference traffic to them.
func (m *subscriptionQuotaMonitor) check(ctx context.Context, now time.Time) {
	if ctx.Err() != nil || m.manager.HomeEnabled() {
		return
	}
	auths := m.manager.List()
	sort.Slice(auths, func(i, j int) bool { return auths[i].ID < auths[j].ID })
	live := make(map[string]bool)
	liveInitial := make(map[string]bool)
	present := make(map[string]bool, len(auths))
	type probeJob struct {
		auth     *coreauth.Auth
		initial  bool
		identity initialProbeIdentity
	}
	var due []probeJob
	for _, a := range auths {
		if a == nil {
			continue
		}
		present[a.ID] = true
		if a.Attributes["base_url"] != "" {
			continue
		}
		identity := initialProbeIdentity{epoch: a.RegistrationEpoch, grant: coreauth.SubscriptionGrantKey(a)}
		if coreauth.SubscriptionQuotaNeedsRefresh(a, now) {
			live[a.ID] = true
			check, ok := m.checks[a.ID]
			if !ok {
				check.next = a.UpdatedAt.Add(time.Minute)
				m.checks[a.ID] = check
			}
			if !check.next.After(now) && len(due) < 64 {
				due = append(due, probeJob{auth: a, identity: identity})
			}
			continue
		}
		if coreauth.SubscriptionQuotaNeedsInitialProbe(a, now) {
			if prev, ok := m.probed[a.ID]; ok && prev == identity {
				continue
			}
			if m.routable != nil && !m.routable(a.ID) {
				continue
			}
			liveInitial[a.ID] = true
			check, ok := m.initialChecks[a.ID]
			if !ok || check.identity != identity {
				check = initialProbeCheck{identity: identity, next: now}
				m.initialChecks[a.ID] = check
			}
			if !check.next.After(now) && len(due) < 64 {
				due = append(due, probeJob{auth: a, initial: true, identity: identity})
			}
		}
	}
	for id := range m.checks {
		if !live[id] {
			delete(m.checks, id)
		}
	}
	for id := range m.initialChecks {
		if !liveInitial[id] {
			delete(m.initialChecks, id)
		}
	}
	for id := range m.probed {
		if !present[id] {
			delete(m.probed, id)
		}
	}
	type outcome struct {
		id        string
		initial   bool
		identity  initialProbeIdentity
		err       error
		recovered bool
	}
	results := make(chan outcome, len(due))
	jobs := make(chan probeJob)
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Go(func() {
			for job := range jobs {
				if ctx.Err() != nil {
					continue
				}
				reading, err := m.manager.ReadSubscriptionUsage(ctx, job.auth, coreauth.SubscriptionReadOptions{Refresh: !job.initial, Now: now}, m.read)
				if err == nil && reading.Stale {
					err = &coreauth.SubscriptionReadError{Cause: errors.New("subscription usage is rate limited"), RetryAt: reading.RetryAt}
				}
				if err == nil {
					err = reading.SaveError
				}
				if errors.Is(err, coreauth.ErrStaleSubscriptionObservation) && !job.initial {
					err = nil
				}
				results <- outcome{job.auth.ID, job.initial, job.identity, err, reading.Recovered}
			}
		})
	}
	for _, job := range due {
		select {
		case <-ctx.Done():
			close(jobs)
			workers.Wait()
			return
		case jobs <- job:
		}
	}
	close(jobs)
	workers.Wait()
	close(results)
	for result := range results {
		if result.err == nil {
			m.probed[result.id] = result.identity
		}
		if result.initial {
			if result.err == nil {
				if cur, ok := m.initialChecks[result.id]; ok && cur.identity == result.identity {
					delete(m.initialChecks, result.id)
				}
				continue
			}
			check, ok := m.initialChecks[result.id]
			if !ok || check.identity != result.identity {
				continue
			}
			check.failures++
			check.next = nextCheck(now, check.failures, result.err)
			m.initialChecks[result.id] = check
			continue
		}
		check := m.checks[result.id]
		if result.err != nil {
			check.failures++
		} else {
			check.failures = 0
		}
		check.next = nextCheck(now, check.failures, result.err)
		m.checks[result.id] = check
		if result.recovered {
			log.WithField("provider", "subscription").Info("quota restored; routing cooldown reconciled")
		}
	}
}
