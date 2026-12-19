package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EricWF/mplex/internal/client"
	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
)

type syncOutBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncOutBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncOutBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func shortCompSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mplex-comp-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "m.sock")
}

func TestDaemonSplitCompositorRenderingInputCopyAndUnsplit(t *testing.T) {
	sock := shortCompSock(t)
	d := New(sock)
	go func() { _ = d.Start() }()
	defer d.Close()

	var out syncOutBuf
	var rc *client.RPCConn
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rc, err = client.Dial(sock, &out)
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial daemon: %v", err)
	}
	defer rc.Close()

	_, err = rc.Hello(protocol.HelloReq{
		Size:        protocol.WinSize{Rows: 24, Cols: 81},
		Term:        "xterm-256color",
		Interactive: true,
	})
	if err != nil {
		t.Fatalf("Hello: %v", err)
	}

	s1, err := rc.Create(protocol.CreateReq{
		Name:  "left",
		Shell: "/bin/sh",
		Size:  protocol.WinSize{Rows: 24, Cols: 81},
	})
	if err != nil {
		t.Fatalf("Create s1: %v", err)
	}
	s2, err := rc.Create(protocol.CreateReq{
		Name:  "right",
		Shell: "/bin/sh",
		Size:  protocol.WinSize{Rows: 24, Cols: 81},
	})
	if err != nil {
		t.Fatalf("Create s2: %v", err)
	}

	// Set side-by-side split layout (40 cols | 1 col divider | 40 cols).
	resp, err := rc.SetLayout(protocol.LayoutReq{
		Panes: []protocol.PaneSpec{
			{
				PaneID: "p1", SessionID: s1.ID,
				Row: 0, Col: 0, Rows: 24, Cols: 40,
				ContentRow: 1, ContentRows: 23, ContentCols: 40,
				Focused: false,
			},
			{
				PaneID: "p2", SessionID: s2.ID,
				Row: 0, Col: 41, Rows: 24, Cols: 40,
				ContentRow: 1, ContentRows: 23, ContentCols: 40,
				Focused: true,
			},
		},
		Dividers: []protocol.DividerSpec{
			{Vertical: true, Row: 0, Col: 40, Length: 24},
		},
		OuterSize:   protocol.WinSize{Rows: 24, Cols: 81},
		ForceRedraw: true,
	})
	if err != nil {
		t.Fatalf("SetLayout: %v", err)
	}
	if len(resp.Sessions) != 2 {
		t.Fatalf("expected 2 sessions in LayoutResp, got %d", len(resp.Sessions))
	}

	// Send independent commands to left and right panes via MsgPaneStdin.
	if err := rc.SendPaneStdin(s1.ID, []byte("echo LEFT_PANE_HELLO\r")); err != nil {
		t.Fatalf("SendPaneStdin s1: %v", err)
	}
	if err := rc.SendPaneStdin(s2.ID, []byte("echo RIGHT_PANE_WORLD\r")); err != nil {
		t.Fatalf("SendPaneStdin s2: %v", err)
	}

	// Emit an OSC 52 clipboard sequence from inside the right pane; daemon must forward it!
	if err := rc.SendPaneStdin(s2.ID, []byte("printf '\\033]52;c;Y2xpcHRlc3Q=\\033\\\\'\r")); err != nil {
		t.Fatalf("SendPaneStdin OSC 52: %v", err)
	}

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		dl := time.Now().Add(4 * time.Second)
		for time.Now().Before(dl) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; raw output len=%d", desc, len(out.String()))
	}

	waitFor("both panes composited with divider and OSC 52 forwarded", func() bool {
		raw := out.String()
		if !strings.Contains(raw, "\x1b]52;c;Y2xpcHRlc3Q=\x1b\\") {
			return false
		}
		outer := vt.New(24, 81, 100)
		outer.Write([]byte(raw))
		if !outer.InAltScreen {
			return false
		}
		lines := outer.Capture(vt.CaptureOptions{JoinWrapped: false})
		screen := strings.Join(lines, "\n")
		return strings.Contains(screen, "left") &&
			strings.Contains(screen, "right") &&
			strings.Contains(screen, "│") &&
			strings.Contains(screen, "LEFT_PANE_HELLO") &&
			strings.Contains(screen, "RIGHT_PANE_WORLD")
	})

	// Test MsgPaneCopyReq extraction on s1.
	text, err := rc.CopyPaneSelection(protocol.PaneCopyReq{
		SessionID: s1.ID,
		Rows:      23,
		Cols:      40,
		Selection: protocol.PaneSelection{StartRow: 0, StartCol: 0, EndRow: 22, EndCol: 39},
	})
	if err != nil {
		t.Fatalf("CopyPaneSelection: %v", err)
	}
	if !strings.Contains(text, "LEFT_PANE_HELLO") {
		t.Fatalf("CopyPaneSelection did not include left pane output: %q", text)
	}

	// Unsplit (empty layout): both sessions must remain alive and detached!
	if _, err := rc.SetLayout(protocol.LayoutReq{OuterSize: protocol.WinSize{Rows: 24, Cols: 81}}); err != nil {
		t.Fatalf("SetLayout(empty): %v", err)
	}
	list, err := rc.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 live sessions after unsplit, got len=%d err=%v", len(list), err)
	}
	for _, s := range list {
		if s.Attached {
			t.Fatalf("expected session %q detached after empty SetLayout", s.Name)
		}
	}

	// Re-attach s2 in full single-pane passthrough cleanly.
	if _, err := rc.Attach(protocol.AttachReq{Target: s2.ID, Size: protocol.WinSize{Rows: 24, Cols: 81}}); err != nil {
		t.Fatalf("re-attach s2 after unsplit: %v", err)
	}
}

func TestSplitCompositorRendersSessionStateInPaneHeaders(t *testing.T) {
	sock := shortCompSock(t)
	d := New(sock)
	go func() { _ = d.Start() }()
	defer d.Close()

	var outBuf syncOutBuf
	var rc *client.RPCConn
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rc, err = client.Dial(sock, &outBuf)
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial daemon: %v", err)
	}
	defer rc.Close()

	if _, err := rc.Hello(protocol.HelloReq{
		Size:        protocol.WinSize{Rows: 24, Cols: 101},
		Term:        "xterm-256color",
		Interactive: true,
	}); err != nil {
		t.Fatalf("hello: %v", err)
	}

	s1, err := rc.Create(protocol.CreateReq{Name: "claude-a", Cmd: []string{"/bin/sh"}, Size: protocol.WinSize{Rows: 23, Cols: 50}})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s2, err := rc.Create(protocol.CreateReq{Name: "claude-b", Cmd: []string{"/bin/sh"}, Size: protocol.WinSize{Rows: 23, Cols: 50}})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}

	_, err = rc.SetLayout(protocol.LayoutReq{
		OuterSize: protocol.WinSize{Rows: 24, Cols: 101},
		Panes: []protocol.PaneSpec{
			{PaneID: "p1", SessionID: s1.ID, Row: 0, Col: 0, Rows: 24, Cols: 50, ContentRow: 1, ContentRows: 23, ContentCols: 50, Focused: true},
			{PaneID: "p2", SessionID: s2.ID, Row: 0, Col: 51, Rows: 24, Cols: 50, ContentRow: 1, ContentRows: 23, ContentCols: 50, Focused: false},
		},
		Dividers: []protocol.DividerSpec{{Vertical: true, Row: 0, Col: 50, Length: 24}},
	})
	if err != nil {
		t.Fatalf("SetLayout: %v", err)
	}

	// Mark s1 working and s2 needs_input — compositor must immediately redraw headers!
	if _, err := rc.SetSessionState(protocol.SetStateReq{Target: s1.ID, State: "working"}); err != nil {
		t.Fatalf("SetSessionState s1: %v", err)
	}
	if _, err := rc.SetSessionState(protocol.SetStateReq{Target: s2.ID, State: "needs_input", Message: "Approve"}); err != nil {
		t.Fatalf("SetSessionState s2: %v", err)
	}

	renderDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(renderDeadline) {
		outer := vt.New(24, 101, 100)
		outer.Write([]byte(outBuf.String()))
		screen := strings.Join(outer.Capture(vt.CaptureOptions{JoinWrapped: false}), "\n")
		if strings.Contains(screen, "working") && strings.Contains(screen, "! input: Approve") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for split pane headers to reflect state badges")
}
