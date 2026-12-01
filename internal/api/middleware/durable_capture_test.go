package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestDurableCapturePublishesExactResponseAfterHandler(t *testing.T) {
	for _, contentType := range []string{"text/event-stream", "application/json"} {
		t.Run(contentType, func(t *testing.T) {
			logs := t.TempDir()
			logger := logging.NewFileRequestLogger(true, logs, "", 0)
			setter, ok := any(logger).(interface{ SetCaptureMinFreeMB(int64) })
			if !ok {
				t.Fatal("file logger does not support durable request capture")
			}
			setter.SetCaptureMinFreeMB(1)
			router := gin.New()
			router.Use(RequestLoggingMiddleware(logger))

			var expected bytes.Buffer
			router.POST("/v1/responses", func(c *gin.Context) {
				CaptureAuthenticatedRequestBody(c)
				body, err := io.ReadAll(c.Request.Body)
				if err != nil || string(body) != "request-data" {
					t.Fatalf("handler request = %q, err = %v", body, err)
				}
				c.Header("Content-Type", contentType)
				for i := range 250 {
					chunk := fmt.Sprintf("data: %05d\n\n", i)
					expected.WriteString(chunk)
					if _, err := c.Writer.WriteString(chunk); err != nil {
						t.Fatal(err)
					}
				}
				published, _ := filepath.Glob(filepath.Join(logs, "*.log"))
				if len(published) != 0 {
					t.Fatal("capture was published while handler was active")
				}
				active, _ := filepath.Glob(filepath.Join(logs, ".capture-*", "response"))
				if len(active) != 1 {
					t.Fatalf("expected one in-flight response file, got %v", active)
				}
				data, err := os.ReadFile(active[0])
				if err != nil || !bytes.Equal(data, expected.Bytes()) {
					t.Fatalf("in-flight response had %d of %d bytes, err = %v", len(data), expected.Len(), err)
				}
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("request-data"))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if !bytes.Equal(expected.Bytes(), rec.Body.Bytes()) {
				t.Fatal("client response differs from test payload")
			}
			files, _ := filepath.Glob(filepath.Join(logs, "*_0-*.log"))
			if len(files) != 1 {
				t.Fatalf("expected one completed capture, got %v", files)
			}
			capture, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			_, response, _ := bytes.Cut(capture, []byte("=== RESPONSE ===\n"))
			_, body, _ := bytes.Cut(response, []byte("\nBody:\n"))
			if !bytes.Equal(body, expected.Bytes()) || !bytes.Contains(capture, []byte("request-data")) {
				t.Fatal("published capture differs from request or response")
			}
		})
	}
}

func TestDurableCaptureRejectsBeforeHandlerWhenDiskReserveUnavailable(t *testing.T) {
	logger := logging.NewFileRequestLogger(true, t.TempDir(), "", 0)
	setter, ok := any(logger).(interface{ SetCaptureMinFreeMB(int64) })
	if !ok {
		t.Fatal("file logger does not support durable request capture")
	}
	setter.SetCaptureMinFreeMB(1 << 40)
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/responses", func(c *gin.Context) {
		CaptureAuthenticatedRequestBody(c)
		if !c.IsAborted() {
			t.Error("inference was admitted without disk reserve")
		}
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}
