package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func waitForClientModelState(t *testing.T, clientID, modelID string, want bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for GlobalModelRegistry().ClientSupportsModel(clientID, modelID) != want {
		if time.Now().After(deadline) {
			t.Fatalf("client %s model %s support did not become %v within 2s (models=%v)", clientID, modelID, want, GlobalModelRegistry().GetModelsForClient(clientID))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProviderCatalogRefresherDiscoversCodexAndClaudeModels(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	s := &Service{cfg: cfg, coreManager: m}

	var codexCalls, claudeCalls atomic.Int32
	var failCodex atomic.Bool
	r := s.startProviderCatalogRefreshWithFetcher(t.Context(), func(_ context.Context, auth *coreauth.Auth) ([]*registry.ModelInfo, error) {
		switch auth.Provider {
		case "codex":
			codexCalls.Add(1)
			if failCodex.Load() {
				return nil, errors.New("upstream unavailable")
			}
			return []*registry.ModelInfo{
				{ID: "gpt-7.0-nova", Object: "model", OwnedBy: "openai", Type: "openai", DisplayName: "GPT-7.0 Nova", ContextLength: 600000},
			}, nil
		case "claude":
			claudeCalls.Add(1)
			return []*registry.ModelInfo{
				{ID: "claude-opus-6", Object: "model", OwnedBy: "anthropic", Type: "claude", DisplayName: "Claude Opus 6", ContextLength: 1000000},
			}, nil
		default:
			return nil, errors.New("unexpected provider")
		}
	})
	t.Cleanup(func() {
		r.cancel()
		<-r.done
	})

	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	codexAuth, err := m.Register(t.Context(), &coreauth.Auth{
		ID:       "codex-live-test",
		Provider: "codex",
		Metadata: map[string]any{
			"access_token": "codex-tok",
			"account_id":   "acct-1",
			"expired":      future,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(codexAuth.ID) })

	claudeAuth, err := m.Register(t.Context(), &coreauth.Auth{
		ID:       "claude-live-test",
		Provider: "claude",
		Metadata: map[string]any{
			"access_token": "claude-tok",
			"expired":      future,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(claudeAuth.ID) })

	waitForClientModelState(t, codexAuth.ID, "gpt-7.0-nova", true)
	waitForClientModelState(t, claudeAuth.ID, "claude-opus-6", true)

	if codexCalls.Load() != 1 || claudeCalls.Load() != 1 {
		t.Fatalf("expected 1 fetch each, got codex=%d claude=%d", codexCalls.Load(), claudeCalls.Load())
	}
	// Static-only legacy Claude model absent from live response should no longer be registered.
	if GlobalModelRegistry().ClientSupportsModel(claudeAuth.ID, "claude-3-5-haiku-20241022") {
		t.Fatal("stale static-only claude model remained registered after live discovery")
	}

	// Token rotation triggers a fresh probe; failure preserves previous live catalog until expiry.
	failCodex.Store(true)
	updated, ok := m.GetByID(codexAuth.ID)
	if !ok {
		t.Fatal("missing codex auth")
	}
	updated.Metadata["access_token"] = "codex-tok-2"
	if _, err := m.Update(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for codexCalls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("expected codex refresher to re-probe on token rotation")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !GlobalModelRegistry().ClientSupportsModel(codexAuth.ID, "gpt-7.0-nova") {
		t.Fatal("transient fetch failure dropped previous live catalog")
	}
}

func TestClaudeConfigAllowlistTakesPrecedenceOverLiveCatalog(t *testing.T) {
	cfg := &config.Config{
		ClaudeKey: []config.ClaudeKey{{
			APIKey: "sk-ant-pinned",
			Models: []config.ClaudeModel{{Name: "claude-opus-4-6", Alias: "pinned-opus"}},
		}},
	}
	m := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: cfg, coreManager: m}
	auth, err := m.Register(t.Context(), &coreauth.Auth{
		ID:       "claude-apikey-pinned",
		Provider: "claude",
		Attributes: map[string]string{
			"auth_kind": "apikey",
			"api_key":   "sk-ant-pinned",
		},
		DiscoveredCatalog: coreauth.NewDiscoveredModelCatalog([]*registry.ModelInfo{
			{ID: "claude-opus-6", Object: "model", OwnedBy: "anthropic", Type: "claude"},
		}, time.Now(), time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	s.registerModelsForAuth(t.Context(), auth)
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "pinned-opus") {
		t.Fatal("expected configured alias pinned-opus to be registered")
	}
	if GlobalModelRegistry().ClientSupportsModel(auth.ID, "claude-opus-6") {
		t.Fatal("discovered model should not override explicit config models allowlist")
	}
}

func TestClaudeSetupTokenDiscoveryUsesBearerOAuthAuth(t *testing.T) {
	var gotAuth, gotAPIKey, gotBeta string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("x-api-key")
		gotBeta = r.Header.Get("anthropic-beta")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-opus-6","display_name":"Claude Opus 6"}],"has_more":false}`))
	}))
	defer server.Close()

	setupToken := "sk-ant-oat01-setup-token-value"
	auth := &coreauth.Auth{
		ID:       "claude-setup-token",
		Provider: "claude",
		Attributes: map[string]string{
			"auth_kind": "apikey",
			"api_key":   setupToken,
		},
	}

	m := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: &config.Config{}, coreManager: m}
	r := &providerCatalogRefresher{service: s}
	id := providerCatalogIdentityFor(auth)
	if !r.eligibleForDiscovery(auth, id, time.Now()) {
		t.Fatal("expected Claude setup-token in api_key attribute to be eligible for discovery")
	}

	models, err := s.fetchLiveProviderModelsWithBase(t.Context(), auth, server.URL)
	if err != nil {
		t.Fatalf("fetchLiveProviderModelsWithBase failed: %v", err)
	}
	if len(models) != 1 || models[0].ID != "claude-opus-6" {
		t.Fatalf("unexpected models: %+v", models)
	}
	if gotAuth != "Bearer "+setupToken || gotBeta != "oauth-2025-04-20" || gotAPIKey != "" {
		t.Fatalf("setup-token sent wrong headers: auth=%q beta=%q x-api-key=%q", gotAuth, gotBeta, gotAPIKey)
	}
}
