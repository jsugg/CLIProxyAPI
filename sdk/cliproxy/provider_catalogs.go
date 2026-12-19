package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	providerCatalogMaxAge     = registry.ModelsRefreshInterval
	providerCatalogRetryDelay = 5 * time.Minute
	providerCatalogWorkers    = 4
)

var errProviderCatalogSuperseded = errors.New("provider catalog refresh superseded")

type providerCatalogFetchFunc func(ctx context.Context, auth *coreauth.Auth) ([]*registry.ModelInfo, error)

// providerCatalogRefresher runs per-account live model discovery for Codex and Claude
// in a dedicated bounded worker pool, mirroring copilotCatalogRefresher.
type providerCatalogRefresher struct {
	coreauth.NoopHook
	service    *Service
	fetchFn    providerCatalogFetchFunc
	cancel     context.CancelFunc
	done       chan struct{}
	wake       chan struct{}
	jobs       chan *providerCatalogJob
	results    chan *providerCatalogJob
	removeHook func()
	pending    sync.Map
	// Only the scheduler goroutine accesses the following state.
	waiting  []*providerCatalogJob
	states   map[string]*providerCatalogState
	inFlight map[string]*providerCatalogJob
}

type providerCatalogIdentity struct {
	epoch, credentialVersion                           uint64
	provider, authKind, account, base, token, apiKey, proxy string
}

func providerCatalogIdentityFor(auth *coreauth.Auth) providerCatalogIdentity {
	if auth == nil {
		return providerCatalogIdentity{}
	}
	account := coreauth.CodexEffectiveAccountID(auth)
	if account == "" && auth.Metadata != nil {
		account, _ = auth.Metadata["account_id"].(string)
	}
	token := ""
	if auth.Metadata != nil {
		token, _ = auth.Metadata["access_token"].(string)
	}
	base, apiKey := "", ""
	if auth.Attributes != nil {
		base = strings.TrimSpace(auth.Attributes["base_url"])
		apiKey = strings.TrimSpace(auth.Attributes["api_key"])
	}
	return providerCatalogIdentity{
		epoch:             auth.RegistrationEpoch,
		credentialVersion: auth.CredentialVersion,
		provider:          strings.ToLower(strings.TrimSpace(auth.Provider)),
		authKind:          strings.ToLower(strings.TrimSpace(auth.AuthKind())),
		account:           strings.TrimSpace(account),
		base:              base,
		token:             strings.TrimSpace(token),
		apiKey:            apiKey,
		proxy:             strings.TrimSpace(auth.ProxyURL),
	}
}

type providerCatalogState struct {
	identity providerCatalogIdentity
	catalog  *coreauth.DiscoveredModelCatalog
	disabled bool
	refresh  bool
	retryAt  time.Time
}

type providerCatalogJob struct {
	ctx      context.Context
	cancel   context.CancelFunc
	auth     *coreauth.Auth
	identity providerCatalogIdentity
}

func isProviderCatalogSupported(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "claude":
		return true
	default:
		return false
	}
}

func isOfficialAnthropicBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.User != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Hostname(), "api.anthropic.com")
}

func (s *Service) startProviderCatalogRefresh(ctx context.Context) *providerCatalogRefresher {
	return s.startProviderCatalogRefreshWithFetcher(ctx, nil)
}

func (s *Service) startProviderCatalogRefreshWithFetcher(ctx context.Context, fetchFn providerCatalogFetchFunc) *providerCatalogRefresher {
	if s == nil || s.coreManager == nil {
		return nil
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.providerCatalogs != nil {
		return s.providerCatalogs
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	if fetchFn == nil {
		fetchFn = s.fetchLiveProviderModels
	}
	r := &providerCatalogRefresher{
		service:  s,
		fetchFn:  fetchFn,
		cancel:   cancel,
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		jobs:     make(chan *providerCatalogJob, 1),
		results:  make(chan *providerCatalogJob, 1),
		states:   make(map[string]*providerCatalogState),
		inFlight: make(map[string]*providerCatalogJob),
	}
	r.removeHook = s.coreManager.AddHook(r)
	s.providerCatalogs = r
	go r.run(ctx)
	return r
}

func (r *providerCatalogRefresher) OnAuthRegistered(ctx context.Context, auth *coreauth.Auth) {
	r.OnAuthUpdated(ctx, auth)
}

func (r *providerCatalogRefresher) OnAuthUpdated(_ context.Context, auth *coreauth.Auth) {
	if auth == nil || !isProviderCatalogSupported(auth.Provider) {
		return
	}
	r.pending.Store(auth.ID, struct{}{})
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *providerCatalogRefresher) run(ctx context.Context) {
	var workers sync.WaitGroup
	for range providerCatalogWorkers {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-r.jobs:
					_ = r.fetch(job)
					job.cancel()
					select {
					case r.results <- job:
					case <-ctx.Done():
						return
					}
				}
			}
		})
	}
	defer func() {
		r.removeHook()
		r.cancel()
		workers.Wait()
		close(r.done)
	}()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	r.reconcile(ctx, time.Now())
	for {
		var jobs chan *providerCatalogJob
		var next *providerCatalogJob
		if len(r.waiting) != 0 {
			jobs, next = r.jobs, r.waiting[0]
		}
		select {
		case <-ctx.Done():
			return
		case jobs <- next:
			r.waiting[0] = nil
			r.waiting = r.waiting[1:]
		case <-r.wake:
			r.pending.Range(func(key, _ any) bool {
				r.pending.Delete(key)
				r.reconcileID(ctx, key.(string), time.Now())
				return ctx.Err() == nil
			})
		case now := <-ticker.C:
			r.reconcile(ctx, now)
		case job := <-r.results:
			now := time.Now()
			r.finish(job, now)
			r.reconcileID(ctx, job.auth.ID, now)
		}
	}
}

func (r *providerCatalogRefresher) finish(job *providerCatalogJob, now time.Time) {
	if r.inFlight[job.auth.ID] != job {
		return
	}
	delete(r.inFlight, job.auth.ID)
	if state := r.states[job.auth.ID]; state != nil && state.identity == job.identity {
		state.retryAt = now.Add(providerCatalogRetryDelay)
	}
}

func (r *providerCatalogRefresher) cancelJob(id string) {
	job := r.inFlight[id]
	if job == nil {
		return
	}
	job.cancel()
	if i := slices.Index(r.waiting, job); i >= 0 {
		r.waiting = slices.Delete(r.waiting, i, i+1)
		delete(r.inFlight, id)
	}
}

func (r *providerCatalogRefresher) reconcile(ctx context.Context, now time.Time) {
	seen := make(map[string]bool)
	for _, provider := range []string{"codex", "claude"} {
		for _, id := range r.service.coreManager.IDsByProvider(provider) {
			if ctx.Err() != nil {
				return
			}
			seen[id] = true
			r.reconcileID(ctx, id, now)
		}
	}
	for id := range r.states {
		if !seen[id] {
			delete(r.states, id)
			r.cancelJob(id)
		}
	}
}

func resolveClaudeDiscoveryCredential(auth *coreauth.Auth) (token string, useOAuth bool, fromAPIKeyAttr bool) {
	if auth == nil {
		return "", false, false
	}
	if auth.Attributes != nil {
		if apiKey := strings.TrimSpace(auth.Attributes["api_key"]); apiKey != "" {
			token = apiKey
			fromAPIKeyAttr = true
		}
	}
	if token == "" && auth.Metadata != nil {
		if accessToken, ok := auth.Metadata["access_token"].(string); ok {
			token = strings.TrimSpace(accessToken)
		}
	}
	if claudeauth.IsOAuthToken(token) {
		return token, true, fromAPIKeyAttr
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey || fromAPIKeyAttr {
		return token, false, fromAPIKeyAttr
	}
	return token, true, false
}

func (r *providerCatalogRefresher) eligibleForDiscovery(auth *coreauth.Auth, id providerCatalogIdentity, now time.Time) bool {
	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || auth.RequiresSignIn {
		return false
	}
	if coreauth.HasUnauthorizedAuthFailure(auth) {
		return false
	}
	cfg := r.service.currentConfig()
	if cfg != nil && cfg.Home.Enabled {
		return false
	}
	switch id.provider {
	case "codex":
		if id.authKind == "apikey" || id.base != "" {
			return false
		}
		return id.token != "" && auth.HasValidAccessToken(now)
	case "claude":
		if !isOfficialAnthropicBaseURL(id.base) {
			return false
		}
		if id.authKind == "apikey" {
			if entry := resolveConfigClaudeKeyForConfig(cfg, auth); entry != nil && len(entry.Models) > 0 {
				return false
			}
		}
		token, _, fromAPIKeyAttr := resolveClaudeDiscoveryCredential(auth)
		if token == "" {
			return false
		}
		if fromAPIKeyAttr {
			return true
		}
		return auth.HasValidAccessToken(now)
	default:
		return false
	}
}

func (r *providerCatalogRefresher) reconcileID(ctx context.Context, id string, now time.Time) {
	auth, found := r.service.coreManager.GetByID(id)
	if !found || auth == nil || !isProviderCatalogSupported(auth.Provider) {
		delete(r.states, id)
		r.cancelJob(id)
		return
	}
	identity := providerCatalogIdentityFor(auth)
	disabled := auth.Disabled || auth.Status == coreauth.StatusDisabled
	catalog := auth.ActiveDiscoveredCatalog(now)
	state := r.states[auth.ID]
	publish := state != nil && (state.identity.epoch != identity.epoch || state.disabled != disabled || !state.catalog.SameModels(catalog))
	if state == nil {
		state = &providerCatalogState{identity: identity}
		r.states[auth.ID] = state
		if catalog != nil {
			publish = true
		}
	} else if state.identity != identity {
		state.identity, state.refresh, state.retryAt = identity, true, time.Time{}
	}
	state.catalog, state.disabled = catalog, disabled
	if publish {
		r.service.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
	}
	if job := r.inFlight[auth.ID]; job != nil {
		if disabled || identity != job.identity {
			job.cancel()
		}
		return
	}
	if !r.eligibleForDiscovery(auth, identity, now) || now.Before(state.retryAt) {
		return
	}
	if !state.refresh && catalog != nil && now.Before(catalog.ExpiresAt.Add(-providerCatalogMaxAge/2)) {
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	job := &providerCatalogJob{ctx: jobCtx, cancel: cancel, auth: auth.Clone(), identity: identity}
	select {
	case r.jobs <- job:
	default:
		r.waiting = append(r.waiting, job)
	}
	r.inFlight[auth.ID] = job
	state.refresh = false
}

func (r *providerCatalogRefresher) fetch(job *providerCatalogJob) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	ctx := r.service.coreManager.WithAuthTransport(job.ctx, job.auth)
	models, errFetch := r.fetchFn(ctx, job.auth)
	if errFetch != nil {
		return errFetch
	}
	catalog := coreauth.NewDiscoveredModelCatalog(models, time.Now(), providerCatalogMaxAge)
	_, _, errCommit := r.service.coreManager.Modify(coreauth.WithSkipPersist(job.ctx), job.auth.ID, job.identity.epoch, func(current *coreauth.Auth) error {
		if current == nil || current.Disabled || current.Status == coreauth.StatusDisabled || providerCatalogIdentityFor(current) != job.identity {
			return errProviderCatalogSuperseded
		}
		current.DiscoveredCatalog = catalog
		return nil
	})
	return errCommit
}

func (s *Service) fetchLiveProviderModels(ctx context.Context, auth *coreauth.Auth) ([]*registry.ModelInfo, error) {
	return s.fetchLiveProviderModelsWithBase(ctx, auth, "")
}

func (s *Service) fetchLiveProviderModelsWithBase(ctx context.Context, auth *coreauth.Auth, overrideBaseURL string) ([]*registry.ModelInfo, error) {
	if auth == nil {
		return nil, errors.New("missing auth")
	}
	cfg := s.currentConfig()
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "codex":
		baseURL := strings.TrimSpace(overrideBaseURL)
		if baseURL == "" {
			baseURL = codexauth.DefaultModelsBaseURL
		}
		token, _ := auth.Metadata["access_token"].(string)
		accountID := coreauth.CodexEffectiveAccountID(auth)
		client := helps.NewProxyAwareHTTPClient(fetchCtx, cfg, auth, 0)
		return codexauth.FetchModels(fetchCtx, client, baseURL, token, accountID, codexauth.DefaultModelsClientVersion, auth.Attributes)
	case "claude":
		baseURL := strings.TrimSpace(overrideBaseURL)
		if baseURL == "" {
			baseURL = claudeauth.DefaultModelsBaseURL
			if auth.Attributes != nil && strings.TrimSpace(auth.Attributes["base_url"]) != "" {
				baseURL = strings.TrimSpace(auth.Attributes["base_url"])
			}
		}
		token, useOAuth, _ := resolveClaudeDiscoveryCredential(auth)
		var client *http.Client
		if useOAuth {
			client = helps.NewUtlsHTTPClient(fetchCtx, cfg, auth, 0)
		} else {
			client = helps.NewProxyAwareHTTPClient(fetchCtx, cfg, auth, 0)
		}
		return claudeauth.FetchModels(fetchCtx, client, baseURL, token, !useOAuth)
	default:
		return nil, errors.New("unsupported provider for live model discovery")
	}
}
