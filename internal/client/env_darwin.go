//go:build darwin

package client

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func detectTTYPath(f *os.File) string {
	if f == nil || !term.IsTerminal(int(f.Fd())) {
		return ""
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return ""
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return ""
	}

	// Fast path: macOS PTY slaves are /dev/ttysNNN where NNN == minor(st.Rdev).
	cand := fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(st.Rdev)))
	if matchesCharDev(cand, st.Rdev) {
		return cand
	}

	// Fallback: scan /dev/tty* entries (covers legacy /dev/ttyp* or non-standard names).
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "tty") {
			continue
		}
		p := filepath.Join("/dev", name)
		if matchesCharDev(p, st.Rdev) {
			return p
		}
	}
	return ""
}

func matchesCharDev(path string, rdev int32) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == rdev
}

func readProcessInfo(pid int) (ppid int, comm string, ok bool) {
	if pid <= 0 {
		return 0, "", false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil {
		return 0, "", false
	}
	comm = strings.TrimSpace(unix.ByteSliceToString(kp.Proc.P_comm[:]))
	return int(kp.Eproc.Ppid), comm, true
}
