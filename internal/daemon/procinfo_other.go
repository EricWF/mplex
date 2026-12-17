//go:build !linux && !darwin

package daemon

import "os"

func inspectForegroundProc(_ *os.File, fallbackPID int) (fgPID int, fgCmd string, cwd string) {
	return fallbackPID, "", ""
}
