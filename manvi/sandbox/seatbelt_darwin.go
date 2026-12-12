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
