//go:build unix

package serve

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// socketLock holds an exclusive advisory flock on <socket>.lock for the
// lifetime of a bound SocketServer, serializing concurrent starts so one daemon
// never unlinks another's live socket.
type socketLock struct {
	file *os.File
}

// acquireSocketLock opens path+".lock" without following symlinks, verifies
// ownership and permissions, and takes an exclusive non-blocking flock.
func acquireSocketLock(path string, uid uint32) (*socketLock, error) {
	lockPath := path + ".lock"
	// #nosec G304 -- lockPath is derived from a checked, resolved socket path in a 0700 directory owned by this uid.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, socketFileMode)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s is a symbolic link; it is not followed or locked", lockPath)
		}
		return nil, fmt.Errorf("open socket lock %s: %w", lockPath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("inspect socket lock %s: %w", lockPath, err)
	}
	owner, known := fileOwner(info)
	switch {
	case !info.Mode().IsRegular():
		_ = f.Close()
		return nil, fmt.Errorf("%s exists and is not a regular file; it is not used as a lock", lockPath)
	case !known || owner != uid:
		_ = f.Close()
		return nil, fmt.Errorf("%s is not owned by this user", lockPath)
	case info.Mode().Perm()&0o077 != 0:
		_ = f.Close()
		return nil, fmt.Errorf("%s is accessible to other users (mode %04o): make it 0600", lockPath, info.Mode().Perm())
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%s is already being served (lock held by another process)", path)
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	return &socketLock{file: f}, nil
}

// Release unlocks and closes the lockfile descriptor. The lockfile itself is
// intentionally not unlinked so concurrent starters never lock two distinct
// inodes for the same socket path.
func (l *socketLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	return errors.Join(unlockErr, closeErr)
}
