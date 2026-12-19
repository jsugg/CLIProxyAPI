package claude

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
)

func TestParseModelsPageAndCapabilities(t *testing.T) {
	raw := []byte(`{
		"data": [
			{
				"type": "model",
				"id": "claude-opus-6",
				"display_name": "Claude Opus 6",
				"created_at": "2026-12-15T12:00:00Z",
				"max_input_tokens": 1000000,
				"max_tokens": 128000,
				"capabilities": {
					"effort": {"supported": true, "low": {"supported": true}, "medium": {"supported": true}, "high": {"supported": true}, "xhigh": {"supported": true}, "max": {"supported": true}},
					"image_input": {"supported": true},
					"server_tools": {"supported": true, "web_search": {"supported": true}},
					"thinking": {"supported": true, "types": {"enabled": {"supported": false}, "adaptive": {"supported": true}, "disabled": {"supported": false}, "between_tools": {"supported": false}}}
				}
			},
			{
				"type": "model",
				"id": "claude-sonnet-6",
				"display_name": "Claude Sonnet 6",
				"created_at": "2026-12-10T00:00:00Z",
				"max_input_tokens": 1000000,
				"max_tokens": 128000,
				"capabilities": {
					"effort": {"supported": true, "low": {"supported": true}, "medium": {"supported": true}, "high": {"supported": true}},
					"image_input": {"supported": true},
					"thinking": {"supported": true, "types": {"enabled": {"supported": false}, "adaptive": {"supported": true}, "disabled": {"supported": false}, "between_tools": {"supported": true}}}
				}
			},
			{
				"type": "model",
				"id": "claude-haiku-4-5-20251001",
				"display_name": "Claude Haiku 4.5",
				"created_at": "2025-10-15T00:00:00Z",
				"max_input_tokens": 200000,
				"max_tokens": 64000,
				"capabilities": {
					"effort": {"supported": false},
					"image_input": {"supported": true},
					"thinking": {"supported": true, "types": {"enabled": {"supported": true}, "adaptive": {"supported": false}, "disabled": {"supported": true}, "between_tools": {"supported": false}}}
				}
			},
			{
				"type": "model",
				"id": "claude-instant-no-think",
				"display_name": "Claude Instant",
				"max_input_tokens": 100000,
				"max_tokens": 8192,
				"capabilities": {
					"image_input": {"supported": false},
					"thinking": {"supported": false}
				}
			}
		],
		"has_more": false,
		"last_id": "claude-instant-no-think"
	}`)

	page, err := parseModelsPage(raw)
	if err != nil {
		t.Fatalf("parseModelsPage failed: %v", err)
	}
	models := BuildModelInfos(page.Data)
	byID := make(map[string]*registry.ModelInfo, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	opus := byID["claude-opus-6"]
	if opus == nil || opus.OwnedBy != "anthropic" || opus.Type != "claude" || opus.ContextLength != 1000000 || opus.MaxCompletionTokens != 128000 {
		t.Fatalf("unexpected claude-opus-6: %+v", opus)
	}
	if opus.Thinking == nil || opus.Thinking.ZeroAllowed || !opus.Thinking.DynamicAllowed || opus.Thinking.Min != 0 || !slices.Equal(opus.Thinking.Levels, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("unexpected claude-opus-6 thinking: %+v", opus.Thinking)
	}
	if opus.NativeCapabilities == nil || opus.NativeCapabilities.WebSearch == nil || !*opus.NativeCapabilities.WebSearch {
		t.Fatalf("expected web_search on claude-opus-6: %+v", opus.NativeCapabilities)
	}
	if !slices.Equal(opus.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("unexpected claude-opus-6 modalities: %v", opus.SupportedInputModalities)
	}

	sonnet := byID["claude-sonnet-6"]
	if sonnet == nil || sonnet.Thinking == nil || sonnet.Thinking.DisableType != "between_tools" || !sonnet.Thinking.ZeroAllowed || !sonnet.Thinking.DynamicAllowed {
		t.Fatalf("unexpected claude-sonnet-6 thinking: %+v", sonnet)
	}
	disabledBody := []byte(`{"model":"claude-sonnet-6","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`)
	applied, err := thinking.ApplyThinkingWithModelInfoAndSummary(disabledBody, disabledBody, "claude-sonnet-6", "claude", "claude", "claude", sonnet, thinking.SummaryConfig{})
	if err != nil {
		t.Fatalf("ApplyThinkingWithModelInfoAndSummary failed: %v", err)
	}
	if gotType := ojson.GetBytesNoCopy(applied, "thinking.type").String(); gotType != "between_tools" {
		t.Fatalf("explicit disable on between_tools model produced thinking.type=%q (body=%s), want between_tools", gotType, string(applied))
	}

	haiku := byID["claude-haiku-4-5-20251001"]
	if haiku == nil || haiku.Thinking == nil || !haiku.Thinking.ZeroAllowed || haiku.Thinking.DynamicAllowed || haiku.Thinking.Min != 1024 || haiku.Thinking.Max < 64000 || len(haiku.Thinking.Levels) != 0 {
		t.Fatalf("unexpected claude-haiku-4-5-20251001 thinking: %+v", haiku)
	}

	instant := byID["claude-instant-no-think"]
	if instant == nil || instant.Thinking != nil || !slices.Equal(instant.SupportedInputModalities, []string{"text"}) {
		t.Fatalf("unexpected claude-instant-no-think: %+v", instant)
	}
}

func TestFetchModelsPaginationHeadersAndErrors(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("missing anthropic-version header: %q", r.Header.Get("anthropic-version"))
		}
		if r.Header.Get("Authorization") != "Bearer oauth-tok" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
			t.Errorf("unexpected oauth headers: auth=%q beta=%q", r.Header.Get("Authorization"), r.Header.Get("anthropic-beta"))
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("after_id") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-opus-6","display_name":"Claude Opus 6"}],"has_more":true,"last_id":"claude-opus-6"}`))
			return
		}
		if r.URL.Query().Get("after_id") != "claude-opus-6" {
			t.Errorf("unexpected after_id=%q", r.URL.Query().Get("after_id"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-6","display_name":"Claude Sonnet 6"}],"has_more":false,"last_id":"claude-sonnet-6"}`))
	}))
	defer server.Close()

	models, err := FetchModels(context.Background(), server.Client(), server.URL, "oauth-tok", false)
	if err != nil {
		t.Fatalf("FetchModels failed: %v", err)
	}
	if calls != 2 || len(models) != 2 {
		t.Fatalf("calls=%d len=%d, want 2 and 2", calls, len(models))
	}

	apiKeyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-test" || r.Header.Get("Authorization") != "" || r.Header.Get("anthropic-beta") != "" {
			t.Errorf("unexpected api-key headers: key=%q auth=%q beta=%q", r.Header.Get("x-api-key"), r.Header.Get("Authorization"), r.Header.Get("anthropic-beta"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-opus-6","display_name":"Claude Opus 6"}],"has_more":false}`))
	}))
	defer apiKeyServer.Close()

	models, err = FetchModels(context.Background(), apiKeyServer.Client(), apiKeyServer.URL, "sk-ant-test", true)
	if err != nil || len(models) != 1 || models[0].ID != "claude-opus-6" {
		t.Fatalf("API key FetchModels failed: err=%v models=%+v", err, models)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"expired"}`))
	}))
	defer errServer.Close()

	_, err = FetchModels(context.Background(), errServer.Client(), errServer.URL, "oauth-tok", false)
	var httpErr HTTPError
	if !errors.As(err, &httpErr) || httpErr.Code != http.StatusUnauthorized {
		t.Fatalf("expected HTTPError 401, got %v", err)
	}

	emptyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
	}))
	defer emptyServer.Close()

	if _, err := FetchModels(context.Background(), emptyServer.Client(), emptyServer.URL, "oauth-tok", false); err == nil {
		t.Fatal("expected empty data array to return an error")
	}
}
