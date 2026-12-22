package management

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSeatWithOneModelGroupOutStaysAvailable(t *testing.T) {
	retry := 48 * time.Hour
	quota := &coreauth.Error{HTTPStatus: 429, Message: "quota exhausted"}
	for _, tc := range []struct {
		name, provider string
		models         []string
		results        []coreauth.Result
		usable         bool
	}{
		{"one group out", "antigravity", []string{"gemini-4-neon", "claude-opus-5-5"}, []coreauth.Result{{Model: "gemini-4-neon"}}, true},
		{"every group out", "antigravity", []string{"gemini-4-neon", "claude-opus-5-5"}, []coreauth.Result{{Model: "gemini-4-neon"}, {Model: "claude-opus-5-5"}}, false},
		{"whole account out", "claude", []string{"claude-fable-5-2", "claude-opus-5-5"}, []coreauth.Result{{Model: "claude-fable-5-2", CredentialScope: true}}, false},
		{"Fable out", "claude", []string{"claude-fable-5-2", "claude-opus-5-5"}, []coreauth.Result{{Model: "claude-fable-5-2"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infos := make([]*registry.ModelInfo, 0, len(tc.models))
			for _, model := range tc.models {
				infos = append(infos, &registry.ModelInfo{ID: model})
			}
			registry.GetGlobalRegistry().RegisterClient(t.Name(), tc.provider, infos)
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(t.Name()) })
			m := coreauth.NewManager(nil, nil, nil)
			if _, err := m.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: tc.provider, Status: coreauth.StatusActive, Attributes: map[string]string{"runtime_only": "true"}, Metadata: map[string]any{"access_token": "token"}}); err != nil {
				t.Fatal(err)
			}
			for _, result := range tc.results {
				result.AuthID, result.Provider, result.RetryAfter, result.Error = t.Name(), tc.provider, &retry, quota
				m.MarkResult(context.Background(), result)
			}
			a, _ := m.GetByID(t.Name())
			entry := NewHandlerWithoutConfigFilePath(&config.Config{}, m).buildAuthFileEntryLocked(a, authFileQuotaContext{v8: true})
			wantStatus := coreauth.StatusError
			if tc.usable {
				wantStatus = coreauth.StatusActive
			}
			if entry["unavailable"] == tc.usable || entry["status"] != wantStatus || entry["quota_blocked"] == tc.usable {
				t.Fatalf("usable=%v listed as unavailable=%v status=%v quota_blocked=%v", tc.usable, entry["unavailable"], entry["status"], entry["quota_blocked"])
			}
			if _, hasRetry := entry["next_retry_after"]; hasRetry == tc.usable {
				t.Fatalf("usable=%v but next_retry_after present=%v", tc.usable, hasRetry)
			}
		})
	}
}
