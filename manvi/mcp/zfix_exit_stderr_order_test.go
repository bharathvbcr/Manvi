package mcp

import (
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A call that arrives once the server's stdout has ended must carry what the
// server said on stderr. The read loop marks the stream ended, which turns Alive
// false, before it waits for the stderr reader (the order
// TestAClientIsDeadBeforeItsWaitingCallsAreReleased requires), so a call in that
// window was told the server had exited with whatever diagnostics had been read
// so far: none, when the token-bearing line was still in the pipe
// (TestMCPPassthroughSecretIsScrubbedFromToolResultAndSessionLog, run
// 47240715050).
//
// The stderr reader is held open and nothing in the test is timed against the
// client's own bounds: the call is made, the test waits until it is either
// answered (the old behaviour: it did not wait) or parked in awaitExit, and only
// then records the diagnostic and lets stderr end. A call that does not wait for
// stderr cannot carry the diagnostic whatever the machine's speed.
func TestACallAfterStdoutEndedWaitsForTheStderrDiagnostics(t *testing.T) {
	stderrDone := make(chan struct{})
	c := &Client{
		cfg:        ServerConfig{Name: "t"},
		pending:    map[int64]chan *Response{},
		doneCh:     make(chan struct{}),
		stderrDone: stderrDone,
		stdout:     io.NopCloser(strings.NewReader("")),
	}
	go c.readLoop()
	deadline := time.Now().Add(30 * time.Second)
	for c.Alive() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if c.Alive() {
		t.Fatal("the client never noticed its stdout had ended")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	answered := make(chan error, 1)
	go func() {
		_, _, err := c.send(ctx, "tools/call", nil)
		answered <- err
	}()
	for !parkedInAwaitExit() {
		select {
		case err := <-answered:
			t.Fatalf("send answered %q without waiting for the server's stderr to end", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("send neither answered nor waited for stderr")
		}
		time.Sleep(time.Millisecond)
	}

	c.recordError("the server said: refused token tok-1234")
	close(stderrDone)
	err := <-answered
	if err == nil || !strings.Contains(err.Error(), "has exited") {
		t.Fatalf("send on a dead client = %v, want the has-exited error", err)
	}
	if !strings.Contains(err.Error(), "refused token tok-1234") {
		t.Fatalf("the error does not carry what the server said on stderr: %v", err)
	}
	<-c.Done()
}

// parkedInAwaitExit reports whether some goroutine is waiting in awaitExit.
func parkedInAwaitExit() bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "mcp.(*Client).awaitExit")
}
