package sandbox

import (
	"context"
)

// bwrapLookup resolves the Linux bwrap binary from an explicit operator
// override or TrustedLinuxSandboxDirs (never ambient PATH). Replaced only in tests.
var bwrapLookup = func() (string, error) {
	return ResolveTrustedSandboxBinary("bwrap", configuredBwrapPath(), TrustedLinuxSandboxDirs)
}

// ProbeLauncher checks /usr/bin/bwrap metadata and runs a bounded live probe
// confirming that unprivileged user namespaces and bwrap execution work on
// this host.
func ProbeLauncher(ctx context.Context) error {
	path, err := bwrapLookup()
	if err != nil {
		return err
	}
	return runLauncherProbe(ctx, path, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true")
}

// ProbeAllowlistTransport checks /usr/bin/pasta metadata and runs a bounded
// live probe confirming that unprivileged network-namespace proxy forwarding
// works on this host.
func ProbeAllowlistTransport(ctx context.Context) error {
	path, err := pastaLookup()
	if err != nil {
		return err
	}
	probeArgs := append(buildPastaArgs(0), "--", "true")
	return runLauncherProbe(ctx, path, probeArgs...)
}

// ProbeLauncherForEgress verifies that the host containment launcher is ready
// for mode, additionally probing /usr/bin/pasta when mode is EgressAllowlist.
func ProbeLauncherForEgress(ctx context.Context, mode EgressMode) error {
	if err := ProbeLauncher(ctx); err != nil {
		return err
	}
	if mode == EgressAllowlist {
		return ProbeAllowlistTransport(ctx)
	}
	return nil
}

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	return WrapWithBwrap(spec, argv, bwrapLookup)
}

func wrapWorkspaceExec(spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	return WrapWithBwrapExec(spec, argv, bwrapLookup)
}
