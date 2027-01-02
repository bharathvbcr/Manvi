//go:build unix

package serve

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
)

// socketLock holds an exclusive kernel-managed flock on <socket>.lock.
// The lockfile is intentionally not unlinked on release so concurrent starters
// always synchronize on the same inode; process death (including SIGKILL)
// releases the lock automatically via the kernel.
type socketLock struct {
	file *os.File
}

// acquireSocketLock opens or creates <socketPath>.lock without following
// symlinks, verifies ownership and 0600 permissions on the open descriptor,
// and acquires a non-blocking exclusive flock.
func acquireSocketLock(socketPath string, uid uint32) (*socketLock, error) {
	lockPath := socketPath + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, socketFileMode) // #nosec G304 -- lockPath is derived from the validated socket path in a 0700 directory
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s is a symbolic link; it is not followed or replaced", lockPath)
		}
		return nil, fmt.Errorf("open lockfile %s: %w", lockPath, err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect lockfile %s: %w", lockPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s exists and is not a regular file; it is not used as a lockfile", lockPath)
	}
	owner, known := fileOwner(info)
	if !known || owner != uid {
		return nil, fmt.Errorf("%s is not owned by this user", lockPath)
	}
	if info.Mode().Perm() != socketFileMode {
		if err := f.Chmod(socketFileMode); err != nil {
			return nil, fmt.Errorf("restrict lockfile %s: %w", lockPath, err)
		}
		info, err = f.Stat()
		if err != nil {
			return nil, fmt.Errorf("inspect lockfile %s: %w", lockPath, err)
		}
		if info.Mode().Perm() != socketFileMode {
			return nil, fmt.Errorf("%s is not a 0600 lockfile", lockPath)
		}
	}
	fd := int(f.Fd()) // #nosec G115 -- unix file descriptors are non-negative ints
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, &socketLockHeldError{socketPath: socketPath, lockPath: lockPath}
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	keep = true
	return &socketLock{file: f}, nil
}

// Release unlocks and closes the lockfile descriptor. It is safe to call more than once.
func (l *socketLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	fd := int(f.Fd()) // #nosec G115 -- unix file descriptors are non-negative ints
	unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
	closeErr := f.Close()
	return errors.Join(unlockErr, closeErr)
}

// isPeerAlreadyClosed reports whether the peer of a freshly accepted Unix
// stream connection has already closed without sending any bytes (such as a
// liveness probe from a concurrent ListenSocket caller).
func isPeerAlreadyClosed(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var closed bool
	if ctrlErr := raw.Control(func(fd uintptr) {
		var b [1]byte
		n, _, recvErr := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT) // #nosec G115 -- unix file descriptors are non-negative ints
		if (recvErr == nil && n == 0) || errors.Is(recvErr, syscall.ECONNRESET) {
			closed = true
		}
	}); ctrlErr != nil {
		return false
	}
	return closed
}
