//go:build windows

package main

import (
	"errors"

	"golang.org/x/sys/windows"
)

// stillActive is STILL_ACTIVE, the exit code GetExitCodeProcess reports for a
// process that has not exited.
const stillActive = 259

// pidAlive reports whether a process with this pid exists. Windows has no
// signal 0 (os.Process.Signal refuses it), so the process is opened for a
// query and asked for its exit code. A process this user may not open exists;
// only one that is not found, or has exited, is gone.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)) //nolint:gosec // G115: pid is positive and a Windows pid is a DWORD
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true
	}
	return code == stillActive
}
