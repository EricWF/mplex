//go:build linux

package client

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/term"
)

func detectTTYPath(f *os.File) string {
	if f == nil || !term.IsTerminal(int(f.Fd())) {
		return ""
	}
	target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return ""
	}
	if !strings.HasPrefix(target, "/dev/") || strings.HasSuffix(target, " (deleted)") {
		return ""
	}
	return target
}

func readProcessInfo(pid int) (ppid int, comm string, ok bool) {
	if pid <= 0 {
		return 0, "", false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, "", false
	}
	ppid, comm, ok = parseProcStat(string(data))
	if !ok {
		return 0, "", false
	}
	// Linux truncates /proc/<pid>/stat comm to 15 bytes (TASK_COMM_LEN - 1).
	// If truncated (e.g. "gnome-terminal-"), check /proc/<pid>/exe basename and
	// adopt it when it is an exact extension of comm.
	if len(comm) >= 15 {
		if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
			exe = strings.TrimSuffix(exe, " (deleted)")
			base := filepath.Base(exe)
			if strings.HasPrefix(base, comm) {
				comm = base
			}
		}
	}
	return ppid, comm, true
}

// parseProcStat extracts (ppid, comm) from a Linux /proc/<pid>/stat line.
// Handles process names containing spaces and parentheses by anchoring on the
// first '(' and last ')'.
func parseProcStat(stat string) (ppid int, comm string, ok bool) {
	openIdx := strings.IndexByte(stat, '(')
	closeIdx := strings.LastIndexByte(stat, ')')
	if openIdx < 0 || closeIdx <= openIdx+1 || closeIdx+1 >= len(stat) {
		return 0, "", false
	}
	comm = stat[openIdx+1 : closeIdx]
	fields := strings.Fields(stat[closeIdx+1:])
	if len(fields) < 2 {
		return 0, "", false
	}
	p, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, "", false
	}
	return p, comm, true
}
