//go:build unix && !linux && !darwin

package unixpeer

import (
	"errors"
	"net"
	"os"
	"syscall"
)

// Supported reports whether kernel peer-credential verification is available
// on this platform.
const Supported = false

// PeerUID is unavailable on this Unix platform.
func PeerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("unix socket peer credentials unavailable on this platform")
}

// SocketOwnerUID returns the owner UID of a socket file from its FileInfo.
func SocketOwnerUID(info os.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return st.Uid, true
}
