package sandbox

import (
	"context"
	"fmt"
	"os"
)

// bwrapLookup checks the fixed Linux /usr/bin/bwrap binary. Replaced only in tests.
var bwrapLookup = func() (string, error) {
	info, err := os.Stat(BwrapPath)
	if err != nil {
		return "", fmt.Errorf("sandbox: %s is missing: %w", BwrapPath, err)
	}
	if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("sandbox: %s is not an executable file", BwrapPath)
	}
	return BwrapPath, nil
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

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	return WrapWithBwrap(spec, argv, bwrapLookup)
}

func wrapWorkspaceExec(spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	return WrapWithBwrapExec(spec, argv, bwrapLookup)
}
