package openaicompat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestValidateContextPreferredOverValidate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	type ctxKey struct{}
	var validateCalled, validateCtxCalled atomic.Int64
	var seenVal any

	adapter := New(Options{
		Name:    "test-provider",
		BaseURL: srv.URL,
		Validate: func(req llm.Request) error {
			validateCalled.Add(1)
			return errors.New("fallback Validate should not be called when ValidateContext is set")
		},
		ValidateContext: func(ctx context.Context, req llm.Request) error {
			validateCtxCalled.Add(1)
			seenVal = ctx.Value(ctxKey{})
			return nil
		},
		Header: func() (http.Header, error) { return http.Header{}, nil },
	})

	ctx := context.WithValue(context.Background(), ctxKey{}, "marker")
	stream, err := adapter.Stream(ctx, llm.Request{
		Model:    "m",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	_ = stream.Close()

	if validateCalled.Load() != 0 {
		t.Fatalf("Validate called %d times, want 0", validateCalled.Load())
	}
	if validateCtxCalled.Load() != 1 {
		t.Fatalf("ValidateContext called %d times, want 1", validateCtxCalled.Load())
	}
	if seenVal != "marker" {
		t.Fatalf("ValidateContext saw ctx value %v, want %q", seenVal, "marker")
	}
}

func TestValidateContextAcceptedWithoutValidate(t *testing.T) {
	wantErr := errors.New("rejected by context validator")
	adapter := New(Options{
		Name:    "test-provider",
		BaseURL: "http://127.0.0.1:1",
		ValidateContext: func(ctx context.Context, req llm.Request) error {
			return wantErr
		},
		Header: func() (http.Header, error) { return http.Header{}, nil },
	})

	_, err := adapter.Stream(context.Background(), llm.Request{Model: "m"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Stream err = %v, want %v", err, wantErr)
	}
}

func TestNewPanicsWithoutValidateOrValidateContext(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected New to panic when both Validate and ValidateContext are nil")
		}
	}()
	_ = New(Options{
		Name:   "test-provider",
		Header: func() (http.Header, error) { return http.Header{}, nil },
	})
}
