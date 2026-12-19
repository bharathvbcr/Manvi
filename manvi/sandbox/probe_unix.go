//go:build darwin || linux

package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// launcherProbeTimeout bounds a single live launcher probe when the caller's
// context carries no earlier deadline.
const launcherProbeTimeout = 10 * time.Second

// launcherProbeWaitDelay bounds how long cmd.Run waits for descendants holding
// stdio pipes open after cancellation.
const launcherProbeWaitDelay = 500 * time.Millisecond

// maxLauncherProbeOutput caps captured stdout/stderr from the live launcher
// probe so a misbehaving binary cannot cause unbounded memory growth.
const maxLauncherProbeOutput = 4096

// limitedBuffer is an io.Writer that retains at most max bytes and discards
// anything beyond that limit.
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

// runLauncherProbe executes a fixed absolute containment launcher with bounded
// timeout and bounded output capture, failing closed whenever the launcher
// cannot execute a minimal sandboxed command.
func runLauncherProbe(ctx context.Context, path string, args ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, launcherProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, path, args...) // #nosec G204 -- path is the fixed absolute launcher binary from bwrapLookup/seatbeltLookup
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// The probe runs a fixed launcher and a fixed command; it needs none of
	// this process's environment, least of all provider credentials. Include
	// NixOS's system profile bin dir so `true` resolves on non-FHS Linux hosts.
	cmd.Env = []string{"PATH=/usr/bin:/bin:/run/current-system/sw/bin"}
	cmd.WaitDelay = launcherProbeWaitDelay
	out := &limitedBuffer{max: maxLauncherProbeOutput}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		detail := strings.Join(strings.Fields(out.buf.String()), " ")
		if detail != "" {
			return fmt.Errorf("sandbox: %s live probe failed: %w: %s", path, err, detail)
		}
		return fmt.Errorf("sandbox: %s live probe failed: %w", path, err)
	}
	return nil
}
