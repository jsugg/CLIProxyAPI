package models

import (
	"slices"
	"testing"

	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestCodexClientModelsResponseReflectsLiveDiscoveredCapabilities(t *testing.T) {
	raw := []byte(`{
		"models": [
			{
				"slug": "gpt-6.2-sol",
				"display_name": "GPT-6.2-Sol Live",
				"description": "Updated live description",
				"visibility": "list",
				"supported_in_api": true,
				"context_window": 512000,
				"max_context_window": 1000000,
				"input_modalities": ["text"],
				"supported_reasoning_levels": [
					{"effort": "low"},
					{"effort": "high"},
					{"effort": "ultra"}
				]
			}
		]
	}`)

	parsed, err := codexauth.ParseModels(raw)
	if err != nil {
		t.Fatalf("ParseModels failed: %v", err)
	}
	reg := registry.GetGlobalRegistry()
	const clientID = "test-live-codex-client-models"
	reg.RegisterClient(clientID, "codex", parsed)
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	available := reg.GetAvailableModels("openai")
	resp := BuildResponseForClient(available, reg.GetModelProviders, false, "0.169.0")
	entries, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	var sol map[string]any
	for _, entry := range entries {
		if stringModelValue(entry, "slug") == "gpt-6.2-sol" {
			sol = entry
			break
		}
	}
	if sol == nil {
		t.Fatal("gpt-6.2-sol missing from Codex client models response")
	}
	if got := intModelValue(sol, "context_window"); got != 512000 {
		t.Errorf("context_window = %d, want 512000", got)
	}
	if got := intModelValue(sol, "max_context_window"); got != 1000000 {
		t.Errorf("max_context_window = %d, want 1000000", got)
	}
	if got := stringSliceValue(sol["input_modalities"]); !slices.Equal(got, []string{"text"}) {
		t.Errorf("input_modalities = %v, want [text]", got)
	}
	var gotEfforts []string
	if rawLevels, ok := sol["supported_reasoning_levels"].([]any); ok {
		for _, item := range rawLevels {
			if m, ok := item.(map[string]any); ok {
				gotEfforts = append(gotEfforts, stringModelValue(m, "effort"))
			}
		}
	}
	if !slices.Equal(gotEfforts, []string{"low", "high", "ultra"}) {
		t.Errorf("supported_reasoning_levels = %v, want [low high ultra]", gotEfforts)
	}
}

func TestCodexClientModelsResponsePreservesTemplateMaxAndHonorsEmptyEfforts(t *testing.T) {
	raw := []byte(`{
		"models": [
			{
				"slug": "gpt-6.2-sol",
				"display_name": "GPT-6.2-Sol OmittedMax",
				"visibility": "list",
				"supported_in_api": true,
				"context_window": 512000,
				"supported_reasoning_levels": []
			}
		]
	}`)

	parsed, err := codexauth.ParseModels(raw)
	if err != nil {
		t.Fatalf("ParseModels failed: %v", err)
	}
	reg := registry.GetGlobalRegistry()
	const clientID = "test-live-codex-omitted-max"
	reg.RegisterClient(clientID, "codex", parsed)
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	available := reg.GetAvailableModels("openai")
	resp := BuildResponseForClient(available, reg.GetModelProviders, false, "0.169.0")
	entries, _ := resp["models"].([]map[string]any)
	var sol map[string]any
	for _, entry := range entries {
		if stringModelValue(entry, "slug") == "gpt-6.2-sol" {
			sol = entry
			break
		}
	}
	if sol == nil {
		t.Fatal("gpt-6.2-sol missing")
	}
	if got := intModelValue(sol, "context_window"); got != 512000 {
		t.Errorf("context_window = %d, want 512000", got)
	}
	if got := intModelValue(sol, "max_context_window"); got <= 512000 {
		t.Errorf("max_context_window = %d, want template max (> 512000) preserved when upstream omitted max_context_window", got)
	}
	if rawLevels, ok := sol["supported_reasoning_levels"].([]any); !ok || len(rawLevels) != 0 {
		t.Errorf("supported_reasoning_levels = %#v, want empty slice", sol["supported_reasoning_levels"])
	}
}
