//go:build unix

package tui

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/ptytest"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

func TestRunnerSyncTermSizeOnResume(t *testing.T) {
	master, slave := ptytest.Open(t)
	defer master.Close()
	ptytest.SetWinsize(t, slave, 100, 30)
	_ = readPTY(master)

	r, err := New(Config{Host: &stubHost{}, In: slave, Out: slave, Title: "manvi"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.term.Start(term.Options{AltScreen: true}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.term.Stop() }()

	w, h := r.term.Size()
	r.painter = render.NewPainter(w, h, r.term.Profile())
	r.app.Dispatch(ActionResize{W: w, H: h})
	_ = r.app.AddSession("S1", "session one")

	if r.app.width != 100 || r.app.height != 30 {
		t.Fatalf("initial app size = %dx%d, want 100x30", r.app.width, r.app.height)
	}

	// Simulate terminal resize while suspended, then sync on resume.
	ptytest.SetWinsize(t, slave, 64, 16)
	r.syncTermSize(context.Background(), true)

	if r.app.width != 64 || r.app.height != 16 {
		t.Fatalf("after syncTermSize: app size = %dx%d, want 64x16", r.app.width, r.app.height)
	}
	if buf := r.painter.Buffer(); buf.W != 64 || buf.H != 16 {
		t.Fatalf("after syncTermSize: painter buffer = %dx%d, want 64x16", buf.W, buf.H)
	}
}

func TestRunnerResumedBranchSyncsSizeAfterSuspend(t *testing.T) {
	master, slave := ptytest.Open(t)
	defer master.Close()
	ptytest.SetWinsize(t, slave, 100, 30)
	written := readPTY(master)

	r, err := New(Config{Host: &stubHost{}, In: slave, Out: slave, Title: "manvi"})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- r.Run(ctx)
	}()

	// Wait for the initial frame to be written to the PTY so we know Runner.Run
	// has started and entered its select loop (synchronized via the PTY pipe).
	select {
	case <-written:
	case err := <-runDone:
		t.Fatalf("Runner.Run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial frame")
	}

	// Drain any remaining initial frame bytes.
	drain := func() {
		for {
			select {
			case <-written:
			case <-time.After(30 * time.Millisecond):
				return
			}
		}
	}
	drain()

	// Resize the PTY and run a real SIGTSTP/SIGCONT Suspend() round trip so
	// r.term.Resumed() fires inside the live Runner.Run select loop.
	ptytest.SetWinsize(t, slave, 58, 14)
	resume := exec.CommandContext(ctx, "/bin/sh", "-c", fmt.Sprintf("sleep 0.2; kill -CONT %d", syscall.Getpid())) // #nosec G204 -- pid is this test process
	if err := resume.Start(); err != nil {
		t.Fatalf("starting resume helper: %v", err)
	}
	if err := r.term.Suspend(); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if err := resume.Wait(); err != nil {
		t.Fatalf("resume helper failed: %v", err)
	}

	// Wait for the repainted frame after Resumed() before stopping the loop.
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resumed frame repaint")
	}
	drain()

	cancel()
	<-runDone

	if r.app.width != 58 || r.app.height != 14 {
		t.Fatalf("after Resumed(): app size = %dx%d, want 58x14", r.app.width, r.app.height)
	}
	if buf := r.painter.Buffer(); buf.W != 58 || buf.H != 14 {
		t.Fatalf("after Resumed(): painter buffer = %dx%d, want 58x14", buf.W, buf.H)
	}
}
