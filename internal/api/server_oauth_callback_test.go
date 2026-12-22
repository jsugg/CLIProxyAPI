package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	management "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
)

func TestOAuthCallbackPageReportsTheOutcome(t *testing.T) {
	server := newTestServer(t)
	for _, provider := range []string{"anthropic", "codex", "antigravity"} {
		for _, tc := range []struct {
			name, query, want string
			prepare           func(state string)
			status            int
		}{
			{"accepted", "code=ok", "Authentication successful!", func(state string) { management.RegisterOAuthSession(state, provider) }, http.StatusOK},
			{"denied", "error=access_denied", "did not approve", func(state string) { management.RegisterOAuthSession(state, provider) }, http.StatusOK},
			{"expired", "code=late", "Start a new sign-in", func(string) {}, http.StatusConflict},
			{"timed out", "code=late", "&lt;b&gt;timed out", func(state string) {
				management.RegisterOAuthSession(state, provider)
				management.SetOAuthSessionError(state, "<b>timed out")
			}, http.StatusConflict},
			{"already finished", "code=again", "already finished", func(state string) {
				management.RegisterOAuthSession(state, provider)
				management.CompleteOAuthSession(state)
			}, http.StatusConflict},
		} {
			t.Run(provider+" "+tc.name, func(t *testing.T) {
				state := provider + "-page-" + strings.ReplaceAll(tc.name, " ", "-")
				tc.prepare(state)
				t.Cleanup(func() { management.CompleteOAuthSession(state) })
				w := httptest.NewRecorder()
				server.engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+provider+"/callback?state="+state+"&"+tc.query, nil))
				body := w.Body.String()
				if w.Code != tc.status || !strings.Contains(body, tc.want) || tc.name != "accepted" && strings.Contains(body, "successful") {
					t.Fatalf("page = %d %s", w.Code, body)
				}
			})
		}
	}
}
