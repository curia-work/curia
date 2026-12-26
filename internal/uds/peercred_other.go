//go:build !linux && !darwin

package uds

import "net"

// VerifyPeerCred verifies peer credentials (no-op on platforms without SO_PEERCRED/LOCAL_PEERCRED).
func VerifyPeerCred(conn net.Conn) error {
	return nil
}
