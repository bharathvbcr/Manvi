//go:build darwin

package serve

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

const memguardPeerCredSupported = true

// memguardPeerUID returns the kernel-verified effective peer UID of a Unix
// socket connection via LOCAL_PEERCRED without requiring CGO.
func memguardPeerUID(conn *net.UnixConn) (uint32, error) {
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
