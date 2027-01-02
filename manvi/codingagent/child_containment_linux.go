//go:build linux

package codingagent

import (
	"os/exec"
	"syscall"
)

// parentDeathSupported reports whether the kernel supports binding child
// lifetime to parent death via Pdeathsig.
const parentDeathSupported = true

// configureParentDeath binds cmd to receive SIGKILL when the OS thread that
// started it exits (e.g. when the supervisor shim dies from SIGKILL or OOM).
// Callers must run cmd.Start and cmd.Wait on the same runtime.LockOSThread
// goroutine so Go scheduler thread retirement never triggers Pdeathsig early.
func configureParentDeath(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}
