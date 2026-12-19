package codex

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const (
	// DefaultModelsBaseURL is the upstream ChatGPT Codex backend endpoint for model discovery.
	DefaultModelsBaseURL = "https://chatgpt.com/backend-api/codex"
	// DefaultModelsClientVersion is sent as the client_version query parameter when discovering models.
	DefaultModelsClientVersion = "0.169.0"

	defaultCodexModelsOriginator = "codex_cli_rs"
	defaultCodexModelsUserAgent  = "codex_cli_rs/0.169.0 (Mac OS 26.3.1; arm64) iTerm.app/3.6.9"
	maxCodexModelsResponseBytes  = 8 << 20
	maxCodexCatalogModels        = 1024
	defaultCodexMaxOutputTokens  = 128000
)

// HTTPError records a non-2xx upstream status code without exposing response bodies or secrets.
type HTTPError struct {
	Code int
}

func (e HTTPError) Error() string {
	return fmt.Sprintf("codex: models request failed with status %d", e.Code)
}

type codexModelsResponse struct {
	Models []codexModelEntry `json:"models"`
}

type codexModelEntry struct {
	Slug                     string                `json:"slug"`
	DisplayName              string                `json:"display_name"`
	Description              string                `json:"description"`
	Visibility               string                `json:"visibility"`
	SupportedInAPI           *bool                 `json:"supported_in_api"`
	ContextWindow            int                   `json:"context_window"`
	MaxContextWindow         int                   `json:"max_context_window"`
	InputModalities          []string              `json:"input_modalities"`
	SupportedReasoningLevels []codexReasoningLevel `json:"supported_reasoning_levels"`
}

type codexReasoningLevel struct {
	Effort string `json:"effort"`
}

// FetchModels queries the upstream Codex /models endpoint for one account and returns
// its discovered ModelInfo catalog (including built-in Codex image models).
func FetchModels(ctx context.Context, client *http.Client, baseURL, accessToken, accountID, clientVersion string, attrs map[string]string) ([]*registry.ModelInfo, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("codex: missing access token")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = DefaultModelsBaseURL
	}
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" {
		clientVersion = DefaultModelsClientVersion
	}
	u, err := url.Parse(baseURL + "/models")
	if err != nil {
		return nil, fmt.Errorf("codex: invalid models url: %w", err)
	}
	q := u.Query()
	q.Set("client_version", clientVersion)
	u.RawQuery = q.Encode()

	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("codex: create models request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Originator", defaultCodexModelsOriginator)
	req.Header.Set("User-Agent", defaultCodexModelsUserAgent)
	if accountID = strings.TrimSpace(accountID); accountID != "" {
		req.Header.Set("Chatgpt-Account-Id", accountID)
	}
	if len(attrs) > 0 {
		util.ApplyCustomHeadersFromAttrs(req, attrs)
	}

	var httpClient http.Client
	if client != nil {
		httpClient = *client
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("codex: models request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, HTTPError{Code: resp.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCodexModelsResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("codex: read models response: %w", err)
	}
	if len(raw) > maxCodexModelsResponseBytes {
		return nil, fmt.Errorf("codex: models response exceeds size limit")
	}
	return ParseModels(raw)
}

// ParseModels decodes a Codex /models JSON payload into ModelInfo entries, enriching
// known models from static metadata and synthesizing complete entries for new models.
func ParseModels(raw []byte) ([]*registry.ModelInfo, error) {
	var payload codexModelsResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("codex: decode models response: %w", err)
	}
	if payload.Models == nil {
		return nil, fmt.Errorf("codex: missing models array")
	}
	if len(payload.Models) > maxCodexCatalogModels {
		return nil, fmt.Errorf("codex: models catalog exceeds limit")
	}

	seen := make(map[string]struct{}, len(payload.Models))
	out := make([]*registry.ModelInfo, 0, len(payload.Models))
	for _, entry := range payload.Models {
		slug := strings.TrimSpace(entry.Slug)
		if slug == "" {
			continue
		}
		if entry.SupportedInAPI != nil && !*entry.SupportedInAPI {
			continue
		}
		key := strings.ToLower(slug)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, buildCodexModelInfo(slug, entry))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("codex: no API-supported models in response")
	}
	return registry.WithCodexBuiltins(out), nil
}

func buildCodexModelInfo(slug string, entry codexModelEntry) *registry.ModelInfo {
	var info *registry.ModelInfo
	if static := registry.LookupStaticModelInfoByChannel(slug, "codex"); static != nil {
		cloned := *static
		if static.Thinking != nil {
			th := *static.Thinking
			th.Levels = slices.Clone(static.Thinking.Levels)
			cloned.Thinking = &th
		}
		if static.NativeCapabilities != nil {
			nc := *static.NativeCapabilities
			if static.NativeCapabilities.WebSearch != nil {
				ws := *static.NativeCapabilities.WebSearch
				nc.WebSearch = &ws
			}
			cloned.NativeCapabilities = &nc
		}
		cloned.SupportedParameters = slices.Clone(static.SupportedParameters)
		cloned.SupportedInputModalities = slices.Clone(static.SupportedInputModalities)
		cloned.SupportedOutputModalities = slices.Clone(static.SupportedOutputModalities)
		info = &cloned
	} else {
		webSearch := true
		info = &registry.ModelInfo{
			ID:                         slug,
			Object:                     "model",
			OwnedBy:                    "openai",
			Type:                       "openai",
			DisplayName:                slug,
			MaxCompletionTokens:        defaultCodexMaxOutputTokens,
			SupportedParameters:        []string{"tools"},
			SupportedInputModalities:   []string{"text"},
			SupportedOutputModalities:  []string{"text"},
			NativeCapabilities:         &registry.NativeCapabilities{WebSearch: &webSearch},
			SupportConfigurationUpdate: true,
		}
	}

	info.ID = slug
	if name := strings.TrimSpace(entry.DisplayName); name != "" {
		info.DisplayName = name
	}
	if desc := strings.TrimSpace(entry.Description); desc != "" {
		info.Description = desc
	}
	if entry.ContextWindow > 0 {
		info.ContextLength = entry.ContextWindow
	} else if entry.MaxContextWindow > 0 && info.ContextLength == 0 {
		info.ContextLength = entry.MaxContextWindow
	}
	if entry.MaxContextWindow > 0 {
		info.MaxContextLength = entry.MaxContextWindow
	} else if entry.ContextWindow > 0 {
		info.MaxContextLength = entry.ContextWindow
	}
	if info.MaxCompletionTokens <= 0 {
		info.MaxCompletionTokens = defaultCodexMaxOutputTokens
	}
	if modalities := normalizeCodexModalities(entry.InputModalities); len(modalities) > 0 {
		info.SupportedInputModalities = modalities
		info.ExplicitInputModalities = true
	}
	if levels := extractCodexReasoningLevels(entry.SupportedReasoningLevels); len(levels) > 0 {
		if info.Thinking == nil {
			info.Thinking = &registry.ThinkingSupport{}
		}
		info.Thinking.Levels = levels
		info.ExplicitThinking = true
	}
	return info
}

func normalizeCodexModalities(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, m := range raw {
		v := strings.ToLower(strings.TrimSpace(m))
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func extractCodexReasoningLevels(levels []codexReasoningLevel) []string {
	if len(levels) == 0 {
		return nil
	}
	out := make([]string, 0, len(levels))
	seen := make(map[string]struct{}, len(levels))
	for _, lv := range levels {
		e := strings.ToLower(strings.TrimSpace(lv.Effort))
		if e == "" {
			continue
		}
		if _, ok := seen[e]; ok {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	return out
}
