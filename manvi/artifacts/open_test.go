package artifacts

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

func TestKernelNoFollowPreservesExistingTargetContents(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("preserve this existing content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	err := (&Store{}).writeContained(link, []byte("replacement"), 0600, false)
	if err == nil || !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("link write = %v; want treefile.ErrRefused", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != "preserve this existing content" {
		t.Fatalf("target modified: %q %v", raw, err)
	}
}

func TestUpdateAndWriteContainedReturnErrRefusedForSymlinksAndNonRegularFiles(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("seed.md", "seed", Metadata{}); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.md")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	dirEntry := filepath.Join(dir, "subdir")
	if err := os.Mkdir(dirEntry, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Update("link.md", "updated", nil); !errors.Is(err, treefile.ErrRefused) || strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(symlink) = %v; want treefile.ErrRefused, not not-found", err)
	}
	if _, err := store.Update("subdir", "updated", nil); !errors.Is(err, treefile.ErrRefused) || strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(non-regular dir) = %v; want treefile.ErrRefused, not not-found", err)
	}
	if _, err := store.Update("missing.md", "updated", nil); err == nil || errors.Is(err, treefile.ErrRefused) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Update(missing) = %v; want not-found without treefile.ErrRefused", err)
	}

	if err := store.writeContained(linkPath, []byte("x"), 0o600, true); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("writeContained(symlink, exclusive=true) = %v; want treefile.ErrRefused", err)
	}
	if err := store.writeContained(linkPath, []byte("x"), 0o600, false); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("writeContained(symlink, exclusive=false) = %v; want treefile.ErrRefused", err)
	}
	if err := store.writeContained(dirEntry, []byte("x"), 0o600, false); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("writeContained(dir, exclusive=false) = %v; want treefile.ErrRefused", err)
	}
}
func TestVerifiedRegularHandleTruncatesOldSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := (&Store{}).writeContained(path, []byte("long original content"), 0600, false); err != nil {
		t.Fatal(err)
	}
	if err := (&Store{}).writeContained(path, []byte("new"), 0600, false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "new" {
		t.Fatalf("regular update failed: %q %v", raw, err)
	}
}
