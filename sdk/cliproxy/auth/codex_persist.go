package auth

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// IsCodexAuthRecord reports whether auth represents a Codex credential record.
func IsCodexAuthRecord(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return true
	}
	if auth.Metadata != nil {
		if t, ok := auth.Metadata["type"].(string); ok && strings.EqualFold(strings.TrimSpace(t), "codex") {
			return true
		}
	}
	if _, ok := auth.Storage.(*codex.CodexTokenStorage); ok {
		return true
	}
	return false
}

// PersistCodexAuthFile persists a Codex auth record to path using inter-process file locking,
// read-before-write merging, and scoped refresh patches when present.
// It returns handled=false when auth is not a Codex credential record.
func PersistCodexAuthFile(ctx context.Context, path string, auth *Auth) (bool, error) {
	if !IsCodexAuthRecord(auth) {
		return false, nil
	}

	type metadataSetter interface {
		SetMetadata(map[string]any)
	}

	expectedAcct, scoped := ExpectedCodexAccountIDFromContext(ctx)

	switch {
	case auth.CodexRefreshPatch != nil:
		errRefresh := codex.WithFileLock(path, func() error {
			existing, errRead := os.ReadFile(path)
			if errRead != nil {
				if scoped {
					return ErrStaleSubscriptionObservation
				}
				if os.IsNotExist(errRead) {
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any)
					}
					auth.Metadata["disabled"] = auth.Disabled
					NormalizeCredentialMetadata(auth.Metadata)
					return codex.WriteJSONFileAtomic(path, auth.Metadata)
				}
				return fmt.Errorf("auth filestore: read refresh source failed: %w", errRead)
			}
			var diskMap map[string]any
			if errUnmarshal := json.Unmarshal(existing, &diskMap); errUnmarshal != nil || diskMap == nil || (scoped && len(diskMap) == 0) {
				if scoped {
					return ErrStaleSubscriptionObservation
				}
				return fmt.Errorf("auth filestore: invalid refresh source JSON")
			}
			if scoped && CodexEffectiveAccountID(&Auth{Provider: "codex", Metadata: diskMap}) != expectedAcct {
				return ErrStaleSubscriptionObservation
			}
			merged := auth.CodexRefreshPatch.Apply(diskMap)
			NormalizeCredentialMetadata(merged)
			if scoped && CodexEffectiveAccountID(&Auth{Provider: "codex", Metadata: merged}) != expectedAcct {
				return ErrStaleSubscriptionObservation
			}
			if errWrite := codex.WriteJSONFileAtomic(path, merged); errWrite != nil {
				return errWrite
			}
			auth.Metadata = merged
			return nil
		})
		if errRefresh != nil {
			if scoped {
				return true, ErrStaleSubscriptionObservation
			}
			return true, errRefresh
		}
		auth.CodexRefreshPatch = nil
		auth.Storage = nil
		if disabled, ok := auth.Metadata["disabled"].(bool); ok {
			auth.Disabled = disabled
		}
		return true, nil

	case auth.Storage != nil:
		if auth.Metadata == nil {
			auth.Metadata = make(map[string]any)
		}
		auth.Metadata["disabled"] = auth.Disabled
		if storage, ok := auth.Storage.(*codex.CodexTokenStorage); ok && storage != nil {
			clonedStorage := *storage
			clonedStorage.ReplaceCredentials = HasAuthCreationIntent(ctx)
			if scoped {
				if CodexEffectiveAccountID(auth) != expectedAcct {
					return true, ErrStaleSubscriptionObservation
				}
				clonedStorage.ValidateAccountScope = func(diskMap, mergedMap map[string]any) error {
					if len(diskMap) == 0 ||
						CodexEffectiveAccountID(&Auth{Provider: "codex", Metadata: diskMap}) != expectedAcct ||
						CodexEffectiveAccountID(&Auth{Provider: "codex", Metadata: mergedMap}) != expectedAcct {
						return ErrStaleSubscriptionObservation
					}
					return nil
				}
				defer func() {
					clonedStorage.ValidateAccountScope = nil
				}()
			}
			auth.Storage = &clonedStorage
		} else if scoped {
			return true, ErrStaleSubscriptionObservation
		}
		if setter, ok := auth.Storage.(metadataSetter); ok {
			setter.SetMetadata(auth.Metadata)
		}
		if errSave := auth.Storage.SaveTokenToFile(path); errSave != nil {
			if scoped {
				return true, ErrStaleSubscriptionObservation
			}
			return true, errSave
		}
		if persistedBytes, errReadPersisted := os.ReadFile(path); errReadPersisted == nil && len(persistedBytes) > 0 {
			var diskMap map[string]any
			if errUnmarshal := json.Unmarshal(persistedBytes, &diskMap); errUnmarshal == nil && len(diskMap) > 0 {
				auth.Metadata = codex.MergeCodexCredentialsFromDisk(diskMap, auth.Metadata)
				NormalizeCredentialMetadata(auth.Metadata)
			}
		}
		return true, nil

	case auth.Metadata != nil:
		auth.Metadata["disabled"] = auth.Disabled
		errLock := codex.WithFileLock(path, func() error {
			if scoped && CodexEffectiveAccountID(auth) != expectedAcct {
				return ErrStaleSubscriptionObservation
			}
			existing, errRead := os.ReadFile(path)
			if errRead == nil && len(existing) > 0 {
				var diskMap map[string]any
				if errUnmarshal := json.Unmarshal(existing, &diskMap); errUnmarshal == nil && len(diskMap) > 0 {
					if scoped && CodexEffectiveAccountID(&Auth{Provider: "codex", Metadata: diskMap}) != expectedAcct {
						return ErrStaleSubscriptionObservation
					}
					if !HasAuthCreationIntent(ctx) {
						auth.Metadata = codex.MergeCodexCredentialsFromDisk(diskMap, auth.Metadata)
					}
					auth.Metadata["disabled"] = auth.Disabled
					NormalizeCredentialMetadata(auth.Metadata)
					if scoped && CodexEffectiveAccountID(&Auth{Provider: "codex", Metadata: auth.Metadata}) != expectedAcct {
						return ErrStaleSubscriptionObservation
					}
					if raw, errMarshal := json.Marshal(auth.Metadata); errMarshal == nil && string(existing) == string(raw) {
						return nil
					}
				} else if scoped {
					return ErrStaleSubscriptionObservation
				}
			} else if scoped {
				return ErrStaleSubscriptionObservation
			} else if errRead != nil && !os.IsNotExist(errRead) {
				return fmt.Errorf("auth filestore: read existing failed: %w", errRead)
			}
			return codex.WriteJSONFileAtomic(path, auth.Metadata)
		})
		if errLock != nil {
			if scoped {
				return true, ErrStaleSubscriptionObservation
			}
			return true, errLock
		}
		return true, nil

	default:
		return false, nil
	}
}
