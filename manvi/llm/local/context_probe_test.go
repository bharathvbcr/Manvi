package local

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestCapabilityContextReturnsImmediatelyWhenCancelled(t *testing.T) {
	const model = "qwen-local"
	var listCalls, showCalls atomic.Int64
	var allowRespond atomic.Bool
	allowRespond.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowRespond.Load() {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Second):
				return
			}
		}
		switch r.URL.Path {
		case "/v1/models":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			showCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen.context_length": 65536},
				"parameters":   "num_ctx 65536",
				"capabilities": []string{"completion", "tools"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Cold cache with cancelled context against a hung server.
	allowRespond.Store(false)
	now := time.Now()
	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)
	a.now = func() time.Time { return now }

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	if _, ok := llm.CapabilityFor(cancelled, a, model); ok {
		t.Fatal("cold CapabilityFor(cancelled) = ok, want false")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("cold CapabilityFor(cancelled) took %s, want <200ms", elapsed)
	}

	// Warm the cache, advance past DiscoveryTTL, then hang the server and
	// verify cancelled CapabilityFor exits immediately.
	allowRespond.Store(true)
	cap, ok := llm.CapabilityFor(context.Background(), a, model)
	if !ok || cap.ContextWindow != 65536 {
		t.Fatalf("warm CapabilityFor = (%+v, %v), want window 65536", cap, ok)
	}

	allowRespond.Store(false)
	now = now.Add(61 * time.Second)

	start = time.Now()
	if _, ok := llm.CapabilityFor(cancelled, a, model); ok {
		t.Fatal("expired CapabilityFor(cancelled) = ok, want false")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("expired CapabilityFor(cancelled) took %s, want <200ms", elapsed)
	}
}

func TestRequiresTextOnlyToolHistoryReturnsImmediatelyWhenCancelled(t *testing.T) {
	const model = "completion-only"
	var allowRespond atomic.Bool
	allowRespond.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowRespond.Load() {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Second):
				return
			}
		}
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen.context_length": 32768},
				"capabilities": []string{"completion"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Now()
	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)
	a.now = func() time.Time { return now }

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	// Cold cache against hung server.
	allowRespond.Store(false)
	start := time.Now()
	if llm.RequiresTextOnlyToolHistory(cancelled, a, model) {
		t.Fatal("cold RequiresTextOnlyToolHistory(cancelled) = true, want false")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("cold RequiresTextOnlyToolHistory(cancelled) took %s, want <200ms", elapsed)
	}

	// Warm cache: should detect text-only tool history.
	allowRespond.Store(true)
	if !llm.RequiresTextOnlyToolHistory(context.Background(), a, model) {
		t.Fatal("warm RequiresTextOnlyToolHistory = false, want true")
	}

	// Expire TTL and hang server: PrepareHistoryForContext with cancelled ctx
	// must return immediately without stalling for DiscoveryTimeout.
	allowRespond.Store(false)
	now = now.Add(61 * time.Second)

	msgs := []llm.Message{{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
	}}
	start = time.Now()
	got, _ := llm.PrepareHistoryForContext(cancelled, msgs, a, model)
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("expired PrepareHistoryForContext(cancelled) took %s, want <200ms", elapsed)
	}
	if len(got) != 1 {
		t.Fatalf("PrepareHistoryForContext returned %d messages, want 1", len(got))
	}
}

func TestCapabilityContextCancelDoesNotAbortSiblingSingleFlight(t *testing.T) {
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
		BaseURL:              srv.URL + "/v1",
		SupportsTools:        true,
		TrustDeclaredContext: true,
		ContextWindow:        32768,
		DiscoveryTimeout:     5 * time.Second,
	}, noCredential)

	ctxA, cancelA := context.WithCancel(context.Background())
	okA := make(chan bool, 1)
	go func() {
		_, ok := a.CapabilityContext(ctxA, model)
		okA <- ok
	}()

	<-entered

	const siblings = 3
	siblingOK := make([]bool, siblings)
	var wg sync.WaitGroup
	for i := range siblings {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, siblingOK[idx] = a.CapabilityContext(context.Background(), model)
		}(i)
	}

	time.Sleep(20 * time.Millisecond)

	cancelStart := time.Now()
	cancelA()
	if got := <-okA; got {
		t.Fatal("cancelled caller CapabilityContext = true, want false")
	}
	if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
		t.Fatalf("cancelled caller took %s to exit, want <200ms", elapsed)
	}

	close(release)
	wg.Wait()

	for i, ok := range siblingOK {
		if !ok {
			t.Fatalf("sibling %d CapabilityContext = false, want true", i)
		}
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("/v1/models called %d times, want 1", got)
	}
}

func TestProbeRuntimeContextCancelledDoesNotClearCachedTimestamps(t *testing.T) {
	const model = "qwen-local"
	var listCalls, propsCalls atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/props":
			propsCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"default_generation_settings": map[string]any{"n_ctx": 49152},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)

	// Warm caches.
	cap, ok := a.CapabilityContext(context.Background(), model)
	if !ok || cap.ContextWindow != 49152 {
		t.Fatalf("warm CapabilityContext = (%+v, %v), want window 49152", cap, ok)
	}
	beforeList := listCalls.Load()
	beforeProps := propsCalls.Load()

	// Cancelled ProbeRuntimeContext must return immediately without clearing
	// a.fetched or a.runtimeAt.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if n, ok := a.ProbeRuntimeContext(cancelled, model); ok || n != 0 {
		t.Fatalf("ProbeRuntimeContext(cancelled) = (%d, %v), want (0, false)", n, ok)
	}

	a.mu.Lock()
	fetchedZero := a.fetched.IsZero()
	a.mu.Unlock()
	if fetchedZero {
		t.Fatal("ProbeRuntimeContext(cancelled) cleared a.fetched")
	}

	a.dimMu.Lock()
	runtimeAtZero := a.runtimeAt.IsZero()
	a.dimMu.Unlock()
	if runtimeAtZero {
		t.Fatal("ProbeRuntimeContext(cancelled) cleared a.runtimeAt")
	}

	// Subsequent CapabilityContext must serve from cache with zero new HTTP calls.
	if _, ok := a.CapabilityContext(context.Background(), model); !ok {
		t.Fatal("cached CapabilityContext = false, want true")
	}
	if listCalls.Load() != beforeList {
		t.Fatalf("/v1/models calls = %d, want %d (cached)", listCalls.Load(), beforeList)
	}
	if propsCalls.Load() != beforeProps {
		t.Fatalf("/props calls = %d, want %d (cached)", propsCalls.Load(), beforeProps)
	}
}

// TestCancelledCallerStillGetsFreshCachedAnswers: the turn context now reaches
// Capability and the text-only tool history check, and a turn that was just
// cancelled still records what it learned on the way out (output-cap
// truncation, overflow thresholds). A fresh cached answer costs no I/O, so a
// cancelled caller must get it rather than "not served" or "unknown".
func TestCancelledCallerStillGetsFreshCachedAnswers(t *testing.T) {
	const model = "completion-only"
	var hung atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hung.Load() {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen.context_length": 32768},
				"capabilities": []string{"completion"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Now()
	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		SupportsTools:    true,
		DiscoveryTTL:     60 * time.Second,
		DiscoveryTimeout: 5 * time.Second,
	}, noCredential)
	a.now = func() time.Time { return now }

	warm, ok := llm.CapabilityFor(context.Background(), a, model)
	if !ok || warm.ContextWindow != 32768 {
		t.Fatalf("warm CapabilityFor = (%+v, %v), want window 32768", warm, ok)
	}
	if !llm.RequiresTextOnlyToolHistory(context.Background(), a, model) {
		t.Fatal("warm RequiresTextOnlyToolHistory = false, want true")
	}

	// Still inside DiscoveryTTL; the server now hangs, so any answer below
	// can only have come from the cache.
	hung.Store(true)
	now = now.Add(10 * time.Second)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	got, ok := llm.CapabilityFor(cancelled, a, model)
	if !ok || got.ContextWindow != 32768 {
		t.Fatalf("cached CapabilityFor(cancelled) = (%+v, %v), want the cached window 32768", got, ok)
	}
	if !llm.RequiresTextOnlyToolHistory(cancelled, a, model) {
		t.Fatal("cached RequiresTextOnlyToolHistory(cancelled) = false, want the cached true")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("cached answers for a cancelled caller took %s, want no I/O", elapsed)
	}
}
