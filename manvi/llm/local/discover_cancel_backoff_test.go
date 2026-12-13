package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestDiscoverErrorTTLDoublesUpToDiscoveryTTL(t *testing.T) {
	for _, c := range []struct {
		failures  int
		discovery time.Duration
		want      time.Duration
	}{
		{0, DefaultDiscoveryTTL, 10 * time.Second},
		{1, DefaultDiscoveryTTL, 10 * time.Second},
		{2, DefaultDiscoveryTTL, 20 * time.Second},
		{3, DefaultDiscoveryTTL, 40 * time.Second},
		{4, DefaultDiscoveryTTL, 60 * time.Second},
		{30, DefaultDiscoveryTTL, 60 * time.Second},
		{1 << 30, DefaultDiscoveryTTL, 60 * time.Second},
		{1, 5 * time.Second, 5 * time.Second},
	} {
		if got := discoverErrorTTL(c.failures, c.discovery); got != c.want {
			t.Errorf("discoverErrorTTL(%d, %s) = %s, want %s", c.failures, c.discovery, got, c.want)
		}
	}
}

func TestStreamWithCancelledContextMakesNoHTTPRequests(t *testing.T) {
	for _, assumeServed := range []bool{false, true} {
		name := "discovery"
		if assumeServed {
			name = "assume_model_served"
		}
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			a := New(Config{
				BaseURL:           srv.URL + "/v1",
				SupportsTools:     true,
				AssumeModelServed: assumeServed,
				DiscoveryTimeout:  5 * time.Second,
			}, noCredential)

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			start := time.Now()
			_, err := a.Stream(ctx, llm.Request{
				Model:    "qwen-local",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			})
			elapsed := time.Since(start)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Stream with cancelled ctx = %v, want context.Canceled", err)
			}
			if elapsed > time.Second {
				t.Fatalf("Stream took %s on an already-cancelled ctx, want immediate return", elapsed)
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("already-cancelled Stream made %d HTTP requests, want 0", got)
			}
		})
	}
}

func TestStreamCancelledMidFlightDuringModelsDiscoveryDoesNotPoisonCache(t *testing.T) {
	const model = "qwen-local"
	var modelCalls atomic.Int64
	firstStarted := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			call := modelCalls.Add(1)
			if call == 1 {
				startOnce.Do(func() { close(firstStarted) })
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-firstStarted
		cancel()
	}()

	start := time.Now()
	_, err := a.Stream(ctx, llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Stream = %v, want context.Canceled", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancelled Stream took %s, expected prompt abort well below DiscoveryTimeout", elapsed)
	}

	a.mu.Lock()
	poisoned := a.lastErr
	failures := a.discoverFailures
	a.mu.Unlock()
	if poisoned != nil || failures != 0 {
		t.Fatalf("caller cancellation poisoned cache: lastErr=%v discoverFailures=%d", poisoned, failures)
	}

	stream, err := a.Stream(context.Background(), llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("subsequent Stream after cancelled discovery failed: %v", err)
	}
	_ = stream.Close()
}

func TestCancelledInflightLeaderWakesWaiterToTakeOver(t *testing.T) {
	const model = "qwen-local"
	var modelCalls atomic.Int64
	firstStarted := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if modelCalls.Add(1) == 1 {
			startOnce.Do(func() { close(firstStarted) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := a.Models(leaderCtx)
		leaderErrCh <- err
	}()

	<-firstStarted

	waiterDone := make(chan struct{})
	var waiterModels []string
	var waiterErr error
	go func() {
		defer close(waiterDone)
		waiterModels, waiterErr = a.Models(context.Background())
	}()

	// Give the waiter a moment to enter awaitInflight before cancelling the leader.
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	cancelLeader()

	if err := <-leaderErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}

	<-waiterDone
	if waiterErr != nil {
		t.Fatalf("waiter failed after leader cancellation: %v", waiterErr)
	}
	if len(waiterModels) != 1 || waiterModels[0] != model {
		t.Fatalf("waiter models = %v, want [%s]", waiterModels, model)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waiter took %s to recover after leader cancellation", elapsed)
	}
}

func TestStreamCancelledMidFlightDuringDimensionProbeDoesNotPoisonCache(t *testing.T) {
	const model = "qwen3:8b"
	var showCalls atomic.Int64
	showStarted := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			if showCalls.Add(1) == 1 {
				startOnce.Do(func() { close(showStarted) })
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{"qwen3.context_length": 131072},
				"parameters": "num_ctx 131072",
			})
		case "/api/ps":
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{}})
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		ContextWindow:    32768,
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-showStarted
		cancel()
	}()

	start := time.Now()
	_, err := a.Stream(ctx, llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Stream during probe = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancelled Stream during probe took %s, expected prompt abort", elapsed)
	}

	a.mu.Lock()
	poisoned := a.lastErr
	a.mu.Unlock()
	if poisoned != nil {
		t.Fatalf("dimension-probe cancellation poisoned lastErr: %v", poisoned)
	}

	dims := a.Dimensions(context.Background(), model)
	if !dims.Discovered() || dims.ContextWindow != 131072 {
		t.Fatalf("subsequent Dimensions = %+v, want discovered 131072 (not poisoned)", dims)
	}
}

func TestTransientModelsErrorRecoversAfterBackoff(t *testing.T) {
	const model = "qwen-local"
	var failing atomic.Bool
	failing.Store(true)
	var modelCalls atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			modelCalls.Add(1)
			if failing.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     DefaultDiscoveryTTL,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)
	now := time.Now()
	a.now = func() time.Time { return now }

	req := llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}

	if _, err := a.Stream(context.Background(), req); err == nil {
		t.Fatal("first Stream against 503 must fail")
	} else {
		var undiscoverable *ErrUndiscoverable
		if !errors.As(err, &undiscoverable) {
			t.Fatalf("want ErrUndiscoverable, got %T: %v", err, err)
		}
	}
	callsAfterFirst := modelCalls.Load()

	// Within the initial backoff window, the failure is served from cache.
	failing.Store(false)
	now = now.Add(unprobedRetry - time.Second)
	if _, err := a.Stream(context.Background(), req); err == nil {
		t.Fatal("Stream inside backoff window should serve cached error")
	}
	if got := modelCalls.Load(); got != callsAfterFirst {
		t.Fatalf("Stream inside backoff window issued extra /v1/models calls: got %d, want %d", got, callsAfterFirst)
	}

	// Once the initial backoff expires (far sooner than DiscoveryTTL=60s), Stream retries and succeeds.
	now = now.Add(2 * time.Second)
	stream, err := a.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream after backoff expiry should recover, got: %v", err)
	}
	_ = stream.Close()
}

func TestRepeatedModelsErrorsDoubleBackoffAndResetOnSuccess(t *testing.T) {
	const model = "qwen-local"
	var failing atomic.Bool
	failing.Store(true)
	var modelCalls atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		modelCalls.Add(1)
		if failing.Load() {
			// 400 is not retried by transport, so each discovery attempt is 1 HTTP call.
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
	}))
	t.Cleanup(srv.Close)

	a := New(Config{
		BaseURL:       srv.URL + "/v1",
		SupportsTools: true,
		DiscoveryTTL:  DefaultDiscoveryTTL,
	}, noCredential)
	now := time.Now()
	a.now = func() time.Time { return now }

	// Consecutive failure TTLs: 10s, 20s, 40s, 60s (capped at DiscoveryTTL).
	expectedTTLs := []time.Duration{
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		60 * time.Second,
	}
	for i, ttl := range expectedTTLs {
		before := modelCalls.Load()
		if _, err := a.Models(context.Background()); err == nil {
			t.Fatalf("failure %d unexpectedly succeeded", i+1)
		}
		after := modelCalls.Load()
		if after != before+1 {
			t.Fatalf("failure %d issued %d calls, want 1", i+1, after-before)
		}

		// Still cached 1s before the backoff expires.
		now = now.Add(ttl - time.Second)
		if _, err := a.Models(context.Background()); err == nil {
			t.Fatalf("cached failure %d unexpectedly succeeded", i+1)
		}
		if got := modelCalls.Load(); got != after {
			t.Fatalf("failure %d retried early at %s (before %s): calls=%d want=%d", i+1, ttl-time.Second, ttl, got, after)
		}

		// Advance past expiry for the next iteration.
		now = now.Add(2 * time.Second)
	}

	// Server recovers: discovery succeeds and resets consecutive failure count to 0.
	failing.Store(false)
	models, err := a.Models(context.Background())
	if err != nil || len(models) != 1 || models[0] != model {
		t.Fatalf("recovery Models = %v, err = %v", models, err)
	}
	a.mu.Lock()
	failuresAfterRecovery := a.discoverFailures
	a.mu.Unlock()
	if failuresAfterRecovery != 0 {
		t.Fatalf("discoverFailures after recovery = %d, want 0", failuresAfterRecovery)
	}

	// Expire positive TTL and fail again: backoff must restart at 10s, not 60s.
	now = now.Add(DefaultDiscoveryTTL + time.Second)
	failing.Store(true)
	before := modelCalls.Load()
	if _, err := a.Models(context.Background()); err == nil {
		t.Fatal("post-recovery failure unexpectedly succeeded")
	}
	after := modelCalls.Load()
	if after != before+1 {
		t.Fatalf("post-recovery failure issued %d calls, want 1", after-before)
	}

	// Recover after 11s (past initial 10s backoff, well below 60s).
	failing.Store(false)
	now = now.Add(unprobedRetry + time.Second)
	if models, err := a.Models(context.Background()); err != nil || len(models) != 1 {
		t.Fatalf("after reset, Models should retry at 10s and succeed; got models=%v err=%v", models, err)
	}
}
