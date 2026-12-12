//go:build linux

package treefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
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

// Removing the parent directory before handleStillNamed opens it fails
// confirmation without matching fs.ErrNotExist, so callers do not mistake it
// for an absent file or sidecar.
func TestHandleStillNamedRemovedParentDoesNotMatchErrNotExist(t *testing.T) {
	anchor, _ := tree(t)
	sub := filepath.Join(anchor, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "entry"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	f, err := root.Open("sub/entry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}

	still, err := handleStillNamed(root, f, "sub/entry")
	if still || err == nil {
		t.Fatalf("handleStillNamed with removed parent = %v, %v; want false, error", still, err)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("handleStillNamed with removed parent matched fs.ErrNotExist: %v", err)
	}
	if errors.Is(err, ErrCannotConfirmSingleLink) {
		t.Fatalf("handleStillNamed with removed parent matched ErrCannotConfirmSingleLink: %v", err)
	}
}

// A missing /proc/self/fd entry reports ErrCannotConfirmSingleLink without
// matching fs.ErrNotExist, while a non-ENOENT error like EIO keeps its cause.
func TestHandleStillNamedReadFDLinkErrors(t *testing.T) {
	anchor, _ := tree(t)
	if err := os.WriteFile(filepath.Join(anchor, "entry"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(anchor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	f, err := root.Open("entry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	t.Run("missing procfs", func(t *testing.T) {
		saved := readFDLink
		t.Cleanup(func() { readFDLink = saved })
		readFDLink = func(name string) (string, error) {
			return "", &os.PathError{Op: "readlink", Path: name, Err: syscall.ENOENT}
		}

		still, err := handleStillNamed(root, f, "entry")
		if still || err == nil {
			t.Fatalf("handleStillNamed with ENOENT = %v, %v; want false, error", still, err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("handleStillNamed with ENOENT matched fs.ErrNotExist: %v", err)
		}
		if !errors.Is(err, ErrCannotConfirmSingleLink) {
			t.Fatalf("handleStillNamed with ENOENT = %v; want ErrCannotConfirmSingleLink", err)
		}

		data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true})
		if data != nil || err == nil {
			t.Fatalf("ReadFile with ENOENT from readFDLink = %q, %v; want nil, error", data, err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadFile with ENOENT from readFDLink matched fs.ErrNotExist: %v", err)
		}
		if !errors.Is(err, ErrCannotConfirmSingleLink) {
			t.Fatalf("ReadFile with ENOENT from readFDLink = %v; want ErrCannotConfirmSingleLink", err)
		}
	})

	t.Run("non-ENOENT error", func(t *testing.T) {
		saved := readFDLink
		t.Cleanup(func() { readFDLink = saved })
		readFDLink = func(name string) (string, error) {
			return "", &os.PathError{Op: "readlink", Path: name, Err: syscall.EIO}
		}

		still, err := handleStillNamed(root, f, "entry")
		if still || err == nil {
			t.Fatalf("handleStillNamed with EIO = %v, %v; want false, error", still, err)
		}
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("handleStillNamed with EIO = %v; want syscall.EIO", err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("handleStillNamed with EIO matched fs.ErrNotExist: %v", err)
		}
		if errors.Is(err, ErrCannotConfirmSingleLink) {
			t.Fatalf("handleStillNamed with EIO matched ErrCannotConfirmSingleLink: %v", err)
		}
	})
}
