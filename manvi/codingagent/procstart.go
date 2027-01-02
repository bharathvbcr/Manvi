package codingagent

import (
	"errors"
	"strconv"
)

// ErrNoProcess is ProcessStart's answer for a pid that names no process. It is
// the only answer that proves a process is gone: every other error leaves its
// state unknown.
var ErrNoProcess = errors.New("no such process")

// ErrProcessStartUnsupported is ProcessStart's answer on a platform that has no
// way of reading when another process started. A caller must treat it as "cannot
// tell", never as "gone".
var ErrProcessStartUnsupported = errors.New("reading a process's start time is not supported on this platform")

// ProcessZombie says whether pid is a process that has exited and not been
// reaped by its parent. The kernel still lists it, so ProcessStart answers for it
// with the start time it had, but it runs nothing and will never settle anything.
// It returns ErrNoProcess when no process has the pid and
// ErrProcessStartUnsupported where the platform cannot answer.
func ProcessZombie(pid int) (bool, error) {
	if pid <= 0 {
		return false, ErrNoProcess
	}
	return processZombie(pid)
}

// ProcessStart is when pid started, in a unit that is only comparable with
// another ProcessStart of the same pid on the same boot: clock ticks since boot
// on Linux, microseconds since the epoch on macOS. A pid is handed out again
// once its process is gone, so a pid alone cannot say whether the process that
// was recorded is the one running now; a pid with the start time it was
// recorded with can. It returns ErrNoProcess when no process has the pid and
// ErrProcessStartUnsupported where the platform cannot answer.
func ProcessStart(pid int) (int64, error) {
	if pid <= 0 {
		// Never a process: pid 0 and negative pids address groups elsewhere.
		return 0, ErrNoProcess
	}
	return processStart(pid)
}

// GroupAlive reports whether the process group led by pid still has a member.
// It fails closed on platforms that support process group probing: only ESRCH
// proves the group empty, and a group this process may not signal is alive. It
// is false on platforms without process groups, where there is none to have a
// member.
func GroupAlive(pid int) bool {
	switch groupAlive(pid) {
	case groupProbeGone, groupProbeUnsupported:
		return false
	default:
		return true
	}
}

// CheckProcessAlive verifies whether the process identified by pid and its
// recorded OS creation stamp expectedStart (or its process group when the
// leader matches) is still alive.
//
// It returns (false, nil) only when the process is confirmed gone (no such
// process and no live group member, or PID reused by a process with a different
// start time, or zombie leader with an empty group). On platforms without
// ProcessStart support or on unexpected inspection errors, it fails closed by
// returning (true, err).
func CheckProcessAlive(pid int, expectedStart string) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	actualStart, err := ProcessStart(pid)
	if err != nil {
		if errors.Is(err, ErrNoProcess) {
			if GroupAlive(pid) {
				return true, nil
			}
			return false, nil
		}
		// ErrProcessStartUnsupported or permission/transient error: fail closed.
		return true, err
	}
	if expectedStart != "" {
		if strconv.FormatInt(actualStart, 10) != expectedStart {
			// A different process has reused this PID.
			return false, nil
		}
	}
	zombie, zerr := ProcessZombie(pid)
	if zerr != nil {
		if errors.Is(zerr, ErrNoProcess) {
			if GroupAlive(pid) {
				return true, nil
			}
			return false, nil
		}
		return true, zerr
	}
	if zombie {
		// Leader is a zombie; only alive if other members remain in its group.
		return GroupAlive(pid), nil
	}
	return true, nil
}
