package copilot

import (
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func TestResolveAccountEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, entry, want string
	}{
		{"known model account overrides preference", `{"id":"claude-fable-5.1","supported_endpoints":["/responses"]}`, Responses},
		{"local preference allowed", `{"id":"claude-fable-5.1","supported_endpoints":["/responses","/v1/messages"]}`, Messages},
		{"known model field absent", `{"id":"claude-fable-5.1"}`, Messages},
		{"explicit empty", `{"id":"claude-fable-5.1","supported_endpoints":[]}`, ""},
		{"upstream-only model", `{"id":"new","supported_endpoints":["/chat/completions","/v1/messages","/responses"]}`, Responses},
		{"unknown model without endpoints", `{"id":"new"}`, ""},
		{"unsupported protocol", `{"id":"claude-fable-5.1","supported_endpoints":["ws:/responses","/interactions"]}`, ""},
		{"not authorized", `{"id":"claude-fable-5.1","policy":{"state":"disabled"}}`, ""},
		{"hidden despite enabled policy", `{"id":"claude-opus-5","model_picker_enabled":false,"policy":{"state":"enabled"}}`, ""},
		{"automatic selection is not a concrete model", `{"id":"auto","supported_endpoints":["/responses"]}`, ""},
		{"unconfigured", `{"id":"claude-fable-5.1","policy":{"state":"unconfigured"}}`, ""},
		{"MAI Code 2 prefers Responses", `{"id":"mai-code-2","supported_endpoints":["/chat/completions","/responses"],"policy":{"state":"enabled"}}`, Responses},
		{"MAI Code 2 Flash falls back to local profile", `{"id":"mai-code-2-flash","policy":{"state":"enabled"}}`, Responses},
		{"MAI Code 2 Flash obeys advertised Chat endpoint", `{"id":"mai-code-2-flash","supported_endpoints":["/chat/completions"]}`, Chat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var model Model
			if err := json.Unmarshal([]byte(tc.entry), &model); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			catalog := NewCatalog([]Model{model}, now)
			route, ok := catalog.Active(now).Route(model.ID)
			if got := route.Endpoint; got != tc.want || ok != (tc.want != "") {
				t.Fatalf("route = %q, %v, want %q", got, ok, tc.want)
			}
			if _, okFuture := catalog.Active(now.Add(-time.Second)).Route(model.ID); okFuture {
				t.Fatal("future catalog produced a route")
			}
			if _, okExpired := catalog.Active(now.Add(CatalogMaxAge)).Route(model.ID); okExpired {
				t.Fatal("expired catalog produced a route")
			}
		})
	}
}

func TestOfficialCLIEffortFallbacks(t *testing.T) {
	for _, tc := range []struct {
		id, reasoning string
		want          []string
	}{
		{"gemini-4-argon", "", []string{"low", "medium", "high"}},
		{"kimi-k3", "", []string{"low", "high", "max"}},
		{"gpt-5.6-luna", "", []string{"none", "low", "medium", "high", "xhigh", "max"}},
		{"gpt-5.6-sol", "", []string{"none", "low", "medium", "high", "xhigh", "max"}},
		{"mai-code-2-flash", `["medium"]`, []string{"medium"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			model := Model{ID: tc.id}
			model.Capabilities.Supports.Reasoning = json.RawMessage(tc.reasoning)
			route, ok := NewCatalog([]Model{model}, time.Now()).Route(model.ID)
			if !ok || route.Info.Thinking == nil || !slices.Equal(route.Info.Thinking.Levels, tc.want) {
				t.Fatalf("unexpected route capabilities: %+v", route.Info)
			}
		})
	}
}

func TestCopilotCLIDefaultsRespectAccountCapabilities(t *testing.T) {
	m := Model{ID: "grok-4.7", DefaultEffort: "low"}
	m.Capabilities.Supports.Reasoning = json.RawMessage(`["low","high"]`)
	if r, _ := NewCatalog([]Model{m}, time.Now()).Route(m.ID); r.DefaultEffort != "low" {
		t.Errorf("account default lost: %q", r.DefaultEffort)
	}
	m.DefaultEffort = ""
	m.Capabilities.Supports.Reasoning = json.RawMessage(`["low"]`)
	if r, _ := NewCatalog([]Model{m}, time.Now()).Route(m.ID); r.DefaultEffort != "" {
		t.Errorf("unsupported CLI effort seeded: %q", r.DefaultEffort)
	}
}

func TestTokenTrustedEndpoint(t *testing.T) {
	var token Token
	token.Value = "proxy-ep=proxy.individual.githubcopilot.com"
	if base, err := token.API(); err != nil || base != defaultAPI {
		t.Fatalf("API = %q, %v", base, err)
	}
	token.Endpoints.API = "https://api.business.githubcopilot.com/"
	if base, err := token.API(); err != nil || base != "https://api.business.githubcopilot.com" {
		t.Fatalf("API = %q, %v", base, err)
	}
	for _, bad := range []string{"http://api.githubcopilot.com", "https://api.githubcopilot.com.evil.test", "https://api.githubcopilot.com@evil.test", "https://api.githubcopilot.com:443", "https://api.githubcopilot.com/path"} {
		token.Endpoints.API = bad
		if _, err := token.API(); err == nil {
			t.Fatalf("accepted endpoint %q", bad)
		}
	}
}

func TestLiveCatalogDiscoversUpstreamOnlyModels(t *testing.T) {
	raw := `[
		{
			"id": "gpt-7-frontier",
			"name": "GPT-7 Frontier",
			"supported_endpoints": ["/responses", "ws:/responses"],
			"model_picker_enabled": true,
			"default_reasoning_effort": "medium",
			"capabilities": {
				"type": "chat",
				"supports": {"vision": true, "reasoning_effort": ["low", "medium", "high"]},
				"limits": {"max_context_window_tokens": 400000, "max_prompt_tokens": 350000, "max_output_tokens": 64000}
			}
		},
		{
			"id": "claude-omega-6",
			"name": "Claude Omega 6",
			"supported_endpoints": ["/v1/messages", "/chat/completions"],
			"model_picker_enabled": true,
			"policy": {"state": "enabled"},
			"capabilities": {
				"type": "chat",
				"supports": {"vision": true, "adaptive_thinking": "adaptive_only", "reasoning_effort": ["low", "high"]},
				"limits": {"max_context_window_tokens": 1000000, "max_output_tokens": 128000}
			}
		},
		{
			"id": "gpt-hidden-utility",
			"name": "GPT Hidden Utility",
			"supported_endpoints": ["/responses"],
			"model_picker_enabled": false,
			"capabilities": {"type": "chat"}
		},
		{
			"id": "text-embedding-4",
			"name": "Embedding 4",
			"supported_endpoints": ["/embeddings"],
			"model_picker_enabled": true,
			"capabilities": {"type": "embeddings"}
		}
	]`
	var models []Model
	if err := json.Unmarshal([]byte(raw), &models); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	catalog := NewCatalog(models, now)
	routes := catalog.Active(now).Routes()
	byID := make(map[string]Route, len(routes))
	for _, r := range routes {
		byID[r.Info.ID] = r
	}
	if len(byID) != 2 {
		t.Fatalf("Routes() returned %d models (%v), want 2 (gpt-7-frontier, claude-omega-6)", len(byID), byID)
	}

	gpt, ok := byID["gpt-7-frontier"]
	if !ok {
		t.Fatal("missing discovered gpt-7-frontier route")
	}
	if gpt.Endpoint != Responses || gpt.Info.DisplayName != "GPT-7 Frontier" || gpt.Info.ContextLength != 400000 || gpt.Info.MaxCompletionTokens != 64000 {
		t.Fatalf("unexpected gpt-7-frontier route: %+v info=%+v", gpt, gpt.Info)
	}
	if gpt.DefaultEffort != "medium" || gpt.Info.Thinking == nil || !slices.Equal(gpt.Info.Thinking.Levels, []string{"low", "medium", "high"}) {
		t.Fatalf("unexpected gpt-7-frontier thinking: effort=%q thinking=%+v", gpt.DefaultEffort, gpt.Info.Thinking)
	}
	if !slices.Equal(gpt.Info.SupportedInputModalities, []string{"TEXT", "IMAGE"}) {
		t.Fatalf("unexpected gpt-7-frontier modalities: %v", gpt.Info.SupportedInputModalities)
	}

	claude, ok := byID["claude-omega-6"]
	if !ok {
		t.Fatal("missing discovered claude-omega-6 route")
	}
	if claude.Endpoint != Messages || claude.Info.Thinking == nil || claude.Info.Thinking.ZeroAllowed || !slices.Equal(claude.Info.Thinking.Levels, []string{"low", "high"}) {
		t.Fatalf("unexpected claude-omega-6 route: %+v thinking=%+v", claude, claude.Info.Thinking)
	}

	if _, ok := catalog.Active(now).Route("gpt-7-frontier"); !ok {
		t.Fatal("Route(gpt-7-frontier) failed")
	}
	if _, ok := catalog.Active(now).Route("gpt-hidden-utility"); ok {
		t.Fatal("Route(gpt-hidden-utility) should be rejected")
	}
	if len(UnavailableCatalog.Routes()) != 0 {
		t.Fatal("UnavailableCatalog.Routes() should be empty")
	}
	if len(PresetCatalog.Routes()) == 0 {
		t.Fatal("PresetCatalog.Routes() should retain preset fallback models")
	}
}
