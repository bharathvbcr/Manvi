package mcp

import (
	"strings"
	"testing"
	"time"
)

// A fatal handshake releases its waiters before it closes the client, because
// Close waits on the child process. In between, the client must already be
// dead: a caller that has just been told the handshake failed and asks Alive
// must not be told yes, or the Manager hands the poisoned session out again.
// The window is held open here so the order is checked every time.
func TestAFatalHandshakeIsNotAliveBeforeCloseRuns(t *testing.T) {
	c, in := newWiredClient()
	hold := make(chan struct{})
	reached := make(chan struct{})
	c.beforeHandshakeClose = func() {
		close(reached)
		<-hold
	}
	t.Cleanup(func() { _ = c.Close() })

	first := initAsync(c, withTimeout(t, 5*time.Second))
	waitForMethod(t, in, "initialize", 1)
	c.dispatch([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"1999-01-01","capabilities":{}}}`))
	o := receive(t, first, "first caller")
	if o.err == nil || !strings.Contains(o.err.Error(), "1999-01-01") {
		t.Fatalf("first caller: err = %v, want the unsupported revision named", o.err)
	}
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the fatal handshake never reached its close")
	}

	if c.Alive() {
		close(hold)
		t.Fatal("a client whose handshake ended is reported alive before Close has run")
	}
	if _, err := c.Initialize(withTimeout(t, time.Second)); err == nil || !strings.Contains(err.Error(), "1999-01-01") {
		close(hold)
		t.Fatalf("a later call: err = %v, want the same terminal error", err)
	}
	if err := c.Notify("notifications/ping", nil); err == nil {
		close(hold)
		t.Fatal("a notification was written on a session whose handshake ended")
	}
	close(hold)

	// Close still runs once the window ends, and a second Close is a no-op.
	deadline := time.Now().Add(5 * time.Second)
	for !c.closed.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the client whose handshake ended was never closed")
		}
		time.Sleep(time.Millisecond)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("a second Close: %v", err)
	}
}
