package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// A developer build takes its components from a checkout somebody may be working
// in. Asked about that checkout, it runs only what the person named.
func TestComponentsForTheCheckoutTheyAreBuiltIn(t *testing.T) {
	root := hp.Repo(t)
	standIn := hp.NewStandIn(t, filepath.Join(root, "target", "debug"), "devmap")
	binary := filepath.Join(standIn.Dir, "devmap")
	hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
	t.Setenv("MANVI_MAP_BINARY", "")
	if got := mapClient(context.Background(), root).Binary; !strings.Contains(got, "manvi-no-program-devmap") {
		t.Errorf("found on PATH: %q", got)
	}
	t.Setenv("MANVI_MAP_BINARY", binary)
	if got := mapClient(context.Background(), root).Binary; got != binary {
		t.Errorf("named by the person: %q", got)
	}
}
