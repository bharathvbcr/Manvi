//go:build !unix

package serve

import (
	"errors"
	"net"
)

type socketLock struct{}

func acquireSocketLock(string, uint32) (*socketLock, error) {
	return nil, errors.New("socket lockfile is not supported on this platform")
}

func (*socketLock) Release() error { return nil }

func isPeerAlreadyClosed(*net.UnixConn) bool { return false }
