package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type streamCancelResultCapture struct {
	NoopHook
	results chan Result
}

func (c *streamCancelResultCapture) OnResult(_ context.Context, res Result) {
	select {
	case c.results <- res:
	default:
	}
}

type streamCancelRequestScopedErr struct {
	code int
	msg  string
}

func (e streamCancelRequestScopedErr) Error() string         { return e.msg }
func (e streamCancelRequestScopedErr) StatusCode() int       { return e.code }
func (e streamCancelRequestScopedErr) IsRequestScoped() bool { return true }

type streamCancelRetryAfterErr struct {
	code       int
	msg        string
	retryAfter time.Duration
}

func (e streamCancelRetryAfterErr) Error() string              { return e.msg }
func (e streamCancelRetryAfterErr) StatusCode() int            { return e.code }
func (e streamCancelRetryAfterErr) RetryAfter() *time.Duration { d := e.retryAfter; return &d }

type streamCancelTransient502Err struct {
	code int
	msg  string
}

func (e streamCancelTransient502Err) Error() string     { return e.msg }
func (e streamCancelTransient502Err) StatusCode() int   { return e.code }
func (e streamCancelTransient502Err) ErrorCode() string { return ErrorCodeTransientTransport }

func TestWrapStreamResultRecordsTrailingRequestScopedAndRetryAfterErrorsAfterCancel(t *testing.T) {
	t.Run("transient 502 error arriving after cancel is recorded without cooling", func(t *testing.T) {
		hook := &streamCancelResultCapture{results: make(chan Result, 1)}
		m := NewManager(nil, nil, hook)
		auth := &Auth{ID: "stream-cancel-transient-502", Provider: "aistudio", Status: StatusActive}
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		remaining := make(chan cliproxyexecutor.StreamChunk, 1)
		res := m.wrapStreamResult(
			ctx,
			auth,
			"aistudio",
			"gemini-4-argon",
			"gemini-4-argon",
			nil,
			[]cliproxyexecutor.StreamChunk{{Payload: []byte("event: error\ndata: {\"type\":\"error\"}\n\n")}},
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{Stream: true},
			1,
		)

		if _, ok := <-res.Chunks; !ok {
			t.Fatal("expected initial SSE error chunk")
		}
		cancel()
		for range res.Chunks {
		}

		remaining <- cliproxyexecutor.StreamChunk{Err: streamCancelTransient502Err{code: http.StatusBadGateway, msg: "Gemini response finished with MALFORMED_FUNCTION_CALL"}}
		close(remaining)

		select {
		case got := <-hook.results:
			if got.Success || got.Error == nil || got.Error.HTTPStatus != http.StatusBadGateway || got.Error.Code != ErrorCodeTransientTransport {
				t.Fatalf("unexpected recorded result: %+v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for trailing transient 502 error result after cancel")
		}
		updated, _ := m.GetByID(auth.ID)
		if updated.Unavailable || updated.Failed != 1 {
			t.Fatalf("expected uncooled single failure, got unavailable=%v failed=%d", updated.Unavailable, updated.Failed)
		}
	})
	t.Run("request-scoped error arriving after cancel is recorded", func(t *testing.T) {
		hook := &streamCancelResultCapture{results: make(chan Result, 1)}
		m := NewManager(nil, nil, hook)
		auth := &Auth{ID: "stream-cancel-reqscoped", Provider: "aistudio", Status: StatusActive}
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		remaining := make(chan cliproxyexecutor.StreamChunk, 1)
		res := m.wrapStreamResult(
			ctx,
			auth,
			"aistudio",
			"gemini-4-argon",
			"gemini-4-argon",
			nil,
			[]cliproxyexecutor.StreamChunk{{Payload: []byte("event: error\ndata: {\"type\":\"error\"}\n\n")}},
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{Stream: true},
			1,
		)

		// Read the forwarded SSE error chunk, then cancel BEFORE producer pushes StreamChunk{Err}.
		if _, ok := <-res.Chunks; !ok {
			t.Fatal("expected initial SSE error chunk")
		}
		cancel()
		// Output channel must close promptly on cancel without blocking on remaining.
		select {
		case _, ok := <-res.Chunks:
			if ok {
				t.Fatal("expected res.Chunks to close after cancel")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for res.Chunks to close after cancel")
		}

		// Now producer finishes and emits the terminal request-scoped error.
		remaining <- cliproxyexecutor.StreamChunk{Err: streamCancelRequestScopedErr{code: http.StatusBadGateway, msg: "malformed_function_call"}}
		close(remaining)

		select {
		case got := <-hook.results:
			if got.Success || got.Error == nil || got.Error.HTTPStatus != http.StatusBadGateway {
				t.Fatalf("unexpected recorded result: %+v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for trailing request-scoped error result after cancel")
		}
	})

	t.Run("retry-after error arriving after cancel records cooldown", func(t *testing.T) {
		hook := &streamCancelResultCapture{results: make(chan Result, 1)}
		m := NewManager(nil, nil, hook)
		auth := &Auth{ID: "stream-cancel-retryafter", Provider: "codex", Status: StatusActive}
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		remaining := make(chan cliproxyexecutor.StreamChunk, 1)
		res := m.wrapStreamResult(
			ctx,
			auth,
			"codex",
			"gpt-6.2-sol",
			"gpt-6.2-sol",
			nil,
			[]cliproxyexecutor.StreamChunk{{Payload: []byte("data: partial\n\n")}},
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{Stream: true},
			1,
		)

		if _, ok := <-res.Chunks; !ok {
			t.Fatal("expected initial chunk")
		}
		cancel()
		for range res.Chunks {
		}

		remaining <- cliproxyexecutor.StreamChunk{Err: streamCancelRetryAfterErr{code: http.StatusTooManyRequests, msg: "rate limited", retryAfter: 30 * time.Second}}
		close(remaining)

		select {
		case got := <-hook.results:
			if got.Success || got.RetryAfter == nil || *got.RetryAfter != 30*time.Second {
				t.Fatalf("expected 30s RetryAfter cooldown result, got %+v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for trailing RetryAfter cooldown after cancel")
		}
	})

	t.Run("generic error arriving after cancel is ignored", func(t *testing.T) {
		hook := &streamCancelResultCapture{results: make(chan Result, 1)}
		m := NewManager(nil, nil, hook)
		auth := &Auth{ID: "stream-cancel-generic", Provider: "codex", Status: StatusActive}
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("Register: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		remaining := make(chan cliproxyexecutor.StreamChunk, 1)
		res := m.wrapStreamResult(
			ctx,
			auth,
			"codex",
			"gpt-6.2-sol",
			"gpt-6.2-sol",
			nil,
			[]cliproxyexecutor.StreamChunk{{Payload: []byte("data: partial\n\n")}},
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{Stream: true},
			1,
		)

		if _, ok := <-res.Chunks; !ok {
			t.Fatal("expected initial chunk")
		}
		cancel()
		for range res.Chunks {
		}

		remaining <- cliproxyexecutor.StreamChunk{Err: errors.New("client disconnected")}
		close(remaining)

		select {
		case got := <-hook.results:
			t.Fatalf("generic canceled error should not be recorded, got %+v", got)
		case <-time.After(150 * time.Millisecond):
		}
	})
}
