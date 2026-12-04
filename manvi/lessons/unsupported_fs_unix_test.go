//go:build unix

package lessons

import (
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// On a real store whose file system treefile refuses (stubbed at treefile's own
// question, so Get, Create and the publish all run), a save is refused at the
// write with the typed reason, and stores nothing a later save would trip on:
// the second save is refused the same way, not as a damaged entry.
func TestSaveOnARealRefusedStoreStoresNothing(t *testing.T) {
	store := mustStore(t)
	restore := treefile.StubFileSystemForTest("nfs")
	defer restore()
	for i, session := range []string{"sess-1", "sess-2"} {
		_, _, err := Save(store, "gitpulse", session, parsed(t))
		var typed *artifacts.UnsupportedFileSystemError
		if !errors.As(err, &typed) || !typed.OnWrite || strings.Contains(err.Error(), "kept changing") {
			t.Fatalf("save %d = %v; want the typed refusal of the write", i+1, err)
		}
	}
	restore()
	if arts, err := store.List(); err != nil || len(arts) != 0 {
		t.Fatalf("List after refused saves = %v, %v; want an empty store", arts, err)
	}
}
