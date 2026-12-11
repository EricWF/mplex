package vt

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
)

// QueryResponder is called when a terminal query arrives from the PTY
// while the terminal is in detached mode (or whenever query replies are enabled).
type QueryResponder func(reply []byte)

// Terminal is a full shadow VT100/xterm/Kitty terminal state machine.
// It passively mirrors PTY output so mplex can replay scrollback, screens,
// and active terminal modes atomically when switching or reattaching sessions.
type Terminal struct {
	parser parser

	Main *Screen
	Alt  *Screen

	InAltScreen bool
	Style       Style
	Links       HyperlinkTable

	// Standard / DEC modes
	AutoWrap        bool // ?7 DECAWM (default true)
	OriginMode      bool // ?6 DECOM
	CursorVisible   bool // ?25 DECTCEM (default true)
	CursorBlink     bool // ?12
	AppCursorKeys   bool // ?1 DECCKM
	AppKeypad       bool // ESC = / ESC >
	InsertMode      bool // ANSI 4 IRM
	AutoNewline     bool // ANSI 20 LNM
	BracketedPaste  bool // ?2004
	FocusEvents     bool // ?1004
	SyncOutput      bool // ?2026
	MouseMode       int  // 0, 1000, 1002, 1003
	MouseEncoding   int  // 0 (X10), 1005 (UTF8), 1006 (SGR), 1015 (URXVT), 1016 (SGR-Pixels)
	CursorStyle     int  // DECSCUSR 0..6
	ModifyOtherKeys int  // CSI > 4 ; m

	// Sixel DEC private modes
	SixelDisplayMode   bool // ?80 DECSDM (true = scrolling disabled)
	SixelPrivateColors bool // ?1070 private color registers
	SixelCursorRight   bool // ?8452 leave cursor to right of graphic

	// Terminal pixel dimensions (from WinSize / snooped XTWINOPS / ReportCellSize)
	XPixel     int
	YPixel     int
	CellWidth  int
	CellHeight int

	// Image protocol capabilities (for detached query responses) and stored graphics state.
	Caps     GraphicsCaps
	Graphics *GraphicsState

	// Character sets (G0/G1: 'B' = ASCII, '0' = DEC Special Graphics)
	CharsetG0     byte
	CharsetG1     byte
	ActiveCharset uint8 // 0 = G0, 1 = G1

	// Last printed rune for CSI Ps b (REP)
	lastRune rune

	// Metadata from OSC sequences
	Title     string
	IconTitle string
	Cwd       string

	// Cached responses snooped from real outer terminal for detached queries
	CachedOSC10     string
	CachedOSC11     string
	CachedDA1       string
	CachedDA2       string
	CachedXTVersion string

	// PendingDA1 tracks whether a DA1 query (CSI 0 c / CSI c) was emitted while
	// OnQueryReply was nil (i.e. forwarded to an attached outer terminal) and has
	// not yet been answered via SnoopClientInput.
	PendingDA1 bool

	// Generation counter incremented on every Write (lets client skip replay if unchanged)
	Generation uint64
	// BellCount is incremented whenever a BEL (0x07) control character is executed.
	BellCount uint64

	// Optional callback for replying to queries when detached (nil when client is attached)
	OnQueryReply QueryResponder
	// Optional callback for forwarding OSC 52 clipboard writes in composited split mode
	OnClipboard func(seq []byte)
}

// New creates a new shadow terminal of the given dimensions and scrollback capacity.
func New(rows, cols, maxScrollback int) *Terminal {
	if rows < 1 {
		rows = 24
	}
	if cols < 1 {
		cols = 80
	}
	if maxScrollback < 0 {
		maxScrollback = 0
	}
	t := &Terminal{
		Main:          newScreen(rows, cols, maxScrollback),
		Alt:           newScreen(rows, cols, 0),
		AutoWrap:      true,
		CursorVisible: true,
		CharsetG0:     'B',
		CharsetG1:     'B',
		Caps:          DefaultGraphicsCaps(),
		Graphics:      newGraphicsState(),
	}
	return t
}

// Active returns the currently active screen (Alt or Main).
func (t *Terminal) Active() *Screen {
	if t.InAltScreen {
		return t.Alt
	}
	return t.Main
}

// Rows returns the terminal row count.
func (t *Terminal) Rows() int { return t.Main.Rows }

// Cols returns the terminal column count.
func (t *Terminal) Cols() int { return t.Main.Cols }

// Write feeds raw PTY output bytes into the shadow VT parser.
func (t *Terminal) Write(data []byte) {
	if len(data) == 0 {
		return
	}
	t.Generation++
	t.parser.feed(data, t)
}

// Resize resizes both main (with soft-wrap reflow) and alt screens.
func (t *Terminal) Resize(rows, cols int) {
	if rows < 1 {
		rows = 1
	}
	if cols < 1 {
		cols = 1
	}
	if rows == t.Main.Rows && cols == t.Main.Cols {
		return
	}
	t.Main.ResizeReflow(rows, cols)
	t.Alt.ResizeNoReflow(rows, cols)
	t.pruneOrphanedAnonKittyImages()
	t.Generation++
}

// SetPixelSize records the terminal window's pixel dimensions (XPixel x YPixel)
// and updates derived cell pixel dimensions when positive.
func (t *Terminal) SetPixelSize(xPixel, yPixel int) {
	if xPixel > 0 && yPixel > 0 {
		t.XPixel = xPixel
		t.YPixel = yPixel
		if t.Main.Cols > 0 {
			if cw := xPixel / t.Main.Cols; cw > 0 {
				t.CellWidth = cw
			}
		}
		if t.Main.Rows > 0 {
			if ch := yPixel / t.Main.Rows; ch > 0 {
				t.CellHeight = ch
			}
		}
	}
}

// ResizeWithPixels resizes both screens and records pixel dimensions.
func (t *Terminal) ResizeWithPixels(rows, cols, xPixel, yPixel int) {
	t.Resize(rows, cols)
	t.SetPixelSize(xPixel, yPixel)
}

// CellWidthPx returns the estimated width of one character cell in pixels.
func (t *Terminal) CellWidthPx() int {
	if t.XPixel > 0 && t.Main.Cols > 0 {
		if w := t.XPixel / t.Main.Cols; w > 0 {
			return w
		}
	}
	if t.CellWidth > 0 {
		return t.CellWidth
	}
	return defaultCellWidthPx
}

// CellHeightPx returns the estimated height of one character cell in pixels.
func (t *Terminal) CellHeightPx() int {
	if t.YPixel > 0 && t.Main.Rows > 0 {
		if h := t.YPixel / t.Main.Rows; h > 0 {
			return h
		}
	}
	if t.CellHeight > 0 {
		return t.CellHeight
	}
	return defaultCellHeightPx
}

// WindowWidthPx returns the terminal text area width in pixels.
func (t *Terminal) WindowWidthPx() int {
	if t.XPixel > 0 {
		return t.XPixel
	}
	return t.Main.Cols * t.CellWidthPx()
}

// WindowHeightPx returns the terminal text area height in pixels.
func (t *Terminal) WindowHeightPx() int {
	if t.YPixel > 0 {
		return t.YPixel
	}
	return t.Main.Rows * t.CellHeightPx()
}

// SnoopClientInput passively inspects responses sent from the real outer terminal
// to the PTY (while attached) to cache color/DA/version/geometry/graphics replies
// for future detached queries. Never modifies or blocks the byte stream.
func (t *Terminal) SnoopClientInput(data []byte) {
	if len(data) < 5 {
		return
	}
	s := string(data)

	// Scan every ESC-prefixed response so back-to-back replies (e.g. Kitty OK + DA1)
	// in a single read chunk are all captured.
	for pos := 0; pos < len(s); {
		esc := strings.IndexByte(s[pos:], 0x1b)
		if esc < 0 {
			break
		}
		i := pos + esc
		if i+1 >= len(s) {
			break
		}
		rem := s[i:]
		switch rem[1] {
		case '[':
			if strings.HasPrefix(rem, "\x1b[?") {
				if da, ok := parseDA1Reply(rem); ok {
					t.CachedDA1 = da
					t.PendingDA1 = false
					t.Caps.Sixel = da1HasSixel(da)
					pos = i + len(da)
					continue
				}
			} else if strings.HasPrefix(rem, "\x1b[>") {
				if da2, ok := parseDA2Reply(rem); ok {
					t.CachedDA2 = da2
					pos = i + len(da2)
					continue
				}
			} else if kind, h, w, n, ok := parseXTWinOpsReply(rem); ok {
				if kind == 4 && h > 0 && w > 0 {
					t.YPixel = h
					t.XPixel = w
				} else if kind == 6 && h > 0 && w > 0 {
					t.CellHeight = h
					t.CellWidth = w
				}
				pos = i + n
				continue
			}

		case ']':
			if strings.HasPrefix(rem, "\x1b]10;") {
				if end, termLen := findOscEndLen(rem[5:]); end > 0 {
					val := rem[5 : 5+end]
					if val != "?" {
						t.CachedOSC10 = val
					}
					pos = i + 5 + end + termLen
					continue
				}
			} else if strings.HasPrefix(rem, "\x1b]11;") {
				if end, termLen := findOscEndLen(rem[5:]); end > 0 {
					val := rem[5 : 5+end]
					if val != "?" {
						t.CachedOSC11 = val
					}
					pos = i + 5 + end + termLen
					continue
				}
			} else if strings.HasPrefix(rem, "\x1b]1337;ReportCellSize=") {
				prefixLen := len("\x1b]1337;ReportCellSize=")
				if end, termLen := findOscEndLen(rem[prefixLen:]); end > 0 {
					t.snoopReportCellSize(rem[prefixLen : prefixLen+end])
					pos = i + prefixLen + end + termLen
					continue
				}
			}

		case 'P':
			if strings.HasPrefix(rem, "\x1bP>|") {
				if st := strings.Index(rem[4:], "\x1b\\"); st >= 0 {
					t.CachedXTVersion = rem[:4+st+2]
					pos = i + 4 + st + 2
					continue
				}
			}

		case '_':
			if strings.HasPrefix(rem, "\x1b_G") {
				if st := strings.Index(rem[3:], "\x1b\\"); st >= 0 {
					t.snoopKittyReply(rem[3 : 3+st])
					pos = i + 3 + st + 2
					continue
				}
			}
		}
		pos = i + 2
	}
}

func (t *Terminal) snoopReportCellSize(val string) {
	parts := strings.Split(val, ";")
	if len(parts) < 2 {
		return
	}
	h, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	w, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil || h <= 0 || w <= 0 {
		return
	}
	scale := 1.0
	if len(parts) >= 3 {
		if sc, err := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64); err == nil && sc > 0 {
			scale = sc
		}
	}
	if ch := int(h*scale + 0.5); ch > 0 {
		t.CellHeight = ch
	}
	if cw := int(w*scale + 0.5); cw > 0 {
		t.CellWidth = cw
	}
}

func parseDA1Reply(s string) (string, bool) {
	if !strings.HasPrefix(s, "\x1b[?") || len(s) < 5 {
		return "", false
	}
	hasDigit := false
	for i := 3; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
			continue
		}
		if c == ';' {
			continue
		}
		if c == 'c' && hasDigit {
			return s[:i+1], true
		}
		return "", false
	}
	return "", false
}

func parseDA2Reply(s string) (string, bool) {
	if !strings.HasPrefix(s, "\x1b[>") || len(s) < 5 {
		return "", false
	}
	hasDigit := false
	for i := 3; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
			continue
		}
		if c == ';' {
			continue
		}
		if c == 'c' && hasDigit {
			return s[:i+1], true
		}
		return "", false
	}
	return "", false
}

func parseXTWinOpsReply(s string) (kind, h, w, consumed int, ok bool) {
	if !strings.HasPrefix(s, "\x1b[") || len(s) < 7 {
		return 0, 0, 0, 0, false
	}
	if s[2] != '4' && s[2] != '6' {
		return 0, 0, 0, 0, false
	}
	if s[3] != ';' {
		return 0, 0, 0, 0, false
	}
	end := -1
	for i := 4; i < len(s) && i < 32; i++ {
		c := s[i]
		if c == 't' {
			end = i
			break
		}
		if (c < '0' || c > '9') && c != ';' {
			return 0, 0, 0, 0, false
		}
	}
	if end < 0 {
		return 0, 0, 0, 0, false
	}
	parts := strings.Split(s[4:end], ";")
	if len(parts) != 2 {
		return 0, 0, 0, 0, false
	}
	hv, err1 := strconv.Atoi(parts[0])
	wv, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, 0, 0, false
	}
	return int(s[2] - '0'), hv, wv, end + 1, true
}

func da1HasSixel(da1 string) bool {
	if !strings.HasPrefix(da1, "\x1b[?") || !strings.HasSuffix(da1, "c") {
		return false
	}
	inner := da1[3 : len(da1)-1]
	parts := strings.Split(inner, ";")
	// First param is terminal conformance level (e.g. 62, 63, 64); subsequent params are capabilities.
	for i := 1; i < len(parts); i++ {
		if parts[i] == "4" {
			return true
		}
	}
	return false
}

// DefaultDA1Reply returns the cached DA1 reply from the real outer terminal,
// or a safe VT220 fallback (advertising Sixel attribute 4 when Caps.Sixel is enabled).
func (t *Terminal) DefaultDA1Reply() string {
	if t.CachedDA1 != "" {
		return t.CachedDA1
	}
	if t.Caps.Sixel {
		return "\x1b[?62;4;22c"
	}
	return "\x1b[?62;22c"
}

func findOscEndLen(s string) (int, int) {
	for i := 0; i < len(s); i++ {
		if s[i] == 0x07 {
			return i, 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i, 2
		}
	}
	return -1, 0
}

func (t *Terminal) resetAll() {
	rows, cols := t.Main.Rows, t.Main.Cols
	t.Main.reset(rows, cols)
	t.Alt.reset(rows, cols)
	t.InAltScreen = false
	t.Style = Style{}
	t.AutoWrap = true
	t.OriginMode = false
	t.CursorVisible = true
	t.CursorBlink = false
	t.AppCursorKeys = false
	t.AppKeypad = false
	t.InsertMode = false
	t.AutoNewline = false
	t.BracketedPaste = false
	t.FocusEvents = false
	t.SyncOutput = false
	t.MouseMode = 0
	t.MouseEncoding = 0
	t.CursorStyle = 0
	t.ModifyOtherKeys = 0
	t.SixelDisplayMode = false
	t.SixelPrivateColors = false
	t.SixelCursorRight = false
	t.CharsetG0 = 'B'
	t.CharsetG1 = 'B'
	t.ActiveCharset = 0
	t.lastRune = 0
	if t.Graphics != nil {
		t.Graphics.reset()
	}
}

func (t *Terminal) softReset() {
	s := t.Active()
	t.CursorVisible = true
	t.OriginMode = false
	t.AutoWrap = true
	t.InsertMode = false
	t.AppCursorKeys = false
	t.AppKeypad = false
	t.Style = Style{}
	s.ScrollTop = 0
	s.ScrollBottom = s.Rows - 1
	s.Saved = SavedCursor{}
	s.PendingWrap = false
}

func (t *Terminal) reply(s string) {
	if t.OnQueryReply != nil {
		t.OnQueryReply([]byte(s))
	}
}

func (t *Terminal) currentCharset() byte {
	if t.ActiveCharset == 1 {
		return t.CharsetG1
	}
	return t.CharsetG0
}

// DEC Special Graphics character set (box drawing, used by ncurses/dialog/etc.)
var decSpecialGraphics = map[rune]rune{
	'`': '◆', 'a': '▒', 'b': '␉', 'c': '␌', 'd': '␍', 'e': '␊', 'f': '°',
	'g': '±', 'h': '␤', 'i': '␋', 'j': '┘', 'k': '┐', 'l': '┌', 'm': '└',
	'n': '┼', 'o': '⎺', 'p': '⎻', 'q': '─', 'r': '⎼', 's': '⎽', 't': '├',
	'u': '┤', 'v': '┴', 'w': '┬', 'x': '│', 'y': '≤', 'z': '≥', '{': 'π',
	'|': '≠', '}': '£', '~': '·',
}

func (t *Terminal) printRune(r rune) {
	if t.currentCharset() == '0' {
		if mapped, ok := decSpecialGraphics[r]; ok {
			r = mapped
		}
	}

	s := t.Active()
	w := runewidth.RuneWidth(r)

	// Zero-width combining characters / variation selectors / ZWJ attach to previous cell.
	if w == 0 {
		// Skip non-combining format/control junk like NUL/BOM.
		if r == 0 || r == '\uFEFF' {
			return
		}
		targetRow := s.CursorRow
		targetCol := s.CursorCol
		if !s.PendingWrap {
			if targetCol == 0 {
				return
			}
			targetCol--
		}
		if targetRow >= 0 && targetRow < s.Rows && targetCol >= 0 && targetCol < s.Cols {
			if s.Lines[targetRow].Cells[targetCol].Width == 0 && targetCol > 0 {
				targetCol--
			}
			cell := &s.Lines[targetRow].Cells[targetCol]
			if len(cell.Extra) < 32 {
				var buf [4]byte
				n := utf8.EncodeRune(buf[:], r)
				cell.Extra += string(buf[:n])
			}
		}
		return
	}

	t.lastRune = r
	if w > 2 {
		w = 2
	}
	if w == 2 && s.Cols < 2 {
		w = 1
	}

	// Execute pending wrap before placing the new glyph.
	if s.PendingWrap {
		if t.AutoWrap {
			s.Lines[s.CursorRow].Wrapped = true
			s.CursorCol = 0
			t.index()
		}
		s.PendingWrap = false
	}

	// If a wide char doesn't fit in the final column, wrap early.
	if w == 2 && s.CursorCol == s.Cols-1 {
		if t.AutoWrap {
			s.clearWideOverlap(s.CursorRow, s.CursorCol, t.Style.Bg)
			s.Lines[s.CursorRow].Cells[s.CursorCol] = BlankCell(t.Style.Bg, 0)
			s.Lines[s.CursorRow].Wrapped = true
			s.CursorCol = 0
			t.index()
		} else {
			return
		}
	}

	// Handle Insert Mode (IRM): shift existing cells right.
	if t.InsertMode {
		row := &s.Lines[s.CursorRow]
		if s.CursorCol+w < s.Cols {
			copy(row.Cells[s.CursorCol+w:], row.Cells[s.CursorCol:s.Cols-w])
		}
		if row.Cells[s.Cols-1].Width == 2 {
			row.Cells[s.Cols-1] = BlankCell(t.Style.Bg, 0)
		}
	}

	// Clear any overwritten wide-character halves.
	s.clearWideOverlap(s.CursorRow, s.CursorCol, t.Style.Bg)
	if w == 2 && s.CursorCol+1 < s.Cols {
		s.clearWideOverlap(s.CursorRow, s.CursorCol+1, t.Style.Bg)
	}

	row := &s.Lines[s.CursorRow]
	row.Cells[s.CursorCol] = Cell{
		Rune:  r,
		Width: uint8(w),
		Style: t.Style,
	}
	if w == 2 && s.CursorCol+1 < s.Cols {
		row.Cells[s.CursorCol+1] = Cell{
			Rune:  0,
			Width: 0,
			Style: t.Style,
		}
	}

	if s.CursorCol+w >= s.Cols {
		s.CursorCol = s.Cols - 1
		if t.AutoWrap {
			s.PendingWrap = true
		}
	} else {
		s.CursorCol += w
	}
}

func (t *Terminal) execute(b byte) {
	s := t.Active()
	switch b {
	case 0x07: // BEL
		t.BellCount++
	case 0x08: // BS
		s.PendingWrap = false
		if s.CursorCol > 0 {
			s.CursorCol--
		}
	case 0x09: // HT (Tab)
		s.PendingWrap = false
		col := s.CursorCol + 1
		for col < s.Cols-1 && !s.TabStops[col] {
			col++
		}
		if col >= s.Cols {
			col = s.Cols - 1
		}
		s.CursorCol = col
	case 0x0A, 0x0B, 0x0C: // LF, VT, FF
		s.PendingWrap = false
		s.Lines[s.CursorRow].Wrapped = false
		t.index()
		if t.AutoNewline {
			s.CursorCol = 0
		}
	case 0x0D: // CR
		s.PendingWrap = false
		s.CursorCol = 0
	case 0x0E: // SO (Shift Out -> G1)
		t.ActiveCharset = 1
	case 0x0F: // SI (Shift In -> G0)
		t.ActiveCharset = 0
	}
}

// index moves cursor down one line, scrolling within scroll region if at ScrollBottom.
func (t *Terminal) index() {
	s := t.Active()
	if s.CursorRow == s.ScrollBottom {
		s.scrollUp(s.ScrollTop, s.ScrollBottom, 1, t.Style.Bg)
	} else if s.CursorRow < s.Rows-1 {
		s.CursorRow++
	}
}

// reverseIndex moves cursor up one line, scrolling down if at ScrollTop.
func (t *Terminal) reverseIndex() {
	s := t.Active()
	if s.CursorRow == s.ScrollTop {
		s.scrollDown(s.ScrollTop, s.ScrollBottom, 1, t.Style.Bg)
	} else if s.CursorRow > 0 {
		s.CursorRow--
	}
}

func (t *Terminal) saveCursor() {
	s := t.Active()
	s.Saved = SavedCursor{
		Valid:         true,
		Row:           s.CursorRow,
		Col:           s.CursorCol,
		Style:         t.Style,
		OriginMode:    t.OriginMode,
		AutoWrap:      t.AutoWrap,
		CharsetG0:     t.CharsetG0,
		CharsetG1:     t.CharsetG1,
		ActiveCharset: t.ActiveCharset,
	}
}

func (t *Terminal) restoreCursor() {
	s := t.Active()
	if !s.Saved.Valid {
		s.CursorRow = 0
		s.CursorCol = 0
		s.PendingWrap = false
		return
	}
	s.CursorRow = clamp(s.Saved.Row, 0, s.Rows-1)
	s.CursorCol = clamp(s.Saved.Col, 0, s.Cols-1)
	s.PendingWrap = false
	t.Style = s.Saved.Style
	t.OriginMode = s.Saved.OriginMode
	t.AutoWrap = s.Saved.AutoWrap
	t.CharsetG0 = s.Saved.CharsetG0
	t.CharsetG1 = s.Saved.CharsetG1
	t.ActiveCharset = s.Saved.ActiveCharset
}

func (t *Terminal) escDispatch(intermediates []byte, final byte) {
	s := t.Active()
	if len(intermediates) == 0 {
		switch final {
		case '7': // DECSC
			t.saveCursor()
		case '8': // DECRC
			t.restoreCursor()
		case 'D': // IND
			s.PendingWrap = false
			t.index()
		case 'E': // NEL
			s.PendingWrap = false
			s.Lines[s.CursorRow].Wrapped = false
			s.CursorCol = 0
			t.index()
		case 'H': // HTS
			if s.CursorCol >= 0 && s.CursorCol < len(s.TabStops) {
				s.TabStops[s.CursorCol] = true
			}
		case 'M': // RI
			s.PendingWrap = false
			t.reverseIndex()
		case 'c': // RIS (Full Reset)
			t.resetAll()
		case '=': // DECKPAM
			t.AppKeypad = true
		case '>': // DECKPNM
			t.AppKeypad = false
		}
		return
	}

	switch intermediates[0] {
	case '(':
		t.CharsetG0 = final
	case ')':
		t.CharsetG1 = final
	case '#':
		if final == '8' { // DECALN (fill screen with 'E')
			for r := 0; r < s.Rows; r++ {
				s.Lines[r].Wrapped = false
				for c := 0; c < s.Cols; c++ {
					s.Lines[r].Cells[c] = Cell{Rune: 'E', Width: 1}
				}
			}
			s.CursorRow = 0
			s.CursorCol = 0
			s.PendingWrap = false
		}
	}
}

func (t *Terminal) csiDispatch(private byte, intermediates []byte, params *CSIParams, final byte) {
	s := t.Active()

	// Kitty keyboard protocol: CSI > flags u, CSI < count u, CSI = flags ; mode u, CSI ? u
	if final == 'u' && len(intermediates) == 0 && private != 0 {
		t.handleKittyKeyboard(private, params)
		return
	}

	// Private DEC sequences (CSI ? ...)
	if private == '?' {
		if len(intermediates) == 1 && intermediates[0] == '$' && final == 'p' {
			// DECRQM: query DEC private mode
			mode := params.Get(0, 0)
			status := t.queryDECMode(mode)
			t.reply(fmt.Sprintf("\x1b[?%d;%d$y", mode, status))
			return
		}
		switch final {
		case 'h':
			for i := 0; i < params.Len(); i++ {
				t.setDECMode(params.Get(i, 0), true)
			}
		case 'l':
			for i := 0; i < params.Len(); i++ {
				t.setDECMode(params.Get(i, 0), false)
			}
		case 'J': // DECSED
			t.eraseInDisplay(params.Get(0, 0))
		case 'K': // DECSEL
			t.eraseInLine(params.Get(0, 0))
		case 'n': // DECDSR
			if params.Get(0, 0) == 6 {
				row := s.CursorRow + 1
				if t.OriginMode {
					row = s.CursorRow - s.ScrollTop + 1
				}
				t.reply(fmt.Sprintf("\x1b[?%d;%dR", row, s.CursorCol+1))
			}
		case 'S': // XTSMGRAPHICS: CSI ? Pi ; Pa ; Pv S
			pi := params.Get(0, 0)
			pa := params.Get(1, 0)
			switch pi {
			case 1: // Number of color registers
				if !t.Caps.Sixel {
					t.reply("\x1b[?1;3S")
					return
				}
				switch pa {
				case 1, 2, 4:
					t.reply("\x1b[?1;0;1024S")
				case 3:
					pv := clamp(params.Get(2, 256), 16, 1024)
					t.reply(fmt.Sprintf("\x1b[?1;0;%dS", pv))
				default:
					t.reply("\x1b[?1;2S")
				}
			case 2: // Sixel graphics geometry
				if !t.Caps.Sixel {
					t.reply("\x1b[?2;3S")
					return
				}
				switch pa {
				case 1, 2, 3, 4:
					t.reply(fmt.Sprintf("\x1b[?2;0;%d;%dS", t.WindowWidthPx(), t.WindowHeightPx()))
				default:
					t.reply("\x1b[?2;2S")
				}
			default:
				t.reply(fmt.Sprintf("\x1b[?%d;1S", pi))
			}
		}
		return
	}

	// Private '>' sequences (Secondary DA, modifyOtherKeys, XTVERSION)
	if private == '>' {
		switch final {
		case 'c': // DA2
			if t.CachedDA2 != "" {
				t.reply(t.CachedDA2)
			} else {
				t.reply("\x1b[>1;10;0c")
			}
		case 'm': // XTMODKEYS (modifyOtherKeys)
			if params.Get(0, 0) == 4 {
				t.ModifyOtherKeys = params.Get(1, 0)
			}
		case 'q': // XTVERSION
			if t.CachedXTVersion != "" {
				t.reply(t.CachedXTVersion)
			} else {
				t.reply("\x1bP>|mplex(0.1)\x1b\\")
			}
		}
		return
	}

	if private != 0 {
		return
	}

	// Sequences with intermediates
	if len(intermediates) > 0 {
		switch {
		case intermediates[0] == ' ' && final == 'q': // DECSCUSR (Cursor style)
			style := params.Get(0, 0)
			if style >= 0 && style <= 6 {
				t.CursorStyle = style
			}
		case intermediates[0] == '!' && final == 'p': // DECSTR (Soft reset)
			t.softReset()
		}
		return
	}

	// Standard ECMA-48 / VT100 CSI sequences
	switch final {
	case '@': // ICH - Insert Blank Characters
		n := params.GetPos(0, 1)
		t.insertChars(n)
	case 'A': // CUU - Cursor Up
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		top := 0
		if s.CursorRow >= s.ScrollTop {
			top = s.ScrollTop
		}
		s.CursorRow = clamp(s.CursorRow-n, top, s.Rows-1)
	case 'B', 'e': // CUD / VPR - Cursor Down
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		bot := s.Rows - 1
		if s.CursorRow <= s.ScrollBottom {
			bot = s.ScrollBottom
		}
		s.CursorRow = clamp(s.CursorRow+n, 0, bot)
	case 'C', 'a': // CUF / HPR - Cursor Forward
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		s.CursorCol = clamp(s.CursorCol+n, 0, s.Cols-1)
	case 'D': // CUB - Cursor Backward
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		s.CursorCol = clamp(s.CursorCol-n, 0, s.Cols-1)
	case 'E': // CNL - Cursor Next Line
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		s.CursorCol = 0
		s.CursorRow = clamp(s.CursorRow+n, 0, s.Rows-1)
	case 'F': // CPL - Cursor Previous Line
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		s.CursorCol = 0
		s.CursorRow = clamp(s.CursorRow-n, 0, s.Rows-1)
	case 'G', '`': // CHA / HPA - Cursor Horizontal Absolute
		col := params.GetPos(0, 1) - 1
		s.PendingWrap = false
		s.CursorCol = clamp(col, 0, s.Cols-1)
	case 'H', 'f': // CUP / HVP - Cursor Position
		row := params.GetPos(0, 1) - 1
		col := params.GetPos(1, 1) - 1
		t.moveCursorAbs(row, col)
	case 'I': // CHT - Cursor Forward Tabulation
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		for i := 0; i < n; i++ {
			col := s.CursorCol + 1
			for col < s.Cols-1 && !s.TabStops[col] {
				col++
			}
			s.CursorCol = clamp(col, 0, s.Cols-1)
		}
	case 'J': // ED - Erase in Display
		t.eraseInDisplay(params.Get(0, 0))
	case 'K': // EL - Erase in Line
		t.eraseInLine(params.Get(0, 0))
	case 'L': // IL - Insert Lines
		n := params.GetPos(0, 1)
		if s.CursorRow >= s.ScrollTop && s.CursorRow <= s.ScrollBottom {
			s.PendingWrap = false
			s.CursorCol = 0
			s.scrollDown(s.CursorRow, s.ScrollBottom, n, t.Style.Bg)
		}
	case 'M': // DL - Delete Lines
		n := params.GetPos(0, 1)
		if s.CursorRow >= s.ScrollTop && s.CursorRow <= s.ScrollBottom {
			s.PendingWrap = false
			s.CursorCol = 0
			s.scrollUp(s.CursorRow, s.ScrollBottom, n, t.Style.Bg)
		}
	case 'P': // DCH - Delete Characters
		n := params.GetPos(0, 1)
		t.deleteChars(n)
	case 'S': // SU - Scroll Up
		n := params.GetPos(0, 1)
		s.scrollUp(s.ScrollTop, s.ScrollBottom, n, t.Style.Bg)
	case 'T': // SD - Scroll Down
		if params.Len() <= 1 {
			n := params.GetPos(0, 1)
			s.scrollDown(s.ScrollTop, s.ScrollBottom, n, t.Style.Bg)
		}
	case 'X': // ECH - Erase Characters
		n := params.GetPos(0, 1)
		t.eraseChars(n)
	case 'Z': // CBT - Cursor Backward Tabulation
		n := params.GetPos(0, 1)
		s.PendingWrap = false
		for i := 0; i < n; i++ {
			col := s.CursorCol - 1
			for col > 0 && !s.TabStops[col] {
				col--
			}
			s.CursorCol = clamp(col, 0, s.Cols-1)
		}
	case 'b': // REP - Repeat Preceding Graphic Character
		if t.lastRune != 0 {
			n := params.GetPos(0, 1)
			if n > s.Cols*s.Rows {
				n = s.Cols * s.Rows
			}
			r := t.lastRune
			for i := 0; i < n; i++ {
				t.printRune(r)
			}
		}
	case 'c': // DA1 - Primary Device Attributes
		if params.Get(0, 0) == 0 {
			if t.OnQueryReply != nil {
				t.PendingDA1 = false
				t.reply(t.DefaultDA1Reply())
			} else {
				t.PendingDA1 = true
			}
		}
	case 'd': // VPA - Vertical Line Position Absolute
		row := params.GetPos(0, 1) - 1
		s.PendingWrap = false
		if t.OriginMode {
			s.CursorRow = clamp(s.ScrollTop+row, s.ScrollTop, s.ScrollBottom)
		} else {
			s.CursorRow = clamp(row, 0, s.Rows-1)
		}
	case 'g': // TBC - Tab Clear
		switch params.Get(0, 0) {
		case 0:
			if s.CursorCol >= 0 && s.CursorCol < len(s.TabStops) {
				s.TabStops[s.CursorCol] = false
			}
		case 3:
			for i := range s.TabStops {
				s.TabStops[i] = false
			}
		}
	case 'h': // SM - Set ANSI Mode
		for i := 0; i < params.Len(); i++ {
			t.setANSIMode(params.Get(i, 0), true)
		}
	case 'l': // RM - Reset ANSI Mode
		for i := 0; i < params.Len(); i++ {
			t.setANSIMode(params.Get(i, 0), false)
		}
	case 'm': // SGR - Select Graphic Rendition
		t.applySGR(params)
	case 'n': // DSR - Device Status Report
		switch params.Get(0, 0) {
		case 5:
			t.reply("\x1b[0n")
		case 6:
			row := s.CursorRow + 1
			if t.OriginMode {
				row = s.CursorRow - s.ScrollTop + 1
			}
			t.reply(fmt.Sprintf("\x1b[%d;%dR", row, s.CursorCol+1))
		}
	case 'r': // DECSTBM - Set Top and Bottom Margins
		top := params.GetPos(0, 1) - 1
		bot := params.GetPos(1, s.Rows) - 1
		if top < 0 {
			top = 0
		}
		if bot >= s.Rows {
			bot = s.Rows - 1
		}
		if top < bot {
			s.ScrollTop = top
			s.ScrollBottom = bot
			t.moveCursorAbs(0, 0)
		}
	case 's': // SCOSC - Save Cursor Position
		if params.Len() == 0 {
			t.saveCursor()
		}
	case 't': // XTWINOPS - Window / Cell size queries
		switch params.Get(0, 0) {
		case 14: // Report text area size in pixels
			t.reply(fmt.Sprintf("\x1b[4;%d;%dt", t.WindowHeightPx(), t.WindowWidthPx()))
		case 16: // Report character cell size in pixels
			t.reply(fmt.Sprintf("\x1b[6;%d;%dt", t.CellHeightPx(), t.CellWidthPx()))
		case 18: // Report text area size in characters
			t.reply(fmt.Sprintf("\x1b[8;%d;%dt", t.Main.Rows, t.Main.Cols))
		}
	case 'u': // SCORC - Restore Cursor Position (no private prefix)
		t.restoreCursor()
	}
}

func (t *Terminal) moveCursorAbs(row, col int) {
	s := t.Active()
	s.PendingWrap = false
	if t.OriginMode {
		s.CursorRow = clamp(s.ScrollTop+row, s.ScrollTop, s.ScrollBottom)
	} else {
		s.CursorRow = clamp(row, 0, s.Rows-1)
	}
	s.CursorCol = clamp(col, 0, s.Cols-1)
}

func (t *Terminal) insertChars(n int) {
	s := t.Active()
	s.PendingWrap = false
	row := &s.Lines[s.CursorRow]
	row.Wrapped = false
	if n > s.Cols-s.CursorCol {
		n = s.Cols - s.CursorCol
	}
	s.clearWideOverlap(s.CursorRow, s.CursorCol, t.Style.Bg)
	copy(row.Cells[s.CursorCol+n:], row.Cells[s.CursorCol:s.Cols-n])
	blank := BlankCell(t.Style.Bg, 0)
	for c := s.CursorCol; c < s.CursorCol+n; c++ {
		row.Cells[c] = blank
	}
	if row.Cells[s.Cols-1].Width == 2 {
		row.Cells[s.Cols-1] = blank
	}
}

func (t *Terminal) deleteChars(n int) {
	s := t.Active()
	s.PendingWrap = false
	row := &s.Lines[s.CursorRow]
	row.Wrapped = false
	if n > s.Cols-s.CursorCol {
		n = s.Cols - s.CursorCol
	}
	s.clearWideOverlap(s.CursorRow, s.CursorCol, t.Style.Bg)
	if s.CursorCol+n < s.Cols {
		s.clearWideOverlap(s.CursorRow, s.CursorCol+n, t.Style.Bg)
	}
	copy(row.Cells[s.CursorCol:], row.Cells[s.CursorCol+n:])
	blank := BlankCell(t.Style.Bg, 0)
	for c := s.Cols - n; c < s.Cols; c++ {
		row.Cells[c] = blank
	}
}

func (t *Terminal) eraseChars(n int) {
	s := t.Active()
	s.PendingWrap = false
	row := &s.Lines[s.CursorRow]
	end := s.CursorCol + n
	if end > s.Cols {
		end = s.Cols
	}
	blank := BlankCell(t.Style.Bg, 0)
	for c := s.CursorCol; c < end; c++ {
		s.clearWideOverlap(s.CursorRow, c, t.Style.Bg)
		row.Cells[c] = blank
	}
}

func (t *Terminal) eraseInLine(mode int) {
	s := t.Active()
	s.PendingWrap = false
	row := &s.Lines[s.CursorRow]
	blank := BlankCell(t.Style.Bg, 0)
	switch mode {
	case 0: // Cursor to end of line
		row.Wrapped = false
		s.clearWideOverlap(s.CursorRow, s.CursorCol, t.Style.Bg)
		for c := s.CursorCol; c < s.Cols; c++ {
			row.Cells[c] = blank
		}
	case 1: // Start of line to cursor (inclusive)
		s.clearWideOverlap(s.CursorRow, s.CursorCol, t.Style.Bg)
		for c := 0; c <= s.CursorCol && c < s.Cols; c++ {
			row.Cells[c] = blank
		}
	case 2: // Entire line
		row.Wrapped = false
		for c := 0; c < s.Cols; c++ {
			row.Cells[c] = blank
		}
	}
}

func (t *Terminal) eraseInDisplay(mode int) {
	s := t.Active()
	s.PendingWrap = false
	visTop := s.BaseLine + int64(len(s.Scrollback))
	erasedGraphics := false
	switch mode {
	case 0: // Cursor to end of display
		t.eraseInLine(0)
		for r := s.CursorRow + 1; r < s.Rows; r++ {
			s.Lines[r] = makeBlankLine(s.Cols, t.Style.Bg, 0)
		}
		startRow := s.CursorRow
		if s.CursorCol > 0 {
			startRow++
		}
		if startRow < s.Rows {
			erasedGraphics = s.Graphics.eraseRange(visTop+int64(startRow), visTop+int64(s.Rows-1))
		}
	case 1: // Start of display to cursor
		for r := 0; r < s.CursorRow; r++ {
			s.Lines[r] = makeBlankLine(s.Cols, t.Style.Bg, 0)
		}
		t.eraseInLine(1)
		if s.CursorRow >= 0 {
			erasedGraphics = s.Graphics.eraseRange(visTop, visTop+int64(s.CursorRow))
		}
	case 2: // Entire visible display
		for r := 0; r < s.Rows; r++ {
			s.Lines[r] = makeBlankLine(s.Cols, t.Style.Bg, 0)
		}
		erasedGraphics = s.Graphics.eraseRange(visTop, visTop+int64(s.Rows-1))
	case 3: // Clear scrollback buffer (xterm CSI 3 J)
		s.BaseLine += int64(len(s.Scrollback))
		s.Scrollback = s.Scrollback[:0]
		erasedGraphics = s.Graphics.pruneBefore(s.BaseLine)
	}
	if erasedGraphics {
		t.pruneOrphanedAnonKittyImages()
	}
}

func (t *Terminal) setANSIMode(mode int, enabled bool) {
	switch mode {
	case 4:
		t.InsertMode = enabled
	case 20:
		t.AutoNewline = enabled
	}
}

func (t *Terminal) setDECMode(mode int, enabled bool) {
	switch mode {
	case 1:
		t.AppCursorKeys = enabled
	case 6:
		t.OriginMode = enabled
		t.moveCursorAbs(0, 0)
	case 7:
		t.AutoWrap = enabled
	case 12:
		t.CursorBlink = enabled
	case 25:
		t.CursorVisible = enabled
	case 47, 1047:
		if enabled && !t.InAltScreen {
			t.InAltScreen = true
			t.Alt.reset(t.Main.Rows, t.Main.Cols)
		} else if !enabled && t.InAltScreen {
			t.InAltScreen = false
			t.Alt.Graphics.clear()
			t.pruneOrphanedAnonKittyImages()
		}
	case 80:
		t.SixelDisplayMode = enabled
	case 1048:
		if enabled {
			t.saveCursor()
		} else {
			t.restoreCursor()
		}
	case 1049:
		if enabled {
			if !t.InAltScreen {
				t.saveCursor()
				t.InAltScreen = true
				t.Alt.reset(t.Main.Rows, t.Main.Cols)
			}
		} else {
			if t.InAltScreen {
				t.InAltScreen = false
				t.Alt.Graphics.clear()
				t.pruneOrphanedAnonKittyImages()
				t.restoreCursor()
			}
		}
	case 1000, 1002, 1003:
		if enabled {
			t.MouseMode = mode
		} else if t.MouseMode == mode {
			t.MouseMode = 0
		}
	case 1004:
		t.FocusEvents = enabled
	case 1005, 1006, 1015, 1016:
		if enabled {
			t.MouseEncoding = mode
		} else if t.MouseEncoding == mode {
			t.MouseEncoding = 0
		}
	case 1070:
		t.SixelPrivateColors = enabled
	case 2004:
		t.BracketedPaste = enabled
	case 2026:
		t.SyncOutput = enabled
	case 8452:
		t.SixelCursorRight = enabled
	}
}

func (t *Terminal) queryDECMode(mode int) int {
	// DECRPM status: 0 = not recognized, 1 = set, 2 = reset
	boolStatus := func(b bool) int {
		if b {
			return 1
		}
		return 2
	}
	switch mode {
	case 1:
		return boolStatus(t.AppCursorKeys)
	case 6:
		return boolStatus(t.OriginMode)
	case 7:
		return boolStatus(t.AutoWrap)
	case 12:
		return boolStatus(t.CursorBlink)
	case 25:
		return boolStatus(t.CursorVisible)
	case 47, 1047, 1049:
		return boolStatus(t.InAltScreen)
	case 80:
		return boolStatus(t.SixelDisplayMode)
	case 1000, 1002, 1003:
		return boolStatus(t.MouseMode == mode)
	case 1004:
		return boolStatus(t.FocusEvents)
	case 1005, 1006, 1015, 1016:
		return boolStatus(t.MouseEncoding == mode)
	case 1070:
		return boolStatus(t.SixelPrivateColors)
	case 2004:
		return boolStatus(t.BracketedPaste)
	case 2026:
		return boolStatus(t.SyncOutput)
	case 8452:
		return boolStatus(t.SixelCursorRight)
	default:
		return 0
	}
}

func (t *Terminal) handleKittyKeyboard(private byte, params *CSIParams) {
	s := t.Active()
	switch private {
	case '?': // Query current flags
		var cur uint32
		if len(s.KittyStack) > 0 {
			cur = s.KittyStack[len(s.KittyStack)-1]
		}
		t.reply(fmt.Sprintf("\x1b[?%du", cur))
	case '>': // Push flags onto stack
		flags := uint32(params.Get(0, 0))
		if len(s.KittyStack) < 64 {
			s.KittyStack = append(s.KittyStack, flags)
		} else {
			// Per Kitty spec, if stack is full, evict oldest entry.
			copy(s.KittyStack, s.KittyStack[1:])
			s.KittyStack[len(s.KittyStack)-1] = flags
		}
	case '<': // Pop n entries from stack
		n := params.GetPos(0, 1)
		if n >= len(s.KittyStack) {
			s.KittyStack = s.KittyStack[:0]
		} else {
			s.KittyStack = s.KittyStack[:len(s.KittyStack)-n]
		}
	case '=': // Set/modify current flags: CSI = flags ; mode u
		flags := uint32(params.Get(0, 0))
		mode := params.Get(1, 1) // 1=replace, 2=OR, 3=AND-NOT
		if len(s.KittyStack) == 0 {
			s.KittyStack = append(s.KittyStack, 0)
		}
		top := &s.KittyStack[len(s.KittyStack)-1]
		switch mode {
		case 1:
			*top = flags
		case 2:
			*top |= flags
		case 3:
			*top &^= flags
		}
	}
}

func (t *Terminal) applySGR(params *CSIParams) {
	if params.Len() == 0 {
		// Preserve active OSC 8 hyperlink across SGR 0!
		hl := t.Style.HyperlinkID
		t.Style = Style{HyperlinkID: hl}
		return
	}

	for i := 0; i < params.Len(); i++ {
		code := params.Get(i, 0)
		switch code {
		case 0:
			hl := t.Style.HyperlinkID
			t.Style = Style{HyperlinkID: hl}
		case 1:
			t.Style.Attrs |= AttrBold
		case 2:
			t.Style.Attrs |= AttrFaint
		case 3:
			t.Style.Attrs |= AttrItalic
		case 4:
			if params.SubLen(i) >= 2 {
				sub := params.Sub(i, 1, 1)
				if sub >= 0 && sub <= 5 {
					t.Style.Underline = uint8(sub)
				}
			} else {
				t.Style.Underline = UnderlineSingle
			}
		case 5, 6:
			t.Style.Attrs |= AttrBlink
		case 7:
			t.Style.Attrs |= AttrReverse
		case 8:
			t.Style.Attrs |= AttrHidden
		case 9:
			t.Style.Attrs |= AttrStrike
		case 21:
			t.Style.Underline = UnderlineDouble
		case 22:
			t.Style.Attrs &^= AttrBold | AttrFaint
		case 23:
			t.Style.Attrs &^= AttrItalic
		case 24:
			t.Style.Underline = UnderlineNone
		case 25:
			t.Style.Attrs &^= AttrBlink
		case 27:
			t.Style.Attrs &^= AttrReverse
		case 28:
			t.Style.Attrs &^= AttrHidden
		case 29:
			t.Style.Attrs &^= AttrStrike
		case 30, 31, 32, 33, 34, 35, 36, 37:
			t.Style.Fg = Color{Kind: ColorIndexed, Index: uint8(code - 30)}
		case 38:
			if c, consumed, ok := parseExtendedColor(params, i); ok {
				t.Style.Fg = c
				i += consumed
			}
		case 39:
			t.Style.Fg = Color{}
		case 40, 41, 42, 43, 44, 45, 46, 47:
			t.Style.Bg = Color{Kind: ColorIndexed, Index: uint8(code - 40)}
		case 48:
			if c, consumed, ok := parseExtendedColor(params, i); ok {
				t.Style.Bg = c
				i += consumed
			}
		case 49:
			t.Style.Bg = Color{}
		case 53:
			t.Style.Attrs |= AttrOverline
		case 55:
			t.Style.Attrs &^= AttrOverline
		case 58:
			if c, consumed, ok := parseExtendedColor(params, i); ok {
				t.Style.UnderlineColor = c
				i += consumed
			}
		case 59:
			t.Style.UnderlineColor = Color{}
		case 90, 91, 92, 93, 94, 95, 96, 97:
			t.Style.Fg = Color{Kind: ColorIndexed, Index: uint8(code - 90 + 8)}
		case 100, 101, 102, 103, 104, 105, 106, 107:
			t.Style.Bg = Color{Kind: ColorIndexed, Index: uint8(code - 100 + 8)}
		}
	}
}

func parseExtendedColor(params *CSIParams, i int) (Color, int, bool) {
	// Colon-separated subparams: 38:5:idx or 38:2:cs:r:g:b or 38:2:r:g:b
	if params.SubLen(i) >= 2 {
		mode := params.Sub(i, 1, -1)
		switch mode {
		case 5:
			if params.SubLen(i) >= 3 {
				idx := clamp(params.Sub(i, 2, 0), 0, 255)
				return Color{Kind: ColorIndexed, Index: uint8(idx)}, 0, true
			}
		case 2:
			if params.SubLen(i) >= 6 {
				r := clamp(params.Sub(i, 3, 0), 0, 255)
				g := clamp(params.Sub(i, 4, 0), 0, 255)
				b := clamp(params.Sub(i, 5, 0), 0, 255)
				return Color{Kind: ColorRGB, R: uint8(r), G: uint8(g), B: uint8(b)}, 0, true
			}
			if params.SubLen(i) == 5 {
				r := clamp(params.Sub(i, 2, 0), 0, 255)
				g := clamp(params.Sub(i, 3, 0), 0, 255)
				b := clamp(params.Sub(i, 4, 0), 0, 255)
				return Color{Kind: ColorRGB, R: uint8(r), G: uint8(g), B: uint8(b)}, 0, true
			}
		}
		return Color{}, 0, false
	}

	// Semicolon-separated: 38;5;idx or 38;2;r;g;b
	if i+1 >= params.Len() {
		return Color{}, 0, false
	}
	mode := params.Get(i+1, -1)
	switch mode {
	case 5:
		if i+2 < params.Len() {
			idx := clamp(params.Get(i+2, 0), 0, 255)
			return Color{Kind: ColorIndexed, Index: uint8(idx)}, 2, true
		}
	case 2:
		if i+4 < params.Len() {
			r := clamp(params.Get(i+2, 0), 0, 255)
			g := clamp(params.Get(i+3, 0), 0, 255)
			b := clamp(params.Get(i+4, 0), 0, 255)
			return Color{Kind: ColorRGB, R: uint8(r), G: uint8(g), B: uint8(b)}, 4, true
		}
	}
	return Color{}, 0, false
}

func (t *Terminal) oscDispatch(data []byte) {
	s := string(data)
	sep := strings.IndexByte(s, ';')
	if sep < 0 {
		return
	}
	code, err := strconv.Atoi(s[:sep])
	if err != nil {
		return
	}
	rest := s[sep+1:]

	switch code {
	case 0: // Window + Icon title
		title := decodeUTF8Title(rest)
		t.Title = title
		t.IconTitle = title
	case 1: // Icon title
		t.IconTitle = decodeUTF8Title(rest)
	case 2: // Window title
		t.Title = decodeUTF8Title(rest)
	case 7: // Current working directory (file://host/path)
		if u, err := url.Parse(rest); err == nil && u.Scheme == "file" && u.Path != "" {
			if decoded, err := url.PathUnescape(u.Path); err == nil {
				t.Cwd = decoded
			} else {
				t.Cwd = u.Path
			}
		}
	case 8: // Hyperlink: OSC 8 ; params ; uri ST
		if sep2 := strings.IndexByte(rest, ';'); sep2 >= 0 {
			params := rest[:sep2]
			uri := rest[sep2+1:]
			t.Style.HyperlinkID = t.Links.Intern(params, uri)
		}
	case 10: // Foreground color query
		if rest == "?" {
			val := t.CachedOSC10
			if val == "" {
				val = "rgb:ffff/ffff/ffff"
			}
			t.reply("\x1b]10;" + val + "\x1b\\")
		}
	case 11: // Background color query
		if rest == "?" {
			val := t.CachedOSC11
			if val == "" {
				val = "rgb:0000/0000/0000"
			}
			t.reply("\x1b]11;" + val + "\x1b\\")
		}
	case 52: // Clipboard write (OSC 52 ; selection ; base64 ST) — never forward '?' read queries.
		if semi := strings.IndexByte(rest, ';'); semi >= 0 {
			payload := rest[semi+1:]
			if payload != "?" && t.OnClipboard != nil {
				t.OnClipboard([]byte("\x1b]52;" + rest + "\x1b\\"))
			}
		}
	case 1337: // iTerm2 proprietary sequences (File=, MultipartFile=, FilePart=, FileEnd, ReportCellSize)
		t.handleOSC1337(rest)
	}
}

func decodeUTF8Title(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += sz
	}
	return b.String()
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
