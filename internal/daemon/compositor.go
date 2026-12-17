package daemon

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
)

const compositeMinFrameInterval = 16 * time.Millisecond

type compPaneEntry struct {
	spec protocol.PaneSpec
	sess *Session
}

type compRowKey struct {
	row int
	col int
}

type compModeState struct {
	initialized     bool
	kittyStack      []uint32
	modifyOtherKeys int
	appCursorKeys   bool
	appKeypad       bool
	bracketedPaste  bool
	anyMotionMouse  bool
	cursorStyle     int
	cursorBlink     bool
}

type splitCompositor struct {
	daemon  *Daemon
	client  *ClientConn
	homeDir string

	dirtyCh chan struct{}
	stopCh  chan struct{}
	doneCh  chan struct{}

	paused           bool
	enteredAlt       bool
	outerSize        protocol.WinSize
	panes            []compPaneEntry
	dividers         []protocol.DividerSpec
	selection        *protocol.PaneSelection
	focusedSessionID string
	focusedBellCount uint64

	lastRows          map[compRowKey]string
	lastDividersSig   string
	lastPaneStates    []protocol.PaneRuntimeState
	transmittedKitty  map[uint32]uint64 // outerImageID -> img.Seq
	lastKittyPlaceSig string
	hadKittyPlaced    bool
	lastModes         compModeState
}

func newSplitCompositor(d *Daemon, c *ClientConn) *splitCompositor {
	homeDir, _ := os.UserHomeDir()
	sc := &splitCompositor{
		daemon:           d,
		client:           c,
		homeDir:          homeDir,
		dirtyCh:          make(chan struct{}, 1),
		stopCh:           make(chan struct{}),
		doneCh:           make(chan struct{}),
		lastRows:         make(map[compRowKey]string),
		transmittedKitty: make(map[uint32]uint64),
	}
	go sc.loop()
	return sc
}

func (sc *splitCompositor) loop() {
	defer close(sc.doneCh)
	var lastRender time.Time

	for {
		select {
		case <-sc.stopCh:
			return
		case <-sc.dirtyCh:
			if wait := compositeMinFrameInterval - time.Since(lastRender); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-sc.stopCh:
					timer.Stop()
					return
				case <-timer.C:
				}
				// Drain any coalesced signal that arrived while waiting.
				select {
				case <-sc.dirtyCh:
				default:
				}
			}
			sc.client.compMu.Lock()
			if sc.client.comp == sc && !sc.paused && len(sc.panes) > 0 {
				sc.renderLocked(false)
				lastRender = time.Now()
			}
			sc.client.compMu.Unlock()
		}
	}
}

func (c *ClientConn) notifyCompositeDirty() {
	c.compMu.Lock()
	sc := c.comp
	c.compMu.Unlock()
	if sc == nil {
		return
	}
	select {
	case sc.dirtyCh <- struct{}{}:
	default:
	}
}

func (c *ClientConn) setCompositorPaused(paused bool) {
	c.compMu.Lock()
	if c.comp != nil {
		c.comp.paused = paused
	}
	c.compMu.Unlock()
}

func (c *ClientConn) stopCompositor() {
	c.compMu.Lock()
	sc := c.comp
	c.comp = nil
	c.compMu.Unlock()
	if sc == nil {
		return
	}
	close(sc.stopCh)
	<-sc.doneCh
}

func (d *Daemon) handleLayoutReq(c *ClientConn, req protocol.LayoutReq) protocol.LayoutResp {
	// Empty layout => exit split mode cleanly (keeping sessions alive in background).
	if len(req.Panes) == 0 {
		c.stopCompositor()
		for _, sess := range c.splitSessionList() {
			sess.Detach(c)
		}
		c.setSplitSessions(nil)
		return protocol.LayoutResp{}
	}

	if req.OuterSize.Rows > 0 && req.OuterSize.Cols > 0 {
		c.setSize(req.OuterSize)
		d.observeClientResize(req.OuterSize)
	}

	// Resolve all target sessions before mutating state.
	entries := make([]compPaneEntry, 0, len(req.Panes))
	newMap := make(map[string]*Session, len(req.Panes))
	for _, p := range req.Panes {
		sess := d.findSession(p.SessionID)
		if sess == nil {
			return protocol.LayoutResp{Error: fmt.Sprintf("session %q not found", p.SessionID)}
		}
		if sess.IsExited() {
			return protocol.LayoutResp{Error: fmt.Sprintf("session %q has exited", p.SessionID)}
		}
		entries = append(entries, compPaneEntry{spec: p, sess: sess})
		newMap[sess.id] = sess
	}

	// Determine pixel cell dimensions for accurate per-pane pixel geometry.
	profile := d.snapshotOuterProfile()
	cellW, cellH := profile.cellW, profile.cellH
	if req.OuterSize.XPixel > 0 && req.OuterSize.Cols > 0 {
		if cw := int(req.OuterSize.XPixel) / int(req.OuterSize.Cols); cw > 0 {
			cellW = cw
		}
	}
	if req.OuterSize.YPixel > 0 && req.OuterSize.Rows > 0 {
		if ch := int(req.OuterSize.YPixel) / int(req.OuterSize.Rows); ch > 0 {
			cellH = ch
		}
	}
	if cellW <= 0 {
		cellW = 10
	}
	if cellH <= 0 {
		cellH = 20
	}

	// Detach any single-pane or old split session no longer in the layout.
	if prev := c.currentSession(); prev != nil {
		if _, keep := newMap[prev.id]; !keep {
			prev.Detach(c)
		}
		c.clearSession(prev)
	}
	for _, prev := range c.splitSessionList() {
		if _, keep := newMap[prev.id]; !keep {
			prev.Detach(c)
		}
	}

	// Attach & resize every pane's session in composited mode.
	infos := make(map[string]protocol.SessionInfo, len(entries))
	paneSessionIDs := make([]string, 0, len(entries))
	paneSessionNames := make(map[string]string, len(entries))
	var newFocusedSess *Session
	var focusedInfo protocol.SessionInfo
	for _, e := range entries {
		rows := max(1, e.spec.ContentRows)
		cols := max(1, e.spec.ContentCols)
		paneSz := protocol.WinSize{
			Rows:   uint16(rows),
			Cols:   uint16(cols),
			XPixel: uint16(min(cols*cellW, 65535)),
			YPixel: uint16(min(rows*cellH, 65535)),
		}
		info, err := e.sess.AttachComposited(c, paneSz)
		if err != nil {
			return protocol.LayoutResp{Error: err.Error()}
		}
		infos[e.sess.id] = info
		paneSessionIDs = append(paneSessionIDs, e.sess.id)
		paneSessionNames[e.sess.id] = info.Name
		if e.spec.Focused {
			newFocusedSess = e.sess
			focusedInfo = info
		}
	}
	if newFocusedSess == nil && len(entries) > 0 {
		newFocusedSess = entries[0].sess
		focusedInfo = infos[newFocusedSess.id]
	}
	c.setSplitState(newMap, paneSessionIDs, paneSessionNames, focusedInfo.ID, focusedInfo.Name, focusedInfo.Title)
	cliSnap := c.infoSnapshot()
	for id, info := range infos {
		info.Client = cliSnap
		infos[id] = info
	}

	// Start or update compositor and render immediately.
	c.compMu.Lock()
	sc := c.comp
	if sc == nil {
		sc = newSplitCompositor(d, c)
		c.comp = sc
	}

	var prevFocusedSess *Session
	if sc.focusedSessionID != "" && newFocusedSess != nil && sc.focusedSessionID != newFocusedSess.id {
		for _, old := range sc.panes {
			if old.sess != nil && old.sess.id == sc.focusedSessionID {
				prevFocusedSess = old.sess
				break
			}
		}
	}

	geometryChanged := req.ForceRedraw || !sc.enteredAlt ||
		sc.outerSize.Rows != req.OuterSize.Rows || sc.outerSize.Cols != req.OuterSize.Cols ||
		len(sc.panes) != len(entries)
	if !geometryChanged {
		for i := range entries {
			if sc.panes[i].spec.PaneID != entries[i].spec.PaneID ||
				sc.panes[i].spec.SessionID != entries[i].spec.SessionID ||
				sc.panes[i].spec.Row != entries[i].spec.Row ||
				sc.panes[i].spec.Col != entries[i].spec.Col ||
				sc.panes[i].spec.Rows != entries[i].spec.Rows ||
				sc.panes[i].spec.Cols != entries[i].spec.Cols {
				geometryChanged = true
				break
			}
		}
	}

	sc.paused = false
	sc.outerSize = req.OuterSize
	sc.panes = entries
	sc.dividers = append([]protocol.DividerSpec(nil), req.Dividers...)
	if req.Selection != nil {
		selCopy := *req.Selection
		sc.selection = &selCopy
	} else {
		sc.selection = nil
	}
	if newFocusedSess != nil {
		if sc.focusedSessionID != newFocusedSess.id {
			sc.focusedSessionID = newFocusedSess.id
			sc.focusedBellCount = 0
		}
	}
	sc.renderLocked(geometryChanged)
	c.compMu.Unlock()

	// Deliver focus-out / focus-in events outside compMu so lock ordering stays acyclic.
	if prevFocusedSess != nil && newFocusedSess != nil && prevFocusedSess != newFocusedSess {
		prevFocusedSess.SendFocusEvent(false)
		newFocusedSess.SendFocusEvent(true)
	}

	return protocol.LayoutResp{Sessions: infos}
}

func (sc *splitCompositor) renderLocked(fullRedraw bool) {
	if len(sc.panes) == 0 {
		return
	}

	var buf bytes.Buffer
	buf.Grow(8192)

	buf.WriteString("\x1b[?2026h") // begin synchronized frame
	buf.WriteString("\x1b[?25l")   // hide cursor while updating

	if fullRedraw || !sc.enteredAlt {
		if !sc.enteredAlt {
			buf.WriteString("\x1b[?1049h") // enter alt screen for split compositor
			sc.enteredAlt = true
		}
		buf.WriteString(
			"\x1b[?1l\x1b>" +
				"\x1b[?6l\x1b[4l\x1b[20l\x1b[?7h" +
				"\x1b[r\x1b(B\x1b)B\x0f" +
				"\x1b]8;;\x1b\\" +
				"\x1b[0m\x1b[2J\x1b[H",
		)
		clear(sc.lastRows)
		sc.lastDividersSig = ""
		sc.lastModes = compModeState{}
		sc.lastKittyPlaceSig = ""
	}

	// Render dividers with clean box-drawing intersections when changed or on full redraw.
	divSig := dividersSignature(sc.dividers)
	if fullRedraw || divSig != sc.lastDividersSig {
		writeDividers(&buf, sc.dividers)
		sc.lastDividersSig = divSig
	}

	outerCaps := sc.daemon.snapshotOuterProfile().caps
	allowKitty := outerCaps.Kitty || sc.client.outerHasKitty()

	type placedKitty struct {
		paneSlot int
		outerID  uint32
		outerPID uint32
		outerRow int
		outerCol int
		g        vt.PaneKittyGraphic
	}
	var allKitty []placedKitty
	var allSixel []struct {
		outerRow int
		outerCol int
		g        vt.PaneSixelGraphic
	}
	var allITerm2 []struct {
		outerRow int
		outerCol int
		g        vt.PaneITerm2Graphic
	}

	var focusedSpec protocol.PaneSpec
	var focusedSnap vt.PaneSnapshot
	hasFocused := false

	runtimeStates := make([]protocol.PaneRuntimeState, 0, len(sc.panes))

	for idx, entry := range sc.panes {
		p := entry.spec
		var sel *vt.PaneSelection
		if sc.selection != nil && sc.selection.PaneID == p.PaneID {
			sel = &vt.PaneSelection{
				StartRow: sc.selection.StartRow,
				StartCol: sc.selection.StartCol,
				EndRow:   sc.selection.EndRow,
				EndCol:   sc.selection.EndCol,
			}
		}

		snap, info := entry.sess.RenderPane(p.ContentRows, p.ContentCols, p.ScrollOffset, sel, p.Focused)

		runtimeStates = append(runtimeStates, protocol.PaneRuntimeState{
			PaneID:         p.PaneID,
			SessionID:      p.SessionID,
			MouseMode:      snap.MouseMode,
			MouseEncoding:  snap.MouseEncoding,
			InAltScreen:    snap.InAltScreen,
			BracketedPaste: snap.BracketedPaste,
			ScrollOffset:   snap.ActualOffset,
			TotalLines:     snap.TotalLines,
		})

		if p.Focused {
			focusedSpec = p
			focusedSnap = snap
			hasFocused = true
		}

		// Render pane header bar (if header row is distinct from content).
		if p.ContentRow > p.Row {
			hdr := renderPaneHeader(info, p.Focused, snap.ActualOffset, p.Cols, sc.homeDir)
			key := compRowKey{row: p.Row, col: p.Col}
			if fullRedraw || sc.lastRows[key] != hdr {
				fmt.Fprintf(&buf, "\x1b[%d;%dH", p.Row+1, p.Col+1)
				buf.WriteString(hdr)
				sc.lastRows[key] = hdr
			}
		}

		// Render pane content rows with row-level diffing.
		paneDirty := fullRedraw
		for r := 0; r < len(snap.Lines) && r < p.ContentRows; r++ {
			outerRow := p.ContentRow + r
			key := compRowKey{row: outerRow, col: p.Col}
			line := snap.Lines[r]
			if fullRedraw || sc.lastRows[key] != line {
				fmt.Fprintf(&buf, "\x1b[%d;%dH", outerRow+1, p.Col+1)
				buf.WriteString(line)
				sc.lastRows[key] = line
				paneDirty = true
			}
		}

		// Collect visible inline graphics inside this pane.
		if allowKitty && len(snap.VisibleKitty) > 0 {
			for gi, g := range snap.VisibleKitty {
				outerID := uint32(idx+1)*1_000_000 + (g.Image.ID % 900_000)
				if outerID == 0 {
					outerID = uint32(idx+1)*1_000_000 + 1
				}
				outerPID := uint32(gi + 1)
				allKitty = append(allKitty, placedKitty{
					paneSlot: idx,
					outerID:  outerID,
					outerPID: outerPID,
					outerRow: p.ContentRow + g.VisRow,
					outerCol: p.Col + g.VisCol,
					g:        g,
				})
			}
		}
		if outerCaps.Sixel && paneDirty && len(snap.VisibleSixel) > 0 {
			for _, g := range snap.VisibleSixel {
				allSixel = append(allSixel, struct {
					outerRow int
					outerCol int
					g        vt.PaneSixelGraphic
				}{
					outerRow: p.ContentRow + g.VisRow,
					outerCol: p.Col + g.VisCol,
					g:        g,
				})
			}
		}
		if outerCaps.ITerm2 && paneDirty && len(snap.VisibleITerm2) > 0 {
			for _, g := range snap.VisibleITerm2 {
				allITerm2 = append(allITerm2, struct {
					outerRow int
					outerCol int
					g        vt.PaneITerm2Graphic
				}{
					outerRow: p.ContentRow + g.VisRow,
					outerCol: p.Col + g.VisCol,
					g:        g,
				})
			}
		}
	}

	// Emit Kitty graphics (transmitting each image at most once, refreshing placements only on change).
	if allowKitty {
		var sigBuf strings.Builder
		for _, k := range allKitty {
			fmt.Fprintf(&sigBuf, "%d:%d:%d:%d:%d:%d:%d;", k.outerID, k.g.Image.Seq, k.outerRow, k.outerCol, k.g.ClipRows, k.g.ClipCols, k.g.Placement.Seq)
		}
		sig := sigBuf.String()
		if fullRedraw || sig != sc.lastKittyPlaceSig {
			if sc.hadKittyPlaced || len(allKitty) > 0 {
				buf.WriteString("\x1b_Ga=d,d=a,q=2\x1b\\")
			}
			for _, k := range allKitty {
				if prevSeq, ok := sc.transmittedKitty[k.outerID]; !ok || prevSeq != k.g.Image.Seq {
					vt.WritePaneKittyTransmit(&buf, k.g.Image, k.outerID)
					sc.transmittedKitty[k.outerID] = k.g.Image.Seq
				}
			}
			for _, k := range allKitty {
				fmt.Fprintf(&buf, "\x1b[%d;%dH", k.outerRow+1, k.outerCol+1)
				vt.WritePaneKittyPlacement(&buf, k.g, k.outerID, k.outerPID)
			}
			sc.lastKittyPlaceSig = sig
			sc.hadKittyPlaced = len(allKitty) > 0
			if len(allKitty) > 0 {
				sc.client.setOuterHasKitty(true)
			}
		}
	}

	// Emit Sixel / iTerm2 placements when dirty.
	if len(allSixel) > 0 {
		buf.WriteString("\x1b[?8452h")
		for _, s := range allSixel {
			fmt.Fprintf(&buf, "\x1b[%d;%dH", s.outerRow+1, s.outerCol+1)
			vt.WritePaneSixelPlacement(&buf, s.g.Placement)
		}
		buf.WriteString("\x1b[?8452l")
	}
	for _, it := range allITerm2 {
		fmt.Fprintf(&buf, "\x1b[%d;%dH", it.outerRow+1, it.outerCol+1)
		vt.WritePaneITerm2Placement(&buf, it.g.Placement)
	}

	// Sync outer terminal modes to the focused pane.
	if hasFocused {
		sc.writeModeDeltaLocked(&buf, focusedSnap)

		// Ring bell if focused pane rang BEL since last frame.
		if sc.focusedBellCount > 0 && focusedSnap.BellCount > sc.focusedBellCount {
			buf.WriteByte(0x07)
		}
		sc.focusedBellCount = focusedSnap.BellCount

		// Position hardware cursor at focused pane's exact cell.
		if focusedSnap.CursorVisible && focusedSpec.ScrollOffset == 0 {
			curRow := focusedSpec.ContentRow + focusedSnap.CursorRow
			curCol := focusedSpec.Col + focusedSnap.CursorCol
			fmt.Fprintf(&buf, "\x1b[%d;%dH\x1b[?25h", curRow+1, curCol+1)
		}
	}

	buf.WriteString("\x1b[?2026l") // end synchronized frame

	sc.client.enqueueFrame(protocol.MsgStdout, buf.Bytes())

	// Push PaneStatesEvent whenever any pane's runtime state changed.
	if !paneStatesEqual(sc.lastPaneStates, runtimeStates) {
		sc.lastPaneStates = runtimeStates
		sc.client.enqueueJSON(protocol.MsgPaneStates, protocol.PaneStatesEvent{Panes: runtimeStates})
	}
}

func (sc *splitCompositor) writeModeDeltaLocked(buf *bytes.Buffer, snap vt.PaneSnapshot) {
	m := &sc.lastModes
	first := !m.initialized

	// Always keep SGR mouse click + drag tracking enabled on outer terminal while split;
	// add any-event motion (?1003h) only when the focused pane specifically wants it.
	wantAnyMotion := snap.MouseMode == 1003
	if first {
		buf.WriteString("\x1b[?1000h\x1b[?1002h\x1b[?1006h")
		if wantAnyMotion {
			buf.WriteString("\x1b[?1003h")
		} else {
			buf.WriteString("\x1b[?1003l")
		}
		m.anyMotionMouse = wantAnyMotion
	} else if wantAnyMotion != m.anyMotionMouse {
		if wantAnyMotion {
			buf.WriteString("\x1b[?1003h")
		} else {
			buf.WriteString("\x1b[?1003l")
		}
		m.anyMotionMouse = wantAnyMotion
	}

	if first || !uint32SlicesEqual(m.kittyStack, snap.KittyStack) {
		buf.WriteString("\x1b[<32u")
		vt.WriteKittyStack(buf, snap.KittyStack)
		m.kittyStack = append([]uint32(nil), snap.KittyStack...)
	}

	if first || m.modifyOtherKeys != snap.ModifyOtherKeys {
		fmt.Fprintf(buf, "\x1b[>4;%dm", snap.ModifyOtherKeys)
		m.modifyOtherKeys = snap.ModifyOtherKeys
	}

	if first || m.appCursorKeys != snap.AppCursorKeys {
		if snap.AppCursorKeys {
			buf.WriteString("\x1b[?1h")
		} else {
			buf.WriteString("\x1b[?1l")
		}
		m.appCursorKeys = snap.AppCursorKeys
	}

	if first || m.appKeypad != snap.AppKeypad {
		if snap.AppKeypad {
			buf.WriteString("\x1b=")
		} else {
			buf.WriteString("\x1b>")
		}
		m.appKeypad = snap.AppKeypad
	}

	if first || m.bracketedPaste != snap.BracketedPaste {
		if snap.BracketedPaste {
			buf.WriteString("\x1b[?2004h")
		} else {
			buf.WriteString("\x1b[?2004l")
		}
		m.bracketedPaste = snap.BracketedPaste
	}

	if first || m.cursorStyle != snap.CursorStyle {
		fmt.Fprintf(buf, "\x1b[%d q", snap.CursorStyle)
		m.cursorStyle = snap.CursorStyle
	}

	if first || m.cursorBlink != snap.CursorBlink {
		if snap.CursorBlink {
			buf.WriteString("\x1b[?12h")
		} else {
			buf.WriteString("\x1b[?12l")
		}
		m.cursorBlink = snap.CursorBlink
	}

	m.initialized = true
}

func dividersSignature(divs []protocol.DividerSpec) string {
	var b strings.Builder
	for _, d := range divs {
		fmt.Fprintf(&b, "%v:%d:%d:%d;", d.Vertical, d.Row, d.Col, d.Length)
	}
	return b.String()
}

// writeDividers renders 1-cell box-drawing dividers with proper T/cross junctions.
func writeDividers(buf *bytes.Buffer, divs []protocol.DividerSpec) {
	if len(divs) == 0 {
		return
	}
	type cell struct{ r, c int }
	// Bitmask: 1=up, 2=down, 4=left, 8=right
	mask := make(map[cell]uint8)
	for _, d := range divs {
		if d.Vertical {
			for i := 0; i < d.Length; i++ {
				mask[cell{d.Row + i, d.Col}] |= 1 | 2
			}
		} else {
			for i := 0; i < d.Length; i++ {
				mask[cell{d.Row, d.Col + i}] |= 4 | 8
			}
		}
	}

	// Detect T-junctions where a vertical divider touches a horizontal divider at its endpoint.
	for _, d := range divs {
		if d.Vertical {
			if _, ok := mask[cell{d.Row - 1, d.Col}]; ok {
				mask[cell{d.Row - 1, d.Col}] |= 2
			}
			if _, ok := mask[cell{d.Row + d.Length, d.Col}]; ok {
				mask[cell{d.Row + d.Length, d.Col}] |= 1
			}
		} else {
			if _, ok := mask[cell{d.Row, d.Col - 1}]; ok {
				mask[cell{d.Row, d.Col - 1}] |= 8
			}
			if _, ok := mask[cell{d.Row, d.Col + d.Length}]; ok {
				mask[cell{d.Row, d.Col + d.Length}] |= 4
			}
		}
	}

	buf.WriteString("\x1b[0;38;5;240m")
	for _, d := range divs {
		if d.Vertical {
			for i := 0; i < d.Length; i++ {
				pos := cell{d.Row + i, d.Col}
				fmt.Fprintf(buf, "\x1b[%d;%dH%c", pos.r+1, pos.c+1, boxGlyph(mask[pos]))
			}
		} else {
			fmt.Fprintf(buf, "\x1b[%d;%dH", d.Row+1, d.Col+1)
			for i := 0; i < d.Length; i++ {
				pos := cell{d.Row, d.Col + i}
				buf.WriteRune(boxGlyph(mask[pos]))
			}
		}
	}
	buf.WriteString("\x1b[0m")
}

func boxGlyph(m uint8) rune {
	hasV := (m & (1 | 2)) != 0
	hasH := (m & (4 | 8)) != 0
	if hasV && hasH {
		up := m&1 != 0
		down := m&2 != 0
		left := m&4 != 0
		right := m&8 != 0
		switch {
		case up && down && left && right:
			return '┼'
		case !up && down && left && right:
			return '┬'
		case up && !down && left && right:
			return '┴'
		case up && down && !left && right:
			return '├'
		case up && down && left && !right:
			return '┤'
		default:
			return '┼'
		}
	}
	if hasV {
		return '│'
	}
	return '─'
}

func renderPaneHeader(info protocol.SessionInfo, focused bool, scrollOffset, width int, homeDir string) string {
	if width <= 0 {
		return ""
	}
	var buf bytes.Buffer
	bg := "\x1b[0;48;5;234m"
	if focused {
		bg = "\x1b[0;48;5;237m"
	}
	buf.WriteString(bg)

	used := 0
	writePart := func(ansiPrefix, text string) {
		if used >= width || text == "" {
			return
		}
		avail := width - used
		trunc := truncateDisplay(text, avail)
		if trunc == "" {
			return
		}
		if ansiPrefix != "" {
			buf.WriteString(ansiPrefix)
		}
		buf.WriteString(trunc)
		if ansiPrefix != "" {
			buf.WriteString(bg)
		}
		used += runewidth.StringWidth(trunc)
	}

	if focused {
		writePart("\x1b[1;36m", " ▸ ")
		writePart("\x1b[1;32m", "● ")
		writePart("\x1b[1;97m", info.Name)
	} else {
		writePart("\x1b[2m", "   ")
		if info.State == protocol.SessionStateNeedsInput || info.HasBell {
			writePart("\x1b[1;31m", "◆ ")
		} else if info.State == protocol.SessionStateWorking {
			writePart("\x1b[1;36m", "◐ ")
		} else if info.UnreadOutput {
			writePart("\x1b[36m", "● ")
		} else if info.State == protocol.SessionStateIdle {
			writePart("\x1b[32m", "○ ")
		} else {
			writePart("\x1b[2m", "○ ")
		}
		writePart("\x1b[37m", info.Name)
	}

	if info.FgCommand != "" && width-used > 6 {
		writePart("\x1b[2m", " ["+info.FgCommand+"]")
	}

	// Reserve space for scroll / state / bell badges on the right.
	rightText := ""
	rightAnsi := ""
	if scrollOffset > 0 {
		rightText = fmt.Sprintf(" ↑%d ", scrollOffset)
		rightAnsi = "\x1b[1;33m"
	} else {
		switch info.State {
		case protocol.SessionStateNeedsInput:
			rightText = " ! input "
			if info.StateMessage != "" && width-used > 24 {
				maxMsg := min(24, (width-used)/2)
				rightText = " ! input: " + truncateDisplay(info.StateMessage, maxMsg) + " "
			}
			rightAnsi = "\x1b[1;31m"
		case protocol.SessionStateWorking:
			rightText = " ◐ working "
			rightAnsi = "\x1b[36m"
		case protocol.SessionStateIdle:
			if !focused && info.HasBell {
				rightText = " ! "
				rightAnsi = "\x1b[1;31m"
			} else {
				rightText = " ○ idle "
				rightAnsi = "\x1b[32m"
			}
		default:
			if !focused && info.HasBell {
				rightText = " ! "
				rightAnsi = "\x1b[1;31m"
			}
		}
	}
	rightW := runewidth.StringWidth(rightText)

	if info.Cwd != "" && width-used-rightW > 8 {
		cwd := shortenPanePath(info.Cwd, homeDir)
		avail := width - used - rightW - 1
		if avail > 3 {
			writePart("\x1b[2m", " "+truncateDisplay(cwd, avail))
		}
	}

	pad := width - used - rightW
	if pad > 0 {
		buf.WriteString(strings.Repeat(" ", pad))
		used += pad
	}
	if rightText != "" && width-used >= rightW {
		buf.WriteString(rightAnsi)
		buf.WriteString(rightText)
		used += rightW
	}
	if used < width {
		buf.WriteString(strings.Repeat(" ", width-used))
	}
	buf.WriteString("\x1b[0m")
	return buf.String()
}

func shortenPanePath(p, home string) string {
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

func truncateDisplay(s string, maxW int) string {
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

func uint32SlicesEqual(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func paneStatesEqual(a, b []protocol.PaneRuntimeState) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
