package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/EricWF/mplex/internal/client"
	"github.com/EricWF/mplex/internal/daemon"
	"github.com/EricWF/mplex/internal/mcp"
	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/updater"
)

var version = "dev"

func currentVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

type silentExitError struct {
	code int
}

func (e silentExitError) Error() string {
	return ""
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		var exitErr silentExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		fmt.Fprintf(os.Stderr, "mplex: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	eff, cfgErr := loadEffectiveConfig()
	socketPath := eff.Socket
	keySpec := eff.Key
	lastKeySpec := eff.LastKey
	splitVKeySpec := eff.SplitVKey
	splitHKeySpec := eff.SplitHKey
	unsplitKeySpec := eff.UnsplitKey
	focusLeftKeySpec := eff.FocusLeftKey
	focusRightKeySpec := eff.FocusRightKey
	focusUpKeySpec := eff.FocusUpKey
	focusDownKeySpec := eff.FocusDownKey
	scrollback := eff.Scrollback
	replayLines := eff.ReplayLines
	windowTitle := eff.WindowTitle
	namingMode := eff.Naming

	// Parse leading global flags before subcommand.
	fs := flag.NewFlagSet("mplex", flag.ContinueOnError)
	fs.Usage = printUsage
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	fs.StringVar(&keySpec, "key", keySpec, "switcher trigger key (e.g. ctrl-\\, ctrl-space, alt-s, none)")
	fs.StringVar(&lastKeySpec, "last-key", lastKeySpec, "hotkey to jump back to the previous session (default: ctrl-^)")
	fs.StringVar(&splitVKeySpec, "split-v-key", splitVKeySpec, "hotkey to split vertically side-by-side (default: alt-|)")
	fs.StringVar(&splitHKeySpec, "split-h-key", splitHKeySpec, "hotkey to split horizontally top/bottom (default: alt--)")
	fs.StringVar(&unsplitKeySpec, "unsplit-key", unsplitKeySpec, "hotkey to unsplit back to focused pane (default: alt-z)")
	fs.StringVar(&focusLeftKeySpec, "focus-left-key", focusLeftKeySpec, "hotkey to focus pane left while split (default: alt-left)")
	fs.StringVar(&focusRightKeySpec, "focus-right-key", focusRightKeySpec, "hotkey to focus pane right while split (default: alt-right)")
	fs.StringVar(&focusUpKeySpec, "focus-up-key", focusUpKeySpec, "hotkey to focus pane up while split (default: alt-up)")
	fs.StringVar(&focusDownKeySpec, "focus-down-key", focusDownKeySpec, "hotkey to focus pane down while split (default: alt-down)")
	fs.IntVar(&scrollback, "scrollback", scrollback, "max scrollback lines kept per session")
	fs.IntVar(&replayLines, "replay-lines", replayLines, "max scrollback lines replayed on switch")
	fs.BoolVar(&windowTitle, "window-title", windowTitle, "tag outer terminal window title with [session] name")
	fs.StringVar(&namingMode, "naming", namingMode, "default session naming mode (cwd or numeric)")
	openPicker := fs.Bool("pick", false, "open session switcher immediately")
	nested := fs.Bool("nested", false, "allow nesting mplex inside an existing mplex session")
	showVersion := fs.Bool("version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if eff.ExplicitKeys == nil {
		eff.ExplicitKeys = make(map[string]bool)
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "key":
			eff.ExplicitKeys["key"] = true
		case "last-key":
			eff.ExplicitKeys["last_key"] = true
		case "split-v-key":
			eff.ExplicitKeys["split_v_key"] = true
		case "split-h-key":
			eff.ExplicitKeys["split_h_key"] = true
		case "unsplit-key":
			eff.ExplicitKeys["unsplit_key"] = true
		case "focus-left-key":
			eff.ExplicitKeys["focus_left_key"] = true
		case "focus-right-key":
			eff.ExplicitKeys["focus_right_key"] = true
		case "focus-up-key":
			eff.ExplicitKeys["focus_up_key"] = true
		case "focus-down-key":
			eff.ExplicitKeys["focus_down_key"] = true
		}
	})
	eff.Socket = socketPath
	eff.Key = keySpec
	eff.LastKey = lastKeySpec
	eff.SplitVKey = splitVKeySpec
	eff.SplitHKey = splitHKeySpec
	eff.UnsplitKey = unsplitKeySpec
	eff.FocusLeftKey = focusLeftKeySpec
	eff.FocusRightKey = focusRightKeySpec
	eff.FocusUpKey = focusUpKeySpec
	eff.FocusDownKey = focusDownKeySpec
	eff.Scrollback = scrollback
	eff.ReplayLines = replayLines
	eff.WindowTitle = windowTitle
	eff.Naming = namingMode

	if *showVersion {
		fmt.Printf("mplex %s\n", currentVersion())
		return nil
	}

	rest := fs.Args()
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
		rest = rest[1:]
	}

	if cfgErr != nil {
		switch sub {
		case "__complete-sessions", "config", "completion", "status", "whoami", "version", "help", "-h", "--help":
		default:
			return cfgErr
		}
	}

	switch sub {
	case "__complete-sessions", "config", "completion", "status", "whoami", "version", "help", "-h", "--help":
	default:
		var err error
		namingMode, err = normalizeNamingMode(namingMode)
		if err != nil {
			return err
		}
	}

	switch sub {
	case "version":
		fmt.Printf("mplex %s\n", currentVersion())
		return nil

	case "help", "-h", "--help":
		printUsage()
		return nil

	case "status", "whoami":
		return runStatusCmd(socketPath, rest)

	case "config":
		return runConfigCmd(eff, cfgErr, rest)

	case "completion":
		return runCompletionCmd(rest)

	case "__complete-sessions":
		return runCompleteSessionsCmd(socketPath, rest)

	case "save":
		return runSaveCmd(socketPath, rest)

	case "restore":
		return runRestoreCmd(socketPath, scrollback, rest)

	case "update", "upgrade":
		return runUpdateCmd(socketPath, rest)

	case "reload":
		return runReloadCmd(socketPath, rest)

	case "daemon":
		return runDaemonCmd(socketPath, rest)

	case "ls", "list":
		return runListCmd(socketPath, rest)

	case "clients":
		return runClientsCmd(socketPath, rest)

	case "state":
		return runStateCmd(socketPath, rest)

	case "new", "n":
		return runNewCmd(eff, *nested, rest)

	case "attach", "a":
		return runAttachCmd(eff, *nested, rest)

	case "switch", "pick", "s":
		return runSwitchCmd(eff, rest)

	case "last":
		return runLastCmd(socketPath, rest)

	case "split":
		return runSplitCmd(socketPath, rest)

	case "unsplit":
		return runUnsplitCmd(socketPath, rest)

	case "focus":
		return runFocusCmd(socketPath, rest)

	case "capture", "read", "logs":
		return runCaptureCmd(socketPath, rest)

	case "follow":
		return runFollowCmd(socketPath, rest)

	case "wait":
		return runWaitCmd(socketPath, rest)

	case "mcp":
		return runMCPCmd(socketPath, rest)

	case "send", "write":
		return runSendCmd(socketPath, rest)

	case "kill", "rm":
		return runKillCmd(socketPath, rest)

	case "rename":
		return runRenameCmd(socketPath, rest)

	case "detach", "d":
		return runDetachCmd(socketPath, rest)

	case "":
		// If already running inside an mplex session on the same socket, trigger
		// the switcher on the outer client instead of accidentally nesting!
		if !*nested && os.Getenv("MPLEX_SESSION") != "" && os.Getenv("MPLEX_SOCKET") == socketPath {
			return runSwitchCmd(eff, nil)
		}
		maybePromptUpdateAndReexec(socketPath)
		hs, err := buildHotkeySet(eff)
		if err != nil {
			return err
		}
		return client.RunInteractive(client.Options{
			SocketPath:    socketPath,
			Trigger:       hs.Switcher,
			Hotkeys:       hs,
			OpenPicker:    *openPicker,
			Scrollback:    scrollback,
			ReplayLines:   replayLines,
			WindowTitle:   windowTitle,
			NamingMode:    namingMode,
			ClientVersion: currentVersion(),
		})

	default:
		// Shorthand: `mplex <name>` attaches to (or creates) session <name>.
		// Inside an existing mplex session, switch the outer window directly instead of nesting.
		if !*nested && os.Getenv("MPLEX_SESSION") != "" && os.Getenv("MPLEX_SOCKET") == socketPath {
			return switchInsideMplex(socketPath, sub, true, scrollback, namingMode)
		}
		maybePromptUpdateAndReexec(socketPath)
		hs, err := buildHotkeySet(eff)
		if err != nil {
			return err
		}
		return client.RunInteractive(client.Options{
			SocketPath:      socketPath,
			Trigger:         hs.Switcher,
			Hotkeys:         hs,
			InitialTarget:   sub,
			CreateIfMissing: true,
			Scrollback:      scrollback,
			ReplayLines:     replayLines,
			WindowTitle:     windowTitle,
			NamingMode:      namingMode,
			ClientVersion:   currentVersion(),
		})
	}
}

func runDaemonCmd(socketPath string, args []string) error {
	if len(args) > 0 && (args[0] == "upgrade" || args[0] == "reload") {
		return runReloadCmd(socketPath, args[1:])
	}

	fs := flag.NewFlagSet("mplex daemon", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	restoreFD := fs.Int("restore-fd", -1, "internal: inherited fd carrying serialized daemon state")
	checkRestore := fs.Bool("check-restore", false, "internal: verify live-upgrade support and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *checkRestore {
		fmt.Println("mplex-restore-ok")
		return nil
	}

	d := daemon.New(socketPath)
	d.AutoExitOnEmpty = true
	d.Version = currentVersion()
	// Catch SIGHUP instead of inheriting SIG_IGN so spawned PTY shells reset
	// SIGHUP to SIG_DFL across execve and terminate cleanly on `mplex kill`.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = d.Close()
	}()
	if *restoreFD >= 0 {
		return d.StartFromRestoreFD(*restoreFD)
	}
	return d.Start()
}

func runListCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex list", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	jsonOut := fs.Bool("json", false, "output sessions as JSON")
	wideShort := fs.Bool("w", false, "include foreground PID and attached client/window columns")
	wideLong := fs.Bool("wide", false, "include foreground PID and attached client/window columns")
	stateFilterRaw := fs.String("state", "", "filter sessions by state (working, needs_input, idle, clear)")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"state":  true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	wide := *wideShort || *wideLong

	hasStateFilter := false
	var stateFilter string
	if strings.TrimSpace(*stateFilterRaw) != "" {
		norm, err := protocol.NormalizeSessionState(*stateFilterRaw)
		if err != nil {
			return err
		}
		stateFilter = norm
		hasStateFilter = true
	}

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		if *jsonOut {
			return writeJSON([]protocol.SessionInfo{})
		}
		fmt.Println("No running mplex sessions.")
		return nil
	}
	defer rc.Close()

	sessions, err := rc.List()
	if err != nil {
		return err
	}
	if hasStateFilter {
		filtered := make([]protocol.SessionInfo, 0, len(sessions))
		for _, s := range sessions {
			if s.State == stateFilter {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	if *jsonOut {
		if sessions == nil {
			sessions = []protocol.SessionInfo{}
		}
		return writeJSON(sessions)
	}
	if len(sessions) == 0 {
		if hasStateFilter {
			label := stateFilter
			if label == "" {
				label = "none"
			}
			fmt.Printf("No active mplex sessions with state %q.\n", label)
			return nil
		}
		fmt.Println("No active mplex sessions.")
		return nil
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	if wide {
		fmt.Fprintln(tw, "STATE\tNAME\tSTATUS\tMESSAGE\tPID\tFG_PID\tCMD\tCLIENT\tCLIENT_PID\tTERM_PID\tTERM\tTTY\tWINDOW\tCWD\tSCROLLBACK\tACTIVE")
	} else {
		fmt.Fprintln(tw, "STATE\tNAME\tSTATUS\tPID\tCMD\tCWD\tSCROLLBACK\tACTIVE")
	}
	for _, s := range sessions {
		st := "detached"
		if s.Attached {
			st = "attached"
		}
		agentSt := s.State
		if agentSt == "" {
			agentSt = "-"
		}
		cmd := s.FgCommand
		if cmd == "" {
			cmd = "-"
		}
		cwd := s.Cwd
		if cwd == "" {
			cwd = "-"
		}
		if wide {
			msg := s.StateMessage
			if msg == "" {
				msg = "-"
			}
			fgPID := formatPID(s.FgPID)
			cliID := "-"
			cliPID := "-"
			termPID := "-"
			termName := "-"
			ttyPath := "-"
			winID := "-"
			if s.Client != nil {
				cliID = s.Client.ID
				cliPID = formatPID(s.Client.PID)
				termPID = formatPID(s.Client.TerminalPID)
				termName = formatClientTerm(s.Client)
				if s.Client.TTY != "" {
					ttyPath = s.Client.TTY
				}
				winID = formatShortWindowID(s.Client)
			} else if s.AttachedBy != "" {
				cliID = s.AttachedBy
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
				st, s.Name, agentSt, msg, formatPID(s.PID), fgPID, cmd,
				cliID, cliPID, termPID, termName, ttyPath, winID,
				cwd, s.Scrollback, formatSince(s.LastActiveAt))
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			st, s.Name, agentSt, formatPID(s.PID), cmd, cwd, s.Scrollback, formatSince(s.LastActiveAt))
	}
	return tw.Flush()
}

func runStateCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex state", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	sessionShort := fs.String("s", "", "target session name or ID (defaults to $MPLEX_SESSION_ID)")
	sessionLong := fs.String("session", "", "target session name or ID (defaults to $MPLEX_SESSION_ID)")
	msgShort := fs.String("m", "", "optional short status message (e.g. \"Approve Bash\")")
	msgLong := fs.String("message", "", "optional short status message (e.g. \"Approve Bash\")")
	clearOnInput := fs.Bool("clear-on-input", false, "automatically dismiss this state when a human types into the session")
	quietShort := fs.Bool("q", false, "suppress output and exit 0 silently if not inside an mplex session")
	quietLong := fs.Bool("quiet", false, "suppress output and exit 0 silently if not inside an mplex session")
	jsonOut := fs.Bool("json", false, "output session metadata as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket":  true,
		"s":       true,
		"session": true,
		"m":       true,
		"message": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	quiet := *quietShort || *quietLong
	explicitSession := strings.TrimSpace(*sessionLong)
	if explicitSession == "" {
		explicitSession = strings.TrimSpace(*sessionShort)
	}
	message := *msgLong
	if message == "" {
		message = *msgShort
	}

	rem := fs.Args()
	if len(rem) > 2 {
		return fmt.Errorf("usage: mplex state [working|needs_input|idle|clear] [session] [-m message] [--clear-on-input] [-q] [--json]")
	}

	// Inspect mode: `mplex state [-s session] [--json]`
	if len(rem) == 0 {
		target := explicitSession
		usedEnv := false
		if target == "" {
			target = os.Getenv("MPLEX_SESSION_ID")
			usedEnv = true
		}
		if target == "" {
			if quiet {
				return nil
			}
			return fmt.Errorf("not inside an mplex session (pass --session <name> or -q)")
		}
		rc, err := client.Dial(socketPath, nil)
		if err != nil {
			if usedEnv && quiet {
				return nil
			}
			return fmt.Errorf("daemon not running: %w", err)
		}
		defer rc.Close()

		sessions, err := rc.List()
		if err != nil {
			if usedEnv && quiet {
				return nil
			}
			return err
		}
		for _, s := range sessions {
			if s.ID == target || s.Name == target {
				if *jsonOut {
					return writeJSON(s)
				}
				if !quiet {
					label := s.State
					if label == "" {
						label = "none"
					}
					if s.StateMessage != "" {
						fmt.Printf("%s: %s\n", label, s.StateMessage)
					} else {
						fmt.Println(label)
					}
				}
				return nil
			}
		}
		if usedEnv && quiet {
			return nil
		}
		return fmt.Errorf("session %q not found", target)
	}

	// Set / clear mode: validate state first so typos fail fast even with -q.
	normState, err := protocol.NormalizeSessionState(rem[0])
	if err != nil {
		return err
	}

	target := explicitSession
	if len(rem) == 2 {
		if target != "" {
			return fmt.Errorf("session specified both via --session and positional argument")
		}
		target = strings.TrimSpace(rem[1])
	}
	usedEnv := false
	if target == "" {
		target = os.Getenv("MPLEX_SESSION_ID")
		usedEnv = true
	}
	if target == "" {
		if quiet {
			return nil
		}
		return fmt.Errorf("not inside an mplex session (specify a target session or pass -q to ignore when outside mplex)")
	}

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		if usedEnv && quiet {
			return nil
		}
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	sess, err := rc.SetSessionState(protocol.SetStateReq{
		Target:       target,
		State:        normState,
		Message:      message,
		ClearOnInput: *clearOnInput,
	})
	if err != nil {
		if usedEnv && quiet && !errors.Is(err, client.ErrSessionStateUnsupported) {
			return nil
		}
		return err
	}

	if *jsonOut {
		return writeJSON(sess)
	}
	if !quiet {
		if sess.State == "" {
			fmt.Printf("Cleared state for session %q\n", sess.Name)
		} else if sess.StateMessage != "" {
			fmt.Printf("Set session %q state to %s (%s)\n", sess.Name, sess.State, sess.StateMessage)
		} else {
			fmt.Printf("Set session %q state to %s\n", sess.Name, sess.State)
		}
	}
	return nil
}

func runClientsCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex clients", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	jsonOut := fs.Bool("json", false, "output interactive clients as JSON")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{"socket": true})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		if *jsonOut {
			return writeJSON([]protocol.ClientInfo{})
		}
		fmt.Println("No attached mplex clients.")
		return nil
	}
	defer rc.Close()

	clients, err := rc.ListClients()
	if err != nil {
		return err
	}
	if *jsonOut {
		if clients == nil {
			clients = []protocol.ClientInfo{}
		}
		return writeJSON(clients)
	}
	if len(clients) == 0 {
		fmt.Println("No attached mplex clients.")
		return nil
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "CLIENT\tPID\tTERM_PID\tTERM\tTTY\tWINDOW\tSESSIONS\tTITLE\tACTIVE")
	for _, c := range clients {
		cCopy := c
		ttyPath := c.TTY
		if ttyPath == "" {
			ttyPath = "-"
		}
		title := "-"
		if c.Window != nil && c.Window.Title != "" {
			title = c.Window.Title
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			c.ID,
			formatPID(c.PID),
			formatPID(c.TerminalPID),
			formatClientTerm(&cCopy),
			ttyPath,
			formatShortWindowID(&cCopy),
			formatClientSessions(c),
			title,
			formatSince(c.LastActiveAt),
		)
	}
	return tw.Flush()
}

func formatPID(pid int) string {
	if pid <= 0 {
		return "-"
	}
	return strconv.Itoa(pid)
}

func formatClientTerm(c *protocol.ClientInfo) string {
	if c == nil {
		return "-"
	}
	if c.TerminalName != "" {
		return c.TerminalName
	}
	if c.Window != nil {
		if c.Window.TermProgram != "" {
			return c.Window.TermProgram
		}
		if c.Window.Term != "" {
			return c.Window.Term
		}
	}
	return "-"
}

func formatShortWindowID(c *protocol.ClientInfo) string {
	if c == nil || c.Window == nil {
		return "-"
	}
	w := c.Window
	if w.WindowID != "" {
		return w.WindowID
	}
	if len(w.Env) > 0 {
		switch {
		case w.Env["KITTY_WINDOW_ID"] != "":
			return "kitty:" + w.Env["KITTY_WINDOW_ID"]
		case w.Env["WEZTERM_PANE"] != "":
			return "wezterm:" + w.Env["WEZTERM_PANE"]
		case w.Env["ITERM_SESSION_ID"] != "":
			return "iterm:" + w.Env["ITERM_SESSION_ID"]
		case w.Env["ALACRITTY_WINDOW_ID"] != "":
			return "alacritty:" + w.Env["ALACRITTY_WINDOW_ID"]
		case w.Env["TERM_SESSION_ID"] != "":
			return "term:" + w.Env["TERM_SESSION_ID"]
		case w.Env["KONSOLE_DBUS_WINDOW"] != "":
			return "konsole:" + w.Env["KONSOLE_DBUS_WINDOW"]
		case w.Env["GNOME_TERMINAL_SCREEN"] != "":
			return "gnome:" + filepath.Base(w.Env["GNOME_TERMINAL_SCREEN"])
		case w.Env["WT_SESSION"] != "":
			return "wt:" + w.Env["WT_SESSION"]
		case w.Env["TMUX_PANE"] != "":
			return "tmux:" + w.Env["TMUX_PANE"]
		case w.Env["ZELLIJ_PANE_ID"] != "":
			return "zellij:" + w.Env["ZELLIJ_PANE_ID"]
		}
	}
	if w.WaylandDisplay != "" {
		return w.WaylandDisplay
	}
	if w.Display != "" {
		return w.Display
	}
	return "-"
}

func formatClientSessions(c protocol.ClientInfo) string {
	if len(c.SessionIDs) == 0 {
		if c.SessionName != "" {
			return c.SessionName
		}
		if c.SessionID != "" {
			return c.SessionID
		}
		return "-"
	}
	if len(c.SessionIDs) == 1 {
		if len(c.SessionNames) > 0 && c.SessionNames[0] != "" {
			return c.SessionNames[0]
		}
		if c.SessionName != "" {
			return c.SessionName
		}
		return c.SessionIDs[0]
	}
	parts := make([]string, 0, len(c.SessionIDs))
	for i, id := range c.SessionIDs {
		label := id
		if i < len(c.SessionNames) && c.SessionNames[i] != "" {
			label = c.SessionNames[i]
		}
		if id == c.FocusedSessionID {
			label += "*"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func runNewCmd(eff effectiveConfig, nested bool, args []string) error {
	socketPath := eff.Socket
	keySpec := eff.Key
	namingMode := eff.Naming
	scrollback := eff.Scrollback
	replayLines := eff.ReplayLines
	windowTitle := eff.WindowTitle

	fs := flag.NewFlagSet("mplex new", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	fs.StringVar(&keySpec, "key", keySpec, "switcher trigger key")
	fs.StringVar(&namingMode, "naming", namingMode, "default session naming mode (cwd or numeric)")
	fs.BoolVar(&windowTitle, "window-title", windowTitle, "tag outer terminal window title with [session] name")
	detached := fs.Bool("d", false, "create session detached without attaching")
	cwd := fs.String("c", "", "starting directory for the new session")
	rowsFlag := fs.Int("rows", 0, "initial terminal height in rows for detached sessions (0 = auto/24)")
	colsFlag := fs.Int("cols", 0, "initial terminal width in columns for detached sessions (0 = auto/80)")
	jsonOut := fs.Bool("json", false, "create detached and output session metadata as JSON")

	// Allow flags both before and after the session name (up to "--"), e.g.:
	//   mplex new build -d -c ~/proj -- make watch
	parseArgs, afterDash := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"key":    true,
		"naming": true,
		"c":      true,
		"rows":   true,
		"cols":   true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	if *rowsFlag < 0 || *colsFlag < 0 || *rowsFlag > 65535 || *colsFlag > 65535 {
		return fmt.Errorf("--rows and --cols must be between 0 and 65535")
	}
	eff.Key = keySpec
	var err error
	namingMode, err = normalizeNamingMode(namingMode)
	if err != nil {
		return err
	}

	var name string
	var cmdArgs []string
	rem := fs.Args()
	if len(rem) > 0 {
		name = rem[0]
		if len(rem) > 1 && len(afterDash) == 0 {
			cmdArgs = rem[1:]
		}
	}
	if len(afterDash) > 0 {
		cmdArgs = afterDash
	}

	startDir := *cwd
	if startDir == "" {
		startDir, _ = os.Getwd()
	}

	if *detached || *jsonOut {
		rc, err := client.DialOrStart(socketPath, nil)
		if err != nil {
			return err
		}
		defer rc.Close()

		sz := detectWinSize()
		if *rowsFlag > 0 {
			sz.Rows = uint16(*rowsFlag)
		}
		if *colsFlag > 0 {
			sz.Cols = uint16(*colsFlag)
		}
		sess, err := rc.Create(protocol.CreateReq{
			Name:       name,
			Cwd:        startDir,
			Shell:      os.Getenv("SHELL"),
			Cmd:        cmdArgs,
			Env:        os.Environ(),
			Size:       sz,
			Scrollback: scrollback,
			NamingMode: namingMode,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSON(sess)
		}
		fmt.Printf("Created session %q (id=%s)\n", sess.Name, sess.ID)
		return nil
	}

	// Inside an existing mplex session on the same socket, create the new session
	// and switch the outer client directly instead of accidentally nesting mplex.
	if !nested && os.Getenv("MPLEX_SESSION") != "" && os.Getenv("MPLEX_SOCKET") == socketPath {
		rc, err := client.Dial(socketPath, nil)
		if err != nil {
			return fmt.Errorf("daemon not running: %w", err)
		}
		defer rc.Close()

		sz := detectWinSize()
		sess, err := rc.Create(protocol.CreateReq{
			Name:       name,
			Cwd:        startDir,
			Shell:      os.Getenv("SHELL"),
			Cmd:        cmdArgs,
			Env:        os.Environ(),
			Size:       sz,
			Scrollback: scrollback,
			NamingMode: namingMode,
		})
		if err != nil {
			return err
		}
		_, err = rc.SwitchSession("", os.Getenv("MPLEX_SESSION_ID"), sess.ID)
		return err
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("mplex new without -d requires a TTY (pass -d to create a detached session)")
	}
	maybePromptUpdateAndReexec(socketPath)

	hs, err := buildHotkeySet(eff)
	if err != nil {
		return err
	}
	return client.RunInteractive(client.Options{
		SocketPath:    socketPath,
		Trigger:       hs.Switcher,
		Hotkeys:       hs,
		CreateName:    name,
		CreateCwd:     startDir,
		CreateCmd:     cmdArgs,
		Scrollback:    scrollback,
		ReplayLines:   replayLines,
		WindowTitle:   windowTitle,
		NamingMode:    namingMode,
		ClientVersion: currentVersion(),
	})
}

func runAttachCmd(eff effectiveConfig, nested bool, args []string) error {
	socketPath := eff.Socket
	keySpec := eff.Key
	namingMode := eff.Naming
	scrollback := eff.Scrollback
	replayLines := eff.ReplayLines
	windowTitle := eff.WindowTitle

	fs := flag.NewFlagSet("mplex attach", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	fs.StringVar(&keySpec, "key", keySpec, "switcher trigger key")
	fs.BoolVar(&windowTitle, "window-title", windowTitle, "tag outer terminal window title with [session] name")
	create := fs.Bool("create", false, "create the session if it does not exist")
	pick := fs.Bool("pick", false, "open session switcher")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"key":    true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	eff.Socket = socketPath
	eff.Key = keySpec
	eff.WindowTitle = windowTitle

	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	}

	// Inside an existing mplex session on the same socket, switch the outer client
	// directly instead of nesting mplex inside mplex.
	if !nested && os.Getenv("MPLEX_SESSION") != "" && os.Getenv("MPLEX_SOCKET") == socketPath {
		if *pick || target == "" {
			return runSwitchCmd(eff, nil)
		}
		return switchInsideMplex(socketPath, target, *create, scrollback, namingMode)
	}

	maybePromptUpdateAndReexec(socketPath)

	hs, err := buildHotkeySet(eff)
	if err != nil {
		return err
	}

	return client.RunInteractive(client.Options{
		SocketPath:      socketPath,
		Trigger:         hs.Switcher,
		Hotkeys:         hs,
		InitialTarget:   target,
		CreateIfMissing: *create,
		OpenPicker:      *pick,
		Scrollback:      scrollback,
		ReplayLines:     replayLines,
		WindowTitle:     windowTitle,
		NamingMode:      namingMode,
		ClientVersion:   currentVersion(),
	})
}

func switchInsideMplex(socketPath, target string, createIfMissing bool, scrollback int, namingMode string) error {
	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	_, err = rc.SwitchSession("", os.Getenv("MPLEX_SESSION_ID"), target)
	if err == nil {
		return nil
	}
	if createIfMissing && strings.Contains(err.Error(), "not found") {
		wd, _ := os.Getwd()
		sess, createErr := rc.Create(protocol.CreateReq{
			Name:       target,
			Cwd:        wd,
			Shell:      os.Getenv("SHELL"),
			Env:        os.Environ(),
			Size:       detectWinSize(),
			Scrollback: scrollback,
			NamingMode: namingMode,
		})
		if createErr != nil {
			return createErr
		}
		_, err = rc.SwitchSession("", os.Getenv("MPLEX_SESSION_ID"), sess.ID)
		return err
	}
	return err
}

func runSwitchCmd(eff effectiveConfig, args []string) error {
	socketPath := eff.Socket
	namingMode := eff.Naming
	scrollback := eff.Scrollback
	replayLines := eff.ReplayLines
	windowTitle := eff.WindowTitle

	fs := flag.NewFlagSet("mplex switch", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	fs.BoolVar(&windowTitle, "window-title", windowTitle, "tag outer terminal window title with [session] name")
	clientID := fs.String("client", "", "specific client ID to target")
	jsonOut := fs.Bool("json", false, "output result as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"client": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	}

	// `mplex switch -` jumps back and forth to the previous session (like `cd -`).
	if target == "-" {
		return sendInteractiveAction(socketPath, *clientID, "last", "", false, *jsonOut)
	}

	// First try out-of-band switch / switcher trigger on an already attached interactive client!
	if rc, err := client.Dial(socketPath, nil); err == nil {
		if target != "" {
			resp, swErr := rc.SwitchSession(*clientID, os.Getenv("MPLEX_SESSION_ID"), target)
			_ = rc.Close()
			if swErr == nil {
				if *jsonOut {
					return writeJSON(map[string]any{
						"switched": true,
						"client":   resp.Client,
						"session":  resp.Session,
					})
				}
				if resp.Session != nil {
					fmt.Printf("Switched to session %q\n", resp.Session.Name)
				}
				return nil
			}
			// If the requested session doesn't exist, surface that error directly instead of falling back.
			if !strings.Contains(swErr.Error(), "no active interactive client") {
				return swErr
			}
			if *jsonOut || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
				return swErr
			}
		} else {
			trErr := rc.TriggerSwitcher(*clientID, os.Getenv("MPLEX_SESSION_ID"))
			_ = rc.Close()
			if trErr == nil {
				if *jsonOut {
					return writeJSON(map[string]any{"triggered": true})
				}
				return nil
			}
			if *jsonOut || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
				return trErr
			}
		}
	} else if *jsonOut || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("daemon not running: %w", err)
	}

	// If no interactive client is attached yet (and we have a TTY), start one!
	maybePromptUpdateAndReexec(socketPath)
	hs, err := buildHotkeySet(eff)
	if err != nil {
		return err
	}
	if target != "" {
		return client.RunInteractive(client.Options{
			SocketPath:    socketPath,
			Trigger:       hs.Switcher,
			Hotkeys:       hs,
			InitialTarget: target,
			Scrollback:    scrollback,
			ReplayLines:   replayLines,
			WindowTitle:   windowTitle,
			NamingMode:    namingMode,
			ClientVersion: currentVersion(),
		})
	}
	return client.RunInteractive(client.Options{
		SocketPath:    socketPath,
		Trigger:       hs.Switcher,
		Hotkeys:       hs,
		OpenPicker:    true,
		Scrollback:    scrollback,
		ReplayLines:   replayLines,
		WindowTitle:   windowTitle,
		NamingMode:    namingMode,
		ClientVersion: currentVersion(),
	})
}

func sendInteractiveAction(socketPath, clientID, action, target string, createNew, jsonOut bool) error {
	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	resp, err := rc.SendClientAction(protocol.ClientActionReq{
		ClientID:  clientID,
		SessionID: os.Getenv("MPLEX_SESSION_ID"),
		Action:    action,
		Target:    target,
		CreateNew: createNew,
	})
	if err != nil {
		return err
	}
	if jsonOut {
		return writeJSON(map[string]any{
			"ok":     true,
			"client": resp.Client,
			"action": action,
			"target": target,
		})
	}
	return nil
}

func runLastCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex last", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	clientID := fs.String("client", "", "specific client ID to target")
	jsonOut := fs.Bool("json", false, "output result as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"client": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	return sendInteractiveAction(socketPath, *clientID, "last", "", false, *jsonOut)
}

func runSplitCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex split", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	clientID := fs.String("client", "", "specific client ID to target")
	vertShort := fs.Bool("v", false, "split vertically side-by-side (default)")
	vertLong := fs.Bool("vertical", false, "split vertically side-by-side (default)")
	horizShort := fs.Bool("h", false, "split horizontally top/bottom")
	horizLong := fs.Bool("horizontal", false, "split horizontally top/bottom")
	createNew := fs.Bool("new", false, "create a fresh session immediately instead of opening the session picker")
	jsonOut := fs.Bool("json", false, "output result as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"client": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	action := "split-v"
	if (*horizShort || *horizLong) && !(*vertShort || *vertLong) {
		action = "split-h"
	}
	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	return sendInteractiveAction(socketPath, *clientID, action, target, *createNew, *jsonOut)
}

func runUnsplitCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex unsplit", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	clientID := fs.String("client", "", "specific client ID to target")
	jsonOut := fs.Bool("json", false, "output result as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"client": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	return sendInteractiveAction(socketPath, *clientID, "unsplit", "", false, *jsonOut)
}

func runFocusCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex focus", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	clientID := fs.String("client", "", "specific client ID to target")
	jsonOut := fs.Bool("json", false, "output result as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"client": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	dir := "next"
	if fs.NArg() > 0 {
		dir = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	switch dir {
	case "left", "right", "up", "down", "next", "prev", "l", "r", "u", "d", "n", "p":
	default:
		return fmt.Errorf("invalid focus direction %q (expected left, right, up, down, next, or prev)", dir)
	}
	return sendInteractiveAction(socketPath, *clientID, "focus", dir, false, *jsonOut)
}

func runCaptureCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex capture", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	lines := fs.Int("lines", 0, "limit output to the last N lines (0 = all)")
	scrollback := fs.Bool("scrollback", false, "include scrollback history before the visible screen")
	history := fs.Bool("history", false, "include scrollback/screen history before streaming live output (with -f)")
	ansi := fs.Bool("ansi", false, "preserve ANSI color/style escape sequences")
	rawWrap := fs.Bool("raw-wrap", false, "keep raw terminal row breaks instead of joining soft-wrapped lines")
	jsonOut := fs.Bool("json", false, "output captured screen and session metadata as JSON")
	followShort := fs.Bool("f", false, "stream live session output continuously (read-only)")
	followLong := fs.Bool("follow", false, "stream live session output continuously (read-only)")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"lines":  true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	} else if envID := os.Getenv("MPLEX_SESSION_ID"); envID != "" {
		target = envID
	}
	if target == "" {
		return fmt.Errorf("usage: mplex capture <session> [--lines N] [--scrollback] [--ansi] [--follow|-f] [--json]")
	}

	if *followShort || *followLong {
		if *jsonOut {
			return fmt.Errorf("--json cannot be combined with --follow")
		}
		return followSession(socketPath, target, *scrollback || *history || *lines > 0, *lines)
	}

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	resp, err := rc.Capture(protocol.CaptureReq{
		Target:            target,
		Lines:             *lines,
		IncludeScrollback: *scrollback || *history,
		ANSI:              *ansi,
		RawWrap:           *rawWrap,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		if resp.Lines == nil {
			resp.Lines = []string{}
		}
		return writeJSON(resp)
	}
	if resp.Text != "" {
		fmt.Println(resp.Text)
	}
	return nil
}

func runFollowCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex follow", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	history := fs.Bool("history", false, "print existing screen/scrollback history before streaming live bytes")
	lines := fs.Int("lines", 0, "limit initial history snapshot to the last N lines (implies --history when > 0)")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"lines":  true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	} else if envID := os.Getenv("MPLEX_SESSION_ID"); envID != "" {
		target = envID
	}
	if target == "" {
		return fmt.Errorf("usage: mplex follow <session> [--history] [--lines N]")
	}

	return followSession(socketPath, target, *history || *lines > 0, *lines)
}

func followSession(socketPath, target string, includeHistory bool, lines int) error {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	first := true
	for {
		rc, err := client.Dial(socketPath, os.Stdout)
		if err != nil {
			return fmt.Errorf("daemon not running: %w", err)
		}

		if _, err := rc.Follow(protocol.FollowReq{
			Target:         target,
			IncludeHistory: first && includeHistory,
			Lines:          lines,
		}); err != nil {
			_ = rc.Close()
			return err
		}
		first = false

		reloading := false
		select {
		case <-sigCh:
			_ = rc.Close()
			return nil
		case <-rc.SessionExitedCh:
			_ = rc.Close()
			return nil
		case <-rc.ReloadingCh:
			reloading = true
		case <-rc.Done():
			reloading = rc.IsReloading()
		}

		if !reloading {
			_ = rc.Close()
			return nil
		}

		// Wait for old daemon execve to close the socket, then reconnect seamlessly.
		select {
		case <-rc.Done():
		case <-sigCh:
			_ = rc.Close()
			return nil
		case <-time.After(1500 * time.Millisecond):
		}
		_ = rc.Close()

		deadline := time.Now().Add(5 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			select {
			case <-sigCh:
				return nil
			default:
			}
			probe, dialErr := client.Dial(socketPath, nil)
			if dialErr == nil {
				_ = probe.Close()
				ready = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !ready {
			return fmt.Errorf("daemon disconnected during live reload")
		}
	}
}

func runWaitCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex wait", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	match := fs.String("match", "", "wait until captured text matches this regular expression")
	idle := fs.Duration("idle", 0, "wait until session has no new activity for this duration (e.g. 2s)")
	exit := fs.Bool("exit", false, "wait until session exits")
	scrollback := fs.Bool("scrollback", false, "include scrollback history when checking --match")
	timeout := fs.Duration("timeout", client.DefaultWaitTimeout, "maximum duration to wait")
	jsonOut := fs.Bool("json", false, "output structured wait result as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket":  true,
		"match":   true,
		"idle":    true,
		"timeout": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	} else if envID := os.Getenv("MPLEX_SESSION_ID"); envID != "" {
		target = envID
	}
	if target == "" {
		return fmt.Errorf("usage: mplex wait <session> [--match <regex>] [--idle <duration>] [--exit] [--scrollback] [--timeout <duration>] [--json]")
	}
	if *idle < 0 {
		return fmt.Errorf("--idle must be a positive duration")
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be a positive duration")
	}
	if *match == "" && *idle == 0 && !*exit {
		return fmt.Errorf("usage: mplex wait <session> requires at least one condition (--match, --idle, or --exit)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		if *exit {
			res := client.WaitResult{
				Matched: true,
				Reason:  "exit",
			}
			if *jsonOut {
				return writeJSON(res)
			}
			fmt.Printf("Session %q exited\n", target)
			return nil
		}
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	res, err := client.Wait(ctx, rc, client.WaitOptions{
		Target:            target,
		Match:             *match,
		Idle:              *idle,
		Exit:              *exit,
		IncludeScrollback: *scrollback,
		Timeout:           *timeout,
	})
	if err != nil {
		if *jsonOut && errors.Is(err, client.ErrWaitTimeout) {
			_ = writeJSON(res)
		}
		return err
	}

	if *jsonOut {
		return writeJSON(res)
	}
	switch res.Reason {
	case "match":
		if res.MatchLine != "" {
			fmt.Println(res.MatchLine)
		}
	case "idle":
		name := target
		if res.Session != nil && res.Session.Name != "" {
			name = res.Session.Name
		}
		fmt.Printf("Session %q is idle\n", name)
	case "exit":
		name := target
		if res.Session != nil && res.Session.Name != "" {
			name = res.Session.Name
		}
		fmt.Printf("Session %q exited\n", name)
	}
	return nil
}

func runMCPCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex mcp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{"socket": true})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := mcp.NewServer(mcp.Options{
		SocketPath: socketPath,
		Version:    currentVersion(),
		ErrOut:     os.Stderr,
		Scrollback: envInt("MPLEX_SCROLLBACK", 10000),
	})
	return srv.ServeContext(ctx, os.Stdin, os.Stdout)
}

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

type optionalUint64Flag struct {
	set bool
	val uint64
}

func (f *optionalUint64Flag) String() string {
	if !f.set {
		return ""
	}
	return strconv.FormatUint(f.val, 10)
}

func (f *optionalUint64Flag) Set(s string) error {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return fmt.Errorf("invalid generation %q: must be a non-negative integer", s)
	}
	f.val = v
	f.set = true
	return nil
}

type optionalDurationFlag struct {
	set bool
	val time.Duration
}

func (f *optionalDurationFlag) String() string {
	if !f.set {
		return ""
	}
	return f.val.String()
}

func (f *optionalDurationFlag) Set(s string) error {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	if d < 0 {
		return fmt.Errorf("duration must be non-negative")
	}
	f.val = d
	f.set = true
	return nil
}

// reorderSendFlagsBeforeDash extracts only recognized `mplex send` flags (plus
// unknown flags appearing *before* the target session) so hyphenated literal
// arguments after the target session (e.g. `mplex send api ls -la --enter`)
// pass through as text instead of causing flag parse errors.
func reorderSendFlagsBeforeDash(args []string, boolFlags, valueFlags map[string]bool) (reordered []string, afterDash []string) {
	before := args
	for i, a := range args {
		if a == "--" {
			before = args[:i]
			afterDash = args[i+1:]
			break
		}
	}
	var flags, pos []string
	for i := 0; i < len(before); i++ {
		a := before[i]
		if strings.HasPrefix(a, "-") && a != "-" {
			name := strings.TrimLeft(a, "-")
			hasEq := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
				hasEq = true
			}
			if boolFlags[name] {
				flags = append(flags, a)
				continue
			}
			if valueFlags[name] {
				flags = append(flags, a)
				if !hasEq && i+1 < len(before) {
					i++
					flags = append(flags, before[i])
				}
				continue
			}
			if len(pos) == 0 {
				// Keep unknown leading flags before the target session so FlagSet reports them.
				flags = append(flags, a)
				continue
			}
		}
		pos = append(pos, a)
	}
	return append(flags, pos...), afterDash
}

func runSendCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex send", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	enter := fs.Bool("enter", false, "press Enter after the input (paced separately so TUIs do not treat it as a paste burst)")
	paste := fs.Bool("paste", false, "wrap text in bracketed paste when the target session has bracketed paste (?2004h) enabled")
	readStdin := fs.Bool("stdin", false, "read raw input bytes from stdin")
	jsonOut := fs.Bool("json", false, "output send result as JSON")
	var preKeys multiStringFlag
	fs.Var(&preKeys, "pre-key", "special key to send before text (repeatable: esc, ctrl-u, ...)")
	var keys multiStringFlag
	fs.Var(&keys, "key", "special key to send after text (repeatable: enter, shift-enter, shift-tab, ctrl-c, esc, up, down, f1, ...)")
	var ifGen optionalUint64Flag
	fs.Var(&ifGen, "if-generation", "only write if the session's generation equals N (fails if it changed)")
	var enterDelay optionalDurationFlag
	fs.Var(&enterDelay, "enter-delay", "delay between text and trailing --enter (default 35ms; 0s disables pacing)")

	parseArgs, afterDash := reorderSendFlagsBeforeDash(args,
		map[string]bool{
			"enter": true,
			"paste": true,
			"stdin": true,
			"json":  true,
			"h":     true,
			"help":  true,
		},
		map[string]bool{
			"socket":        true,
			"pre-key":       true,
			"key":           true,
			"if-generation": true,
			"enter-delay":   true,
		},
	)
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	rem := fs.Args()
	if len(rem) == 0 {
		return fmt.Errorf("usage: mplex send <session> [text...] [--pre-key <key>] [--key <key>] [--paste] [--enter] [--enter-delay <dur>] [--stdin] [--if-generation N] [--json]")
	}
	target := rem[0]
	textParts := append([]string{}, rem[1:]...)
	if len(afterDash) > 0 {
		textParts = append(textParts, afterDash...)
	}

	// Validate key names early before dialing the daemon.
	for _, ks := range preKeys {
		if _, err := client.ParseSendKey(ks); err != nil {
			return err
		}
	}
	for _, ks := range keys {
		if _, err := client.ParseSendKey(ks); err != nil {
			return err
		}
	}

	var stdinData []byte
	if *readStdin {
		var err error
		stdinData, err = io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
	}
	text := strings.Join(textParts, " ")
	if *paste && len(stdinData) > 0 && text == "" {
		// Allow `echo ... | mplex send s --stdin --paste` to bracketed-paste stdin text.
		text = string(stdinData)
		stdinData = nil
	}

	if len(stdinData) == 0 && text == "" && len(preKeys) == 0 && len(keys) == 0 && !*enter {
		return fmt.Errorf("nothing to send (provide text, --enter, --pre-key, --key, or --stdin)")
	}

	req := protocol.SendReq{
		Target:  target,
		Data:    stdinData,
		PreKeys: preKeys,
		Text:    text,
		Keys:    keys,
		Enter:   *enter,
		Paste:   *paste,
	}
	if enterDelay.set {
		ms := int(enterDelay.val / time.Millisecond)
		req.EnterDelayMs = &ms
	}
	if ifGen.set {
		gen := ifGen.val
		req.IfGeneration = &gen
	}

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	resp, err := rc.SendInput(req)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(resp)
	}
	fmt.Printf("Sent %d bytes to session %q\n", resp.Bytes, resp.Session.Name)
	return nil
}

func runUpdateCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex update", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	checkOnly := fs.Bool("check", false, "check if a newer release is available without installing")
	yes := fs.Bool("y", false, "upgrade without prompting for confirmation")
	yesLong := fs.Bool("yes", false, "upgrade without prompting for confirmation")
	force := fs.Bool("force", false, "install latest release even if already up to date")
	jsonOut := fs.Bool("json", false, "output update check result as JSON (with --check)")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{"socket": true})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	cur := currentVersion()
	cfg := updater.Config{
		CurrentVersion: cur,
		CheckTimeout:   10 * time.Second,
	}

	res, _, err := updater.Check(context.Background(), cfg, true)
	if err != nil {
		return fmt.Errorf("check for updates: %w", err)
	}

	isRelease := updater.IsReleaseVersion(cur)
	hasUpdate := !isRelease || updater.IsNewer(cur, res.LatestVersion)

	if *checkOnly {
		if *jsonOut {
			return writeJSON(map[string]any{
				"current_version":  cur,
				"latest_version":   res.LatestVersion,
				"update_available": hasUpdate,
				"release_url":      res.Release.ReleaseURL,
			})
		}
		if hasUpdate {
			fmt.Printf("Update available: %s -> %s\n", cur, res.LatestVersion)
			if res.Release.ReleaseURL != "" {
				fmt.Printf("Release: %s\n", res.Release.ReleaseURL)
			}
		} else {
			fmt.Printf("mplex is up to date (%s).\n", cur)
		}
		return nil
	}

	if !hasUpdate && !*force {
		if *jsonOut {
			return writeJSON(map[string]any{
				"current_version":  cur,
				"latest_version":   res.LatestVersion,
				"update_available": false,
				"upgraded":         false,
			})
		}
		fmt.Printf("mplex is already up to date (%s).\n", cur)
		return nil
	}

	if !*yes && !*yesLong {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return fmt.Errorf("mplex %s is available (current: %s); pass --yes to upgrade non-interactively", res.LatestVersion, cur)
		}
		fmt.Printf("mplex %s is available (current: %s).\n", res.LatestVersion, cur)
		if res.Release.ReleaseURL != "" {
			fmt.Printf("Release notes: %s\n", res.Release.ReleaseURL)
		}
		fmt.Print("Upgrade now? [y/N] ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		ans := strings.TrimSpace(strings.ToLower(line))
		if ans != "y" && ans != "yes" {
			fmt.Println("Upgrade canceled.")
			return nil
		}
	}

	if !*jsonOut {
		fmt.Printf("Downloading mplex %s...\n", res.LatestVersion)
	}
	target, err := updater.Upgrade(context.Background(), cfg, res.Release)
	if err != nil {
		return err
	}
	if *jsonOut {
		payload := map[string]any{
			"current_version": cur,
			"latest_version":  res.LatestVersion,
			"upgraded":        true,
			"target_path":     target,
		}
		if daemonRes, dErr := liveUpgradeDaemon(socketPath, target); dErr == nil {
			payload["daemon_upgraded"] = true
			payload["daemon_from_version"] = daemonRes.FromVersion
			payload["daemon_to_version"] = daemonRes.ToVersion
			payload["daemon_sessions"] = daemonRes.Sessions
		} else if !errors.Is(dErr, errDaemonNotRunning) {
			payload["daemon_upgraded"] = false
			payload["daemon_upgrade_error"] = dErr.Error()
		}
		return writeJSON(payload)
	}
	fmt.Printf("Upgraded mplex to %s (%s)\n", res.LatestVersion, target)
	if hint := updater.MacOSQuarantineHint(runtime.GOOS, target); hint != "" {
		fmt.Println(hint)
	}
	upgradeOrNotifyRunningDaemon(socketPath, target, os.Stdout)
	return nil
}

var (
	errDaemonNotRunning     = errors.New("daemon not running")
	errLiveUpgradeUnsupported = errors.New("running daemon predates live upgrade")
)

type liveUpgradeResult struct {
	Upgraded    bool   `json:"upgraded"`
	FromVersion string `json:"from_version,omitempty"`
	ToVersion   string `json:"to_version,omitempty"`
	BinaryPath  string `json:"binary_path,omitempty"`
	Sessions    int    `json:"sessions"`
}

func runReloadCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex reload", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	binaryPath := fs.String("binary", "", "path to mplex binary to exec into (defaults to current mplex executable)")
	jsonOut := fs.Bool("json", false, "output reload result as JSON")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"binary": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	res, err := liveUpgradeDaemon(socketPath, *binaryPath)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(res)
	}
	from := res.FromVersion
	if from == "" {
		from = "unknown"
	}
	to := res.ToVersion
	if to == "" {
		to = "unknown"
	}
	sessWord := "sessions"
	if res.Sessions == 1 {
		sessWord = "session"
	}
	fmt.Printf("Upgraded mplex daemon live: %s -> %s (%d %s preserved)\n", from, to, res.Sessions, sessWord)
	return nil
}

func liveUpgradeDaemon(socketPath, binaryPath string) (liveUpgradeResult, error) {
	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return liveUpgradeResult{}, fmt.Errorf("%w: %v", errDaemonNotRunning, err)
	}

	helloResp, err := rc.Hello(protocol.HelloReq{Interactive: false})
	if err != nil {
		_ = rc.Close()
		return liveUpgradeResult{}, fmt.Errorf("daemon handshake failed: %w", err)
	}
	if !helloResp.SupportsLiveUpgrade {
		_ = rc.Close()
		ver := helloResp.DaemonVersion
		if ver == "" {
			ver = "< v0.6.0"
		}
		return liveUpgradeResult{}, fmt.Errorf("%w (%s); restart the daemon once to enable future live upgrades", errLiveUpgradeUnsupported, ver)
	}

	targetBin := strings.TrimSpace(binaryPath)
	if targetBin == "" {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			_ = rc.Close()
			return liveUpgradeResult{}, fmt.Errorf("locate mplex executable: %w", exeErr)
		}
		targetBin = strings.TrimSuffix(exe, " (deleted)")
	}

	upResp, err := rc.UpgradeDaemon(targetBin)
	if err != nil {
		_ = rc.Close()
		return liveUpgradeResult{}, err
	}

	// Wait for the old daemon to exec (which closes this connection via FD_CLOEXEC)
	// before dialing the newly exec'd daemon to confirm its version.
	select {
	case <-rc.Done():
	case <-time.After(2 * time.Second):
	}
	_ = rc.Close()

	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		newRC, dialErr := client.Dial(socketPath, nil)
		if dialErr != nil {
			lastErr = dialErr
			time.Sleep(20 * time.Millisecond)
			continue
		}
		newHello, helloErr := newRC.Hello(protocol.HelloReq{Interactive: false})
		_ = newRC.Close()
		if helloErr != nil {
			lastErr = helloErr
			time.Sleep(20 * time.Millisecond)
			continue
		}
		return liveUpgradeResult{
			Upgraded:    true,
			FromVersion: upResp.FromVersion,
			ToVersion:   newHello.DaemonVersion,
			BinaryPath:  upResp.BinaryPath,
			Sessions:    upResp.Sessions,
		}, nil
	}
	return liveUpgradeResult{}, fmt.Errorf("timed out waiting for upgraded daemon to come back: %w", lastErr)
}

func writeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func maybePromptUpdateAndReexec(socketPath string) {
	if !term.IsTerminal(int(os.Stdin.Fd())) ||
		!term.IsTerminal(int(os.Stdout.Fd())) ||
		!term.IsTerminal(int(os.Stderr.Fd())) {
		return
	}
	if !autoUpdateEnabled() {
		return
	}
	cfg := updater.Config{
		CurrentVersion: currentVersion(),
	}
	pr, err := updater.PromptIfAvailable(context.Background(), cfg, os.Stdin, os.Stderr)
	if err != nil || !pr.Upgraded || pr.TargetPath == "" {
		return
	}
	upgradeOrNotifyRunningDaemon(socketPath, pr.TargetPath, os.Stderr)
	env := append(os.Environ(), "MPLEX_SKIP_UPDATE_ONCE=1")
	if execErr := syscall.Exec(pr.TargetPath, os.Args, env); execErr != nil {
		fmt.Fprintf(os.Stderr, "mplex: could not relaunch upgraded binary (%v); continuing with current version.\n", execErr)
		if hint := updater.MacOSQuarantineHint(runtime.GOOS, pr.TargetPath); hint != "" {
			fmt.Fprintln(os.Stderr, hint)
		}
	}
}

func upgradeOrNotifyRunningDaemon(socketPath, targetBinary string, out *os.File) {
	res, err := liveUpgradeDaemon(socketPath, targetBinary)
	if err == nil {
		from := res.FromVersion
		if from == "" {
			from = "previous"
		}
		to := res.ToVersion
		if to == "" {
			to = "new"
		}
		sessWord := "sessions"
		if res.Sessions == 1 {
			sessWord = "session"
		}
		fmt.Fprintf(out, "Upgraded running daemon live: %s -> %s (%d %s preserved)\n", from, to, res.Sessions, sessWord)
		return
	}
	if errors.Is(err, errDaemonNotRunning) {
		return
	}
	if errors.Is(err, errLiveUpgradeUnsupported) {
		fmt.Fprintln(out, "Note: running daemon predates live upgrade; existing sessions continue until restarted.")
		return
	}
	fmt.Fprintf(out, "Note: could not live-upgrade running daemon (%v); existing sessions continue on the previous daemon.\n", err)
}

func reorderFlagsBeforeDash(args []string, valueFlags map[string]bool) (reordered []string, afterDash []string) {
	before := args
	for i, a := range args {
		if a == "--" {
			before = args[:i]
			afterDash = args[i+1:]
			break
		}
	}
	var flags, pos []string
	for i := 0; i < len(before); i++ {
		a := before[i]
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				continue
			}
			if valueFlags[name] && i+1 < len(before) {
				i++
				flags = append(flags, before[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...), afterDash
}

func runKillCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex kill", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	all := fs.Bool("all", false, "kill all sessions")
	jsonOut := fs.Bool("json", false, "output result as JSON")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{"socket": true})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	if !*all && fs.NArg() == 0 {
		return fmt.Errorf("usage: mplex kill <session> | mplex kill --all")
	}

	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	target := ""
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	killed, err := rc.Kill(target, *all)
	if err != nil {
		return err
	}
	if *jsonOut {
		if killed == nil {
			killed = []string{}
		}
		return writeJSON(map[string]any{"killed": killed})
	}
	if len(killed) > 0 {
		fmt.Printf("Killed: %s\n", strings.Join(killed, ", "))
	}
	return nil
}

func runRenameCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex rename", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	jsonOut := fs.Bool("json", false, "output renamed session metadata as JSON")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{"socket": true})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: mplex rename <old-name> <new-name>")
	}
	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()

	sess, err := rc.Rename(fs.Arg(0), fs.Arg(1))
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(sess)
	}
	fmt.Printf("Renamed session to %q\n", sess.Name)
	return nil
}

type statusResult struct {
	InSession   bool                  `json:"in_session"`
	SessionName string                `json:"session_name,omitempty"`
	SessionID   string                `json:"session_id,omitempty"`
	Socket      string                `json:"socket,omitempty"`
	Stale       bool                  `json:"stale,omitempty"`
	Session     *protocol.SessionInfo `json:"session,omitempty"`
}

func runStatusCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex status", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	quietShort := fs.Bool("q", false, "suppress output; exit 0 if inside an mplex session, 1 otherwise")
	quietLong := fs.Bool("quiet", false, "suppress output; exit 0 if inside an mplex session, 1 otherwise")
	nameOnly := fs.Bool("name", false, "print only the current session name")
	jsonOut := fs.Bool("json", false, "output session status as JSON")

	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{"socket": true})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	quiet := *quietShort || *quietLong

	envSession := os.Getenv("MPLEX_SESSION")
	envSessionID := os.Getenv("MPLEX_SESSION_ID")
	envSocket := os.Getenv("MPLEX_SOCKET")

	emit := func(res statusResult) error {
		if *jsonOut {
			if err := writeJSON(res); err != nil {
				return err
			}
		} else if !quiet {
			if res.InSession {
				if *nameOnly {
					fmt.Println(res.SessionName)
				} else {
					fmt.Printf("In mplex session %q (id=%s, socket=%s)\n", res.SessionName, res.SessionID, res.Socket)
				}
			} else if !*nameOnly {
				if res.Stale {
					label := envSession
					if label == "" {
						label = envSessionID
					}
					fmt.Printf("Not in an active mplex session (stale MPLEX_SESSION=%q).\n", label)
				} else {
					fmt.Println("Not in an mplex session.")
				}
			}
		}
		if !res.InSession {
			return silentExitError{code: 1}
		}
		return nil
	}

	if envSession == "" && envSessionID == "" {
		return emit(statusResult{InSession: false})
	}

	targetSock := socketPath
	if targetSock == "" {
		targetSock = envSocket
	}
	if envSocket != "" && targetSock != envSocket {
		return emit(statusResult{InSession: false})
	}

	// Verify against the live daemon and resolve any post-creation session rename.
	rc, err := client.Dial(targetSock, nil)
	if err != nil {
		return emit(statusResult{InSession: false, Stale: true, Socket: targetSock})
	}
	defer rc.Close()

	sessions, err := rc.List()
	if err != nil {
		return emit(statusResult{InSession: false, Stale: true, Socket: targetSock})
	}
	for i := range sessions {
		s := sessions[i]
		if (envSessionID != "" && s.ID == envSessionID) || (envSessionID == "" && envSession != "" && s.Name == envSession) {
			sessCopy := s
			return emit(statusResult{
				InSession:   true,
				SessionName: s.Name,
				SessionID:   s.ID,
				Socket:      targetSock,
				Session:     &sessCopy,
			})
		}
	}

	return emit(statusResult{InSession: false, Stale: true, Socket: targetSock})
}

func runDetachCmd(socketPath string, args []string) error {
	fs := flag.NewFlagSet("mplex detach", flag.ContinueOnError)
	fs.StringVar(&socketPath, "socket", socketPath, "daemon Unix socket path")
	clientID := fs.String("client", "", "client ID to detach")
	jsonOut := fs.Bool("json", false, "output result as JSON")
	parseArgs, _ := reorderFlagsBeforeDash(args, map[string]bool{
		"socket": true,
		"client": true,
	})
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	rc, err := client.Dial(socketPath, nil)
	if err != nil {
		return fmt.Errorf("daemon not running: %w", err)
	}
	defer rc.Close()
	if err := rc.Detach(*clientID, os.Getenv("MPLEX_SESSION_ID")); err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(map[string]any{"detached": true})
	}
	return nil
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func normalizeNamingMode(v string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(v))
	if m == "" {
		return "cwd", nil
	}
	switch m {
	case "cwd", "numeric":
		return m, nil
	default:
		return "", fmt.Errorf("invalid --naming mode %q (expected \"cwd\" or \"numeric\")", v)
	}
}

func formatSince(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < 5*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func printUsage() {
	fmt.Print(`mplex — native-behavior terminal multiplexer with fzf-style session switcher

Usage:
  mplex [flags]                             Start/resume session (opens creation screen if another window is attached)
  mplex <name>                              Attach to session <name>, creating it if needed
  mplex new [name] [-d] [-c dir] [--rows R] [--cols C] [--json]
                                            Create a new session (optionally: -- <cmd...>)
  mplex attach [name] [--create] [--pick]   Attach to an existing session (switches outer window if inside mplex)
  mplex switch [name|-] [--client id] [--json] Open switcher, switch to <name>, or flip to previous (-)
  mplex last [--client id] [--json]            Flip back and forth to the previous session
  mplex split [-v|-h] [name|-] [--new]         Split terminal (opens session picker by default)
  mplex unsplit [--client id] [--json]         Unsplit back to focused pane (keeps other sessions alive)
  mplex focus <left|right|up|down|next|prev>   Move focus between split panes
  mplex list [--state S] [--wide] [--json]  List active sessions (filter by state; --wide adds client/window columns)
  mplex clients [--json]                    List attached interactive terminal windows (PIDs, TTY, window metadata)
  mplex state [working|needs_input|idle|clear] [session] [-m msg] [--clear-on-input] [-q] [--json]
                                            Inspect, mark, or dismiss a session's agent/attention state (defaults to $MPLEX_SESSION_ID)
  mplex status [-q|--name|--json]           Check whether the current shell is inside an mplex session (exits 0 if yes, 1 if no)
  mplex capture <name> [flags]              Read a session's screen/scrollback (--lines, --scrollback, --ansi, -f/--follow, --json)
  mplex follow <name> [flags]               Stream live read-only output from a session (--history, --lines)
  mplex wait <name> [flags]                 Wait for a session condition (--match, --idle, --exit, --scrollback, --timeout, --json)
  mplex send <name> [text...] [flags]       Send input/keys without attaching (--pre-key, --key, --paste, --enter, --enter-delay, --stdin, --if-generation, --json)
  mplex mcp                                 Run built-in stdio MCP server (JSON-RPC 2.0) for LLM/agent integrations
  mplex rename <old> <new> [--json]         Rename a session
  mplex kill <name> | --all [--json]        Kill one or all sessions
  mplex detach [--client id] [--json]       Detach an active client
  mplex save [name] [flags]                 Save sessions to a workspace snapshot (--file, --with-scrollback, --json)
  mplex restore [name] [flags]              Restore sessions from a workspace snapshot (--file, --force, --json)
  mplex config [--path|--init] [--json]     Inspect or initialize config.toml
  mplex completion <fish|zsh|bash>          Print shell completion script
  mplex update [--check] [-y] [--json]      Check GitHub for a newer release and upgrade in place (live-upgrades daemon)
  mplex reload [--binary path] [--json]     Live-upgrade the running daemon in place without closing sessions

Flags & Environment:
  --key <spec>            Switcher trigger key (default: ctrl-\, env: MPLEX_KEY)
                          Examples: ctrl-\, ctrl-space, ctrl-], alt-s, none
                          Use --key=none with terminal hotkeys bound to "mplex switch/last/split/unsplit"
                          for 100% zero-byte keyboard interception.
  --last-key <spec>       Flip to previous session hotkey (default: ctrl-^, env: MPLEX_LAST_KEY)
  --split-v-key <spec>    Vertical split hotkey (default: alt-|, env: MPLEX_SPLIT_V_KEY)
  --split-h-key <spec>    Horizontal split hotkey (default: alt--, env: MPLEX_SPLIT_H_KEY)
  --unsplit-key <spec>    Unsplit hotkey while split (default: alt-z, env: MPLEX_UNSPLIT_KEY)
  --focus-*-key <spec>    Pane focus keys while split (defaults: alt-left/right/up/down)
  --pick                  Open the session switcher immediately on attach
  --socket <path>         Daemon Unix socket path (env: MPLEX_SOCKET)
  --scrollback <lines>    Max scrollback lines tracked per session (default: 10000)
  --replay-lines <lines>  Max scrollback lines replayed on switch (default: 10000)
  --window-title          Tag outer terminal window title with [session] (default: true, env: MPLEX_WINDOW_TITLE)
  --naming <mode>         Default session naming mode: cwd or numeric (default: cwd, env: MPLEX_NAMING)
  MPLEX_CONFIG=<path>     Config file path (default: ~/.config/mplex/config.toml)
  MPLEX_NO_UPDATE_CHECK=1 Disable automatic GitHub release check prompt on startup

Switcher Keys:
  Type to fuzzy-filter    Enter: switch / create     Tab: toggle last session
  Up/Down / Ctrl+P/N      Alt+Enter / Ctrl+O: new    Ctrl+R: rename
  Ctrl+X: delete mode     Ctrl+D / Alt+D: detach     Esc: cancel / quit
  In delete mode: Space/Click: mark · Tab: mark+next · a: all · Enter: delete · Esc: cancel
  Alt/Shift+Up/Down / Ctrl+B/F / Mouse wheel: scroll preview pane
  Press trigger key twice to send the literal key to your session.
`)
}

func detectWinSize() protocol.WinSize {
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		if f != nil && term.IsTerminal(int(f.Fd())) {
			if ws, err := pty.GetsizeFull(f); err == nil && ws.Rows > 0 && ws.Cols > 0 {
				return protocol.WinSize{
					Rows:   ws.Rows,
					Cols:   ws.Cols,
					XPixel: ws.X,
					YPixel: ws.Y,
				}
			}
		}
	}
	return protocol.WinSize{Rows: 24, Cols: 80}
}
