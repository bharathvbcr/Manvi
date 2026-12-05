//go:build unix

package artifacts

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// A real Create on a file system treefile refuses (stubbed at treefile's own
// file-system question, so the whole write path runs) publishes no entry, no
// content, no record and no stage. What may remain is what the docs say: the
// directories the write made and their directory-lock files, which hold no
// entry and which List does not show.
func TestARealRefusedCreateLeavesNoEntry(t *testing.T) {
	s := storeWith(t)
	restore := treefile.StubFileSystemForTest(t, "nfs")
	for _, name := range []string{"a.md", "sub/b.md"} {
		_, err := s.Create(name, "content", Metadata{Summary: name})
		var typed *UnsupportedFileSystemError
		if !errors.As(err, &typed) || !typed.OnWrite || typed.FileSystem != "nfs" {
			t.Fatalf("Create(%s) = %v; want the typed refusal of the write", name, err)
		}
	}
	restore()
	// The store directory was made on the way, so the walk below has something
	// to walk: a walk of a missing directory would find no file and pass.
	if info, err := os.Stat(s.dir); err != nil || !info.IsDir() {
		t.Fatalf("the store directory %s: %v; the walk below would prove nothing", s.dir, err)
	}
	var files []string
	err := filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if d.Name() == dirLockName {
			return nil // a directory-lock file, documented to remain
		}
		rel, _ := filepath.Rel(s.dir, path)
		files = append(files, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("a refused Create left %q behind; want no entry, content, record or stage", strings.Join(files, ", "))
	}
	arts, err := s.List()
	if err != nil || len(arts) != 0 {
		t.Fatalf("List after refused Creates = %v, %v; want an empty store", arts, err)
	}
	if _, err := s.Get("a.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after a refused Create = %v; want not found", err)
	}
}
