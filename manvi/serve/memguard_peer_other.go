//go:build !linux && !darwin

package serve

import "net"

func memguardPeerUID(*net.UnixConn) (uint32, error) {
	return 0, errMemguardPeerCredUnsupported
}
