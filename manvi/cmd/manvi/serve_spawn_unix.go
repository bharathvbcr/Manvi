//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// spawnDetachedServeDaemon launches `manvi serve --listen <socketPath>` in its
// own session (Setsid: true) so it outlives the TUI terminal process. exe is the
// binary to start, or "" for this one. Its stderr goes to logPath, emptied first,
// so a daemon that refuses to start leaves its reason behind.
func spawnDetachedServeDaemon(ctx context.Context, exe, socketPath, logPath string) error {
	if exe == "" {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locate manvi binary: %w", err)
		}
		exe = self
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

	cmd := exec.CommandContext(context.WithoutCancel(ctx), exe, "serve", "--listen", socketPath) //nolint:gosec // spawns the current manvi executable with validated local socket path
	cmd.Env = childenv.Inherit()
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	// Without a log the daemon still starts; only its reason for failing is lost.
	if log, err := openDaemonLog(logPath); err == nil {
		defer func() { _ = log.Close() }()
		cmd.Stderr = log
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start manvi serve daemon: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}

// openDaemonLog opens the daemon's log empty and private to this user. It never
// follows a link: the state directory is inside the repository by default.
func openDaemonLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600) //nolint:gosec // the daemon log in this project's own state directory
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
