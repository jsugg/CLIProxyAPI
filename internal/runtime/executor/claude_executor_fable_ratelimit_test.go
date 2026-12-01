package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClassifyClaudeUpstreamError_FableOnlyRejectionIsModelScoped(t *testing.T) {
	// Given
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
		"Retry-After": []string{"120"},
	}

	// When
	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

	// Then
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("Fable-only 7d_oi rejection was credential-scoped; want model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_FableOnlyAllowedWarningIsModelScoped(t *testing.T) {
	// Given: 7d window is in allowed_warning, 7d_oi is rejected
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed_warning"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
		"Retry-After": []string{"120"},
	}

	// When
	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

	// Then
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("Fable-only 7d_oi rejection with allowed_warning was credential-scoped; want model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_OverageRejectionIsModelScoped_Issue5915(t *testing.T) {
	// Given: exact headers from Issue #5915 (7d allowed, 5h status omitted, overage rejected)
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":                  []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Representative-Claim":    []string{"seven_day_overage_included"},
		"Anthropic-Ratelimit-Unified-7d-Status":               []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Utilization":          []string{"0.69"},
		"Anthropic-Ratelimit-Unified-5h-Utilization":          []string{"0.00"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status":            []string{"rejected"},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization":       []string{"1.02"},
		"Anthropic-Ratelimit-Unified-Overage-Status":          []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": []string{"org_spend_cap_reached"},
		"Retry-After": []string{"121180"},
	}

	// When
	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

	// Then
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected %T to expose credential scope", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("overage rejection with healthy subscription allowance was credential-scoped; want model-scoped (Issue #5915)")
	}
}

func TestClassifyClaudeUpstreamError_ModelLevelCoolingForcesModelScope(t *testing.T) {
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":    []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
		"Retry-After":                           []string{"60"},
	}

	// Default cooling treats explicit 5h rejection as credential-scoped
	errDefault := classifyClaudeUpstreamErrorWithCooling(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`), false)
	var scopedDefault interface{ IsCredentialScoped() bool }
	if !errors.As(errDefault, &scopedDefault) || !scopedDefault.IsCredentialScoped() {
		t.Fatal("expected default cooling to treat 5h rejection as credential-scoped")
	}

	// With modelLevelCooling=true, it is model-scoped
	errModelLevel := classifyClaudeUpstreamErrorWithCooling(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`), true)
	var scopedModelLevel interface{ IsCredentialScoped() bool }
	if !errors.As(errModelLevel, &scopedModelLevel) || scopedModelLevel.IsCredentialScoped() {
		t.Fatal("expected modelLevelCooling=true to treat 5h rejection as model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_SharedOrAmbiguousRejectionRemainsCredentialScoped(t *testing.T) {
	tests := []struct {
		name    string
		headers http.Header
	}{
		{
			name: "explicit 5h rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"allowed"},
			},
		},
		{
			name: "explicit shared 7d rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"allowed"},
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			},
		},
		{
			name: "aggregate rejection with shared statuses missing",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-Status": []string{"rejected"},
			},
		},
		{
			name: "aggregate rejection with shared statuses malformed",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-Status":    []string{"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"unknown"},
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"invalid"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// When
			err := classifyClaudeUpstreamError(http.StatusTooManyRequests, tt.headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Shared usage window rejected."}}`))

			// Then
			var scoped interface{ IsCredentialScoped() bool }
			if !errors.As(err, &scoped) || scoped == nil {
				t.Fatalf("expected %T to expose credential scope", err)
			}
			if !scoped.IsCredentialScoped() {
				t.Fatal("shared or ambiguous rejection was model-scoped; want credential-scoped")
			}
		})
	}
}

func TestClassifyClaudeUpstreamError_FableRetryDuration(t *testing.T) {
	t.Run("short retry-after yields to the 7d_oi reset", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":  []string{strconv.FormatInt(time.Now().Add(7*24*time.Hour).Unix(), 10)},
			"Retry-After": []string{"120"},
		}

		err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

		assertFableRetryNearWeek(t, err)
	})

	t.Run("7d_oi reset only sets the week-long model retry duration", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":       []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Status":    []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d_oi-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":  []string{strconv.FormatInt(time.Now().Add(7*24*time.Hour).Unix(), 10)},
		}

		err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))

		assertFableRetryNearWeek(t, err)
	})
}

func assertFableRetryNearWeek(t *testing.T, err error) {
	t.Helper()
	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped.IsCredentialScoped() {
		t.Fatalf("Fable-only rejection must stay model-scoped, got %v", err)
	}
	var retry retryAfterProvider
	if !errors.As(err, &retry) || retry.RetryAfter() == nil {
		t.Fatal("expected the 7d_oi reset to set RetryAfter")
	}
	if got := *retry.RetryAfter(); got < 7*24*time.Hour-5*time.Second || got > 7*24*time.Hour+31*time.Second {
		t.Fatalf("RetryAfter = %v, want the ~7d 7d_oi reset plus fuzz", got)
	}
}

func TestClaudeExecutor_AuthManager_FableOnlyRejectionDoesNotBlockOpus(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	reset := time.Now().Add(7 * 24 * time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", strconv.FormatInt(reset, 10))
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-fable-model-scope",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	payloadFable := []byte(`{"model":"claude-fable-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// The Fable model cools until its 7d_oi reset; the credential itself stays available.
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatalf("Fable-only rejection cooled the credential: quota=%+v", updatedAuth.Quota)
	}
	fableState := updatedAuth.ModelStates["claude-fable-5"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	if resetAt := time.Unix(reset, 0); fableState.Quota.NextRecoverAt.Before(resetAt) || fableState.Quota.NextRecoverAt.After(resetAt.Add(31*time.Second)) {
		t.Fatalf("fable model NextRecoverAt = %v, want the 7d_oi reset %v plus fuzz", fableState.Quota.NextRecoverAt, resetAt)
	}

	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to reach upstream on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}
}

func TestClaudeExecutor_AuthManager_OverageSpendCapReachedDoesNotBlockOpus_Issue5915(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.69")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.00")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.02")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
			w.Header().Set("Retry-After", "121180")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-overage-model-scope",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	// 1. A healthy subscription model (Opus) succeeds first.
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpusFirst := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpusFirst != nil {
		t.Fatalf("initial Opus request failed: %v", errOpusFirst)
	}

	// 2. An overage-only model (Fable) fails with spend cap reached.
	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// 3. Verify that the auth credential itself remains available (not credential-scoped).
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Unavailable {
		t.Fatalf("auth was marked unavailable; want unavailable = false")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatalf("auth Quota.Reason = credential_quota; want non-credential_quota")
	}
	if !updatedAuth.NextRetryAfter.IsZero() {
		t.Fatalf("auth NextRetryAfter = %v; want zero time", updatedAuth.NextRetryAfter)
	}

	// 4. Verify that Fable model state cooldown is set.
	fableState := updatedAuth.ModelStates["claude-fable-5-1"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	if !fableState.Unavailable {
		t.Fatal("fable model state was not marked unavailable")
	}
	if fableState.NextRetryAfter.IsZero() {
		t.Fatal("fable model state NextRetryAfter should be set")
	}

	// 5. Verify sibling Opus model state remains healthy.
	opusState := updatedAuth.ModelStates["claude-opus-5"]
	if opusState == nil {
		t.Fatal("opus model state not found")
	}
	if opusState.Unavailable {
		t.Fatalf("sibling opus model state was marked unavailable")
	}

	// 6. Verify Opus on the same credential can still be served cleanly.
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to reach upstream on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 2 {
		t.Fatalf("Opus upstream attempts = %d, want 2", got)
	}
}

func TestClaudeExecutor_AuthManager_ModelLevelCoolingConfigScopesSharedRejection(t *testing.T) {
	var sonnetAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-3-5-sonnet"`):
			sonnetAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"5h rate limit exceeded."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	// Enable ModelLevelCooling on ClaudeConfig
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{
		DisableCooling: false,
		Claude: config.ClaudeConfig{
			ModelLevelCooling: true,
		},
	}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-claude-model-cooling-cfg",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-3-5-sonnet"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	payloadSonnet := []byte(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errSonnet := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-3-5-sonnet",
		Payload: payloadSonnet,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errSonnet == nil {
		t.Fatal("expected Sonnet request to be rate limited")
	}
	if got := sonnetAttempts.Load(); got != 1 {
		t.Fatalf("Sonnet upstream attempts = %d, want 1", got)
	}

	// Verify auth credential is not credential-scoped because ModelLevelCooling=true
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatal("auth Quota.Reason = credential_quota; want non-credential_quota when ModelLevelCooling=true")
	}

	// Sibling Opus request still succeeds on the same credential
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed when ModelLevelCooling=true, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}
}

func TestClaudeExecutor_ExecuteStream_OverageRejectionIsModelScoped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.69")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.00")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
		w.Header().Set("Retry-After", "121180")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fable usage window rejected."}}`))
	}))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{DisableCooling: false})
	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-stream-overage",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}

	payload := []byte(`{"model":"claude-fable-5-1","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	_, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errStream == nil {
		t.Fatal("expected stream request to fail with rate limit error")
	}

	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(errStream, &scoped) || scoped == nil {
		t.Fatalf("expected stream error to expose credential scope, got %v", errStream)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("stream overage rejection was credential-scoped; want model-scoped")
	}
}

func TestClassifyClaudeUpstreamError_OverageRejectionWithRetryAfter_Issue5920(t *testing.T) {
	// Given: exact headers from Issue #5920 (7d allowed, 5h allowed, 7d_oi rejected, Retry-After present)
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":                  []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Representative-Claim":    []string{"seven_day_overage_included"},
		"Anthropic-Ratelimit-Unified-7d-Status":               []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Utilization":          []string{"0.73"},
		"Anthropic-Ratelimit-Unified-5h-Status":               []string{"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Utilization":          []string{"0.23"},
		"Anthropic-Ratelimit-Unified-7d_oi-Status":            []string{"rejected"},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization":       []string{"1.02"},
		"Anthropic-Ratelimit-Unified-Overage-Status":          []string{"rejected"},
		"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": []string{"org_spend_cap_reached"},
		"Retry-After": []string{"97273"},
	}

	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's monthly spend limit. Please try again later."}}`))

	var scoped interface{ IsCredentialScoped() bool }
	if !errors.As(err, &scoped) || scoped == nil {
		t.Fatalf("expected error to expose credential scope, got %v", err)
	}
	if scoped.IsCredentialScoped() {
		t.Fatal("overage rejection with healthy subscription allowance was credential-scoped; want model-scoped (Issue #5920)")
	}

	var retry retryAfterProvider
	if errors.As(err, &retry) && retry != nil && retry.RetryAfter() != nil {
		t.Fatalf("expected overage Retry-After to be skipped so credential is not cooled, got %v", *retry.RetryAfter())
	}
}

func TestClaudeExecutor_AuthManager_OverageSpendCapWithRetryAfter_Issue5920(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.73")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.23")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.02")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
			w.Header().Set("Retry-After", "97273")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's monthly spend limit. Please try again later."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-issue-5920-overage",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	// 1. Initial healthy subscription request succeeds first.
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpusFirst := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpusFirst != nil {
		t.Fatalf("initial Opus request failed: %v", errOpusFirst)
	}

	// 2. Fable request fails with 429 carrying Retry-After: 97273.
	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// 3. Verify that the auth credential itself remains available (not benched globally for 27h).
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Unavailable {
		t.Fatalf("auth was marked unavailable; want unavailable = false")
	}
	if !updatedAuth.NextRetryAfter.IsZero() {
		t.Fatalf("auth NextRetryAfter = %v; want zero time", updatedAuth.NextRetryAfter)
	}

	// 4. Verify that Fable model state cooldown is NOT 27 hours (Retry-After was skipped).
	fableState := updatedAuth.ModelStates["claude-fable-5-1"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	if fableState.Quota.NextRecoverAt.IsZero() || !fableState.Quota.NextRecoverAt.After(time.Now()) {
		t.Fatal("fable model cooldown should be set in the future via exponential backoff")
	}
	if fableState.Quota.NextRecoverAt.After(time.Now().Add(10 * time.Minute)) {
		t.Fatalf("fable model cooldown was %v; want exponential backoff (<10m), not 27h spend cap", fableState.Quota.NextRecoverAt)
	}

	// 5. Verify sibling Opus request still succeeds on the same credential.
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 2 {
		t.Fatalf("Opus upstream attempts = %d, want 2", got)
	}
}

func TestClaudeExecutor_AuthManager_OverageSpendCapFirstRequestAllowsOpus_Issue5920(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.73")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.23")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.02")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_spend_cap_reached")
			w.Header().Set("Retry-After", "97273")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's monthly spend limit. Please try again later."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-issue-5920-first-fable",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	// 1. Initial request on the fresh credential is for the overage-only model (Fable).
	// No prior Opus request has created any active model state.
	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	// 2. Fable model state must not have a 27h cooldown.
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	fableState := updatedAuth.ModelStates["claude-fable-5-1"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	if fableState.Quota.NextRecoverAt.IsZero() || !fableState.Quota.NextRecoverAt.After(time.Now()) {
		t.Fatal("fable model cooldown should be set in the future via exponential backoff")
	}
	if fableState.Quota.NextRecoverAt.After(time.Now().Add(10 * time.Minute)) {
		t.Fatalf("fable model cooldown was %v; want exponential backoff (<10m), not 27h spend cap", fableState.Quota.NextRecoverAt)
	}

	// 3. Subsequent Opus request on the same credential can still be served cleanly.
	payloadOpus := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}
}

func TestClaudeExecutor_AuthManager_FableOnlyRejectionWithout5hHeadersAllowsOpus_Issue7197(t *testing.T) {
	var fableAttempts, opusAttempts atomic.Int32
	weeklyReset := strconv.FormatInt(time.Now().Add(6*24*time.Hour).Unix(), 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, "failed to read sanitized test request", http.StatusBadRequest)
			return
		}
		switch {
		case strings.Contains(string(body), `"model":"claude-fable-5-1"`):
			fableAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "546534")
			w.Header().Set("X-Should-Retry", "true")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.62")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", weeklyReset)
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.0")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Surpassed-Threshold", "1.0")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", weeklyReset)
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "out_of_credits")
			w.Header().Set("Anthropic-Ratelimit-Unified-Fallback-Percentage", "0.5")
			w.Header().Set("Anthropic-Ratelimit-Unified-Reset", weeklyReset)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`))
		case strings.Contains(string(body), `"model":"claude-opus-5-5"`):
			opusAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.62")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
		default:
			http.Error(w, "unexpected sanitized test model", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))

	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-issue-7197-no-5h",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-1"}, {ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	payloadFable := []byte(`{"model":"claude-fable-5-1","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errFable := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-fable-5-1",
		Payload: payloadFable,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if got := fableAttempts.Load(); got != 1 {
		t.Fatalf("Fable upstream attempts = %d, want 1", got)
	}

	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth not found")
	}
	if updatedAuth.Quota.Reason == "credential_quota" {
		t.Fatalf("auth Quota.Reason = credential_quota; want non-credential_quota")
	}

	fableState := updatedAuth.ModelStates["claude-fable-5-1"]
	if fableState == nil {
		t.Fatal("fable model state not found")
	}
	resetAt, _ := strconv.ParseInt(weeklyReset, 10, 64)
	if want := time.Unix(resetAt, 0); fableState.Quota.NextRecoverAt.Before(want) || fableState.Quota.NextRecoverAt.After(want.Add(31*time.Second)) {
		t.Fatalf("fable model cooldown was %v; want the ~6d 7d_oi reset %v plus fuzz", fableState.Quota.NextRecoverAt, want)
	}

	payloadOpus := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`)
	_, errOpus := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payloadOpus,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errOpus != nil {
		t.Fatalf("expected Opus to succeed on the same credential, got: %v", errOpus)
	}
	if got := opusAttempts.Load(); got != 1 {
		t.Fatalf("Opus upstream attempts = %d, want 1", got)
	}

	afterOpusAuth, ok := manager.GetByID(auth.ID)
	if !ok || afterOpusAuth == nil {
		t.Fatal("auth not found after Opus request")
	}
	if afterOpusAuth.Unavailable {
		t.Fatalf("auth remained unavailable after Opus succeeded; want unavailable = false")
	}
}

// A Fable weekly rejection must keep the model cooled until the Fable reset, and that
// cooldown must stay an ordinary quota cooldown so a usage read showing room lifts it.
func TestClaudeExecutor_AuthManager_FableWeeklyCooldownRecoversFromUsage(t *testing.T) {
	now := time.Now()
	reset := now.Add(150 * time.Hour).Truncate(time.Second)
	var fableAttempts, opusAttempts atomic.Int32
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		header := http.Header{"Content-Type": []string{"application/json"}}
		if strings.Contains(string(body), `"model":"claude-opus-5-5"`) {
			opusAttempts.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: header, Request: req, Body: io.NopCloser(strings.NewReader(
				`{"id":"msg-opus-ok","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))}, nil
		}
		fableAttempts.Add(1)
		resetUnix := strconv.FormatInt(reset.Unix(), 10)
		header.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		header.Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed_warning")
		header.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.88")
		header.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
		header.Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "1.0")
		header.Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", resetUnix)
		header.Set("Anthropic-Ratelimit-Unified-Reset", resetUnix)
		header.Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
		header.Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_level_disabled")
		header.Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day_overage_included")
		header.Set("Retry-After", strconv.FormatInt(int64(time.Until(reset)/time.Second), 10))
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Request: req, Body: io.NopCloser(strings.NewReader(
			`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`))}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{DisableCooling: false}))
	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-fable-weekly-recovery",
		Provider: "claude",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{"access_token": "sanitized-test-oauth-token"},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-fable-5-2"}, {ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	execute := func(model string) error {
		_, err := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"test"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
		return err
	}

	if errFable := execute("claude-fable-5-2"); errFable == nil {
		t.Fatal("expected Fable request to be rate limited")
	}
	if errOpus := execute("claude-opus-5-5"); errOpus != nil {
		t.Fatalf("Opus on the same credential failed: %v", errOpus)
	}
	if errFable := execute("claude-fable-5-2"); errFable == nil {
		t.Fatal("cooled Fable request succeeded")
	}
	if fableAttempts.Load() != 1 || opusAttempts.Load() != 1 {
		t.Fatalf("upstream attempts fable=%d opus=%d, want 1 each; a cooled model must not re-probe", fableAttempts.Load(), opusAttempts.Load())
	}

	cooled, _ := manager.GetByID(auth.ID)
	if cooled.Quota.Reason == "credential_quota" {
		t.Fatalf("Fable weekly rejection became credential-scoped: %+v", cooled.Quota)
	}
	state := cooled.ModelStates["claude-fable-5-2"]
	if state == nil || !state.Quota.Exceeded || state.Quota.Reason != "quota" {
		t.Fatalf("Fable model state = %+v, want a quota cooldown", state)
	}
	if state.NextRetryAfter.Before(reset) || state.NextRetryAfter.After(reset.Add(31*time.Second)) {
		t.Fatalf("Fable NextRetryAfter = %v, want the 7d_oi reset %v plus fuzz", state.NextRetryAfter, reset)
	}
	if state.LastError == nil || state.LastError.Code == cliproxyauth.ErrorCodeForceCooldown {
		t.Fatalf("Fable cooldown must be an ordinary cooldown, got error %+v", state.LastError)
	}
	if !cliproxyauth.SubscriptionQuotaNeedsRefresh(cooled, time.Now()) {
		t.Fatal("Fable weekly cooldown is not eligible for usage-based recovery")
	}

	usage := func(fablePercent int) []byte {
		weeklyReset := reset.UTC().Format(time.RFC3339)
		return []byte(`{"five_hour":null,"seven_day":{"utilization":88,"resets_at":"` + weeklyReset + `"},` +
			`"limits":[{"kind":"weekly_all","percent":88,"scope":null,"is_active":false},` +
			`{"kind":"weekly_scoped","percent":` + strconv.Itoa(fablePercent) + `,"scope":{"model":{"id":null,"display_name":"Fable"},"surface":null},"is_active":true}]}`)
	}
	if recovered, errReconcile := manager.ReconcileSubscriptionQuota(ctx, cooled, usage(100)); errReconcile != nil || recovered {
		t.Fatalf("exhausted Fable usage recovered=%v err=%v, want no recovery", recovered, errReconcile)
	}
	if recovered, errReconcile := manager.ReconcileSubscriptionQuota(ctx, cooled, usage(40)); errReconcile != nil || !recovered {
		t.Fatalf("Fable usage with room recovered=%v err=%v, want recovery", recovered, errReconcile)
	}
	restored, _ := manager.GetByID(auth.ID)
	if state := restored.ModelStates["claude-fable-5-2"]; state != nil && (state.Quota.Exceeded || state.NextRetryAfter.After(time.Now())) {
		t.Fatalf("Fable stayed cooled after usage showed room: %+v", state)
	}
	if errFable := execute("claude-fable-5-2"); errFable == nil || fableAttempts.Load() != 2 {
		t.Fatalf("recovered Fable did not reach upstream: attempts=%d err=%v", fableAttempts.Load(), errFable)
	}
}
