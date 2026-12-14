package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestCancelledCallerReturnsImmediatelyWithoutDiscovery(t *testing.T) {
	var modelCalls, showCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			modelCalls.Add(1)
			time.Sleep(2 * time.Second)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "qwen-local"}}})
		case "/api/show":
			showCalls.Add(1)
			time.Sleep(2 * time.Second)
			_ = json.NewEncoder(w).Encode(map[string]any{"model_info": map[string]any{"qwen.context_length": 65536}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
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
		t.Fatalf("Stream err = %v, want context.Canceled", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("cancelled Stream took %s, want immediate return", elapsed)
	}
	if got := modelCalls.Load(); got != 0 {
		t.Fatalf("cancelled Stream issued %d /v1/models calls, want 0", got)
	}
	if got := showCalls.Load(); got != 0 {
		t.Fatalf("cancelled Stream issued %d /api/show calls, want 0", got)
	}
}

func TestCancellingInitiatingCallerDoesNotAbortSharedDiscovery(t *testing.T) {
	const model = "qwen-local"
	var listCalls atomic.Int64
	entered := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if listCalls.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		_, err := a.Models(ctxA)
		errChA <- err
	}()

	<-entered

	const siblings = 4
	siblingModels := make([][]string, siblings)
	siblingErrs := make([]error, siblings)
	var wg sync.WaitGroup
	for i := range siblings {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			siblingModels[idx], siblingErrs[idx] = a.Models(context.Background())
		}(i)
	}

	// Give siblings a brief moment to join the in-flight channel before cancelling A.
	time.Sleep(20 * time.Millisecond)

	cancelStart := time.Now()
	cancelA()
	if err := <-errChA; !errors.Is(err, context.Canceled) {
		t.Fatalf("initiating caller err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
		t.Fatalf("initiating caller took %s to exit after cancel", elapsed)
	}

	close(release)
	wg.Wait()

	for i := range siblings {
		if siblingErrs[i] != nil {
			t.Fatalf("sibling %d err = %v, want nil", i, siblingErrs[i])
		}
		if len(siblingModels[i]) != 1 || siblingModels[i][0] != model {
			t.Fatalf("sibling %d models = %v, want [%s]", i, siblingModels[i], model)
		}
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("/v1/models called %d times, want 1", got)
	}
}

func TestCancellingInitiatingCallerDoesNotAbortSharedDimensionProbe(t *testing.T) {
	const model = "qwen3.5:4b"
	var showCalls atomic.Int64
	entered := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			if showCalls.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{"qwen3_5.context_length": 262144},
				"parameters": "num_ctx 262144",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		ContextWindow:    32768,
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)

	// Warm /v1/models first so we isolate the /api/show dimension flight.
	if _, err := a.Models(context.Background()); err != nil {
		t.Fatalf("Models: %v", err)
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		_, err := a.Stream(ctxA, llm.Request{
			Model:    model,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		})
		errChA <- err
	}()

	<-entered

	const siblings = 4
	results := make([]Dimensions, siblings)
	var wg sync.WaitGroup
	for i := range siblings {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = a.Dimensions(context.Background(), model)
		}(i)
	}

	time.Sleep(20 * time.Millisecond)

	cancelStart := time.Now()
	cancelA()
	if err := <-errChA; !errors.Is(err, context.Canceled) {
		t.Fatalf("initiating Stream err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
		t.Fatalf("initiating Stream took %s to exit after cancel", elapsed)
	}

	close(release)
	wg.Wait()

	for i, d := range results {
		if d.ContextWindow != 262144 || !d.Discovered() {
			t.Fatalf("sibling %d dims = %+v, want discovered 262144", i, d)
		}
	}
	if got := showCalls.Load(); got != 1 {
		t.Fatalf("/api/show called %d times, want 1", got)
	}
}

func TestDiscoveryErrorBackoffFormula(t *testing.T) {
	for _, tc := range []struct {
		failures int
		ttl      time.Duration
		want     time.Duration
	}{
		{0, 60 * time.Second, 60 * time.Second},
		{1, 60 * time.Second, 5 * time.Second},
		{2, 60 * time.Second, 10 * time.Second},
		{3, 60 * time.Second, 20 * time.Second},
		{4, 60 * time.Second, 40 * time.Second},
		{5, 60 * time.Second, 60 * time.Second},
		{30, 60 * time.Second, 60 * time.Second},
		{1 << 30, time.Hour, time.Hour},
		{1, 2 * time.Second, 2 * time.Second},
	} {
		if got := discoveryErrorBackoff(tc.failures, tc.ttl); got != tc.want {
			t.Errorf("discoveryErrorBackoff(%d, %s) = %s, want %s", tc.failures, tc.ttl, got, tc.want)
		}
	}
}

func TestDiscoveryTransientErrorBacksOffAndRecovers(t *testing.T) {
	const model = "qwen-local"
	var status atomic.Int64
	var calls atomic.Int64
	status.Store(http.StatusServiceUnavailable)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls.Add(1)
		if s := int(status.Load()); s != http.StatusOK {
			w.WriteHeader(s)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: time.Second,
	}, noCredential)
	now := time.Now()
	a.now = func() time.Time { return now }

	// Failure 1 at t=0 -> 5s backoff.
	if _, err := a.Models(context.Background()); err == nil {
		t.Fatal("expected error on 503")
	}
	afterFirst := calls.Load()

	// Within 5s backoff (t=3s): cached error, no new request.
	now = now.Add(3 * time.Second)
	if _, err := a.Models(context.Background()); err == nil {
		t.Fatal("expected cached error inside 5s backoff")
	}
	if calls.Load() != afterFirst {
		t.Fatalf("calls = %d inside 5s backoff, want %d", calls.Load(), afterFirst)
	}

	// Past 5s backoff (t=6s): retries and fails -> failure 2, 10s backoff.
	now = now.Add(3 * time.Second)
	if _, err := a.Models(context.Background()); err == nil {
		t.Fatal("expected error on second 503")
	}
	afterSecond := calls.Load()
	if afterSecond <= afterFirst {
		t.Fatal("expected retry after 5s backoff")
	}

	// Within 10s backoff (t=14s, 8s after second failure): cached error, no new request.
	now = now.Add(8 * time.Second)
	if _, err := a.Models(context.Background()); err == nil {
		t.Fatal("expected cached error inside 10s backoff")
	}
	if calls.Load() != afterSecond {
		t.Fatalf("calls = %d inside 10s backoff, want %d", calls.Load(), afterSecond)
	}

	// Server recovers; past 10s backoff (t=17s, 11s after second failure): succeeds.
	status.Store(http.StatusOK)
	now = now.Add(3 * time.Second)
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatalf("expected recovery after backoff, got: %v", err)
	}
	if len(models) != 1 || models[0] != model {
		t.Fatalf("models = %v, want [%s]", models, model)
	}
}

func TestDiscoveryStaleFallbackOnTransientErrorAndExpiry(t *testing.T) {
	const model = "qwen-local"
	var status atomic.Int64
	var calls atomic.Int64
	status.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls.Add(1)
		if s := int(status.Load()); s != http.StatusOK {
			w.WriteHeader(s)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: time.Second,
	}, noCredential)
	now := time.Now()
	a.now = func() time.Time { return now }

	// Warm healthy cache at t=0.
	models, err := a.Models(context.Background())
	if err != nil || len(models) != 1 || models[0] != model {
		t.Fatalf("initial Models = (%v, %v), want [%s]", models, err, model)
	}

	// Server restarts and returns 503.
	status.Store(http.StatusServiceUnavailable)

	// Past DiscoveryTTL (t=61s): refresh fails, but stale listing is served within grace window.
	now = now.Add(61 * time.Second)
	models, err = a.Models(context.Background())
	if err != nil || len(models) != 1 || models[0] != model {
		t.Fatalf("stale Models at t=61s = (%v, %v), want stale [%s]", models, err, model)
	}
	afterStaleRefresh := calls.Load()

	// Within 5s backoff (t=63s): still serves stale without hitting server.
	now = now.Add(2 * time.Second)
	models, err = a.Models(context.Background())
	if err != nil || len(models) != 1 || models[0] != model {
		t.Fatalf("stale Models at t=63s = (%v, %v), want stale [%s]", models, err, model)
	}
	if calls.Load() != afterStaleRefresh {
		t.Fatalf("calls = %d inside stale backoff, want %d", calls.Load(), afterStaleRefresh)
	}

	// Past 5s backoff (t=67s): schedules next refresh, still fails, still within 120s stale window.
	now = now.Add(4 * time.Second)
	models, err = a.Models(context.Background())
	if err != nil || len(models) != 1 || models[0] != model {
		t.Fatalf("stale Models at t=67s = (%v, %v), want stale [%s]", models, err, model)
	}
	if calls.Load() <= afterStaleRefresh {
		t.Fatal("expected refresh attempt after 5s backoff")
	}

	// Past stale grace window (t=125s >= 120s): stale fallback expires and error is returned.
	now = now.Add(58 * time.Second)
	_, err = a.Models(context.Background())
	var undiscoverable *ErrUndiscoverable
	if !errors.As(err, &undiscoverable) {
		t.Fatalf("Models after stale grace expiry err = %v, want *ErrUndiscoverable", err)
	}

	// Server returns; past backoff it recovers cleanly.
	status.Store(http.StatusOK)
	now = now.Add(61 * time.Second)
	models, err = a.Models(context.Background())
	if err != nil || len(models) != 1 || models[0] != model {
		t.Fatalf("recovered Models = (%v, %v), want [%s]", models, err, model)
	}
}

func TestDiscoveryDoesNotServeStaleForErrNoModelsListed(t *testing.T) {
	var empty atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if empty.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "qwen-local"}}})
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: time.Second,
	}, noCredential)
	now := time.Now()
	a.now = func() time.Time { return now }

	if models, err := a.Models(context.Background()); err != nil || len(models) != 1 {
		t.Fatalf("initial Models = (%v, %v), want 1 model", models, err)
	}

	// Server unloads all models and explicitly returns an empty list.
	empty.Store(true)
	now = now.Add(61 * time.Second)
	_, err := a.Models(context.Background())
	if !errors.Is(err, ErrNoModelsListed) {
		t.Fatalf("empty listing err = %v, want ErrNoModelsListed (must not serve stale)", err)
	}

	// Within backoff window, still returns ErrNoModelsListed rather than stale.
	now = now.Add(2 * time.Second)
	_, err = a.Models(context.Background())
	if !errors.Is(err, ErrNoModelsListed) {
		t.Fatalf("cached empty listing err = %v, want ErrNoModelsListed", err)
	}
}

func TestLocalStreamValidatesOncePerCall(t *testing.T) {
	const model = "qwen-local"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, noCredential)

	stream, err := a.Stream(context.Background(), llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	_ = stream.Close()

	if got := a.validateCount.Load(); got != 1 {
		t.Fatalf("validate ran %d times for one Stream call, want 1", got)
	}
}

func TestSingleFlightNoGoroutineLeak(t *testing.T) {
	const model = "qwen-local"
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTimeout: 200 * time.Millisecond,
	}, noCredential)

	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	_, _ = a.Models(ctx)

	close(release)

	// Wait for the detached flight to finish and settle.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		active := a.flight != nil
		a.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	a.mu.Lock()
	if a.flight != nil {
		a.mu.Unlock()
		t.Fatal("discovery flight remained active after server released")
	}
	a.mu.Unlock()

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+4 {
		t.Fatalf("goroutine count grew from %d to %d", before, after)
	}
}
