package auth

import (
	"encoding/base64"
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func makeTestIDToken(accountID string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"` + accountID + `"}}`))
	return header + "." + payload + "."
}

func TestCodexOAuthExecutionUsesLiveDiscoveredCapabilities(t *testing.T) {
	liveInfo := &registry.ModelInfo{
		ID:            "gpt-6.2-sol",
		Object:        "model",
		OwnedBy:       "openai",
		Type:          "openai",
		ContextLength: 512000,
		Thinking:      &registry.ThinkingSupport{Levels: []string{"low", "high", "ultra"}},
	}
	a := &Auth{
		ID:       "codex-live-caps",
		Provider: "codex",
		Metadata: map[string]any{"access_token": "codex-tok"},
		Attributes: map[string]string{
			"plan_type": "pro",
		},
		DiscoveredCatalog: NewDiscoveredModelCatalog([]*registry.ModelInfo{liveInfo}, time.Now(), time.Hour),
	}

	req := attachResolvedAPIKeyModelInfo(nil, cliproxyexecutor.Request{Model: "gpt-6.2-sol"}, a, "gpt-6.2-sol", "gpt-6.2-sol")
	resolved, ok := ResolvedModelInfo(req)
	if !ok || resolved == nil || resolved.Thinking == nil {
		t.Fatalf("expected live Codex capability to be bound, got ok=%v info=%+v", ok, resolved)
	}
	if !slices.Equal(resolved.Thinking.Levels, []string{"low", "high", "ultra"}) {
		t.Fatalf("bound Codex thinking levels = %v, want [low high ultra]", resolved.Thinking.Levels)
	}
}

func TestClaudeExecutionBindsPerCredentialDiscoveredCapabilities(t *testing.T) {
	authA := &Auth{
		ID:       "claude-a",
		Provider: "claude",
		Metadata: map[string]any{"access_token": "claude-tok-a"},
		DiscoveredCatalog: NewDiscoveredModelCatalog([]*registry.ModelInfo{{
			ID:       "claude-sonnet-6",
			Object:   "model",
			OwnedBy:  "anthropic",
			Type:     "claude",
			Thinking: &registry.ThinkingSupport{Levels: []string{"low", "high"}, ZeroAllowed: true, DynamicAllowed: true, DisableType: "between_tools"},
		}}, time.Now(), time.Hour),
	}
	authB := &Auth{
		ID:       "claude-b",
		Provider: "claude",
		Metadata: map[string]any{"access_token": "claude-tok-b"},
		DiscoveredCatalog: NewDiscoveredModelCatalog([]*registry.ModelInfo{{
			ID:       "claude-sonnet-6",
			Object:   "model",
			OwnedBy:  "anthropic",
			Type:     "claude",
			Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high", "max"}, ZeroAllowed: false, DynamicAllowed: true},
		}}, time.Now(), time.Hour),
	}

	reqA := attachResolvedAPIKeyModelInfo(nil, cliproxyexecutor.Request{Model: "claude-sonnet-6"}, authA, "claude-sonnet-6", "claude-sonnet-6")
	infoA, okA := ResolvedModelInfo(reqA)
	if !okA || infoA == nil || infoA.Thinking == nil || infoA.Thinking.DisableType != "between_tools" || !slices.Equal(infoA.Thinking.Levels, []string{"low", "high"}) {
		t.Fatalf("unexpected bound capability for authA: ok=%v info=%+v", okA, infoA)
	}

	reqB := attachResolvedExecutionModelInfo(nil, reqA, authB, "claude-sonnet-6", "claude-sonnet-6", true)
	infoB, okB := ResolvedModelInfo(reqB)
	if !okB || infoB == nil || infoB.Thinking == nil || infoB.Thinking.DisableType != "" || !slices.Equal(infoB.Thinking.Levels, []string{"low", "medium", "high", "max"}) {
		t.Fatalf("expected restoreExecutionModel to rebind authB capability, got ok=%v info=%+v", okB, infoB)
	}

	// An OAuth credential without an active live catalog falls back to static Claude metadata
	// rather than inheriting another credential's live capabilities from the global registry.
	authStaticOnly := &Auth{ID: "claude-static-only", Provider: "claude", Metadata: map[string]any{"access_token": "claude-tok-static"}}
	reqStatic := attachResolvedAPIKeyModelInfo(nil, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, authStaticOnly, "claude-opus-5-5", "claude-opus-5-5")
	infoStatic, okStatic := ResolvedModelInfo(reqStatic)
	if !okStatic || infoStatic == nil || infoStatic.ID != "claude-opus-5-5" {
		t.Fatalf("expected static Claude OAuth fallback to be bound, got ok=%v info=%+v", okStatic, infoStatic)
	}
}

func TestCodexEffectiveAccountSwitchInvalidatesDiscoveredCatalog(t *testing.T) {
	m := NewManager(nil, nil, nil)
	ctx := t.Context()

	t.Run("chatgpt_account_id switch", func(t *testing.T) {
		a, err := m.Register(ctx, &Auth{
			ID:       "codex-switch-chatgpt-id",
			Provider: "codex",
			Metadata: map[string]any{
				"chatgpt_account_id": "acct-A",
				"refresh_token":      "rt-same",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		a.DiscoveredCatalog = NewDiscoveredModelCatalog([]*registry.ModelInfo{{ID: "gpt-acct-a"}}, time.Now(), time.Hour)
		a, err = m.Update(ctx, a)
		if err != nil || a.DiscoveredCatalog == nil {
			t.Fatalf("failed to attach catalog: err=%v cat=%v", err, a.DiscoveredCatalog)
		}

		switched := a.Clone()
		switched.Metadata["chatgpt_account_id"] = "acct-B"
		updated, err := m.Update(ctx, switched)
		if err != nil {
			t.Fatal(err)
		}
		if updated.DiscoveredCatalog != nil {
			t.Fatalf("expected DiscoveredCatalog to be cleared on chatgpt_account_id switch, still had %+v", updated.DiscoveredCatalog)
		}
	})

	t.Run("id_token account switch", func(t *testing.T) {
		a, err := m.Register(ctx, &Auth{
			ID:       "codex-switch-id-token",
			Provider: "codex",
			Metadata: map[string]any{
				"id_token":      makeTestIDToken("acct-1"),
				"refresh_token": "rt-same",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		a.DiscoveredCatalog = NewDiscoveredModelCatalog([]*registry.ModelInfo{{ID: "gpt-acct-1"}}, time.Now(), time.Hour)
		a, err = m.Update(ctx, a)
		if err != nil || a.DiscoveredCatalog == nil {
			t.Fatalf("failed to attach catalog: err=%v cat=%v", err, a.DiscoveredCatalog)
		}

		switched := a.Clone()
		switched.Metadata["id_token"] = makeTestIDToken("acct-2")
		updated, err := m.Update(ctx, switched)
		if err != nil {
			t.Fatal(err)
		}
		if updated.DiscoveredCatalog != nil {
			t.Fatalf("expected DiscoveredCatalog to be cleared on id_token account switch, still had %+v", updated.DiscoveredCatalog)
		}
	})
}
