package switcher

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EricWF/mplex/internal/protocol"
)

func TestSwitcherPreferCreateAndExitOnEsc(t *testing.T) {
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "main", Attached: true},
		{ID: "s2", Name: "api", Attached: false},
	}

	// 1. PreferCreate=true: pressing Enter immediately creates a new session
	// instead of selecting/stealing "main".
	inCh := make(chan []byte, 4)
	inCh <- []byte{'\r'}
	var out bytes.Buffer
	res := Run(Config{
		PreferCreate: true,
		ExitOnEsc:    true,
		Rows:         24,
		Cols:         100,
		InputCh:      inCh,
		Out:          &out,
		Callbacks: Callbacks{
			ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
		},
	})
	if res.Action != ActionCreate || res.Target != "" {
		t.Fatalf("expected ActionCreate with empty target, got %+v", res)
	}

	// 2. PreferCreate=false when CurrentSessionID=="": prefers detached "api"
	// over attached "main".
	inCh2 := make(chan []byte, 4)
	inCh2 <- []byte{'\r'}
	out.Reset()
	res2 := Run(Config{
		PreferCreate: false,
		ExitOnEsc:    true,
		Rows:         24,
		Cols:         100,
		InputCh:      inCh2,
		Out:          &out,
		Callbacks: Callbacks{
			ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
		},
	})
	if res2.Action != ActionSelect || res2.Target != "s2" {
		t.Fatalf("expected detached session s2 to be pre-selected, got %+v", res2)
	}

	// 3. ExitOnEsc=true: first Esc clears query, second Esc exits cleanly (ActionDetach).
	inCh3 := make(chan []byte, 4)
	inCh3 <- []byte("foo")
	inCh3 <- []byte{0x1b}
	inCh3 <- []byte{0x1b}
	out.Reset()
	res3 := Run(Config{
		PreferCreate: true,
		ExitOnEsc:    true,
		Rows:         24,
		Cols:         100,
		InputCh:      inCh3,
		Out:          &out,
		Callbacks: Callbacks{
			ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
		},
	})
	if res3.Action != ActionDetach {
		t.Fatalf("expected ActionDetach on Esc with empty query, got %+v", res3)
	}
}

func TestSwitcherPreviewScrollAndResetOnSelectionChange(t *testing.T) {
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "logs", Scrollback: 25},
		{ID: "s2", Name: "api", Scrollback: 10},
	}

	// Simulate 30 total lines for s1, 15 for s2.
	makePreview := func(target string, rows, cols, scrollOffset int) (protocol.PreviewResp, error) {
		total := 30
		if target == "s2" {
			total = 15
		}
		maxOff := total - rows
		if maxOff < 0 {
			maxOff = 0
		}
		if scrollOffset < 0 {
			scrollOffset = 0
		}
		if scrollOffset > maxOff {
			scrollOffset = maxOff
		}
		end := total - scrollOffset
		start := end - rows
		if start < 0 {
			start = 0
		}
		lines := make([]string, 0, end-start)
		for i := start + 1; i <= end; i++ {
			lines = append(lines, fmt.Sprintf("%s-line-%02d", target, i))
		}
		return protocol.PreviewResp{
			Lines:        lines,
			TotalLines:   total,
			ScrollOffset: scrollOffset,
		}, nil
	}

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			CurrentSessionID: "s1",
			Rows:             16, // preview viewport = 10 rows
			Cols:             100,
			AllowCancel:      true,
			Out:              &out,
			Callbacks: Callbacks{
				ListSessions:       func() ([]protocol.SessionInfo, error) { return sessions, nil },
				GetPreviewScrolled: makePreview,
			},
		},
		rows:         16,
		cols:         100,
		previewCache: make(map[string]previewCacheEntry),
	}
	st.reloadSessions()
	st.rebuildEntries()
	st.selectInitial()
	st.syncSelectionScroll()
	st.ensurePreview()
	st.render()

	if st.previewScroll != 0 {
		t.Fatalf("initial previewScroll = %d, want 0", st.previewScroll)
	}
	if strings.Contains(out.String(), "↑") {
		t.Fatalf("unexpected scroll badge at offset 0")
	}

	// Alt+Up (\x1b[1;3A) scrolls preview up 1 line.
	st.handleInput([]byte("\x1b[1;3A"))
	st.ensurePreview()
	if st.previewScroll != 1 {
		t.Fatalf("after Alt+Up: previewScroll = %d, want 1", st.previewScroll)
	}

	// Shift+Up (\x1b[1;2A) scrolls up 1 more line (-> 2).
	st.handleInput([]byte("\x1b[1;2A"))
	st.ensurePreview()
	if st.previewScroll != 2 {
		t.Fatalf("after Shift+Up: previewScroll = %d, want 2", st.previewScroll)
	}

	// Ctrl+B (0x02) pages preview up by 5 lines (-> 7).
	st.handleInput([]byte{0x02})
	st.ensurePreview()
	if st.previewScroll != 7 {
		t.Fatalf("after Ctrl+B: previewScroll = %d, want 7", st.previewScroll)
	}
	out.Reset()
	st.render()
	if !strings.Contains(out.String(), "↑7 lines") {
		t.Fatalf("expected '↑7 lines' scroll indicator in preview header, got:\n%s", out.String())
	}

	// Ctrl+F (0x06) pages preview down by 5 lines (-> 2).
	st.handleInput([]byte{0x06})
	st.ensurePreview()
	if st.previewScroll != 2 {
		t.Fatalf("after Ctrl+F: previewScroll = %d, want 2", st.previewScroll)
	}

	// Alt+Down (\x1b[1;3B) and Shift+Down (\x1b[1;2B) scroll down to 0.
	st.handleInput([]byte("\x1b[1;3B\x1b[1;2B"))
	st.ensurePreview()
	if st.previewScroll != 0 {
		t.Fatalf("after Alt+Down + Shift+Down: previewScroll = %d, want 0", st.previewScroll)
	}

	// Mouse wheel up over preview pane (x > leftW) scrolls preview, NOT session list!
	leftW, _ := st.splitWidths()
	wheelUpRight := fmt.Sprintf("\x1b[<64;%d;10M", leftW+5)
	st.handleInput([]byte(wheelUpRight))
	st.ensurePreview()
	if st.selected != 0 || st.previewScroll != 3 {
		t.Fatalf("after wheel up on preview: selected=%d previewScroll=%d, want 0, 3", st.selected, st.previewScroll)
	}

	// Overshooting scroll clamps cleanly to maxOffset (30 - 10 = 20).
	for i := 0; i < 10; i++ {
		st.handleInput([]byte{0x02}) // Ctrl+B (+5 each)
		st.ensurePreview()
	}
	if st.previewScroll != 20 {
		t.Fatalf("expected clamped previewScroll=20, got %d", st.previewScroll)
	}

	// Mouse wheel down over left session list (x <= leftW) moves selection AND resets previewScroll to 0!
	wheelDownLeft := fmt.Sprintf("\x1b[<65;%d;10M", leftW-2)
	st.handleInput([]byte(wheelDownLeft))
	st.ensurePreview()
	if st.selected != 1 {
		t.Fatalf("after wheel down on list: selected=%d, want 1", st.selected)
	}
	if st.previewScroll != 0 {
		t.Fatalf("expected previewScroll reset to 0 on selection change, got %d", st.previewScroll)
	}
}

func TestSwitcherActivityAndBellBadges(t *testing.T) {
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "cur", Attached: true},
		{ID: "s2", Name: "other", Attached: true},
		{ID: "s3", Name: "unread", Attached: false, UnreadOutput: true},
		{ID: "s4", Name: "alert", Attached: false, UnreadOutput: true, HasBell: true},
		{ID: "s5", Name: "idle", Attached: false},
	}

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			CurrentSessionID: "s1",
			Rows:             24,
			Cols:             110,
			AllowCancel:      true,
			Out:              &out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
				GetPreviewScrolled: func(target string, rows, cols, scrollOffset int) (protocol.PreviewResp, error) {
					return protocol.PreviewResp{Lines: []string{"preview-" + target}}, nil
				},
			},
		},
		rows:         24,
		cols:         110,
		previewCache: make(map[string]previewCacheEntry),
	}
	st.reloadSessions()
	st.rebuildEntries()
	st.selectInitial()
	st.ensurePreview()
	st.render()

	frame := out.String()
	// Green dot preserved for current session, yellow dot preserved for attached-in-another-window.
	if !strings.Contains(frame, "\x1b[32m●\x1b[0m") {
		t.Fatalf("missing green current-session dot")
	}
	if !strings.Contains(frame, "\x1b[33m●\x1b[0m") {
		t.Fatalf("missing yellow attached-elsewhere dot")
	}
	// Cyan dot + new badge for unread session.
	if !strings.Contains(frame, "\x1b[36m●\x1b[0m") || !strings.Contains(frame, "\x1b[36mnew\x1b[0m") {
		t.Fatalf("missing cyan unread indicator/badge")
	}
	// Red bell symbol + ! badge for bell session.
	if !strings.Contains(frame, "\x1b[1;31m◆\x1b[0m") || !strings.Contains(frame, "\x1b[1;31m!\x1b[0m") {
		t.Fatalf("missing bell indicator/badge")
	}

	// Move selection to "unread" (s3) -> preview header must show "● new".
	st.selected = 2
	st.ensurePreview()
	out.Reset()
	st.render()
	if !strings.Contains(out.String(), "· ● new") {
		t.Fatalf("expected unread badge in preview header, got:\n%s", out.String())
	}

	// Move selection to "alert" (s4) -> preview header must show "! bell".
	st.selected = 3
	st.ensurePreview()
	out.Reset()
	st.render()
	if !strings.Contains(out.String(), "· ! bell") {
		t.Fatalf("expected bell badge in preview header, got:\n%s", out.String())
	}
}

type syncWriteCounter struct {
	mu     sync.Mutex
	writes int
	buf    bytes.Buffer
}

func (w *syncWriteCounter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	return w.buf.Write(p)
}

func (w *syncWriteCounter) snapshot() (int, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes, w.buf.String()
}

func TestSwitcherLiveRefreshRerendersOnlyOnChange(t *testing.T) {
	var dataMu sync.Mutex
	curSessions := []protocol.SessionInfo{
		{ID: "s1", Name: "build", Attached: false},
	}
	curPreview := []string{"compiling..."}

	inCh := make(chan []byte, 4)
	out := &syncWriteCounter{}

	doneCh := make(chan Result, 1)
	go func() {
		doneCh <- Run(Config{
			ExitOnEsc:       true,
			Rows:            20,
			Cols:            100,
			RefreshInterval: 20 * time.Millisecond,
			InputCh:         inCh,
			Out:             out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					dataMu.Lock()
					defer dataMu.Unlock()
					cp := make([]protocol.SessionInfo, len(curSessions))
					copy(cp, curSessions)
					return cp, nil
				},
				GetPreviewScrolled: func(target string, rows, cols, scrollOffset int) (protocol.PreviewResp, error) {
					dataMu.Lock()
					defer dataMu.Unlock()
					cp := append([]string(nil), curPreview...)
					return protocol.PreviewResp{Lines: cp, TotalLines: len(cp)}, nil
				},
			},
		})
	}()

	// Wait for initial render (1 init escape + 1 initial frame = 2 writes).
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, s := out.snapshot()
		if strings.Contains(s, "compiling...") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	initialWrites, _ := out.snapshot()

	// Wait through several 20ms ticks with NO data changes: write count must NOT increase!
	time.Sleep(90 * time.Millisecond)
	afterIdleWrites, _ := out.snapshot()
	if afterIdleWrites != initialWrites {
		t.Fatalf("expected 0 extra renders while idle, writes grew from %d to %d", initialWrites, afterIdleWrites)
	}

	// Now mutate preview and bell status -> ticker must detect change and re-render!
	dataMu.Lock()
	curSessions[0].HasBell = true
	curSessions[0].UnreadOutput = true
	curPreview = []string{"BUILD PASSED"}
	dataMu.Unlock()

	deadline = time.Now().Add(time.Second)
	updated := false
	for time.Now().Before(deadline) {
		_, s := out.snapshot()
		if strings.Contains(s, "BUILD PASSED") && strings.Contains(s, "! bell") {
			updated = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !updated {
		t.Fatalf("live refresh did not re-render updated preview & bell badge")
	}

	// Exit cleanly via Esc.
	inCh <- []byte{0x1b}
	select {
	case res := <-doneCh:
		if res.Action != ActionDetach {
			t.Fatalf("expected ActionDetach, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("switcher did not exit cleanly")
	}
}

func TestSwitcherAsyncExternalEvents(t *testing.T) {
	// 1. EventSessionLost while open: clears AllowCancel, updates notice, enables ExitOnEsc.
	var mu sync.Mutex
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "foo", Attached: true},
	}
	inCh := make(chan []byte, 4)
	evCh := make(chan ExternalEvent, 4)
	out := &syncWriteCounter{}
	doneCh := make(chan Result, 1)

	go func() {
		doneCh <- Run(Config{
			CurrentSessionID: "s1",
			AllowCancel:      true,
			ExitOnEsc:        false,
			Rows:             24,
			Cols:             100,
			RefreshInterval:  -1,
			InputCh:          inCh,
			EventCh:          evCh,
			Out:              out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					mu.Lock()
					defer mu.Unlock()
					cp := make([]protocol.SessionInfo, len(sessions))
					copy(cp, sessions)
					return cp, nil
				},
			},
		})
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, s := out.snapshot(); strings.Contains(s, "foo") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	evCh <- ExternalEvent{
		Kind:   EventSessionLost,
		Notice: `Session "foo" attached by another client`,
	}

	deadline = time.Now().Add(time.Second)
	sawNotice := false
	for time.Now().Before(deadline) {
		if _, s := out.snapshot(); strings.Contains(s, `Session "foo" attached by another client`) {
			sawNotice = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sawNotice {
		t.Fatalf("switcher did not render EventSessionLost notice")
	}

	// Pressing Esc must now exit cleanly (ActionDetach), NOT ActionCancel!
	inCh <- []byte{0x1b}
	select {
	case res := <-doneCh:
		if res.Action != ActionDetach {
			t.Fatalf("expected ActionDetach after EventSessionLost + Esc, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("switcher did not exit on Esc after EventSessionLost")
	}

	// 2. EventForceDetach immediately exits with ForcedDetach=true.
	evCh2 := make(chan ExternalEvent, 2)
	doneCh2 := make(chan Result, 1)
	go func() {
		doneCh2 <- Run(Config{
			Rows:            24,
			Cols:            80,
			RefreshInterval: -1,
			InputCh:         make(chan []byte),
			EventCh:         evCh2,
			Out:             &syncWriteCounter{},
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
			},
		})
	}()
	evCh2 <- ExternalEvent{Kind: EventForceDetach, Notice: "mplex: detached"}
	select {
	case res := <-doneCh2:
		if res.Action != ActionDetach || !res.ForcedDetach || res.Notice != "mplex: detached" {
			t.Fatalf("unexpected force-detach result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("switcher did not exit on EventForceDetach")
	}

	// 3. EventDaemonClosed immediately exits with DaemonClosed=true.
	evCh3 := make(chan ExternalEvent, 2)
	doneCh3 := make(chan Result, 1)
	go func() {
		doneCh3 <- Run(Config{
			Rows:            24,
			Cols:            80,
			RefreshInterval: -1,
			InputCh:         make(chan []byte),
			EventCh:         evCh3,
			Out:             &syncWriteCounter{},
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
			},
		})
	}()
	evCh3 <- ExternalEvent{Kind: EventDaemonClosed}
	select {
	case res := <-doneCh3:
		if res.Action != ActionDetach || !res.DaemonClosed {
			t.Fatalf("unexpected daemon-closed result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("switcher did not exit on EventDaemonClosed")
	}
}

func entrySessionIDs(entries []listEntry) []string {
	var ids []string
	for _, e := range entries {
		if !e.isCreate {
			ids = append(ids, e.result.Session.ID)
		}
	}
	return ids
}

func assertIDOrder(t *testing.T, got, want []string, ctx string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", ctx, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", ctx, got, want)
		}
	}
}

func TestSwitcherStableOrderAcrossLiveRefreshes(t *testing.T) {
	now := time.Now()
	curList := []protocol.SessionInfo{
		{ID: "s1", Name: "agent-a", LastActiveAt: now},
		{ID: "s2", Name: "agent-b", LastActiveAt: now.Add(-1 * time.Second)},
		{ID: "s3", Name: "tests", LastActiveAt: now.Add(-2 * time.Minute)},
	}

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			CurrentSessionID: "s1",
			Rows:             24,
			Cols:             100,
			AllowCancel:      true,
			Out:              &out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					cp := make([]protocol.SessionInfo, len(curList))
					copy(cp, curList)
					return cp, nil
				},
			},
		},
		rows:         24,
		cols:         100,
		previewCache: make(map[string]previewCacheEntry),
	}

	// Initial open populates active-first order from daemon.
	st.reloadSessions()
	st.rebuildEntries()
	st.selectInitial()
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2", "s3"}, "initial order")

	// Move highlight to s2 (index 1).
	st.moveSelection(1)
	if st.currentSelectedID() != "s2" || st.selected != 1 {
		t.Fatalf("expected s2 selected at index 1, got id=%q idx=%d", st.currentSelectedID(), st.selected)
	}

	// Daemon re-sorts because s2 produced output (still within "now" age bucket):
	// order must NOT jump and liveRefresh must report no UI change.
	curList = []protocol.SessionInfo{
		{ID: "s2", Name: "agent-b", LastActiveAt: time.Now()},
		{ID: "s1", Name: "agent-a", LastActiveAt: now},
		{ID: "s3", Name: "tests", LastActiveAt: now.Add(-2 * time.Minute)},
	}
	if changed := st.liveRefresh(); changed {
		t.Fatalf("expected no UI change when only daemon order and sub-10s timestamp changed")
	}
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2", "s3"}, "after order flip")
	if st.currentSelectedID() != "s2" || st.selected != 1 {
		t.Fatalf("selection moved unexpectedly: id=%q idx=%d", st.currentSelectedID(), st.selected)
	}

	// s3 becomes active with a bell & unread output -> daemon puts s3 first,
	// but switcher updates s3's metadata IN PLACE at index 2 without moving it.
	curList = []protocol.SessionInfo{
		{ID: "s3", Name: "tests", FgCommand: "pytest", UnreadOutput: true, HasBell: true, LastActiveAt: time.Now()},
		{ID: "s2", Name: "agent-b", LastActiveAt: time.Now()},
		{ID: "s1", Name: "agent-a", LastActiveAt: now},
	}
	if changed := st.liveRefresh(); !changed {
		t.Fatalf("expected UI change when s3 bell/unread/fg_command updated")
	}
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2", "s3"}, "after s3 activity")
	if !st.entries[2].result.Session.HasBell || st.entries[2].result.Session.FgCommand != "pytest" {
		t.Fatalf("expected s3 metadata updated in place, got %+v", st.entries[2].result.Session)
	}
	if st.currentSelectedID() != "s2" || st.selected != 1 {
		t.Fatalf("selection should remain on s2 at index 1, got id=%q idx=%d", st.currentSelectedID(), st.selected)
	}

	// Brand-new session s4 is created externally (daemon puts it first as newest):
	// it must append at the end (index 3, right above "+ New session") so rows 0..2 never shift!
	curList = []protocol.SessionInfo{
		{ID: "s4", Name: "worker", LastActiveAt: time.Now()},
		{ID: "s3", Name: "tests", FgCommand: "pytest", UnreadOutput: true, HasBell: true, LastActiveAt: time.Now()},
		{ID: "s2", Name: "agent-b", LastActiveAt: time.Now()},
		{ID: "s1", Name: "agent-a", LastActiveAt: now},
	}
	if changed := st.liveRefresh(); !changed {
		t.Fatalf("expected UI change when new session s4 appeared")
	}
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2", "s3", "s4"}, "after external creation")
	if !st.entries[4].isCreate {
		t.Fatalf("expected '+ New session' at final index 4")
	}
	if st.currentSelectedID() != "s2" || st.selected != 1 {
		t.Fatalf("selection shifted on external creation: id=%q idx=%d", st.currentSelectedID(), st.selected)
	}

	// Move selection to s3 (index 2), then s1 exits externally:
	// s2, s3, s4 keep relative order and selection stays on s3 (now index 1).
	st.moveSelection(1)
	if st.currentSelectedID() != "s3" {
		t.Fatalf("expected s3 selected, got %q", st.currentSelectedID())
	}
	curList = []protocol.SessionInfo{
		{ID: "s4", Name: "worker", LastActiveAt: time.Now()},
		{ID: "s3", Name: "tests", FgCommand: "pytest", UnreadOutput: true, HasBell: true, LastActiveAt: time.Now()},
		{ID: "s2", Name: "agent-b", LastActiveAt: time.Now()},
	}
	if changed := st.liveRefresh(); !changed {
		t.Fatalf("expected UI change when s1 exited")
	}
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s2", "s3", "s4"}, "after s1 exit")
	if st.currentSelectedID() != "s3" || st.selected != 1 {
		t.Fatalf("expected selection preserved on s3 at index 1, got id=%q idx=%d", st.currentSelectedID(), st.selected)
	}

	// Highlight "+ New session" and create s5 externally: "+ New session" stays selected.
	st.selected = len(st.entries) - 1
	if !st.entries[st.selected].isCreate {
		t.Fatalf("expected create row selected")
	}
	curList = append([]protocol.SessionInfo{{ID: "s5", Name: "deploy", LastActiveAt: time.Now()}}, curList...)
	if changed := st.liveRefresh(); !changed {
		t.Fatalf("expected UI change when s5 appeared")
	}
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s2", "s3", "s4", "s5"}, "after s5 creation")
	if !st.entries[st.selected].isCreate || st.selected != 4 {
		t.Fatalf("expected '+ New session' to remain selected at index 4, got idx=%d isCreate=%v", st.selected, st.entries[st.selected].isCreate)
	}
}

func TestSwitcherStableOrderWithActiveSearchQuery(t *testing.T) {
	now := time.Now()
	curList := []protocol.SessionInfo{
		{ID: "s1", Name: "work-a", Title: "build", LastActiveAt: now},
		{ID: "s2", Name: "work-b", Title: "build", LastActiveAt: now.Add(-1 * time.Minute)},
		{ID: "s3", Name: "logs", Title: "tail", LastActiveAt: now.Add(-2 * time.Minute)},
	}

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			Rows: 24,
			Cols: 100,
			Out:  &out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					cp := make([]protocol.SessionInfo, len(curList))
					copy(cp, curList)
					return cp, nil
				},
			},
		},
		rows:         24,
		cols:         100,
		previewCache: make(map[string]previewCacheEntry),
	}
	st.reloadSessions()
	st.rebuildEntries()
	st.selectInitial()

	// Type "work" -> equal-score matches s1, s2 appear in pinned open-time order.
	st.handleInput([]byte("work"))
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2"}, "initial query 'work'")

	// Live refresh flips daemon order and updates s2.LastActiveAt -> order must stay [s1, s2].
	curList = []protocol.SessionInfo{
		{ID: "s2", Name: "work-b", Title: "build", UnreadOutput: true, LastActiveAt: time.Now()},
		{ID: "s1", Name: "work-a", Title: "build", LastActiveAt: now},
		{ID: "s3", Name: "logs", Title: "tail", LastActiveAt: now.Add(-2 * time.Minute)},
	}
	st.liveRefresh()
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2"}, "query 'work' after live refresh")

	// Clear query (Ctrl+U) and search by Title ("build"): even if s1's dynamic title
	// grows much longer (lowering its fuzzy score below s2), live refresh must NOT swap rows.
	st.handleInput([]byte{0x15})
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2", "s3"}, "after clearing query")

	st.handleInput([]byte("build"))
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2"}, "initial query 'build'")

	curList = []protocol.SessionInfo{
		{ID: "s2", Name: "work-b", Title: "build", UnreadOutput: true, LastActiveAt: time.Now()},
		{ID: "s1", Name: "work-a", Title: "spinner: very long dynamic build progress title 1234567890", LastActiveAt: now},
		{ID: "s3", Name: "logs", Title: "tail", LastActiveAt: now.Add(-2 * time.Minute)},
	}
	st.liveRefresh()
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2"}, "query 'build' after title length change")
}

func TestSwitcherStableOrderOnRenameKillAndEvents(t *testing.T) {
	now := time.Now()
	curList := []protocol.SessionInfo{
		{ID: "s1", Name: "alpha", Attached: true, LastActiveAt: now},
		{ID: "s2", Name: "beta", LastActiveAt: now.Add(-1 * time.Minute)},
		{ID: "s3", Name: "gamma", LastActiveAt: now.Add(-2 * time.Minute)},
	}

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			CurrentSessionID: "s1",
			Rows:             24,
			Cols:             100,
			AllowCancel:      true,
			Out:              &out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					cp := make([]protocol.SessionInfo, len(curList))
					copy(cp, curList)
					return cp, nil
				},
				Rename: func(target, newName string) (protocol.SessionInfo, error) {
					// Simulate daemon returning sessions in newly re-sorted order on reload.
					curList = []protocol.SessionInfo{
						{ID: "s3", Name: "gamma", LastActiveAt: time.Now()},
						{ID: "s2", Name: newName, LastActiveAt: now.Add(-1 * time.Minute)},
						{ID: "s1", Name: "alpha", Attached: true, LastActiveAt: now},
					}
					return curList[1], nil
				},
				KillSession: func(target string) error {
					// Simulate daemon returning remaining sessions in flipped order.
					curList = []protocol.SessionInfo{
						{ID: "s3", Name: "gamma", LastActiveAt: time.Now()},
						{ID: "s1", Name: "alpha", Attached: true, LastActiveAt: now},
					}
					return nil
				},
			},
		},
		rows:         24,
		cols:         100,
		previewCache: make(map[string]previewCacheEntry),
	}

	st.reloadSessions()
	st.rebuildEntries()
	st.selectInitial()
	st.moveSelection(1) // highlight s2 ("beta")

	// Rename s2 -> "beta-2": s3 must NOT jump ahead of s1, and s2 stays selected at index 1.
	st.handleInput([]byte{0x12}) // Ctrl+R
	st.handleInput([]byte("-2\r"))
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s2", "s3"}, "after rename")
	if st.entries[1].result.Session.Name != "beta-2" || st.currentSelectedID() != "s2" || st.selected != 1 {
		t.Fatalf("unexpected state after rename: entry=%+v selected=%d", st.entries[1].result.Session, st.selected)
	}

	// Kill s2 via delete mode (Ctrl+X pre-marks s2 -> Enter confirms -> y executes):
	// remaining sessions stay [s1, s3] without s3 jumping ahead of s1.
	st.handleInput([]byte{0x18}) // Ctrl+X (enter delete mode, pre-marks s2)
	st.handleInput([]byte{'\r'}) // Enter (confirm batch kill)
	st.handleInput([]byte("y"))  // y (execute)
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s3"}, "after kill")
	if st.currentSelectedID() != "s3" || st.selected != 1 {
		t.Fatalf("expected s3 at index 1 after killing s2, got id=%q idx=%d", st.currentSelectedID(), st.selected)
	}

	// Verify EventRefresh in Run preserves pinned order and keeps cursor on the same session.
	var mu sync.Mutex
	evList := []protocol.SessionInfo{
		{ID: "s1", Name: "alpha", Attached: true},
		{ID: "s2", Name: "beta", Attached: false},
		{ID: "s3", Name: "gamma", Attached: false},
	}
	inCh := make(chan []byte, 4)
	evCh := make(chan ExternalEvent, 4)
	evOut := &syncWriteCounter{}
	doneCh := make(chan Result, 1)
	go func() {
		doneCh <- Run(Config{
			CurrentSessionID: "s1",
			AllowCancel:      true,
			Rows:             24,
			Cols:             100,
			RefreshInterval:  -1,
			InputCh:          inCh,
			EventCh:          evCh,
			Out:              evOut,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					mu.Lock()
					defer mu.Unlock()
					cp := make([]protocol.SessionInfo, len(evList))
					copy(cp, evList)
					return cp, nil
				},
			},
		})
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, s := evOut.snapshot(); strings.Contains(s, "gamma") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Move highlight from s1 (0) -> s2 (1) and wait for the render to complete
	// before delivering EventRefresh so channel select order is deterministic.
	writesBeforeMove, _ := evOut.snapshot()
	inCh <- []byte("\x1b[B")
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if w, _ := evOut.snapshot(); w > writesBeforeMove {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Fire EventRefresh with flipped daemon list where s3 is first and s1 exited.
	// Order must stay [s2, s3] and selection must remain on s2!
	mu.Lock()
	evList = []protocol.SessionInfo{
		{ID: "s3", Name: "gamma", Attached: false},
		{ID: "s2", Name: "beta", Attached: false},
	}
	mu.Unlock()
	evCh <- ExternalEvent{Kind: EventRefresh, Notice: "reloaded"}

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, s := evOut.snapshot(); strings.Contains(s, "reloaded") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Pressing Enter immediately must select s2 (still selected, not jumped to s3).
	inCh <- []byte{'\r'}
	select {
	case res := <-doneCh:
		if res.Action != ActionSelect || res.Target != "s2" {
			t.Fatalf("expected s2 to remain selected after EventRefresh, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("switcher did not exit after EventRefresh + Enter")
	}
}

func TestSwitcherReopenPicksUpFreshActiveFirstOrder(t *testing.T) {
	var mu sync.Mutex
	curList := []protocol.SessionInfo{
		{ID: "s1", Name: "first", Attached: false},
		{ID: "s2", Name: "second", Attached: false},
	}

	listFn := func() ([]protocol.SessionInfo, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]protocol.SessionInfo, len(curList))
		copy(cp, curList)
		return cp, nil
	}

	// First open: pins [s1, s2]. Even after daemon flips order to [s2, s1] and live
	// refresh runs, pressing Enter selects s1 (row 0, not s2!).
	inCh1 := make(chan []byte, 4)
	out1 := &syncWriteCounter{}
	doneCh1 := make(chan Result, 1)
	go func() {
		doneCh1 <- Run(Config{
			ExitOnEsc:       true,
			Rows:            20,
			Cols:            100,
			RefreshInterval: 15 * time.Millisecond,
			InputCh:         inCh1,
			Out:             out1,
			Callbacks: Callbacks{
				ListSessions: listFn,
			},
		})
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, s := out1.snapshot(); strings.Contains(s, "first") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Flip daemon order while switcher is open and let liveRefresh tick.
	mu.Lock()
	curList = []protocol.SessionInfo{
		{ID: "s2", Name: "second", Attached: false, UnreadOutput: true},
		{ID: "s1", Name: "first", Attached: false},
	}
	mu.Unlock()

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, s := out1.snapshot(); strings.Contains(s, "new") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Press Down then Enter: since order stayed [s1, s2] and initial selection was s1 (index 0),
	// Down moves to s2 (index 1).
	inCh1 <- []byte("\x1b[B\r")
	select {
	case res := <-doneCh1:
		if res.Action != ActionSelect || res.Target != "s2" {
			t.Fatalf("first open: expected Down+Enter to select s2, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("first switcher did not exit")
	}

	// Second open: fresh switcher instance picks up daemon's new active-first order [s2, s1],
	// so pressing Enter immediately selects s2 (now index 0)!
	inCh2 := make(chan []byte, 4)
	inCh2 <- []byte{'\r'}
	res2 := Run(Config{
		ExitOnEsc:       true,
		Rows:            20,
		Cols:            100,
		RefreshInterval: -1,
		InputCh:         inCh2,
		Out:             &bytes.Buffer{},
		Callbacks: Callbacks{
			ListSessions: listFn,
		},
	})
	if res2.Action != ActionSelect || res2.Target != "s2" {
		t.Fatalf("second open: expected Enter to select newly active s2 first, got %+v", res2)
	}
}

func TestSwitcherCtrlDDetachesAndCtrlQIsIgnored(t *testing.T) {
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "main", Attached: true},
	}

	// Ctrl+Q (0x11) must NOT detach; Ctrl+D (0x04) must detach cleanly.
	inCh := make(chan []byte, 4)
	inCh <- []byte{0x11} // Ctrl+Q (ignored)
	inCh <- []byte{0x04} // Ctrl+D (detach)
	var out bytes.Buffer
	res := Run(Config{
		CurrentSessionID: "s1",
		AllowCancel:      true,
		Rows:             24,
		Cols:             100,
		RefreshInterval:  -1,
		InputCh:          inCh,
		Out:              &out,
		Callbacks: Callbacks{
			ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
		},
	})
	if res.Action != ActionDetach {
		t.Fatalf("expected ActionDetach on Ctrl+D, got %+v", res)
	}
	frame := out.String()
	if strings.Contains(frame, "Ctrl+Q") {
		t.Fatalf("footer should no longer advertise Ctrl+Q")
	}
	if !strings.Contains(frame, "Ctrl+D:detach") {
		t.Fatalf("expected Ctrl+D:detach hint in footer")
	}
}

func TestSwitcherDeleteModeBatchSelectionAndConfirm(t *testing.T) {
	curList := []protocol.SessionInfo{
		{ID: "s1", Name: "keep-me", Attached: true},
		{ID: "s2", Name: "tmp-1"},
		{ID: "s3", Name: "tmp-2"},
		{ID: "s4", Name: "tmp-3"},
	}
	var killed []string

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			CurrentSessionID: "s1",
			AllowCancel:      true,
			Rows:             24,
			Cols:             110,
			Out:              &out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					cp := make([]protocol.SessionInfo, len(curList))
					copy(cp, curList)
					return cp, nil
				},
				KillSession: func(target string) error {
					killed = append(killed, target)
					next := curList[:0]
					for _, s := range curList {
						if s.ID != target {
							next = append(next, s)
						}
					}
					curList = next
					return nil
				},
			},
		},
		rows:         24,
		cols:         110,
		previewCache: make(map[string]previewCacheEntry),
	}

	st.reloadSessions()
	st.rebuildEntries()
	st.selectInitial() // starts on s1 (index 0)

	// Move to s2 (index 1) and press Ctrl+X -> enters delete mode with s2 pre-marked!
	st.moveSelection(1)
	st.handleInput([]byte{0x18})
	if st.mode != modeDelete || !st.deleteMarked["s2"] || len(st.markedTargets()) != 1 {
		t.Fatalf("expected modeDelete with s2 pre-marked, mode=%v marked=%v", st.mode, st.deleteMarked)
	}

	// Render in delete mode -> shows banner and [x] / [ ] checkboxes.
	out.Reset()
	st.render()
	frame := out.String()
	if !strings.Contains(frame, "delete mode · 1 marked") || !strings.Contains(frame, "[x]") || !strings.Contains(frame, "[ ]") {
		t.Fatalf("missing delete mode UI indicators in frame:\n%s", frame)
	}

	// Press j -> moves to s3; Tab marks s3 and advances to s4!
	st.handleInput([]byte("j"))
	if st.currentSelectedID() != "s3" {
		t.Fatalf("expected j to move to s3, got %q", st.currentSelectedID())
	}
	st.handleInput([]byte{'\t'})
	if !st.deleteMarked["s3"] || st.currentSelectedID() != "s4" {
		t.Fatalf("expected Tab to mark s3 and move to s4, marked=%v cur=%q", st.deleteMarked, st.currentSelectedID())
	}

	// Mouse left-click on row 8 (y=5 is s1, 6 is s2, 7 is s3, 8 is s4) toggles s4 ON!
	st.handleInput([]byte("\x1b[<0;5;8M"))
	if !st.deleteMarked["s4"] || len(st.markedTargets()) != 3 {
		t.Fatalf("expected mouse click to mark s4 (total 3), marked=%v", st.deleteMarked)
	}

	// Space toggles s4 OFF, then Space toggles s4 back ON.
	st.handleInput([]byte(" "))
	if st.deleteMarked["s4"] {
		t.Fatalf("expected Space to unmark s4")
	}
	st.handleInput([]byte(" "))
	if !st.deleteMarked["s4"] {
		t.Fatalf("expected second Space to re-mark s4")
	}

	// Enter -> opens single batch confirmation prompt for all 3 sessions!
	st.handleInput([]byte{'\r'})
	if st.mode != modeConfirmKill || len(st.killTargets) != 3 {
		t.Fatalf("expected modeConfirmKill with 3 targets, mode=%v targets=%d", st.mode, len(st.killTargets))
	}
	out.Reset()
	st.render()
	if !strings.Contains(out.String(), "Kill 3 sessions (tmp-1, tmp-2, tmp-3)?") {
		t.Fatalf("unexpected batch confirm prompt:\n%s", out.String())
	}

	// Pressing 'n' returns to modeDelete WITH all 3 marks still intact!
	st.handleInput([]byte("n"))
	if st.mode != modeDelete || len(st.markedTargets()) != 3 {
		t.Fatalf("expected 'n' to return to modeDelete preserving 3 marks, mode=%v marks=%d", st.mode, len(st.markedTargets()))
	}

	// Unmark s3 via k + x, then Enter -> y kills s2 and s4 together in one confirmation!
	st.handleInput([]byte("kx"))
	if st.deleteMarked["s3"] || len(st.markedTargets()) != 2 {
		t.Fatalf("expected s3 unmarked (2 left), marked=%v", st.deleteMarked)
	}
	st.handleInput([]byte("\ry"))
	if st.mode != modeBrowse {
		t.Fatalf("expected modeBrowse after batch delete, got %v", st.mode)
	}
	assertIDOrder(t, killed, []string{"s2", "s4"}, "killed session IDs")
	assertIDOrder(t, entrySessionIDs(st.entries), []string{"s1", "s3"}, "remaining sessions")
	if st.notice != "Killed 2 sessions" {
		t.Fatalf("notice = %q, want %q", st.notice, "Killed 2 sessions")
	}

	// Test 'a' (toggle all visible) + Esc cancel leaves sessions untouched!
	st.handleInput([]byte{0x18}) // Ctrl+X
	st.handleInput([]byte("a"))  // marks both s1 and s3
	if len(st.markedTargets()) != 2 {
		t.Fatalf("expected 'a' to mark all 2 sessions, got %d", len(st.markedTargets()))
	}
	st.handleInput([]byte("a")) // second 'a' clears all
	if len(st.markedTargets()) != 0 {
		t.Fatalf("expected second 'a' to clear all marks, got %d", len(st.markedTargets()))
	}
	st.handleInput([]byte{'\r'}) // Enter with 0 marked stays in delete mode with notice
	if st.mode != modeDelete {
		t.Fatalf("expected Enter with 0 marked to stay in modeDelete, got %v", st.mode)
	}
	st.handleInput([]byte{0x1b}) // Esc exits delete mode cleanly
	if st.mode != modeBrowse {
		t.Fatalf("expected Esc to exit delete mode, got %v", st.mode)
	}
}

func TestSwitcherHeaderShowsDaemonVersion(t *testing.T) {
	sessions := []protocol.SessionInfo{{ID: "s1", Name: "main"}}

	renderHeader := func(daemonVer, clientVer string) string {
		var out bytes.Buffer
		st := &state{
			cfg: Config{
				DaemonVersion: daemonVer,
				ClientVersion: clientVer,
				Rows:          20,
				Cols:          100,
				Out:           &out,
				Callbacks: Callbacks{
					ListSessions: func() ([]protocol.SessionInfo, error) { return sessions, nil },
				},
			},
			rows:         20,
			cols:         100,
			previewCache: make(map[string]previewCacheEntry),
		}
		st.reloadSessions()
		st.rebuildEntries()
		st.render()
		return out.String()
	}

	if got := renderHeader("v0.5.1", "v0.5.1"); !strings.Contains(got, "v0.5.1") || strings.Contains(got, "(daemon") {
		t.Fatalf("matching version header unexpected:\n%s", got)
	}
	if got := renderHeader("v0.5.0", "v0.5.1"); !strings.Contains(got, "v0.5.1") || !strings.Contains(got, "(daemon v0.5.0)") {
		t.Fatalf("mismatched version header unexpected:\n%s", got)
	}
	if got := renderHeader("", "v0.5.1"); !strings.Contains(got, "(older daemon)") {
		t.Fatalf("older daemon header unexpected:\n%s", got)
	}
}

func TestSwitcherRendersSessionStateBadgesAndLiveRefresh(t *testing.T) {
	curSessions := []protocol.SessionInfo{
		{ID: "s1", Name: "agent-a", FgCommand: "claude", State: protocol.SessionStateNeedsInput, StateMessage: "Approve Bash"},
		{ID: "s2", Name: "agent-b", FgCommand: "claude", State: protocol.SessionStateWorking},
		{ID: "s3", Name: "agent-c", FgCommand: "claude", State: protocol.SessionStateIdle},
	}

	var out bytes.Buffer
	st := &state{
		cfg: Config{
			Rows: 24,
			Cols: 120,
			Out:  &out,
			Callbacks: Callbacks{
				ListSessions: func() ([]protocol.SessionInfo, error) {
					cp := make([]protocol.SessionInfo, len(curSessions))
					copy(cp, curSessions)
					return cp, nil
				},
			},
		},
		rows:         24,
		cols:         120,
		previewCache: make(map[string]previewCacheEntry),
	}
	st.reloadSessions()
	st.rebuildEntries()
	st.render()

	frame := out.String()
	for _, want := range []string{"! input", "Approve Bash", "working", "idle", "! needs input: Approve Bash"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("expected %q in rendered switcher frame:\n%s", want, frame)
		}
	}

	// Updating state via hook must trigger liveRefresh!
	curSessions[0].State = protocol.SessionStateWorking
	curSessions[0].StateMessage = ""
	if !st.liveRefresh() {
		t.Fatalf("expected liveRefresh() to detect state transition")
	}
	out.Reset()
	st.render()
	if strings.Contains(out.String(), "! needs input") {
		t.Fatalf("expected cleared needs_input badge after liveRefresh, got:\n%s", out.String())
	}
}
