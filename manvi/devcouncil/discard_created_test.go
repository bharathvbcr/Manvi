package devcouncil

import (
	"errors"
	"os"
	"testing"
)

// When the partial file cannot be looked up, whether it is still there is not
// known, and a write that may have left one behind must not report otherwise.
func TestDiscardCreatedReportsAFileItCouldNotInspect(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chain := &verifiedChain{dirs: []*os.Root{root}, op: "write", rel: "a.txt"}
	pinned := &pinnedTarget{rel: "a.txt"}

	if err := pinned.discardCreated(chain, "a.txt", componentIdentity{}); err != nil {
		t.Errorf("a file that is already gone was reported: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	err = pinned.discardCreated(chain, "a.txt", componentIdentity{})
	if changed, ok := errors.AsType[*maybeChangedError](err); !ok {
		t.Errorf("discardCreated = %v (%T), want a *maybeChangedError", err, changed)
	}
}
