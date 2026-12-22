package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBrowserSignInWaitsAsLongAsItsSession(t *testing.T) {
	if gap := oauthSessionTTL - oauthCallbackWait; gap <= 0 || gap > time.Minute {
		t.Fatalf("callback wait %v does not match the %v session", oauthCallbackWait, oauthSessionTTL)
	}
	if siwcBindTTL != oauthSessionTTL {
		t.Fatalf("SIWC sign-in expires after %v, want %v", siwcBindTTL, oauthSessionTTL)
	}
}

func TestLateBrowserCallbackExplainsTheTimeout(t *testing.T) {
	original := oauthCallbackWait
	oauthCallbackWait = time.Millisecond
	t.Cleanup(func() { oauthCallbackWait = original })

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	for provider, start := range map[string]gin.HandlerFunc{"anthropic": h.RequestAnthropicToken, "codex": h.RequestCodexToken, "antigravity": h.RequestAntigravityToken} {
		t.Run(provider, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			start(c)
			var started struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.State == "" {
				t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
			}
			for deadline := time.Now().Add(5 * time.Second); IsOAuthSessionPending(started.State, provider); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("sign-in never timed out")
				}
			}
			rec = httptest.NewRecorder()
			c, _ = gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/?state="+started.State+"&code=late", nil)
			h.GetOAuthCallbackV8(c)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), oauthTimeoutMessage) || OAuthCallbackFailureMessage(started.State) != oauthTimeoutMessage {
				t.Fatalf("late callback = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
