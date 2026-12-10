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

// HostLauncher returns the fixed path to the host OS workspace sandbox launcher
// (/usr/bin/bwrap on Linux), or an error if it is missing or not executable.
func HostLauncher() (string, error) {
	return bwrapLookup()
}

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	return WrapWithBwrap(spec, argv, bwrapLookup)
}
