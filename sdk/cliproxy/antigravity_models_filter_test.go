package cliproxy

import (
	"slices"
	"testing"
)

func TestFilterAntigravityModelsNilCatalogPreservesModels(t *testing.T) {
	models := []*ModelInfo{
		{ID: "gemini-3-flash"},
		{ID: "gemini-3.1-flash-lite"},
	}

	filtered := filterAntigravityModels(models, antigravityModelCapabilityHints{})
	if len(filtered) != len(models) {
		t.Fatalf("nil catalog filtered %d of %d models", len(models)-len(filtered), len(models))
	}

	for i := range models {
		if filtered[i] != models[i] {
			t.Fatalf("model %d changed when catalog was unknown", i)
		}
	}
}

func TestFilterAntigravityModelsEmptyCatalogFiltersModels(t *testing.T) {
	models := []*ModelInfo{{ID: "gemini-3-flash"}}

	filtered := filterAntigravityModels(models, antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{},
	})
	if len(filtered) != 0 {
		t.Fatalf("empty known catalog preserved %d models", len(filtered))
	}
}

func TestFilterAntigravityModelsSynthesizesLiveDiscoveredModels(t *testing.T) {
	body := []byte(`{
		"models": {
			"gemini-4-neon-low": {"displayName": "Gemini Neon (Low)", "maxTokens": 1048576, "maxOutputTokens": 262144, "supportsThinking": true, "supportsImages": true, "supportsVideo": true, "recommended": true},
			"gemini-4-neon-xhigh": {"displayName": "Gemini Neon (XHigh)", "maxTokens": 1048576, "maxOutputTokens": 262144, "supportsThinking": true, "supportsImages": true, "supportsVideo": true, "recommended": true},
			"gemini-helium-low": {"displayName": "Gemini Helium (Low)", "maxTokens": 1048576, "maxOutputTokens": 262144, "supportsThinking": true, "supportsImages": true, "supportsVideo": true, "recommended": true},
			"gemini-helium-high": {"displayName": "Gemini Helium (High)", "maxTokens": 1048576, "maxOutputTokens": 262144, "supportsThinking": true, "supportsImages": true, "supportsVideo": true, "recommended": true},
			"gemini-helium-xhigh": {"displayName": "Gemini Helium (XHigh)", "maxTokens": 1048576, "maxOutputTokens": 262144, "supportsThinking": true, "supportsImages": true, "supportsVideo": true, "recommended": true},
			"gemini-nano-banana-3": {"displayName": "Nano Banana 3", "maxTokens": 131072, "maxOutputTokens": 65536, "supportsImages": true},
			"gemini-4-hydrogen-sonar": {"maxTokens": 1048576, "maxOutputTokens": 65536, "supportsThinking": true, "supportsImages": true, "supportsVideo": true, "recommended": true},
			"tab_flash_lite_preview": {"maxTokens": 16384, "maxOutputTokens": 4096}
		},
		"groupedModels": {
			"gemini-4-neon": {
				"displayName": "Gemini Neon",
				"supportedThinkingLevels": [
					{"thinkingSuffix": "low", "thinkingDisplayName": "Low"},
					{"thinkingSuffix": "xhigh", "thinkingDisplayName": "Extra High"}
				]
			},
			"gemini-helium": {
				"displayName": "Gemini Helium",
				"supportedThinkingLevels": [
					{"thinkingSuffix": "low", "thinkingDisplayName": "Low"},
					{"thinkingSuffix": "high", "thinkingDisplayName": "High"},
					{"thinkingSuffix": "xhigh", "thinkingDisplayName": "Extra High"}
				]
			}
		},
		"imageGenerationModelIds": ["gemini-nano-banana-3"],
		"webSearchModelIds": ["gemini-4-hydrogen-sonar"]
	}`)

	hints, ok := parseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("parseAntigravityModelCapabilityHints failed")
	}
	staticModels := []*ModelInfo{
		{ID: "gemini-4-neon-xhigh", DisplayName: "Gemini 4 Neon", ContextLength: 1048576},
		{ID: "gemini-3-flash", DisplayName: "Gemini 3 Flash"},
	}

	got := filterAntigravityModels(staticModels, hints)
	got = applyAntigravityFetchedModelCapabilities(got, hints)
	byID := make(map[string]*ModelInfo, len(got))
	for _, m := range got {
		byID[m.ID] = m
	}

	if len(byID) != 4 {
		t.Fatalf("got %d models (%v), want 4 (gemini-4-neon-xhigh, gemini-helium-xhigh, gemini-nano-banana-3, gemini-4-hydrogen-sonar)", len(byID), byID)
	}
	if byID["gemini-4-neon-xhigh"].DisplayName != "Gemini 4 Neon" {
		t.Fatalf("static model was overwritten: %+v", byID["gemini-4-neon-xhigh"])
	}
	if _, found := byID["gemini-3-flash"]; found {
		t.Fatal("unentitled static model gemini-3-flash was not filtered out")
	}
	helium := byID["gemini-helium-xhigh"]
	if helium == nil || helium.DisplayName != "Gemini Helium" || helium.ContextLength != 1048576 || helium.MaxCompletionTokens != 262144 {
		t.Fatalf("unexpected synthesized gemini-helium-xhigh: %+v", helium)
	}
	if helium.Thinking == nil || !slices.Equal(helium.Thinking.Levels, []string{"low", "high", "xhigh"}) {
		t.Fatalf("unexpected gemini-helium-xhigh thinking: %+v", helium.Thinking)
	}
	banana := byID["gemini-nano-banana-3"]
	if banana == nil || banana.DisplayName != "Nano Banana 3" || !slices.Equal(banana.SupportedOutputModalities, []string{"text", "image"}) {
		t.Fatalf("unexpected synthesized gemini-nano-banana-3: %+v", banana)
	}
	sonar := byID["gemini-4-hydrogen-sonar"]
	if sonar == nil || !sonar.SupportsWebSearch || sonar.Thinking == nil {
		t.Fatalf("unexpected synthesized gemini-4-hydrogen-sonar: %+v", sonar)
	}
}
