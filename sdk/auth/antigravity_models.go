package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityModelBaseURLDaily is the default Cloud Code endpoint for Antigravity model discovery.
	AntigravityModelBaseURLDaily = "https://daily-cloudcode-pa.googleapis.com"
	// AntigravityModelsPath is the upstream path for per-account model capability discovery.
	AntigravityModelsPath = "/v1internal:fetchAvailableModels"
	// AntigravityPersistedHintsMetaKey is the auth metadata key storing persisted model capability hints.
	AntigravityPersistedHintsMetaKey = "antigravity_capability_hints"

	antigravityMaxCatalogModels = 1024
	antigravityMaxModelIDBytes  = 256
)

// AntigravityProbeStatus classifies the outcome of an Antigravity model discovery request.
type AntigravityProbeStatus int

const (
	AntigravityProbeStatusSuccess AntigravityProbeStatus = iota
	AntigravityProbeStatusAuthError
	AntigravityProbeStatusTransientError
	AntigravityProbeStatusForbidden
)

// AntigravityDiscoveredModel holds live per-model metadata from fetchAvailableModels
// so models absent from static models.json can still be published and routed.
type AntigravityDiscoveredModel struct {
	ID               string
	DisplayName      string
	GroupID          string
	GroupDisplayName string
	IsGroupCanonical bool
	ThinkingLevels   []string
	MaxTokens        int
	MaxOutputTokens  int
	SupportsThinking bool
	SupportsImages   bool
	SupportsVideo    bool
	ImageGeneration  bool
	Recommended      bool
	AgentListed      bool
}

// AntigravityModelCapabilityHints holds normalized per-account model IDs and web-search capability IDs.
type AntigravityModelCapabilityHints struct {
	WebSearchModelIDs map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs map[string]struct{}
	// DiscoveredModels holds normalized live model metadata keyed by normalized ID.
	DiscoveredModels map[string]AntigravityDiscoveredModel
	// ImageGenerationModelIDs records upstream model IDs listed in imageGenerationModelIds.
	ImageGenerationModelIDs map[string]bool
	// ModelEnums maps upstream model IDs to their advertised model enum strings.
	ModelEnums map[string]string
	// ThinkingGroups maps catalog group IDs and declared variant suffixes to output token limits.
	ThinkingGroups map[string]map[string]int
	// ThinkingWebSearch contains only grouped upstream IDs that advertise web search.
	ThinkingWebSearch map[string]bool
	UpdatedAt         time.Time
	ExpiresAt         time.Time
	RouteFingerprint  string
}

// Clone returns a deep copy of the capability hints.
func (h AntigravityModelCapabilityHints) Clone() AntigravityModelCapabilityHints {
	groups := maps.Clone(h.ThinkingGroups)
	for group, levels := range groups {
		groups[group] = maps.Clone(levels)
	}
	var discovered map[string]AntigravityDiscoveredModel
	if h.DiscoveredModels != nil {
		discovered = make(map[string]AntigravityDiscoveredModel, len(h.DiscoveredModels))
		for k, v := range h.DiscoveredModels {
			v.ThinkingLevels = slices.Clone(v.ThinkingLevels)
			discovered[k] = v
		}
	}
	return AntigravityModelCapabilityHints{
		WebSearchModelIDs:       maps.Clone(h.WebSearchModelIDs),
		ModelIDs:                maps.Clone(h.ModelIDs),
		DiscoveredModels:        discovered,
		ImageGenerationModelIDs: maps.Clone(h.ImageGenerationModelIDs),
		ModelEnums:              maps.Clone(h.ModelEnums),
		ThinkingGroups:          groups,
		ThinkingWebSearch:       maps.Clone(h.ThinkingWebSearch),
		UpdatedAt:               h.UpdatedAt,
		ExpiresAt:               h.ExpiresAt,
		RouteFingerprint:        h.RouteFingerprint,
	}
}

// AntigravityCapabilityRouteFingerprint computes a credential-free SHA-256
// fingerprint of the effective proxy URL and client User-Agent used to fetch
// capability hints.
func AntigravityCapabilityRouteFingerprint(proxyURL, userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q/%q", strings.TrimSpace(proxyURL), userAgent)))
	return fmt.Sprintf("%x", sum)
}

// AntigravityModelProbeRequest configures a single-shot fetchAvailableModels probe.
type AntigravityModelProbeRequest struct {
	BaseURLs    []string
	ProxyURL    string
	AccessToken string
	ProjectID   string
	UserAgent   string
}

// FetchAntigravityAvailableModels performs a single-shot POST /v1internal:fetchAvailableModels request
// and parses the returned per-account model catalog and webSearchModelIds.
func FetchAntigravityAvailableModels(ctx context.Context, req AntigravityModelProbeRequest) (AntigravityModelCapabilityHints, AntigravityProbeStatus) {
	baseURL := ""
	for _, candidate := range req.BaseURLs {
		if trimmed := strings.TrimRight(strings.TrimSpace(candidate), "/"); trimmed != "" {
			baseURL = trimmed
			break
		}
	}
	if baseURL == "" {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	accessToken := strings.TrimSpace(req.AccessToken)
	if accessToken == "" {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusAuthError
	}
	if ctx == nil {
		ctx = context.Background()
	}

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	transport, errProxy := newAntigravityProbeTransport(req.ProxyURL)
	if errProxy != nil {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	if transport != nil {
		client.Transport = transport
		defer transport.CloseIdleConnections()
	}

	doc := ojson.NewDoc([]byte("{}"))
	if projectID := strings.TrimSpace(req.ProjectID); projectID != "" {
		doc.Set("project", projectID)
	}
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+AntigravityModelsPath, bytes.NewReader(doc.Bytes()))
	if errReq != nil {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	userAgent := strings.TrimSpace(req.UserAgent)
	if userAgent == "" {
		userAgent = AntigravityUserAgent()
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("User-Agent", userAgent)

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("antigravity model fetch: response close failed")
		}
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusAuthError
	}
	if resp.StatusCode == http.StatusForbidden {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusForbidden
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	const maxCatalogBytes = 8 << 20
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if errRead != nil || len(data) > maxCatalogBytes {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	hints, ok := ParseAntigravityModelCapabilityHints(data)
	if !ok {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	return hints, AntigravityProbeStatusSuccess
}

func newAntigravityProbeTransport(proxyURL string) (*http.Transport, error) {
	transport, mode, errProxy := proxyutil.BuildHTTPTransport(strings.TrimSpace(proxyURL))
	if errProxy != nil {
		return nil, errProxy
	}
	if transport == nil {
		if mode != proxyutil.ModeInherit || http.DefaultTransport == nil {
			transport = &http.Transport{}
		} else if base, ok := http.DefaultTransport.(*http.Transport); ok {
			if base == nil {
				transport = &http.Transport{}
			} else {
				transport = base.Clone()
			}
		} else {
			// A custom non-*http.Transport RoundTripper installed on http.DefaultTransport
			// owns its own protocol behavior.
			return nil, nil
		}
	}
	return configureAntigravityHTTP11Transport(transport), nil
}

func configureAntigravityHTTP11Transport(transport *http.Transport) *http.Transport {
	if transport == nil {
		return nil
	}
	transport.Protocols = nil
	transport.ForceAttemptHTTP2 = false
	// Wipe TLSNextProto to prevent implicit HTTP/2 upgrade.
	transport.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	// Native Antigravity sends no ALPN extension. With HTTP/2 disabled above,
	// an empty NextProtos keeps the wire shape aligned while using HTTP/1.1.
	transport.TLSClientConfig.NextProtos = nil
	return transport
}

// NormalizeAntigravityModelID normalizes an Antigravity model identifier for case-insensitive matching.
func NormalizeAntigravityModelID(modelID string) string {
	trimmed := strings.ToLower(strings.TrimSpace(modelID))
	if len(trimmed) > antigravityMaxModelIDBytes {
		return ""
	}
	return strings.Clone(trimmed)
}

func sanitizeAntigravityPersistedEndpoint(endpoint string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if trimmed == "" {
		return ""
	}
	if parsed, errParse := url.Parse(trimmed); errParse == nil && parsed.User != nil {
		parsed.User = nil
		return strings.TrimRight(parsed.String(), "/")
	}
	return trimmed
}

// ParseAntigravityModelCapabilityHints decodes a fetchAvailableModels response payload using ojson.
func ParseAntigravityModelCapabilityHints(body []byte) (AntigravityModelCapabilityHints, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return AntigravityModelCapabilityHints{}, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return AntigravityModelCapabilityHints{}, false
	}

	webSearchResult := top.Get("webSearchModelIds")
	webSearchModels := make(map[string]struct{})
	var webSearchItems []ojson.Result
	if webSearchResult.Exists() && webSearchResult.Type != ojson.Null {
		if !webSearchResult.IsArray() {
			return AntigravityModelCapabilityHints{}, false
		}
		webSearchItems = webSearchResult.Array()
		if len(webSearchItems) > antigravityMaxCatalogModels {
			return AntigravityModelCapabilityHints{}, false
		}
		for _, item := range webSearchItems {
			if item.Type != ojson.String {
				return AntigravityModelCapabilityHints{}, false
			}
			if normalized := NormalizeAntigravityModelID(item.Str); normalized != "" {
				webSearchModels[normalized] = struct{}{}
			}
		}
	}

	modelsResult := top.Get("models")
	var modelIDs map[string]struct{}
	var modelEnums map[string]string
	var thinkingGroups map[string]map[string]int
	var discoveredModels map[string]AntigravityDiscoveredModel
	if modelsResult.Exists() && modelsResult.Type != ojson.Null {
		if !modelsResult.IsObject() {
			return AntigravityModelCapabilityHints{}, false
		}
		modelMap := modelsResult.Map()
		if len(modelMap) > antigravityMaxCatalogModels {
			return AntigravityModelCapabilityHints{}, false
		}
		modelIDs = make(map[string]struct{}, len(modelMap))
		modelEnums = make(map[string]string)
		for id, entry := range modelMap {
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				modelIDs[normalized] = struct{}{}
			}
			if id == "" || len(id) > antigravityMaxModelIDBytes {
				continue
			}
			value := entry.Get("model")
			if value.Type == ojson.String && len(value.Str) <= antigravityMaxModelIDBytes && strings.TrimSpace(value.Str) != "" {
				modelEnums[strings.Clone(id)] = strings.Clone(value.Str)
			}
		}
		deprecated := parseAntigravityDeprecatedModelIDs(top.Get("deprecatedModelIds"))
		thinkingGroups = parseAntigravityThinkingGroups(top.Get("groupedModels"), modelMap, deprecated)
		discoveredModels = parseAntigravityDiscoveredModels(top, modelMap, deprecated)
	}
	imageGenModels := parseAntigravityImageGenerationModelIDs(top.Get("imageGenerationModelIds"))

	return AntigravityModelCapabilityHints{
		WebSearchModelIDs:       webSearchModels,
		ModelIDs:                modelIDs,
		DiscoveredModels:        discoveredModels,
		ImageGenerationModelIDs: imageGenModels,
		ModelEnums:              modelEnums,
		ThinkingGroups:          thinkingGroups,
		ThinkingWebSearch:       antigravityThinkingWebSearch(thinkingGroups, webSearchItems),
	}, true
}

func parseAntigravityDeprecatedModelIDs(dep ojson.Result) map[string]struct{} {
	deprecated := make(map[string]struct{})
	if dep.IsObject() {
		dep.ForEach(func(key, _ ojson.Result) bool {
			if norm := NormalizeAntigravityModelID(key.Str); norm != "" {
				deprecated[norm] = struct{}{}
			}
			return true
		})
	}
	return deprecated
}

func parseAntigravityImageGenerationModelIDs(raw ojson.Result) map[string]bool {
	if !raw.IsArray() {
		return nil
	}
	var out map[string]bool
	for _, item := range raw.Array() {
		if item.Type != ojson.String {
			continue
		}
		if norm := NormalizeAntigravityModelID(item.Str); norm != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[norm] = true
		}
	}
	return out
}

func antigravityThinkingLevelRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "minimal":
		return 1
	case "low":
		return 2
	case "medium":
		return 3
	case "high":
		return 4
	case "max":
		return 5
	case "xhigh":
		return 6
	default:
		return 0
	}
}

func isAntigravityInternalModelID(normID string) bool {
	return strings.HasPrefix(normID, "tab_") || strings.HasPrefix(normID, "chat_") || normID == "gemini-2.5-flash-thinking"
}

func parseAntigravityDiscoveredModels(top ojson.Result, modelMap map[string]ojson.Result, deprecated map[string]struct{}) map[string]AntigravityDiscoveredModel {
	if len(modelMap) == 0 {
		return nil
	}
	imageGen := make(map[string]struct{})
	if img := top.Get("imageGenerationModelIds"); img.IsArray() {
		for _, item := range img.Array() {
			if item.Type == ojson.String {
				if norm := NormalizeAntigravityModelID(item.Str); norm != "" {
					imageGen[norm] = struct{}{}
				}
			}
		}
	}
	agentListed := make(map[string]struct{})
	if sorts := top.Get("agentModelSorts"); sorts.IsArray() {
		for _, sortEntry := range sorts.Array() {
			for _, grp := range sortEntry.Get("groups").Array() {
				for _, item := range grp.Get("modelIds").Array() {
					if item.Type == ojson.String {
						if norm := NormalizeAntigravityModelID(item.Str); norm != "" {
							agentListed[norm] = struct{}{}
						}
					}
				}
			}
		}
	}

	type groupMeta struct {
		id          string
		displayName string
		levels      []string
		canonicalID string
	}
	memberGroup := make(map[string]groupMeta)
	if grouped := top.Get("groupedModels"); grouped.IsObject() {
		grouped.ForEach(func(key, entry ojson.Result) bool {
			groupID := strings.TrimSpace(key.Str)
			if groupID == "" || len(groupID) >= antigravityMaxModelIDBytes || !entry.IsObject() {
				return true
			}
			declared := entry.Get("supportedThinkingLevels")
			if !declared.IsArray() {
				return true
			}
			var levels []string
			var members []string
			canonicalID := ""
			canonicalRank := -1
			declared.ForEach(func(_, item ojson.Result) bool {
				if !item.IsObject() {
					return true
				}
				suffix := item.Get("thinkingSuffix")
				if suffix.Type != ojson.String || len(groupID)+1+len(suffix.Str) > antigravityMaxModelIDBytes || !antigravitycatalog.ValidThinkingSuffix(suffix.Str) {
					return true
				}
				level := strings.ToLower(strings.TrimSpace(suffix.Str))
				memberID := groupID + "-" + level
				member, exists := modelMap[memberID]
				if !exists || !member.IsObject() {
					return true
				}
				normMember := NormalizeAntigravityModelID(memberID)
				if normMember == "" || member.Get("isInternal").Bool() || isAntigravityInternalModelID(normMember) {
					return true
				}
				if _, isDeprecated := deprecated[normMember]; isDeprecated {
					return true
				}
				levels = append(levels, strings.Clone(level))
				members = append(members, normMember)
				rank := antigravityThinkingLevelRank(level)
				if rank >= canonicalRank {
					canonicalRank = rank
					canonicalID = normMember
				}
				return true
			})
			if len(members) == 0 {
				return true
			}
			meta := groupMeta{
				id:          strings.Clone(groupID),
				displayName: strings.Clone(strings.TrimSpace(entry.Get("displayName").Str)),
				levels:      levels,
				canonicalID: canonicalID,
			}
			for _, m := range members {
				memberGroup[m] = meta
			}
			return true
		})
	}

	var discovered map[string]AntigravityDiscoveredModel
	for id, entry := range modelMap {
		normID := NormalizeAntigravityModelID(id)
		if normID == "" || !entry.IsObject() {
			continue
		}
		if entry.Get("isInternal").Bool() || isAntigravityInternalModelID(normID) {
			continue
		}
		if _, isDeprecated := deprecated[normID]; isDeprecated {
			continue
		}
		displayName := strings.Clone(strings.TrimSpace(entry.Get("displayName").Str))
		recommended := entry.Get("recommended").Bool()
		_, isImageGen := imageGen[normID]
		_, isAgentListed := agentListed[normID]
		gm, inGroup := memberGroup[normID]
		if !inGroup && displayName == "" && !recommended && !isImageGen && !isAgentListed {
			continue
		}
		rec := AntigravityDiscoveredModel{
			ID:               strings.Clone(strings.TrimSpace(id)),
			DisplayName:      displayName,
			SupportsThinking: entry.Get("supportsThinking").Bool(),
			SupportsImages:   entry.Get("supportsImages").Bool(),
			SupportsVideo:    entry.Get("supportsVideo").Bool(),
			ImageGeneration:  isImageGen,
			Recommended:      recommended,
			AgentListed:      isAgentListed,
		}
		if maxTok := entry.Get("maxTokens"); maxTok.Type == ojson.Number {
			if n, err := strconv.Atoi(maxTok.Raw); err == nil && n > 0 {
				rec.MaxTokens = n
			}
		}
		if maxOut := entry.Get("maxOutputTokens"); maxOut.Type == ojson.Number {
			if n, err := strconv.Atoi(maxOut.Raw); err == nil && n > 0 {
				rec.MaxOutputTokens = n
			}
		}
		if inGroup {
			rec.GroupID = gm.id
			rec.GroupDisplayName = gm.displayName
			rec.IsGroupCanonical = normID == gm.canonicalID
			rec.ThinkingLevels = slices.Clone(gm.levels)
		}
		if discovered == nil {
			discovered = make(map[string]AntigravityDiscoveredModel)
		}
		discovered[normID] = rec
	}
	return discovered
}

func antigravityThinkingWebSearch(groups map[string]map[string]int, items []ojson.Result) map[string]bool {
	if len(groups) == 0 || len(items) == 0 {
		return nil
	}
	// Grouped variants use exact upstream IDs, unlike registration hints.
	declared := make(map[string]struct{}, len(items))
	for _, item := range items {
		declared[item.Str] = struct{}{}
	}
	var supported map[string]bool
	for group, levels := range groups {
		for level := range levels {
			id := group + "-" + level
			if _, ok := declared[id]; ok {
				if supported == nil {
					supported = make(map[string]bool)
				}
				supported[id] = true
			}
		}
	}
	return supported
}

func parseAntigravityThinkingGroups(groupedModels ojson.Result, models map[string]ojson.Result, deprecated map[string]struct{}) map[string]map[string]int {
	if !groupedModels.IsObject() || len(models) == 0 {
		return nil
	}
	var groups map[string]map[string]int
	groupedModels.ForEach(func(key, entry ojson.Result) bool {
		group := key.Str
		if group == "" || len(group) >= antigravityMaxModelIDBytes || !entry.IsObject() {
			return true
		}
		declared := entry.Get("supportedThinkingLevels")
		if !declared.IsArray() {
			return true
		}
		var levels map[string]int
		declared.ForEach(func(_, item ojson.Result) bool {
			if !item.IsObject() {
				return true
			}
			suffix := item.Get("thinkingSuffix")
			if suffix.Type != ojson.String || len(group)+1+len(suffix.Str) > antigravityMaxModelIDBytes || !antigravitycatalog.ValidThinkingSuffix(suffix.Str) {
				return true
			}
			level := strings.ToLower(suffix.Str)
			memberID := group + "-" + level
			member := models[memberID]
			if !member.IsObject() {
				return true
			}
			normMember := NormalizeAntigravityModelID(memberID)
			if normMember == "" || member.Get("isInternal").Bool() || isAntigravityInternalModelID(normMember) {
				return true
			}
			if _, isDeprecated := deprecated[normMember]; isDeprecated {
				return true
			}
			// Zero records a declared member that is not eligible as a switch target.
			limit := 0
			if value := member.Get("maxOutputTokens"); value.Type == ojson.Number {
				if n, errLimit := strconv.Atoi(value.Raw); errLimit == nil && n > 0 {
					limit = n
				}
			}
			if levels == nil {
				levels = make(map[string]int)
			}
			levels[strings.Clone(level)] = limit
			return true
		})
		if len(levels) > 0 {
			if groups == nil {
				groups = make(map[string]map[string]int)
			}
			groups[strings.Clone(group)] = levels
		}
		return true
	})
	return groups
}

// BuildPersistedAntigravityCapabilityHints serializes capability hints for storage in auth metadata.
// It returns nil when hints.ModelIDs is nil so unknown catalogs are never persisted as authoritative empty sets.
func BuildPersistedAntigravityCapabilityHints(project, endpoint string, hints AntigravityModelCapabilityHints) map[string]any {
	if hints.ModelIDs == nil {
		return nil
	}
	modelIDs := make([]string, 0, len(hints.ModelIDs))
	for id := range hints.ModelIDs {
		if normalized := NormalizeAntigravityModelID(id); normalized != "" {
			modelIDs = append(modelIDs, normalized)
		}
	}
	slices.Sort(modelIDs)
	modelItems := make([]any, len(modelIDs))
	for i, id := range modelIDs {
		modelItems[i] = id
	}
	value := map[string]any{
		"model_ids": modelItems,
	}
	if project = strings.TrimSpace(project); project != "" {
		value["project_id"] = project
	}
	if endpoint = sanitizeAntigravityPersistedEndpoint(endpoint); endpoint != "" {
		value["endpoint"] = endpoint
	}
	if routeFingerprint := strings.TrimSpace(hints.RouteFingerprint); routeFingerprint != "" {
		value["route_fingerprint"] = routeFingerprint
	}
	if !hints.UpdatedAt.IsZero() {
		value["updated_at"] = hints.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if !hints.ExpiresAt.IsZero() {
		value["expires_at"] = hints.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if len(hints.WebSearchModelIDs) > 0 {
		webSearchIDs := make([]string, 0, len(hints.WebSearchModelIDs))
		for id := range hints.WebSearchModelIDs {
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				webSearchIDs = append(webSearchIDs, normalized)
			}
		}
		slices.Sort(webSearchIDs)
		if len(webSearchIDs) > 0 {
			webSearchItems := make([]any, len(webSearchIDs))
			for i, id := range webSearchIDs {
				webSearchItems[i] = id
			}
			value["web_search_model_ids"] = webSearchItems
		}
	}
	if len(hints.DiscoveredModels) > 0 {
		keys := make([]string, 0, len(hints.DiscoveredModels))
		for k := range hints.DiscoveredModels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		items := make([]any, 0, len(keys))
		for _, k := range keys {
			m := hints.DiscoveredModels[k]
			id := strings.TrimSpace(m.ID)
			if id == "" || len(id) > antigravityMaxModelIDBytes {
				continue
			}
			entry := map[string]any{"id": id}
			if m.DisplayName != "" {
				entry["display_name"] = m.DisplayName
			}
			if m.GroupID != "" {
				entry["group_id"] = m.GroupID
			}
			if m.GroupDisplayName != "" {
				entry["group_display_name"] = m.GroupDisplayName
			}
			if m.IsGroupCanonical {
				entry["is_group_canonical"] = true
			}
			if len(m.ThinkingLevels) > 0 {
				lvls := make([]any, len(m.ThinkingLevels))
				for i, l := range m.ThinkingLevels {
					lvls[i] = l
				}
				entry["thinking_levels"] = lvls
			}
			if m.MaxTokens > 0 {
				entry["max_tokens"] = m.MaxTokens
			}
			if m.MaxOutputTokens > 0 {
				entry["max_output_tokens"] = m.MaxOutputTokens
			}
			if m.SupportsThinking {
				entry["supports_thinking"] = true
			}
			if m.SupportsImages {
				entry["supports_images"] = true
			}
			if m.SupportsVideo {
				entry["supports_video"] = true
			}
			if m.ImageGeneration {
				entry["image_generation"] = true
			}
			if m.Recommended {
				entry["recommended"] = true
			}
			if m.AgentListed {
				entry["agent_listed"] = true
			}
			items = append(items, entry)
		}
		if len(items) > 0 {
			value["discovered_models"] = items
		}
	}
	return value
}

// ParsePersistedAntigravityCapabilityHints extracts and validates persisted capability hints from auth metadata.
func ParsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (AntigravityModelCapabilityHints, bool) {
	if metadata == nil {
		return AntigravityModelCapabilityHints{}, false
	}
	raw, ok := metadata[AntigravityPersistedHintsMetaKey]
	if !ok || raw == nil {
		return AntigravityModelCapabilityHints{}, false
	}
	rawMap, ok := raw.(map[string]any)
	if !ok {
		return AntigravityModelCapabilityHints{}, false
	}
	persistedProject, _ := rawMap["project_id"].(string)
	persistedEndpoint, _ := rawMap["endpoint"].(string)
	if strings.TrimSpace(persistedProject) != strings.TrimSpace(expectedProject) {
		return AntigravityModelCapabilityHints{}, false
	}
	if sanitizeAntigravityPersistedEndpoint(persistedEndpoint) != sanitizeAntigravityPersistedEndpoint(expectedEndpoint) {
		return AntigravityModelCapabilityHints{}, false
	}
	rawModels, hasModels := rawMap["model_ids"]
	if !hasModels || rawModels == nil {
		return AntigravityModelCapabilityHints{}, false
	}
	modelIDs, ok := parsePersistedAntigravityModelSet(rawModels)
	if !ok {
		return AntigravityModelCapabilityHints{}, false
	}
	webSearchModels := make(map[string]struct{})
	if rawWebSearch, hasWebSearch := rawMap["web_search_model_ids"]; hasWebSearch && rawWebSearch != nil {
		parsedWebSearch, okWebSearch := parsePersistedAntigravityModelSet(rawWebSearch)
		if !okWebSearch {
			return AntigravityModelCapabilityHints{}, false
		}
		webSearchModels = parsedWebSearch
	}
	routeFingerprint, _ := rawMap["route_fingerprint"].(string)
	discoveredModels := parsePersistedAntigravityDiscoveredModels(rawMap["discovered_models"])
	var imageGenModels map[string]bool
	for normID, m := range discoveredModels {
		if m.ImageGeneration {
			if imageGenModels == nil {
				imageGenModels = make(map[string]bool)
			}
			imageGenModels[normID] = true
		}
	}
	return AntigravityModelCapabilityHints{
		ModelIDs:                modelIDs,
		DiscoveredModels:        discoveredModels,
		ImageGenerationModelIDs: imageGenModels,
		WebSearchModelIDs:       webSearchModels,
		UpdatedAt:               parsePersistedAntigravityTime(rawMap["updated_at"]),
		ExpiresAt:               parsePersistedAntigravityTime(rawMap["expires_at"]),
		RouteFingerprint:        strings.TrimSpace(routeFingerprint),
	}, true
}

func parsePersistedAntigravityDiscoveredModels(raw any) map[string]AntigravityDiscoveredModel {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 || len(items) > antigravityMaxCatalogModels {
		return nil
	}
	var out map[string]AntigravityDiscoveredModel
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := entry["id"].(string)
		id = strings.TrimSpace(id)
		normID := NormalizeAntigravityModelID(id)
		if normID == "" {
			continue
		}
		rec := AntigravityDiscoveredModel{
			ID:               id,
			DisplayName:      persistedString(entry["display_name"]),
			GroupID:          persistedString(entry["group_id"]),
			GroupDisplayName: persistedString(entry["group_display_name"]),
			IsGroupCanonical: persistedBool(entry["is_group_canonical"]),
			MaxTokens:        persistedInt(entry["max_tokens"]),
			MaxOutputTokens:  persistedInt(entry["max_output_tokens"]),
			SupportsThinking: persistedBool(entry["supports_thinking"]),
			SupportsImages:   persistedBool(entry["supports_images"]),
			SupportsVideo:    persistedBool(entry["supports_video"]),
			ImageGeneration:  persistedBool(entry["image_generation"]),
			Recommended:      persistedBool(entry["recommended"]),
			AgentListed:      persistedBool(entry["agent_listed"]),
		}
		if rawLevels, ok := entry["thinking_levels"].([]any); ok {
			for _, lv := range rawLevels {
				if s, ok := lv.(string); ok && strings.TrimSpace(s) != "" {
					rec.ThinkingLevels = append(rec.ThinkingLevels, strings.TrimSpace(s))
				}
			}
		}
		if out == nil {
			out = make(map[string]AntigravityDiscoveredModel, len(items))
		}
		out[normID] = rec
	}
	return out
}

func persistedString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func persistedBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func persistedInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func parsePersistedAntigravityTime(raw any) time.Time {
	value, ok := raw.(string)
	if !ok {
		return time.Time{}
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, value)
	if errParse != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func parsePersistedAntigravityModelSet(raw any) (map[string]struct{}, bool) {
	switch items := raw.(type) {
	case []any:
		set := make(map[string]struct{}, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			if normalized := NormalizeAntigravityModelID(s); normalized != "" {
				set[normalized] = struct{}{}
			}
		}
		return set, true
	case []string:
		set := make(map[string]struct{}, len(items))
		for _, s := range items {
			if normalized := NormalizeAntigravityModelID(s); normalized != "" {
				set[normalized] = struct{}{}
			}
		}
		return set, true
	default:
		return nil, false
	}
}
