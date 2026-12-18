//go:build unix

package devcouncil

import (
	"errors"
	"os"
	"syscall"
)

// isMacLeaseBrokerAbsent reports whether err indicates the host lease broker
// socket is absent or not listening (ENOENT or ECONNREFUSED). Only these
// errors permit fail-open fallback to the legacy WAYLODE_LEASE_BIN shim.
func isMacLeaseBrokerAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED)
}
