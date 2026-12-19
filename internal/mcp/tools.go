package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/EricWF/mplex/internal/client"
	"github.com/EricWF/mplex/internal/protocol"
)

func (s *Server) toolDefinitions() []ToolDef {
	return []ToolDef{
		{
			Name:        "list_sessions",
			Description: "List all active mplex terminal sessions with their metadata (id, name, pid, fg_pid, fg_command, cwd, title, state, state_message, state_updated_at, clear_on_input, attached status, attached client PID/TTY/window info, scrollback lines, generation, last_active_at).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"state": map[string]any{
						"type":        "string",
						"description": "Optional filter by session state (\"working\", \"needs_input\", \"idle\", or \"clear\"/\"none\" for unset).",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "set_session_state",
			Description: "Mark or dismiss a session's agent/attention state (\"working\", \"needs_input\", \"idle\", or \"clear\") with an optional short message and optional auto-clear on human keyboard input.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Session name or ID to update.",
					},
					"state": map[string]any{
						"type":        "string",
						"description": "Target state: \"working\", \"needs_input\" (or \"needs-input\"), \"idle\", or \"clear\" to dismiss.",
					},
					"message": map[string]any{
						"type":        "string",
						"description": "Optional short human-readable reason or detail (e.g. \"Approve Bash command\").",
					},
					"clear_on_input": map[string]any{
						"type":        "boolean",
						"description": "If true, automatically dismiss the state as soon as a human sends keyboard input to the session.",
					},
				},
				"required":             []string{"target", "state"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "list_clients",
			Description: "List all attached interactive mplex client windows with their process IDs (pid, ppid, terminal_pid, terminal_name), TTY, outer window metadata (window_id, title, term_program, bundle_id, display, wayland_display, terminal/WM env IDs), and displayed sessions.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "create_session",
			Description: "Create a new detached mplex terminal session, automatically starting the daemon if needed.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Optional name for the new session (a unique name is allocated if omitted or already taken).",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional starting working directory for the session.",
					},
					"cmd": map[string]any{
						"type":        "array",
						"description": "Optional command and arguments to run instead of the default login shell (e.g. [\"/bin/sh\", \"-c\", \"npm run dev\"]).",
						"items": map[string]any{
							"type": "string",
						},
					},
					"rows": map[string]any{
						"type":        "integer",
						"description": "Optional initial terminal height in rows (default 24).",
						"minimum":     1,
						"maximum":     65535,
					},
					"cols": map[string]any{
						"type":        "integer",
						"description": "Optional initial terminal width in columns (default 80).",
						"minimum":     1,
						"maximum":     65535,
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "capture_session",
			Description: "Capture the current visible screen (and optionally scrollback history) of a running mplex session as plain text or ANSI-styled lines.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Session name or ID to capture.",
					},
					"lines": map[string]any{
						"type":        "integer",
						"description": "Optional maximum number of trailing lines to return (0 returns all lines).",
						"minimum":     0,
					},
					"scrollback": map[string]any{
						"type":        "boolean",
						"description": "Include scrollback buffer history before the visible screen.",
					},
					"ansi": map[string]any{
						"type":        "boolean",
						"description": "Preserve ANSI color and style escape sequences in output.",
					},
				},
				"required":             []string{"target"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "send_input",
			Description: "Send text and/or mode-aware special keys (enter, shift-enter, alt-enter, tab, shift-tab, esc, ctrl-c, up/down/left/right, opt-*, f1-f12) to a running mplex session without attaching or disrupting the user's window. Automatically adapts keys to active VT modes (DECCKM, Kitty CSI u, modifyOtherKeys) and paces trailing enter separately from text.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Session name or ID to receive the input.",
					},
					"pre_keys": map[string]any{
						"type":        "array",
						"description": "Optional list of special key names to send BEFORE text (e.g. [\"esc\"], [\"ctrl-u\"]).",
						"items": map[string]any{
							"type": "string",
						},
					},
					"text": map[string]any{
						"type":        "string",
						"description": "Literal text to write to the session's PTY.",
					},
					"keys": map[string]any{
						"type":        "array",
						"description": "Optional list of special key names to send AFTER text (e.g. [\"ctrl-c\"], [\"shift-enter\"], [\"shift-tab\"], [\"up\", \"enter\"]).",
						"items": map[string]any{
							"type": "string",
						},
					},
					"paste": map[string]any{
						"type":        "boolean",
						"description": "Wrap text in bracketed paste sequences (\\x1b[200~...\\x1b[201~) when the session has bracketed paste enabled.",
					},
					"enter": map[string]any{
						"type":        "boolean",
						"description": "Press Enter after text and keys (paced separately from preceding text so TUIs submit reliably instead of treating it as a paste burst).",
					},
					"enter_delay_ms": map[string]any{
						"type":        "integer",
						"description": "Optional delay in milliseconds between preceding text and trailing enter (default 35ms; 0 disables delay).",
						"minimum":     0,
						"maximum":     2000,
					},
					"if_generation": map[string]any{
						"type":        "integer",
						"description": "Optional expected session generation from capture_session/list_sessions; refuses to write if the session changed since then.",
						"minimum":     0,
					},
				},
				"required":             []string{"target"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "switch_session",
			Description: "Switch an attached interactive mplex terminal window to display the target session.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Session name or ID to switch the interactive client to.",
					},
					"client_id": map[string]any{
						"type":        "string",
						"description": "Optional specific interactive client ID to target (defaults to the most recently active interactive client).",
					},
				},
				"required":             []string{"target"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "wait_session",
			Description: "Wait for a mplex session to match a regular expression, become idle for a duration, or exit. At least one of match, idle, or exit is required.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Session name or ID to wait on.",
					},
					"match": map[string]any{
						"type":        "string",
						"description": "Regular expression to wait for in the session's captured output.",
					},
					"idle": map[string]any{
						"type":        "string",
						"description": "Go duration string (e.g. \"2s\", \"500ms\") to wait until the session has no new activity.",
					},
					"exit": map[string]any{
						"type":        "boolean",
						"description": "Wait until the session exits.",
					},
					"scrollback": map[string]any{
						"type":        "boolean",
						"description": "Include scrollback history when matching the regex.",
					},
					"timeout": map[string]any{
						"type":        "string",
						"description": "Maximum duration to wait as a Go duration string (default \"30s\").",
					},
				},
				"required":             []string{"target"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "rename_session",
			Description: "Rename an existing mplex session.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Current session name or ID.",
					},
					"new_name": map[string]any{
						"type":        "string",
						"description": "New unique name for the session.",
					},
				},
				"required":             []string{"target", "new_name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "kill_session",
			Description: "Terminate one mplex session by name/ID or kill all active sessions.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Session name or ID to kill (required unless all is true).",
					},
					"all": map[string]any{
						"type":        "boolean",
						"description": "If true, terminate all active sessions.",
					},
				},
				"additionalProperties": false,
			},
		},
	}
}

func (s *Server) dispatchTool(ctx context.Context, name string, rawArgs json.RawMessage) (CallToolResult, *rpcError) {
	switch name {
	case "list_sessions":
		return s.toolListSessions(rawArgs), nil
	case "set_session_state":
		return s.toolSetSessionState(rawArgs), nil
	case "list_clients":
		return s.toolListClients(rawArgs), nil
	case "create_session":
		return s.toolCreateSession(rawArgs), nil
	case "capture_session":
		return s.toolCaptureSession(rawArgs), nil
	case "send_input":
		return s.toolSendInput(rawArgs), nil
	case "switch_session":
		return s.toolSwitchSession(rawArgs), nil
	case "wait_session":
		return s.toolWaitSession(ctx, rawArgs), nil
	case "rename_session":
		return s.toolRenameSession(rawArgs), nil
	case "kill_session":
		return s.toolKillSession(rawArgs), nil
	default:
		return CallToolResult{}, &rpcError{
			Code:    errCodeInvalidParams,
			Message: fmt.Sprintf("unknown tool %q", name),
		}
	}
}

func (s *Server) toolListSessions(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		State *string `json:"state"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}

	hasFilter := false
	var filterState string
	if args.State != nil && strings.TrimSpace(*args.State) != "" {
		norm, err := protocol.NormalizeSessionState(*args.State)
		if err != nil {
			return toolError(err.Error())
		}
		filterState = norm
		hasFilter = true
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolJSON([]protocol.SessionInfo{})
	}
	defer rc.Close()

	sessions, err := rc.List()
	if err != nil {
		return toolError(err.Error())
	}
	if hasFilter {
		filtered := make([]protocol.SessionInfo, 0, len(sessions))
		for _, sess := range sessions {
			if sess.State == filterState {
				filtered = append(filtered, sess)
			}
		}
		sessions = filtered
	}
	if sessions == nil {
		sessions = []protocol.SessionInfo{}
	}
	return toolJSON(sessions)
}

func (s *Server) toolSetSessionState(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target       string `json:"target"`
		State        string `json:"state"`
		Message      string `json:"message"`
		ClearOnInput bool   `json:"clear_on_input"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Target) == "" {
		return toolError("target is required")
	}
	normState, err := protocol.NormalizeSessionState(args.State)
	if err != nil {
		return toolError(err.Error())
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	sess, err := rc.SetSessionState(protocol.SetStateReq{
		Target:       args.Target,
		State:        normState,
		Message:      args.Message,
		ClearOnInput: args.ClearOnInput,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(sess)
}

func (s *Server) toolListClients(rawArgs json.RawMessage) CallToolResult {
	var args struct{}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolJSON([]protocol.ClientInfo{})
	}
	defer rc.Close()

	clients, err := rc.ListClients()
	if err != nil {
		return toolError(err.Error())
	}
	if clients == nil {
		clients = []protocol.ClientInfo{}
	}
	return toolJSON(clients)
}

func (s *Server) toolCreateSession(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Name string   `json:"name"`
		Cwd  string   `json:"cwd"`
		Cmd  []string `json:"cmd"`
		Rows int      `json:"rows"`
		Cols int      `json:"cols"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if args.Rows < 0 || args.Cols < 0 || args.Rows > 65535 || args.Cols > 65535 {
		return toolError("rows and cols must be between 1 and 65535")
	}

	startDir := args.Cwd
	if startDir == "" {
		startDir, _ = os.Getwd()
	}

	rc, err := client.DialOrStart(s.socketPath, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer rc.Close()

	rows := uint16(24)
	if args.Rows > 0 {
		rows = uint16(args.Rows)
	}
	cols := uint16(80)
	if args.Cols > 0 {
		cols = uint16(args.Cols)
	}

	sess, err := rc.Create(protocol.CreateReq{
		Name:       args.Name,
		Cwd:        startDir,
		Shell:      os.Getenv("SHELL"),
		Cmd:        args.Cmd,
		Env:        os.Environ(),
		Size:       protocol.WinSize{Rows: rows, Cols: cols},
		Scrollback: s.scrollback,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(sess)
}

func (s *Server) toolCaptureSession(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target     string `json:"target"`
		Lines      int    `json:"lines"`
		Scrollback bool   `json:"scrollback"`
		ANSI       bool   `json:"ansi"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Target) == "" {
		return toolError("target is required")
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	resp, err := rc.Capture(protocol.CaptureReq{
		Target:            args.Target,
		Lines:             args.Lines,
		IncludeScrollback: args.Scrollback,
		ANSI:              args.ANSI,
	})
	if err != nil {
		return toolError(err.Error())
	}
	if resp.Lines == nil {
		resp.Lines = []string{}
	}
	return toolJSON(resp)
}

func (s *Server) toolSendInput(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target       string   `json:"target"`
		PreKeys      []string `json:"pre_keys"`
		Text         string   `json:"text"`
		Keys         []string `json:"keys"`
		Paste        bool     `json:"paste"`
		Enter        bool     `json:"enter"`
		EnterDelayMs *int     `json:"enter_delay_ms"`
		IfGeneration *uint64  `json:"if_generation"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Target) == "" {
		return toolError("target is required")
	}
	for _, ks := range args.PreKeys {
		if _, err := client.ParseSendKey(ks); err != nil {
			return toolError(err.Error())
		}
	}
	for _, ks := range args.Keys {
		if _, err := client.ParseSendKey(ks); err != nil {
			return toolError(err.Error())
		}
	}
	if args.Text == "" && len(args.PreKeys) == 0 && len(args.Keys) == 0 && !args.Enter {
		return toolError("nothing to send (provide text, pre_keys, keys, or enter=true)")
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	resp, err := rc.SendInput(protocol.SendReq{
		Target:       args.Target,
		PreKeys:      args.PreKeys,
		Text:         args.Text,
		Keys:         args.Keys,
		Paste:        args.Paste,
		Enter:        args.Enter,
		EnterDelayMs: args.EnterDelayMs,
		IfGeneration: args.IfGeneration,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(resp)
}

func (s *Server) toolSwitchSession(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target   string `json:"target"`
		ClientID string `json:"client_id"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Target) == "" {
		return toolError("target is required")
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	resp, err := rc.SwitchSession(args.ClientID, os.Getenv("MPLEX_SESSION_ID"), args.Target)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"switched": true,
		"client":   resp.Client,
		"session":  resp.Session,
	})
}

func (s *Server) toolWaitSession(ctx context.Context, rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target     string `json:"target"`
		Match      string `json:"match"`
		Idle       string `json:"idle"`
		Exit       bool   `json:"exit"`
		Scrollback bool   `json:"scrollback"`
		Timeout    string `json:"timeout"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Target) == "" {
		return toolError("target is required")
	}

	var idleDur time.Duration
	if strings.TrimSpace(args.Idle) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(args.Idle))
		if err != nil {
			return toolError(fmt.Sprintf("invalid idle duration %q: %v", args.Idle, err))
		}
		if d <= 0 {
			return toolError("idle duration must be positive")
		}
		idleDur = d
	}

	timeoutDur := client.DefaultWaitTimeout
	if strings.TrimSpace(args.Timeout) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(args.Timeout))
		if err != nil {
			return toolError(fmt.Sprintf("invalid timeout duration %q: %v", args.Timeout, err))
		}
		if d <= 0 {
			return toolError("timeout duration must be positive")
		}
		timeoutDur = d
	}

	if args.Match == "" && idleDur == 0 && !args.Exit {
		return toolError("at least one wait condition (match, idle, or exit) is required")
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		if args.Exit {
			return toolJSON(client.WaitResult{
				Matched: true,
				Reason:  "exit",
			})
		}
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	res, err := client.Wait(ctx, rc, client.WaitOptions{
		Target:            args.Target,
		Match:             args.Match,
		Idle:              idleDur,
		Exit:              args.Exit,
		IncludeScrollback: args.Scrollback,
		Timeout:           timeoutDur,
	})
	if err != nil {
		if errors.Is(err, client.ErrWaitTimeout) {
			return toolJSONWithError(res)
		}
		return toolError(err.Error())
	}
	return toolJSON(res)
}

func (s *Server) toolRenameSession(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target  string `json:"target"`
		NewName string `json:"new_name"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Target) == "" || strings.TrimSpace(args.NewName) == "" {
		return toolError("target and new_name are required")
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	sess, err := rc.Rename(args.Target, args.NewName)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(sess)
}

func (s *Server) toolKillSession(rawArgs json.RawMessage) CallToolResult {
	var args struct {
		Target string `json:"target"`
		All    bool   `json:"all"`
	}
	if err := decodeParams(rawArgs, &args); err != nil {
		return toolError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if !args.All && strings.TrimSpace(args.Target) == "" {
		return toolError("target or all=true is required")
	}

	rc, err := client.Dial(s.socketPath, nil)
	if err != nil {
		return toolError(fmt.Sprintf("daemon not running: %v", err))
	}
	defer rc.Close()

	killed, err := rc.Kill(args.Target, args.All)
	if err != nil {
		return toolError(err.Error())
	}
	if killed == nil {
		killed = []string{}
	}
	return toolJSON(map[string]any{"killed": killed})
}

func toolJSON(v any) CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError(fmt.Sprintf("marshal result: %v", err))
	}
	return CallToolResult{
		Content: []ToolContent{{Type: "text", Text: string(b)}},
	}
}

func toolJSONWithError(v any) CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError(fmt.Sprintf("marshal result: %v", err))
	}
	return CallToolResult{
		Content: []ToolContent{{Type: "text", Text: string(b)}},
		IsError: true,
	}
}

func toolError(msg string) CallToolResult {
	return CallToolResult{
		Content: []ToolContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}
