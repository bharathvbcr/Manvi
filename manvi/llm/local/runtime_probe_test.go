package local

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeRuntimeContextRefreshesAfterServerRestart(t *testing.T) {
	var nCtx atomic.Int64
	nCtx.Store(16384)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = fmt.Fprint(w, `{"data":[{"id":"qwen-local"}]}`)
		case "/props":
			_, _ = fmt.Fprintf(w, `{"default_generation_settings":{"n_ctx":%d}}`, nCtx.Load())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{
		BaseURL:          srv.URL + "/v1",
		ContextWindow:    131072,
		DiscoveryTTL:     5 * time.Minute,
		DiscoveryTimeout: 2 * time.Second,
	}, noCredential)

	// First probe sees 16384.
	w1, ok := a.ProbeRuntimeContext(context.Background(), "qwen-local")
	if !ok || w1 != 16384 {
		t.Fatalf("first ProbeRuntimeContext = (%d, %v), want (16384, true)", w1, ok)
	}

	// Simulate operator restarting the local server with 64K runtime context
	// well within DiscoveryTTL.
	nCtx.Store(65536)

	w2, ok := a.ProbeRuntimeContext(context.Background(), "qwen-local")
	if !ok || w2 != 65536 {
		t.Fatalf("second ProbeRuntimeContext after restart = (%d, %v), want (65536, true)", w2, ok)
	}

	// Cached capability should also reflect the refreshed window.
	cap, ok := a.Capability("qwen-local")
	if !ok || cap.ContextWindow != 65536 {
		t.Fatalf("Capability after refresh = (%+v, %v), want ContextWindow=65536", cap, ok)
	}
}

func TestProbeRuntimeContextTrustDeclaredContextAndSilentDegrade(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = fmt.Fprint(w, `{"data":[{"id":"plain-model"}]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	t.Run("server without metadata degrades silently", func(t *testing.T) {
		a := New(Config{
			BaseURL:          srv.URL + "/v1",
			ContextWindow:    131072,
			DiscoveryTimeout: time.Second,
		}, noCredential)

		if w, ok := a.ProbeRuntimeContext(context.Background(), "plain-model"); ok || w != 0 {
			t.Fatalf("ProbeRuntimeContext = (%d, %v), want (0, false)", w, ok)
		}
	})

	t.Run("TrustDeclaredContext returns explicit operator override", func(t *testing.T) {
		a := New(Config{
			BaseURL:              srv.URL + "/v1",
			ContextWindow:        65536,
			TrustDeclaredContext: true,
		}, noCredential)

		if w, ok := a.ProbeRuntimeContext(context.Background(), "plain-model"); !ok || w != 65536 {
			t.Fatalf("ProbeRuntimeContext with TrustDeclaredContext = (%d, %v), want (65536, true)", w, ok)
		}
	})
}
