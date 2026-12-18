//go:build !unix

package devcouncil

import (
	"errors"
	"os"
)

func isMacLeaseBrokerAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
