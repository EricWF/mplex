//go:build darwin

package daemon

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// inspectForegroundProc queries the PTY master fd for its foreground process
// group leader and reads its PID and command name via sysctl kern.proc.pid (zero CGO,
// zero subprocesses, safe on Apple Silicon and corporate FUSE mounts).
// Working directory is populated from OSC 7 shell integration and initialCwd.
func inspectForegroundProc(ptmx *os.File, fallbackPID int) (fgPID int, fgCmd string, cwd string) {
	pid := fallbackPID
	if ptmx != nil {
		if raw, err := ptmx.SyscallConn(); err == nil {
			_ = raw.Control(func(fd uintptr) {
				if pgrp, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil && pgrp > 0 {
					pid = pgrp
				}
			})
		}
	}
	if pid <= 0 {
		return 0, "", ""
	}

	if kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid); err == nil && kp != nil {
		fgCmd = strings.TrimSpace(unix.ByteSliceToString(kp.Proc.P_comm[:]))
	} else if fallbackPID > 0 && pid != fallbackPID {
		// Foreground pgrp leader exited while a child stays in the pgrp: fall back to session leader.
		pid = fallbackPID
		if kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid); err == nil && kp != nil {
			fgCmd = strings.TrimSpace(unix.ByteSliceToString(kp.Proc.P_comm[:]))
		}
	}
	return pid, fgCmd, ""
}
