//go:build darwin

package treefile

import (
	"os"

	"golang.org/x/sys/unix"
)

// handleFileSystem names the file system that holds f, as fstatfs(2) on the
// handle reports it in f_fstypename ("apfs", "hfs", "msdos", "exfat", "smbfs",
// "nfs", ...).
func handleFileSystem(f *os.File) (string, error) {
	raw, err := f.SyscallConn()
	if err != nil {
		return "", err
	}
	var st unix.Statfs_t
	var statErr error
	if err := raw.Control(func(fd uintptr) {
		statErr = unix.Fstatfs(int(fd), &st) //nolint:gosec // a descriptor the runtime handed out fits an int
	}); err != nil {
		return "", err
	}
	if statErr != nil {
		return "", statErr
	}
	return unix.ByteSliceToString(st.Fstypename[:]), nil
}
