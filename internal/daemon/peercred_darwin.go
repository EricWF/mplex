//go:build darwin

package daemon

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerPID extracts the connecting client process PID from Unix socket peer
// credentials (LOCAL_PEERPID) as a fallback when HelloReq.PID is omitted.
func peerPID(conn net.Conn) int {
	uc, ok := conn.(*net.UnixConn)
	if !ok || uc == nil {
		return 0
	}
	sc, err := uc.SyscallConn()
	if err != nil {
		return 0
	}
	var pid int
	_ = sc.Control(func(fd uintptr) {
		if p, err := unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID); err == nil && p > 0 {
			pid = p
		}
	})
	return pid
}
