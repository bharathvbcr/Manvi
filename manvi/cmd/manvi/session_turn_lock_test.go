package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

const sessionTurnLockHelperEnv = "MANVI_SESSION_TURN_LOCK_HELPER"

func TestSessionTurnLockHelperProcess(t *testing.T) {
	mode := os.Getenv(sessionTurnLockHelperEnv)
	if mode == "" {
		return
	}
	switch mode {
	case "hold":
		storeDir := os.Getenv("MANVI_HELPER_STORE_DIR")
		sessionID := os.Getenv("MANVI_HELPER_SESSION_ID")
		unlock, err := lockSessionTurn(context.Background(), storeDir, sessionID, nil)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "hold lockSessionTurn: %v\n", err)
			os.Exit(2)
		}
		defer unlock()
		_, _ = fmt.Fprintln(os.Stdout, "LOCKED")
		time.Sleep(time.Hour)
	case "wake":
		root := os.Getenv("MANVI_HELPER_ROOT")
		cleanupRoot := setProjectRootForTest(root)
		defer cleanupRoot()

		var sched session.Schedule
		if err := json.Unmarshal([]byte(os.Getenv("MANVI_HELPER_SCHED_JSON")), &sched); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "unmarshal schedule: %v\n", err)
			os.Exit(2)
		}
		reg, err := newRegistry(configPath())
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "newRegistry: %v\n", err)
			os.Exit(2)
		}
		store := session.NewStore(sessionsDir())
		defer func() { _ = store.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := executeScheduledSessionTurn(ctx, reg, nil, store, sched, scheduledDeny{}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "executeScheduledSessionTurn: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(2)
	}
}

func startLockHolderChild(t *testing.T, storeDir, sessionID string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSessionTurnLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		sessionTurnLockHelperEnv+"=hold",
		"MANVI_HELPER_STORE_DIR="+storeDir,
		"MANVI_HELPER_SESSION_ID="+sessionID,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})

	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case line := <-ready:
		if line != "LOCKED" {
			t.Fatalf("child printed %q (stderr: %s), want LOCKED", line, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("child did not acquire lock in time (stderr: %s)", stderr.String())
	}
	return cmd
}

func startDaemonWakeChild(t *testing.T, root, stateDir, llmURL string, sched session.Schedule) (*exec.Cmd, *strings.Builder) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	rawSched, err := json.Marshal(sched)
	if err != nil {
		t.Fatalf("marshal schedule: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSessionTurnLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		sessionTurnLockHelperEnv+"=wake",
		"MANVI_HELPER_ROOT="+root,
		"MANVI_STATE_DIR="+stateDir,
		"MANVI_HARNESS_INIT_ENABLED=false",
		"MANVI_LLM_PROVIDER_DEFAULT=local",
		"MANVI_LLM_LOCAL_BASE_URL="+llmURL,
		"MANVI_LLM_LOCAL_MODEL=mock-model",
		"MANVI_HELPER_SCHED_JSON="+string(rawSched),
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon wake child: %v", err)
	}
	return cmd, &stderr
}

func TestCrossProcessTUIAndDaemonTurnsPreserveBothTranscripts(t *testing.T) {
	t.Run("daemon_holds_lock_tui_waits", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MANVI_STATE_DIR", stateDir)

		turn2Started := make(chan struct{})
		var turn2Done atomic.Bool
		var turn3SawTurn2Done atomic.Bool

		rig := newScheduledRig(t, permissionModeAsk, func(turn int) (map[string]any, string) {
			switch turn {
			case 2:
				close(turn2Started)
				time.Sleep(250 * time.Millisecond)
				turn2Done.Store(true)
			case 3:
				turn3SawTurn2Done.Store(turn2Done.Load())
			}
			return sayDone(turn)
		})
		sink := &capturingSink{}
		rig.host.sinks = func(string) ui.Sink { return sink }

		sc := rig.schedule(t, "daemon follow-up")
		llmURL := os.Getenv("MANVI_LLM_LOCAL_BASE_URL")

		child, stderr := startDaemonWakeChild(t, rig.root, stateDir, llmURL, sc)
		select {
		case <-turn2Started:
		case <-time.After(15 * time.Second):
			_ = child.Process.Kill()
			_ = child.Wait()
			t.Fatalf("daemon child never reached model (stderr: %s)", stderr.String())
		}

		// Launch TUI Submit while the daemon child process is mid-turn.
		if err := rig.host.Submit(t.Context(), "S1", "tui follow-up"); err != nil {
			t.Fatalf("TUI Submit: %v", err)
		}
		if err := child.Wait(); err != nil {
			t.Fatalf("daemon child failed: %v\nstderr: %s", err, stderr.String())
		}

		if !turn3SawTurn2Done.Load() {
			t.Error("TUI turn reached the model before the daemon turn finished")
		}
		got := storedTranscript(t, sc.SessionID)
		for _, want := range []string{"seed prompt", "daemon follow-up", "tui follow-up"} {
			if !strings.Contains(got, want) {
				t.Errorf("saved transcript lost %q", want)
			}
		}
		shown := transcript(sink)
		if !strings.Contains(shown, "waiting for another process") {
			t.Errorf("expected TUI waiting notice when blocked behind daemon, got:\n%s", shown)
		}
		if strings.Contains(shown, "not being saved") {
			t.Errorf("unexpected save error notice:\n%s", shown)
		}
	})

	t.Run("tui_holds_lock_daemon_waits", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MANVI_STATE_DIR", stateDir)

		tuiStarted := make(chan struct{})
		var tuiDone atomic.Bool
		var daemonSawTUIDone atomic.Bool

		rig := newScheduledRig(t, permissionModeAsk, func(turn int) (map[string]any, string) {
			switch turn {
			case 2:
				close(tuiStarted)
				time.Sleep(250 * time.Millisecond)
				tuiDone.Store(true)
			case 3:
				daemonSawTUIDone.Store(tuiDone.Load())
			}
			return sayDone(turn)
		})
		sc := rig.schedule(t, "daemon waiting turn")
		llmURL := os.Getenv("MANVI_LLM_LOCAL_BASE_URL")

		tuiErrCh := make(chan error, 1)
		go func() {
			tuiErrCh <- rig.host.Submit(t.Context(), "S1", "tui active turn")
		}()

		select {
		case <-tuiStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("TUI turn never reached model")
		}

		child, stderr := startDaemonWakeChild(t, rig.root, stateDir, llmURL, sc)
		if err := <-tuiErrCh; err != nil {
			t.Fatalf("TUI Submit: %v", err)
		}
		if err := child.Wait(); err != nil {
			t.Fatalf("daemon child failed: %v\nstderr: %s", err, stderr.String())
		}

		if !daemonSawTUIDone.Load() {
			t.Error("daemon turn reached the model before the TUI turn finished")
		}
		got := storedTranscript(t, sc.SessionID)
		for _, want := range []string{"seed prompt", "tui active turn", "daemon waiting turn"} {
			if !strings.Contains(got, want) {
				t.Errorf("saved transcript lost %q", want)
			}
		}
	})
}

func TestSessionTurnLockHonorsContextCancellation(t *testing.T) {
	t.Run("tui_submit", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MANVI_STATE_DIR", stateDir)

		rig := newScheduledRig(t, permissionModeAsk, sayDone)
		sc := rig.schedule(t, "unused")
		child := startLockHolderChild(t, sessionsDir(), sc.SessionID)

		before := len(rig.model.seen())
		cancelCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := rig.host.Submit(cancelCtx, "S1", "cancelled while waiting")
		elapsed := time.Since(start)

		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Submit err = %v, want context.DeadlineExceeded", err)
		}
		var refused *tui.InputRefusedError
		if !errors.As(err, &refused) || refused.Text != "cancelled while waiting" {
			t.Fatalf("Submit err = %v, want InputRefusedError preserving prompt text", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Submit took %v to honor cancellation, want prompt return", elapsed)
		}
		if got := len(rig.model.seen()); got != before {
			t.Fatalf("model was called %d time(s) after cancelled lock wait", got-before)
		}

		_ = child.Process.Kill()
		_ = child.Wait()

		if err := rig.host.Submit(t.Context(), "S1", "after release"); err != nil {
			t.Fatalf("Submit after lock release: %v", err)
		}
		got := storedTranscript(t, sc.SessionID)
		if !strings.Contains(got, "seed prompt") || !strings.Contains(got, "after release") {
			t.Errorf("session state corrupted after cancellation: %s", got)
		}
		if strings.Contains(got, "cancelled while waiting") {
			t.Errorf("cancelled prompt should not appear in transcript")
		}
	})

	t.Run("daemon_wake", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MANVI_STATE_DIR", stateDir)

		rig := newScheduledRig(t, permissionModeAsk, sayDone)
		sc := rig.schedule(t, "daemon cancelled")
		child := startLockHolderChild(t, sessionsDir(), sc.SessionID)
		defer func() {
			_ = child.Process.Kill()
			_ = child.Wait()
		}()

		before := len(rig.model.seen())
		cancelCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()

		err := executeScheduledSessionTurn(cancelCtx, scheduledTestRegistry(t), nil, rig.store, sc, scheduledDeny{})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("executeScheduledSessionTurn err = %v, want context.DeadlineExceeded", err)
		}
		if got := len(rig.model.seen()); got != before {
			t.Fatalf("model was called %d time(s) after cancelled lock wait", got-before)
		}
	})
}

func TestSessionTurnLockReleasesOnSIGKILL(t *testing.T) {
	storeDir := t.TempDir()
	sessionID := "deadbeef01234567"

	child := startLockHolderChild(t, storeDir, sessionID)

	shortCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if unlock, err := lockSessionTurn(shortCtx, storeDir, sessionID, nil); !errors.Is(err, context.DeadlineExceeded) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("lock while child holds it: err = %v, want DeadlineExceeded", err)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatalf("Kill child: %v", err)
	}
	_ = child.Wait()

	recoverCtx, recoverCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer recoverCancel()
	unlock, err := lockSessionTurn(recoverCtx, storeDir, sessionID, nil)
	if err != nil {
		t.Fatalf("lock after SIGKILL failed: %v", err)
	}
	unlock()
}

func TestSessionTurnLockMapHasNoLeaks(t *testing.T) {
	storeDir := t.TempDir()

	// Sequential acquire/release across many distinct session IDs.
	for i := range 100 {
		id := fmt.Sprintf("%016x", i+1)
		unlock, err := lockSessionTurn(t.Context(), storeDir, id, nil)
		if err != nil {
			t.Fatalf("lock %s: %v", id, err)
		}
		unlock()
	}

	// Concurrent contention + cancelled waiters across distinct session IDs.
	var wg sync.WaitGroup
	for i := range 10 {
		id := fmt.Sprintf("a00000000000%04x", i)
		for g := range 4 {
			wg.Add(1)
			go func(cancelEarly bool) {
				defer wg.Done()
				ctx := t.Context()
				if cancelEarly {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 10*time.Millisecond)
					defer cancel()
				}
				unlock, err := lockSessionTurn(ctx, storeDir, id, nil)
				if err != nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
				unlock()
			}(g == 3)
		}
	}
	wg.Wait()

	if got := sessionTurnLocks.len(); got != 0 {
		t.Fatalf("sessionTurnLocks has %d leaked entries, want 0", got)
	}
}

func TestSessionTurnLockFailsClosedWhenUnsupported(t *testing.T) {
	orig := acquireFileLock
	acquireFileLock = func(context.Context, string) (func(), error) {
		return nil, filelock.ErrUnsupported
	}
	t.Cleanup(func() { acquireFileLock = orig })

	_, err := lockSessionTurn(t.Context(), t.TempDir(), "0123456789abcdef", nil)
	if err == nil || !errors.Is(err, filelock.ErrUnsupported) {
		t.Fatalf("err = %v, want error wrapping filelock.ErrUnsupported", err)
	}
	if got := sessionTurnLocks.len(); got != 0 {
		t.Fatalf("sessionTurnLocks leaked %d entries on ErrUnsupported, want 0", got)
	}
}

func TestSessionTurnLockRejectsInvalidSessionID(t *testing.T) {
	storeDir := t.TempDir()
	for _, bad := range []string{"", "../escape", "UPPER", "a/b", "a.b", strings.Repeat("a", 65)} {
		if _, err := lockSessionTurn(t.Context(), storeDir, bad, nil); err == nil {
			t.Errorf("lockSessionTurn(%q) succeeded, want error", bad)
		}
	}
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("invalid session IDs created files in %s: %v", filepath.Base(storeDir), entries)
	}
}
