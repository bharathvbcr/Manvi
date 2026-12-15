package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTP500ContextLengthDoesNotRetryWhileOther500sStillRetry(t *testing.T) {
	t.Run("HTTP 500 context-length fails fast without retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"request exceeds the available context size (8192 tokens)"}}`))
		}))
		defer srv.Close()

		c := New("local", srv.URL, nil)
		c.Retry = RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}

		_, err := c.Post(context.Background(), "/chat/completions", []byte(`{}`))
		if err == nil {
			t.Fatal("expected error for HTTP 500 context-length refusal")
		}
		te, ok := err.(*Error)
		if !ok {
			t.Fatalf("expected *transport.Error, got %T", err)
		}
		if te.Status != http.StatusInternalServerError {
			t.Fatalf("Status = %d, want 500", te.Status)
		}
		if te.Retryable() {
			t.Fatal("Retryable() = true for HTTP 500 context-length refusal, want false")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("server calls = %d, want 1 (no retries)", got)
		}
		if te.Attempts != 1 {
			t.Fatalf("Attempts = %d, want 1", te.Attempts)
		}
	})

	t.Run("HTTP 500 non-overflow still retries under RetryPolicy", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"internal server error: temporary worker crash"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		c := New("local", srv.URL, nil)
		c.Retry = RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}

		resp, err := c.Post(context.Background(), "/chat/completions", []byte(`{}`))
		if err != nil {
			t.Fatalf("expected transient HTTP 500 to recover via retry, got: %v", err)
		}
		_ = resp.Body.Close()
		if got := calls.Load(); got != 3 {
			t.Fatalf("server calls = %d, want 3", got)
		}
	})

	t.Run("PostStream HTTP 500 context-length fails fast without retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"prompt exceeds n_ctx"}}`))
		}))
		defer srv.Close()

		c := New("local", srv.URL, nil)
		c.Retry = RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}

		_, err := c.PostStream(context.Background(), "/chat/completions", []byte(`{}`), nil)
		if err == nil {
			t.Fatal("expected error for PostStream HTTP 500 context-length refusal")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("server calls = %d, want 1 (no retries)", got)
		}
	})
}
