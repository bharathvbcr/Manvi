package sandbox

import (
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

// HostLauncher returns the fixed path to the host OS workspace sandbox launcher
// (/usr/bin/sandbox-exec on macOS), or an error if it is missing or not executable.
func HostLauncher() (string, error) {
	return seatbeltLookup()
}

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	return WrapWithSeatbelt(spec, argv, seatbeltLookup)
}
