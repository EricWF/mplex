//go:build !linux && !darwin

package daemon

import "net"

func peerPID(_ net.Conn) int {
	return 0
}
