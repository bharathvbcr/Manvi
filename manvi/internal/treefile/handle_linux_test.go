//go:build linux

package treefile

import (
	"os"
	"path/filepath"
	"testing"
)

// The handle's own entry, once unlinked, is never the name again, even after the
// same file is linked back under the same name: that is the fact openRegular
// leans on where both link counts can read one mid-unlink.
func TestAHandleWhoseEntryWasUnlinkedAndRelinkedIsNotStillNamed(t *testing.T) {
	anchor, outside := tree(t)
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("outside data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(anchor, "entry")
	if err := os.Link(secret, entry); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open("entry")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if still, err := handleStillNamed(root, f, "entry"); err != nil || !still {
		t.Fatalf("a handle on an untouched name = %v, %v; want still named", still, err)
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, entry); err != nil {
		t.Fatal(err)
	}
	if still, err := handleStillNamed(root, f, "entry"); err != nil || still {
		t.Fatalf("a handle whose entry was unlinked and relinked = %v, %v; want not still named", still, err)
	}
}

// A name that itself ends in " (deleted)" is still named while it is there.
func TestANameEndingInDeletedIsStillNamedWhileItIsThere(t *testing.T) {
	anchor, _ := tree(t)
	const name = "x (deleted)"
	if err := os.WriteFile(filepath.Join(anchor, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if data, err := ReadFile(root, name, ReadOptions{Limit: 8, SingleLink: true}); err != nil || string(data) != "x" {
		t.Fatalf("ReadFile(%q) = %q, %v", name, data, err)
	}
	if err := os.Remove(filepath.Join(anchor, name)); err != nil {
		t.Fatal(err)
	}
}
