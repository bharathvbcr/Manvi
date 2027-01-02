//go:build linux || darwin

package serve

import (
	"os/exec"
	"syscall"
)

const shimUnixSupported = true

// configureShimDetachedGroup places the supervisor shim in its own process
// group without Pdeathsig so a SIGKILL or SIGTERM of `manvi serve` does not
// terminate the shim or its managed provider child.
func configureShimDetachedGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}
