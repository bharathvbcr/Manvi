package mcp

import (
	"context"
	"io"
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
// The stderr reader is held back here, and the diagnostic is recorded only after
// the call has been made: a call that does not wait for it cannot carry it.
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
	deadline := time.Now().Add(5 * time.Second)
	for c.Alive() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if c.Alive() {
		t.Fatal("the client never noticed its stdout had ended")
	}
	time.AfterFunc(200*time.Millisecond, func() {
		c.recordError("the server said: refused token tok-1234")
		close(stderrDone)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := c.send(ctx, "tools/call", nil)
	if err == nil || !strings.Contains(err.Error(), "has exited") {
		t.Fatalf("send on a dead client = %v, want the has-exited error", err)
	}
	if !strings.Contains(err.Error(), "refused token tok-1234") {
		t.Fatalf("the error does not carry what the server said on stderr: %v", err)
	}
	<-c.Done()
}
