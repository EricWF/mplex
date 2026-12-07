package vt

import (
	"bytes"
	"strings"
)

// PaneSelection specifies an inclusive cell range within a pane's viewport
// (0-indexed row, col relative to the pane's content area).
type PaneSelection struct {
	StartRow int
	StartCol int
	EndRow   int
	EndCol   int
}

func normalizeSelection(sel PaneSelection) (r0, c0, r1, c1 int) {
	r0, c0, r1, c1 = sel.StartRow, sel.StartCol, sel.EndRow, sel.EndCol
	if r0 > r1 || (r0 == r1 && c0 > c1) {
		r0, c0, r1, c1 = r1, c1, r0, c0
	}
	return r0, c0, r1, c1
}

func inSelection(r, c, r0, c0, r1, c1 int) bool {
	if r < r0 || r > r1 {
		return false
	}
	if r0 == r1 {
		return c >= c0 && c <= c1
	}
	if r == r0 {
		return c >= c0
	}
	if r == r1 {
		return c <= c1
	}
	return true
}

// PaneKittyGraphic is a Kitty image placement visible inside a composited pane viewport.
type PaneKittyGraphic struct {
	Image     *KittyImage
	Placement KittyPlacement
	VisRow    int // 0-indexed row inside pane content
	VisCol    int // 0-indexed col inside pane content
	ClipRows  int // clipped rows within pane content
	ClipCols  int // clipped cols within pane content
}

// PaneSixelGraphic is a Sixel placement visible inside a composited pane viewport.
type PaneSixelGraphic struct {
	Placement SixelPlacement
	VisRow    int
	VisCol    int
}

// PaneITerm2Graphic is an iTerm2 inline image placement visible inside a composited pane viewport.
type PaneITerm2Graphic struct {
	Placement ITerm2Placement
	VisRow    int
	VisCol    int
}

// PaneSnapshot holds a complete, self-contained render snapshot of a shadow VT
// for compositing inside a split pane.
type PaneSnapshot struct {
	Lines           []string // exactly maxRows ANSI-styled lines, each padded to maxCols
	TotalLines      int
	ActualOffset    int
	InAltScreen     bool
	CursorRow       int
	CursorCol       int
	CursorVisible   bool
	CursorStyle     int
	CursorBlink     bool
	AppCursorKeys   bool
	AppKeypad       bool
	BracketedPaste  bool
	FocusEvents     bool
	MouseMode       int
	MouseEncoding   int
	ModifyOtherKeys int
	KittyStack      []uint32
	Title           string
	Generation      uint64
	BellCount       uint64

	VisibleKitty  []PaneKittyGraphic
	VisibleSixel  []PaneSixelGraphic
	VisibleITerm2 []PaneITerm2Graphic
}

// RenderPane renders a pane viewport of exact dimensions maxRows x maxCols
// (preserving truecolor, undercurls, wide chars, and OSC 8 hyperlinks without
// leaking styles or hyperlinks past the pane boundary).
func (t *Terminal) RenderPane(maxRows, maxCols, scrollOffset int, sel *PaneSelection) PaneSnapshot {
	snap := PaneSnapshot{
		InAltScreen:     t.InAltScreen,
		CursorVisible:   t.CursorVisible,
		CursorStyle:     t.CursorStyle,
		CursorBlink:     t.CursorBlink,
		AppCursorKeys:   t.AppCursorKeys,
		AppKeypad:       t.AppKeypad,
		BracketedPaste:  t.BracketedPaste,
		FocusEvents:     t.FocusEvents,
		MouseMode:       t.MouseMode,
		MouseEncoding:   t.MouseEncoding,
		ModifyOtherKeys: t.ModifyOtherKeys,
		Title:           t.Title,
		Generation:      t.Generation,
		BellCount:       t.BellCount,
	}
	if maxRows <= 0 || maxCols <= 0 {
		return snap
	}

	var hasSel bool
	var sr0, sc0, sr1, sc1 int
	if sel != nil {
		hasSel = true
		sr0, sc0, sr1, sc1 = normalizeSelection(*sel)
	}

	active := t.Active()
	if len(active.KittyStack) > 0 {
		snap.KittyStack = append([]uint32(nil), active.KittyStack...)
	}

	var buf bytes.Buffer
	lines := make([]string, maxRows)

	if t.InAltScreen {
		s := t.Alt
		snap.TotalLines = s.Rows
		snap.ActualOffset = 0
		snap.CursorRow = clamp(s.CursorRow, 0, maxRows-1)
		snap.CursorCol = clamp(s.CursorCol, 0, maxCols-1)

		for r := 0; r < maxRows; r++ {
			if r < len(s.Lines) {
				lines[r] = t.renderPaneLine(&buf, s.Lines[r], maxCols, r, hasSel, sr0, sc0, sr1, sc1)
			} else {
				lines[r] = strings.Repeat(" ", maxCols)
			}
		}
		snap.Lines = lines
		t.collectPaneGraphics(&snap, s, 0, maxRows, maxCols)
		return snap
	}

	s := t.Main
	sbLen := len(s.Scrollback)
	totalLines := sbLen + s.Rows
	snap.TotalLines = totalLines

	maxOffset := sbLen
	if maxOffset < 0 {
		maxOffset = 0
	}
	if scrollOffset < 0 {
		scrollOffset = 0
	}
	if scrollOffset > maxOffset {
		scrollOffset = maxOffset
	}
	snap.ActualOffset = scrollOffset

	// Bottom of viewport aligns with the bottom of Main.Lines when scrollOffset == 0.
	endIdx := totalLines - snap.ActualOffset
	startIdx := endIdx - maxRows
	if startIdx < 0 {
		startIdx = 0
	}

	// Map cursor into viewport coordinates (only visible when not scrolled up).
	curGlobal := sbLen + s.CursorRow
	snap.CursorRow = clamp(curGlobal-startIdx, 0, maxRows-1)
	snap.CursorCol = clamp(s.CursorCol, 0, maxCols-1)
	if snap.ActualOffset > 0 {
		snap.CursorVisible = false
	}

	for r := 0; r < maxRows; r++ {
		idx := startIdx + r
		if idx < sbLen {
			lines[r] = t.renderPaneLine(&buf, s.Scrollback[idx], maxCols, r, hasSel, sr0, sc0, sr1, sc1)
		} else if screenRow := idx - sbLen; screenRow >= 0 && screenRow < len(s.Lines) {
			lines[r] = t.renderPaneLine(&buf, s.Lines[screenRow], maxCols, r, hasSel, sr0, sc0, sr1, sc1)
		} else {
			lines[r] = strings.Repeat(" ", maxCols)
		}
	}
	snap.Lines = lines

	startAbs := s.BaseLine + int64(startIdx)
	t.collectPaneGraphics(&snap, s, startAbs, maxRows, maxCols)
	return snap
}

func (t *Terminal) renderPaneLine(buf *bytes.Buffer, line Line, maxCols, row int, hasSel bool, sr0, sc0, sr1, sc1 int) string {
	buf.Reset()
	curStyle := Style{}
	col := 0

	for c := 0; c < len(line.Cells) && col < maxCols; c++ {
		cell := line.Cells[c]
		if cell.Width == 0 {
			continue
		}
		w := int(cell.Width)
		if w < 1 {
			w = 1
		}
		if col+w > maxCols {
			// Wide glyph wouldn't fit in final pane column; pad with space instead of overflowing divider.
			padStyle := Style{}
			if hasSel && inSelection(row, col, sr0, sc0, sr1, sc1) {
				padStyle.Attrs |= AttrReverse
			}
			if padStyle != curStyle {
				WriteStyleTransition(buf, curStyle, padStyle, &t.Links)
				curStyle = padStyle
			}
			buf.WriteByte(' ')
			col++
			break
		}

		st := cell.Style
		if hasSel && inSelection(row, col, sr0, sc0, sr1, sc1) {
			st.Attrs ^= AttrReverse
		}
		if st != curStyle {
			WriteStyleTransition(buf, curStyle, st, &t.Links)
			curStyle = st
		}

		ch := cell.Rune
		extra := cell.Extra
		if ch == 0 || ch == kittyPlaceholderRune {
			ch = ' '
			extra = ""
		}
		buf.WriteRune(ch)
		if extra != "" {
			buf.WriteString(extra)
		}
		col += w
	}

	// Pad remaining columns to exact pane width so stale cells never linger.
	for col < maxCols {
		padStyle := Style{}
		if hasSel && inSelection(row, col, sr0, sc0, sr1, sc1) {
			padStyle.Attrs |= AttrReverse
		}
		if padStyle != curStyle {
			WriteStyleTransition(buf, curStyle, padStyle, &t.Links)
			curStyle = padStyle
		}
		buf.WriteByte(' ')
		col++
	}

	// Always close any open OSC 8 hyperlink & SGR at the pane's right edge!
	if !curStyle.IsDefault() {
		WriteStyleTransition(buf, curStyle, Style{}, &t.Links)
	}
	return buf.String()
}

func (t *Terminal) collectPaneGraphics(snap *PaneSnapshot, s *Screen, startAbs int64, maxRows, maxCols int) {
	if s.Graphics.empty() {
		return
	}
	endAbs := startAbs + int64(maxRows)

	for _, p := range s.Graphics.Kitty {
		if p.Virtual || p.ParentID > 0 {
			continue
		}
		img, ok := s.Graphics.KittyImages[p.ImageID]
		if !ok || len(img.Data) == 0 {
			continue
		}
		if p.AbsRow < startAbs || p.AbsRow >= endAbs {
			continue
		}
		visRow := int(p.AbsRow - startAbs)
		visCol := p.Col
		if visRow < 0 || visRow >= maxRows || visCol < 0 || visCol >= maxCols {
			continue
		}
		clipRows := p.Rows
		if clipRows <= 0 {
			clipRows = p.OrigRows
		}
		if clipRows > 0 && visRow+clipRows > maxRows {
			clipRows = maxRows - visRow
		}
		clipCols := p.Cols
		if clipCols <= 0 {
			clipCols = p.OrigCols
		}
		if clipCols > 0 && visCol+clipCols > maxCols {
			clipCols = maxCols - visCol
		}
		snap.VisibleKitty = append(snap.VisibleKitty, PaneKittyGraphic{
			Image:     img,
			Placement: p,
			VisRow:    visRow,
			VisCol:    visCol,
			ClipRows:  clipRows,
			ClipCols:  clipCols,
		})
	}

	for _, p := range s.Graphics.Sixel {
		if p.AbsRow < startAbs || p.AbsRow >= endAbs {
			continue
		}
		visRow := int(p.AbsRow - startAbs)
		if visRow < 0 || visRow >= maxRows || p.Col < 0 || p.Col >= maxCols {
			continue
		}
		if p.Rows > 0 && visRow+p.Rows > maxRows {
			continue
		}
		if p.Cols > 0 && p.Col+p.Cols > maxCols {
			continue
		}
		snap.VisibleSixel = append(snap.VisibleSixel, PaneSixelGraphic{
			Placement: p,
			VisRow:    visRow,
			VisCol:    p.Col,
		})
	}

	for _, p := range s.Graphics.ITerm2 {
		if p.AbsRow < startAbs || p.AbsRow >= endAbs {
			continue
		}
		visRow := int(p.AbsRow - startAbs)
		if visRow < 0 || visRow >= maxRows || p.Col < 0 || p.Col >= maxCols {
			continue
		}
		if p.Rows > 0 && visRow+p.Rows > maxRows {
			continue
		}
		if p.Cols > 0 && p.Col+p.Cols > maxCols {
			continue
		}
		snap.VisibleITerm2 = append(snap.VisibleITerm2, PaneITerm2Graphic{
			Placement: p,
			VisRow:    visRow,
			VisCol:    p.Col,
		})
	}
}

// ExtractPaneSelection extracts plain UTF-8 text from the specified pane viewport
// selection, trimming trailing spaces on non-wrapped rows and joining soft-wrapped lines.
func (t *Terminal) ExtractPaneSelection(maxRows, maxCols, scrollOffset int, sel PaneSelection) string {
	if maxRows <= 0 || maxCols <= 0 {
		return ""
	}
	sr0, sc0, sr1, sc1 := normalizeSelection(sel)
	sr0 = clamp(sr0, 0, maxRows-1)
	sr1 = clamp(sr1, 0, maxRows-1)
	sc0 = clamp(sc0, 0, maxCols-1)
	sc1 = clamp(sc1, 0, maxCols-1)

	getLine := func(r int) (Line, bool) {
		if t.InAltScreen {
			if r >= 0 && r < len(t.Alt.Lines) {
				return t.Alt.Lines[r], true
			}
			return Line{}, false
		}
		s := t.Main
		sbLen := len(s.Scrollback)
		totalLines := sbLen + s.Rows
		off := clamp(scrollOffset, 0, sbLen)
		endIdx := totalLines - off
		startIdx := endIdx - maxRows
		if startIdx < 0 {
			startIdx = 0
		}
		idx := startIdx + r
		if idx < sbLen {
			return s.Scrollback[idx], true
		}
		if screenRow := idx - sbLen; screenRow >= 0 && screenRow < len(s.Lines) {
			return s.Lines[screenRow], true
		}
		return Line{}, false
	}

	var out strings.Builder
	for r := sr0; r <= sr1; r++ {
		line, ok := getLine(r)
		if !ok {
			if r < sr1 {
				out.WriteByte('\n')
			}
			continue
		}
		colStart := 0
		if r == sr0 {
			colStart = sc0
		}
		colEnd := maxCols - 1
		if r == sr1 {
			colEnd = sc1
		}

		var rowBuf strings.Builder
		col := 0
		for _, cell := range line.Cells {
			if cell.Width == 0 {
				continue
			}
			w := int(cell.Width)
			if w < 1 {
				w = 1
			}
			if col > colEnd {
				break
			}
			if col >= colStart {
				ch := cell.Rune
				if ch == 0 || ch == kittyPlaceholderRune {
					ch = ' '
				}
				rowBuf.WriteRune(ch)
				if cell.Extra != "" && ch != ' ' {
					rowBuf.WriteString(cell.Extra)
				}
			}
			col += w
		}

		s := rowBuf.String()
		if !line.Wrapped || r == sr1 {
			s = strings.TrimRight(s, " ")
		}
		out.WriteString(s)
		if r < sr1 && !line.Wrapped {
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// WriteKittyStack emits Kitty keyboard protocol push sequences for stack.
func WriteKittyStack(buf *bytes.Buffer, stack []uint32) {
	writeKittyStack(buf, stack)
}

// WritePaneKittyTransmit transmits img under a caller-chosen outerImageID.
func WritePaneKittyTransmit(buf *bytes.Buffer, img *KittyImage, outerImageID uint32) {
	if img == nil || len(img.Data) == 0 {
		return
	}
	cp := *img
	cp.ID = outerImageID
	writeKittyImageTransmit(buf, &cp)
}

// WritePaneKittyPlacement emits a Kitty placement using outerImageID and clipped dimensions.
func WritePaneKittyPlacement(buf *bytes.Buffer, g PaneKittyGraphic, outerImageID, outerPlacementID uint32) {
	cp := g.Placement
	cp.ImageID = outerImageID
	cp.PlacementID = outerPlacementID
	if g.ClipCols > 0 {
		cp.OrigCols = g.ClipCols
	}
	if g.ClipRows > 0 {
		cp.OrigRows = g.ClipRows
	}
	writeKittyPlacement(buf, cp)
}

// WritePaneSixelPlacement emits a Sixel placement inside a composited pane.
func WritePaneSixelPlacement(buf *bytes.Buffer, p SixelPlacement) {
	writeSixelPlacement(buf, p)
}

// WritePaneITerm2Placement emits an iTerm2 inline image placement inside a composited pane.
func WritePaneITerm2Placement(buf *bytes.Buffer, p ITerm2Placement) {
	writeITerm2Placement(buf, p)
}
