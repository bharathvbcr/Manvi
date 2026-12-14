package main

import (
	"io"
	"strings"
	"testing"
)

// TestServeRefusesRelativeMemguardSocketVariable pins that
// MANVI_MEMGUARD_SOCKET gets the same check as --memguard-socket: a relative
// path is refused before anything starts, naming the variable, instead of being
// dialled against whatever sits under the working directory.
func TestServeRefusesRelativeMemguardSocketVariable(t *testing.T) {
	t.Setenv("MANVI_MEMGUARD_SOCKET", "memguard.sock")
	err := serveCommand(io.Discard, nil, []string{"--posture", "not-a-posture"})
	if err == nil || !strings.Contains(err.Error(), "MANVI_MEMGUARD_SOCKET") {
		t.Fatalf("serve with a relative MANVI_MEMGUARD_SOCKET = %v, want an error naming the variable", err)
	}
}
