//go:build !darwin && !linux

package sandbox

import (
	"context"
	"fmt"
	"runtime"
)

// ProbeLauncher reports that local OS containment is unsupported on this OS.
func ProbeLauncher(_ context.Context) error {
	return fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}

// ProbeAllowlistTransport reports that local OS allowlist transport is
// unsupported on this OS.
func ProbeAllowlistTransport(_ context.Context) error {
	return fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}

// ProbeLauncherForEgress reports that local OS containment is unsupported on
// this OS.
func ProbeLauncherForEgress(ctx context.Context, _ EgressMode) error {
	return ProbeLauncher(ctx)
}

func wrapWorkspace(_ WorkspaceSpec, _ []string) ([]string, error) {
	return nil, fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}

func wrapWorkspaceExec(_ WorkspaceSpec, _ []string) (*WrappedCommand, error) {
	return nil, fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}
