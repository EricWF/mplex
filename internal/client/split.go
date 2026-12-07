package client

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/EricWF/mplex/internal/layout"
	"github.com/EricWF/mplex/internal/protocol"
)

type splitController struct {
	tree            *layout.Tree
	focusedPaneID   string
	nextPaneNum     int
	paneLastSession map[string]string
	paneScroll      map[string]int
	paneStates      map[string]protocol.PaneRuntimeState
	paneInfos       map[string]protocol.SessionInfo
	focusHistory    []string // recent focused session IDs (newest last)

	// Mouse divider drag state
	dragDivNodeID string
	dragDivDir    layout.Direction
	dragDivParent layout.Rect

	// Mouse per-pane drag text selection state (when pane MouseMode == 0)
	selPaneID  string
	selPaneRec layout.PaneRect
	sel        *protocol.PaneSelection
	selDragged bool
}

func newSplitController() *splitController {
	return &splitController{
		paneLastSession: make(map[string]string),
		paneScroll:      make(map[string]int),
		paneStates:      make(map[string]protocol.PaneRuntimeState),
		paneInfos:       make(map[string]protocol.SessionInfo),
	}
}

func (sc *splitController) allocPaneID() string {
	sc.nextPaneNum++
	return fmt.Sprintf("p%d", sc.nextPaneNum)
}

func (sc *splitController) isActive() bool {
	return sc.tree != nil && sc.tree.PaneCount() > 1
}

func (sc *splitController) focusedSessionID() string {
	if sc.tree == nil || sc.focusedPaneID == "" {
		return ""
	}
	sid, _ := sc.tree.SessionOf(sc.focusedPaneID)
	return sid
}

func (sc *splitController) focusedSessionInfo() (protocol.SessionInfo, bool) {
	sid := sc.focusedSessionID()
	if sid == "" {
		return protocol.SessionInfo{}, false
	}
	info, ok := sc.paneInfos[sid]
	return info, ok
}

func (sc *splitController) recordFocusedSession(sessionID string) {
	if sessionID == "" {
		return
	}
	// Remove previous occurrence and append at end.
	out := sc.focusHistory[:0]
	for _, id := range sc.focusHistory {
		if id != sessionID {
			out = append(out, id)
		}
	}
	sc.focusHistory = append(out, sessionID)
}

func (sc *splitController) visibleSessionSet() map[string]bool {
	if sc.tree == nil {
		return nil
	}
	ids := sc.tree.SessionIDs()
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// startFromSingle seeds the layout tree with the currently attached single session
// and splits it along dir with newSessionID.
func (sc *splitController) startFromSingle(curSession protocol.SessionInfo, dir layout.Direction, newSessionID string) bool {
	p1 := sc.allocPaneID()
	p2 := sc.allocPaneID()
	sc.tree = layout.NewSingle(p1, curSession.ID)
	sc.paneInfos[curSession.ID] = curSession
	sc.recordFocusedSession(curSession.ID)
	if !sc.tree.Split(p1, dir, p2, newSessionID) {
		sc.tree = nil
		return false
	}
	sc.focusedPaneID = p2
	sc.recordFocusedSession(newSessionID)
	sc.clearMouseDrags()
	return true
}

// splitFocused splits the currently focused pane along dir with newSessionID.
func (sc *splitController) splitFocused(dir layout.Direction, newSessionID string) bool {
	if sc.tree == nil || sc.focusedPaneID == "" {
		return false
	}
	newPaneID := sc.allocPaneID()
	if !sc.tree.Split(sc.focusedPaneID, dir, newPaneID, newSessionID) {
		return false
	}
	sc.focusedPaneID = newPaneID
	sc.recordFocusedSession(newSessionID)
	sc.clearMouseDrags()
	return true
}

// canSplitFocused checks whether splitting the focused pane leaves both halves usable.
func (sc *splitController) canSplitFocused(curSessionID string, dir layout.Direction, sz protocol.WinSize) bool {
	rows, cols := int(sz.Rows), int(sz.Cols)
	if !sc.isActive() {
		tmp := layout.NewSingle("p0", curSessionID)
		return tmp.CanSplit("p0", dir, rows, cols)
	}
	return sc.tree.CanSplit(sc.focusedPaneID, dir, rows, cols)
}

// lastOtherSession returns the most recently focused session currently in another pane
// (useful so unsplitting sets client.lastSessionID to the pane you just collapsed away).
func (sc *splitController) lastOtherSession(excludeSessionID string) string {
	if sc.tree == nil {
		return ""
	}
	visible := sc.visibleSessionSet()
	for i := len(sc.focusHistory) - 1; i >= 0; i-- {
		id := sc.focusHistory[i]
		if id != excludeSessionID && visible[id] {
			return id
		}
	}
	for _, id := range sc.tree.SessionIDs() {
		if id != excludeSessionID {
			return id
		}
	}
	return ""
}

func (sc *splitController) clearMouseDrags() {
	sc.dragDivNodeID = ""
	sc.selPaneID = ""
	sc.sel = nil
	sc.selDragged = false
}

func (sc *splitController) reset() {
	sc.tree = nil
	sc.focusedPaneID = ""
	clear(sc.paneLastSession)
	clear(sc.paneScroll)
	clear(sc.paneStates)
	clear(sc.paneInfos)
	sc.focusHistory = sc.focusHistory[:0]
	sc.clearMouseDrags()
}

func (sc *splitController) updatePaneStates(ev protocol.PaneStatesEvent) {
	for _, ps := range ev.Panes {
		sc.paneStates[ps.PaneID] = ps
		// Keep local scroll offset synced with clamped actual offset from daemon.
		if cur, ok := sc.paneScroll[ps.PaneID]; ok && cur != ps.ScrollOffset {
			sc.paneScroll[ps.PaneID] = ps.ScrollOffset
		}
	}
}

func (sc *splitController) updateSessionInfos(infos map[string]protocol.SessionInfo) {
	for id, info := range infos {
		sc.paneInfos[id] = info
	}
}

func (sc *splitController) buildLayoutReq(sz protocol.WinSize, forceRedraw bool) protocol.LayoutReq {
	if sc.tree == nil || sc.tree.PaneCount() == 0 {
		return protocol.LayoutReq{OuterSize: sz}
	}
	panes, dividers := sc.tree.Compute(int(sz.Rows), int(sz.Cols))
	paneSpecs := make([]protocol.PaneSpec, 0, len(panes))
	for _, p := range panes {
		paneSpecs = append(paneSpecs, protocol.PaneSpec{
			PaneID:       p.PaneID,
			SessionID:    p.SessionID,
			Row:          p.Outer.Row,
			Col:          p.Outer.Col,
			Rows:         p.Outer.Rows,
			Cols:         p.Outer.Cols,
			ContentRow:   p.Content.Row,
			ContentRows:  p.Content.Rows,
			ContentCols:  p.Content.Cols,
			ScrollOffset: sc.paneScroll[p.PaneID],
			Focused:      p.PaneID == sc.focusedPaneID,
		})
	}
	divSpecs := make([]protocol.DividerSpec, 0, len(dividers))
	for _, d := range dividers {
		divSpecs = append(divSpecs, protocol.DividerSpec{
			Vertical: d.Dir == layout.SplitVertical,
			Row:      d.Row,
			Col:      d.Col,
			Length:   d.Length,
		})
	}
	var selCopy *protocol.PaneSelection
	if sc.sel != nil && sc.selDragged {
		c := *sc.sel
		selCopy = &c
	}
	return protocol.LayoutReq{
		Panes:       paneSpecs,
		Dividers:    divSpecs,
		OuterSize:   sz,
		Selection:   selCopy,
		ForceRedraw: forceRedraw,
	}
}

func (sc *splitController) focusPane(paneID string) bool {
	if paneID == "" || paneID == sc.focusedPaneID {
		return false
	}
	sid, ok := sc.tree.SessionOf(paneID)
	if !ok {
		return false
	}
	sc.focusedPaneID = paneID
	sc.recordFocusedSession(sid)
	return true
}

func (sc *splitController) focusDirection(dir layout.FocusDir, sz protocol.WinSize) bool {
	if !sc.isActive() {
		return false
	}
	nextID, ok := sc.tree.FocusNeighbor(sc.focusedPaneID, dir, int(sz.Rows), int(sz.Cols))
	if !ok {
		return false
	}
	return sc.focusPane(nextID)
}

func (sc *splitController) resizeDirection(dir layout.FocusDir) bool {
	if !sc.isActive() {
		return false
	}
	return sc.tree.AdjustRatio(sc.focusedPaneID, dir, 0.05)
}

// setFocusedSession swaps the session shown in the focused pane, remembering the
// previous session for per-pane Ctrl+^ flipping.
func (sc *splitController) setFocusedSession(newSessionID string) bool {
	if sc.tree == nil || sc.focusedPaneID == "" || newSessionID == "" {
		return false
	}
	oldID, ok := sc.tree.SessionOf(sc.focusedPaneID)
	if !ok || oldID == newSessionID {
		return false
	}
	sc.paneLastSession[sc.focusedPaneID] = oldID
	sc.paneScroll[sc.focusedPaneID] = 0
	sc.tree.SetSession(sc.focusedPaneID, newSessionID)
	sc.recordFocusedSession(newSessionID)
	return true
}

// removeSession removes the pane displaying sessionID (on exit or steal).
// Returns (found, remainingPaneCount, survivingSessionID).
func (sc *splitController) removeSession(sessionID string) (found bool, remaining int, survivingSessID string) {
	if sc.tree == nil {
		return false, 0, ""
	}
	paneID, ok := sc.tree.FindPaneBySession(sessionID)
	if !ok {
		return false, sc.tree.PaneCount(), sc.focusedSessionID()
	}
	delete(sc.paneLastSession, paneID)
	delete(sc.paneScroll, paneID)
	delete(sc.paneStates, paneID)
	delete(sc.paneInfos, sessionID)
	if sc.selPaneID == paneID {
		sc.selPaneID = ""
		sc.sel = nil
		sc.selDragged = false
	}

	nextFocus, _ := sc.tree.Remove(paneID)
	if paneID == sc.focusedPaneID {
		sc.focusedPaneID = nextFocus
	}
	rem := sc.tree.PaneCount()
	if rem == 0 {
		sc.reset()
		return true, 0, ""
	}
	surv := sc.focusedSessionID()
	sc.recordFocusedSession(surv)
	return true, rem, surv
}

// handleInput routes raw stdin bytes in split mode: SGR mouse events are handled
// for pane focus, divider dragging, per-pane scrollback, per-pane drag selection
// (OSC 52 copy), or coordinate-translated forwarding into mouse-enabled TUIs;
// all other keystrokes go directly to the focused pane's PTY.
func (sc *splitController) handleInput(rc *RPCConn, sz protocol.WinSize, chunk []byte) (layoutDirty bool, focusChanged bool) {
	if !sc.isActive() || len(chunk) == 0 {
		return false, false
	}

	var keyBuf []byte
	flushKeys := func() {
		if len(keyBuf) == 0 {
			return
		}
		if sc.sel != nil {
			sc.sel = nil
			sc.selPaneID = ""
			sc.selDragged = false
			layoutDirty = true
		}
		if sc.paneScroll[sc.focusedPaneID] > 0 {
			sc.paneScroll[sc.focusedPaneID] = 0
			layoutDirty = true
		}
		if sid := sc.focusedSessionID(); sid != "" {
			_ = rc.SendPaneStdin(sid, keyBuf)
		}
		keyBuf = keyBuf[:0]
	}

	for len(chunk) > 0 {
		if bytes.HasPrefix(chunk, []byte("\x1b[<")) {
			if btn, x, y, release, consumed, ok := parseSGRMousePrefix(chunk); ok {
				flushKeys()
				ld, fc := sc.handleMouseEvent(rc, sz, btn, x, y, release)
				if ld {
					layoutDirty = true
				}
				if fc {
					focusChanged = true
				}
				chunk = chunk[consumed:]
				continue
			}
		}
		// Copy next byte (or search ahead to next possible SGR mouse prefix).
		next := bytes.Index(chunk[1:], []byte("\x1b[<"))
		if next < 0 {
			keyBuf = append(keyBuf, chunk...)
			break
		}
		keyBuf = append(keyBuf, chunk[:next+1]...)
		chunk = chunk[next+1:]
	}
	flushKeys()
	return layoutDirty, focusChanged
}

func (sc *splitController) handleMouseEvent(rc *RPCConn, sz protocol.WinSize, btn, x, y int, release bool) (layoutDirty bool, focusChanged bool) {
	rows, cols := int(sz.Rows), int(sz.Cols)
	row := y - 1 // 0-indexed outer row
	col := x - 1 // 0-indexed outer col

	// 1. Active divider drag in progress
	if sc.dragDivNodeID != "" {
		if release {
			sc.dragDivNodeID = ""
			return false, false
		}
		if btn&32 != 0 {
			var ratio float64
			if sc.dragDivDir == layout.SplitVertical && sc.dragDivParent.Cols > 1 {
				ratio = float64(col-sc.dragDivParent.Col) / float64(sc.dragDivParent.Cols-1)
			} else if sc.dragDivDir == layout.SplitHorizontal && sc.dragDivParent.Rows > 1 {
				ratio = float64(row-sc.dragDivParent.Row) / float64(sc.dragDivParent.Rows-1)
			}
			if ratio > 0 && sc.tree.SetDividerRatio(sc.dragDivNodeID, ratio) {
				return true, false
			}
		}
		return false, false
	}

	// 2. Active per-pane text selection drag in progress
	if sc.selPaneID != "" && sc.sel != nil {
		relR := clampInt(row-sc.selPaneRec.Content.Row, 0, max(0, sc.selPaneRec.Content.Rows-1))
		relC := clampInt(col-sc.selPaneRec.Content.Col, 0, max(0, sc.selPaneRec.Content.Cols-1))
		if release {
			wasDragged := sc.selDragged
			selCopy := *sc.sel
			paneRec := sc.selPaneRec
			scrollOff := sc.paneScroll[sc.selPaneID]
			sc.selPaneID = ""
			sc.sel = nil
			sc.selDragged = false
			if wasDragged {
				if text, err := rc.CopyPaneSelection(protocol.PaneCopyReq{
					SessionID:    paneRec.SessionID,
					Rows:         paneRec.Content.Rows,
					Cols:         paneRec.Content.Cols,
					ScrollOffset: scrollOff,
					Selection:    selCopy,
				}); err == nil && text != "" {
					rc.WriteStdoutRaw(encodeOSC52Copy(text))
				}
				return true, false
			}
			return false, false
		}
		if btn&32 != 0 {
			if relR != sc.sel.EndRow || relC != sc.sel.EndCol {
				sc.sel.EndRow = relR
				sc.sel.EndCol = relC
				sc.selDragged = true
				return true, false
			}
			return false, false
		}
	}

	pane, div, inHeader := sc.tree.HitTest(row, col, rows, cols)

	// 3. Divider left-press starts resize drag.
	if div != nil {
		if !release && btn == 0 {
			sc.dragDivNodeID = div.NodeID
			sc.dragDivDir = div.Dir
			sc.dragDivParent = div.ParentRect
		}
		return false, false
	}
	if pane == nil {
		return false, false
	}

	// 4. Header click focuses pane without passing a click to the inner app.
	if inHeader {
		if !release && btn == 0 {
			if sc.focusPane(pane.PaneID) {
				return true, true
			}
		}
		return false, false
	}

	relRow := clampInt(row-pane.Content.Row, 0, max(0, pane.Content.Rows-1))
	relCol := clampInt(col-pane.Content.Col, 0, max(0, pane.Content.Cols-1))
	paneX := relCol + 1
	paneY := relRow + 1

	st := sc.paneStates[pane.PaneID]

	// 5. Mouse wheel up/down (btn 64/65): forward to TUI if MouseMode > 0, else scroll pane scrollback!
	if !release && (btn == 64 || btn == 65) {
		if st.MouseMode > 0 {
			if seq := encodePaneMouse(btn, paneX, paneY, false, st.MouseMode, st.MouseEncoding); len(seq) > 0 {
				_ = rc.SendPaneStdin(pane.SessionID, seq)
			}
			return false, false
		}
		if !st.InAltScreen {
			delta := 3
			if btn == 65 {
				delta = -3
			}
			next := sc.paneScroll[pane.PaneID] + delta
			if next < 0 {
				next = 0
			}
			maxOff := st.TotalLines - pane.Content.Rows
			if maxOff < 0 {
				maxOff = 0
			}
			if st.TotalLines > 0 && next > maxOff {
				next = maxOff
			}
			if next != sc.paneScroll[pane.PaneID] {
				sc.paneScroll[pane.PaneID] = next
				return true, false
			}
		}
		return false, false
	}

	// 6. Left-button press focuses the clicked pane!
	if !release && (btn&3) == 0 && (btn&32) == 0 {
		if sc.focusPane(pane.PaneID) {
			layoutDirty = true
			focusChanged = true
		}
		if sc.sel != nil {
			sc.sel = nil
			sc.selPaneID = ""
			sc.selDragged = false
			layoutDirty = true
		}
		if st.MouseMode == 0 {
			sc.selPaneID = pane.PaneID
			sc.selPaneRec = *pane
			sc.sel = &protocol.PaneSelection{
				PaneID:   pane.PaneID,
				StartRow: relRow,
				StartCol: relCol,
				EndRow:   relRow,
				EndCol:   relCol,
			}
			sc.selDragged = false
			return layoutDirty, focusChanged
		}
	}

	// 7. Forward mouse events into mouse-enabled inner TUI with translated pane coordinates.
	if st.MouseMode > 0 {
		if seq := encodePaneMouse(btn, paneX, paneY, release, st.MouseMode, st.MouseEncoding); len(seq) > 0 {
			_ = rc.SendPaneStdin(pane.SessionID, seq)
		}
	}

	return layoutDirty, focusChanged
}

func parseSGRMousePrefix(chunk []byte) (btn, x, y int, release bool, consumed int, ok bool) {
	if !bytes.HasPrefix(chunk, []byte("\x1b[<")) {
		return 0, 0, 0, false, 0, false
	}
	end := -1
	for i := 3; i < len(chunk) && i < 32; i++ {
		if chunk[i] == 'M' || chunk[i] == 'm' {
			end = i + 1
			break
		}
		if (chunk[i] < '0' || chunk[i] > '9') && chunk[i] != ';' {
			return 0, 0, 0, false, 0, false
		}
	}
	if end < 0 {
		return 0, 0, 0, false, 0, false
	}
	parts := strings.Split(string(chunk[3:end-1]), ";")
	if len(parts) != 3 {
		return 0, 0, 0, false, 0, false
	}
	var err1, err2, err3 error
	btn, err1 = strconv.Atoi(parts[0])
	x, err2 = strconv.Atoi(parts[1])
	y, err3 = strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || x < 1 || y < 1 {
		return 0, 0, 0, false, 0, false
	}
	return btn, x, y, chunk[end-1] == 'm', end, true
}

func encodePaneMouse(btn, paneX, paneY int, release bool, mode, encoding int) []byte {
	if mode == 0 {
		return nil
	}
	isMotion := (btn & 32) != 0
	if isMotion {
		noBtn := (btn & 3) == 3
		if noBtn && mode != 1003 {
			return nil
		}
		if !noBtn && mode < 1002 {
			return nil
		}
	}

	switch encoding {
	case 1006:
		term := 'M'
		if release {
			term = 'm'
		}
		return []byte(fmt.Sprintf("\x1b[<%d;%d;%d%c", btn, paneX, paneY, term))
	case 1015:
		b := btn
		if release {
			b = 3 | (btn &^ 3)
		}
		return []byte(fmt.Sprintf("\x1b[%d;%d;%dM", b+32, paneX, paneY))
	default:
		// Legacy X10 encoding
		if paneX > 223 || paneY > 223 {
			return nil
		}
		b := btn
		if release {
			b = 3 | (btn &^ 3)
		}
		return []byte{0x1b, '[', 'M', byte(b + 32), byte(paneX + 32), byte(paneY + 32)}
	}
}

func encodeOSC52Copy(text string) []byte {
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	return []byte("\x1b]52;c;" + encoded + "\x1b\\")
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
