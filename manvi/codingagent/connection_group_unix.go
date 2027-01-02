//go:build unix

package codingagent

import (
	"errors"
	"syscall"
)

// groupAlive probes whether the process group led by pid still has a member.
// kill(-pid, 0) delivers no signal and answers ESRCH (groupProbeGone), EPERM
// (groupProbePermDenied: the group exists with a member this process may not
// signal, which counts as live and marks any /proc snapshot incomplete), or
// success (groupProbePresent, which also covers a zombie awaiting its parent).
// Only ESRCH is "gone": any other errno fails closed as groupProbePresent.
//
// The group is the one startConnection created with Setpgid, so it is addressed
// by the agent's pid and the number cannot be handed to another group while any
// member exists. A descendant that called setsid or setpgid has left the group
// and is not seen here; nothing about the group can find it, and close() does
// not try to. Its children that stayed in the group are seen, and a zombie
// among them keeps the answer live until its parent reaps it or exits, which
// kill(2) cannot tell from a running member.
func groupAlive(pid int) groupProbe {
	if pid <= 0 {
		return groupProbeGone
	}
	return classifyGroupKill(syscall.Kill(-pid, 0))
}

func classifyGroupKill(err error) groupProbe {
	switch {
	case errors.Is(err, syscall.ESRCH):
		return groupProbeGone
	case errors.Is(err, syscall.EPERM):
		return groupProbePermDenied
	default:
		return groupProbePresent
	}
}
