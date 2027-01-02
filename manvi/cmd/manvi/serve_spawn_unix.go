//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// spawnDetachedServeDaemon launches `manvi serve` with daemonServeArgs in its
// own session (Setsid: true) so the terminal closing does not reach it, and
// notes its pid so the exit sweep does not either: it outlives the TUI. exe is the
// binary to start, or "" for this one. Its stderr is appended to logPath so a
// daemon that refuses to start leaves its reason behind without truncating a
// live daemon's diagnostics.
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

	cmd := exec.CommandContext(context.WithoutCancel(ctx), exe, daemonServeArgs(socketPath)...) //nolint:gosec // spawns the current manvi executable with validated local socket path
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
	serveDaemons.add(cmd.Process.Pid)
	_ = cmd.Process.Release()
	return nil
}

// startedServeDaemon reports whether pid is a daemon this process started.
func startedServeDaemon(pid int) bool { return serveDaemons.has(pid) }

// serveDaemons are the daemons this process started. They are its children, and
// the only ones the exit sweep must leave: see endLeftoverChildren.
var serveDaemons daemonPids

// daemonPids is a set of pids of children nobody waits for. That is what makes a
// bare pid enough to know one by: a child that exits unwaited stays a zombie and
// keeps its pid for as long as this process lives, so the kernel cannot give the
// number to anything else. Whoever adds a Wait for one must remove it here first.
type daemonPids struct {
	mu   sync.Mutex
	pids map[int]bool
}

func (d *daemonPids) add(pid int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pids == nil {
		d.pids = map[int]bool{}
	}
	d.pids[pid] = true
}

func (d *daemonPids) has(pid int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pids[pid]
}

// openDaemonLog opens the daemon's log in append-only mode, private to this
// user. It never follows a link: the state directory is inside the repository
// by default.
func openDaemonLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600) //nolint:gosec // the daemon log in this project's own state directory
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
