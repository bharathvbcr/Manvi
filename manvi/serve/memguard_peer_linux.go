//go:build linux

package serve

import (
	"errors"
	"net"
	"syscall"
)

const memguardPeerCredSupported = true

// memguardPeerUID returns the kernel-verified peer UID of a Unix socket
// connection via SO_PEERCRED.
func memguardPeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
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
