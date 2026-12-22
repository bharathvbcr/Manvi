//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// spawnDetachedServeDaemon launches `manvi serve --listen <socketPath>` in its
// own session (Setsid: true) so it outlives the TUI terminal process.
func spawnDetachedServeDaemon(socketPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate manvi binary: %w", err)
	}
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create daemon socket dir %s: %w", dir, err)
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = devNull.Close() }()

	cmd := exec.Command(exe, "serve", "--listen", socketPath) //nolint:gosec // spawns the current manvi executable with validated local socket path
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start manvi serve daemon: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}
