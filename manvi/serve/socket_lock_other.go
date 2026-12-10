//go:build !unix

package serve

import "errors"

type socketLock struct{}

func acquireSocketLock(string, uint32) (*socketLock, error) {
	return nil, errors.New("socket lockfile is not available on this platform")
}

func (*socketLock) Release() error { return nil }
