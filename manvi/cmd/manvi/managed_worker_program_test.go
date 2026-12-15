package main

import (
	"errors"
	"path/filepath"
	"testing"
)

// The managed native session's worker is the running binary, resolved from the
// executable and never from PATH; when the executable cannot be named the
// answer is empty so StartManvi fails closed.
func TestManagedWorkerProgramIsTheRunningExecutableOrNothing(t *testing.T) {
	prev := toolExecutable
	t.Cleanup(func() { toolExecutable = prev })

	abs := filepath.Join(t.TempDir(), "bin", "manvi")
	toolExecutable = func() (string, error) { return abs + string(filepath.Separator), nil }
	if got := managedWorkerProgram(); got != abs {
		t.Fatalf("managedWorkerProgram() = %q, want %q", got, abs)
	}

	toolExecutable = func() (string, error) { return "", errors.New("no executable path") }
	if got := managedWorkerProgram(); got != "" {
		t.Fatalf("managedWorkerProgram() with an unnameable executable = %q, want empty", got)
	}

	toolExecutable = func() (string, error) { return "manvi", nil }
	if got := managedWorkerProgram(); got != "" {
		t.Fatalf("managedWorkerProgram() with a relative executable = %q, want empty", got)
	}
}
