//go:build !windows

package treefile

import (
	"errors"
	"io/fs"
	"os"
	"testing"
)

// denyAccess takes every mode bit off path, so opening it fails with EACCES,
// and puts the mode back when the test ends.
func denyAccess(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, info.Mode().Perm()) }) // #nosec G302 -- a path under this test's own t.TempDir
}

// isAccessDenial is the error denyAccess provokes: EACCES.
func isAccessDenial(err error) bool { return errors.Is(err, fs.ErrPermission) }

// forbidRemoval makes dir unwritable, so no entry in it can be removed
// (EACCES), and makes it writable again when the test ends.
func forbidRemoval(t *testing.T, dir, _ string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) }) // #nosec G302 -- a path under this test's own t.TempDir
}
