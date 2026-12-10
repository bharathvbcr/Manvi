//go:build unix

package main

import "syscall"

// wtProcessAlive reports whether pid still names a process that signal 0
// reaches.
func wtProcessAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// wtKillProcess force-kills pid so a failing test does not leak it.
func wtKillProcess(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
