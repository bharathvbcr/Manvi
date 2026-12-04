//go:build linux

package treefile

import (
	"os"

	"golang.org/x/sys/unix"
)

// handleFileSystem names the file system that holds f from the f_type
// fstatfs(2) reports for the handle (see linuxFileSystemName).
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
	// Type is int64, int32 or uint32 depending on the architecture, and every
	// magic number is 32 bits, so its low 32 bits are the magic on all of them.
	return linuxFileSystemName(uint32(st.Type)), nil //nolint:gosec,unconvert // f_type's width differs per GOARCH; the magic is its low 32 bits
}
