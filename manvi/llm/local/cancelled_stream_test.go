package local

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Ported from PR #393 (llm/local: propagate context in Validate): an
// already-cancelled turn must not contact the server on either validation path,
// including the AssumeModelServed one that skips /v1/models.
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
