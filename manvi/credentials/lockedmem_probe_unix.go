//go:build darwin || linux || freebsd || netbsd || openbsd

package credentials

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// probeLockedMemory locks and releases pages pages of anonymous memory, which
// is the operation memguard is about to attempt. An error means memguard's
// would fail too.
func probeLockedMemory(pages int) error {
	region, err := unix.Mmap(-1, 0, pages*os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return fmt.Errorf("mmap: %w", err)
	}
	lockErr := unix.Mlock(region)
	if lockErr != nil {
		lockErr = fmt.Errorf("mlock: %w", lockErr)
	} else if err := unix.Munlock(region); err != nil {
		lockErr = fmt.Errorf("munlock: %w", err)
	}
	if err := unix.Munmap(region); err != nil {
		return errors.Join(lockErr, fmt.Errorf("munmap: %w", err))
	}
	return lockErr
}

// lockedMemoryLimitExhausted reports whether the process's RLIMIT_MEMLOCK is
// already below pages, which guarantees any mlock of pages would fail.
func lockedMemoryLimitExhausted(pages int) bool {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &lim); err != nil {
		return false
	}
	if uint64(lim.Cur) == uint64(unix.RLIM_INFINITY) {
		return false
	}
	return uint64(lim.Cur) < uint64(pages)*uint64(os.Getpagesize())
}

// isLockedMemoryQuotaErr reports whether err is a kernel locked-memory quota
// error where probing a smaller page count may still succeed.
func isLockedMemoryQuotaErr(err error) bool {
	return errors.Is(err, unix.ENOMEM) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAGAIN)
}
