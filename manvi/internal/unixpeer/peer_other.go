//go:build !unix

package unixpeer

import (
	"errors"
	"net"
	"os"
)

// Supported reports whether kernel peer-credential verification is available
// on this platform.
const Supported = false

// PeerUID is unavailable on non-Unix platforms.
func PeerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("unix socket peer credentials unavailable on this platform")
}

// SocketOwnerUID is unavailable on non-Unix platforms.
func SocketOwnerUID(os.FileInfo) (uint32, bool) {
	return 0, false
}
