//go:build windows

package treefile

import (
	"errors"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// denyAccess is the Windows stand-in for mode 000: mode bits do not stop a
// read there. It holds path open with no sharing at all until the test ends,
// so every other open that reads it (or, for a directory, lists it) fails with
// ERROR_SHARING_VIOLATION. That is the Windows form of "this process may not
// open it right now", a fact about the host like EACCES, and
// treefile.heldByAnotherProcess reports it as one.
//
// A deny-all DACL was tried first (run 46734397329): the runner still opened
// the file, as an elevated token with the backup privilege enabled may. A
// sharing mode is not an access check, so no privilege passes it.
func denyAccess(t *testing.T, path string) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatalf("holding %s open without sharing: %v", path, err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
}

// isAccessDenial is the error denyAccess provokes: a sharing violation.
func isAccessDenial(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// forbidRemoval holds entry open without FILE_SHARE_DELETE until the test
// ends, so removing it fails with a sharing violation. Taking write
// permission off dir, the unix way, does not stop a removal on Windows, and
// os.Root's removal ignores the read-only attribute.
func forbidRemoval(t *testing.T, _, entry string) {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(entry)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil,
		syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("holding %s open: %v", entry, err)
	}
	t.Cleanup(func() { _ = syscall.CloseHandle(h) })
}
