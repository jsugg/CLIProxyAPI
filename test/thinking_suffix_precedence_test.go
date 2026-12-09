package test

import (
	"fmt"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// TestThinkingSuffixOverridesRequestEffort checks that a "(level)" model suffix
// wins over a conflicting effort in every inbound format and for every target.
func TestThinkingSuffixOverridesRequestEffort(t *testing.T) {
	registerTestModelsForProviders(t, fmt.Sprintf("thinking-suffix-precedence-%d", time.Now().UnixNano()))

	inputs := map[string]struct{ withEffort, withoutEffort string }{
		"openai": {
			withEffort:    `{"reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`,
			withoutEffort: `{"messages":[{"role":"user","content":"hi"}]}`,
		},
		"openai-response": {
			withEffort:    `{"reasoning":{"effort":"low"},"input":"hi"}`,
			withoutEffort: `{"input":"hi"}`,
		},
		"claude": {
			withEffort:    `{"max_tokens":200000,"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`,
			withoutEffort: `{"max_tokens":200000,"messages":[{"role":"user","content":"hi"}]}`,
		},
		"gemini": {
			withEffort:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"low"}}}`,
			withoutEffort: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
	}
	targets := []struct {
		to, model string
		// noIntent is the effort applied today when neither the model nor the body sets one.
		noIntent map[string]string
	}{
		{to: "openai", model: "level-model", noIntent: map[string]string{}},
		{to: "codex", model: "level-model", noIntent: map[string]string{"openai": "medium", "claude": "medium", "gemini": "medium"}},
		{to: "claude", model: "claude-sonnet-4-6-model", noIntent: map[string]string{}},
		{to: "gemini", model: "gemini-mixed-model", noIntent: map[string]string{}},
		{to: "antigravity", model: "gemini-mixed-model", noIntent: map[string]string{}},
	}
	for _, target := range targets {
		for from, input := range inputs {
			for _, tc := range []struct {
				name, suffix, body, want string
			}{
				{name: "suffix beats conflicting effort", suffix: "(high)", body: input.withEffort, want: "high"},
				{name: "suffix only", suffix: "(high)", body: input.withoutEffort, want: "high"},
				{name: "effort only", body: input.withEffort, want: "low"},
				{name: "neither", body: input.withoutEffort, want: target.noIntent[from]},
			} {
				t.Run(from+"->"+target.to+"/"+tc.name, func(t *testing.T) {
					translated := sdktranslator.TranslateRequest(sdktranslator.FromString(from), sdktranslator.FromString(target.to), target.model, []byte(tc.body), true)
					if target.to == "claude" {
						doc := ojson.NewDoc(translated)
						if errSet := doc.Set("max_tokens", 200000); errSet != nil {
							t.Fatal(errSet)
						}
						translated = doc.Bytes()
					}
					out, errApply := thinking.ApplyThinking(translated, target.model+tc.suffix, from, target.to, target.to)
					if errApply != nil {
						t.Fatalf("ApplyThinking() error = %v", errApply)
					}
					if got := thinking.ExtractTranslatedReasoningEffort(out, target.to); got != tc.want {
						t.Fatalf("effort = %q, want %q; body=%s", got, tc.want, out)
					}
				})
			}
		}
	}
}
