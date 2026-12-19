package client

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/EricWF/mplex/internal/protocol"
)

type procLookupFunc func(pid int) (ppid int, comm string, ok bool)

// windowEnvKeys is a curated allowlist of terminal emulator, display/WM IPC,
// and outer-multiplexer environment variables useful for locating and focusing
// the outer window hosting an mplex client. No credentials or arbitrary user
// environment variables are captured.
var windowEnvKeys = []string{
	// Terminal emulator window / tab / pane / IPC identifiers
	"KITTY_WINDOW_ID",
	"KITTY_PID",
	"KITTY_LISTEN_ON",
	"WEZTERM_PANE",
	"WEZTERM_UNIX_SOCKET",
	"ALACRITTY_WINDOW_ID",
	"ALACRITTY_SOCKET",
	"ITERM_SESSION_ID",
	"ITERM_PROFILE",
	"TERM_SESSION_ID",
	"GHOSTTY_WINDOW_ID",
	"GHOSTTY_SURFACE_ID",
	"GHOSTTY_SURFACE_UUID",
	"KONSOLE_DBUS_SERVICE",
	"KONSOLE_DBUS_SESSION",
	"KONSOLE_DBUS_WINDOW",
	"GNOME_TERMINAL_SCREEN",
	"GNOME_TERMINAL_SERVICE",
	"TILIX_ID",
	"TERMINATOR_UUID",
	"WT_SESSION",
	"TERMINAL_EMULATOR",

	// Window manager / Wayland compositor IPC sockets
	"HYPRLAND_INSTANCE_SIGNATURE",
	"SWAYSOCK",
	"I3SOCK",
	"NIRI_SOCKET",

	// Outer terminal multiplexers (when nested)
	"TMUX",
	"TMUX_PANE",
	"ZELLIJ_SESSION_NAME",
	"ZELLIJ_PANE_ID",
	"STY",
}

// DetectClientHello builds a HelloReq populated with the current interactive
// client's PID/PPID, detected ancestor terminal emulator process, TTY path,
// and curated outer window/display environment metadata.
func DetectClientHello(stdin *os.File, size protocol.WinSize, replayLines int, windowTitle bool) protocol.HelloReq {
	return buildClientHello(
		os.Getpid(),
		os.Getppid(),
		detectTTYPath(stdin),
		os.Environ(),
		size,
		replayLines,
		windowTitle,
		readProcessInfo,
	)
}

func buildClientHello(
	pid int,
	ppid int,
	tty string,
	environ []string,
	size protocol.WinSize,
	replayLines int,
	windowTitle bool,
	lookup procLookupFunc,
) protocol.HelloReq {
	envMap := parseEnviron(environ)
	termPID, termName := detectTerminalAncestor(pid, ppid, envMap, lookup)

	winEnv := make(map[string]string)
	for _, k := range windowEnvKeys {
		if v := strings.TrimSpace(envMap[k]); v != "" {
			winEnv[k] = v
		}
	}
	// GNU Screen sets STY alongside WINDOW (window index); only capture WINDOW
	// when running under Screen so unrelated WINDOW variables are ignored.
	if envMap["STY"] != "" {
		if v := strings.TrimSpace(envMap["WINDOW"]); v != "" {
			winEnv["WINDOW"] = v
		}
	}
	if len(winEnv) == 0 {
		winEnv = nil
	}

	win := &protocol.WindowInfo{
		WindowID:       strings.TrimSpace(envMap["WINDOWID"]),
		Term:           envMap["TERM"],
		TermProgram:    envMap["TERM_PROGRAM"],
		TermProgramVer: envMap["TERM_PROGRAM_VERSION"],
		BundleID:       strings.TrimSpace(envMap["__CFBundleIdentifier"]),
		Display:        strings.TrimSpace(envMap["DISPLAY"]),
		WaylandDisplay: strings.TrimSpace(envMap["WAYLAND_DISPLAY"]),
		SessionType:    strings.TrimSpace(envMap["XDG_SESSION_TYPE"]),
		Desktop:        strings.TrimSpace(envMap["XDG_CURRENT_DESKTOP"]),
		Rows:           int(size.Rows),
		Cols:           int(size.Cols),
		XPixel:         int(size.XPixel),
		YPixel:         int(size.YPixel),
		Env:            winEnv,
	}

	return protocol.HelloReq{
		PID:          pid,
		PPID:         ppid,
		TerminalPID:  termPID,
		TerminalName: termName,
		TTY:          tty,
		Window:       win,
		WindowTitle:  windowTitle,
		Size:         size,
		Term:         envMap["TERM"],
		TermProgram:  envMap["TERM_PROGRAM"],
		ColorTerm:    envMap["COLORTERM"],
		ReplayLines:  replayLines,
		Interactive:  true,
	}
}

func parseEnviron(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		m[k] = v
	}
	return m
}

func detectTerminalAncestor(selfPID, ppid int, envMap map[string]string, lookup procLookupFunc) (int, string) {
	if lookup != nil && ppid > 1 {
		seen := make(map[int]bool, 16)
		if selfPID > 0 {
			seen[selfPID] = true
		}

		var (
			fallbackPID  int
			fallbackName string
		)

		cur := ppid
		for depth := 0; depth < 32 && cur > 1; depth++ {
			if seen[cur] {
				break
			}
			seen[cur] = true

			nextPPID, comm, ok := lookup(cur)
			if !ok {
				break
			}
			comm = strings.TrimSpace(comm)
			norm := normalizeProcName(comm)
			if isSystemStopProcess(norm) {
				break
			}
			if isKnownTerminalEmulator(norm) || (norm == "electron" && isElectronIDEEnv(envMap)) {
				return cur, comm
			}
			if fallbackPID == 0 && norm != "" && !isShellOrWrapper(norm) {
				fallbackPID = cur
				fallbackName = comm
			}
			if nextPPID <= 1 || nextPPID == cur {
				break
			}
			cur = nextPPID
		}

		if fallbackPID > 0 {
			return fallbackPID, fallbackName
		}
	}

	// Fallback for single-instance Kitty when launched detached from ancestor tree.
	if kpStr := strings.TrimSpace(envMap["KITTY_PID"]); kpStr != "" {
		if kp, err := strconv.Atoi(kpStr); err == nil && kp > 0 {
			return kp, "kitty"
		}
	}
	return 0, ""
}

func normalizeProcName(comm string) string {
	s := strings.TrimSpace(comm)
	if s == "" {
		return ""
	}
	s = filepath.Base(s)
	s = strings.TrimLeft(s, "-")
	s = strings.ToLower(s)
	s = strings.TrimSuffix(s, ".exe")
	return s
}

func isSystemStopProcess(norm string) bool {
	switch norm {
	case "init", "systemd", "launchd",
		"sshd", "sshd-session", "sshd-auth", "mosh-server",
		"cron", "crond", "dbus-daemon", "dbus-broker",
		"dockerd", "containerd", "containerd-shim", "supervisord",
		"hyprland", "sway", "i3", "niri", "dwm", "bspwm", "awesome", "qtile",
		"kwin_wayland", "kwin_x11", "gnome-shell", "mutter", "weston", "river", "labwc",
		"xinit", "startx", "xorg", "xwayland", "loginwindow":
		return true
	}
	return false
}

func isKnownTerminalEmulator(norm string) bool {
	switch norm {
	case "ghostty",
		"kitty",
		"wezterm", "wezterm-gui", "wezterm-mux-ser", "wezterm-mux-server",
		"alacritty",
		"iterm2", "iterm",
		"terminal",
		"foot", "footclient",
		"konsole",
		"gnome-terminal", "gnome-terminal-", "gnome-terminal-server",
		"kgx", "ptyxis",
		"xfce4-terminal", "mate-terminal", "lxterminal", "qterminal",
		"tilix", "terminator", "yakuake", "guake", "sakura", "zutty",
		"urxvt", "urxvtd", "rxvt", "xterm", "uxterm", "st", "mlterm",
		"rio", "contour", "warp", "hyper", "tabby", "wave",
		"blackbox", "cool-retro-term", "extraterm", "warp-terminal",
		// Editors/IDEs hosting integrated terminals
		"code", "code-insiders", "cursor", "windsurf", "zed", "zed-editor",
		"idea", "goland", "pycharm", "webstorm", "clion", "rubymine", "phpstorm", "rider", "datagrip",
		"emacs", "neovide":
		return true
	}
	return false
}

func isShellOrWrapper(norm string) bool {
	switch norm {
	case "sh", "bash", "zsh", "fish", "dash", "ash", "ksh", "mksh", "pdksh",
		"csh", "tcsh", "nu", "nushell", "elvish", "xonsh", "pwsh", "ion", "osh", "ysh",
		"login", "su", "sudo", "doas", "env", "script", "timeout", "stdbuf", "nice", "nohup", "caffeinate",
		"mplex", "tmux", "screen", "zellij":
		return true
	}
	// Handle tmux/screen/iTerm/Electron-IDE helper process titles.
	if strings.HasPrefix(norm, "tmux:") ||
		strings.HasPrefix(norm, "itermserver") ||
		strings.HasPrefix(norm, "code helper") ||
		strings.HasPrefix(norm, "cursor helper") ||
		strings.HasPrefix(norm, "windsurf helper") {
		return true
	}
	return false
}

func isElectronIDEEnv(envMap map[string]string) bool {
	tp := strings.ToLower(strings.TrimSpace(envMap["TERM_PROGRAM"]))
	if tp == "vscode" || tp == "cursor" || tp == "windsurf" {
		return true
	}
	bid := strings.ToLower(strings.TrimSpace(envMap["__CFBundleIdentifier"]))
	return strings.Contains(bid, "vscode") || strings.Contains(bid, "cursor") || strings.Contains(bid, "windsurf")
}
