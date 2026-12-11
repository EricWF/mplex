package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Message types for the length-prefixed binary Unix socket protocol.
// Frame layout: [1B type][4B big-endian length][payload].
const (
	// Fast-path binary frames (zero JSON overhead).
	MsgStdin     byte = 1
	MsgStdout    byte = 2
	MsgReplay    byte = 3
	MsgResize    byte = 4
	MsgPaneStdin byte = 5

	// Control / RPC frames (JSON payloads).
	MsgHello               byte = 10
	MsgHelloResp           byte = 11
	MsgListReq             byte = 12
	MsgListResp            byte = 13
	MsgCreateReq           byte = 14
	MsgCreateResp          byte = 15
	MsgAttachReq           byte = 16
	MsgAttachResp          byte = 17
	MsgDetachReq           byte = 18
	MsgDetachResp          byte = 19
	MsgKillReq             byte = 20
	MsgKillResp            byte = 21
	MsgRenameReq           byte = 22
	MsgRenameResp          byte = 23
	MsgPreviewReq          byte = 24
	MsgPreviewResp         byte = 25
	MsgTriggerSwitcher     byte = 26
	MsgTriggerSwitcherResp byte = 27
	MsgOpenSwitcher        byte = 28
	MsgSessionExited       byte = 29
	MsgDetached            byte = 30
	MsgRestoreReq          byte = 31
	MsgRestoreResp         byte = 32
	MsgPauseReq            byte = 33
	MsgPauseResp           byte = 34
	MsgCaptureReq          byte = 35
	MsgCaptureResp         byte = 36
	MsgSendReq             byte = 37
	MsgSendResp            byte = 38
	MsgSwitchSession       byte = 39
	MsgFollowReq           byte = 40
	MsgFollowResp          byte = 41
	MsgLayoutReq           byte = 42
	MsgLayoutResp          byte = 43
	MsgClientAction        byte = 44
	MsgClientActionReq     byte = 45
	MsgClientActionResp    byte = 46
	MsgPaneStates          byte = 47
	MsgPaneCopyReq         byte = 48
	MsgPaneCopyResp        byte = 49
	MsgDaemonReloading     byte = 50
	MsgUpgradeDaemonReq    byte = 51
	MsgUpgradeDaemonResp   byte = 52
	MsgSendGuardedReq      byte = 53
)

// MaxFrameSize guards against malformed frames (64 MiB allows huge scrollback replays).
const MaxFrameSize = 64 * 1024 * 1024

// Frame is a single binary message over the daemon/client Unix socket.
type Frame struct {
	Type    byte
	Payload []byte
}

// WriteFrame writes one framed message atomically into w.
func WriteFrame(w io.Writer, msgType byte, payload []byte) error {
	if len(payload) > MaxFrameSize {
		return fmt.Errorf("frame payload too large: %d", len(payload))
	}
	var hdr [5]byte
	hdr[0] = msgType
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if err := writeFull(w, payload); err != nil {
			return err
		}
	}
	return nil
}

// WriteJSON marshals v as JSON and writes it as a frame.
func WriteJSON(w io.Writer, msgType byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, msgType, data)
}

// ReadFrame reads a single length-prefixed frame from r.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > MaxFrameSize {
		return Frame{}, fmt.Errorf("incoming frame too large: %d", length)
	}
	var payload []byte
	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return Frame{}, err
		}
	}
	return Frame{Type: hdr[0], Payload: payload}, nil
}

// DecodeJSON unmarshals a frame's payload into dst.
func DecodeJSON(payload []byte, dst any) error {
	if len(payload) == 0 {
		return nil
	}
	return json.Unmarshal(payload, dst)
}

// EncodeResize encodes terminal dimensions (cells + pixels) into 8 bytes.
func EncodeResize(sz WinSize) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint16(buf[0:2], sz.Rows)
	binary.BigEndian.PutUint16(buf[2:4], sz.Cols)
	binary.BigEndian.PutUint16(buf[4:6], sz.XPixel)
	binary.BigEndian.PutUint16(buf[6:8], sz.YPixel)
	return buf[:]
}

// DecodeResize decodes 8-byte resize payload.
func DecodeResize(payload []byte) (WinSize, error) {
	if len(payload) != 8 {
		return WinSize{}, errors.New("invalid resize payload length")
	}
	return WinSize{
		Rows:   binary.BigEndian.Uint16(payload[0:2]),
		Cols:   binary.BigEndian.Uint16(payload[2:4]),
		XPixel: binary.BigEndian.Uint16(payload[4:6]),
		YPixel: binary.BigEndian.Uint16(payload[6:8]),
	}, nil
}

// EncodePaneStdin packs a target session ID and raw stdin bytes into a fast binary frame:
// [2B big-endian sessionID length][sessionID][data].
func EncodePaneStdin(sessionID string, data []byte) []byte {
	idLen := len(sessionID)
	if idLen > 0xffff {
		idLen = 0xffff
		sessionID = sessionID[:idLen]
	}
	buf := make([]byte, 2+idLen+len(data))
	binary.BigEndian.PutUint16(buf[0:2], uint16(idLen))
	copy(buf[2:2+idLen], sessionID)
	copy(buf[2+idLen:], data)
	return buf
}

// DecodePaneStdin unpacks a MsgPaneStdin binary payload.
func DecodePaneStdin(payload []byte) (sessionID string, data []byte, err error) {
	if len(payload) < 2 {
		return "", nil, errors.New("invalid pane stdin payload")
	}
	idLen := int(binary.BigEndian.Uint16(payload[0:2]))
	if 2+idLen > len(payload) {
		return "", nil, errors.New("truncated pane stdin session id")
	}
	return string(payload[2 : 2+idLen]), payload[2+idLen:], nil
}

func writeFull(w io.Writer, buf []byte) error {
	for len(buf) > 0 {
		n, err := w.Write(buf)
		if err != nil {
			return err
		}
		buf = buf[n:]
	}
	return nil
}

// WinSize mirrors struct winsize (rows, cols, pixel width, pixel height).
type WinSize struct {
	Rows   uint16 `json:"rows"`
	Cols   uint16 `json:"cols"`
	XPixel uint16 `json:"xpixel"`
	YPixel uint16 `json:"ypixel"`
}

// SessionInfo summarizes a running session for listing and the switcher UI.
type SessionInfo struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	PID          int       `json:"pid"`
	FgCommand    string    `json:"fg_command"`
	Cwd          string    `json:"cwd"`
	Title        string    `json:"title"`
	Rows         int       `json:"rows"`
	Cols         int       `json:"cols"`
	InAltScreen  bool      `json:"in_alt_screen"`
	Attached     bool      `json:"attached"`
	AttachedBy   string    `json:"attached_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastActiveAt time.Time `json:"last_active_at"`
	Scrollback   int       `json:"scrollback_lines"`
	Generation   uint64    `json:"generation"`
	UnreadOutput bool      `json:"unread_output,omitempty"`
	HasBell      bool      `json:"has_bell,omitempty"`
}

type HelloReq struct {
	ClientID    string  `json:"client_id"`
	Size        WinSize `json:"size"`
	Term        string  `json:"term"`
	TermProgram string  `json:"term_program,omitempty"`
	ColorTerm   string  `json:"colorterm"`
	ReplayLines int     `json:"replay_lines"`
	Interactive bool    `json:"interactive"`
}

type HelloResp struct {
	ClientID            string `json:"client_id"`
	DaemonVersion       string `json:"daemon_version,omitempty"`
	SupportsLiveUpgrade bool   `json:"supports_live_upgrade,omitempty"`
	SupportsGuardedSend bool   `json:"supports_guarded_send,omitempty"`
	Error               string `json:"error,omitempty"`
}

type ListReq struct{}

type ListResp struct {
	Sessions []SessionInfo `json:"sessions"`
	Error    string        `json:"error,omitempty"`
}

type CreateReq struct {
	Name       string   `json:"name,omitempty"`
	Cwd        string   `json:"cwd,omitempty"`
	Shell      string   `json:"shell,omitempty"`
	Cmd        []string `json:"cmd,omitempty"`
	Env        []string `json:"env,omitempty"`
	Size       WinSize  `json:"size"`
	Scrollback int      `json:"scrollback,omitempty"`
	NamingMode string   `json:"naming_mode,omitempty"`
}

type CreateResp struct {
	Session SessionInfo `json:"session"`
	Error   string      `json:"error,omitempty"`
}

type AttachReq struct {
	Target      string  `json:"target"`
	Size        WinSize `json:"size"`
	ReplayLines int     `json:"replay_lines"`
}

type AttachResp struct {
	Session     SessionInfo `json:"session"`
	InAltScreen bool        `json:"in_alt_screen"`
	Error       string      `json:"error,omitempty"`
}

type DetachReq struct {
	ClientID  string `json:"client_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

type DetachResp struct {
	Error string `json:"error,omitempty"`
}

type KillReq struct {
	Target string `json:"target,omitempty"`
	All    bool   `json:"all,omitempty"`
}

type KillResp struct {
	Killed []string `json:"killed,omitempty"`
	Error  string   `json:"error,omitempty"`
}

type RenameReq struct {
	Target  string `json:"target"`
	NewName string `json:"new_name"`
}

type RenameResp struct {
	Session SessionInfo `json:"session"`
	Error   string      `json:"error,omitempty"`
}

type PreviewReq struct {
	Target       string `json:"target"`
	Rows         int    `json:"rows"`
	Cols         int    `json:"cols"`
	ScrollOffset int    `json:"scroll_offset,omitempty"`
}

type PreviewResp struct {
	Lines        []string `json:"lines"`
	InAltScreen  bool     `json:"in_alt_screen"`
	TotalLines   int      `json:"total_lines,omitempty"`
	ScrollOffset int      `json:"scroll_offset,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type TriggerSwitcherReq struct {
	ClientID  string `json:"client_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Target    string `json:"target,omitempty"` // if set, switch client directly to this session
}

type TriggerSwitcherResp struct {
	Client  string       `json:"client,omitempty"`
	Session *SessionInfo `json:"session,omitempty"`
	Error   string       `json:"error,omitempty"`
}

type OpenSwitcherEvent struct {
	Reason string `json:"reason,omitempty"`
}

type SwitchSessionEvent struct {
	Target string `json:"target"`
	Reason string `json:"reason,omitempty"`
}

type SessionExitedEvent struct {
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	ExitCode    int    `json:"exit_code"`
}

type DetachedEvent struct {
	Reason      string `json:"reason,omitempty"`
	Stolen      bool   `json:"stolen,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	SessionName string `json:"session_name,omitempty"`
}

type RestoreReq struct {
	Size        WinSize `json:"size"`
	ReplayLines int     `json:"replay_lines"`
	ForceReplay bool    `json:"force_replay"`
}

type RestoreResp struct {
	Replayed    bool         `json:"replayed"`
	InAltScreen bool         `json:"in_alt_screen"`
	Session     *SessionInfo `json:"session,omitempty"`
	Error       string       `json:"error,omitempty"`
}

type PauseReq struct {
	Paused bool `json:"paused"`
}

type PauseResp struct {
	HasKittyGraphics bool   `json:"has_kitty_graphics,omitempty"`
	Error            string `json:"error,omitempty"`
}

type CaptureReq struct {
	Target            string `json:"target"`
	Lines             int    `json:"lines,omitempty"`
	IncludeScrollback bool   `json:"include_scrollback,omitempty"`
	ANSI              bool   `json:"ansi,omitempty"`
	RawWrap           bool   `json:"raw_wrap,omitempty"`
}

type CaptureResp struct {
	Session     SessionInfo `json:"session"`
	Lines       []string    `json:"lines"`
	Text        string      `json:"text"`
	InAltScreen bool        `json:"in_alt_screen"`
	Error       string      `json:"error,omitempty"`
}

type SendReq struct {
	Target       string  `json:"target"`
	Data         []byte  `json:"data"`
	IfGeneration *uint64 `json:"if_generation,omitempty"`
}

type SendResp struct {
	Session SessionInfo `json:"session"`
	Bytes   int         `json:"bytes"`
	Error   string      `json:"error,omitempty"`
}

type FollowReq struct {
	Target         string `json:"target"`
	IncludeHistory bool   `json:"include_history,omitempty"`
	Lines          int    `json:"lines,omitempty"`
}

type FollowResp struct {
	Session SessionInfo `json:"session"`
	Error   string      `json:"error,omitempty"`
}

// PaneSpec describes one pane in a client's split layout.
type PaneSpec struct {
	PaneID       string `json:"pane_id"`
	SessionID    string `json:"session_id"`
	Row          int    `json:"row"`          // 0-indexed outer row of pane header
	Col          int    `json:"col"`          // 0-indexed outer col
	Rows         int    `json:"rows"`         // total pane rows (header + content)
	Cols         int    `json:"cols"`         // total pane cols
	ContentRow   int    `json:"content_row"`  // 0-indexed outer row of content start
	ContentRows  int    `json:"content_rows"` // PTY rows
	ContentCols  int    `json:"content_cols"` // PTY cols
	ScrollOffset int    `json:"scroll_offset,omitempty"`
	Focused      bool   `json:"focused"`
}

// DividerSpec describes a 1-cell divider line in the composite layout.
type DividerSpec struct {
	Vertical bool `json:"vertical"`
	Row      int  `json:"row"`
	Col      int  `json:"col"`
	Length   int  `json:"length"`
}

// PaneSelection describes an active drag-selection highlight inside one pane.
type PaneSelection struct {
	PaneID   string `json:"pane_id"`
	StartRow int    `json:"start_row"`
	StartCol int    `json:"start_col"`
	EndRow   int    `json:"end_row"`
	EndCol   int    `json:"end_col"`
}

type LayoutReq struct {
	Panes       []PaneSpec     `json:"panes"`
	Dividers    []DividerSpec  `json:"dividers"`
	OuterSize   WinSize        `json:"outer_size"`
	Selection   *PaneSelection `json:"selection,omitempty"`
	ForceRedraw bool           `json:"force_redraw,omitempty"`
}

type LayoutResp struct {
	Sessions map[string]SessionInfo `json:"sessions,omitempty"`
	Error    string                 `json:"error,omitempty"`
}

type ClientActionReq struct {
	ClientID  string `json:"client_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Action    string `json:"action"` // "last", "split-v", "split-h", "unsplit", "focus"
	Target    string `json:"target,omitempty"`
	CreateNew bool   `json:"create_new,omitempty"`
}

type ClientActionResp struct {
	Client string `json:"client,omitempty"`
	Error  string `json:"error,omitempty"`
}

type ClientActionEvent struct {
	Action    string `json:"action"`
	Target    string `json:"target,omitempty"`
	CreateNew bool   `json:"create_new,omitempty"`
}

type PaneRuntimeState struct {
	PaneID         string `json:"pane_id"`
	SessionID      string `json:"session_id"`
	MouseMode      int    `json:"mouse_mode"`
	MouseEncoding  int    `json:"mouse_encoding"`
	InAltScreen    bool   `json:"in_alt_screen"`
	BracketedPaste bool   `json:"bracketed_paste"`
	ScrollOffset   int    `json:"scroll_offset"`
	TotalLines     int    `json:"total_lines"`
}

type PaneStatesEvent struct {
	Panes []PaneRuntimeState `json:"panes"`
}

type PaneCopyReq struct {
	SessionID    string        `json:"session_id"`
	Rows         int           `json:"rows"`
	Cols         int           `json:"cols"`
	ScrollOffset int           `json:"scroll_offset,omitempty"`
	Selection    PaneSelection `json:"selection"`
}

type PaneCopyResp struct {
	Text  string `json:"text"`
	Error string `json:"error,omitempty"`
}

// DaemonReloadingEvent notifies connected clients right before the daemon execs
// into an upgraded binary so they can transparently reconnect without exiting.
type DaemonReloadingEvent struct {
	FromVersion string `json:"from_version,omitempty"`
	TargetPath  string `json:"target_path,omitempty"`
}

// UpgradeDaemonReq asks the running daemon to live-exec into BinaryPath
// (or its own executable path on disk if empty) while preserving all sessions.
type UpgradeDaemonReq struct {
	BinaryPath string `json:"binary_path,omitempty"`
}

type UpgradeDaemonResp struct {
	Upgrading   bool   `json:"upgrading"`
	FromVersion string `json:"from_version,omitempty"`
	BinaryPath  string `json:"binary_path,omitempty"`
	Sessions    int    `json:"sessions"`
	Error       string `json:"error,omitempty"`
}
