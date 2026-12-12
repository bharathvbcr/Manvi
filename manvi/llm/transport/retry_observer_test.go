package transport

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithRetryObserverDoAndPostStream(t *testing.T) {
	t.Run("Client.do invokes observer with attempt, max attempts, status, and delay", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limited"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		c := New("test-provider", srv.URL, nil)
		c.Retry = RetryPolicy{
			MaxAttempts:   3,
			BaseDelay:     5 * time.Millisecond,
			MaxDelay:      50 * time.Millisecond,
			MaxRetryAfter: 20 * time.Millisecond,
		}

		var got []RetryInfo
		ctx := WithRetryObserver(context.Background(), func(_ context.Context, info RetryInfo) {
			got = append(got, info)
		})

		resp, err := c.Post(ctx, "/v1/messages?secret=1", map[string]string{"hi": "there"})
		if err != nil {
			t.Fatalf("Post failed: %v", err)
		}
		_ = resp.Body.Close()

		if len(got) != 1 {
			t.Fatalf("observer calls = %d, want 1", len(got))
		}
		if got[0].Provider != "test-provider" || got[0].Method != http.MethodPost || got[0].Path != "/v1/messages" {
			t.Errorf("unexpected metadata: %+v", got[0])
		}
		if got[0].Attempt != 2 || got[0].MaxAttempts != 3 || got[0].Status != http.StatusTooManyRequests {
			t.Errorf("attempt/status = %+v, want attempt=2 max=3 status=429", got[0])
		}
		if got[0].Delay != 20*time.Millisecond {
			t.Errorf("delay = %v, want 20ms (capped Retry-After)", got[0].Delay)
		}
	})

	t.Run("Client.PostStream invokes observer before retry sleep", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`overloaded`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`data: ok`))
		}))
		defer srv.Close()

		c := New("test-provider", srv.URL, nil)
		c.Retry = RetryPolicy{
			MaxAttempts: 4,
			BaseDelay:   10 * time.Millisecond,
			MaxDelay:    50 * time.Millisecond,
		}

		var got []RetryInfo
		ctx := WithRetryObserver(context.Background(), func(_ context.Context, info RetryInfo) {
			got = append(got, info)
		})

		body, err := c.PostStream(ctx, "/v1/stream", map[string]string{"hi": "there"}, nil)
		if err != nil {
			t.Fatalf("PostStream failed: %v", err)
		}
		_, _ = io.ReadAll(body)
		_ = body.Close()

		if len(got) != 1 {
			t.Fatalf("observer calls = %d, want 1", len(got))
		}
		if got[0].Attempt != 2 || got[0].MaxAttempts != 4 || got[0].Status != http.StatusServiceUnavailable {
			t.Errorf("attempt/status = %+v, want attempt=2 max=4 status=503", got[0])
		}
		if got[0].Delay <= 0 {
			t.Errorf("delay = %v, want > 0", got[0].Delay)
		}
	})

	t.Run("nil observer disables inherited observer", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := New("test-provider", srv.URL, nil)
		c.Retry = RetryPolicy{MaxAttempts: 2, BaseDelay: 2 * time.Millisecond, MaxDelay: 10 * time.Millisecond}

		called := false
		ctx := WithRetryObserver(context.Background(), func(context.Context, RetryInfo) {
			called = true
		})
		ctx = WithRetryObserver(ctx, nil)

		resp, err := c.Get(ctx, "/v1/models")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		_ = resp.Body.Close()
		if called {
			t.Fatal("inherited observer was called despite nil override")
		}
	})
}
