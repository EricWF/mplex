package vt

// ScreenGraphicsSnapshot is a serialization-safe snapshot of ScreenGraphics.
type ScreenGraphicsSnapshot struct {
	KittyImages    map[uint32]*KittyImage
	KittyByNumber  map[uint32]uint32
	NextAnonID     uint32
	NextAssignedID uint32
	Kitty          []KittyPlacement
	Sixel          []SixelPlacement
	ITerm2         []ITerm2Placement
}

// ScreenSnapshot is a serialization-safe snapshot of a Screen (Main or Alt).
// Trailing blank-default cells on each line are trimmed to keep snapshots compact
// and re-padded to Cols on restore.
type ScreenSnapshot struct {
	Rows          int
	Cols          int
	Lines         []Line
	Scrollback    []Line
	MaxScrollback int

	CursorRow   int
	CursorCol   int
	PendingWrap bool

	ScrollTop    int
	ScrollBottom int

	TabStops   []bool
	Saved      SavedCursor
	KittyStack []uint32

	BaseLine int64
	Graphics ScreenGraphicsSnapshot
}

// TerminalSnapshot captures the complete shadow VT state for lossless
// handoff across a live daemon execve upgrade.
type TerminalSnapshot struct {
	Main ScreenSnapshot
	Alt  ScreenSnapshot

	InAltScreen bool
	Style       Style
	Links       []Hyperlink

	AutoWrap        bool
	OriginMode      bool
	CursorVisible   bool
	CursorBlink     bool
	AppCursorKeys   bool
	AppKeypad       bool
	InsertMode      bool
	AutoNewline     bool
	BracketedPaste  bool
	FocusEvents     bool
	SyncOutput      bool
	MouseMode       int
	MouseEncoding   int
	CursorStyle     int
	ModifyOtherKeys int

	SixelDisplayMode   bool
	SixelPrivateColors bool
	SixelCursorRight   bool

	XPixel     int
	YPixel     int
	CellWidth  int
	CellHeight int

	Caps            GraphicsCaps
	GraphicsNextSeq uint64
	SnoopedKittyOK  bool

	CharsetG0     byte
	CharsetG1     byte
	ActiveCharset uint8
	LastRune      rune

	Title     string
	IconTitle string
	Cwd       string

	CachedOSC10     string
	CachedOSC11     string
	CachedDA1       string
	CachedDA2       string
	CachedXTVersion string

	Generation uint64
	BellCount  uint64
}

// Snapshot returns a deep, gob-serializable snapshot of the Terminal state.
func (t *Terminal) Snapshot() TerminalSnapshot {
	snap := TerminalSnapshot{
		Main:               snapshotScreen(t.Main),
		Alt:                snapshotScreen(t.Alt),
		InAltScreen:        t.InAltScreen,
		Style:              t.Style,
		Links:              append([]Hyperlink(nil), t.Links.links...),
		AutoWrap:           t.AutoWrap,
		OriginMode:         t.OriginMode,
		CursorVisible:      t.CursorVisible,
		CursorBlink:        t.CursorBlink,
		AppCursorKeys:      t.AppCursorKeys,
		AppKeypad:          t.AppKeypad,
		InsertMode:         t.InsertMode,
		AutoNewline:        t.AutoNewline,
		BracketedPaste:     t.BracketedPaste,
		FocusEvents:        t.FocusEvents,
		SyncOutput:         t.SyncOutput,
		MouseMode:          t.MouseMode,
		MouseEncoding:      t.MouseEncoding,
		CursorStyle:        t.CursorStyle,
		ModifyOtherKeys:    t.ModifyOtherKeys,
		SixelDisplayMode:   t.SixelDisplayMode,
		SixelPrivateColors: t.SixelPrivateColors,
		SixelCursorRight:   t.SixelCursorRight,
		XPixel:             t.XPixel,
		YPixel:             t.YPixel,
		CellWidth:          t.CellWidth,
		CellHeight:         t.CellHeight,
		Caps:               t.Caps,
		CharsetG0:          t.CharsetG0,
		CharsetG1:          t.CharsetG1,
		ActiveCharset:      t.ActiveCharset,
		LastRune:           t.lastRune,
		Title:              t.Title,
		IconTitle:          t.IconTitle,
		Cwd:                t.Cwd,
		CachedOSC10:        t.CachedOSC10,
		CachedOSC11:        t.CachedOSC11,
		CachedDA1:          t.CachedDA1,
		CachedDA2:          t.CachedDA2,
		CachedXTVersion:    t.CachedXTVersion,
		Generation:         t.Generation,
		BellCount:          t.BellCount,
	}
	if t.Graphics != nil {
		snap.GraphicsNextSeq = t.Graphics.nextSeq
		snap.SnoopedKittyOK = t.Graphics.SnoopedKittyOK
	}
	return snap
}

func snapshotScreen(s *Screen) ScreenSnapshot {
	if s == nil {
		return ScreenSnapshot{}
	}
	snap := ScreenSnapshot{
		Rows:          s.Rows,
		Cols:          s.Cols,
		Lines:         trimLinesForSnapshot(s.Lines),
		Scrollback:    trimLinesForSnapshot(s.Scrollback),
		MaxScrollback: s.MaxScrollback,
		CursorRow:     s.CursorRow,
		CursorCol:     s.CursorCol,
		PendingWrap:   s.PendingWrap,
		ScrollTop:     s.ScrollTop,
		ScrollBottom:  s.ScrollBottom,
		TabStops:      append([]bool(nil), s.TabStops...),
		Saved:         s.Saved,
		KittyStack:    append([]uint32(nil), s.KittyStack...),
		BaseLine:      s.BaseLine,
		Graphics:      snapshotScreenGraphics(s.Graphics),
	}
	return snap
}

func trimLinesForSnapshot(lines []Line) []Line {
	if len(lines) == 0 {
		return nil
	}
	out := make([]Line, len(lines))
	for i := range lines {
		n := lines[i].trimmedLen()
		if n > 0 {
			cp := make([]Cell, n)
			copy(cp, lines[i].Cells[:n])
			out[i] = Line{Cells: cp, Wrapped: lines[i].Wrapped}
		} else {
			out[i] = Line{Wrapped: lines[i].Wrapped}
		}
	}
	return out
}

func snapshotScreenGraphics(sg ScreenGraphics) ScreenGraphicsSnapshot {
	out := ScreenGraphicsSnapshot{
		NextAnonID:     sg.nextAnonID,
		NextAssignedID: sg.nextAssignedID,
		Kitty:          append([]KittyPlacement(nil), sg.Kitty...),
	}
	if len(sg.KittyImages) > 0 {
		out.KittyImages = make(map[uint32]*KittyImage, len(sg.KittyImages))
		for id, img := range sg.KittyImages {
			if img == nil {
				continue
			}
			cp := *img
			cp.Data = append([]byte(nil), img.Data...)
			if len(img.Frames) > 0 {
				cp.Frames = make([]KittyFrame, len(img.Frames))
				for i, fr := range img.Frames {
					cp.Frames[i] = KittyFrame{
						RawKeys: fr.RawKeys,
						Data:    append([]byte(nil), fr.Data...),
					}
				}
			}
			out.KittyImages[id] = &cp
		}
	}
	if len(sg.KittyByNumber) > 0 {
		out.KittyByNumber = make(map[uint32]uint32, len(sg.KittyByNumber))
		for k, v := range sg.KittyByNumber {
			out.KittyByNumber[k] = v
		}
	}
	if len(sg.Sixel) > 0 {
		out.Sixel = make([]SixelPlacement, len(sg.Sixel))
		for i, p := range sg.Sixel {
			p.Data = append([]byte(nil), p.Data...)
			out.Sixel[i] = p
		}
	}
	if len(sg.ITerm2) > 0 {
		out.ITerm2 = make([]ITerm2Placement, len(sg.ITerm2))
		for i, p := range sg.ITerm2 {
			p.Base64Data = append([]byte(nil), p.Base64Data...)
			out.ITerm2[i] = p
		}
	}
	return out
}

// RestoreTerminal reconstructs a live Terminal from a TerminalSnapshot.
func RestoreTerminal(snap TerminalSnapshot) *Terminal {
	rows := snap.Main.Rows
	cols := snap.Main.Cols
	if rows < 1 {
		rows = 24
	}
	if cols < 1 {
		cols = 80
	}
	t := New(rows, cols, snap.Main.MaxScrollback)
	t.Main = restoreScreen(snap.Main, rows, cols, snap.Main.MaxScrollback)
	altRows := snap.Alt.Rows
	altCols := snap.Alt.Cols
	if altRows < 1 {
		altRows = rows
	}
	if altCols < 1 {
		altCols = cols
	}
	t.Alt = restoreScreen(snap.Alt, altRows, altCols, 0)

	t.InAltScreen = snap.InAltScreen
	t.Style = snap.Style
	if len(snap.Links) > 0 {
		t.Links.links = append([]Hyperlink(nil), snap.Links...)
		t.Links.index = make(map[Hyperlink]uint32, len(snap.Links))
		for i, hl := range t.Links.links {
			t.Links.index[hl] = uint32(i + 1)
		}
	}

	t.AutoWrap = snap.AutoWrap
	t.OriginMode = snap.OriginMode
	t.CursorVisible = snap.CursorVisible
	t.CursorBlink = snap.CursorBlink
	t.AppCursorKeys = snap.AppCursorKeys
	t.AppKeypad = snap.AppKeypad
	t.InsertMode = snap.InsertMode
	t.AutoNewline = snap.AutoNewline
	t.BracketedPaste = snap.BracketedPaste
	t.FocusEvents = snap.FocusEvents
	t.SyncOutput = snap.SyncOutput
	t.MouseMode = snap.MouseMode
	t.MouseEncoding = snap.MouseEncoding
	t.CursorStyle = snap.CursorStyle
	t.ModifyOtherKeys = snap.ModifyOtherKeys

	t.SixelDisplayMode = snap.SixelDisplayMode
	t.SixelPrivateColors = snap.SixelPrivateColors
	t.SixelCursorRight = snap.SixelCursorRight

	t.XPixel = snap.XPixel
	t.YPixel = snap.YPixel
	t.CellWidth = snap.CellWidth
	t.CellHeight = snap.CellHeight

	t.Caps = snap.Caps
	t.Graphics = newGraphicsState()
	t.Graphics.nextSeq = snap.GraphicsNextSeq
	t.Graphics.SnoopedKittyOK = snap.SnoopedKittyOK

	t.CharsetG0 = snap.CharsetG0
	if t.CharsetG0 == 0 {
		t.CharsetG0 = 'B'
	}
	t.CharsetG1 = snap.CharsetG1
	if t.CharsetG1 == 0 {
		t.CharsetG1 = 'B'
	}
	t.ActiveCharset = snap.ActiveCharset
	t.lastRune = snap.LastRune

	t.Title = snap.Title
	t.IconTitle = snap.IconTitle
	t.Cwd = snap.Cwd

	t.CachedOSC10 = snap.CachedOSC10
	t.CachedOSC11 = snap.CachedOSC11
	t.CachedDA1 = snap.CachedDA1
	t.CachedDA2 = snap.CachedDA2
	t.CachedXTVersion = snap.CachedXTVersion

	t.Generation = snap.Generation
	t.BellCount = snap.BellCount
	return t
}

func restoreScreen(snap ScreenSnapshot, rows, cols, maxScrollback int) *Screen {
	s := newScreen(rows, cols, maxScrollback)
	s.Lines = padRestoredLines(snap.Lines, rows, cols)
	if len(snap.Scrollback) > 0 {
		sb := make([]Line, len(snap.Scrollback))
		for i, l := range snap.Scrollback {
			sb[i] = padLineToCols(l, cols)
		}
		s.Scrollback = sb
	}
	s.CursorRow = clamp(snap.CursorRow, 0, rows-1)
	s.CursorCol = clamp(snap.CursorCol, 0, cols-1)
	s.PendingWrap = snap.PendingWrap
	if snap.ScrollTop >= 0 && snap.ScrollBottom >= snap.ScrollTop && snap.ScrollBottom < rows {
		s.ScrollTop = snap.ScrollTop
		s.ScrollBottom = snap.ScrollBottom
	}
	if len(snap.TabStops) == cols {
		s.TabStops = append([]bool(nil), snap.TabStops...)
	}
	s.Saved = snap.Saved
	if len(snap.KittyStack) > 0 {
		s.KittyStack = append([]uint32(nil), snap.KittyStack...)
	}
	s.BaseLine = snap.BaseLine
	s.Graphics = ScreenGraphics{
		KittyImages:    snap.Graphics.KittyImages,
		KittyByNumber:  snap.Graphics.KittyByNumber,
		nextAnonID:     snap.Graphics.NextAnonID,
		nextAssignedID: snap.Graphics.NextAssignedID,
		Kitty:          snap.Graphics.Kitty,
		Sixel:          snap.Graphics.Sixel,
		ITerm2:         snap.Graphics.ITerm2,
	}
	return s
}

func padRestoredLines(src []Line, rows, cols int) []Line {
	out := make([]Line, rows)
	for r := 0; r < rows; r++ {
		if r < len(src) {
			out[r] = padLineToCols(src[r], cols)
		} else {
			out[r] = makeBlankLine(cols, Color{}, 0)
		}
	}
	return out
}

func padLineToCols(l Line, cols int) Line {
	cells := make([]Cell, cols)
	blank := BlankCell(Color{}, 0)
	n := len(l.Cells)
	if n > cols {
		n = cols
	}
	copy(cells[:n], l.Cells[:n])
	for i := n; i < cols; i++ {
		cells[i] = blank
	}
	return Line{Cells: cells, Wrapped: l.Wrapped}
}
