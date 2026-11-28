//go:build !darwin && !linux

package sandbox

import (
	"fmt"
	"runtime"
)

func wrapWorkspace(_ WorkspaceSpec, _ []string) ([]string, error) {
	return nil, fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}
