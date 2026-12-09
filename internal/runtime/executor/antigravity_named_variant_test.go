package executor

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A thinking level in the requested model name wins over the request's own
// setting; requests without one keep choosing the variant from the body.
func TestAntigravityNamedVariantLevelWins(t *testing.T) {
	client := newFakeAntigravityKVClient()
	useFakeAntigravityKVClient(t, client, true, nil)
	auth := newIssue7865TestAuth("named-variant")
	scope := strings.Repeat("e", 64)
	auth.Attributes = map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope}
	key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + scope
	client.values[key] = mustAntigravityJSON(t, map[string]any{
		"scope": scope,
		"models": map[string]string{
			"gemini-neon-medium": "NEON_MEDIUM", "gemini-neon-xhigh": "NEON_XHIGH",
			"claude-named-low": "CLAUDE_LOW", "claude-named-high": "CLAUDE_HIGH",
		},
		"thinkingGroups": map[string]map[string]int{
			"gemini-neon":  {"medium": 60000, "xhigh": 80000},
			"claude-named": {"low": 40000, "high": 50000},
		},
	})
	type want struct {
		model, enum, level string
		max                int64
	}
	neonXHigh := want{"gemini-neon-xhigh", "NEON_XHIGH", "XHIGH", 80000}
	neonMedium := want{"gemini-neon-medium", "NEON_MEDIUM", "MEDIUM", 60000}
	for _, format := range []struct {
		name                                string
		format                              sdktranslator.Format
		path, medium, none, withoutThinking string
	}{
		{"OpenAI chat", sdktranslator.FormatOpenAI, antigravityStreamPath,
			`{"reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`,
			`{"reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`,
			`{"messages":[{"role":"user","content":"hi"}]}`},
		{"Responses", sdktranslator.FormatOpenAIResponse, antigravityStreamPath,
			`{"reasoning":{"effort":"medium"},"input":"hi"}`,
			`{"reasoning":{"effort":"none"},"input":"hi"}`,
			`{"input":"hi"}`},
		{"Claude", sdktranslator.FormatClaude, antigravityStreamPath,
			`{"thinking":{"type":"adaptive"},"output_config":{"effort":"medium"},"messages":[{"role":"user","content":"hi"}]}`,
			`{"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`,
			`{"messages":[{"role":"user","content":"hi"}]}`},
		{"Gemini", sdktranslator.FormatGemini, antigravityGeneratePath,
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"medium"}}}`,
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`,
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	} {
		for _, tc := range []struct {
			name, model, payload string
			want                 want
		}{
			{"named level beats conflicting effort", "gemini-neon-xhigh", format.medium, neonXHigh},
			{"named level beats disabled thinking", "gemini-neon-xhigh", format.none, neonXHigh},
			{"named level only is unchanged", "gemini-neon-xhigh", format.withoutThinking, want{"gemini-neon-xhigh", "NEON_XHIGH", "", 0}},
			{"effort only selects the variant", "gemini-neon", format.medium, neonMedium},
			{"neither is unchanged", "gemini-neon", format.withoutThinking, want{"gemini-neon", "", "", 0}},
			{"parenthesised suffix beats the named level", "gemini-neon-xhigh(medium)", format.withoutThinking, neonMedium},
		} {
			t.Run(format.name+"/"+tc.name, func(t *testing.T) {
				got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, tc.model, format.format, tc.payload, format.path)
				assertAntigravityThinkingGroupRequest(t, got, "model", tc.want.model, tc.want.enum, tc.want.level, tc.want.max)
			})
		}
	}
	t.Run("Claude model named level beats conflicting effort", func(t *testing.T) {
		payload := `{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`
		got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "claude-named-high", sdktranslator.FormatClaude, payload, antigravityStreamPath)
		assertAntigravityThinkingGroupRequest(t, got, "model", "claude-named-high", "CLAUDE_HIGH", "HIGH", 50000)
	})
}
