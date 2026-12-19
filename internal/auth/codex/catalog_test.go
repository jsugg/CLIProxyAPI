package codex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestParseModelsDiscoversNewAndFiltersUnsupported(t *testing.T) {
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
				"input_modalities": ["text", "image"],
				"supported_reasoning_levels": [
					{"effort": "low"},
					{"effort": "high"},
					{"effort": "ultra"}
				]
			},
			{
				"slug": "gpt-7.0-nova",
				"display_name": "GPT-7.0 Nova",
				"description": "Brand new frontier model",
				"visibility": "list",
				"supported_in_api": true,
				"context_window": 600000,
				"max_context_window": 1000000,
				"input_modalities": ["text", "image"],
				"supported_reasoning_levels": [
					{"effort": "low"},
					{"effort": "medium"},
					{"effort": "high"},
					{"effort": "xhigh"}
				]
			},
			{
				"slug": "gpt-reserve",
				"display_name": "GPT-Reserve",
				"visibility": "hide",
				"supported_in_api": true,
				"context_window": 272000,
				"input_modalities": ["text"]
			},
			{
				"slug": "gpt-web-only",
				"display_name": "Web Only",
				"visibility": "list",
				"supported_in_api": false,
				"context_window": 128000
			}
		]
	}`)

	models, err := ParseModels(raw)
	if err != nil {
		t.Fatalf("ParseModels error: %v", err)
	}
	byID := make(map[string]*registry.ModelInfo, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	sol := byID["gpt-6.2-sol"]
	if sol == nil || sol.ContextLength != 512000 || sol.DisplayName != "GPT-6.2-Sol Live" {
		t.Fatalf("unexpected gpt-6.2-sol: %+v", sol)
	}
	if sol.Thinking == nil || !slices.Equal(sol.Thinking.Levels, []string{"low", "high", "ultra"}) {
		t.Fatalf("unexpected gpt-6.2-sol thinking: %+v", sol.Thinking)
	}

	nova := byID["gpt-7.0-nova"]
	if nova == nil {
		t.Fatal("missing newly discovered gpt-7.0-nova")
	}
	if nova.OwnedBy != "openai" || nova.Type != "openai" || nova.DisplayName != "GPT-7.0 Nova" || nova.ContextLength != 600000 || nova.MaxCompletionTokens <= 0 {
		t.Fatalf("unexpected gpt-7.0-nova info: %+v", nova)
	}
	if nova.Thinking == nil || !slices.Equal(nova.Thinking.Levels, []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("unexpected gpt-7.0-nova thinking: %+v", nova.Thinking)
	}
	if !slices.Equal(nova.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("unexpected gpt-7.0-nova modalities: %v", nova.SupportedInputModalities)
	}
	if nova.NativeCapabilities == nil || nova.NativeCapabilities.WebSearch == nil || !*nova.NativeCapabilities.WebSearch {
		t.Fatalf("expected web_search capability on synthesized Codex model: %+v", nova.NativeCapabilities)
	}

	if _, ok := byID["gpt-reserve"]; !ok {
		t.Fatal("expected supported_in_api=true hidden model gpt-reserve to be included")
	}
	if _, ok := byID["gpt-web-only"]; ok {
		t.Fatal("expected supported_in_api=false model gpt-web-only to be excluded")
	}
	if _, ok := byID["gpt-image-2"]; !ok {
		t.Fatal("expected Codex image builtins to be preserved")
	}
}

func TestFetchModelsHeadersAndErrors(t *testing.T) {
	var gotAuth, gotAccount, gotOriginator, gotClientVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get("Chatgpt-Account-Id")
		gotOriginator = r.Header.Get("Originator")
		gotClientVersion = r.URL.Query().Get("client_version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-7.0-nova","display_name":"GPT-7.0 Nova","supported_in_api":true,"context_window":400000}]}`))
	}))
	defer server.Close()

	models, err := FetchModels(context.Background(), server.Client(), server.URL, "secret-token", "acct-123", "0.169.0", nil)
	if err != nil {
		t.Fatalf("FetchModels failed: %v", err)
	}
	if gotAuth != "Bearer secret-token" || gotAccount != "acct-123" || gotOriginator == "" || gotClientVersion != "0.169.0" {
		t.Fatalf("unexpected request headers/query: auth=%q acct=%q orig=%q ver=%q", gotAuth, gotAccount, gotOriginator, gotClientVersion)
	}
	found := false
	for _, m := range models {
		if m.ID == "gpt-7.0-nova" {
			found = true
		}
	}
	if !found {
		t.Fatalf("gpt-7.0-nova not in fetched models: %+v", models)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"sensitive upstream message"}`))
	}))
	defer errServer.Close()

	_, err = FetchModels(context.Background(), errServer.Client(), errServer.URL, "secret-token", "acct-123", "", nil)
	var httpErr HTTPError
	if !errors.As(err, &httpErr) || httpErr.Code != http.StatusUnauthorized {
		t.Fatalf("expected HTTPError 401, got %v", err)
	}
}

func TestParseModelsRejectsEmptyCatalog(t *testing.T) {
	if _, err := ParseModels([]byte(`{"models":[]}`)); err == nil {
		t.Fatal("expected empty models list to return an error")
	}
	if _, err := ParseModels([]byte(`{"models":[{"slug":"web-only","supported_in_api":false}]}`)); err == nil {
		t.Fatal("expected all-unsupported models list to return an error")
	}
}
