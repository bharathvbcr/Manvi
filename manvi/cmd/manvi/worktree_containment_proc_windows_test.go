//go:build windows

package main

import "syscall"

// stillActive is STILL_ACTIVE, the exit code GetExitCodeProcess reports for a
// process that has not exited.
const stillActive = 259

// wtProcessAlive reports whether pid names a process that has not exited.
func wtProcessAlive(pid int) bool {
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid)) // #nosec G115 -- pid comes from a process the test started.
	if err != nil {
		return false
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// wtKillProcess force-kills pid so a failing test does not leak it.
func wtKillProcess(pid int) {
	h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid)) // #nosec G115 -- pid comes from a process the test started.
	if err != nil {
		return
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	_ = syscall.TerminateProcess(h, 1)
}
