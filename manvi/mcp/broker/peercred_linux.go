//go:build linux

package broker

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// verifyPeerUID authenticates a local Unix domain socket connection against
// the current OS user using SO_PEERCRED. Fails closed on any error or mismatch.
func verifyPeerUID(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("broker: connection is not a Unix domain socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return fmt.Errorf("broker: accessing peer socket: %w", err)
	}
	var (
		ucred *unix.Ucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		ucred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("broker: reading peer credentials: %w", err)
	}
	if sockErr != nil {
		return fmt.Errorf("broker: SO_PEERCRED failed: %w", sockErr)
	}
	wantUID := uint32(os.Getuid())
	if ucred.Uid != wantUID {
		return fmt.Errorf("broker: unauthorized peer UID %d (want %d)", ucred.Uid, wantUID)
	}
	return nil
}
