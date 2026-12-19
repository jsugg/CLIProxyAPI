package claude

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const (
	// DefaultModelsBaseURL is the official Anthropic API origin for live model discovery.
	DefaultModelsBaseURL = "https://api.anthropic.com"

	claudeModelsAPIVersion      = "2023-06-01"
	claudeModelsOAuthBeta       = "oauth-2025-04-20"
	claudeModelsOAuthUserAgent  = "claude-cli/2.1.325 (external, cli)"
	maxClaudeModelsResponseSize = 4 << 20
	maxClaudeModelsPages        = 10
	maxClaudeCatalogModels      = 1024
)

// IsOAuthToken reports whether token uses Anthropic's OAuth/setup-token prefix.
func IsOAuthToken(token string) bool {
	return strings.Contains(token, "sk-ant-oat")
}

// HTTPError records a non-2xx upstream status code without exposing response bodies or secrets.
type HTTPError struct {
	Code int
}

func (e HTTPError) Error() string {
	return fmt.Sprintf("claude: models request failed with status %d", e.Code)
}

type claudeModelsPage struct {
	Data    []CatalogModel `json:"data"`
	HasMore bool           `json:"has_more"`
	LastID  string         `json:"last_id"`
}

// CatalogModel mirrors an entry returned by Anthropic's GET /v1/models endpoint.
type CatalogModel struct {
	ID             string              `json:"id"`
	DisplayName    string              `json:"display_name"`
	CreatedAt      string              `json:"created_at"`
	MaxInputTokens int                 `json:"max_input_tokens"`
	MaxTokens      int                 `json:"max_tokens"`
	Lifecycle      string              `json:"lifecycle"`
	Capabilities   *ClaudeCapabilities `json:"capabilities"`
}

type ClaudeCapabilities struct {
	Effort      *ClaudeEffortCapability      `json:"effort"`
	ImageInput  *ClaudeSupportedFlag         `json:"image_input"`
	ServerTools *ClaudeServerToolsCapability `json:"server_tools"`
	Thinking    *ClaudeThinkingCapability    `json:"thinking"`
}

type ClaudeSupportedFlag struct {
	Supported bool `json:"supported"`
}

type ClaudeEffortCapability struct {
	Supported bool                 `json:"supported"`
	Low       *ClaudeSupportedFlag `json:"low"`
	Medium    *ClaudeSupportedFlag `json:"medium"`
	High      *ClaudeSupportedFlag `json:"high"`
	XHigh     *ClaudeSupportedFlag `json:"xhigh"`
	Max       *ClaudeSupportedFlag `json:"max"`
}

type ClaudeServerToolsCapability struct {
	Supported bool                 `json:"supported"`
	WebSearch *ClaudeSupportedFlag `json:"web_search"`
}

type ClaudeThinkingCapability struct {
	Supported bool                      `json:"supported"`
	Types     *ClaudeThinkingTypesFlags `json:"types"`
}

type ClaudeThinkingTypesFlags struct {
	Enabled      *ClaudeSupportedFlag `json:"enabled"`
	Adaptive     *ClaudeSupportedFlag `json:"adaptive"`
	Disabled     *ClaudeSupportedFlag `json:"disabled"`
	BetweenTools *ClaudeSupportedFlag `json:"between_tools"`
}

// FetchModels paginates GET /v1/models against Anthropic using either an OAuth access token
// or an API key and converts the returned models into ModelInfo entries.
func FetchModels(ctx context.Context, client *http.Client, baseURL, token string, isAPIKey bool) ([]*registry.ModelInfo, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("claude: missing credential")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = DefaultModelsBaseURL
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var httpClient http.Client
	if client != nil {
		httpClient = *client
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	var all []CatalogModel
	seenCursors := make(map[string]struct{})
	afterID := ""
	for pageNum := 0; pageNum < maxClaudeModelsPages; pageNum++ {
		u, err := url.Parse(baseURL + "/v1/models")
		if err != nil {
			return nil, fmt.Errorf("claude: invalid models url: %w", err)
		}
		q := u.Query()
		q.Set("limit", "100")
		if afterID != "" {
			q.Set("after_id", afterID)
		}
		u.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("claude: create models request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("anthropic-version", claudeModelsAPIVersion)
		if isAPIKey {
			req.Header.Set("x-api-key", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("anthropic-beta", claudeModelsOAuthBeta)
			req.Header.Set("User-Agent", claudeModelsOAuthUserAgent)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("claude: models request failed: %w", err)
		}
		raw, errRead := io.ReadAll(io.LimitReader(resp.Body, maxClaudeModelsResponseSize+1))
		_ = resp.Body.Close()
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return nil, HTTPError{Code: resp.StatusCode}
		}
		if errRead != nil {
			return nil, fmt.Errorf("claude: read models response: %w", errRead)
		}
		if len(raw) > maxClaudeModelsResponseSize {
			return nil, fmt.Errorf("claude: models response exceeds size limit")
		}
		page, errParse := parseModelsPage(raw)
		if errParse != nil {
			return nil, errParse
		}
		all = append(all, page.Data...)
		if len(all) >= maxClaudeCatalogModels {
			all = all[:maxClaudeCatalogModels]
			break
		}
		next := strings.TrimSpace(page.LastID)
		if !page.HasMore || next == "" {
			break
		}
		if _, looped := seenCursors[next]; looped {
			break
		}
		seenCursors[next] = struct{}{}
		afterID = next
	}
	models := BuildModelInfos(all)
	if len(models) == 0 {
		return nil, fmt.Errorf("claude: no models in response")
	}
	return models, nil
}

func parseModelsPage(raw []byte) (claudeModelsPage, error) {
	var page claudeModelsPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return claudeModelsPage{}, fmt.Errorf("claude: decode models response: %w", err)
	}
	if page.Data == nil {
		return claudeModelsPage{}, fmt.Errorf("claude: missing data array")
	}
	return page, nil
}

// BuildModelInfos converts live Anthropic /v1/models entries into ModelInfo slices,
// using static models.json only as optional enrichment rather than an allowlist.
func BuildModelInfos(entries []CatalogModel) []*registry.ModelInfo {
	if len(entries) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(entries))
	out := make([]*registry.ModelInfo, 0, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, buildClaudeModelInfo(id, entry))
	}
	return out
}

func buildClaudeModelInfo(id string, entry CatalogModel) *registry.ModelInfo {
	var info *registry.ModelInfo
	if static := registry.LookupStaticModelInfoByChannel(id, "claude"); static != nil {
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
		cloned.SupportedInputModalities = slices.Clone(static.SupportedInputModalities)
		cloned.SupportedOutputModalities = slices.Clone(static.SupportedOutputModalities)
		info = &cloned
	} else {
		info = &registry.ModelInfo{
			ID:                        id,
			Object:                    "model",
			OwnedBy:                   "anthropic",
			Type:                      "claude",
			DisplayName:               id,
			ContextLength:             registry.DefaultClaudeMaxInputTokens,
			MaxCompletionTokens:       registry.DefaultClaudeMaxOutputTokens,
			SupportedInputModalities:  []string{"text", "image"},
			SupportedOutputModalities: []string{"text"},
		}
	}

	info.ID = id
	if name := strings.TrimSpace(entry.DisplayName); name != "" {
		info.DisplayName = name
	}
	if ts := strings.TrimSpace(entry.CreatedAt); ts != "" {
		if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			info.Created = parsed.Unix()
		}
	}
	if entry.MaxInputTokens > 0 {
		info.ContextLength = entry.MaxInputTokens
	}
	if entry.MaxTokens > 0 {
		info.MaxCompletionTokens = entry.MaxTokens
	}

	caps := entry.Capabilities
	if caps != nil {
		if caps.ImageInput != nil {
			if caps.ImageInput.Supported {
				info.SupportedInputModalities = []string{"text", "image"}
			} else {
				info.SupportedInputModalities = []string{"text"}
			}
		}
		if caps.ServerTools != nil && caps.ServerTools.WebSearch != nil {
			ws := caps.ServerTools.Supported && caps.ServerTools.WebSearch.Supported
			if info.NativeCapabilities == nil {
				info.NativeCapabilities = &registry.NativeCapabilities{}
			}
			info.NativeCapabilities.WebSearch = &ws
		}
		if caps.Thinking != nil {
			info.Thinking = buildClaudeThinkingSupport(caps, info.MaxCompletionTokens)
		}
	}
	return info
}

func buildClaudeThinkingSupport(caps *ClaudeCapabilities, maxTokens int) *registry.ThinkingSupport {
	if caps == nil || caps.Thinking == nil || !caps.Thinking.Supported {
		return nil
	}
	ts := &registry.ThinkingSupport{}
	if caps.Effort != nil && caps.Effort.Supported {
		for _, pair := range []struct {
			name string
			flag *ClaudeSupportedFlag
		}{
			{"low", caps.Effort.Low},
			{"medium", caps.Effort.Medium},
			{"high", caps.Effort.High},
			{"xhigh", caps.Effort.XHigh},
			{"max", caps.Effort.Max},
		} {
			if pair.flag != nil && pair.flag.Supported {
				ts.Levels = append(ts.Levels, pair.name)
			}
		}
	}
	if types := caps.Thinking.Types; types != nil {
		if types.Adaptive != nil && types.Adaptive.Supported {
			ts.DynamicAllowed = true
		}
		if types.Disabled != nil && types.Disabled.Supported {
			ts.ZeroAllowed = true
		} else if types.BetweenTools != nil && types.BetweenTools.Supported {
			ts.ZeroAllowed = true
			ts.DisableType = "between_tools"
		}
		if types.Enabled != nil && types.Enabled.Supported {
			ts.Min = 1024
			maxBudget := 128000
			if maxTokens > maxBudget {
				maxBudget = maxTokens
			}
			ts.Max = maxBudget
		}
	} else {
		ts.Min = 1024
		ts.Max = 128000
		ts.ZeroAllowed = true
	}
	return ts
}
