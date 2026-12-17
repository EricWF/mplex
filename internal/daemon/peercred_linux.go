//go:build linux

package daemon

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerPID extracts the connecting client process PID from Unix socket peer
// credentials (SO_PEERCRED) as a fallback when HelloReq.PID is omitted.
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
		if ucred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); err == nil && ucred != nil && ucred.Pid > 0 {
			pid = int(ucred.Pid)
		}
	})
	return pid
}
