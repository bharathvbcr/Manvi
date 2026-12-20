//go:build unix

package hosttelemetry

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openTrustedFile opens path read-only without following a final symlink.
// O_NONBLOCK prevents a FIFO planted at path from blocking the open; the
// subsequent regular-file check refuses non-regular files.
func openTrustedFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: refusing symlink %q", ErrUntrustedFile, path)
		}
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ValidateTrustedFileInfo accepts fi only when it describes a regular file
// owned by expectedUID and writable by neither group nor others.
func ValidateTrustedFileInfo(fi os.FileInfo, expectedUID int) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %q is a symlink", ErrUntrustedFile, fi.Name())
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrUntrustedFile, fi.Name())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %q has no owner metadata", ErrUntrustedFile, fi.Name())
	}
	if int64(st.Uid) != int64(expectedUID) {
		return fmt.Errorf("%w: %q is owned by uid %d, want %d", ErrUntrustedFile, fi.Name(), st.Uid, expectedUID)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %q is group- or world-writable (%04o)", ErrUntrustedFile, fi.Name(), fi.Mode().Perm())
	}
	return nil
}
