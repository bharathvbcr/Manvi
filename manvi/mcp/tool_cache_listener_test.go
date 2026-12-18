package mcp

import (
	"testing"
	"time"
)

func TestOnToolCacheInvalidatedUnsubscribeStopsOnlyThatListener(t *testing.T) {
	m := NewManager(t.TempDir())
	t.Cleanup(m.CloseAll)
	var a, b []string
	unA := m.OnToolCacheInvalidated(func(s string) { a = append(a, s) })
	unB := m.OnToolCacheInvalidated(func(s string) { b = append(b, s) })
	m.notifyToolCacheInvalidated("one")
	unA()
	unA() // a second call is harmless and removes nothing else
	m.notifyToolCacheInvalidated("two")
	unB()
	m.notifyToolCacheInvalidated("three")
	if len(a) != 1 || a[0] != "one" {
		t.Fatalf("unsubscribed listener saw %v, want [one]", a)
	}
	if len(b) != 2 || b[0] != "one" || b[1] != "two" {
		t.Fatalf("remaining listener saw %v, want [one two]", b)
	}
	m.mu.RLock()
	left := len(m.toolCacheInvalidated)
	m.mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d listener(s) left after every unsubscribe", left)
	}
}

// The clear callback reaches into the manager and the registry; it must run
// after toolsMu is released, or a callback that reads the client's cache (as
// the manager's own does through Alive and LookupCachedTool) deadlocks.
func TestClearToolCacheRunsTheCallbackOutsideToolsMu(t *testing.T) {
	c := &Client{}
	c.setToolCache([]Tool{{Name: "echo"}})
	done := make(chan ToolLookupState, 1)
	c.setOnToolCacheClear(func() {
		_, state := c.LookupCachedTool("echo")
		c.setToolCache(nil)
		done <- state
	})
	go c.clearToolCache()
	select {
	case state := <-done:
		if state != ToolLookupUnlisted {
			t.Fatalf("callback saw the cache as %v, want it already cleared (unlisted)", state)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("clearToolCache callback deadlocked on toolsMu")
	}
}
