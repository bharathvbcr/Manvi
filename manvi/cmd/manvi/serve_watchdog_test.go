package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type blockingWriter struct {
	unblock chan struct{}
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.unblock
	return len(p), nil
}

func TestWriteWatchdogFastWriteDoesNotFire(t *testing.T) {
	var buf bytes.Buffer
	var fired atomic.Bool
	ww := newWriteWatchdog(&buf, 200*time.Millisecond, func() { fired.Store(true) })
	n, err := ww.Write([]byte("hello\n"))
	if err != nil || n != 6 {
		t.Fatalf("Write = (%d, %v), want (6, nil)", n, err)
	}
	if fired.Load() {
		t.Fatal("watchdog fired on a fast write")
	}
}

func TestWriteWatchdogCancelsContextOnBlockedWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	bw := &blockingWriter{unblock: make(chan struct{})}
	defer close(bw.unblock)

	ww := newWriteWatchdog(bw, 40*time.Millisecond, cancel)
	done := make(chan struct{})
	go func() {
		_, _ = ww.Write([]byte("stalled\n"))
		close(done)
	}()

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("watchdog did not cancel context on blocked write")
	}
}

func TestWriteWatchdogCancelsStdioServerOnBlockedPipe(t *testing.T) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = pipeR.Close()
		_ = pipeW.Close()
	}()

	inR, inW := io.Pipe()
	defer func() {
		_ = inR.Close()
		_ = inW.Close()
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stallErr := errors.New("stdout write stalled")
	var srv *serve.Server
	ww := newWriteWatchdog(pipeW, 60*time.Millisecond, func() {
		if srv != nil {
			srv.AbortStream(stallErr)
		}
		cancel()
	})
	srv = serve.New(ww, serve.Options{})

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ctx, inR)
	}()

	// Send enough hello requests without draining pipeR so pipeW fills its
	// kernel pipe buffer and blocks on Write.
	go func() {
		line := []byte(`{"id":"1","op":"hello","params":{"protocol":1}}` + "\n")
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if _, werr := inW.Write(line); werr != nil {
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("blocked stdout pipe did not trigger watchdog context cancellation")
	}

	// Serve must return the stall error even while pipeR remains open and
	// pipeW is still blocked in Write. Deferred pipeR.Close() unblocks the
	// parked writer goroutine during test teardown.
	select {
	case serveErr := <-serveDone:
		if !errors.Is(serveErr, stallErr) {
			t.Fatalf("Serve error = %v, want %v", serveErr, stallErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve deadlocked after watchdog fired on blocked stdout pipe")
	}
}
