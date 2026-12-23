//go:build unix

package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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

// A server that never answers initialize is reported with how long it was
// given, as a timed-out call is; a caller that gave up first is not.
func TestStartupTimeoutNamesItsDuration(t *testing.T) {
	m := NewManager(t.TempDir())
	defer m.CloseAll()
	if err := m.RegisterServer(ServerConfig{
		Name:    "mute",
		Command: "/bin/sleep",
		Args:    []string{"30"},
		Timeout: 100 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}
	_, err := m.CallTool(t.Context(), "mute", "ping", nil)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out after 100ms") {
		t.Fatalf("CallTool on a server that never starts = %v, want a deadline error naming 100ms", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.CallTool(canceled, "mute", "ping", nil); err == nil || strings.Contains(err.Error(), "timed out after") {
		t.Fatalf("CallTool with a canceled caller = %v, want an error that does not blame the server", err)
	}
}
