//go:build !linux && !darwin

package serve

import (
	"errors"
	"net"
)

const memguardPeerCredSupported = false

func memguardPeerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("unix socket peer credentials unavailable on this platform")
}
