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

// ProbeHostContainment reports that local OS containment is unsupported on this OS.
func ProbeHostContainment(ctx context.Context) HostContainmentProbe {
	return HostContainmentProbe{
		Backend:    ContainmentBackendUnavailable,
		PrimaryErr: ProbeLauncher(ctx),
	}
}

// ProbeAllowlistTransport reports that local OS allowlist transport is
// unsupported on this OS.
func ProbeAllowlistTransport(_ context.Context) error {
	return fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}

// ProbeLauncherForEgress reports that local OS containment is unsupported on
// this OS.
func ProbeLauncherForEgress(ctx context.Context, _ EgressMode) error {
	return ProbeHostContainment(ctx).Err()
}

func wrapWorkspace(_ context.Context, _ WorkspaceSpec, _ []string) ([]string, error) {
	return nil, fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}

func wrapWorkspaceExec(_ context.Context, _ WorkspaceSpec, _ []string) (*WrappedCommand, error) {
	return nil, fmt.Errorf("%w (%s); use Tier 2 container isolation instead", ErrUnsupportedOS, runtime.GOOS)
}
