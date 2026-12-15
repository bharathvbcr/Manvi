//go:build linux || darwin

package serve

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openHostStateFile opens path read-only without following a final symlink.
// O_NONBLOCK keeps a FIFO planted at the path from blocking the open; the
// regular-file check after it refuses such a file.
func openHostStateFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open host state file %q: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// hostStateFileTrusted accepts an opened state file only when it is a regular
// file owned by euid and writable by neither its group nor anyone else.
func hostStateFileTrusted(fi os.FileInfo, euid int) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", errHostStateUntrusted, fi.Name())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %q has no owner to check", errHostStateUntrusted, fi.Name())
	}
	if int64(st.Uid) != int64(euid) {
		return fmt.Errorf("%w: %q is owned by uid %d, not %d", errHostStateUntrusted, fi.Name(), st.Uid, euid)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %q is group- or world-writable (%v)", errHostStateUntrusted, fi.Name(), fi.Mode().Perm())
	}
	return nil
}

// hostDiskFreeGiB is a statfs of path in GiB available to this user.
func hostDiskFreeGiB(path string) (float64, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil || st.Bsize <= 0 {
		return 0, false
	}
	return float64(st.Bavail) * float64(st.Bsize) / (1024.0 * 1024.0 * 1024.0), true
}
