package sandbox

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// tempAcceptErr stands in for EMFILE/ENFILE: an Accept failure that says
// nothing about the listener itself.
type tempAcceptErr struct{}

func (tempAcceptErr) Error() string   { return "accept: too many open files" }
func (tempAcceptErr) Timeout() bool   { return false }
func (tempAcceptErr) Temporary() bool { return true }

// flakyListener fails its first `failures` Accepts (every Accept when inner is
// nil) and then hands out inner's connections.
type flakyListener struct {
	inner    net.Listener
	failures int32
	errs     atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.inner == nil || l.errs.Load() < l.failures {
		l.errs.Add(1)
		return nil, tempAcceptErr{}
	}
	return l.inner.Accept()
}

func (l *flakyListener) Close() error {
	if l.inner == nil {
		return nil
	}
	return l.inner.Close()
}

func (l *flakyListener) Addr() net.Addr {
	if l.inner == nil {
		return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
	}
	return l.inner.Addr()
}

// A transient Accept failure, such as running out of file descriptors, must
// not stop the proxy from accepting: once the condition clears, the next
// client is served.
func TestEgressProxyAcceptSurvivesTransientErrors(t *testing.T) {
	p, err := startEgressProxyWithOptions(context.Background(), EgressPolicy{Mode: EgressDenyAll}, egressProxyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &flakyListener{inner: inner, failures: 3}
	// Closed before p.Close (cleanups run last-in first-out), which is what
	// ends this loop: the proxy does not own this listener.
	t.Cleanup(func() { _ = ln.Close() })
	p.wg.Add(1)
	go p.acceptLoop(ln)

	conn, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("no answer after %d transient accept errors: the accept loop stopped: %v", ln.errs.Load(), err)
	}
	if !strings.HasPrefix(line, "HTTP/1.1 ") {
		t.Fatalf("status line = %q, want an HTTP response from the proxy", line)
	}
	if got := ln.errs.Load(); got != 3 {
		t.Fatalf("accept errors seen = %d, want 3", got)
	}
}

// While the accept loop is backing off after errors it must neither spin nor
// hold up Close: Close ends the pause and the loop at once.
func TestEgressProxyCloseStopsAcceptBackoff(t *testing.T) {
	p, err := startEgressProxyWithOptions(context.Background(), EgressPolicy{Mode: EgressDenyAll}, egressProxyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ln := &flakyListener{} // every Accept fails
	p.wg.Add(1)
	go p.acceptLoop(ln)

	// 5+10+...+640 ms of pauses, then the next one is at the 1 s cap.
	const atCap = 9
	deadline := time.Now().Add(10 * time.Second)
	for ln.errs.Load() < atCap {
		if time.Now().After(deadline) {
			_ = p.Close()
			t.Fatalf("the accept loop stopped retrying after %d errors", ln.errs.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := ln.errs.Load(); got > atCap+1 {
		t.Fatalf("%d accept attempts in the back-off window; the loop is spinning", got)
	}

	closed := make(chan struct{})
	start := time.Now()
	go func() {
		_ = p.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return while the accept loop was backing off")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("Close took %s; it waited out the accept back-off", d)
	}
	n := ln.errs.Load()
	time.Sleep(50 * time.Millisecond)
	if ln.errs.Load() != n {
		t.Fatal("the accept loop kept running after Close")
	}
}
