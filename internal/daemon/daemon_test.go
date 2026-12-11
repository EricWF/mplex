package daemon_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EricWF/mplex/internal/client"
	"github.com/EricWF/mplex/internal/daemon"
	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
)

// outerTermSink simulates a real outer terminal emulator (Ghostty/Kitty/Alacritty)
// receiving raw bytes from mplex over the client stdout stream.
type outerTermSink struct {
	mu   sync.Mutex
	term *vt.Terminal
}

func newOuterTermSink(rows, cols int) *outerTermSink {
	return &outerTermSink{term: vt.New(rows, cols, 5000)}
}

func (o *outerTermSink) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.term.Write(p)
	o.mu.Unlock()
	return len(p), nil
}

func (o *outerTermSink) screenContains(substr string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.term.Active()
	for r := 0; r < s.Rows; r++ {
		if strings.Contains(rowString(s.Lines[r]), substr) {
			return true
		}
	}
	return false
}

func (o *outerTermSink) scrollbackContains(substr string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, l := range o.term.Main.Scrollback {
		if strings.Contains(rowString(l), substr) {
			return true
		}
	}
	return false
}

func rowString(l vt.Line) string {
	var b strings.Builder
	for _, c := range l.Cells {
		if c.Width == 0 {
			continue
		}
		if c.Rune == 0 {
			b.WriteByte(' ')
		} else {
			b.WriteRune(c.Rune)
		}
	}
	return strings.TrimRight(b.String(), " ")
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestEndToEndDaemonSwitchRestoresScrollbackAndAltScreenModes(t *testing.T) {
	// Use a short /tmp dir so macOS Unix socket paths stay well under the 104-byte sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "mplex-dt-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")
	d := daemon.New(sock)
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	// Wait for daemon listener to bind.
	var rc *client.RPCConn
	outer := newOuterTermSink(12, 60)
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, outer)
		if err != nil {
			return false
		}
		rc = c
		return true
	})
	defer rc.Close()

	sz := protocol.WinSize{Rows: 12, Cols: 60}
	if _, err := rc.Hello(protocol.HelloReq{Size: sz, Term: "xterm-256color", Interactive: true}); err != nil {
		t.Fatalf("hello: %v", err)
	}

	// Create Session A: emits 60 lines (populates native scrollback) and stays alive.
	sessA, err := rc.Create(protocol.CreateReq{
		Name: "logs",
		Cmd:  []string{"/bin/sh", "-c", `i=1; while [ $i -le 60 ]; do printf "LOG_ROW_%02d\n" "$i"; i=$((i+1)); done; printf "READY_A\n"; exec cat`},
		Size: sz,
	})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}

	// Create Session B: enters alt-screen, enables mouse + Kitty keyboard + draws TUI.
	sessB, err := rc.Create(protocol.CreateReq{
		Name: "editor",
		Cmd:  []string{"/bin/sh", "-c", `printf "BEFORE_ALT_B\n\033[?1049h\033[?1000h\033[?1006h\033[>5u\033[2;3HEDITOR_TUI_ACTIVE"; exec cat`},
		Size: sz,
	})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	// Attach to Session A and wait for all 60 lines + READY_A.
	if _, err := rc.Attach(protocol.AttachReq{Target: sessA.ID, Size: sz, ReplayLines: 500}); err != nil {
		t.Fatalf("attach A: %v", err)
	}
	waitFor(t, 3*time.Second, "Session A output", func() bool {
		return outer.screenContains("READY_A") && outer.scrollbackContains("LOG_ROW_01")
	})

	// Switch to Session B (fullscreen TUI in alt screen with mouse & Kitty keyboard!).
	if _, err := rc.Attach(protocol.AttachReq{Target: sessB.ID, Size: sz, ReplayLines: 500}); err != nil {
		t.Fatalf("attach B: %v", err)
	}
	waitFor(t, 3*time.Second, "Session B alt screen", func() bool {
		outer.mu.Lock()
		defer outer.mu.Unlock()
		return outer.term.InAltScreen &&
			outer.term.MouseMode == 1000 &&
			outer.term.MouseEncoding == 1006 &&
			len(outer.term.Alt.KittyStack) == 1 &&
			outer.term.Alt.KittyStack[0] == 5
	})
	if !outer.screenContains("EDITOR_TUI_ACTIVE") {
		t.Fatalf("Session B alt screen content missing")
	}

	// Switch BACK to Session A! Outer terminal MUST exit alt-screen, reset mouse & Kitty
	// keyboard, AND repopulate native outer scrollback with LOG_ROW_01..LOG_ROW_60!
	if _, err := rc.Attach(protocol.AttachReq{Target: sessA.ID, Size: sz, ReplayLines: 500}); err != nil {
		t.Fatalf("reattach A: %v", err)
	}
	waitFor(t, 3*time.Second, "Session A restored with native scrollback", func() bool {
		outer.mu.Lock()
		inAlt := outer.term.InAltScreen
		mouse := outer.term.MouseMode
		kitty := len(outer.term.Main.KittyStack)
		outer.mu.Unlock()
		return !inAlt && mouse == 0 && kitty == 0 &&
			outer.screenContains("READY_A") &&
			outer.scrollbackContains("LOG_ROW_01") &&
			outer.scrollbackContains("LOG_ROW_30")
	})

	// Verify live input passthrough still works after switching back.
	if err := rc.SendStdin([]byte("LIVE_ECHO_AFTER_SWITCH\n")); err != nil {
		t.Fatalf("SendStdin: %v", err)
	}
	waitFor(t, 2*time.Second, "live input echo", func() bool {
		return outer.screenContains("LIVE_ECHO_AFTER_SWITCH")
	})

	// Test Pause -> background output while switcher open -> Restore catches missed output!
	if err := rc.Pause(true); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := rc.SendStdin([]byte("PRINTED_WHILE_PAUSED\n")); err != nil {
		t.Fatalf("stdin while paused: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if outer.screenContains("PRINTED_WHILE_PAUSED") {
		t.Fatalf("output leaked while client paused for switcher!")
	}
	restResp, err := rc.Restore(protocol.RestoreReq{Size: sz, ReplayLines: 500})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !restResp.Replayed {
		t.Fatalf("expected Replay=true because background output arrived while paused")
	}
	waitFor(t, 2*time.Second, "missed paused output restored", func() bool {
		return outer.screenContains("PRINTED_WHILE_PAUSED")
	})

	// Test out-of-band `mplex switch` trigger from a second CLI connection!
	cli2, err := client.Dial(sock, nil)
	if err != nil {
		t.Fatalf("dial cli2: %v", err)
	}
	defer cli2.Close()

	if err := cli2.TriggerSwitcher("", ""); err != nil {
		t.Fatalf("TriggerSwitcher: %v", err)
	}
	select {
	case <-rc.OpenSwitcherCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("interactive client did not receive MsgOpenSwitcher")
	}

	// Test Preview, Rename, and List!
	lines, inAlt, err := cli2.Preview(sessB.ID, 10, 40)
	if err != nil || !inAlt || len(lines) == 0 {
		t.Fatalf("preview B failed: err=%v inAlt=%v lines=%v", err, inAlt, lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "EDITOR_TUI_ACTIVE") {
		t.Fatalf("preview B did not contain expected text: %v", lines)
	}

	renamed, err := cli2.Rename("logs", "prod-logs")
	if err != nil || renamed.Name != "prod-logs" {
		t.Fatalf("rename failed: %+v err=%v", renamed, err)
	}

	all, err := cli2.List()
	if err != nil || len(all) != 2 {
		t.Fatalf("list failed: %d err=%v", len(all), err)
	}

	// Kill both cleanly.
	killed, err := cli2.Kill("", true)
	if err != nil || len(killed) != 2 {
		t.Fatalf("kill all failed: killed=%v err=%v", killed, err)
	}
	fmt.Printf("end-to-end daemon test verified: scrollback, alt-screen, modes, pause/restore, out-of-band switcher\n")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestFollowReadOnlyDoesNotDetachActiveClient(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-flw-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")

	d := daemon.New(sock)
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	// Connect interactive client A.
	var active *client.RPCConn
	outer := newOuterTermSink(20, 80)
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, outer)
		if err != nil {
			return false
		}
		active = c
		return true
	})
	defer active.Close()

	sz := protocol.WinSize{Rows: 20, Cols: 80}
	hello, err := active.Hello(protocol.HelloReq{Size: sz, Term: "xterm-256color", Interactive: true})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}

	sess, err := active.Create(protocol.CreateReq{
		Name: "live",
		Cmd:  []string{"/bin/sh"},
		Size: sz,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := active.Attach(protocol.AttachReq{Target: sess.ID, Size: sz, ReplayLines: 500}); err != nil {
		t.Fatalf("attach: %v", err)
	}

	// Emit output before followers join.
	if err := active.SendStdin([]byte("echo BEFORE_FOLLOW_HISTORY\n")); err != nil {
		t.Fatalf("SendStdin: %v", err)
	}
	waitFor(t, 3*time.Second, "BEFORE_FOLLOW_HISTORY on active client", func() bool {
		return outer.screenContains("BEFORE_FOLLOW_HISTORY")
	})

	// Follower 1 joins WITH history.
	bufHist := &syncBuffer{}
	followerHist, err := client.Dial(sock, bufHist)
	if err != nil {
		t.Fatalf("dial followerHist: %v", err)
	}
	defer followerHist.Close()

	resp1, err := followerHist.Follow(protocol.FollowReq{
		Target:         "live",
		IncludeHistory: true,
		Lines:          50,
	})
	if err != nil {
		t.Fatalf("Follow (history): %v", err)
	}
	if !resp1.Session.Attached || resp1.Session.AttachedBy != hello.ClientID {
		t.Fatalf("expected active client %q to remain attached, got %+v", hello.ClientID, resp1.Session)
	}

	// Follower 2 joins WITHOUT history.
	bufLive := &syncBuffer{}
	followerLive, err := client.Dial(sock, bufLive)
	if err != nil {
		t.Fatalf("dial followerLive: %v", err)
	}
	defer followerLive.Close()

	if _, err := followerLive.Follow(protocol.FollowReq{
		Target:         "live",
		IncludeHistory: false,
	}); err != nil {
		t.Fatalf("Follow (live only): %v", err)
	}

	// Follower 1 should receive the history snapshot; active client must NOT be detached.
	waitFor(t, 2*time.Second, "followerHist receives initial history", func() bool {
		return strings.Contains(bufHist.String(), "BEFORE_FOLLOW_HISTORY")
	})
	if strings.Contains(bufLive.String(), "BEFORE_FOLLOW_HISTORY") {
		t.Fatalf("follower without IncludeHistory unexpectedly received old history: %q", bufLive.String())
	}
	select {
	case ev := <-active.DetachedCh:
		t.Fatalf("active client was detached by follower: %+v", ev)
	default:
	}

	// Broadcast live output -> active client AND both followers receive it.
	if err := active.SendStdin([]byte("echo LIVE_BROADCAST_OK\n")); err != nil {
		t.Fatalf("SendStdin live: %v", err)
	}
	waitFor(t, 3*time.Second, "active client receives LIVE_BROADCAST_OK", func() bool {
		return outer.screenContains("LIVE_BROADCAST_OK")
	})
	waitFor(t, 3*time.Second, "followerHist receives LIVE_BROADCAST_OK", func() bool {
		return strings.Contains(bufHist.String(), "LIVE_BROADCAST_OK")
	})
	waitFor(t, 3*time.Second, "followerLive receives LIVE_BROADCAST_OK", func() bool {
		return strings.Contains(bufLive.String(), "LIVE_BROADCAST_OK")
	})

	// Disconnect follower 1 (triggers Unfollow cleanup) and verify streaming continues cleanly.
	_ = followerHist.Close()
	if err := active.SendStdin([]byte("echo AFTER_UNFOLLOW_OK\n")); err != nil {
		t.Fatalf("SendStdin after unfollow: %v", err)
	}
	waitFor(t, 3*time.Second, "followerLive receives AFTER_UNFOLLOW_OK", func() bool {
		return strings.Contains(bufLive.String(), "AFTER_UNFOLLOW_OK")
	})

	// Exit the session -> BOTH active client and followerLive receive MsgSessionExited!
	if err := active.SendStdin([]byte("exit 0\n")); err != nil {
		t.Fatalf("SendStdin exit: %v", err)
	}
	select {
	case ev := <-active.SessionExitedCh:
		if ev.SessionID != sess.ID {
			t.Fatalf("active SessionExitedCh id=%q, want %q", ev.SessionID, sess.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("active client did not receive MsgSessionExited")
	}
	select {
	case ev := <-followerLive.SessionExitedCh:
		if ev.SessionID != sess.ID {
			t.Fatalf("followerLive SessionExitedCh id=%q, want %q", ev.SessionID, sess.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("followerLive did not receive MsgSessionExited")
	}
}

func TestUnreadOutputBellTrackingAndScrolledPreview(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-dt-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")

	d := daemon.New(sock)
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	var rc *client.RPCConn
	outer := newOuterTermSink(10, 60)
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, outer)
		if err != nil {
			return false
		}
		rc = c
		return true
	})
	defer rc.Close()

	// Enable outer window title tagging on rc to also verify OSC 0 emission after replay.
	rc.SetWindowTitleEnabled(true)

	sz := protocol.WinSize{Rows: 10, Cols: 60}
	if _, err := rc.Hello(protocol.HelloReq{Size: sz, Term: "xterm-256color", Interactive: true}); err != nil {
		t.Fatalf("hello: %v", err)
	}

	cli, err := client.Dial(sock, nil)
	if err != nil {
		t.Fatalf("dial cli: %v", err)
	}
	defer cli.Close()

	findInfo := func(id string) protocol.SessionInfo {
		t.Helper()
		list, err := cli.List()
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, s := range list {
			if s.ID == id {
				return s
			}
		}
		t.Fatalf("session %q not found", id)
		return protocol.SessionInfo{}
	}

	// Create a detached session that prints 30 lines, sets an inner title, and waits for stdin.
	sess, err := cli.Create(protocol.CreateReq{
		Name: "worker",
		Cmd:  []string{"/bin/sh", "-c", `printf "\033]2;build-runner\007"; i=1; while [ $i -le 30 ]; do printf "SCROLL_%02d\n" "$i"; i=$((i+1)); done; printf "READY\n"; exec cat`},
		Size: sz,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// Detached session receives output -> UnreadOutput must become true, HasBell false.
	waitFor(t, 3*time.Second, "detached unread output", func() bool {
		info := findInfo(sess.ID)
		return info.UnreadOutput && !info.HasBell && info.Scrollback >= 20
	})

	// Test PreviewScrolled into scrollback over RPC!
	bottomPrev, err := cli.PreviewScrolled(sess.ID, 5, 40, 0)
	if err != nil {
		t.Fatalf("PreviewScrolled(0): %v", err)
	}
	if bottomPrev.ScrollOffset != 0 || bottomPrev.TotalLines < 30 {
		t.Fatalf("unexpected bottom preview metadata: %+v", bottomPrev)
	}
	if !strings.Contains(strings.Join(bottomPrev.Lines, "\n"), "READY") {
		t.Fatalf("bottom preview missing READY: %v", bottomPrev.Lines)
	}

	midPrev, err := cli.PreviewScrolled(sess.ID, 5, 40, 20)
	if err != nil {
		t.Fatalf("PreviewScrolled(20): %v", err)
	}
	if midPrev.ScrollOffset != 20 {
		t.Fatalf("expected ScrollOffset=20, got %d", midPrev.ScrollOffset)
	}
	if strings.Contains(strings.Join(midPrev.Lines, "\n"), "READY") {
		t.Fatalf("scrolled preview should not still show READY: %v", midPrev.Lines)
	}

	topPrev, err := cli.PreviewScrolled(sess.ID, 5, 40, 9999)
	if err != nil {
		t.Fatalf("PreviewScrolled(9999): %v", err)
	}
	if topPrev.ScrollOffset >= topPrev.TotalLines || !strings.Contains(strings.Join(topPrev.Lines, "\n"), "SCROLL_01") {
		t.Fatalf("top clamped preview unexpected: %+v", topPrev)
	}

	// Send BEL (0x07) while still detached -> HasBell must become true.
	if _, err := cli.SendToSession(sess.ID, []byte("ALERT\x07\n")); err != nil {
		t.Fatalf("send BEL: %v", err)
	}
	waitFor(t, 2*time.Second, "detached bell flag", func() bool {
		info := findInfo(sess.ID)
		return info.UnreadOutput && info.HasBell
	})

	// Attach -> both UnreadOutput and HasBell must clear immediately!
	// And outer window title must be "[worker] build-runner" (not clobbered by replay's OSC 2!).
	if _, err := rc.Attach(protocol.AttachReq{Target: sess.ID, Size: sz, ReplayLines: 500}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	infoAfterAttach := findInfo(sess.ID)
	if infoAfterAttach.UnreadOutput || infoAfterAttach.HasBell {
		t.Fatalf("expected unread/bell cleared on attach, got unread=%v bell=%v", infoAfterAttach.UnreadOutput, infoAfterAttach.HasBell)
	}
	waitFor(t, 2*time.Second, "outer window title tagged after replay", func() bool {
		outer.mu.Lock()
		defer outer.mu.Unlock()
		return outer.term.Title == "[worker] build-runner"
	})

	// Pause client (simulating switcher open), send output + BEL -> both flags trigger while paused!
	if err := rc.Pause(true); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := cli.SendToSession(sess.ID, []byte("PAUSED_BELL\x07\n")); err != nil {
		t.Fatalf("send while paused: %v", err)
	}
	waitFor(t, 2*time.Second, "paused unread+bell flags", func() bool {
		info := findInfo(sess.ID)
		return info.UnreadOutput && info.HasBell
	})

	// Restore -> flags clear again!
	restResp, err := rc.Restore(protocol.RestoreReq{Size: sz, ReplayLines: 500})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restResp.Session == nil || restResp.Session.Name != "worker" {
		t.Fatalf("expected RestoreResp.Session populated, got %+v", restResp.Session)
	}
	infoAfterRestore := findInfo(sess.ID)
	if infoAfterRestore.UnreadOutput || infoAfterRestore.HasBell {
		t.Fatalf("expected unread/bell cleared on restore, got unread=%v bell=%v", infoAfterRestore.UnreadOutput, infoAfterRestore.HasBell)
	}

	_, _ = cli.Kill("", true)
}

func TestPausedQueryAutoReplyAndStolenDetachEvent(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-dq-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")

	d := daemon.New(sock)
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	outer1 := newOuterTermSink(24, 80)
	var c1 *client.RPCConn
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, outer1)
		if err != nil {
			return false
		}
		c1 = c
		return true
	})
	defer c1.Close()

	sz := protocol.WinSize{Rows: 24, Cols: 80}
	if _, err := c1.Hello(protocol.HelloReq{Size: sz, Term: "xterm-256color", Interactive: true}); err != nil {
		t.Fatalf("c1 hello: %v", err)
	}

	// Shell script that emits DA1 (\x1b[0c) and blocks reading stdin until a 'c' arrives,
	// mimicking fish 4's blocking DA1 terminal capability query.
	script := `stty -icanon min 1 time 0 -echo; echo READY_SCRIPT; read -r line; printf '\033[0c'; while :; do ch=$(dd bs=1 count=1 2>/dev/null); [ "$ch" = "c" ] && break; done; echo DA1_UNBLOCKED; exec cat`
	sess, err := c1.Create(protocol.CreateReq{
		Name: "foo",
		Cmd:  []string{"/bin/sh", "-c", script},
		Size: sz,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := c1.Attach(protocol.AttachReq{Target: sess.ID, Size: sz, ReplayLines: 200}); err != nil {
		t.Fatalf("c1 attach: %v", err)
	}
	waitFor(t, 2*time.Second, "script ready", func() bool {
		return outer1.screenContains("READY_SCRIPT")
	})

	// Pause c1 (simulating switcher open), trigger the DA1 query from the session:
	// daemon MUST auto-answer while paused so the session does not freeze!
	if err := c1.Pause(true); err != nil {
		t.Fatalf("c1 pause: %v", err)
	}
	if _, err := c1.SendToSession(sess.ID, []byte("go\n")); err != nil {
		t.Fatalf("trigger query: %v", err)
	}
	waitFor(t, 3*time.Second, "paused session unblocked by daemon DA1 reply", func() bool {
		capResp, err := c1.Capture(protocol.CaptureReq{Target: sess.ID})
		return err == nil && strings.Contains(capResp.Text, "DA1_UNBLOCKED")
	})

	// Now client 2 steals "foo" from c1 -> c1 receives DetachedEvent with Stolen=true!
	outer2 := newOuterTermSink(24, 80)
	c2, err := client.Dial(sock, outer2)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()
	if _, err := c2.Hello(protocol.HelloReq{Size: sz, Term: "xterm-256color", Interactive: true}); err != nil {
		t.Fatalf("c2 hello: %v", err)
	}
	if _, err := c2.Attach(protocol.AttachReq{Target: "foo", Size: sz, ReplayLines: 200}); err != nil {
		t.Fatalf("c2 attach: %v", err)
	}

	select {
	case ev := <-c1.DetachedCh:
		if !ev.Stolen || ev.SessionID != sess.ID || ev.SessionName != "foo" {
			t.Fatalf("unexpected DetachedEvent on steal: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("c1 did not receive DetachedEvent when c2 stole foo")
	}

	// c2 writes to the stolen session and receives live output.
	if err := c2.SendStdin([]byte("STOLEN_WRITE_OK\r\n")); err != nil {
		t.Fatalf("c2 SendStdin: %v", err)
	}
	waitFor(t, 2*time.Second, "c2 sees live output", func() bool {
		return outer2.screenContains("STOLEN_WRITE_OK")
	})

	_, _ = c2.Kill("", true)
}

func TestSessionExitWithBackgroundDescendantHoldingPTY(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-bgexit-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")

	d := daemon.New(sock)
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	outer := newOuterTermSink(24, 80)
	var rc *client.RPCConn
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, outer)
		if err != nil {
			return false
		}
		rc = c
		return true
	})
	defer rc.Close()

	sz := protocol.WinSize{Rows: 24, Cols: 80}
	if _, err := rc.Hello(protocol.HelloReq{Size: sz, Term: "xterm-256color", Interactive: true}); err != nil {
		t.Fatalf("hello: %v", err)
	}

	// Start a shell that signals readiness, waits for a trigger after we attach,
	// then spawns a background sleep holding the slave PTY fd open, prints final
	// output, and exits immediately with code 7.
	sess, err := rc.Create(protocol.CreateReq{
		Name: "bgtest",
		Cmd:  []string{"/bin/sh", "-c", "echo READY_BG; read -r _; sleep 30 & echo FINAL_OUTPUT_BEFORE_EXIT; exit 7"},
		Size: sz,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := rc.Attach(protocol.AttachReq{Target: sess.ID, Size: sz, ReplayLines: 200}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	waitFor(t, 2*time.Second, "bgtest ready", func() bool {
		return outer.screenContains("READY_BG")
	})
	if err := rc.SendStdin([]byte("go\n")); err != nil {
		t.Fatalf("SendStdin trigger: %v", err)
	}

	// Session MUST emit MsgSessionExited promptly (not hang for 30s!) and already
	// be removed from rc.List() by the time MsgSessionExited is delivered.
	select {
	case ev := <-rc.SessionExitedCh:
		if ev.SessionID != sess.ID || ev.ExitCode != 7 {
			t.Fatalf("unexpected SessionExitedEvent: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("session hung on exit while background descendant held slave PTY open")
	}

	sessions, err := rc.List()
	if err != nil {
		t.Fatalf("List after exit: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions immediately after MsgSessionExited, got %+v", sessions)
	}
	if !outer.screenContains("FINAL_OUTPUT_BEFORE_EXIT") {
		t.Fatalf("final output before exit was not drained to client")
	}
}

func makeSmallPNG(t *testing.T, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{40, 160, 220, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestDetachedSessionKittySixelITerm2AndSwitchCleanup(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-img-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")

	d := daemon.New(sock)
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	// Control CLI creates sessions detached (no interactive window attached yet!).
	var cli *client.RPCConn
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, nil)
		if err != nil {
			return false
		}
		cli = c
		return true
	})
	defer cli.Close()

	pngB64 := makeSmallPNG(t, 40, 40)
	sixelData := `"1;1;40;40#0;2;100;0;0#0!40~-!40~-!40~-!40~-!40~-!40~-!40~`

	// Detached script probes Kitty graphics (a=q), XTWINOPS (14t, 16t), XTSMGRAPHICS (?2;1S),
	// and OSC 1337 ReportCellSize, waits for replies so we prove detached queries never hang,
	// then emits Kitty, Sixel, and iTerm2 images plus scrollback lines.
	script := fmt.Sprintf(`
stty -icanon min 1 time 0 -echo
# 1. Probe Kitty graphics query and verify ";OK" arrives ending with ESC \
printf '\033_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\033\\'
while :; do
  ch=$(dd bs=1 count=1 2>/dev/null)
  [ "$ch" = "\\" ] && break
done
# 2. Probe XTWINOPS 16t (cell pixel size) ending with 't'
printf '\033[16t'
while :; do
  ch=$(dd bs=1 count=1 2>/dev/null)
  [ "$ch" = "t" ] && break
done
# 3. Probe XTSMGRAPHICS geometry ending with 'S'
printf '\033[?2;1S'
while :; do
  ch=$(dd bs=1 count=1 2>/dev/null)
  [ "$ch" = "S" ] && break
done
# 4. Probe OSC 1337 ReportCellSize ending with '\'
printf '\033]1337;ReportCellSize\007'
while :; do
  ch=$(dd bs=1 count=1 2>/dev/null)
  [ "$ch" = "\\" ] && break
done

printf 'PROBES_OK\n'
printf '\033_Ga=T,f=100,i=1,q=2,c=4,r=2;%s\033\\\n'
i=1
while [ $i -le 18 ]; do
  printf 'BG_LOG_%%02d\n' "$i"
  i=$((i+1))
done
printf '\033P0;1;0q%s\033\\\n'
printf '\033]1337;File=inline=1;width=4;height=2:%s\007\n'
printf 'IMAGES_EMITTED_OK\n'
exec cat
`, pngB64, sixelData, pngB64)

	bgSess, err := cli.Create(protocol.CreateReq{
		Name: "bg-img",
		Cmd:  []string{"/bin/sh", "-c", script},
		Env:  []string{"TERM=xterm-256color"},
		Size: protocol.WinSize{Rows: 24, Cols: 80}, // 0x0 pixels: daemon fills default pixels
	})
	if err != nil {
		t.Fatalf("create bg-img: %v", err)
	}

	plainSess, err := cli.Create(protocol.CreateReq{
		Name: "plain",
		Cmd:  []string{"/bin/sh", "-c", `printf "PLAIN_SESSION_READY\n"; exec cat`},
		Env:  []string{"TERM=xterm-256color"},
		Size: protocol.WinSize{Rows: 16, Cols: 60},
	})
	if err != nil {
		t.Fatalf("create plain: %v", err)
	}

	// Wait while completely DETACHED for probes to succeed and all images to emit!
	waitFor(t, 4*time.Second, "detached probes + images emitted", func() bool {
		capResp, err := cli.Capture(protocol.CaptureReq{Target: bgSess.ID, IncludeScrollback: true})
		return err == nil && strings.Contains(capResp.Text, "PROBES_OK") && strings.Contains(capResp.Text, "IMAGES_EMITTED_OK")
	})

	// Now connect an interactive client (at a DIFFERENT window size 16x60, 600x320 px!)
	// and attach to bg-img!
	outer := newOuterTermSink(16, 60)
	outer.term.SetPixelSize(600, 320)
	rc, err := client.Dial(sock, outer)
	if err != nil {
		t.Fatalf("dial interactive client: %v", err)
	}
	defer rc.Close()

	attachSz := protocol.WinSize{Rows: 16, Cols: 60, XPixel: 600, YPixel: 320}
	if _, err := rc.Hello(protocol.HelloReq{
		Size:        attachSz,
		Term:        "xterm-256color",
		TermProgram: "WezTerm",
		Interactive: true,
	}); err != nil {
		t.Fatalf("hello: %v", err)
	}

	if _, err := rc.Attach(protocol.AttachReq{Target: bgSess.ID, Size: attachSz, ReplayLines: 500}); err != nil {
		t.Fatalf("attach bg-img: %v", err)
	}

	// Outer terminal MUST receive text, scrollback, AND all 3 replayed image protocols!
	waitFor(t, 3*time.Second, "replayed Kitty + Sixel + iTerm2 images on attach", func() bool {
		outer.mu.Lock()
		defer outer.mu.Unlock()
		return len(outer.term.Main.Graphics.KittyImages) == 1 &&
			outer.term.Main.Graphics.KittyImages[1] != nil &&
			len(outer.term.Main.Graphics.Kitty) == 1 &&
			len(outer.term.Main.Graphics.Sixel) == 1 &&
			len(outer.term.Main.Graphics.ITerm2) == 1
	})
	if !outer.screenContains("IMAGES_EMITTED_OK") || !outer.scrollbackContains("PROBES_OK") {
		t.Fatalf("expected text and scrollback alongside images")
	}

	// Pause on bg-img MUST report HasKittyGraphics=true (so switcher knows to clear alt Kitty placements).
	pauseResp, err := rc.PauseWithResp(true)
	if err != nil || !pauseResp.HasKittyGraphics {
		t.Fatalf("PauseWithResp on bg-img = (%+v, %v), want HasKittyGraphics=true", pauseResp, err)
	}

	// Switch to plain session (no images): outer terminal's Kitty images MUST be wiped!
	if _, err := rc.Attach(protocol.AttachReq{Target: plainSess.ID, Size: attachSz, ReplayLines: 500}); err != nil {
		t.Fatalf("attach plain: %v", err)
	}
	waitFor(t, 3*time.Second, "outer Kitty graphics cleared on switch to plain", func() bool {
		outer.mu.Lock()
		defer outer.mu.Unlock()
		return !outer.term.HasKittyGraphics() &&
			len(outer.term.Main.Graphics.Sixel) == 0 &&
			len(outer.term.Main.Graphics.ITerm2) == 0
	})
	if !outer.screenContains("PLAIN_SESSION_READY") {
		t.Fatalf("plain session text missing")
	}

	// Pause on plain session MUST report HasKittyGraphics=false.
	pausePlain, err := rc.PauseWithResp(true)
	if err != nil || pausePlain.HasKittyGraphics {
		t.Fatalf("PauseWithResp on plain = (%+v, %v), want HasKittyGraphics=false", pausePlain, err)
	}

	// Switch BACK to bg-img: all 3 images MUST reappear cleanly!
	if _, err := rc.Attach(protocol.AttachReq{Target: bgSess.ID, Size: attachSz, ReplayLines: 500}); err != nil {
		t.Fatalf("reattach bg-img: %v", err)
	}
	waitFor(t, 3*time.Second, "images restored after switching back to bg-img", func() bool {
		outer.mu.Lock()
		defer outer.mu.Unlock()
		return len(outer.term.Main.Graphics.KittyImages) == 1 &&
			len(outer.term.Main.Graphics.Kitty) == 1 &&
			len(outer.term.Main.Graphics.Sixel) == 1 &&
			len(outer.term.Main.Graphics.ITerm2) == 1
	})

	_, _ = cli.Kill("", true)
}

func TestSessionGenerationAndGuardedSend(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-gen-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")

	d := daemon.New(sock)
	d.Version = "v0.6.1-test"
	go func() {
		_ = d.Start()
	}()
	defer d.Close()

	var cli *client.RPCConn
	waitFor(t, 2*time.Second, "daemon socket", func() bool {
		c, err := client.Dial(sock, nil)
		if err != nil {
			return false
		}
		cli = c
		return true
	})
	defer cli.Close()

	// Create a session whose child writes a readiness marker, disables echo,
	// and reads lines writing them to a file without printing anything, so we
	// can verify generation bumps on input independently of output AND verify
	// rejected guarded sends write zero bytes!
	recvFile := filepath.Join(sockDir, "received.txt")
	triggerFile := filepath.Join(sockDir, "emit.trigger")
	script := fmt.Sprintf(`
stty -echo
printf 'READY_GEN\n'
while IFS= read -r line; do
  if [ "$line" = "EMIT_INVISIBLE" ]; then
    printf '\033[0m'
  elif [ "$line" = "EMIT_BYTE" ]; then
    printf 'Z'
  else
    printf '%%s\n' "$line" >> %q
    touch %q
  fi
done
`, recvFile, triggerFile)

	sess, err := cli.Create(protocol.CreateReq{
		Name: "guarded",
		Cmd:  []string{"/bin/sh", "-c", script},
		Size: protocol.WinSize{Rows: 12, Cols: 60},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	var capResp protocol.CaptureResp
	waitFor(t, 3*time.Second, "READY_GEN output", func() bool {
		r, err := cli.Capture(protocol.CaptureReq{Target: sess.ID})
		if err != nil {
			return false
		}
		capResp = r
		return strings.Contains(r.Text, "READY_GEN")
	})

	gen0 := capResp.Session.Generation
	if gen0 == 0 {
		t.Fatalf("expected non-zero generation after READY_GEN output, got 0")
	}

	// list --json equivalent reports the exact same generation.
	list, err := cli.List()
	if err != nil || len(list) != 1 || list[0].Generation != gen0 {
		t.Fatalf("list generation = %+v (err=%v), want %d", list, err, gen0)
	}

	// 1. Stale/wrong generation MUST be refused without writing anything.
	if _, err := cli.SendToSessionIfGeneration(sess.ID, []byte("WRONG_GEN\n"), gen0+99); err == nil {
		t.Fatalf("expected error for mismatched generation %d (current %d)", gen0+99, gen0)
	}
	if _, err := cli.SendToSessionIfGeneration(sess.ID, []byte("WRONG_ZERO\n"), 0); err == nil {
		t.Fatalf("expected error for stale generation 0 (current %d)", gen0)
	}
	// Generation must NOT have moved after refused sends.
	capAfterRefuse, err := cli.Capture(protocol.CaptureReq{Target: sess.ID})
	if err != nil {
		t.Fatalf("capture after refuse: %v", err)
	}
	if capAfterRefuse.Session.Generation != gen0 {
		t.Fatalf("generation moved after refused send: got %d, want %d", capAfterRefuse.Session.Generation, gen0)
	}

	// 2. Matching generation succeeds, increments generation IMMEDIATELY (even with stty -echo / zero output),
	// and writes the bytes to the PTY.
	sendResp, err := cli.SendToSessionIfGeneration(sess.ID, []byte("FIRST_OK\n"), gen0)
	if err != nil {
		t.Fatalf("guarded send with matching gen %d failed: %v", gen0, err)
	}
	if sendResp.Bytes != len("FIRST_OK\n") {
		t.Fatalf("sendResp.Bytes = %d, want %d", sendResp.Bytes, len("FIRST_OK\n"))
	}
	if sendResp.Session.Generation <= gen0 {
		t.Fatalf("generation did not increase on input: before=%d after=%d", gen0, sendResp.Session.Generation)
	}

	waitFor(t, 2*time.Second, "FIRST_OK received by child", func() bool {
		b, err := os.ReadFile(recvFile)
		return err == nil && strings.Contains(string(b), "FIRST_OK")
	})

	// 3. Reusing old gen0 MUST fail now.
	if _, err := cli.SendToSessionIfGeneration(sess.ID, []byte("STALE_RETRY\n"), gen0); err == nil {
		t.Fatalf("expected stale generation %d to be refused", gen0)
	}

	// 4. Even invisible output bytes (e.g. CSI 0 m) and single bytes bump generation!
	genBeforeInvis := sendResp.Session.Generation
	if _, err := cli.SendToSessionIfGeneration(sess.ID, []byte("EMIT_INVISIBLE\n"), genBeforeInvis); err != nil {
		t.Fatalf("send EMIT_INVISIBLE: %v", err)
	}
	// After input bump (genBeforeInvis+1), child emits "\x1b[0m" which bumps generation again!
	waitFor(t, 2*time.Second, "generation bump from invisible output bytes", func() bool {
		r, err := cli.Capture(protocol.CaptureReq{Target: sess.ID})
		return err == nil && r.Session.Generation >= genBeforeInvis+2
	})

	capBeforeSingle, err := cli.Capture(protocol.CaptureReq{Target: sess.ID})
	if err != nil {
		t.Fatalf("capture before single byte: %v", err)
	}
	genBeforeSingle := capBeforeSingle.Session.Generation
	if _, err := cli.SendToSessionIfGeneration(sess.ID, []byte("EMIT_BYTE\n"), genBeforeSingle); err != nil {
		t.Fatalf("send EMIT_BYTE: %v", err)
	}
	waitFor(t, 2*time.Second, "generation bump from single output byte", func() bool {
		r, err := cli.Capture(protocol.CaptureReq{Target: sess.ID})
		return err == nil && strings.Contains(r.Text, "Z") && r.Session.Generation >= genBeforeSingle+2
	})

	// 5. Concurrent guarded sends with the SAME expected generation:
	// strictly ONE must succeed under the session lock, and all others must fail and write nothing!
	capRace, err := cli.Capture(protocol.CaptureReq{Target: sess.ID})
	if err != nil {
		t.Fatalf("capture before race: %v", err)
	}
	raceGen := capRace.Session.Generation
	const workers = 16
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		startCh   = make(chan struct{})
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, dialErr := client.Dial(sock, nil)
			if dialErr != nil {
				t.Errorf("dial worker %d: %v", idx, dialErr)
				return
			}
			defer c.Close()
			// Pre-perform Hello so all goroutines race directly on the daemon send lock!
			if _, hErr := c.Hello(protocol.HelloReq{Interactive: false}); hErr != nil {
				t.Errorf("hello worker %d: %v", idx, hErr)
				return
			}
			<-startCh
			payload := fmt.Sprintf("RACE_WINNER_%d\n", idx)
			if _, sErr := c.SendToSessionIfGeneration(sess.ID, []byte(payload), raceGen); sErr == nil {
				succeeded.Add(1)
			}
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(startCh)
	wg.Wait()

	if got := succeeded.Load(); got != 1 {
		t.Fatalf("concurrent guarded sends: %d succeeded, want exactly 1", got)
	}

	// Verify file contents: FIRST_OK + exactly one RACE_WINNER_*, and ZERO rejected payloads!
	waitFor(t, 2*time.Second, "race winner flushed to file", func() bool {
		b, err := os.ReadFile(recvFile)
		return err == nil && strings.Contains(string(b), "RACE_WINNER_")
	})
	time.Sleep(100 * time.Millisecond)
	gotBytes, err := os.ReadFile(recvFile)
	if err != nil {
		t.Fatalf("read recvFile: %v", err)
	}
	gotLines := strings.Split(strings.TrimSpace(string(gotBytes)), "\n")
	if len(gotLines) != 2 || gotLines[0] != "FIRST_OK" || !strings.HasPrefix(gotLines[1], "RACE_WINNER_") {
		t.Fatalf("unexpected received lines (rejected sends leaked?): %q", gotLines)
	}

	_, _ = cli.Kill("", true)
}

func TestGuardedSendRefusedByOlderDaemon(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mplex-oldd-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "old.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var sendFramesReceived atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					frame, err := protocol.ReadFrame(c)
					if err != nil {
						return
					}
					switch frame.Type {
					case protocol.MsgHello:
						// Emulate v0.6.0 daemon: has SupportsLiveUpgrade, lacks SupportsGuardedSend.
						_ = protocol.WriteJSON(c, protocol.MsgHelloResp, protocol.HelloResp{
							ClientID:            "c1",
							DaemonVersion:       "v0.6.0",
							SupportsLiveUpgrade: true,
						})
					case protocol.MsgSendReq:
						sendFramesReceived.Add(1)
						var req protocol.SendReq
						_ = protocol.DecodeJSON(frame.Payload, &req)
						_ = protocol.WriteJSON(c, protocol.MsgSendResp, protocol.SendResp{
							Session: protocol.SessionInfo{ID: "s1", Name: req.Target},
							Bytes:   len(req.Data),
						})
					case protocol.MsgSendGuardedReq:
						sendFramesReceived.Add(1)
					}
				}
			}(conn)
		}
	}()

	rc, err := client.Dial(sock, nil)
	if err != nil {
		t.Fatalf("dial old daemon: %v", err)
	}
	defer rc.Close()

	// Guarded send MUST be refused immediately without sending any send frame.
	if _, err := rc.SendToSessionIfGeneration("main", []byte("should-not-write"), 0); err == nil {
		t.Fatalf("expected older daemon to refuse guarded send, got nil error")
	} else if !strings.Contains(err.Error(), "--if-generation") {
		t.Fatalf("unexpected error from older daemon refusal: %v", err)
	}
	if got := sendFramesReceived.Load(); got != 0 {
		t.Fatalf("client sent %d send frames to older daemon; must send 0", got)
	}

	// Plain unguarded send MUST still succeed against the older daemon.
	resp, err := rc.SendToSession("main", []byte("ok"))
	if err != nil || resp.Bytes != 2 {
		t.Fatalf("plain SendToSession against older daemon failed: resp=%+v err=%v", resp, err)
	}
	if got := sendFramesReceived.Load(); got != 1 {
		t.Fatalf("expected 1 plain send frame, got %d", got)
	}
}
