package client

import (
	"os"
	"strings"
	"testing"

	"github.com/creack/pty"

	"github.com/EricWF/mplex/internal/protocol"
)

func TestBuildClientHelloCuratedEnvAndWindowFields(t *testing.T) {
	procs := map[int]struct {
		ppid int
		comm string
	}{
		500: {ppid: 400, comm: "-fish"},
		400: {ppid: 300, comm: "login"},
		300: {ppid: 1, comm: "ghostty"},
	}
	lookup := func(pid int) (int, string, bool) {
		p, ok := procs[pid]
		return p.ppid, p.comm, ok
	}

	environ := []string{
		"TERM=xterm-ghostty",
		"TERM_PROGRAM=ghostty",
		"TERM_PROGRAM_VERSION=1.1.3",
		"COLORTERM=truecolor",
		"__CFBundleIdentifier=com.mitchellh.ghostty",
		"WINDOWID=54525954",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-1",
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=Hyprland",
		"HYPRLAND_INSTANCE_SIGNATURE=abc123",
		"KITTY_WINDOW_ID=7",
		"WEZTERM_PANE=3",
		"ITERM_SESSION_ID=w0t1p2:UUID",
		"TMUX_PANE=%4",
		// WINDOW without STY must NOT be captured
		"WINDOW=should-ignore",
		// Secrets and unrelated vars must NEVER be captured
		"AWS_SECRET_ACCESS_KEY=supersecret",
		"GITHUB_TOKEN=ghp_secret",
		"OPENAI_API_KEY=sk-secret",
		"HOME=/home/user",
	}

	sz := protocol.WinSize{Rows: 40, Cols: 120, XPixel: 1200, YPixel: 800}
	req := buildClientHello(600, 500, "/dev/pts/9", environ, sz, 10000, true, lookup)

	if !req.Interactive {
		t.Fatalf("expected Interactive=true")
	}
	if req.PID != 600 || req.PPID != 500 {
		t.Fatalf("PID/PPID = %d/%d, want 600/500", req.PID, req.PPID)
	}
	if req.TerminalPID != 300 || req.TerminalName != "ghostty" {
		t.Fatalf("Terminal = (%d, %q), want (300, ghostty)", req.TerminalPID, req.TerminalName)
	}
	if req.TTY != "/dev/pts/9" {
		t.Fatalf("TTY = %q, want /dev/pts/9", req.TTY)
	}
	if !req.WindowTitle {
		t.Fatalf("expected WindowTitle=true")
	}
	if req.Window == nil {
		t.Fatalf("expected non-nil Window")
	}
	w := req.Window
	if w.WindowID != "54525954" || w.Display != ":0" || w.WaylandDisplay != "wayland-1" ||
		w.SessionType != "wayland" || w.Desktop != "Hyprland" ||
		w.Term != "xterm-ghostty" || w.TermProgram != "ghostty" ||
		w.TermProgramVer != "1.1.3" || w.BundleID != "com.mitchellh.ghostty" {
		t.Fatalf("unexpected Window fields: %+v", w)
	}
	if w.Rows != 40 || w.Cols != 120 || w.XPixel != 1200 || w.YPixel != 800 {
		t.Fatalf("unexpected Window dimensions: %+v", w)
	}
	if w.Env["HYPRLAND_INSTANCE_SIGNATURE"] != "abc123" ||
		w.Env["KITTY_WINDOW_ID"] != "7" ||
		w.Env["WEZTERM_PANE"] != "3" ||
		w.Env["ITERM_SESSION_ID"] != "w0t1p2:UUID" ||
		w.Env["TMUX_PANE"] != "%4" {
		t.Fatalf("missing expected Window.Env entries: %+v", w.Env)
	}
	for _, forbidden := range []string{"AWS_SECRET_ACCESS_KEY", "GITHUB_TOKEN", "OPENAI_API_KEY", "HOME", "WINDOW"} {
		if _, leaked := w.Env[forbidden]; leaked {
			t.Fatalf("unexpectedly captured %q in Window.Env: %+v", forbidden, w.Env)
		}
	}

	// When STY is set (GNU Screen), WINDOW IS captured.
	screenReq := buildClientHello(600, 500, "/dev/pts/9", []string{"STY=1234.pts-0.host", "WINDOW=2"}, sz, 10000, false, lookup)
	if screenReq.Window == nil || screenReq.Window.Env["STY"] != "1234.pts-0.host" || screenReq.Window.Env["WINDOW"] != "2" {
		t.Fatalf("expected STY + WINDOW under GNU Screen, got %+v", screenReq.Window)
	}
}

func TestDetectTerminalAncestor(t *testing.T) {
	type proc struct {
		ppid int
		comm string
	}
	tests := []struct {
		name     string
		selfPID  int
		ppid     int
		procs    map[int]proc
		env      map[string]string
		wantPID  int
		wantName string
	}{
		{
			name:    "macOS iTerm2 through iTermServer and login",
			selfPID: 640,
			ppid:    630,
			procs: map[int]proc{
				630: {620, "-zsh"},
				620: {610, "login"},
				610: {600, "iTermServer-3.5"},
				600: {1, "iTerm2"},
			},
			wantPID:  600,
			wantName: "iTerm2",
		},
		{
			name:    "Linux GNOME terminal server",
			selfPID: 270,
			ppid:    260,
			procs: map[int]proc{
				260: {250, "bash"},
				250: {100, "gnome-terminal-server"},
				100: {1, "systemd"},
			},
			wantPID:  250,
			wantName: "gnome-terminal-server",
		},
		{
			name:    "VS Code integrated terminal through ptyHost node",
			selfPID: 1030,
			ppid:    1020,
			procs: map[int]proc{
				1020: {1010, "bash"},
				1010: {1000, "node"},
				1000: {100, "code"},
				100:  {1, "systemd"},
			},
			wantPID:  1000,
			wantName: "code",
		},
		{
			name:    "macOS VS Code through truncated Code Helper under Electron",
			selfPID: 1200,
			ppid:    1190,
			procs: map[int]proc{
				1190: {1180, "-zsh"},
				1180: {1100, "Code Helper (Plu"},
				1100: {1, "Electron"},
			},
			env:      map[string]string{"TERM_PROGRAM": "vscode", "__CFBundleIdentifier": "com.microsoft.VSCode"},
			wantPID:  1100,
			wantName: "Electron",
		},
		{
			name:    "macOS Cursor through truncated Cursor Helper",
			selfPID: 1300,
			ppid:    1290,
			procs: map[int]proc{
				1290: {1280, "-zsh"},
				1280: {1250, "Cursor Helper (P"},
				1250: {1, "Cursor"},
			},
			wantPID:  1250,
			wantName: "Cursor",
		},
		{
			name:    "custom unknown terminal stops before Hyprland",
			selfPID: 520,
			ppid:    510,
			procs: map[int]proc{
				510: {500, "zsh"},
				500: {200, "my-custom-term"},
				200: {1, "Hyprland"},
			},
			wantPID:  500,
			wantName: "my-custom-term",
		},
		{
			name:    "SSH session stops at sshd with no local terminal",
			selfPID: 180,
			ppid:    170,
			procs: map[int]proc{
				170: {160, "bash"},
				160: {150, "sshd-session"},
				150: {1, "sshd"},
			},
			wantPID:  0,
			wantName: "",
		},
		{
			name:    "KITTY_PID fallback when ancestor stops at systemd",
			selfPID: 320,
			ppid:    310,
			procs: map[int]proc{
				310: {100, "fish"},
				100: {1, "systemd"},
			},
			env:      map[string]string{"KITTY_PID": "9876"},
			wantPID:  9876,
			wantName: "kitty",
		},
		{
			name:    "cycle protection terminates safely",
			selfPID: 50,
			ppid:    40,
			procs: map[int]proc{
				40: {30, "bash"},
				30: {40, "sh"},
			},
			wantPID:  0,
			wantName: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(pid int) (int, string, bool) {
				p, ok := tc.procs[pid]
				return p.ppid, p.comm, ok
			}
			gotPID, gotName := detectTerminalAncestor(tc.selfPID, tc.ppid, tc.env, lookup)
			if gotPID != tc.wantPID || gotName != tc.wantName {
				t.Fatalf("detectTerminalAncestor() = (%d, %q), want (%d, %q)", gotPID, gotName, tc.wantPID, tc.wantName)
			}
		})
	}
}

func TestDetectTTYPath(t *testing.T) {
	ptmx, ttyFile, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer ptmx.Close()
	defer ttyFile.Close()

	got := detectTTYPath(ttyFile)
	if !strings.HasPrefix(got, "/dev/") {
		t.Fatalf("detectTTYPath(pty slave) = %q, expected /dev/... path", got)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	if pipeTTY := detectTTYPath(r); pipeTTY != "" {
		t.Fatalf("detectTTYPath(pipe) = %q, want empty string", pipeTTY)
	}
}
