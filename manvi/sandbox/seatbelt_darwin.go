package sandbox

import (
	"context"
	"fmt"
	"os"
)

// seatbeltLookup checks the fixed macOS /usr/bin/sandbox-exec binary. Replaced
// only in tests.
var seatbeltLookup = func() (string, error) {
	info, err := os.Stat(SandboxExecPath)
	if err != nil {
		return "", fmt.Errorf("sandbox: %s is missing: %w", SandboxExecPath, err)
	}
	if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("sandbox: %s is not an executable file", SandboxExecPath)
	}
	return SandboxExecPath, nil
}

// ProbeLauncher checks /usr/bin/sandbox-exec metadata and runs a bounded live
// probe confirming that Seatbelt execution works on this host.
func ProbeLauncher(ctx context.Context) error {
	path, err := seatbeltLookup()
	if err != nil {
		return err
	}
	return runLauncherProbe(ctx, path, "-p", "(version 1)(allow default)", "true")
}

// ProbeAllowlistTransport reports readiness for allowlist egress transport.
// macOS Seatbelt enforces localhost proxy port allowlists natively without an
// external network-namespace helper binary.
func ProbeAllowlistTransport(_ context.Context) error {
	return nil
}

// ProbeLauncherForEgress verifies that the host containment launcher is ready
// for mode.
func ProbeLauncherForEgress(ctx context.Context, _ EgressMode) error {
	return ProbeLauncher(ctx)
}

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	return WrapWithSeatbelt(spec, argv, seatbeltLookup)
}

func wrapWorkspaceExec(spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	wrapped, err := WrapWithSeatbelt(spec, argv, seatbeltLookup)
	if err != nil {
		return nil, err
	}
	return &WrappedCommand{Argv: wrapped}, nil
}
