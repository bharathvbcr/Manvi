package unixpeer

import (
	"fmt"
	"net"
	"os"
)

// VerifyPeerUID verifies that the Unix socket peer is running as root (uid 0)
// or the current process's effective UID. When peerUIDFn is nil, the platform's
// kernel credential check (SO_PEERCRED on Linux, LOCAL_PEERCRED on Darwin) is
// used if supported on the current OS.
func VerifyPeerUID(conn net.Conn, peerUIDFn func(*net.UnixConn) (uint32, error)) error {
	if peerUIDFn == nil {
		if !Supported {
			return nil
		}
		peerUIDFn = PeerUID
	}
	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("expected unix socket connection, got %T", conn)
	}
	uid, err := peerUIDFn(uconn)
	if err != nil {
		return fmt.Errorf("verify server peer credentials: %w", err)
	}
	selfUID := uint32(os.Geteuid())
	if uid != 0 && uid != selfUID {
		return fmt.Errorf("server runs as uid %d (expected root or %d)", uid, selfUID)
	}
	return nil
}

// VerifySocketOwner verifies that info describes a Unix domain socket owned by
// root (uid 0) or the current process's effective UID.
func VerifySocketOwner(info os.FileInfo) error {
	if info == nil {
		return fmt.Errorf("socket file info is nil")
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("path is not a unix socket (mode %s)", info.Mode())
	}
	uid, ok := SocketOwnerUID(info)
	if !ok {
		return nil
	}
	selfUID := uint32(os.Geteuid())
	if uid != 0 && uid != selfUID {
		return fmt.Errorf("socket is owned by uid %d (expected root or %d)", uid, selfUID)
	}
	return nil
}
