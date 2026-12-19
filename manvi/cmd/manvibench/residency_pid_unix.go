//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// pidAlive reports whether a process with this pid exists. Signal 0 checks
// without delivering anything; EPERM means the process exists but belongs to
// someone else, which is alive, not gone. Only ESRCH is gone.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
