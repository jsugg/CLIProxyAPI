package auth

import (
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func authAttributeString(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

// DiscoveredModelCatalog holds an immutable per-account live model catalog
// fetched from the upstream provider (e.g., Codex or Claude) in memory only.
type DiscoveredModelCatalog struct {
	FetchedAt time.Time
	ExpiresAt time.Time
	Models    []*registry.ModelInfo
}

// NewDiscoveredModelCatalog creates an immutable snapshot by deep-cloning models.
func NewDiscoveredModelCatalog(models []*registry.ModelInfo, fetchedAt time.Time, ttl time.Duration) *DiscoveredModelCatalog {
	if fetchedAt.IsZero() {
		fetchedAt = time.Now()
	}
	expiresAt := fetchedAt.Add(ttl)
	return &DiscoveredModelCatalog{
		FetchedAt: fetchedAt,
		ExpiresAt: expiresAt,
		Models:    cloneDiscoveredModelInfos(models),
	}
}

// Active returns c if it is non-nil and valid at now; otherwise nil.
func (c *DiscoveredModelCatalog) Active(now time.Time) *DiscoveredModelCatalog {
	if c == nil || now.Before(c.FetchedAt) || !now.Before(c.ExpiresAt) {
		return nil
	}
	return c
}

// CloneModels returns a fresh deep copy of the catalog's models so callers can
// apply prefixes, aliases, and exclusions without mutating the shared snapshot.
func (c *DiscoveredModelCatalog) CloneModels() []*registry.ModelInfo {
	if c == nil || len(c.Models) == 0 {
		return nil
	}
	return cloneDiscoveredModelInfos(c.Models)
}

// SameModels reports whether two catalogs advertise identical model metadata.
func (c *DiscoveredModelCatalog) SameModels(other *DiscoveredModelCatalog) bool {
	if c == other {
		return true
	}
	if c == nil || other == nil {
		return false
	}
	return reflect.DeepEqual(c.Models, other.Models)
}

// ActiveDiscoveredCatalog selects this account's live discovered catalog when
// the credential is enabled and the snapshot has not expired.
func (a *Auth) ActiveDiscoveredCatalog(now time.Time) *DiscoveredModelCatalog {
	if a == nil || a.Disabled || a.Status == StatusDisabled || a.DiscoveredCatalog == nil {
		return nil
	}
	return a.DiscoveredCatalog.Active(now)
}

func cloneDiscoveredModelInfos(models []*registry.ModelInfo) []*registry.ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]*registry.ModelInfo, 0, len(models))
	for _, m := range models {
		if m == nil {
			continue
		}
		cloned := *m
		if m.Thinking != nil {
			th := *m.Thinking
			th.Levels = slices.Clone(m.Thinking.Levels)
			cloned.Thinking = &th
		}
		if m.NativeCapabilities != nil {
			nc := *m.NativeCapabilities
			if m.NativeCapabilities.WebSearch != nil {
				ws := *m.NativeCapabilities.WebSearch
				nc.WebSearch = &ws
			}
			if m.NativeCapabilities.ToolSearch != nil {
				ts := *m.NativeCapabilities.ToolSearch
				nc.ToolSearch = &ts
			}
			cloned.NativeCapabilities = &nc
		}
		if m.Config != nil {
			cfgCopy := *m.Config
			if len(m.Config.OverrideHeader) > 0 {
				cfgCopy.OverrideHeader = make(map[string]string, len(m.Config.OverrideHeader))
				for k, v := range m.Config.OverrideHeader {
					cfgCopy.OverrideHeader[k] = v
				}
			}
			cloned.Config = &cfgCopy
		}
		cloned.SupportedGenerationMethods = slices.Clone(m.SupportedGenerationMethods)
		cloned.SupportedParameters = slices.Clone(m.SupportedParameters)
		cloned.SupportedInputModalities = slices.Clone(m.SupportedInputModalities)
		cloned.SupportedOutputModalities = slices.Clone(m.SupportedOutputModalities)
		out = append(out, &cloned)
	}
	return out
}
