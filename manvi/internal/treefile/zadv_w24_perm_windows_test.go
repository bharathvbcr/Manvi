//go:build windows

package treefile

import (
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// fileAllAccess is FILE_ALL_ACCESS. An ACE is matched against specific
// rights, so the generic GENERIC_ALL would deny nothing here.
const fileAllAccess = 0x1F01FF

// denyAccess is the Windows form of mode 000. Mode bits do not stop a read
// there, so it puts an entry denying Everyone all access at the head of
// path's DACL: opening path then fails with ERROR_ACCESS_DENIED, which is
// fs.ErrPermission, as EACCES is on unix.
//
// The DACL is set on a handle (SetKernelObjectSecurity) rather than by name,
// because SetNamedSecurityInfo walks a directory's children to propagate
// inheritance, and that walk runs into the deny it has just applied. The
// handle is opened with READ_CONTROL and WRITE_DAC before the deny lands, so
// the cleanup can put the saved DACL back whatever the deny covers.
func denyAccess(t *testing.T, path string) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatalf("opening %s to change its DACL: %v", path, err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
	saved, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("reading the DACL of %s: %v", path, err)
	}
	current, _, err := saved.DACL()
	if err != nil {
		t.Fatalf("reading the DACL of %s: %v", path, err)
	}
	everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	denied, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: fileAllAccess,
		AccessMode:        windows.DENY_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(everyone),
		},
	}}, current)
	if err != nil {
		t.Fatalf("building the deny DACL for %s: %v", path, err)
	}
	if err := setDACL(h, denied); err != nil {
		t.Fatalf("denying access to %s: %v", path, err)
	}
	t.Cleanup(func() {
		if err := setDACL(h, current); err != nil {
			t.Errorf("restoring the DACL of %s: %v", path, err)
		}
	})
}

func setDACL(h windows.Handle, dacl *windows.ACL) error {
	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		return err
	}
	if err := sd.SetDACL(dacl, true, false); err != nil {
		return err
	}
	return windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION, sd)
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
