package switcher

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"

	"github.com/EricWF/mplex/internal/protocol"
)

// ActionKind describes what the user chose when closing the switcher.
type ActionKind int

const (
	ActionCancel ActionKind = iota
	ActionSelect
	ActionCreate
	ActionDetach
	ActionSendLiteral
)

// Result is returned when the interactive switcher closes.
type Result struct {
	Action       ActionKind
	Target       string // Session ID (ActionSelect) or desired name (ActionCreate)
	Literal      []byte // Raw bytes to forward on ActionSendLiteral
	ForcedDetach bool   // true when client was explicitly detached externally while switcher was open
	DaemonClosed bool   // true when daemon connection closed while switcher was open
	Notice       string // optional reason for ForcedDetach
}

// ExternalEventKind describes an asynchronous event delivered while the switcher is open.
type ExternalEventKind int

const (
	EventRefresh ExternalEventKind = iota
	EventSessionLost // active session was stolen or exited while switcher was open
	EventForceDetach // client was explicitly detached externally (e.g. `mplex detach`)
	EventDaemonClosed
)

// ExternalEvent carries an asynchronous daemon/client state change into the open switcher.
type ExternalEvent struct {
	Kind          ExternalEventKind
	Notice        string
	DaemonVersion string // optional updated daemon version (e.g. after a live daemon upgrade)
}

// Callbacks connects the switcher UI to live daemon RPCs.
type Callbacks struct {
	ListSessions       func() ([]protocol.SessionInfo, error)
	GetPreview         func(target string, rows, cols int) ([]string, bool, error)
	GetPreviewScrolled func(target string, rows, cols, scrollOffset int) (protocol.PreviewResp, error)
	KillSession        func(target string) error
	Rename             func(target, newName string) (protocol.SessionInfo, error)
	MatchTrigger       func(chunk []byte) (matched []byte, ok bool)
}

// Config configures one invocation of the switcher overlay.
type Config struct {
	CurrentSessionID  string
	LastSessionID     string
	ExcludeSessionIDs map[string]bool // optional session IDs to hide (e.g. sessions already open in split panes)
	DaemonVersion     string          // running daemon version returned by HelloResp
	ClientVersion     string          // client binary version (shown alongside daemon version on mismatch)
	TriggerLabel      string
	Notice            string
	DefaultCwd        string
	Rows              int
	Cols              int
	AllowCancel       bool          // false when not returning to a currently attached session
	PreferCreate      bool          // pre-select "+ New session" when opening unattached (e.g. second window)
	ExitOnEsc         bool          // when AllowCancel is false and query is empty, Esc exits cleanly
	ClearKittyAlt     bool          // clear alt-screen Kitty graphics placements on switcher open
	RefreshInterval   time.Duration // periodic live refresh interval (0 defaults to 350ms, <0 disables)
	InputCh           <-chan []byte
	ResizeCh          <-chan protocol.WinSize
	RefreshCh         <-chan string
	EventCh           <-chan ExternalEvent
	Out               io.Writer
	Callbacks         Callbacks
}

type uiMode int

const (
	modeBrowse uiMode = iota
	modeDelete
	modeConfirmKill
	modeRename
)

type listEntry struct {
	isCreate  bool
	createLbl string
	createVal string
	result    FuzzyResult
}

type previewCacheEntry struct {
	lines        []string
	inAltScreen  bool
	totalLines   int
	scrollOffset int
	rows, cols   int
}

const defaultLiveRefreshInterval = 350 * time.Millisecond

// Run displays the fzf-style interactive session switcher on the outer terminal's
// alternate screen buffer and blocks until the user selects an action.
func Run(cfg Config) Result {
	if cfg.Rows < 10 {
		cfg.Rows = 24
	}
	if cfg.Cols < 40 {
		cfg.Cols = 80
	}

	// Enter clean alt screen with SGR mouse enabled just for the switcher,
	// resetting any active inner modes (mouse/focus/keypad/color-scheme/hyperlinks)
	// that a shell or TUI (such as fish 4 or vim) may have left enabled.
	_, _ = cfg.Out.Write([]byte(
		"\x1b[?1049h" + // enter alt screen
			"\x1b[?2026l" + // ensure sync off
			"\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1005l\x1b[?1015l\x1b[?1016l" + // reset other mouse/focus modes
			"\x1b[?1000h\x1b[?1006h" + // SGR mouse click + scroll inside switcher
			"\x1b[?2004l\x1b[?2031l" + // disable bracketed paste & color-scheme notifications
			"\x1b[?1l\x1b>" + // normal cursor & keypad
			"\x1b[?6l\x1b[4l\x1b[20l\x1b[?7h" + // reset DECOM, IRM, LNM; enable wrap
			"\x1b[r\x1b(B\x1b)B\x0f" + // reset scroll margins & charsets
			"\x1b[<32u" + // clear Kitty keyboard stack inside switcher
			"\x1b[>4;0m" +
			"\x1b]8;;\x1b\\" + // close any open OSC 8 hyperlink
			"\x1b[0 q" + // default cursor
			"\x1b[0m\x1b[2J\x1b[H",
	))
	if cfg.ClearKittyAlt {
		// Delete only placements visible on the alt screen without freeing image store
		// or disturbing main-screen placements underneath.
		_, _ = cfg.Out.Write([]byte("\x1b_Ga=d,d=a,q=2\x1b\\"))
	}
	defer func() {
		// Disable switcher mouse mode cleanly before caller restores session or exits.
		_, _ = cfg.Out.Write([]byte("\x1b[?1000l\x1b[?1006l\x1b[0m"))
	}()

	homeDir, _ := os.UserHomeDir()

	st := &state{
		cfg:          cfg,
		homeDir:      homeDir,
		rows:         cfg.Rows,
		cols:         cfg.Cols,
		notice:       cfg.Notice,
		previewCache: make(map[string]previewCacheEntry),
	}

	st.reloadSessions()
	st.rebuildEntries()
	// Pre-select the last-used session if there is another one (makes quick switch fast!),
	// or current session if only one exists.
	st.selectInitial()
	st.syncSelectionScroll()
	st.ensurePreview()
	st.render()

	interval := cfg.RefreshInterval
	if interval == 0 {
		interval = defaultLiveRefreshInterval
	}
	var tickCh <-chan time.Time
	if interval > 0 {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	for {
		select {
		case sz, ok := <-cfg.ResizeCh:
			if !ok {
				return Result{Action: ActionCancel}
			}
			if sz.Rows > 0 && sz.Cols > 0 {
				st.rows = int(sz.Rows)
				st.cols = int(sz.Cols)
				st.previewCache = make(map[string]previewCacheEntry)
				st.ensurePreview()
				st.render()
			}

		case msg, ok := <-cfg.RefreshCh:
			if !ok {
				return Result{Action: ActionCancel}
			}
			if msg != "" {
				st.notice = msg
			}
			prevID, prevIsCreate := st.selectionSnapshot()
			st.previewCache = make(map[string]previewCacheEntry)
			st.reloadSessions()
			st.rebuildEntriesPreservingOrder()
			st.restoreSelection(prevID, prevIsCreate)
			st.syncSelectionScroll()
			st.ensurePreview()
			st.render()

		case ev, ok := <-cfg.EventCh:
			if !ok {
				continue
			}
			switch ev.Kind {
			case EventDaemonClosed:
				return Result{Action: ActionDetach, DaemonClosed: true}
			case EventForceDetach:
				return Result{Action: ActionDetach, ForcedDetach: true, Notice: ev.Notice}
			case EventSessionLost:
				lostID := st.cfg.CurrentSessionID
				st.cfg.CurrentSessionID = ""
				st.cfg.AllowCancel = false
				st.cfg.ExitOnEsc = true
				delete(st.deleteMarked, lostID)
				if st.mode == modeConfirmKill {
					st.killTargets = st.markedTargets()
					if len(st.killTargets) == 0 {
						st.mode = modeBrowse
					}
				}
				if ev.Notice != "" {
					st.notice = ev.Notice
				}
				prevID, prevIsCreate := st.selectionSnapshot()
				st.previewCache = make(map[string]previewCacheEntry)
				st.reloadSessions()
				st.rebuildEntriesPreservingOrder()
				if prevID != "" && prevID != lostID {
					st.restoreSelection(prevID, prevIsCreate)
				} else if prevIsCreate {
					st.restoreSelection("", true)
				} else if len(st.query) == 0 {
					st.selectInitial()
				}
				st.syncSelectionScroll()
				st.ensurePreview()
				st.render()
			case EventRefresh:
				if ev.Notice != "" {
					st.notice = ev.Notice
				}
				if ev.DaemonVersion != "" {
					st.cfg.DaemonVersion = ev.DaemonVersion
				}
				prevID, prevIsCreate := st.selectionSnapshot()
				st.previewCache = make(map[string]previewCacheEntry)
				st.reloadSessions()
				st.rebuildEntriesPreservingOrder()
				st.restoreSelection(prevID, prevIsCreate)
				st.syncSelectionScroll()
				st.ensurePreview()
				st.render()
			}

		case <-tickCh:
			if (st.mode == modeBrowse || st.mode == modeDelete) && st.liveRefresh() {
				st.renderIfChanged()
			}

		case chunk, ok := <-cfg.InputCh:
			if !ok {
				return Result{Action: ActionCancel}
			}
			if res, done := st.handleInput(chunk); done {
				return res
			}
			st.syncSelectionScroll()
			st.ensurePreview()
			st.render()
		}
	}
}

type state struct {
	cfg     Config
	homeDir string
	rows    int
	cols    int

	sessions    []protocol.SessionInfo
	pinnedOrder []string // stable session ID order captured when switcher opens
	entries     []listEntry
	selected    int
	scroll      int

	query     []rune
	cursorPos int

	mode         uiMode
	renameTarget protocol.SessionInfo
	renameBuf    []rune
	renameCursor int
	deleteMarked map[string]bool
	killTargets  []protocol.SessionInfo
	notice       string

	previewScroll     int
	selectedSessionID string
	previewCache      map[string]previewCacheEntry
	lastFrame         []byte
}

func (st *state) reloadSessions() {
	if st.cfg.Callbacks.ListSessions == nil {
		return
	}
	list, err := st.cfg.Callbacks.ListSessions()
	if err != nil {
		st.notice = "error: " + err.Error()
		return
	}
	st.sessions = st.mergeSessions(list)
	st.pruneDeleteMarked()
}

func (st *state) pruneDeleteMarked() {
	if len(st.deleteMarked) == 0 {
		return
	}
	alive := make(map[string]struct{}, len(st.sessions))
	for _, s := range st.sessions {
		alive[s.ID] = struct{}{}
	}
	for id := range st.deleteMarked {
		if _, ok := alive[id]; !ok {
			delete(st.deleteMarked, id)
		}
	}
}

// mergeSessions reconciles a freshly fetched session list into the switcher's
// pinned display order. On the first non-empty fetch it preserves the daemon's
// active-first order; on subsequent refreshes existing sessions update in place
// without moving, exited sessions are removed, and newly created sessions are
// appended at the end so rows already on screen never shift under the user.
func (st *state) mergeSessions(list []protocol.SessionInfo) []protocol.SessionInfo {
	if len(st.cfg.ExcludeSessionIDs) > 0 {
		filtered := make([]protocol.SessionInfo, 0, len(list))
		for _, s := range list {
			if !st.cfg.ExcludeSessionIDs[s.ID] {
				filtered = append(filtered, s)
			}
		}
		list = filtered
	}

	if len(st.pinnedOrder) == 0 {
		merged := make([]protocol.SessionInfo, len(list))
		copy(merged, list)
		st.pinnedOrder = make([]string, len(list))
		for i, s := range list {
			st.pinnedOrder[i] = s.ID
		}
		return merged
	}

	byID := make(map[string]protocol.SessionInfo, len(list))
	for _, s := range list {
		byID[s.ID] = s
	}

	merged := make([]protocol.SessionInfo, 0, len(list))
	nextOrder := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))

	for _, id := range st.pinnedOrder {
		if s, ok := byID[id]; ok {
			merged = append(merged, s)
			nextOrder = append(nextOrder, id)
			seen[id] = struct{}{}
		}
	}
	for _, s := range list {
		if _, ok := seen[s.ID]; ok {
			continue
		}
		merged = append(merged, s)
		nextOrder = append(nextOrder, s.ID)
		seen[s.ID] = struct{}{}
	}

	st.pinnedOrder = nextOrder
	return merged
}

func (st *state) syncEntrySessions(sessions []protocol.SessionInfo) {
	if len(st.entries) == 0 || len(sessions) == 0 {
		return
	}
	byID := make(map[string]protocol.SessionInfo, len(sessions))
	for _, s := range sessions {
		byID[s.ID] = s
	}
	for i := range st.entries {
		if st.entries[i].isCreate {
			continue
		}
		if s, ok := byID[st.entries[i].result.Session.ID]; ok {
			st.entries[i].result.Session = s
		}
	}
}

func (st *state) selectInitial() {
	if len(st.entries) == 0 {
		st.selected = 0
		return
	}
	// Put cursor on currently attached session by default (so Up/Down or Tab jumps naturally).
	if st.cfg.CurrentSessionID != "" {
		for i, e := range st.entries {
			if !e.isCreate && e.result.Session.ID == st.cfg.CurrentSessionID {
				st.selected = i
				st.adjustScroll()
				return
			}
		}
	}
	// When opening from another terminal window (or when PreferCreate is requested),
	// highlight "+ New session" so pressing Enter launches a fresh session rather
	// than stealing an active session from another window.
	if st.cfg.PreferCreate {
		for i, e := range st.entries {
			if e.isCreate {
				st.selected = i
				st.adjustScroll()
				return
			}
		}
	}
	// Otherwise prefer LastSessionID if it is detached and available, else the
	// first detached session so we don't accidentally steal another window's session;
	// fall back to "+ New session" if all existing sessions are already attached elsewhere.
	if st.cfg.LastSessionID != "" {
		for i, e := range st.entries {
			if !e.isCreate && e.result.Session.ID == st.cfg.LastSessionID && !e.result.Session.Attached {
				st.selected = i
				st.adjustScroll()
				return
			}
		}
	}
	for i, e := range st.entries {
		if !e.isCreate && !e.result.Session.Attached {
			st.selected = i
			st.adjustScroll()
			return
		}
	}
	for i, e := range st.entries {
		if e.isCreate {
			st.selected = i
			st.adjustScroll()
			return
		}
	}
	st.selected = 0
	st.adjustScroll()
}

func (st *state) rebuildEntries() {
	q := strings.TrimSpace(string(st.query))
	filtered := FilterSessions(st.sessions, q)

	entries := make([]listEntry, 0, len(filtered)+1)
	exactMatch := false
	for _, r := range filtered {
		if q != "" && strings.EqualFold(r.Session.Name, q) {
			exactMatch = true
		}
		entries = append(entries, listEntry{result: r})
	}

	entries = appendCreateEntry(entries, q, exactMatch)
	st.applyEntries(entries)
}

// rebuildEntriesPreservingOrder refreshes entry metadata and membership for the
// current query without reordering rows that are already visible on screen.
func (st *state) rebuildEntriesPreservingOrder() {
	if len(st.entries) == 0 {
		st.rebuildEntries()
		return
	}

	q := strings.TrimSpace(string(st.query))
	filtered := FilterSessions(st.sessions, q)

	byID := make(map[string]FuzzyResult, len(filtered))
	exactMatch := false
	for _, r := range filtered {
		if q != "" && strings.EqualFold(r.Session.Name, q) {
			exactMatch = true
		}
		byID[r.Session.ID] = r
	}

	entries := make([]listEntry, 0, len(filtered)+1)
	seen := make(map[string]struct{}, len(filtered))

	for _, prev := range st.entries {
		if prev.isCreate {
			continue
		}
		id := prev.result.Session.ID
		if r, ok := byID[id]; ok {
			entries = append(entries, listEntry{result: r})
			seen[id] = struct{}{}
		}
	}
	for _, r := range filtered {
		if _, ok := seen[r.Session.ID]; ok {
			continue
		}
		entries = append(entries, listEntry{result: r})
		seen[r.Session.ID] = struct{}{}
	}

	entries = appendCreateEntry(entries, q, exactMatch)
	st.applyEntries(entries)
}

func appendCreateEntry(entries []listEntry, q string, exactMatch bool) []listEntry {
	if q == "" {
		return append(entries, listEntry{
			isCreate:  true,
			createLbl: "+ New session",
			createVal: "",
		})
	}
	if !exactMatch {
		return append(entries, listEntry{
			isCreate:  true,
			createLbl: fmt.Sprintf("+ Create new session %q", q),
			createVal: q,
		})
	}
	return entries
}

func (st *state) applyEntries(entries []listEntry) {
	st.entries = entries
	if st.selected >= len(st.entries) {
		st.selected = len(st.entries) - 1
	}
	if st.selected < 0 {
		st.selected = 0
	}
	st.adjustScroll()
}

func (st *state) listViewportHeight() int {
	// Header (2) + Search (2) + Footer (2) = 6 lines of chrome.
	h := st.rows - 6
	if h < 1 {
		h = 1
	}
	return h
}

func (st *state) adjustScroll() {
	vh := st.listViewportHeight()
	if st.selected < st.scroll {
		st.scroll = st.selected
	}
	if st.selected >= st.scroll+vh {
		st.scroll = st.selected - vh + 1
	}
	if maxScroll := len(st.entries) - vh; st.scroll > maxScroll {
		st.scroll = maxScroll
	}
	if st.scroll < 0 {
		st.scroll = 0
	}
}

func (st *state) hasPreviewPane() bool {
	return st.cols >= 76
}

func (st *state) splitWidths() (leftW, rightW int) {
	if !st.hasPreviewPane() {
		return st.cols, 0
	}
	leftW = st.cols * 44 / 100
	if leftW < 34 {
		leftW = 34
	}
	if leftW > 56 {
		leftW = 56
	}
	rightW = st.cols - leftW - 1 // 1 col for vertical divider
	if rightW < 20 {
		return st.cols, 0
	}
	return leftW, rightW
}

func (st *state) currentSelectedID() string {
	if st.selected < 0 || st.selected >= len(st.entries) {
		return ""
	}
	e := st.entries[st.selected]
	if e.isCreate {
		return ""
	}
	return e.result.Session.ID
}

func (st *state) syncSelectionScroll() {
	curID := st.currentSelectedID()
	if curID != st.selectedSessionID {
		st.selectedSessionID = curID
		st.previewScroll = 0
	}
}

func (st *state) selectionSnapshot() (prevID string, prevIsCreate bool) {
	if st.selected < 0 || st.selected >= len(st.entries) {
		return "", false
	}
	e := st.entries[st.selected]
	if e.isCreate {
		return "", true
	}
	return e.result.Session.ID, false
}

func (st *state) restoreSelection(prevID string, prevIsCreate bool) {
	if prevID != "" {
		for i, e := range st.entries {
			if !e.isCreate && e.result.Session.ID == prevID {
				st.selected = i
				st.adjustScroll()
				return
			}
		}
	} else if prevIsCreate {
		for i, e := range st.entries {
			if e.isCreate {
				st.selected = i
				st.adjustScroll()
				return
			}
		}
	}
}

func (st *state) previewDimensions() (pRows, pCols int) {
	if !st.hasPreviewPane() {
		return 0, 0
	}
	_, rightW := st.splitWidths()
	pRows = st.rows - 6
	pCols = rightW - 2
	if pRows < 1 || pCols < 1 {
		return 0, 0
	}
	return pRows, pCols
}

func (st *state) fetchPreview(id string, pRows, pCols, scrollOffset int) (previewCacheEntry, bool) {
	if st.cfg.Callbacks.GetPreviewScrolled != nil {
		resp, err := st.cfg.Callbacks.GetPreviewScrolled(id, pRows, pCols, scrollOffset)
		if err != nil {
			return previewCacheEntry{}, false
		}
		return previewCacheEntry{
			lines:        resp.Lines,
			inAltScreen:  resp.InAltScreen,
			totalLines:   resp.TotalLines,
			scrollOffset: resp.ScrollOffset,
			rows:         pRows,
			cols:         pCols,
		}, true
	}
	if st.cfg.Callbacks.GetPreview != nil {
		lines, inAlt, err := st.cfg.Callbacks.GetPreview(id, pRows, pCols)
		if err != nil {
			return previewCacheEntry{}, false
		}
		return previewCacheEntry{
			lines:        lines,
			inAltScreen:  inAlt,
			totalLines:   len(lines),
			scrollOffset: 0,
			rows:         pRows,
			cols:         pCols,
		}, true
	}
	return previewCacheEntry{}, false
}

func (st *state) ensurePreview() {
	st.syncSelectionScroll()
	if !st.hasPreviewPane() || (st.cfg.Callbacks.GetPreviewScrolled == nil && st.cfg.Callbacks.GetPreview == nil) {
		return
	}
	id := st.currentSelectedID()
	if id == "" {
		return
	}
	pRows, pCols := st.previewDimensions()
	if pRows < 1 || pCols < 1 {
		return
	}
	if cached, ok := st.previewCache[id]; ok && cached.rows == pRows && cached.cols == pCols && cached.scrollOffset == st.previewScroll {
		return
	}
	if entry, ok := st.fetchPreview(id, pRows, pCols, st.previewScroll); ok {
		st.previewCache[id] = entry
		st.previewScroll = entry.scrollOffset
	}
}

func (st *state) liveRefresh() bool {
	changed := false

	prevID, prevIsCreate := st.selectionSnapshot()

	if st.cfg.Callbacks.ListSessions != nil {
		if list, err := st.cfg.Callbacks.ListSessions(); err == nil {
			merged := st.mergeSessions(list)
			if !sessionsEqualForUI(st.sessions, merged) {
				st.sessions = merged
				st.pruneDeleteMarked()
				st.rebuildEntriesPreservingOrder()
				st.restoreSelection(prevID, prevIsCreate)
				if st.mode == modeDelete && !st.hasSessionEntries() {
					st.exitDeleteMode()
				}
				changed = true
			} else {
				st.sessions = merged
				st.syncEntrySessions(merged)
			}
		}
	}

	st.syncSelectionScroll()

	if st.hasPreviewPane() && (st.cfg.Callbacks.GetPreviewScrolled != nil || st.cfg.Callbacks.GetPreview != nil) {
		if id := st.currentSelectedID(); id != "" {
			if pRows, pCols := st.previewDimensions(); pRows > 0 && pCols > 0 {
				if entry, ok := st.fetchPreview(id, pRows, pCols, st.previewScroll); ok {
					prev, hasPrev := st.previewCache[id]
					if !hasPrev || !previewEntriesEqual(prev, entry) {
						st.previewCache[id] = entry
						st.previewScroll = entry.scrollOffset
						changed = true
					} else {
						st.previewScroll = entry.scrollOffset
					}
				}
			}
		}
	}

	return changed
}

func (st *state) scrollPreview(delta int) {
	st.syncSelectionScroll()
	if !st.hasPreviewPane() {
		return
	}
	if st.currentSelectedID() == "" {
		return
	}
	next := st.previewScroll + delta
	if next < 0 {
		next = 0
	}
	st.previewScroll = next
}

func sessionsEqualForUI(a, b []protocol.SessionInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		sa, sb := a[i], b[i]
		if sa.ID != sb.ID ||
			sa.Name != sb.Name ||
			sa.FgCommand != sb.FgCommand ||
			sa.Cwd != sb.Cwd ||
			sa.Title != sb.Title ||
			sa.State != sb.State ||
			sa.StateMessage != sb.StateMessage ||
			sa.InAltScreen != sb.InAltScreen ||
			sa.Attached != sb.Attached ||
			sa.Scrollback != sb.Scrollback ||
			sa.UnreadOutput != sb.UnreadOutput ||
			sa.HasBell != sb.HasBell ||
			shortAge(sa.LastActiveAt) != shortAge(sb.LastActiveAt) {
			return false
		}
	}
	return true
}

func previewEntriesEqual(a, b previewCacheEntry) bool {
	if a.inAltScreen != b.inAltScreen ||
		a.totalLines != b.totalLines ||
		a.scrollOffset != b.scrollOffset ||
		a.rows != b.rows ||
		a.cols != b.cols ||
		len(a.lines) != len(b.lines) {
		return false
	}
	for i := range a.lines {
		if a.lines[i] != b.lines[i] {
			return false
		}
	}
	return true
}

func (st *state) handleInput(chunk []byte) (Result, bool) {
	// If in browse mode and user hits the trigger key again, forward literal key!
	if st.mode == modeBrowse && st.cfg.AllowCancel && st.cfg.Callbacks.MatchTrigger != nil {
		if matched, ok := st.cfg.Callbacks.MatchTrigger(chunk); ok && len(matched) == len(chunk) {
			return Result{Action: ActionSendLiteral, Literal: matched}, true
		}
	}

	for len(chunk) > 0 {
		// SGR Mouse events: \x1b[<btn;x;yM or m
		if bytes.HasPrefix(chunk, []byte("\x1b[<")) {
			consumed, res, done := st.handleSGRMouse(chunk)
			if done {
				return res, true
			}
			if consumed > 0 {
				chunk = chunk[consumed:]
				continue
			}
		}

		// Escape sequences
		if chunk[0] == 0x1b {
			if len(chunk) == 1 {
				// Bare Escape
				if res, done := st.handleEsc(); done {
					return res, true
				}
				return Result{}, false
			}
			// Alt+Enter (\x1b\r or \x1b\n)
			if chunk[1] == '\r' || chunk[1] == '\n' {
				chunk = chunk[2:]
				if st.mode == modeBrowse {
					return Result{Action: ActionCreate, Target: strings.TrimSpace(string(st.query))}, true
				}
				continue
			}
			// Alt+d -> detach (browse mode)
			if chunk[1] == 'd' || chunk[1] == 'D' {
				chunk = chunk[2:]
				if st.mode == modeBrowse {
					return Result{Action: ActionDetach}, true
				}
				continue
			}
			// CSI arrows / home / end / delete
			if chunk[1] == '[' {
				end := scanCSIEndLocal(chunk)
				if end > 0 {
					seq := string(chunk[2:end])
					chunk = chunk[end:]
					st.handleCSIKey(seq)
					continue
				}
			}
			// SS3 arrows (\x1bOA, \x1bOB, \x1bOC, \x1bOD)
			if chunk[1] == 'O' && len(chunk) >= 3 {
				switch chunk[2] {
				case 'A':
					if st.mode == modeBrowse {
						st.moveSelection(-1)
					} else if st.mode == modeDelete {
						st.moveSelectionInDelete(-1)
					}
				case 'B':
					if st.mode == modeBrowse {
						st.moveSelection(1)
					} else if st.mode == modeDelete {
						st.moveSelectionInDelete(1)
					}
				case 'C':
					if st.mode == modeBrowse || st.mode == modeRename {
						st.moveInputCursor(1)
					}
				case 'D':
					if st.mode == modeBrowse || st.mode == modeRename {
						st.moveInputCursor(-1)
					}
				}
				chunk = chunk[3:]
				continue
			}
			// Unknown ESC sequence: consume ESC and continue
			chunk = chunk[1:]
			continue
		}

		// Control characters
		b := chunk[0]
		if b < 0x20 || b == 0x7f {
			chunk = chunk[1:]
			if res, done := st.handleControlByte(b); done {
				return res, true
			}
			continue
		}

		// UTF-8 rune
		r, sz := utf8.DecodeRune(chunk)
		if r == utf8.RuneError && sz == 1 {
			chunk = chunk[1:]
			continue
		}
		chunk = chunk[sz:]
		if res, done := st.handleRune(r); done {
			return res, true
		}
	}

	return Result{}, false
}

func (st *state) handleEsc() (Result, bool) {
	switch st.mode {
	case modeConfirmKill:
		st.killTargets = nil
		if st.hasSessionEntries() {
			st.mode = modeDelete
		} else {
			st.exitDeleteMode()
		}
		st.notice = ""
		return Result{}, false
	case modeDelete:
		st.exitDeleteMode()
		st.notice = ""
		return Result{}, false
	case modeRename:
		st.mode = modeBrowse
		st.notice = ""
		return Result{}, false
	default:
		if st.cfg.AllowCancel {
			return Result{Action: ActionCancel}, true
		}
		if len(st.query) > 0 {
			st.query = st.query[:0]
			st.cursorPos = 0
			st.rebuildEntries()
			return Result{}, false
		}
		if st.cfg.ExitOnEsc {
			return Result{Action: ActionDetach}, true
		}
		return Result{}, false
	}
}

func (st *state) handleControlByte(b byte) (Result, bool) {
	if st.mode == modeConfirmKill {
		switch b {
		case 0x03, '\r', '\n': // Ctrl+C or Enter -> default No, return to delete mode with marks kept
			st.killTargets = nil
			if st.hasSessionEntries() {
				st.mode = modeDelete
			} else {
				st.exitDeleteMode()
			}
		}
		return Result{}, false
	}

	if st.mode == modeDelete {
		switch b {
		case 0x03: // Ctrl+C -> exit delete mode
			st.exitDeleteMode()
			st.notice = ""
		case '\r', 0x18: // Enter or Ctrl+X -> confirm deleting marked sessions
			st.promptConfirmBatchKill()
		case '\t': // Tab -> toggle mark on current session and move down
			st.toggleCurrentMark()
			st.moveSelectionInDelete(1)
		case 0x10, 0x0b: // Ctrl+P, Ctrl+K -> up
			st.moveSelectionInDelete(-1)
		case 0x0e, 0x0a: // Ctrl+N, Ctrl+J -> down
			st.moveSelectionInDelete(1)
		case 0x02: // Ctrl+B -> page preview up
			st.scrollPreview(5)
		case 0x06: // Ctrl+F -> page preview down
			st.scrollPreview(-5)
		}
		return Result{}, false
	}

	if st.mode == modeRename {
		switch b {
		case 0x03: // Ctrl+C
			st.mode = modeBrowse
		case '\r', '\n':
			st.commitRename()
		case 0x7f, 0x08: // Backspace
			if st.renameCursor > 0 {
				st.renameBuf = append(st.renameBuf[:st.renameCursor-1], st.renameBuf[st.renameCursor:]...)
				st.renameCursor--
			}
		case 0x01: // Ctrl+A
			st.renameCursor = 0
		case 0x05: // Ctrl+E
			st.renameCursor = len(st.renameBuf)
		case 0x15: // Ctrl+U
			st.renameBuf = st.renameBuf[:0]
			st.renameCursor = 0
		}
		return Result{}, false
	}

	// Browse mode
	switch b {
	case 0x03: // Ctrl+C
		if st.cfg.AllowCancel {
			return Result{Action: ActionCancel}, true
		}
		return Result{Action: ActionDetach}, true

	case '\r': // Enter
		return st.confirmSelection()

	case '\t': // Tab -> quick toggle to previous session!
		if st.cfg.LastSessionID != "" && st.cfg.LastSessionID != st.cfg.CurrentSessionID {
			for _, s := range st.sessions {
				if s.ID == st.cfg.LastSessionID {
					return Result{Action: ActionSelect, Target: s.ID}, true
				}
			}
		}
		// Prefer a detached session so Tab doesn't accidentally steal another window's session.
		for _, s := range st.sessions {
			if s.ID != st.cfg.CurrentSessionID && !s.Attached {
				return Result{Action: ActionSelect, Target: s.ID}, true
			}
		}
		// Fallback: pick first session other than current.
		for _, s := range st.sessions {
			if s.ID != st.cfg.CurrentSessionID {
				return Result{Action: ActionSelect, Target: s.ID}, true
			}
		}

	case 0x10, 0x0b: // Ctrl+P, Ctrl+K -> up
		st.moveSelection(-1)

	case 0x0e, 0x0a: // Ctrl+N, Ctrl+J -> down
		st.moveSelection(1)

	case 0x02: // Ctrl+B -> page preview up by 5 lines
		st.scrollPreview(5)

	case 0x06: // Ctrl+F -> page preview down by 5 lines
		st.scrollPreview(-5)

	case 0x0f: // Ctrl+O -> force create new session
		return Result{Action: ActionCreate, Target: strings.TrimSpace(string(st.query))}, true

	case 0x04: // Ctrl+D -> detach client (avoids Ctrl+Q terminal-quit conflict)
		return Result{Action: ActionDetach}, true

	case 0x18: // Ctrl+X -> enter multi-select delete mode
		st.enterDeleteMode()

	case 0x12: // Ctrl+R -> rename selected session
		if st.selected >= 0 && st.selected < len(st.entries) && !st.entries[st.selected].isCreate {
			st.renameTarget = st.entries[st.selected].result.Session
			st.renameBuf = []rune(st.renameTarget.Name)
			st.renameCursor = len(st.renameBuf)
			st.mode = modeRename
			st.notice = ""
		}

	case 0x7f, 0x08: // Backspace
		if st.cursorPos > 0 {
			st.query = append(st.query[:st.cursorPos-1], st.query[st.cursorPos:]...)
			st.cursorPos--
			st.rebuildEntries()
		}

	case 0x01: // Ctrl+A
		st.cursorPos = 0

	case 0x05: // Ctrl+E
		st.cursorPos = len(st.query)

	case 0x15: // Ctrl+U -> clear query
		if len(st.query) > 0 {
			st.query = st.query[:0]
			st.cursorPos = 0
			st.rebuildEntries()
		}

	case 0x17: // Ctrl+W -> delete word backward
		if st.cursorPos > 0 {
			i := st.cursorPos
			for i > 0 && st.query[i-1] == ' ' {
				i--
			}
			for i > 0 && st.query[i-1] != ' ' {
				i--
			}
			st.query = append(st.query[:i], st.query[st.cursorPos:]...)
			st.cursorPos = i
			st.rebuildEntries()
		}
	}

	return Result{}, false
}

func (st *state) handleRune(r rune) (Result, bool) {
	if st.mode == modeConfirmKill {
		switch r {
		case 'y', 'Y':
			st.commitBatchKill()
		default:
			st.killTargets = nil
			if st.hasSessionEntries() {
				st.mode = modeDelete
			} else {
				st.exitDeleteMode()
			}
		}
		return Result{}, false
	}

	if st.mode == modeDelete {
		st.notice = ""
		switch r {
		case ' ', 'x', 'X':
			st.toggleCurrentMark()
		case 'a', 'A':
			st.toggleMarkAllVisible()
		case 'j':
			st.moveSelectionInDelete(1)
		case 'k':
			st.moveSelectionInDelete(-1)
		case 'd', 'D':
			st.promptConfirmBatchKill()
		case 'q', 'Q':
			st.exitDeleteMode()
		}
		return Result{}, false
	}

	if st.mode == modeRename {
		st.renameBuf = append(st.renameBuf[:st.renameCursor], append([]rune{r}, st.renameBuf[st.renameCursor:]...)...)
		st.renameCursor++
		return Result{}, false
	}

	// Browse mode: insert into search query
	st.notice = ""
	st.query = append(st.query[:st.cursorPos], append([]rune{r}, st.query[st.cursorPos:]...)...)
	st.cursorPos++
	st.selected = 0
	st.rebuildEntries()
	return Result{}, false
}

func (st *state) hasSessionEntries() bool {
	for _, e := range st.entries {
		if !e.isCreate {
			return true
		}
	}
	return false
}

func (st *state) enterDeleteMode() {
	if !st.hasSessionEntries() {
		return
	}
	st.deleteMarked = make(map[string]bool)
	st.killTargets = nil
	if st.selected >= 0 && st.selected < len(st.entries) && !st.entries[st.selected].isCreate {
		st.deleteMarked[st.entries[st.selected].result.Session.ID] = true
	} else {
		// Cursor was on "+ New session"; focus the last real session with 0 marked.
		for i := len(st.entries) - 1; i >= 0; i-- {
			if !st.entries[i].isCreate {
				st.selected = i
				st.adjustScroll()
				st.syncSelectionScroll()
				break
			}
		}
	}
	st.mode = modeDelete
	st.notice = ""
}

func (st *state) exitDeleteMode() {
	st.mode = modeBrowse
	st.deleteMarked = nil
	st.killTargets = nil
}

func (st *state) toggleCurrentMark() {
	if st.selected < 0 || st.selected >= len(st.entries) {
		return
	}
	e := st.entries[st.selected]
	if e.isCreate {
		return
	}
	if st.deleteMarked == nil {
		st.deleteMarked = make(map[string]bool)
	}
	id := e.result.Session.ID
	if st.deleteMarked[id] {
		delete(st.deleteMarked, id)
	} else {
		st.deleteMarked[id] = true
	}
}

func (st *state) toggleMarkAllVisible() {
	if st.deleteMarked == nil {
		st.deleteMarked = make(map[string]bool)
	}
	total := 0
	marked := 0
	for _, e := range st.entries {
		if e.isCreate {
			continue
		}
		total++
		if st.deleteMarked[e.result.Session.ID] {
			marked++
		}
	}
	if total == 0 {
		return
	}
	if marked == total {
		clear(st.deleteMarked)
		return
	}
	for _, e := range st.entries {
		if !e.isCreate {
			st.deleteMarked[e.result.Session.ID] = true
		}
	}
}

func (st *state) markedTargets() []protocol.SessionInfo {
	if len(st.deleteMarked) == 0 {
		return nil
	}
	var out []protocol.SessionInfo
	for _, e := range st.entries {
		if !e.isCreate && st.deleteMarked[e.result.Session.ID] {
			out = append(out, e.result.Session)
		}
	}
	return out
}

func (st *state) moveSelectionInDelete(delta int) {
	if !st.hasSessionEntries() {
		return
	}
	n := len(st.entries)
	step := 1
	count := delta
	if delta < 0 {
		step = -1
		count = -delta
	}
	idx := st.selected
	if idx < 0 || idx >= n {
		idx = 0
	}
	for moved := 0; moved < count; moved++ {
		for tries := 0; tries < n; tries++ {
			idx = (idx + step + n) % n
			if !st.entries[idx].isCreate {
				break
			}
		}
	}
	st.selected = idx
	st.adjustScroll()
	st.syncSelectionScroll()
}

func (st *state) promptConfirmBatchKill() {
	targets := st.markedTargets()
	if len(targets) == 0 {
		st.notice = "Select at least one session to delete"
		return
	}
	st.killTargets = targets
	st.mode = modeConfirmKill
	st.notice = ""
}

func (st *state) commitBatchKill() {
	targets := st.killTargets
	st.exitDeleteMode()
	if st.cfg.Callbacks.KillSession == nil || len(targets) == 0 {
		return
	}

	killed := 0
	failed := 0
	lastKilledName := ""
	var lastErr error
	for _, s := range targets {
		if err := st.cfg.Callbacks.KillSession(s.ID); err != nil {
			failed++
			lastErr = err
			continue
		}
		killed++
		lastKilledName = s.Name
		delete(st.previewCache, s.ID)
		if s.ID == st.cfg.CurrentSessionID {
			st.cfg.AllowCancel = false
			st.cfg.ExitOnEsc = true
			st.cfg.CurrentSessionID = ""
		}
	}

	switch {
	case failed > 0 && killed == 0:
		st.notice = "kill failed: " + lastErr.Error()
	case failed > 0:
		st.notice = fmt.Sprintf("Killed %d %s (%d failed: %v)", killed, plural(killed, "session", "sessions"), failed, lastErr)
	case killed == 1:
		st.notice = fmt.Sprintf("Killed session %q", lastKilledName)
	case killed > 1:
		st.notice = fmt.Sprintf("Killed %d sessions", killed)
	}

	st.reloadSessions()
	st.rebuildEntriesPreservingOrder()
}

func (st *state) handleCSIKey(seq string) {
	switch seq {
	case "A": // Up
		if st.mode == modeBrowse {
			st.moveSelection(-1)
		} else if st.mode == modeDelete {
			st.moveSelectionInDelete(-1)
		}
	case "B": // Down
		if st.mode == modeBrowse {
			st.moveSelection(1)
		} else if st.mode == modeDelete {
			st.moveSelectionInDelete(1)
		}
	case "C": // Right
		if st.mode == modeBrowse || st.mode == modeRename {
			st.moveInputCursor(1)
		}
	case "D": // Left
		if st.mode == modeBrowse || st.mode == modeRename {
			st.moveInputCursor(-1)
		}
	case "H", "1~": // Home
		if st.mode == modeRename {
			st.renameCursor = 0
		} else if st.mode == modeBrowse {
			st.cursorPos = 0
		}
	case "F", "4~": // End
		if st.mode == modeRename {
			st.renameCursor = len(st.renameBuf)
		} else if st.mode == modeBrowse {
			st.cursorPos = len(st.query)
		}
	case "3~": // Delete
		if st.mode == modeRename {
			if st.renameCursor < len(st.renameBuf) {
				st.renameBuf = append(st.renameBuf[:st.renameCursor], st.renameBuf[st.renameCursor+1:]...)
			}
		} else if st.mode == modeBrowse {
			if st.cursorPos < len(st.query) {
				st.query = append(st.query[:st.cursorPos], st.query[st.cursorPos+1:]...)
				st.rebuildEntries()
			}
		}
	case "5~": // PageUp
		if st.mode == modeBrowse {
			st.moveSelection(-5)
		} else if st.mode == modeDelete {
			st.moveSelectionInDelete(-5)
		}
	case "6~": // PageDown
		if st.mode == modeBrowse {
			st.moveSelection(5)
		} else if st.mode == modeDelete {
			st.moveSelectionInDelete(5)
		}
	case "1;3A", "1;2A": // Alt+Up, Shift+Up -> scroll preview up
		if st.mode == modeBrowse || st.mode == modeDelete {
			st.scrollPreview(1)
		}
	case "1;3B", "1;2B": // Alt+Down, Shift+Down -> scroll preview down
		if st.mode == modeBrowse || st.mode == modeDelete {
			st.scrollPreview(-1)
		}
	case "5;3~", "5;2~": // Alt+PageUp, Shift+PageUp -> page preview up
		if st.mode == modeBrowse || st.mode == modeDelete {
			st.scrollPreview(5)
		}
	case "6;3~", "6;2~": // Alt+PageDown, Shift+PageDown -> page preview down
		if st.mode == modeBrowse || st.mode == modeDelete {
			st.scrollPreview(-5)
		}
	}
}

func (st *state) handleSGRMouse(chunk []byte) (consumed int, res Result, done bool) {
	// Format: \x1b[<btn;x;yM or \x1b[<btn;x;ym
	end := -1
	for i := 3; i < len(chunk); i++ {
		if chunk[i] == 'M' || chunk[i] == 'm' {
			end = i + 1
			break
		}
	}
	if end < 0 {
		return 0, Result{}, false
	}
	if (st.mode != modeBrowse && st.mode != modeDelete) || chunk[end-1] != 'M' {
		return end, Result{}, false
	}
	parts := strings.Split(string(chunk[3:end-1]), ";")
	if len(parts) != 3 {
		return end, Result{}, false
	}
	btn, err1 := strconv.Atoi(parts[0])
	x, err2 := strconv.Atoi(parts[1])
	y, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return end, Result{}, false
	}

	leftW, rightW := st.splitWidths()
	switch btn {
	case 64: // wheel up
		if rightW > 0 && x > leftW {
			st.scrollPreview(3)
		} else if st.mode == modeDelete {
			st.moveSelectionInDelete(-1)
		} else {
			st.moveSelection(-1)
		}
	case 65: // wheel down
		if rightW > 0 && x > leftW {
			st.scrollPreview(-3)
		} else if st.mode == modeDelete {
			st.moveSelectionInDelete(1)
		} else {
			st.moveSelection(1)
		}
	case 0: // left click
		// List starts at 1-indexed terminal row 5 (header=1..2, search=3..4, list=5..)
		if x <= leftW && y >= 5 && y < 5+st.listViewportHeight() {
			idx := st.scroll + (y - 5)
			if idx >= 0 && idx < len(st.entries) {
				if st.mode == modeDelete {
					if !st.entries[idx].isCreate {
						st.selected = idx
						st.syncSelectionScroll()
						st.toggleCurrentMark()
					}
					return end, Result{}, false
				}
				if idx == st.selected {
					r, d := st.confirmSelection()
					return end, r, d
				}
				st.selected = idx
				st.syncSelectionScroll()
			}
		}
	}
	return end, Result{}, false
}

func (st *state) moveSelection(delta int) {
	if len(st.entries) == 0 {
		return
	}
	st.selected += delta
	if st.selected < 0 {
		st.selected = len(st.entries) - 1
	} else if st.selected >= len(st.entries) {
		st.selected = 0
	}
	st.adjustScroll()
	st.syncSelectionScroll()
}

func (st *state) moveInputCursor(delta int) {
	if st.mode == modeRename {
		st.renameCursor += delta
		if st.renameCursor < 0 {
			st.renameCursor = 0
		}
		if st.renameCursor > len(st.renameBuf) {
			st.renameCursor = len(st.renameBuf)
		}
		return
	}
	st.cursorPos += delta
	if st.cursorPos < 0 {
		st.cursorPos = 0
	}
	if st.cursorPos > len(st.query) {
		st.cursorPos = len(st.query)
	}
}

func (st *state) confirmSelection() (Result, bool) {
	if len(st.entries) == 0 {
		return Result{Action: ActionCreate, Target: strings.TrimSpace(string(st.query))}, true
	}
	e := st.entries[st.selected]
	if e.isCreate {
		return Result{Action: ActionCreate, Target: e.createVal}, true
	}
	if e.result.Session.ID == st.cfg.CurrentSessionID && st.cfg.AllowCancel {
		return Result{Action: ActionCancel}, true
	}
	return Result{Action: ActionSelect, Target: e.result.Session.ID}, true
}

func (st *state) commitRename() {
	newName := strings.TrimSpace(string(st.renameBuf))
	st.mode = modeBrowse
	if newName == "" || newName == st.renameTarget.Name {
		return
	}
	if st.cfg.Callbacks.Rename != nil {
		if _, err := st.cfg.Callbacks.Rename(st.renameTarget.ID, newName); err != nil {
			st.notice = "rename failed: " + err.Error()
		} else {
			prevID, prevIsCreate := st.selectionSnapshot()
			st.notice = fmt.Sprintf("Renamed to %q", newName)
			st.reloadSessions()
			st.rebuildEntries()
			st.restoreSelection(prevID, prevIsCreate)
		}
	}
}

func (st *state) render() {
	frame := st.buildFrame()
	st.lastFrame = frame
	_, _ = cfgWrite(st.cfg.Out, frame)
}

func (st *state) renderIfChanged() {
	frame := st.buildFrame()
	if bytes.Equal(frame, st.lastFrame) {
		return
	}
	st.lastFrame = frame
	_, _ = cfgWrite(st.cfg.Out, frame)
}

func (st *state) buildFrame() []byte {
	var buf bytes.Buffer
	buf.Grow(8192)

	buf.WriteString("\x1b[?2026h") // begin synchronized frame
	buf.WriteString("\x1b[?25l")   // hide cursor while drawing
	buf.WriteString("\x1b[0m\x1b[2J\x1b[H")

	leftW, rightW := st.splitWidths()

	// --- Row 1: Header ---
	buf.WriteString("\x1b[1;1H")
	verBadge := ""
	switch {
	case st.cfg.DaemonVersion != "" && st.cfg.ClientVersion != "" && st.cfg.DaemonVersion != st.cfg.ClientVersion:
		verBadge = fmt.Sprintf(" \x1b[2m%s\x1b[0m \x1b[33m(daemon %s)\x1b[0m", st.cfg.ClientVersion, st.cfg.DaemonVersion)
	case st.cfg.DaemonVersion != "":
		verBadge = fmt.Sprintf(" \x1b[2m%s\x1b[0m", st.cfg.DaemonVersion)
	case st.cfg.ClientVersion != "":
		verBadge = fmt.Sprintf(" \x1b[2m%s\x1b[0m \x1b[33m(older daemon)\x1b[0m", st.cfg.ClientVersion)
	}
	header := fmt.Sprintf(" \x1b[1;36mmplex\x1b[0m%s \x1b[2m· %d %s\x1b[0m", verBadge, len(st.sessions), plural(len(st.sessions), "session", "sessions"))
	buf.WriteString(header)
	if st.notice != "" {
		headerVisW := runewidth.StringWidth(" mplex") + runewidth.StringWidth(stripSimpleVersionWidth(st.cfg.DaemonVersion, st.cfg.ClientVersion)) + 16
		buf.WriteString("  \x1b[33m")
		buf.WriteString(truncateVisual(st.notice, max(10, st.cols-headerVisW)))
		buf.WriteString("\x1b[0m")
	}

	// --- Row 2: Thin horizontal rule ---
	buf.WriteString("\x1b[2;1H\x1b[2m")
	if rightW > 0 {
		buf.WriteString(strings.Repeat("─", leftW))
		buf.WriteString("┬")
		buf.WriteString(strings.Repeat("─", rightW))
	} else {
		buf.WriteString(strings.Repeat("─", st.cols))
	}
	buf.WriteString("\x1b[0m")

	// --- Row 3: Search / Rename / Delete mode bar (left pane) ---
	buf.WriteString("\x1b[3;1H")
	var cursorRow, cursorCol int
	switch st.mode {
	case modeRename:
		prefix := " \x1b[1;33mrename ❯\x1b[0m "
		prefixVis := 10
		buf.WriteString(prefix)
		text := string(st.renameBuf)
		maxInputW := max(4, leftW-prefixVis-1)
		buf.WriteString(truncateVisual(text, maxInputW))
		cursorRow = 3
		cursorCol = prefixVis + 1 + runewidth.StringWidth(string(st.renameBuf[:st.renameCursor]))
		if cursorCol > leftW {
			cursorCol = leftW
		}
	case modeDelete, modeConfirmKill:
		marked := len(st.markedTargets())
		label := fmt.Sprintf("delete mode · %d marked", marked)
		if q := strings.TrimSpace(string(st.query)); q != "" {
			label = fmt.Sprintf("delete mode (%s) · %d marked", q, marked)
		}
		buf.WriteString(" \x1b[1;31m")
		buf.WriteString(truncateVisual(label, max(4, leftW-2)))
		buf.WriteString("\x1b[0m")
	default:
		prefix := " \x1b[1;35m❯\x1b[0m "
		prefixVis := 3
		buf.WriteString(prefix)
		text := string(st.query)
		if text == "" {
			buf.WriteString("\x1b[2mfilter or type name to create...\x1b[0m")
		} else {
			maxInputW := max(4, leftW-prefixVis-1)
			buf.WriteString(truncateVisual(text, maxInputW))
		}
		cursorRow = 3
		cursorCol = prefixVis + 1 + runewidth.StringWidth(string(st.query[:st.cursorPos]))
		if cursorCol > leftW {
			cursorCol = leftW
		}
	}

	// --- Row 4: Search divider ---
	buf.WriteString("\x1b[4;1H\x1b[2m")
	buf.WriteString(strings.Repeat("─", leftW))
	buf.WriteString("\x1b[0m")

	// --- Rows 5 .. rows-2: Session List (left pane) ---
	vh := st.listViewportHeight()
	for i := 0; i < vh; i++ {
		row := 5 + i
		idx := st.scroll + i
		if idx >= len(st.entries) {
			break
		}
		fmt.Fprintf(&buf, "\x1b[%d;1H", row)
		st.renderListRow(&buf, st.entries[idx], idx == st.selected, leftW)
	}

	// --- Right pane: Live Preview ---
	if rightW > 0 {
		divCol := leftW + 1
		for r := 3; r <= st.rows-2; r++ {
			fmt.Fprintf(&buf, "\x1b[%d;%dH\x1b[2m│\x1b[0m", r, divCol)
		}
		st.renderPreviewPane(&buf, divCol+1, rightW)
	}

	// --- Row rows-1: Bottom rule ---
	fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[2m", st.rows-1)
	if rightW > 0 {
		buf.WriteString(strings.Repeat("─", leftW))
		buf.WriteString("┴")
		buf.WriteString(strings.Repeat("─", rightW))
	} else {
		buf.WriteString(strings.Repeat("─", st.cols))
	}
	buf.WriteString("\x1b[0m")

	// --- Row rows: Footer / Confirm prompt ---
	fmt.Fprintf(&buf, "\x1b[%d;1H", st.rows)
	switch st.mode {
	case modeConfirmKill:
		var prompt string
		if len(st.killTargets) == 1 {
			prompt = fmt.Sprintf("Kill session %q?", st.killTargets[0].Name)
		} else {
			names := make([]string, 0, len(st.killTargets))
			for _, s := range st.killTargets {
				names = append(names, s.Name)
			}
			prompt = fmt.Sprintf("Kill %d sessions (%s)?", len(st.killTargets), strings.Join(names, ", "))
		}
		prompt = truncateVisual(prompt, max(12, st.cols-9))
		fmt.Fprintf(&buf, " \x1b[1;31m%s\x1b[0m [y/N]", prompt)
	case modeDelete:
		marked := len(st.markedTargets())
		footer := fmt.Sprintf(" Space/Click:mark · Tab:mark+next · a:all · Enter:delete (%d) · Esc:cancel", marked)
		buf.WriteString("\x1b[2m")
		buf.WriteString(truncateVisual(footer, st.cols-1))
		buf.WriteString("\x1b[0m")
	case modeRename:
		buf.WriteString(" \x1b[2mEnter\x1b[0m save · \x1b[2mEsc\x1b[0m cancel")
	default:
		var hints []string
		hints = append(hints, "Enter:switch")
		if len(st.sessions) > 1 {
			hints = append(hints, "Tab:last")
		}
		hints = append(hints, "Alt+Enter:new", "Ctrl+R:rename", "Ctrl+X:delete")
		if st.cfg.CurrentSessionID != "" {
			hints = append(hints, "Ctrl+D:detach")
		} else {
			hints = append(hints, "Ctrl+D:quit")
		}
		if st.cfg.AllowCancel {
			hints = append(hints, "Esc:back")
			if st.cfg.TriggerLabel != "" && st.cfg.TriggerLabel != "none" {
				hints = append(hints, st.cfg.TriggerLabel+":literal")
			}
		} else if st.cfg.ExitOnEsc {
			hints = append(hints, "Esc:quit")
		}
		footer := " " + strings.Join(hints, " · ")
		buf.WriteString("\x1b[2m")
		buf.WriteString(truncateVisual(footer, st.cols-1))
		buf.WriteString("\x1b[0m")
	}

	// Position cursor cleanly inside input prompt (browse & rename modes only).
	if st.mode == modeBrowse || st.mode == modeRename {
		fmt.Fprintf(&buf, "\x1b[%d;%dH\x1b[?25h", cursorRow, cursorCol)
	}
	buf.WriteString("\x1b[?2026l") // end synchronized frame

	return buf.Bytes()
}

func (st *state) renderListRow(buf *bytes.Buffer, e listEntry, selected bool, width int) {
	if selected {
		buf.WriteString("\x1b[48;5;237m")
	}

	if e.isCreate {
		pointer := "  "
		if selected {
			pointer = "\x1b[1;32m▸ \x1b[0;48;5;237m"
		}
		buf.WriteString(pointer)
		if st.mode == modeDelete || st.mode == modeConfirmKill {
			buf.WriteString("\x1b[2m")
		} else {
			buf.WriteString("\x1b[32m")
		}
		lbl := truncateVisual(e.createLbl, max(4, width-3))
		buf.WriteString(lbl)
		pad := width - 2 - runewidth.StringWidth(lbl)
		if pad > 0 && selected {
			buf.WriteString(strings.Repeat(" ", pad))
		}
		buf.WriteString("\x1b[0m")
		return
	}

	s := e.result.Session
	used := 0
	if selected {
		if st.mode == modeDelete || st.mode == modeConfirmKill {
			buf.WriteString("\x1b[1;31m▸ \x1b[0;48;5;237m")
		} else {
			buf.WriteString("\x1b[1;36m▸ \x1b[0;48;5;237m")
		}
	} else {
		buf.WriteString("  ")
	}
	used += 2

	// Multi-select checkbox in delete / confirm-kill mode
	if st.mode == modeDelete || st.mode == modeConfirmKill {
		if st.deleteMarked[s.ID] {
			buf.WriteString("\x1b[1;31m[x]\x1b[0m")
		} else {
			buf.WriteString("\x1b[2m[ ]\x1b[0m")
		}
		if selected {
			buf.WriteString("\x1b[48;5;237m")
		}
		buf.WriteByte(' ')
		used += 4
	}

	// Status indicator dot
	if s.ID == st.cfg.CurrentSessionID {
		buf.WriteString("\x1b[32m●\x1b[0m")
	} else if s.State == protocol.SessionStateNeedsInput {
		buf.WriteString("\x1b[1;31m◆\x1b[0m")
	} else if s.Attached {
		buf.WriteString("\x1b[33m●\x1b[0m")
	} else if s.HasBell {
		buf.WriteString("\x1b[1;31m◆\x1b[0m")
	} else if s.State == protocol.SessionStateWorking {
		buf.WriteString("\x1b[1;36m◐\x1b[0m")
	} else if s.UnreadOutput {
		buf.WriteString("\x1b[36m●\x1b[0m")
	} else if s.State == protocol.SessionStateIdle {
		buf.WriteString("\x1b[32m○\x1b[0m")
	} else {
		buf.WriteString("\x1b[2m○\x1b[0m")
	}
	if selected {
		buf.WriteString("\x1b[48;5;237m")
	}
	buf.WriteByte(' ')
	used += 2

	// Session name with fuzzy match highlighting
	matchSet := make(map[int]bool, len(e.result.NameMatch))
	for _, idx := range e.result.NameMatch {
		matchSet[idx] = true
	}

	maxNameW := max(8, width/2)
	nameW := 0
	for i, r := range []rune(s.Name) {
		rw := runewidth.RuneWidth(r)
		if rw < 1 {
			rw = 1
		}
		if nameW+rw > maxNameW {
			break
		}
		if matchSet[i] {
			buf.WriteString("\x1b[1;35m")
			buf.WriteRune(r)
			buf.WriteString("\x1b[0m")
			if selected {
				buf.WriteString("\x1b[48;5;237m")
			}
		} else {
			if selected {
				buf.WriteString("\x1b[1m")
				buf.WriteRune(r)
				buf.WriteString("\x1b[22m")
			} else {
				buf.WriteRune(r)
			}
		}
		nameW += rw
	}
	used += nameW

	// Agent state / activity / bell badge right after session name
	writeBadge := func(ansi, text string) {
		bw := runewidth.StringWidth(text) + 1
		if width-used < bw+1 {
			return
		}
		buf.WriteByte(' ')
		buf.WriteString(ansi)
		buf.WriteString(text)
		buf.WriteString("\x1b[0m")
		if selected {
			buf.WriteString("\x1b[48;5;237m")
		}
		used += bw
	}
	switch s.State {
	case protocol.SessionStateNeedsInput:
		writeBadge("\x1b[1;31m", "! input")
	case protocol.SessionStateWorking:
		writeBadge("\x1b[36m", "working")
	case protocol.SessionStateIdle:
		if s.HasBell {
			writeBadge("\x1b[1;31m", "!")
		} else {
			writeBadge("\x1b[32m", "idle")
		}
	default:
		if s.HasBell {
			writeBadge("\x1b[1;31m", "!")
		} else if s.UnreadOutput {
			writeBadge("\x1b[36m", "new")
		}
	}

	// Metadata suffix: state message + attached status + fg command + short cwd + age
	var metaParts []string
	if s.StateMessage != "" {
		metaParts = append(metaParts, s.StateMessage)
	}
	if s.Attached && s.ID != st.cfg.CurrentSessionID {
		metaParts = append(metaParts, "attached")
	}
	if s.FgCommand != "" {
		metaParts = append(metaParts, s.FgCommand)
	}
	if s.Cwd != "" {
		metaParts = append(metaParts, shortenPath(s.Cwd, st.homeDir))
	}
	age := shortAge(s.LastActiveAt)

	avail := width - used - 1
	if avail > 4 {
		meta := ""
		if len(metaParts) > 0 {
			meta = " " + strings.Join(metaParts, " · ")
		}
		ageSuffix := ""
		if age != "" && avail > len(age)+3 {
			ageSuffix = " " + age
		}
		metaLimit := avail - runewidth.StringWidth(ageSuffix)
		if metaLimit > 2 && meta != "" {
			meta = truncateVisual(meta, metaLimit)
			buf.WriteString("\x1b[2m")
			buf.WriteString(meta)
			buf.WriteString("\x1b[0m")
			if selected {
				buf.WriteString("\x1b[48;5;237m")
			}
			used += runewidth.StringWidth(meta)
		}
		if ageSuffix != "" {
			pad := width - used - runewidth.StringWidth(ageSuffix) - 1
			if pad > 0 {
				buf.WriteString(strings.Repeat(" ", pad))
				used += pad
			}
			buf.WriteString("\x1b[2m")
			buf.WriteString(ageSuffix)
			used += runewidth.StringWidth(ageSuffix)
		}
	}

	if selected && used < width {
		buf.WriteString(strings.Repeat(" ", width-used))
	}
	buf.WriteString("\x1b[0m")
}

func (st *state) renderPreviewPane(buf *bytes.Buffer, startCol, width int) {
	if st.selected < 0 || st.selected >= len(st.entries) {
		return
	}
	e := st.entries[st.selected]

	// Row 3: preview header
	fmt.Fprintf(buf, "\x1b[3;%dH", startCol)
	if e.isCreate {
		buf.WriteString(" \x1b[1;32mNew Session\x1b[0m")
		fmt.Fprintf(buf, "\x1b[4;%dH\x1b[2m%s\x1b[0m", startCol, strings.Repeat("─", width))
		row := 6
		if e.createVal != "" {
			fmt.Fprintf(buf, "\x1b[%d;%dH \x1b[2mName:\x1b[0m      %s", row, startCol, truncateVisual(e.createVal, max(4, width-13)))
			row++
		}
		cwd := shortenPath(st.cfg.DefaultCwd, st.homeDir)
		if cwd == "" {
			cwd = "~"
		}
		fmt.Fprintf(buf, "\x1b[%d;%dH \x1b[2mDirectory:\x1b[0m %s", row, startCol, truncateVisual(cwd, max(4, width-13)))
		row++
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		fmt.Fprintf(buf, "\x1b[%d;%dH \x1b[2mShell:\x1b[0m     %s", row, startCol, truncateVisual(shell, max(4, width-13)))
		row += 2
		fmt.Fprintf(buf, "\x1b[%d;%dH \x1b[2mPress Enter to launch a native terminal.\x1b[0m", row, startCol)
		row++
		fmt.Fprintf(buf, "\x1b[%d;%dH \x1b[2mType a name above to label it, or pick an existing session.\x1b[0m", row, startCol)
		return
	}

	s := e.result.Session
	maxW := max(4, width-1)
	used := 0

	base := fmt.Sprintf(" %s", s.Name)
	if s.FgCommand != "" {
		base += " [" + s.FgCommand + "]"
	}
	baseTrunc := truncateVisual(base, maxW)
	buf.WriteString("\x1b[1m")
	buf.WriteString(baseTrunc)
	buf.WriteString("\x1b[0m")
	used += runewidth.StringWidth(baseTrunc)

	writePreviewBadge := func(ansi, badge string) {
		avail := maxW - used
		if avail <= 4 {
			return
		}
		text := truncateVisual(badge, avail)
		if text == "" {
			return
		}
		buf.WriteString(ansi)
		buf.WriteString(text)
		buf.WriteString("\x1b[0m")
		used += runewidth.StringWidth(text)
	}
	switch s.State {
	case protocol.SessionStateNeedsInput:
		badge := " · ! needs input"
		if s.StateMessage != "" {
			badge += ": " + s.StateMessage
		}
		writePreviewBadge("\x1b[1;31m", badge)
	case protocol.SessionStateWorking:
		badge := " · ◐ working"
		if s.StateMessage != "" {
			badge += ": " + s.StateMessage
		}
		writePreviewBadge("\x1b[1;36m", badge)
	case protocol.SessionStateIdle:
		badge := " · ○ idle"
		if s.StateMessage != "" {
			badge += ": " + s.StateMessage
		}
		writePreviewBadge("\x1b[32m", badge)
	default:
		if s.HasBell {
			writePreviewBadge("\x1b[1;31m", " · ! bell")
		} else if s.UnreadOutput {
			writePreviewBadge("\x1b[1;36m", " · ● new")
		}
	}

	if st.previewScroll > 0 {
		scrollBadge := fmt.Sprintf(" · ↑%d %s", st.previewScroll, plural(st.previewScroll, "line", "lines"))
		if sw := runewidth.StringWidth(scrollBadge); used+sw <= maxW {
			buf.WriteString("\x1b[1;33m")
			buf.WriteString(scrollBadge)
			buf.WriteString("\x1b[0m")
			used += sw
		}
	}

	suffix := ""
	if s.Attached && s.ID != st.cfg.CurrentSessionID {
		suffix = " · active in another window"
	} else if s.InAltScreen {
		suffix = " · fullscreen"
	} else if s.Scrollback > 0 {
		suffix = fmt.Sprintf(" · %d scrollback", s.Scrollback)
	}
	if suffix != "" && maxW-used > 3 {
		buf.WriteString("\x1b[2m")
		buf.WriteString(truncateVisual(suffix, maxW-used))
		buf.WriteString("\x1b[0m")
	}

	// Row 4: preview divider
	fmt.Fprintf(buf, "\x1b[4;%dH\x1b[2m%s\x1b[0m", startCol, strings.Repeat("─", width))

	// Rows 5..rows-2: live screen preview lines
	cached, ok := st.previewCache[s.ID]
	if !ok || len(cached.lines) == 0 {
		fmt.Fprintf(buf, "\x1b[6;%dH \x1b[2m(empty screen)\x1b[0m", startCol)
		return
	}

	maxLines := st.rows - 6
	for i := 0; i < len(cached.lines) && i < maxLines; i++ {
		fmt.Fprintf(buf, "\x1b[%d;%dH %s\x1b[0m", 5+i, startCol, cached.lines[i])
	}
}

func shortenPath(p, home string) string {
	if p == "" {
		return ""
	}
	if home != "" && strings.HasPrefix(p, home) {
		p = "~" + strings.TrimPrefix(p, home)
	}
	parts := strings.Split(p, "/")
	if len(parts) > 3 {
		return parts[0] + "/…/" + strings.Join(parts[len(parts)-2:], "/")
	}
	return p
}

func shortAge(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < 10*time.Second:
		return "now"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func truncateVisual(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if runewidth.StringWidth(s) <= maxW {
		return s
	}
	if maxW == 1 {
		return "…"
	}
	var out strings.Builder
	w := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if rw < 1 {
			rw = 1
		}
		if w+rw > maxW-1 {
			break
		}
		out.WriteRune(r)
		w += rw
	}
	out.WriteRune('…')
	return out.String()
}

func scanCSIEndLocal(seq []byte) int {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' {
		return 0
	}
	for i := 2; i < len(seq); i++ {
		b := seq[i]
		if b >= 0x40 && b <= 0x7E {
			return i + 1
		}
		if b < 0x20 || b > 0x3F {
			return 0
		}
	}
	return 0
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func stripSimpleVersionWidth(daemonVer, clientVer string) string {
	switch {
	case daemonVer != "" && clientVer != "" && daemonVer != clientVer:
		return fmt.Sprintf(" %s (daemon %s)", clientVer, daemonVer)
	case daemonVer != "":
		return " " + daemonVer
	case clientVer != "":
		return fmt.Sprintf(" %s (older daemon)", clientVer)
	default:
		return ""
	}
}

func cfgWrite(w io.Writer, b []byte) (int, error) {
	if w == nil {
		return len(b), nil
	}
	return w.Write(b)
}
