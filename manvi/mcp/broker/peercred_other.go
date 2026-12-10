//go:build !linux && !darwin

package broker

import (
	"fmt"
	"net"
)

// verifyPeerUID fails closed on platforms where peer credential verification is
// not implemented.
func verifyPeerUID(conn net.Conn) error {
	return fmt.Errorf("broker: local IPC peer UID authentication is not supported on this platform")
}
