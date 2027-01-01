package serve

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// A request that has given up learns nothing about a repository, so the pool
// keeps no client for it: the next request is given the program.
func TestPoolKeepsNothingFromAGivenUpRequest(t *testing.T) {
	root := hp.Repo(t)
	standIn := hp.NewStandIn(t, t.TempDir(), "devmap")
	binary := filepath.Join(standIn.Dir, "devmap")
	hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
	pool := NewWarmDevmapPool(binary)
	defer func() { _ = pool.Close() }()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if w := pool.ForRoot(gone, root); w.pooled || !hostprogram.IsNoProgram(w.client.Binary) {
		t.Errorf("given up: pooled %v, runs %q", w.pooled, w.client.Binary)
	}
	if w := pool.ForRoot(t.Context(), root); !w.pooled || hostprogram.IsNoProgram(w.client.Binary) {
		t.Errorf("asked again: pooled %v, runs %q", w.pooled, w.client.Binary)
	}
	standIn.Untouched(t)
}

// The same for a handle the pool has since dropped, which is judged again when
// it is next used.
func TestDroppedHandleKeepsNothingFromAGivenUpCall(t *testing.T) {
	root := hp.Repo(t)
	standIn := hp.NewStandIn(t, t.TempDir(), "devmap")
	hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
	pool := NewWarmDevmapPool(filepath.Join(standIn.Dir, "devmap"))
	defer func() { _ = pool.Close() }()
	old := pool.ForRoot(t.Context(), root)
	pool.mu.Lock()
	pool.evictLocked(old)
	pool.mu.Unlock()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	client, done := old.lease(gone)
	done()
	if client == nil {
		t.Fatal("given up: no client")
	}
	if !hostprogram.IsNoProgram(client.Binary) {
		t.Errorf("given up: runs %q", client.Binary)
	}
	if w := pool.ForRoot(t.Context(), root); !w.pooled || hostprogram.IsNoProgram(w.client.Binary) {
		t.Errorf("asked again: pooled %v, runs %q", w.pooled, w.client.Binary)
	}
	standIn.Untouched(t)
}
