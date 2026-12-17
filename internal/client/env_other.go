//go:build !linux && !darwin

package client

import "os"

func detectTTYPath(_ *os.File) string {
	return ""
}

func readProcessInfo(_ int) (ppid int, comm string, ok bool) {
	return 0, "", false
}
