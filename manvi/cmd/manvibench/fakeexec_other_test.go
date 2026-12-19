//go:build !windows

package main

import "os"

// installShFake writes the script itself, executable.
func installShFake(path, script string) (string, error) {
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil { //nolint:gosec // G306: a fake harness binary must be executable
		return "", err
	}
	return path, nil
}

// runShFakeIfAsked never runs here: a Unix fake is the script itself.
func runShFakeIfAsked() (int, bool) { return 0, false }
