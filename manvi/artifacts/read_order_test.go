package artifacts

import (
	"errors"
	"os"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// A read that another writer's Update lands in the middle of must not pair the
// old content with the new revision: a compare-and-swap on that revision would
// succeed and drop the other writer's content without an error.
func TestAReadCrossedByAnUpdateNeverPairsOldContentWithTheNewRevision(t *testing.T) {
	dir := t.TempDir()
	reader, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Create("doc", "one", Metadata{}); err != nil {
		t.Fatal(err)
	}
	saved := readTree
	t.Cleanup(func() { readTree = saved })

	// The update lands after the read of the first file and before the second.
	reads := 0
	readTree = func(root *os.Root, rel string, o treefile.ReadOptions) ([]byte, error) {
		data, err := saved(root, rel, o)
		if reads++; reads == 1 {
			hook := readTree
			readTree = saved
			if _, updateErr := writer.Update("doc", "two", nil); updateErr != nil {
				t.Errorf("the crossing update: %v", updateErr)
			}
			readTree = hook
		}
		return data, err
	}
	got, err := reader.Get("doc")
	readTree = saved
	if err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("Get made %d reads, not the content and the record: the update did not land between them", reads)
	}
	if got.Content == "one" && got.Revision == 2 {
		t.Errorf("Get paired the content of revision 1 with revision 2")
	}

	_, err = reader.UpdateIfRevision("doc", got.Content+" and three", nil, got.Revision)
	if err != nil && !errors.Is(err, ErrRevisionConflict) {
		t.Fatal(err)
	}
	final, err := reader.Get("doc")
	if err != nil {
		t.Fatal(err)
	}
	if final.Content != "two" && final.Content != "two and three" {
		t.Errorf("the crossing update was lost: the store holds %q at revision %d", final.Content, final.Revision)
	}
}
