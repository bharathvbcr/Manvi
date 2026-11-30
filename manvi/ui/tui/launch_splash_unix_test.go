//go:build unix

package tui

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/ptytest"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
)

type splashTestHost struct {
	stubHost
	runner *Runner
}

func (h *splashTestHost) NewSession(ctx context.Context) (string, string, error) {
	id, title, err := h.stubHost.NewSession(ctx)
	if err != nil {
		return "", "", err
	}
	if h.runner != nil {
		h.runner.Sink(id).Emit(ui.Event{
			Kind:    ui.KindSessionStart,
			At:      time.Now().UTC(),
			Posture: "strict",
			Model:   "splash-test-model",
		})
	}
	return id, title, nil
}

func TestRunnerWaitsForFoldMUnfoldBeforeRevealingFirstSession(t *testing.T) {
	for _, k := range []string{"NO_COLOR", "MANVI_FX", "MANVI_TUI_THEME"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("LC_ALL", "en_US.UTF-8")

	master, slave := ptytest.Open(t)
	ptytest.SetWinsize(t, slave, 100, 30)

	host := &splashTestHost{}
	r, err := New(Config{
		Host:         host,
		In:           slave,
		Out:          slave,
		Title:        "manvi",
		FirstSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	host.runner = r

	var (
		mu         sync.Mutex
		buf        bytes.Buffer
		modelAt    time.Time
		modelSeen  = make(chan struct{})
		closeModel sync.Once
	)
	go func() {
		chunk := make([]byte, 8192)
		for {
			n, readErr := master.Read(chunk)
			if n > 0 {
				mu.Lock()
				buf.Write(chunk[:n])
				if bytes.Contains(buf.Bytes(), []byte("splash-test-model")) {
					closeModel.Do(func() {
						modelAt = time.Now()
						close(modelSeen)
					})
				}
				mu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	runDone := make(chan error, 1)
	go func() {
		runDone <- r.Run(ctx)
	}()

	select {
	case <-modelSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the first session model to appear")
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not stop after cancellation")
	}

	elapsed := modelAt.Sub(start)
	minWait := time.Duration(logo.UnfoldTicks)*tickRate - 150*time.Millisecond
	if elapsed < minWait {
		t.Fatalf("first session appeared after %s, want >= %s so the Fold M unfold completes", elapsed, minWait)
	}

	mu.Lock()
	raw := buf.String()
	mu.Unlock()
	beforeModel, _, _ := strings.Cut(raw, "splash-test-model")
	for _, want := range []string{"▟██▛", "▜██▙"} {
		if !strings.Contains(beforeModel, want) {
			t.Fatalf("PTY output before session reveal did not render completed Fold M segment %q", want)
		}
	}
}
