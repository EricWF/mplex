package vt

import (
	"bytes"
	"fmt"
	"sort"
)

// ReplayOptions configures how BuildReplayWithOptions reconstructs the outer terminal.
type ReplayOptions struct {
	MaxScrollbackLines int
	ClearOuterKitty    bool // emit Kitty graphics delete-all even if target session has no Kitty images
}

// ResetOuterModes returns an escape sequence that safely resets interactive terminal
// modes (mouse tracking, bracketed paste, focus events, Kitty keyboard protocol,
// modifyOtherKeys, application cursor/keypad, SGR, hyperlinks, cursor style/visibility)
// WITHOUT wiping the screen or scrollback. Used when detaching cleanly or opening the switcher.
func ResetOuterModes(exitAltScreen bool) []byte {
	var buf bytes.Buffer
	if exitAltScreen {
		// 1047l cleanly exits alternate screen if active without running DECRC on main screen.
		buf.WriteString("\x1b[?1047l")
	}
	buf.WriteString("\x1b[?2026l")                         // end synchronized output if stuck
	buf.WriteString("\x1b[?1000l\x1b[?1002l\x1b[?1003l")   // disable mouse tracking
	buf.WriteString("\x1b[?1004l")                         // disable focus events
	buf.WriteString("\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l") // disable mouse encodings
	buf.WriteString("\x1b[?2004l")                         // disable bracketed paste
	buf.WriteString("\x1b[?2031l")                         // disable color scheme notifications (e.g. fish 4)
	buf.WriteString("\x1b[?1l\x1b>")                       // normal cursor & keypad
	buf.WriteString("\x1b[?6l\x1b[4l\x1b[20l")             // reset DECOM, IRM, LNM
	buf.WriteString("\x1b[?7h")                            // enable DECAWM
	buf.WriteString("\x1b[r")                              // reset scroll margins
	buf.WriteString("\x1b(B\x1b)B\x0f")                    // reset charsets to ASCII G0
	buf.WriteString("\x1b[<32u")                           // clear Kitty keyboard stack
	buf.WriteString("\x1b[>4;0m")                          // reset modifyOtherKeys
	buf.WriteString("\x1b]8;;\x1b\\")                      // close any open OSC 8 hyperlink
	buf.WriteString("\x1b[0m")                             // reset SGR
	buf.WriteString("\x1b[0 q")                            // reset cursor shape
	buf.WriteString("\x1b[?25h")                           // ensure cursor is visible
	return buf.Bytes()
}

// BuildReplay produces an atomic, synchronized-output escape sequence that restores
// the outer terminal to match this shadow Terminal's exact state:
//   - Outer native scrollback populated with up to maxScrollbackLines of main scrollback
//   - Main screen grid + soft-wrap attributes + saved cursor + cursor position
//   - Alternate screen grid (if active) + cursor + saved cursor
//   - Kitty graphics, Sixel, and iTerm2 inline images anchored to main/scrollback/alt screens
//   - Active SGR style, OSC 8 hyperlink, scroll regions, charsets, titles, CWD
//   - Mouse tracking, bracketed paste, focus events, Kitty keyboard stack, modifyOtherKeys, cursor shape/visibility
func (t *Terminal) BuildReplay(maxScrollbackLines int) []byte {
	return t.BuildReplayWithOptions(ReplayOptions{
		MaxScrollbackLines: maxScrollbackLines,
		ClearOuterKitty:    t.HasKittyGraphics(),
	})
}

// BuildReplayWithOptions builds a synchronized-output replay with explicit options.
func (t *Terminal) BuildReplayWithOptions(opts ReplayOptions) []byte {
	var buf bytes.Buffer
	buf.Grow(16 * 1024)

	// Begin synchronized output so modern terminals render the entire switch in one frame.
	buf.WriteString("\x1b[?2026h")

	// Step 1: Clean baseline on main screen buffer.
	buf.WriteString("\x1b[?1049l")                         // leave alt screen if active
	buf.WriteString("\x1b[?25l")                           // hide cursor during repaint
	buf.WriteString("\x1b[?1000l\x1b[?1002l\x1b[?1003l")   // mouse off
	buf.WriteString("\x1b[?1004l")                         // focus off
	buf.WriteString("\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l")
	buf.WriteString("\x1b[?2004l")                         // bracketed paste off
	buf.WriteString("\x1b[?1l\x1b>")                       // normal cursor & keypad
	buf.WriteString("\x1b[?6l\x1b[4l\x1b[20l")             // reset DECOM, IRM, LNM
	if t.SixelDisplayMode || t.SixelCursorRight || len(t.Main.Graphics.Sixel) > 0 || len(t.Alt.Graphics.Sixel) > 0 {
		buf.WriteString("\x1b[?80l\x1b[?8452l") // reset Sixel modes
	}
	buf.WriteString("\x1b[?7h")                            // enable DECAWM for soft-wrap replay
	buf.WriteString("\x1b[<32u")                           // clear Kitty keyboard stack
	buf.WriteString("\x1b[>4;0m")                          // clear modifyOtherKeys
	buf.WriteString("\x1b[r")                              // reset scroll margins
	buf.WriteString("\x1b(B\x1b)B\x0f")                    // reset charsets to ASCII G0
	buf.WriteString("\x1b]8;;\x1b\\")                      // close OSC 8 hyperlink
	buf.WriteString("\x1b[0m")                             // reset SGR
	buf.WriteString("\x1b[0 q")                            // default cursor shape
	buf.WriteString("\x1b[3J\x1b[2J\x1b[H")                // clear outer scrollback + screen + home
	if opts.ClearOuterKitty || t.HasKittyGraphics() {
		buf.WriteString("\x1b_Ga=d,d=A,q=2\x1b\\") // clear outer Kitty placements + stored images
	}

	// Step 2: Replay main screen scrollback + visible main screen rows (+ inline graphics).
	sb := t.Main.Scrollback
	sbTrim := 0
	if opts.MaxScrollbackLines >= 0 && len(sb) > opts.MaxScrollbackLines {
		sbTrim = len(sb) - opts.MaxScrollbackLines
		sb = sb[sbTrim:]
	}
	sbStartAbs := t.Main.BaseLine + int64(sbTrim)
	totalLines := len(sb) + len(t.Main.Lines)

	replayBudget := int64(maxReplayImageBytes)
	transmittedMainKitty := t.emitScreenKittyImages(&buf, t.Main, sbStartAbs, totalLines, &replayBudget)

	// Emit Main-screen Kitty virtual placements (U=1) before painting cells containing U+10EEEE.
	for _, p := range t.Main.Graphics.Kitty {
		if p.Virtual && transmittedMainKitty[p.ImageID] {
			writeKittyPlacement(&buf, p)
		}
	}

	mainByTrigger := t.planMainReplayGraphics(sbStartAbs, totalLines, transmittedMainKitty, &replayBudget)
	curStyle := Style{}

	lineAt := func(idx int) Line {
		if idx < len(sb) {
			return sb[idx]
		}
		return t.Main.Lines[idx-len(sb)]
	}

	emitMainGraphics := func(items []replayGraphic, lineIdx int) {
		if len(items) == 0 {
			return
		}
		if !curStyle.IsDefault() {
			WriteStyleTransition(&buf, curStyle, Style{}, &t.Links)
			curStyle = Style{}
		}
		curVisRow := lineIdx
		if curVisRow >= t.Main.Rows {
			curVisRow = t.Main.Rows - 1
		}
		hasSixel := false
		for _, g := range items {
			if g.kind == 's' {
				hasSixel = true
				break
			}
		}
		if hasSixel {
			buf.WriteString("\x1b[?8452h")
		}
		for _, g := range items {
			visRow := curVisRow - (lineIdx - g.startIdx)
			visRow = clamp(visRow, 0, t.Main.Rows-1)
			col := clamp(g.col, 0, t.Main.Cols-1)
			fmt.Fprintf(&buf, "\x1b[%d;%dH", visRow+1, col+1)
			switch g.kind {
			case 'k':
				writeKittyPlacement(&buf, g.kitty)
			case 's':
				writeSixelPlacement(&buf, g.sixel)
			case 'i':
				writeITerm2Placement(&buf, g.iterm2)
			}
		}
		if hasSixel {
			buf.WriteString("\x1b[?8452l")
		}
		fmt.Fprintf(&buf, "\x1b[%d;1H", curVisRow+1)
	}

	prevSoftWrapped := false
	var deferredGraphics []replayGraphic

	for i := 0; i < totalLines; i++ {
		if items := mainByTrigger[i]; len(items) > 0 {
			if !prevSoftWrapped {
				if len(deferredGraphics) > 0 {
					items = append(deferredGraphics, items...)
					deferredGraphics = nil
				}
				emitMainGraphics(items, i)
			} else {
				deferredGraphics = append(deferredGraphics, items...)
			}
		} else if !prevSoftWrapped && len(deferredGraphics) > 0 {
			emitMainGraphics(deferredGraphics, i)
			deferredGraphics = nil
		}

		line := lineAt(i)
		softWrapNext := false
		if i < totalLines-1 && line.Wrapped {
			next := lineAt(i + 1)
			if next.trimmedLen() > 0 || next.Wrapped {
				softWrapNext = true
			}
		}

		var end int
		if softWrapNext {
			end = len(line.Cells)
			next := lineAt(i + 1)
			// If wrapped early because a wide char didn't fit in the final column,
			// stop before the trailing padding space so outer terminal early-wraps too.
			if end > 0 && line.Cells[end-1].IsBlankDefault() && len(next.Cells) > 0 && next.Cells[0].Width == 2 {
				end--
			}
		} else {
			end = line.trimmedLen()
		}

		writeCells(&buf, line.Cells[:end], &curStyle, &t.Links)

		if i < totalLines-1 && !softWrapNext {
			// Reset non-default background before \r\n to avoid BCE bleed.
			if curStyle.Bg.Kind != ColorDefault || curStyle.HyperlinkID != 0 {
				WriteStyleTransition(&buf, curStyle, Style{}, &t.Links)
				curStyle = Style{}
			}
			buf.WriteString("\r\n")
		}
		prevSoftWrapped = softWrapNext
	}

	if len(deferredGraphics) > 0 && totalLines > 0 {
		emitMainGraphics(deferredGraphics, totalLines-1)
	}

	// Emit Main-screen relative Kitty placements after their parents.
	for _, p := range t.Main.Graphics.Kitty {
		if p.ParentID > 0 && transmittedMainKitty[p.ImageID] {
			writeKittyPlacement(&buf, p)
		}
	}

	// Reset style after painting main screen.
	if !curStyle.IsDefault() {
		WriteStyleTransition(&buf, curStyle, Style{}, &t.Links)
		curStyle = Style{}
	}

	// Restore main screen scroll margins, saved cursor, Kitty stack, and cursor position.
	writeScrollRegion(&buf, t.Main)
	writeSavedCursor(&buf, t.Main, &t.Links)
	writeKittyStack(&buf, t.Main.KittyStack)
	fmt.Fprintf(&buf, "\x1b[%d;%dH", t.Main.CursorRow+1, t.Main.CursorCol+1)

	// Step 3: If currently in alternate screen, enter alt screen and paint it on top.
	// Note: Main screen + scrollback + main saved cursor are already in place underneath,
	// so exiting vim/less/htop returns cleanly to the exact main screen!
	if t.InAltScreen {
		// Enter alt screen (1047 avoids overwriting the main saved cursor we just placed,
		// or 1049 saves current main cursor—using 1047 preserves DECSC if main had a separate saved cursor!).
		if t.Main.Saved.Valid {
			buf.WriteString("\x1b[?1047h")
		} else {
			buf.WriteString("\x1b[?1049h")
		}
		buf.WriteString("\x1b[r\x1b[2J\x1b[H")
		buf.WriteString("\x1b[<32u")

		// Transmit Alt-screen Kitty images INSIDE alt screen (Ghostty & Kitty keep
		// independent image stores for main and alternate screens).
		transmittedAltKitty := t.emitScreenKittyImages(&buf, t.Alt, 0, t.Alt.Rows, &replayBudget)

		// Emit Alt-screen Kitty virtual placements before painting cells.
		for _, p := range t.Alt.Graphics.Kitty {
			if p.Virtual && transmittedAltKitty[p.ImageID] {
				writeKittyPlacement(&buf, p)
			}
		}

		altStyle := Style{}
		for r := 0; r < t.Alt.Rows; r++ {
			line := t.Alt.Lines[r]
			end := line.trimmedLen()
			if end == 0 {
				continue
			}
			fmt.Fprintf(&buf, "\x1b[%d;1H", r+1)
			writeCells(&buf, line.Cells[:end], &altStyle, &t.Links)
		}
		if !altStyle.IsDefault() {
			WriteStyleTransition(&buf, altStyle, Style{}, &t.Links)
		}

		t.emitAltReplayGraphics(&buf, transmittedAltKitty, &replayBudget)

		writeScrollRegion(&buf, t.Alt)
		writeSavedCursor(&buf, t.Alt, &t.Links)
		writeKittyStack(&buf, t.Alt.KittyStack)
		fmt.Fprintf(&buf, "\x1b[%d;%dH", t.Alt.CursorRow+1, t.Alt.CursorCol+1)
	}

	// Step 4: Restore active modes, charsets, active SGR/hyperlink, titles, cursor shape & visibility.
	t.writeActiveModes(&buf)

	// Restore active SGR style & hyperlink for subsequent live output.
	if !t.Style.IsDefault() {
		WriteStyleTransition(&buf, Style{}, t.Style, &t.Links)
	}

	// End synchronized output (unless app itself has 2026 active? Never leave outer stuck).
	buf.WriteString("\x1b[?2026l")

	return buf.Bytes()
}

// BuildModeRestore re-applies only the active terminal modes, cursor visibility/shape,
// and titles (used for an instant zero-redraw cancel from the switcher when the
// main screen wasn't modified while paused).
func (t *Terminal) BuildModeRestore() []byte {
	var buf bytes.Buffer
	buf.WriteString("\x1b[?1049l") // exit switcher's alt screen
	buf.WriteString("\x1b[<32u")
	writeKittyStack(&buf, t.Main.KittyStack)
	t.writeActiveModes(&buf)
	if !t.Style.IsDefault() {
		WriteStyleTransition(&buf, Style{}, t.Style, &t.Links)
	}
	return buf.Bytes()
}

func (t *Terminal) writeActiveModes(buf *bytes.Buffer) {
	// Metadata (titles & CWD)
	if t.Title != "" {
		buf.WriteString("\x1b]2;")
		buf.WriteString(t.Title)
		buf.WriteString("\x1b\\")
	}
	if t.IconTitle != "" && t.IconTitle != t.Title {
		buf.WriteString("\x1b]1;")
		buf.WriteString(t.IconTitle)
		buf.WriteString("\x1b\\")
	}

	// Character sets
	if t.CharsetG0 != 0 && t.CharsetG0 != 'B' {
		buf.WriteString("\x1b(")
		buf.WriteByte(t.CharsetG0)
	}
	if t.CharsetG1 != 0 && t.CharsetG1 != 'B' {
		buf.WriteString("\x1b)")
		buf.WriteByte(t.CharsetG1)
	}
	if t.ActiveCharset == 1 {
		buf.WriteByte(0x0E)
	}

	// DEC / ANSI modes
	if t.AppCursorKeys {
		buf.WriteString("\x1b[?1h")
	}
	if t.AppKeypad {
		buf.WriteString("\x1b=")
	}
	if !t.AutoWrap {
		buf.WriteString("\x1b[?7l")
	}
	if t.OriginMode {
		buf.WriteString("\x1b[?6h")
		// Re-position cursor relative to scroll region when DECOM is enabled!
		s := t.Active()
		fmt.Fprintf(buf, "\x1b[%d;%dH", s.CursorRow-s.ScrollTop+1, s.CursorCol+1)
	}
	if t.InsertMode {
		buf.WriteString("\x1b[4h")
	}
	if t.AutoNewline {
		buf.WriteString("\x1b[20h")
	}
	if t.CursorBlink {
		buf.WriteString("\x1b[?12h")
	}
	if t.MouseMode != 0 {
		fmt.Fprintf(buf, "\x1b[?%dh", t.MouseMode)
	}
	if t.MouseEncoding != 0 {
		fmt.Fprintf(buf, "\x1b[?%dh", t.MouseEncoding)
	}
	if t.FocusEvents {
		buf.WriteString("\x1b[?1004h")
	}
	if t.BracketedPaste {
		buf.WriteString("\x1b[?2004h")
	}
	if t.SixelDisplayMode {
		buf.WriteString("\x1b[?80h")
	}
	if t.SixelPrivateColors {
		buf.WriteString("\x1b[?1070h")
	}
	if t.SixelCursorRight {
		buf.WriteString("\x1b[?8452h")
	}
	if t.ModifyOtherKeys != 0 {
		fmt.Fprintf(buf, "\x1b[>4;%dm", t.ModifyOtherKeys)
	}
	if t.CursorStyle != 0 {
		fmt.Fprintf(buf, "\x1b[%d q", t.CursorStyle)
	}
	if t.CursorVisible {
		buf.WriteString("\x1b[?25h")
	} else {
		buf.WriteString("\x1b[?25l")
	}
}

func writeCells(buf *bytes.Buffer, cells []Cell, curStyle *Style, links *HyperlinkTable) {
	for _, c := range cells {
		if c.Width == 0 {
			continue // wide-char continuation cell
		}
		if c.Style != *curStyle {
			WriteStyleTransition(buf, *curStyle, c.Style, links)
			*curStyle = c.Style
		}
		r := c.Rune
		if r == 0 {
			r = ' '
		}
		buf.WriteRune(r)
		if c.Extra != "" {
			buf.WriteString(c.Extra)
		}
	}
}

func writeScrollRegion(buf *bytes.Buffer, s *Screen) {
	if s.ScrollTop != 0 || s.ScrollBottom != s.Rows-1 {
		fmt.Fprintf(buf, "\x1b[%d;%dr", s.ScrollTop+1, s.ScrollBottom+1)
	}
}

func writeSavedCursor(buf *bytes.Buffer, s *Screen, links *HyperlinkTable) {
	if !s.Saved.Valid {
		return
	}
	fmt.Fprintf(buf, "\x1b[%d;%dH", s.Saved.Row+1, s.Saved.Col+1)
	if !s.Saved.Style.IsDefault() {
		WriteStyleTransition(buf, Style{}, s.Saved.Style, links)
	}
	buf.WriteString("\x1b7") // DECSC
	if !s.Saved.Style.IsDefault() {
		WriteStyleTransition(buf, s.Saved.Style, Style{}, links)
	}
}

func writeKittyStack(buf *bytes.Buffer, stack []uint32) {
	for _, flags := range stack {
		fmt.Fprintf(buf, "\x1b[>%du", flags)
	}
}

type replayGraphic struct {
	kind     byte // 'k', 's', 'i'
	startIdx int
	trigger  int
	col      int
	seq      uint64
	kitty    KittyPlacement
	sixel    SixelPlacement
	iterm2   ITerm2Placement
}

func (t *Terminal) emitScreenKittyImages(buf *bytes.Buffer, s *Screen, startAbs int64, totalLines int, budget *int64) map[uint32]bool {
	transmitted := make(map[uint32]bool)
	if len(s.Graphics.KittyImages) == 0 {
		return transmitted
	}

	endAbs := startAbs + int64(totalLines)
	visTop := s.BaseLine + int64(len(s.Scrollback))

	// Identify which images on this screen are referenced by visible / in-range placements.
	referencedInRange := make(map[uint32]bool)
	highPriority := make(map[uint32]bool)
	for _, p := range s.Graphics.Kitty {
		if p.Virtual || p.ParentID > 0 {
			referencedInRange[p.ImageID] = true
			highPriority[p.ImageID] = true
			continue
		}
		if p.AbsRow >= startAbs && p.AbsRow < endAbs {
			referencedInRange[p.ImageID] = true
			if p.AbsRow+int64(max(p.Rows, 1))-1 >= visTop {
				highPriority[p.ImageID] = true
			}
		}
	}

	var candidates []*KittyImage
	for id, img := range s.Graphics.KittyImages {
		if !img.Anonymous || referencedInRange[id] {
			candidates = append(candidates, img)
		}
	}
	if len(candidates) == 0 {
		return transmitted
	}

	// Select candidates within replayBudget, prioritizing visible & newest images first.
	sort.Slice(candidates, func(i, j int) bool {
		hi := highPriority[candidates[i].ID]
		hj := highPriority[candidates[j].ID]
		if hi != hj {
			return hi
		}
		return candidates[i].Seq > candidates[j].Seq
	})

	var selected []*KittyImage
	for _, img := range candidates {
		// Account for ~4/3 base64 expansion in wire replay size.
		wireEst := (img.byteSize()*4)/3 + 256
		if wireEst > *budget {
			continue
		}
		*budget -= wireEst
		selected = append(selected, img)
		transmitted[img.ID] = true
	}

	// Emit selected transmissions in original creation order.
	sort.Slice(selected, func(i, j int) bool { return selected[i].Seq < selected[j].Seq })
	for _, img := range selected {
		writeKittyImageTransmit(buf, img)
	}
	return transmitted
}

func (t *Terminal) planMainReplayGraphics(sbStartAbs int64, totalLines int, transmittedKitty map[uint32]bool, budget *int64) map[int][]replayGraphic {
	if t.Main.Graphics.empty() || totalLines <= 0 {
		return nil
	}
	var all []replayGraphic

	calcTrigger := func(absRow int64, rows int) (startIdx, trigger int, ok bool) {
		startIdx = int(absRow - sbStartAbs)
		if startIdx < 0 || startIdx >= totalLines {
			return 0, 0, false
		}
		r := max(rows, 1)
		trigger = startIdx + r - 1
		if trigger >= totalLines {
			trigger = totalLines - 1
		}
		if trigger-startIdx >= t.Main.Rows {
			trigger = startIdx + t.Main.Rows - 1
		}
		return startIdx, trigger, true
	}

	for _, p := range t.Main.Graphics.Kitty {
		if p.Virtual || p.ParentID > 0 || !transmittedKitty[p.ImageID] {
			continue
		}
		startIdx, trigger, ok := calcTrigger(p.AbsRow, p.Rows)
		if !ok {
			continue
		}
		all = append(all, replayGraphic{
			kind:     'k',
			startIdx: startIdx,
			trigger:  trigger,
			col:      p.Col,
			seq:      p.Seq,
			kitty:    p,
		})
	}

	// Prioritize newest Sixel & iTerm2 placements when enforcing replayBudget.
	sixelList := append([]SixelPlacement(nil), t.Main.Graphics.Sixel...)
	sort.Slice(sixelList, func(i, j int) bool { return sixelList[i].Seq > sixelList[j].Seq })
	for _, p := range sixelList {
		startIdx, trigger, ok := calcTrigger(p.AbsRow, p.Rows)
		if !ok {
			continue
		}
		cost := int64(len(p.Data)) + 32
		if cost > *budget {
			continue
		}
		*budget -= cost
		all = append(all, replayGraphic{
			kind:     's',
			startIdx: startIdx,
			trigger:  trigger,
			col:      p.Col,
			seq:      p.Seq,
			sixel:    p,
		})
	}

	itermList := append([]ITerm2Placement(nil), t.Main.Graphics.ITerm2...)
	sort.Slice(itermList, func(i, j int) bool { return itermList[i].Seq > itermList[j].Seq })
	for _, p := range itermList {
		startIdx, trigger, ok := calcTrigger(p.AbsRow, p.Rows)
		if !ok {
			continue
		}
		cost := int64(len(p.Base64Data)) + int64(len(p.Args)) + 32
		if cost > *budget {
			continue
		}
		*budget -= cost
		all = append(all, replayGraphic{
			kind:     'i',
			startIdx: startIdx,
			trigger:  trigger,
			col:      p.Col,
			seq:      p.Seq,
			iterm2:   p,
		})
	}

	if len(all) == 0 {
		return nil
	}
	byTrigger := make(map[int][]replayGraphic)
	for _, g := range all {
		byTrigger[g.trigger] = append(byTrigger[g.trigger], g)
	}
	for k := range byTrigger {
		sort.Slice(byTrigger[k], func(i, j int) bool { return byTrigger[k][i].seq < byTrigger[k][j].seq })
	}
	return byTrigger
}

func (t *Terminal) emitAltReplayGraphics(buf *bytes.Buffer, transmittedKitty map[uint32]bool, budget *int64) {
	if t.Alt.Graphics.empty() {
		return
	}
	var regular []replayGraphic
	var relative []KittyPlacement

	for _, p := range t.Alt.Graphics.Kitty {
		if !transmittedKitty[p.ImageID] || p.Virtual {
			continue
		}
		if p.ParentID > 0 {
			relative = append(relative, p)
			continue
		}
		regular = append(regular, replayGraphic{
			kind:     'k',
			startIdx: clamp(int(p.AbsRow), 0, t.Alt.Rows-1),
			col:      clamp(p.Col, 0, t.Alt.Cols-1),
			seq:      p.Seq,
			kitty:    p,
		})
	}

	hasSixel := false
	for _, p := range t.Alt.Graphics.Sixel {
		cost := int64(len(p.Data)) + 32
		if cost > *budget {
			continue
		}
		*budget -= cost
		hasSixel = true
		regular = append(regular, replayGraphic{
			kind:     's',
			startIdx: clamp(int(p.AbsRow), 0, t.Alt.Rows-1),
			col:      clamp(p.Col, 0, t.Alt.Cols-1),
			seq:      p.Seq,
			sixel:    p,
		})
	}

	for _, p := range t.Alt.Graphics.ITerm2 {
		cost := int64(len(p.Base64Data)) + int64(len(p.Args)) + 32
		if cost > *budget {
			continue
		}
		*budget -= cost
		regular = append(regular, replayGraphic{
			kind:     'i',
			startIdx: clamp(int(p.AbsRow), 0, t.Alt.Rows-1),
			col:      clamp(p.Col, 0, t.Alt.Cols-1),
			seq:      p.Seq,
			iterm2:   p,
		})
	}

	sort.Slice(regular, func(i, j int) bool { return regular[i].seq < regular[j].seq })
	if hasSixel {
		buf.WriteString("\x1b[?8452h")
	}
	for _, g := range regular {
		fmt.Fprintf(buf, "\x1b[%d;%dH", g.startIdx+1, g.col+1)
		switch g.kind {
		case 'k':
			writeKittyPlacement(buf, g.kitty)
		case 's':
			writeSixelPlacement(buf, g.sixel)
		case 'i':
			writeITerm2Placement(buf, g.iterm2)
		}
	}
	if hasSixel {
		buf.WriteString("\x1b[?8452l")
	}

	for _, p := range relative {
		writeKittyPlacement(buf, p)
	}
}
