//go:build linux || darwin

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func parkedDaemon(t *testing.T) (*serve.ScheduleRunner, func() string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mvpark-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	st := session.NewStore(filepath.Join(dir, "sessions"))
	t.Cleanup(func() { _ = st.Close() })
	r, err := serve.NewScheduleRunner(serve.ScheduleRunnerConfig{Store: st, Exec: func(ctx context.Context, _ session.Schedule, a ui.Approver) error {
		_, err := a.Approve(ctx, ui.Request{Rule: "command.shell", Subject: "command", Path: "rm -rf build/", Reason: "shell execution", Grantable: true})
		return err
	}})
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "serve.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := serve.ListenSocket(ctx, serve.SocketConfig{Path: sock, IdleExit: time.Minute, Scheduler: r,
		Options: serve.Options{Modules: []serve.Module{serve.ScheduleModule{Runner: r}}}})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(ctx) }()
	t.Cleanup(func() { cancel(); _ = r.Close(); <-done })
	t.Setenv("MANVI_SERVE_SOCKET", sock)
	return r, func() string {
		sc, e := r.Create(ctx, serve.SessionScheduleCreateParams{SessionID: "other-session", DelayMS: 1})
		if e != nil {
			t.Fatal(e)
		}
		for i := 0; len(r.ListApprovals("")) == 0; i++ {
			if i > 300 {
				t.Fatal("never parked")
			}
			time.Sleep(10 * time.Millisecond)
		}
		return sc.ID
	}
}

func ptyShows(out *ptyOutput, want string, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if out.contains(want) {
			return true
		}
	}
	return false
}

func TestApprovalParkedBeforeTheTUIOpensGetsACard(t *testing.T) {
	_, park := parkedDaemon(t)
	park()
	_, _, _, out := tuiOnAPty(t)
	if !ptyShows(out, "approval required", 8*time.Second) {
		t.Errorf("status bar shows the parked approval (%v) but no card ever opened", out.contains("1 approval"))
	}
}

func TestCardForAnApprovalSettledElsewhereIsWithdrawn(t *testing.T) {
	r, park := parkedDaemon(t)
	_, _, _, out := tuiOnAPty(t)
	time.Sleep(3 * time.Second) // past the first poll, once a tab exists
	id := park()
	if !ptyShows(out, "approval required", 8*time.Second) {
		t.Fatal("no card")
	}
	if _, e := r.Cancel(context.Background(), id); e != nil {
		t.Fatal(e)
	}
	if !ptyShows(out, "withdrawn", 8*time.Second) {
		t.Errorf("8s after the schedule was cancelled its approval card is still up")
	}
}

// An answer the daemon never received is not a decision: the operator is told,
// and the approval is still parked.
func TestAnAnswerTheDaemonDidNotTakeIsReported(t *testing.T) {
	r, park := parkedDaemon(t)
	park()
	_, master, _, out := tuiOnAPty(t)
	if !ptyShows(out, "approval required", 8*time.Second) {
		t.Fatal("no card")
	}
	if !out.contains("scheduled session other-sessio") {
		t.Error("the card does not say which session asked")
	}
	if err := os.Remove(os.Getenv("MANVI_SERVE_SOCKET")); err != nil { //nolint:gosec // the socket parkedDaemon made
		t.Fatal(err)
	}
	time.Sleep(time.Second) // past the card's quiet period
	if _, err := master.WriteString("\x1b"); err != nil {
		t.Fatal(err)
	}
	if !ptyShows(out, "did not take", 8*time.Second) {
		t.Error("the lost answer was not reported")
	}
	if n := len(r.ListApprovals("")); n != 1 {
		t.Errorf("%d approvals parked, want 1", n)
	}
}

// A daemon that refuses to start says why on its stderr, and the error carries
// it, without control characters.
func TestADaemonThatCannotStartSaysWhy(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	exe := filepath.Join(dir, "daemon")
	script := "#!/bin/sh\nprintf 'starting\\nmanvi: \\033[31m/x is accessible to other users (mode 0755)\\n' >&2\nexit 1\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil { //nolint:gosec // a test script that has to be executable
		t.Fatal(err)
	}
	c := &daemonClient{socketPath: filepath.Join(dir, "serve.sock"), exe: exe}
	err := c.EnsureDaemon(t.Context())
	if err == nil || !strings.Contains(err.Error(), "/x is accessible to other users (mode 0755)") ||
		strings.ContainsAny(err.Error(), "\x1b\n") {
		t.Errorf("err = %q", err)
	}
	info, statErr := os.Stat(serveDaemonLogPath())
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("log mode = %v, want 0600", info.Mode().Perm())
	}
}
