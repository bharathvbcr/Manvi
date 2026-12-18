//go:build darwin

package unixpeer

import (
	"errors"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Supported reports whether kernel peer-credential verification is available
// on this platform.
const Supported = true

// PeerUID returns the kernel-verified effective peer UID of a Unix socket
// connection via LOCAL_PEERCRED without requiring CGO.
func PeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Xucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if cred == nil {
		return 0, errors.New("kernel returned no peer credentials")
	}
	return cred.Uid, nil
}

// SocketOwnerUID returns the owner UID of a socket file from its FileInfo.
func SocketOwnerUID(info os.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return st.Uid, true
}
