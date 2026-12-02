//go:build windows

package treefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// denyAccess is the Windows stand-in for mode 000: mode bits do not stop a
// read there. It holds path open with no sharing at all until the test ends,
// so every other open that reads it (or, for a directory, lists it) should
// fail with ERROR_SHARING_VIOLATION. That is the Windows form of "this process
// may not open it right now", a fact about the host like EACCES, and
// treefile.heldByAnotherProcess reports it as one.
//
// A deny-all DACL was tried first (run 46734397329): the runner still opened
// the file, as an elevated token with the backup privilege enabled may. The
// hold that replaced it did not take either (run 46750019575): os.Open of the
// held file returned no error. Why is not known, so the premise is checked
// here and, where the host lets the open through, the test is skipped with
// what the host says about both handles rather than failed on a premise this
// host does not provide. Any other failure of the open is still fatal.
// TestASharingOrLockViolationIsTheHostsNotARefusal covers the classification
// itself on every Windows host.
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
	f, err := os.Open(path) // #nosec G304 -- a path under this test's own t.TempDir
	if err != nil {
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Fatalf("premise: opening %s failed with %v, not the sharing violation the hold provokes", path, err)
		}
		return
	}
	defer func() { _ = f.Close() }()
	t.Skipf("premise unmet on this host: %s still opens while held with no sharing; %s", path, holdDiagnostics(p, h, windows.Handle(f.Fd())))
}

// holdDiagnostics says what the host reports about a hold that did not
// exclude a second open: whether a raw CreateFile with os.Open's own access
// and sharing is refused, whether the hold and the second handle are the same
// file (volume serial and file index), each handle's final path, the volume's
// file system, and whether this process is elevated.
func holdDiagnostics(p *uint16, hold, second windows.Handle) string {
	raw := "raw open: succeeded"
	if h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0); err != nil {
		raw = fmt.Sprintf("raw open: %v", err)
	} else {
		_ = windows.CloseHandle(h)
	}
	var fsName [windows.MAX_PATH + 1]uint16
	var fsys string
	if err := windows.GetVolumeInformationByHandle(hold, nil, 0, nil, nil, nil, &fsName[0], uint32(len(fsName))); err != nil {
		fsys = fmt.Sprintf("file system: %v", err)
	} else {
		fsys = "file system: " + windows.UTF16ToString(fsName[:])
	}
	return fmt.Sprintf("%s; hold %s; second %s; %s; elevated: %v",
		raw, handleIdentity(hold), handleIdentity(second), fsys, windows.GetCurrentProcessToken().IsElevated())
}

// handleIdentity names the file a handle is open on: its final path, volume
// serial, file index and link count.
func handleIdentity(h windows.Handle) string {
	var path [windows.MAX_LONG_PATH]uint16
	final := "?"
	if n, err := windows.GetFinalPathNameByHandle(h, &path[0], uint32(len(path)), 0); err == nil && int(n) < len(path) {
		final = windows.UTF16ToString(path[:n])
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Sprintf("%s (identity: %v)", final, err)
	}
	return fmt.Sprintf("%s (volume %08x, index %08x%08x, links %d)",
		final, info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, info.NumberOfLinks)
}

// A sharing or lock violation is another process holding the entry, a fact
// about the host at that moment: openFailure must keep its cause and must not
// call it a refusal of the entry. This is the classification the W24
// permission test reaches end to end where the host honours a hold.
func TestASharingOrLockViolationIsTheHostsNotARefusal(t *testing.T) {
	for _, errno := range []syscall.Errno{windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION} {
		cause := &fs.PathError{Op: "open", Path: "f", Err: errno}
		err := openFailure("f", cause)
		if errors.Is(err, ErrRefused) {
			t.Errorf("errno %d was classed as a refusal: %v", errno, err)
		}
		if !errors.Is(err, cause) {
			t.Errorf("errno %d lost its cause: %v", errno, err)
		}
	}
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
