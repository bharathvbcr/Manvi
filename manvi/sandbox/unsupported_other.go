//go:build !darwin && !linux

package sandbox

import (
	"fmt"
	"runtime"
)

// HostLauncher reports that this host OS has no Tier 1 workspace sandbox launcher.
func HostLauncher() (string, error) {
	return "", fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}

func wrapWorkspace(_ WorkspaceSpec, _ []string) ([]string, error) {
	return nil, fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}
