package middleware

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
)

const partialBody = `{"prompt":"private text`

func captureRouter(t *testing.T, statuses chan<- int) *gin.Engine {
	t.Helper()
	logger := logging.NewFileRequestLogger(true, t.TempDir(), "", 0)
	logger.SetCaptureMinFreeMB(1)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Next(); statuses <- c.Writer.Status() }, RequestLoggingMiddleware(logger))
	router.POST("/v1/messages", func(c *gin.Context) {
		CaptureAuthenticatedRequestBody(c)
		if !c.IsAborted() {
			t.Error("handler ran without the whole request body")
		}
	})
	return router
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	logger := log.StandardLogger()
	output, level := logger.Out, logger.GetLevel()
	log.SetOutput(&out)
	log.SetLevel(log.InfoLevel)
	t.Cleanup(func() { log.SetOutput(output); log.SetLevel(level) })
	return &out
}

func TestClientLeavingMidUploadIsRecordedAsCancelled(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset=%v", reset), func(t *testing.T) {
			out := captureLog(t)
			statuses := make(chan int, 1)
			server := httptest.NewServer(captureRouter(t, statuses))
			defer server.Close()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: hub\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n%s", partialBody); err != nil {
				t.Fatal(err)
			}
			if reset {
				_ = conn.(*net.TCPConn).SetLinger(0)
			}
			_ = conn.Close()
			select {
			case status := <-statuses:
				if status != clienterror.StatusClientClosedRequest {
					t.Fatalf("status = %d, want 499; log: %s", status, out)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("request never finished")
			}
			server.Close()
			if text := out.String(); !strings.Contains(text, "client left before its request body arrived") || !strings.Contains(text, "Content-Length 1000") || strings.Contains(text, "private") {
				t.Fatalf("log = %s", text)
			}
		})
	}
}

type failingBody struct {
	io.Reader
	err error
}

func (b *failingBody) Read(p []byte) (int, error) {
	if n, _ := b.Reader.Read(p); n > 0 {
		return n, nil
	}
	return 0, b.err
}
func (b *failingBody) Close() error { return nil }

func TestRequestBodyReadFailureKeepsItsCause(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"malformed framing", errors.New("invalid byte in chunk length"), http.StatusBadRequest},
		{"too slow", os.ErrDeadlineExceeded, http.StatusRequestTimeout},
		{"closed by the server", http.ErrBodyReadAfterClose, http.StatusInternalServerError},
		{"too large", &http.MaxBytesError{Limit: 5}, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := captureLog(t)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			req.Header.Set("Content-Type", "application/json")
			req.Body, req.ContentLength = &failingBody{strings.NewReader(partialBody), tc.err}, 1000
			rec := httptest.NewRecorder()
			captureRouter(t, make(chan int, 1)).ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			if tc.status != http.StatusRequestEntityTooLarge && !strings.Contains(out.String(), tc.err.Error()) {
				t.Fatalf("cause missing from log: %s", out)
			}
			if strings.Contains(out.String()+rec.Body.String(), "private") {
				t.Fatalf("body content leaked: %s %s", out, rec.Body)
			}
		})
	}
}
