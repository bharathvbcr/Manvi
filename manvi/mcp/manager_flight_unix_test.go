//go:build unix

package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestManagerCloseAllCancelsDetachedFlightAndReapsChild(t *testing.T) {
	stub := buildFlightStub(t)
	pidFile := filepath.Join(t.TempDir(), "pids")

	m := NewManager(t.TempDir())
	if err := m.RegisterServer(ServerConfig{
		Name:                  "hung",
		Command:               stub,
		Args:                  []string{"hang-ignore-eof", pidFile},
		StartupTimeoutSeconds: 30,
	}); err != nil {
		t.Fatal(err)
	}

	// Start a flight and cancel the initiating caller so the flight is purely
	// detached with no live waiters when CloseAll runs.
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	callerDone := make(chan error, 1)
	go func() {
		_, err := m.Client(callerCtx, "hung")
		callerDone <- err
	}()

	pids := waitForSpawnPIDs(t, pidFile, 1, 5*time.Second)
	pid := pids[0]
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	cancelCaller()
	select {
	case err := <-callerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("caller did not return after cancellation")
	}

	// CloseAll must cancel the detached flight and reap the child process before
	// returning, well before the 30s StartupTimeoutSeconds.
	start := time.Now()
	m.CloseAll()
	elapsed := time.Since(start)
	if elapsed > 10*time.Second {
		t.Fatalf("CloseAll took %s, expected prompt cancellation of detached flight", elapsed)
	}

	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child pid %d still alive after CloseAll returned (kill(0) err = %v)", pid, err)
	}
}
