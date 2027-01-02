//go:build !linux && !darwin

package serve

import "os/exec"

const shimUnixSupported = false

func configureShimDetachedGroup(*exec.Cmd) {}
