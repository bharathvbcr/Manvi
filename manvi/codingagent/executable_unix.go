//go:build !windows

package codingagent

import (
	"os"
	"path/filepath"
	"syscall"
)

// openNonBlocking opens for reading without waiting on a FIFO that replaced the
// file after it was inspected.
func openNonBlocking(path string) (*os.File, error) {
	// #nosec G304 -- the path is the operator-configured provider executable,
	// already resolved and inspected by the caller; only its header is read.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // read-only, non-blocking open of a path the caller resolved and inspected
}

// executableWithoutMode reports whether a file can be executable although it
// carries no execute permission bit. On these platforms it cannot.
func executableWithoutMode() bool { return false }

// openNoFollowNonBlocking is openNonBlocking that also refuses a symlink at the
// final path component, for files the checkout controls.
func openNoFollowNonBlocking(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0) //nolint:gosec // read-only, non-blocking, no-follow open of a path the caller inspected
}

// shimTrustProblem reports why a version-manager shim file or its parent
// directory is not trusted, or "" when both are owned by the effective user
// and not group- or world-writable.
func shimTrustProblem(filePath string) string {
	euid := int64(os.Geteuid())
	info, err := os.Stat(filePath)
	if err != nil {
		return "a version-manager shim that cannot be inspected"
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "a version-manager shim whose ownership cannot be verified"
	}
	if int64(st.Uid) != euid {
		return "a version-manager shim not owned by this user"
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "a group- or world-writable version-manager shim"
	}
	dirInfo, err := os.Stat(filepath.Dir(filePath))
	if err != nil {
		return "a version-manager shim whose parent directory cannot be inspected"
	}
	dirSt, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return "a version-manager shim whose parent directory ownership cannot be verified"
	}
	if int64(dirSt.Uid) != euid {
		return "a version-manager shim in a directory not owned by this user"
	}
	if dirInfo.Mode().Perm()&0o022 != 0 {
		return "a version-manager shim in a group- or world-writable directory"
	}
	return ""
}
