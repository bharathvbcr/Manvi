package mcp

import (
	"io"
	"strings"
	"testing"
	"time"
)

// A call released by the end of the server's stdout must find the client
// already dead. The read loop released the waiting calls first and closed
// doneCh after, so a caller that returned on its released call and asked the
// Manager again could be handed the corpse: Alive was still true, and the
// next write failed with "file already closed"
// (TestManagerReplacesADeadClient in the race leg, run 46750019575).
//
// The release is held back here, by holding the lock it takes, and Alive must
// turn false while it waits: before the fix it could not, because doneCh only
// closed after the release.
func TestAClientIsDeadBeforeItsWaitingCallsAreReleased(t *testing.T) {
	stderrDone := make(chan struct{})
	close(stderrDone)
	waiting := make(chan *Response)
	c := &Client{
		cfg:        ServerConfig{Name: "t"},
		pending:    map[int64]chan *Response{1: waiting},
		doneCh:     make(chan struct{}),
		stderrDone: stderrDone,
		stdout:     io.NopCloser(strings.NewReader("")),
	}
	c.pendingMu.Lock()
	go c.readLoop()
	deadline := time.Now().Add(5 * time.Second)
	for c.Alive() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	alive := c.Alive()
	c.pendingMu.Unlock()
	if alive {
		t.Fatal("the client was still Alive with its stdout ended and a waiting call about to be released")
	}
	if _, ok := <-waiting; ok {
		t.Fatal("the waiting call was answered, not released")
	}
	<-c.Done()
}
