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

func TestWithRetryObserverNotifiesOnPostAndPostStream(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	client := New("test", srv.URL, nil)
	client.Retry = RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   5 * time.Millisecond,
		MaxDelay:    10 * time.Millisecond,
		Jitter:      0,
	}

	var events []RetryEvent
	ctx := WithRetryObserver(context.Background(), func(ev RetryEvent) {
		events = append(events, ev)
	})

	resp, err := client.Post(ctx, "/v1/messages", map[string]any{"x": 1})
	if err != nil {
		t.Fatalf("Post failed: %v", err)
	}
	_ = resp.Body.Close()

	if len(events) != 1 {
		t.Fatalf("Post observed %d retry events, want 1", len(events))
	}
	if events[0].Provider != "test" || events[0].Attempt != 1 || events[0].MaxAttempts != 3 || events[0].Status != http.StatusTooManyRequests {
		t.Fatalf("unexpected retry event from Post: %+v", events[0])
	}
	if events[0].Delay <= 0 {
		t.Fatalf("expected positive delay, got %v", events[0].Delay)
	}

	// Verify PostStream invokes the observer identically.
	hits.Store(0)
	events = nil
	body, err := client.PostStream(ctx, "/v1/stream", map[string]any{"x": 1}, nil)
	if err != nil {
		t.Fatalf("PostStream failed: %v", err)
	}
	_, _ = io.ReadAll(body)
	_ = body.Close()

	if len(events) != 1 {
		t.Fatalf("PostStream observed %d retry events, want 1", len(events))
	}
	if events[0].Attempt != 1 || events[0].MaxAttempts != 3 || events[0].Status != http.StatusTooManyRequests {
		t.Fatalf("unexpected retry event from PostStream: %+v", events[0])
	}

	// Passing nil clears an inherited observer.
	hits.Store(0)
	events = nil
	resp, err = client.Post(WithRetryObserver(ctx, nil), "/v1/messages", map[string]any{"x": 1})
	if err != nil {
		t.Fatalf("Post with nil observer failed: %v", err)
	}
	_ = resp.Body.Close()
	if len(events) != 0 {
		t.Fatalf("nil observer still received %d events", len(events))
	}
}
