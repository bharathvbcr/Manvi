//go:build darwin || linux

package sandbox

import (
	"context"
	"testing"
)

// TestRunLauncherProbeDoesNotInheritEnvironment pins that the live launcher
// probe starts its child with a fixed environment: a variable set in this
// process must not reach it.
func TestRunLauncherProbeDoesNotInheritEnvironment(t *testing.T) {
	t.Setenv("MANVI_PROBE_LEAK_CANARY", "secret")
	err := runLauncherProbe(context.Background(), "/bin/sh", "-c", `test -z "${MANVI_PROBE_LEAK_CANARY}"`)
	if err != nil {
		t.Fatalf("probe child inherited the parent environment: %v", err)
	}
}
