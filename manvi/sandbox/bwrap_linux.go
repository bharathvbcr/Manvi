package sandbox

import (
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

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	return WrapWithBwrap(spec, argv, bwrapLookup)
}

func wrapWorkspaceExec(spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	return WrapWithBwrapExec(spec, argv, bwrapLookup)
}
