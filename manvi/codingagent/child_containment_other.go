//go:build !linux

package codingagent

import "os/exec"

// parentDeathSupported is false on platforms without Linux PR_SET_PDEATHSIG.
const parentDeathSupported = false

func configureParentDeath(*exec.Cmd) {}
