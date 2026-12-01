package vt

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultCellWidthPx   = 10
	defaultCellHeightPx  = 20
	maxSingleImageBytes  = 16 * 1024 * 1024
	maxSessionImageBytes = 32 * 1024 * 1024
	maxReplayImageBytes  = 24 * 1024 * 1024
	kittyChunkRawSize    = 3072 // base64-encodes to exactly 4096 bytes
	kittyAnonIDStart     = 0x40000001
	kittyPlaceholderRune = '\U0010EEEE'
)

// GraphicsCaps describes which terminal image protocols the shadow VT
// advertises when answering capability queries in detached/paused mode.
type GraphicsCaps struct {
	Kitty  bool
	Sixel  bool
	ITerm2 bool
}

// DefaultGraphicsCaps enables Kitty, Sixel, and iTerm2 capability replies by default
// so detached sessions work regardless of which protocol an app chooses.
func DefaultGraphicsCaps() GraphicsCaps {
	return GraphicsCaps{Kitty: true, Sixel: true, ITerm2: true}
}

// DetectGraphicsCaps infers outer terminal image protocol capabilities from
// TERM, TERM_PROGRAM, and optional environment variables. It returns certain=true
// when the terminal emulator was positively identified.
func DetectGraphicsCaps(termName, termProgram string, env []string) (GraphicsCaps, bool) {
	lookup := func(key string) string {
		prefix := key + "="
		val := ""
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				val = strings.TrimPrefix(kv, prefix)
			}
		}
		return val
	}
	if termName == "" {
		termName = lookup("TERM")
	}
	if termProgram == "" {
		termProgram = lookup("TERM_PROGRAM")
	}

	termLower := strings.ToLower(strings.TrimSpace(termName))
	progLower := strings.ToLower(strings.TrimSpace(termProgram))

	switch {
	case progLower == "ghostty" || strings.Contains(termLower, "ghostty") || lookup("GHOSTTY_RESOURCES_DIR") != "":
		return GraphicsCaps{Kitty: true, Sixel: false, ITerm2: false}, true
	case progLower == "kitty" || strings.Contains(termLower, "kitty") || lookup("KITTY_WINDOW_ID") != "":
		return GraphicsCaps{Kitty: true, Sixel: false, ITerm2: false}, true
	case progLower == "wezterm" || strings.Contains(termLower, "wezterm") || lookup("WEZTERM_EXECUTABLE") != "" || lookup("WEZTERM_PANE") != "":
		return GraphicsCaps{Kitty: true, Sixel: true, ITerm2: true}, true
	case progLower == "konsole" || lookup("KONSOLE_VERSION") != "":
		return GraphicsCaps{Kitty: true, Sixel: true, ITerm2: true}, true
	case progLower == "rio" || strings.HasPrefix(termLower, "rio"):
		return GraphicsCaps{Kitty: true, Sixel: true, ITerm2: true}, true
	case progLower == "iterm.app" || lookup("ITERM_SESSION_ID") != "":
		return GraphicsCaps{Kitty: false, Sixel: true, ITerm2: true}, true
	case strings.HasPrefix(termLower, "foot"):
		return GraphicsCaps{Kitty: false, Sixel: true, ITerm2: false}, true
	case progLower == "contour" || strings.HasPrefix(termLower, "contour"):
		return GraphicsCaps{Kitty: false, Sixel: true, ITerm2: false}, true
	case strings.HasPrefix(termLower, "mlterm") || lookup("MLTERM") != "":
		return GraphicsCaps{Kitty: false, Sixel: true, ITerm2: true}, true
	case progLower == "mintty" || lookup("MINTTY_SHORTCUT") != "":
		return GraphicsCaps{Kitty: false, Sixel: true, ITerm2: true}, true
	case progLower == "apple_terminal":
		return GraphicsCaps{Kitty: false, Sixel: false, ITerm2: false}, true
	case progLower == "alacritty" || strings.HasPrefix(termLower, "alacritty"):
		return GraphicsCaps{Kitty: false, Sixel: false, ITerm2: false}, true
	case lookup("XTERM_VERSION") != "":
		return GraphicsCaps{Kitty: false, Sixel: true, ITerm2: false}, true
	default:
		return DefaultGraphicsCaps(), false
	}
}

// KittyFrame stores an additional animation frame (a=f) transmitted for a KittyImage.
type KittyFrame struct {
	RawKeys string // serialized key=value pairs excluding a, m, q, i, I, t
	Data    []byte // decoded raw bytes
}

// KittyImage stores a transmitted Kitty graphics image in the shadow VT.
type KittyImage struct {
	ID         uint32
	Number     uint32 // I=<num>, 0 if none
	Anonymous  bool   // true if neither i nor I was supplied by the client
	Format     int    // 32 (RGBA), 24 (RGB), 100 (PNG)
	Compressed bool   // o=z
	PixelW     int    // s (or decoded PNG width)
	PixelH     int    // v (or decoded PNG height)
	Data       []byte // decoded raw bytes
	Frames     []KittyFrame
	AnimCtrl   string // latest a=a control parameters (excluding a, q, i, I)
	Seq        uint64
}

func (img *KittyImage) byteSize() int64 {
	n := int64(len(img.Data))
	for i := range img.Frames {
		n += int64(len(img.Frames[i].Data))
	}
	return n
}

// KittyPlacement represents one displayed (or virtual/relative) placement of a KittyImage.
type KittyPlacement struct {
	ImageID     uint32
	PlacementID uint32 // p=<id>, 0 = unnamed
	AbsRow      int64  // top anchor row in Screen global line coordinates (BaseLine + idx)
	Col         int    // left anchor col (0-indexed)
	Cols        int    // computed cell width
	Rows        int    // computed cell height
	OrigCols    int    // explicit c= from command (0 if omitted)
	OrigRows    int    // explicit r= from command (0 if omitted)
	SrcX        int    // x=
	SrcY        int    // y=
	SrcW        int    // w=
	SrcH        int    // h=
	CellXOffset int    // X=
	CellYOffset int    // Y=
	ZIndex      int32  // z=
	Virtual     bool   // U=1 (Unicode placeholder virtual placement)
	ParentID    uint32 // P= (relative placement parent image ID)
	ParentPlace uint32 // Q= (relative placement parent placement ID)
	RelH        int32  // H= (relative horizontal cell offset)
	RelV        int32  // V= (relative vertical cell offset)
	Seq         uint64
}

// SixelPlacement represents one inline Sixel graphic on a screen.
type SixelPlacement struct {
	AbsRow int64
	Col    int
	Cols   int
	Rows   int
	PixelW int
	PixelH int
	Params string // DCS parameters before 'q', e.g. "0;1;0"
	Data   []byte // raw Sixel passthrough payload
	Seq    uint64
}

// ITerm2Placement represents one inline OSC 1337 image on a screen.
type ITerm2Placement struct {
	AbsRow     int64
	Col        int
	Cols       int
	Rows       int
	Args       string // original args before ':'
	Base64Data []byte // cleaned ASCII base64 payload
	Seq        uint64
}

// ScreenGraphics holds all image storage and placements anchored to a single Screen (Main or Alt).
// Both Kitty and Ghostty maintain independent Kitty image stores for main and alternate screens.
type ScreenGraphics struct {
	KittyImages     map[uint32]*KittyImage
	KittyByNumber   map[uint32]uint32
	kittyPendingNum []kittyNumAssign
	nextAnonID      uint32
	nextAssignedID  uint32

	Kitty  []KittyPlacement
	Sixel  []SixelPlacement
	ITerm2 []ITerm2Placement
}

func (sg *ScreenGraphics) ensureKittyStore() {
	if sg.KittyImages == nil {
		sg.KittyImages = make(map[uint32]*KittyImage)
	}
	if sg.KittyByNumber == nil {
		sg.KittyByNumber = make(map[uint32]uint32)
	}
	if sg.nextAnonID == 0 {
		sg.nextAnonID = kittyAnonIDStart
	}
	if sg.nextAssignedID == 0 {
		sg.nextAssignedID = 1
	}
}

func (sg *ScreenGraphics) allocAssignedID() uint32 {
	sg.ensureKittyStore()
	for {
		id := sg.nextAssignedID
		if id == 0 || id >= kittyAnonIDStart {
			id = 1
		}
		sg.nextAssignedID = id + 1
		if _, exists := sg.KittyImages[id]; !exists {
			return id
		}
	}
}

func (sg *ScreenGraphics) allocAnonID() uint32 {
	sg.ensureKittyStore()
	for {
		id := sg.nextAnonID
		if id < kittyAnonIDStart || id >= 0x7FFFFFF0 {
			id = kittyAnonIDStart
		}
		sg.nextAnonID = id + 1
		if _, exists := sg.KittyImages[id]; !exists {
			return id
		}
	}
}

func (sg *ScreenGraphics) clear() {
	sg.KittyImages = nil
	sg.KittyByNumber = nil
	sg.kittyPendingNum = nil
	sg.nextAnonID = kittyAnonIDStart
	sg.nextAssignedID = 1
	sg.Kitty = nil
	sg.Sixel = nil
	sg.ITerm2 = nil
}

func (sg *ScreenGraphics) empty() bool {
	return len(sg.KittyImages) == 0 && len(sg.Kitty) == 0 && len(sg.Sixel) == 0 && len(sg.ITerm2) == 0
}

func (sg *ScreenGraphics) byteSize() int64 {
	var total int64
	for _, img := range sg.KittyImages {
		total += img.byteSize()
	}
	for i := range sg.Sixel {
		total += int64(len(sg.Sixel[i].Data))
	}
	for i := range sg.ITerm2 {
		total += int64(len(sg.ITerm2[i].Base64Data))
	}
	return total
}

func (sg *ScreenGraphics) maxAbsRow() (int64, bool) {
	var maxRow int64
	found := false
	update := func(r int64) {
		if !found || r > maxRow {
			maxRow = r
			found = true
		}
	}
	for i := range sg.Kitty {
		p := sg.Kitty[i]
		if p.Virtual || p.ParentID > 0 || p.Rows <= 0 {
			continue
		}
		update(p.AbsRow + int64(p.Rows) - 1)
	}
	for i := range sg.Sixel {
		p := sg.Sixel[i]
		if p.Rows <= 0 {
			continue
		}
		update(p.AbsRow + int64(p.Rows) - 1)
	}
	for i := range sg.ITerm2 {
		p := sg.ITerm2[i]
		if p.Rows <= 0 {
			continue
		}
		update(p.AbsRow + int64(p.Rows) - 1)
	}
	return maxRow, found
}

// pruneBefore removes placements that have scrolled completely above minAbsRow.
func (sg *ScreenGraphics) pruneBefore(minAbsRow int64) bool {
	removed := false
	if len(sg.Kitty) > 0 {
		out := sg.Kitty[:0]
		for _, p := range sg.Kitty {
			if p.Virtual || p.ParentID > 0 {
				out = append(out, p)
				continue
			}
			bottom := p.AbsRow + int64(max(p.Rows, 1)) - 1
			if bottom >= minAbsRow {
				out = append(out, p)
			} else {
				removed = true
			}
		}
		sg.Kitty = out
	}
	if len(sg.Sixel) > 0 {
		out := sg.Sixel[:0]
		for _, p := range sg.Sixel {
			bottom := p.AbsRow + int64(max(p.Rows, 1)) - 1
			if bottom >= minAbsRow {
				out = append(out, p)
			} else {
				removed = true
			}
		}
		sg.Sixel = out
	}
	if len(sg.ITerm2) > 0 {
		out := sg.ITerm2[:0]
		for _, p := range sg.ITerm2 {
			bottom := p.AbsRow + int64(max(p.Rows, 1)) - 1
			if bottom >= minAbsRow {
				out = append(out, p)
			} else {
				removed = true
			}
		}
		sg.ITerm2 = out
	}
	return removed
}

// pruneAnchorAtOrAfter removes non-virtual placements whose top AbsRow >= limit.
func (sg *ScreenGraphics) pruneAnchorAtOrAfter(limit int64) {
	if len(sg.Kitty) > 0 {
		out := sg.Kitty[:0]
		for _, p := range sg.Kitty {
			if p.Virtual || p.ParentID > 0 || p.AbsRow < limit {
				out = append(out, p)
			}
		}
		sg.Kitty = out
	}
	if len(sg.Sixel) > 0 {
		out := sg.Sixel[:0]
		for _, p := range sg.Sixel {
			if p.AbsRow < limit {
				out = append(out, p)
			}
		}
		sg.Sixel = out
	}
	if len(sg.ITerm2) > 0 {
		out := sg.ITerm2[:0]
		for _, p := range sg.ITerm2 {
			if p.AbsRow < limit {
				out = append(out, p)
			}
		}
		sg.ITerm2 = out
	}
}

// eraseRange removes non-virtual placements whose row span intersects [startAbs, endAbs] inclusive.
func (sg *ScreenGraphics) eraseRange(startAbs, endAbs int64) bool {
	removed := false
	intersects := func(top int64, rows int) bool {
		if rows < 1 {
			rows = 1
		}
		bot := top + int64(rows) - 1
		return bot >= startAbs && top <= endAbs
	}
	if len(sg.Kitty) > 0 {
		out := sg.Kitty[:0]
		for _, p := range sg.Kitty {
			if p.Virtual || p.ParentID > 0 {
				out = append(out, p)
				continue
			}
			if intersects(p.AbsRow, p.Rows) {
				removed = true
				continue
			}
			out = append(out, p)
		}
		sg.Kitty = out
	}
	if len(sg.Sixel) > 0 {
		out := sg.Sixel[:0]
		for _, p := range sg.Sixel {
			if intersects(p.AbsRow, p.Rows) {
				removed = true
				continue
			}
			out = append(out, p)
		}
		sg.Sixel = out
	}
	if len(sg.ITerm2) > 0 {
		out := sg.ITerm2[:0]
		for _, p := range sg.ITerm2 {
			if intersects(p.AbsRow, p.Rows) {
				removed = true
				continue
			}
			out = append(out, p)
		}
		sg.ITerm2 = out
	}
	return removed
}

// shiftRegion shifts placements anchored within [regionTopAbs, regionBotAbs] by delta rows,
// dropping those that leave the scroll region.
func (sg *ScreenGraphics) shiftRegion(regionTopAbs, regionBotAbs, delta int64) bool {
	removed := false
	shift := func(top int64, rows int) (int64, bool) {
		if top < regionTopAbs || top > regionBotAbs {
			return top, true
		}
		nt := top + delta
		if rows < 1 {
			rows = 1
		}
		nb := nt + int64(rows) - 1
		if nb < regionTopAbs || nt > regionBotAbs {
			return nt, false
		}
		if nt < regionTopAbs {
			nt = regionTopAbs
		}
		return nt, true
	}
	if len(sg.Kitty) > 0 {
		out := sg.Kitty[:0]
		for _, p := range sg.Kitty {
			if p.Virtual || p.ParentID > 0 {
				out = append(out, p)
				continue
			}
			if nt, keep := shift(p.AbsRow, p.Rows); keep {
				p.AbsRow = nt
				out = append(out, p)
			} else {
				removed = true
			}
		}
		sg.Kitty = out
	}
	if len(sg.Sixel) > 0 {
		out := sg.Sixel[:0]
		for _, p := range sg.Sixel {
			if nt, keep := shift(p.AbsRow, p.Rows); keep {
				p.AbsRow = nt
				out = append(out, p)
			} else {
				removed = true
			}
		}
		sg.Sixel = out
	}
	if len(sg.ITerm2) > 0 {
		out := sg.ITerm2[:0]
		for _, p := range sg.ITerm2 {
			if nt, keep := shift(p.AbsRow, p.Rows); keep {
				p.AbsRow = nt
				out = append(out, p)
			} else {
				removed = true
			}
		}
		sg.ITerm2 = out
	}
	return removed
}

// remapRows remaps AbsRow coordinates across a ResizeReflow using lineRowMap.
func (sg *ScreenGraphics) remapRows(oldBase, newBase int64, lineRowMap []int, reflowedLen int, trim int) {
	remap := func(oldAbs int64, rows int) (int64, bool) {
		if rows < 1 {
			rows = 1
		}
		oldIdx := int(oldAbs - oldBase)
		if oldIdx < 0 {
			return 0, false
		}
		var newGlobal int
		if oldIdx < len(lineRowMap) {
			newGlobal = lineRowMap[oldIdx]
		} else {
			newGlobal = reflowedLen + (oldIdx - len(lineRowMap))
		}
		newGlobal -= trim
		if newGlobal+rows-1 < 0 {
			return 0, false
		}
		if newGlobal < 0 {
			newGlobal = 0
		}
		return newBase + int64(newGlobal), true
	}
	if len(sg.Kitty) > 0 {
		out := sg.Kitty[:0]
		for _, p := range sg.Kitty {
			if p.Virtual || p.ParentID > 0 {
				out = append(out, p)
				continue
			}
			if na, keep := remap(p.AbsRow, p.Rows); keep {
				p.AbsRow = na
				out = append(out, p)
			}
		}
		sg.Kitty = out
	}
	if len(sg.Sixel) > 0 {
		out := sg.Sixel[:0]
		for _, p := range sg.Sixel {
			if na, keep := remap(p.AbsRow, p.Rows); keep {
				p.AbsRow = na
				out = append(out, p)
			}
		}
		sg.Sixel = out
	}
	if len(sg.ITerm2) > 0 {
		out := sg.ITerm2[:0]
		for _, p := range sg.ITerm2 {
			if na, keep := remap(p.AbsRow, p.Rows); keep {
				p.AbsRow = na
				out = append(out, p)
			}
		}
		sg.ITerm2 = out
	}
}

type kittyNumAssign struct {
	number      uint32
	tentativeID uint32
}

type kittyPendingQuery struct {
	id     uint32
	number uint32
	quiet  int
}

type kittyCmd struct {
	action      byte // 't', 'T', 'q', 'p', 'd', 'f', 'a', 'c'
	actionSet   bool
	quiet       int
	format      int  // 32, 24, 100
	medium      byte // 'd', 'f', 't', 's'
	compression byte // 0 or 'z'
	deleteSel   byte // 'a', 'A', 'i', 'I', ...
	width       int  // s
	height      int  // v
	dataSize    int  // S
	dataOffset  int  // O
	id          uint32
	number      uint32
	placementID uint32
	srcX        int
	srcY        int
	srcW        int
	srcH        int
	cellX       int
	cellY       int
	cols        int
	rows        int
	cursorMove  int // C (0=move, 1=do not move)
	zIndex      int32
	more        int // m (0 or 1)
	virtual     int // U (0 or 1)
	parentID    uint32
	parentPlace uint32
	relH        int32
	relV        int32
	rawKV       map[byte]string
}

type kittyChunkState struct {
	cmd      kittyCmd
	payload  bytes.Buffer
	overflow bool
}

type itermMultipartState struct {
	args     string
	b64      bytes.Buffer
	overflow bool
}

// GraphicsState holds terminal-wide sequence counters and in-progress chunked transfers.
type GraphicsState struct {
	nextSeq uint64

	kittyChunk     *kittyChunkState
	itermMultipart *itermMultipartState

	PendingKittyQuery *kittyPendingQuery
	SnoopedKittyOK    bool
}

func newGraphicsState() *GraphicsState {
	return &GraphicsState{}
}

func (g *GraphicsState) reset() {
	g.kittyChunk = nil
	g.itermMultipart = nil
	g.PendingKittyQuery = nil
}

func (g *GraphicsState) seq() uint64 {
	g.nextSeq++
	return g.nextSeq
}

// HasKittyGraphics reports whether the terminal currently stores any Kitty images
// or placements on either screen.
func (t *Terminal) HasKittyGraphics() bool {
	return len(t.Main.Graphics.KittyImages) > 0 || len(t.Main.Graphics.Kitty) > 0 ||
		len(t.Alt.Graphics.KittyImages) > 0 || len(t.Alt.Graphics.Kitty) > 0
}

// HasGraphics reports whether the terminal currently has any stored Kitty, Sixel,
// or iTerm2 graphics on either screen.
func (t *Terminal) HasGraphics() bool {
	return t.HasKittyGraphics() || !t.Main.Graphics.empty() || !t.Alt.Graphics.empty()
}

// FlushPendingKittyQuery returns a reply for a pending Kitty a=q query that was
// emitted while attached and not yet answered before detaching/pausing.
func (t *Terminal) FlushPendingKittyQuery() string {
	if t.Graphics == nil || t.Graphics.PendingKittyQuery == nil {
		return ""
	}
	q := t.Graphics.PendingKittyQuery
	t.Graphics.PendingKittyQuery = nil
	if !t.Caps.Kitty || q.quiet >= 1 {
		return ""
	}
	return formatKittyReply(q.id, q.number, 0, "OK")
}

// --- Kitty Graphics Protocol Dispatch ---

func (t *Terminal) apcDispatch(data []byte) {
	if len(data) == 0 || data[0] != 'G' {
		return
	}
	if t.Graphics == nil {
		t.Graphics = newGraphicsState()
	}
	t.handleKittyAPC(data[1:])
}

func parseKittyAPC(raw []byte) (kittyCmd, []byte) {
	cmd := kittyCmd{
		action: 't',
		format: 32,
		medium: 'd',
		rawKV:  make(map[byte]string),
	}
	ctrl := raw
	var payload []byte
	if sep := bytes.IndexByte(raw, ';'); sep >= 0 {
		ctrl = raw[:sep]
		payload = raw[sep+1:]
	}
	if len(ctrl) == 0 {
		return cmd, payload
	}

	parts := strings.Split(string(ctrl), ",")
	for _, part := range parts {
		eq := strings.IndexByte(part, '=')
		if eq != 1 {
			continue
		}
		k := part[0]
		v := part[2:]
		cmd.rawKV[k] = v
		switch k {
		case 'a':
			if len(v) > 0 {
				cmd.action = v[0]
				cmd.actionSet = true
			}
		case 'q':
			cmd.quiet, _ = strconv.Atoi(v)
		case 'f':
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cmd.format = n
			}
		case 't':
			if len(v) > 0 {
				cmd.medium = v[0]
			}
		case 'o':
			if len(v) > 0 {
				cmd.compression = v[0]
			}
		case 'd':
			if len(v) > 0 {
				cmd.deleteSel = v[0]
			}
		case 's':
			cmd.width, _ = strconv.Atoi(v)
		case 'v':
			cmd.height, _ = strconv.Atoi(v)
		case 'S':
			cmd.dataSize, _ = strconv.Atoi(v)
		case 'O':
			cmd.dataOffset, _ = strconv.Atoi(v)
		case 'i':
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				cmd.id = uint32(n)
			}
		case 'I':
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				cmd.number = uint32(n)
			}
		case 'p':
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				cmd.placementID = uint32(n)
			}
		case 'x':
			cmd.srcX, _ = strconv.Atoi(v)
		case 'y':
			cmd.srcY, _ = strconv.Atoi(v)
		case 'w':
			cmd.srcW, _ = strconv.Atoi(v)
		case 'h':
			cmd.srcH, _ = strconv.Atoi(v)
		case 'X':
			cmd.cellX, _ = strconv.Atoi(v)
		case 'Y':
			cmd.cellY, _ = strconv.Atoi(v)
		case 'c':
			cmd.cols, _ = strconv.Atoi(v)
		case 'r':
			cmd.rows, _ = strconv.Atoi(v)
		case 'C':
			cmd.cursorMove, _ = strconv.Atoi(v)
		case 'z':
			if n, err := strconv.ParseInt(v, 10, 32); err == nil {
				cmd.zIndex = int32(n)
			}
		case 'm':
			cmd.more, _ = strconv.Atoi(v)
		case 'U':
			cmd.virtual, _ = strconv.Atoi(v)
		case 'P':
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				cmd.parentID = uint32(n)
			}
		case 'Q':
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				cmd.parentPlace = uint32(n)
			}
		case 'H':
			if n, err := strconv.ParseInt(v, 10, 32); err == nil {
				cmd.relH = int32(n)
			}
		case 'V':
			if n, err := strconv.ParseInt(v, 10, 32); err == nil {
				cmd.relV = int32(n)
			}
		}
	}
	return cmd, payload
}

func formatKittyReply(id, number, placementID uint32, msg string) string {
	var b strings.Builder
	b.WriteString("\x1b_G")
	first := true
	add := func(k byte, v uint32) {
		if v == 0 {
			return
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteByte(k)
		b.WriteByte('=')
		b.WriteString(strconv.FormatUint(uint64(v), 10))
	}
	add('i', id)
	add('I', number)
	add('p', placementID)
	b.WriteByte(';')
	b.WriteString(msg)
	b.WriteString("\x1b\\")
	return b.String()
}

func (t *Terminal) replyKitty(id, number, placementID uint32, quiet int, isErr bool, msg string) {
	if t.OnQueryReply == nil {
		return
	}
	if quiet >= 2 || (!isErr && quiet >= 1) {
		return
	}
	t.reply(formatKittyReply(id, number, placementID, msg))
}

func (t *Terminal) handleKittyAPC(raw []byte) {
	g := t.Graphics
	cmd, payload := parseKittyAPC(raw)

	// Query action (a=q) is handled immediately without disturbing chunked state.
	if cmd.action == 'q' {
		if t.OnQueryReply != nil {
			g.PendingKittyQuery = nil
			if t.Caps.Kitty {
				if cmd.medium == 'f' || cmd.medium == 't' || cmd.medium == 's' {
					if _, err := t.loadKittyPayload(cmd, payload); err != nil {
						t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, true, err.Error())
						return
					}
				}
				t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, false, "OK")
			}
		} else if t.Caps.Kitty && cmd.quiet < 1 {
			g.PendingKittyQuery = &kittyPendingQuery{
				id:     cmd.id,
				number: cmd.number,
				quiet:  cmd.quiet,
			}
		}
		return
	}

	// Continue an in-progress chunked transmission (m=1 ... m=0).
	if g.kittyChunk != nil {
		// Unrelated actions or a different explicit image ID abort an incomplete chunked transfer.
		abortChunk := (cmd.actionSet && cmd.action != g.kittyChunk.cmd.action && cmd.action != 't') ||
			(cmd.id > 0 && g.kittyChunk.cmd.id > 0 && cmd.id != g.kittyChunk.cmd.id)
		if abortChunk {
			g.kittyChunk = nil
		} else {
			cs := g.kittyChunk
			if !cs.overflow && len(payload) > 0 {
				if cs.payload.Len()+len(payload) <= maxImagePayloadBytes {
					cs.payload.Write(payload)
				} else {
					cs.overflow = true
					cs.payload.Reset()
				}
			}
			if cmd.more == 1 {
				return
			}
			g.kittyChunk = nil
			if cs.overflow {
				if cs.cmd.id > 0 || cs.cmd.number > 0 {
					t.replyKitty(cs.cmd.id, cs.cmd.number, 0, cs.cmd.quiet, true, "ENOMEM:Image too large")
				}
				return
			}
			t.execKittyCmd(cs.cmd, cs.payload.Bytes())
			return
		}
	}

	// Start a new chunked transmission when m=1.
	if cmd.more == 1 && (cmd.action == 't' || cmd.action == 'T' || cmd.action == 'f') {
		cs := &kittyChunkState{cmd: cmd}
		if len(payload) <= maxImagePayloadBytes {
			cs.payload.Write(payload)
		} else {
			cs.overflow = true
		}
		g.kittyChunk = cs
		return
	}

	t.execKittyCmd(cmd, payload)
}

func (t *Terminal) execKittyCmd(cmd kittyCmd, b64Payload []byte) {
	switch cmd.action {
	case 't', 'T':
		t.execKittyTransmit(cmd, b64Payload, cmd.action == 'T')
	case 'p':
		t.execKittyPut(cmd)
	case 'd':
		t.execKittyDelete(cmd)
	case 'f':
		t.execKittyFrame(cmd, b64Payload)
	case 'a':
		t.execKittyAnimate(cmd)
	case 'c':
		// Compose animation frame: reply OK when detached if requested.
		if cmd.id > 0 || cmd.number > 0 {
			t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, false, "OK")
		}
	}
}

func (t *Terminal) loadKittyPayload(cmd kittyCmd, b64Payload []byte) ([]byte, error) {
	decoded, err := decodeBase64Flexible(b64Payload)
	if err != nil {
		return nil, fmt.Errorf("EINVAL:invalid base64")
	}

	switch cmd.medium {
	case 'd', 0:
		if len(decoded) > maxSingleImageBytes {
			return nil, fmt.Errorf("ENOMEM:image too large")
		}
		return decoded, nil

	case 'f', 't':
		path := strings.TrimRight(string(decoded), "\x00")
		if path == "" {
			return nil, fmt.Errorf("EINVAL:empty path")
		}
		data, err := readRegularFileBounded(path, cmd.dataOffset, cmd.dataSize, cmd.medium == 't')
		// Only unlink temporary files (t=t) when detached/paused so we never race with
		// an attached outer terminal that is about to read and delete the same file!
		if cmd.medium == 't' && t.OnQueryReply != nil && isSafeKittyTempFile(path) {
			_ = os.Remove(path)
		}
		if err != nil {
			return nil, fmt.Errorf("ENOENT:%v", err)
		}
		return data, nil

	case 's':
		name := strings.TrimRight(string(decoded), "\x00")
		data, shmPath, err := readPosixShmBounded(name, cmd.dataOffset, cmd.dataSize)
		if t.OnQueryReply != nil && shmPath != "" {
			_ = os.Remove(shmPath)
		}
		if err != nil {
			return nil, fmt.Errorf("ENOENT:%v", err)
		}
		return data, nil

	default:
		return nil, fmt.Errorf("EINVAL:unsupported medium")
	}
}

func decodeBase64Flexible(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, nil
	}
	// Fast path when no whitespace and valid padded length.
	clean := src
	needsClean := false
	for _, b := range src {
		if b == '\r' || b == '\n' || b == ' ' || b == '\t' {
			needsClean = true
			break
		}
	}
	if needsClean {
		buf := make([]byte, 0, len(src))
		for _, b := range src {
			if b != '\r' && b != '\n' && b != ' ' && b != '\t' {
				buf = append(buf, b)
			}
		}
		clean = buf
	}
	if len(clean) == 0 {
		return nil, nil
	}
	if out, err := base64.StdEncoding.DecodeString(string(clean)); err == nil {
		return out, nil
	}
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(string(clean), "="))
}

func readRegularFileBounded(path string, offset, size int, rejectSymlink bool) ([]byte, error) {
	var info os.FileInfo
	var err error
	if rejectSymlink {
		info, err = os.Lstat(path)
	} else {
		info, err = os.Stat(path)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if offset < 0 {
		offset = 0
	}
	fileSize := info.Size()
	if int64(offset) > fileSize {
		return nil, fmt.Errorf("offset beyond EOF")
	}
	toRead := fileSize - int64(offset)
	if size > 0 && int64(size) < toRead {
		toRead = int64(size)
	}
	if toRead > maxSingleImageBytes {
		return nil, fmt.Errorf("file too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(int64(offset), io.SeekStart); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, toRead)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:n], nil
}

func isSafeKittyTempFile(path string) bool {
	if !strings.Contains(path, "tty-graphics-protocol") {
		return false
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return false
	}
	allowed := []string{"/tmp/", "/dev/shm/", "/private/tmp/", "/private/var/folders/"}
	if td := filepath.Clean(os.TempDir()); td != "" && td != "/" {
		allowed = append(allowed, td+string(os.PathSeparator))
	}
	inAllowed := false
	for _, pref := range allowed {
		if strings.HasPrefix(clean, pref) {
			inAllowed = true
			break
		}
	}
	if !inAllowed {
		return false
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0
}

func readPosixShmBounded(name string, offset, size int) ([]byte, string, error) {
	clean := strings.TrimPrefix(name, "/")
	if clean == "" || strings.Contains(clean, "/") || strings.Contains(clean, "..") {
		return nil, "", fmt.Errorf("invalid shm name")
	}
	if runtime.GOOS != "linux" {
		return nil, "", fmt.Errorf("shm unsupported on %s", runtime.GOOS)
	}
	shmPath := filepath.Join("/dev/shm", clean)
	data, err := readRegularFileBounded(shmPath, offset, size, true)
	if err != nil {
		return nil, "", err
	}
	return data, shmPath, nil
}

func (t *Terminal) execKittyTransmit(cmd kittyCmd, b64Payload []byte, alsoPlace bool) {
	g := t.Graphics
	sg := &t.Active().Graphics
	sg.ensureKittyStore()
	// Kitty spec forbids specifying both i and I in a single transmit command.
	if cmd.id > 0 && cmd.number > 0 {
		t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, true, "EINVAL:Cannot specify both id and image number")
		return
	}

	rawBytes, err := t.loadKittyPayload(cmd, b64Payload)
	if err != nil {
		if cmd.id > 0 || cmd.number > 0 {
			t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, true, err.Error())
		}
		return
	}

	pxW, pxH := cmd.width, cmd.height
	if cmd.format == 100 && len(rawBytes) > 0 {
		if w, h, ok := decodeImageDimensions(rawBytes); ok {
			pxW, pxH = w, h
		} else if pxW == 0 && pxH == 0 && cmd.cols == 0 && cmd.rows == 0 {
			// Invalid/unparseable PNG with no explicit dimensions: ignore gracefully.
			if cmd.id > 0 || cmd.number > 0 {
				t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, true, "EINVAL:invalid PNG data")
			}
			return
		}
	}

	var id uint32
	anonymous := false
	switch {
	case cmd.id > 0:
		id = cmd.id
		// Replacing an existing image ID deletes its previous placements on this screen per spec.
		if _, exists := sg.KittyImages[id]; exists {
			sg.removeKittyPlacementsByImageID(id)
		}
	case cmd.number > 0:
		id = sg.allocAssignedID()
		sg.KittyByNumber[cmd.number] = id
		if t.OnQueryReply == nil {
			// Track so SnoopClientInput can remap to the real outer terminal's assigned ID.
			sg.kittyPendingNum = append(sg.kittyPendingNum, kittyNumAssign{
				number:      cmd.number,
				tentativeID: id,
			})
			if len(sg.kittyPendingNum) > 64 {
				sg.kittyPendingNum = sg.kittyPendingNum[len(sg.kittyPendingNum)-64:]
			}
		}
	default:
		id = sg.allocAnonID()
		anonymous = true
	}

	img := &KittyImage{
		ID:         id,
		Number:     cmd.number,
		Anonymous:  anonymous,
		Format:     cmd.format,
		Compressed: cmd.compression == 'z',
		PixelW:     pxW,
		PixelH:     pxH,
		Data:       rawBytes,
		Seq:        g.seq(),
	}
	sg.KittyImages[id] = img

	if alsoPlace {
		cmd.id = id
		t.placeKittyImage(img, cmd)
	}

	t.enforceImageBudget()

	if !anonymous {
		var replyPlace uint32
		if alsoPlace {
			replyPlace = cmd.placementID
		}
		t.replyKitty(id, cmd.number, replyPlace, cmd.quiet, false, "OK")
	}
}

func (t *Terminal) execKittyPut(cmd kittyCmd) {
	img := t.lookupKittyImage(cmd.id, cmd.number)
	if img == nil {
		if cmd.id > 0 || cmd.number > 0 {
			t.replyKitty(cmd.id, cmd.number, cmd.placementID, cmd.quiet, true, "ENOENT:Image not found")
		}
		return
	}
	t.placeKittyImage(img, cmd)
	if cmd.id > 0 || cmd.number > 0 {
		t.replyKitty(img.ID, cmd.number, cmd.placementID, cmd.quiet, false, "OK")
	}
}

func (t *Terminal) lookupKittyImage(id, number uint32) *KittyImage {
	sg := &t.Active().Graphics
	if len(sg.KittyImages) == 0 {
		return nil
	}
	if id > 0 {
		return sg.KittyImages[id]
	}
	if number > 0 {
		if mapped, ok := sg.KittyByNumber[number]; ok {
			return sg.KittyImages[mapped]
		}
	}
	return nil
}

func (t *Terminal) placeKittyImage(img *KittyImage, cmd kittyCmd) {
	s := t.Active()
	g := t.Graphics

	cols, rows := t.computeKittyCellSize(img, cmd)
	if cols <= 0 || rows <= 0 {
		// Virtual placements with explicit c/r already have cols,rows > 0.
		return
	}

	p := KittyPlacement{
		ImageID:     img.ID,
		PlacementID: cmd.placementID,
		Cols:        cols,
		Rows:        rows,
		OrigCols:    cmd.cols,
		OrigRows:    cmd.rows,
		SrcX:        cmd.srcX,
		SrcY:        cmd.srcY,
		SrcW:        cmd.srcW,
		SrcH:        cmd.srcH,
		CellXOffset: cmd.cellX,
		CellYOffset: cmd.cellY,
		ZIndex:      cmd.zIndex,
		Virtual:     cmd.virtual == 1,
		ParentID:    cmd.parentID,
		ParentPlace: cmd.parentPlace,
		RelH:        cmd.relH,
		RelV:        cmd.relV,
		Seq:         g.seq(),
	}

	if !p.Virtual && p.ParentID == 0 {
		startRow := s.CursorRow
		startCol := s.CursorCol
		p.AbsRow = s.BaseLine + int64(len(s.Scrollback)+startRow)
		p.Col = startCol

		if cmd.cursorMove == 0 {
			s.PendingWrap = false
			// Scroll up if the placement extends past the bottom of the screen.
			extraRows := rows - 1
			if startRow+extraRows >= s.Rows {
				delta := (startRow + extraRows) - (s.Rows - 1)
				s.scrollUp(0, s.Rows-1, delta, t.Style.Bg)
				s.CursorRow = s.Rows - 1
			} else {
				s.CursorRow = startRow + extraRows
			}
			newCol := startCol + cols
			if newCol >= s.Cols {
				s.CursorCol = 0
				t.index()
			} else {
				s.CursorCol = newCol
			}
		}
	}

	// Replace existing placement with the same (ImageID, PlacementID) when PlacementID != 0.
	if p.PlacementID != 0 {
		replaced := false
		for i := range s.Graphics.Kitty {
			if s.Graphics.Kitty[i].ImageID == p.ImageID && s.Graphics.Kitty[i].PlacementID == p.PlacementID {
				s.Graphics.Kitty[i] = p
				replaced = true
				break
			}
		}
		if !replaced {
			s.Graphics.Kitty = append(s.Graphics.Kitty, p)
		}
	} else {
		s.Graphics.Kitty = append(s.Graphics.Kitty, p)
	}
}

func (t *Terminal) computeKittyCellSize(img *KittyImage, cmd kittyCmd) (cols, rows int) {
	cellW := t.CellWidthPx()
	cellH := t.CellHeightPx()

	srcW := cmd.srcW
	if srcW <= 0 && img.PixelW > cmd.srcX {
		srcW = img.PixelW - cmd.srcX
	}
	srcH := cmd.srcH
	if srcH <= 0 && img.PixelH > cmd.srcY {
		srcH = img.PixelH - cmd.srcY
	}

	switch {
	case cmd.cols > 0 && cmd.rows > 0:
		return cmd.cols, cmd.rows
	case cmd.cols > 0:
		if srcW > 0 && srcH > 0 {
			dispW := float64(cmd.cols * cellW)
			dispH := dispW * float64(srcH) / float64(srcW)
			return cmd.cols, max(1, int(math.Ceil(dispH/float64(cellH))))
		}
		return cmd.cols, 1
	case cmd.rows > 0:
		if srcW > 0 && srcH > 0 {
			dispH := float64(cmd.rows * cellH)
			dispW := dispH * float64(srcW) / float64(srcH)
			return max(1, int(math.Ceil(dispW/float64(cellW)))), cmd.rows
		}
		return 1, cmd.rows
	default:
		if srcW <= 0 || srcH <= 0 {
			return 0, 0
		}
		c := ceilDiv(srcW+max(0, cmd.cellX), cellW)
		r := ceilDiv(srcH+max(0, cmd.cellY), cellH)
		return max(1, c), max(1, r)
	}
}

func (t *Terminal) execKittyFrame(cmd kittyCmd, b64Payload []byte) {
	img := t.lookupKittyImage(cmd.id, cmd.number)
	if img == nil {
		if cmd.id > 0 || cmd.number > 0 {
			t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, true, "ENOENT:Image not found")
		}
		return
	}
	rawBytes, err := t.loadKittyPayload(cmd, b64Payload)
	if err != nil {
		if cmd.id > 0 || cmd.number > 0 {
			t.replyKitty(img.ID, cmd.number, 0, cmd.quiet, true, err.Error())
		}
		return
	}
	rawKeys := serializeFilteredKV(cmd.rawKV, map[byte]bool{'a': true, 'm': true, 'q': true, 'i': true, 'I': true, 't': true})
	img.Frames = append(img.Frames, KittyFrame{
		RawKeys: rawKeys,
		Data:    rawBytes,
	})
	img.Seq = t.Graphics.seq()
	t.enforceImageBudget()
	if cmd.id > 0 || cmd.number > 0 {
		t.replyKitty(img.ID, cmd.number, 0, cmd.quiet, false, "OK")
	}
}

func (t *Terminal) execKittyAnimate(cmd kittyCmd) {
	img := t.lookupKittyImage(cmd.id, cmd.number)
	if img == nil {
		if cmd.id > 0 || cmd.number > 0 {
			t.replyKitty(cmd.id, cmd.number, 0, cmd.quiet, true, "ENOENT:Image not found")
		}
		return
	}
	img.AnimCtrl = serializeFilteredKV(cmd.rawKV, map[byte]bool{'a': true, 'q': true, 'i': true, 'I': true})
	if cmd.id > 0 || cmd.number > 0 {
		t.replyKitty(img.ID, cmd.number, 0, cmd.quiet, false, "OK")
	}
}

func serializeFilteredKV(kv map[byte]string, exclude map[byte]bool) string {
	keys := make([]byte, 0, len(kv))
	for k := range kv {
		if !exclude[k] {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte(k)
		b.WriteByte('=')
		b.WriteString(kv[k])
	}
	return b.String()
}

func (t *Terminal) execKittyDelete(cmd kittyCmd) {
	s := t.Active()
	sg := &s.Graphics
	sel := cmd.deleteSel
	if sel == 0 {
		sel = 'a'
	}
	freeData := sel >= 'A' && sel <= 'Z'
	lower := sel
	if freeData {
		lower = sel - 'A' + 'a'
	}

	visTopAbs := s.BaseLine + int64(len(s.Scrollback))
	visBotAbs := visTopAbs + int64(s.Rows) - 1

	// Special case: delete animation frames only.
	if lower == 'f' {
		if img := t.lookupKittyImage(cmd.id, cmd.number); img != nil {
			img.Frames = nil
			img.AnimCtrl = ""
		}
		return
	}

	// Track image IDs whose placements were deleted (for uppercase freeData).
	affectedIDs := make(map[uint32]bool)
	var targetImgID uint32
	switch lower {
	case 'i':
		targetImgID = cmd.id
		if targetImgID > 0 {
			affectedIDs[targetImgID] = true
		}
	case 'n':
		if mapped, ok := sg.KittyByNumber[cmd.number]; ok {
			targetImgID = mapped
			affectedIDs[targetImgID] = true
		}
	}

	matches := func(p KittyPlacement) bool {
		switch lower {
		case 'a':
			// Delete all placements visible on the current screen (and virtual/relative on active screen).
			if p.Virtual || p.ParentID > 0 {
				return true
			}
			bot := p.AbsRow + int64(max(p.Rows, 1)) - 1
			return bot >= visTopAbs && p.AbsRow <= visBotAbs
		case 'i', 'n':
			if targetImgID == 0 || p.ImageID != targetImgID {
				return false
			}
			return cmd.placementID == 0 || p.PlacementID == cmd.placementID
		case 'r':
			lo := uint32(max(0, cmd.srcX))
			hi := uint32(max(0, cmd.srcY))
			return p.ImageID >= lo && p.ImageID <= hi
		case 'c':
			if p.Virtual || p.ParentID > 0 {
				return false
			}
			curAbs := visTopAbs + int64(s.CursorRow)
			return curAbs >= p.AbsRow && curAbs < p.AbsRow+int64(max(p.Rows, 1)) &&
				s.CursorCol >= p.Col && s.CursorCol < p.Col+max(p.Cols, 1)
		case 'p', 'q':
			if p.Virtual || p.ParentID > 0 {
				return false
			}
			col := max(0, cmd.srcX-1)
			rowAbs := visTopAbs + int64(max(0, cmd.srcY-1))
			if lower == 'q' && p.ZIndex != cmd.zIndex {
				return false
			}
			return rowAbs >= p.AbsRow && rowAbs < p.AbsRow+int64(max(p.Rows, 1)) &&
				col >= p.Col && col < p.Col+max(p.Cols, 1)
		case 'x':
			if p.Virtual || p.ParentID > 0 {
				return false
			}
			col := max(0, cmd.srcX-1)
			return col >= p.Col && col < p.Col+max(p.Cols, 1)
		case 'y':
			if p.Virtual || p.ParentID > 0 {
				return false
			}
			rowAbs := visTopAbs + int64(max(0, cmd.srcY-1))
			return rowAbs >= p.AbsRow && rowAbs < p.AbsRow+int64(max(p.Rows, 1))
		case 'z':
			return p.ZIndex == cmd.zIndex
		default:
			return false
		}
	}

	if lower == 'a' && freeData {
		// d=A: clear all placements on active screen and free all image data on active screen.
		sg.Kitty = nil
		for id := range sg.KittyImages {
			affectedIDs[id] = true
		}
	} else {
		out := sg.Kitty[:0]
		for _, p := range sg.Kitty {
			if matches(p) {
				affectedIDs[p.ImageID] = true
				continue
			}
			out = append(out, p)
		}
		sg.Kitty = out
	}

	// For d=R (range), also mark image IDs in [x, y] even if they had no placements.
	if lower == 'r' && freeData {
		lo := uint32(max(0, cmd.srcX))
		hi := uint32(max(0, cmd.srcY))
		for id := range sg.KittyImages {
			if id >= lo && id <= hi {
				affectedIDs[id] = true
			}
		}
	}

	if freeData {
		sg.freeUnusedKittyImages(affectedIDs)
	}
}

func (sg *ScreenGraphics) removeKittyPlacementsByImageID(id uint32) {
	out := sg.Kitty[:0]
	for _, p := range sg.Kitty {
		if p.ImageID != id {
			out = append(out, p)
		}
	}
	sg.Kitty = out
}

func (sg *ScreenGraphics) kittyImageReferenced(id uint32) bool {
	for _, p := range sg.Kitty {
		if p.ImageID == id {
			return true
		}
	}
	return false
}

func (sg *ScreenGraphics) freeUnusedKittyImages(candidates map[uint32]bool) {
	if len(sg.KittyImages) == 0 {
		return
	}
	for id := range candidates {
		if !sg.kittyImageReferenced(id) {
			if img, ok := sg.KittyImages[id]; ok {
				if img.Number > 0 && sg.KittyByNumber[img.Number] == id {
					delete(sg.KittyByNumber, img.Number)
				}
				delete(sg.KittyImages, id)
			}
		}
	}
}

func (sg *ScreenGraphics) pruneOrphanedAnonKittyImages() {
	if len(sg.KittyImages) == 0 {
		return
	}
	for id, img := range sg.KittyImages {
		if img.Anonymous && !sg.kittyImageReferenced(id) {
			delete(sg.KittyImages, id)
		}
	}
}

func (t *Terminal) pruneOrphanedAnonKittyImages() {
	t.Main.Graphics.pruneOrphanedAnonKittyImages()
	t.Alt.Graphics.pruneOrphanedAnonKittyImages()
}

// snoopKittyReply updates GraphicsState when the real outer terminal sends a
// Kitty graphics response (\x1b_Gi=<id>[,I=<num>]...;OK\x1b\\) on stdin.
func (t *Terminal) snoopKittyReply(body string) {
	g := t.Graphics
	if g == nil {
		return
	}
	sep := strings.IndexByte(body, ';')
	if sep < 0 {
		return
	}
	ctrl := body[:sep]
	msg := body[sep+1:]
	if msg == "OK" {
		g.SnoopedKittyOK = true
		g.PendingKittyQuery = nil
	}
	if ctrl == "" {
		return
	}
	var id, num uint32
	for _, part := range strings.Split(ctrl, ",") {
		if strings.HasPrefix(part, "i=") {
			if n, err := strconv.ParseUint(part[2:], 10, 32); err == nil {
				id = uint32(n)
			}
		} else if strings.HasPrefix(part, "I=") {
			if n, err := strconv.ParseUint(part[2:], 10, 32); err == nil {
				num = uint32(n)
			}
		}
	}
	if id == 0 || num == 0 || msg != "OK" {
		return
	}
	// Remap the oldest pending tentative ID for this image number on the active (or other) screen.
	for _, sg := range []*ScreenGraphics{&t.Active().Graphics, &t.Main.Graphics, &t.Alt.Graphics} {
		for idx, pa := range sg.kittyPendingNum {
			if pa.number == num {
				oldID := pa.tentativeID
				sg.kittyPendingNum = append(sg.kittyPendingNum[:idx], sg.kittyPendingNum[idx+1:]...)
				if oldID != id {
					sg.remapKittyImageID(oldID, id)
				}
				return
			}
		}
	}
}

func (sg *ScreenGraphics) remapKittyImageID(oldID, newID uint32) {
	img, ok := sg.KittyImages[oldID]
	if !ok {
		return
	}
	delete(sg.KittyImages, oldID)
	img.ID = newID
	sg.KittyImages[newID] = img
	if img.Number > 0 && sg.KittyByNumber[img.Number] == oldID {
		sg.KittyByNumber[img.Number] = newID
	}
	for i := range sg.Kitty {
		if sg.Kitty[i].ImageID == oldID {
			sg.Kitty[i].ImageID = newID
		}
		if sg.Kitty[i].ParentID == oldID {
			sg.Kitty[i].ParentID = newID
		}
	}
}

// --- Sixel Graphics Protocol Dispatch ---

func (t *Terminal) dcsDispatch(private byte, intermediates []byte, params *CSIParams, final byte, data []byte) {
	if final != 'q' || private != 0 || len(intermediates) != 0 {
		return
	}
	if len(data) == 0 || len(data) > maxSingleImageBytes {
		return
	}
	if t.Graphics == nil {
		t.Graphics = newGraphicsState()
	}

	pxW, pxH := parseSixelDimensions(data)
	if pxW <= 0 || pxH <= 0 {
		return
	}

	cellW := t.CellWidthPx()
	cellH := t.CellHeightPx()
	cols := max(1, ceilDiv(pxW, cellW))
	rows := max(1, ceilDiv(pxH, cellH))

	s := t.Active()
	startRow := s.CursorRow
	startCol := s.CursorCol
	if t.SixelDisplayMode {
		// DECSDM (?80 set): Sixel starts at top-left, no scrolling.
		startRow = 0
		startCol = 0
	}

	absRow := s.BaseLine + int64(len(s.Scrollback)+startRow)
	cp := make([]byte, len(data))
	copy(cp, data)

	var pStr strings.Builder
	for i := 0; i < params.Len(); i++ {
		if i > 0 {
			pStr.WriteByte(';')
		}
		if v := params.Get(i, -1); v >= 0 {
			pStr.WriteString(strconv.Itoa(v))
		}
	}

	s.Graphics.Sixel = append(s.Graphics.Sixel, SixelPlacement{
		AbsRow: absRow,
		Col:    startCol,
		Cols:   cols,
		Rows:   rows,
		PixelW: pxW,
		PixelH: pxH,
		Params: pStr.String(),
		Data:   cp,
		Seq:    t.Graphics.seq(),
	})

	if !t.SixelDisplayMode {
		s.PendingWrap = false
		if startRow+rows > s.Rows {
			delta := (startRow + rows) - s.Rows
			s.scrollUp(0, s.Rows-1, delta, t.Style.Bg)
			startRow -= delta
			if startRow < 0 {
				startRow = 0
			}
		}
		if t.SixelCursorRight {
			// Mode ?8452 set: leave cursor at bottom-right of graphic.
			s.CursorRow = clamp(startRow+rows-1, 0, s.Rows-1)
			s.CursorCol = clamp(startCol+cols, 0, s.Cols-1)
		} else {
			// Default xterm/VT340: move cursor to col 0 on row at pixelH/cellH offset.
			targetRow := startRow + pxH/cellH
			if targetRow >= s.Rows {
				s.scrollUp(0, s.Rows-1, targetRow-(s.Rows-1), t.Style.Bg)
				targetRow = s.Rows - 1
			}
			s.CursorRow = clamp(targetRow, 0, s.Rows-1)
			s.CursorCol = 0
		}
	}

	t.enforceImageBudget()
}

func parseSixelDimensions(data []byte) (pixelW, pixelH int) {
	rasterW, rasterH := 0, 0
	x, y := 0, 0
	maxX, maxY := 0, 0

	n := len(data)
	for i := 0; i < n; {
		c := data[i]
		switch {
		case c == '"':
			// Raster attributes: "Pan;Pad;Ph;Pv
			i++
			var vals [4]int
			vIdx := 0
			for i < n && vIdx < 4 {
				if data[i] >= '0' && data[i] <= '9' {
					vals[vIdx] = vals[vIdx]*10 + int(data[i]-'0')
					i++
				} else if data[i] == ';' {
					vIdx++
					i++
				} else {
					break
				}
			}
			if vals[2] > rasterW {
				rasterW = vals[2]
			}
			if vals[3] > rasterH {
				rasterH = vals[3]
			}

		case c == '#':
			// Color introducer: #Pc or #Pc;Pu;Px;Py;Pz
			i++
			for i < n && ((data[i] >= '0' && data[i] <= '9') || data[i] == ';') {
				i++
			}

		case c == '!':
			// Repeat introducer: !<count><char>
			i++
			count := 0
			for i < n && data[i] >= '0' && data[i] <= '9' {
				if count < 1000000 {
					count = count*10 + int(data[i]-'0')
				}
				i++
			}
			if count <= 0 {
				count = 1
			}
			if i < n {
				ch := data[i]
				i++
				if ch >= 0x3F && ch <= 0x7E {
					x += count
					if x > maxX {
						maxX = x
					}
					if y+6 > maxY {
						maxY = y + 6
					}
				}
			}

		case c == '$':
			x = 0
			i++

		case c == '-':
			x = 0
			y += 6
			i++

		case c >= 0x3F && c <= 0x7E:
			x++
			if x > maxX {
				maxX = x
			}
			if y+6 > maxY {
				maxY = y + 6
			}
			i++

		default:
			i++
		}
	}

	return max(rasterW, maxX), max(rasterH, maxY)
}

// --- iTerm2 Inline Images Protocol (OSC 1337) ---

func (t *Terminal) handleOSC1337(rest string) {
	if t.Graphics == nil {
		t.Graphics = newGraphicsState()
	}
	g := t.Graphics

	switch {
	case rest == "ReportCellSize":
		if t.Caps.ITerm2 {
			t.reply(fmt.Sprintf("\x1b]1337;ReportCellSize=%d;%d;1.0\x1b\\", t.CellHeightPx(), t.CellWidthPx()))
		}

	case strings.HasPrefix(rest, "File="):
		body := rest[len("File="):]
		colon := strings.IndexByte(body, ':')
		if colon < 0 {
			return
		}
		t.handleITerm2InlineImage(body[:colon], []byte(body[colon+1:]))

	case strings.HasPrefix(rest, "MultipartFile="):
		g.itermMultipart = &itermMultipartState{
			args: rest[len("MultipartFile="):],
		}

	case strings.HasPrefix(rest, "FilePart="):
		if g.itermMultipart == nil || g.itermMultipart.overflow {
			return
		}
		part := rest[len("FilePart="):]
		if g.itermMultipart.b64.Len()+len(part) > maxImagePayloadBytes {
			g.itermMultipart.overflow = true
			g.itermMultipart.b64.Reset()
			return
		}
		g.itermMultipart.b64.WriteString(part)

	case rest == "FileEnd":
		if g.itermMultipart == nil {
			return
		}
		mp := g.itermMultipart
		g.itermMultipart = nil
		if mp.overflow {
			return
		}
		t.handleITerm2InlineImage(mp.args, mp.b64.Bytes())
	}
}

func (t *Terminal) handleITerm2InlineImage(args string, b64 []byte) {
	if len(b64) == 0 {
		return
	}
	inline := false
	preserveAspect := true
	doNotMoveCursor := false
	widthSpec := "auto"
	heightSpec := "auto"

	for _, kv := range strings.Split(args, ";") {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := kv[:eq]
		v := kv[eq+1:]
		switch k {
		case "inline":
			inline = v == "1"
		case "width":
			widthSpec = v
		case "height":
			heightSpec = v
		case "preserveAspectRatio":
			preserveAspect = v != "0"
		case "doNotMoveCursor":
			doNotMoveCursor = v == "1"
		}
	}
	if !inline {
		return
	}

	rawBytes, err := decodeBase64Flexible(b64)
	if err != nil || len(rawBytes) == 0 || len(rawBytes) > maxSingleImageBytes {
		return
	}
	imgW, imgH, hasDim := decodeImageDimensions(rawBytes)

	s := t.Active()
	cols, rows := t.computeITerm2CellSize(widthSpec, heightSpec, preserveAspect, imgW, imgH, hasDim)

	startRow := s.CursorRow
	startCol := s.CursorCol
	absRow := s.BaseLine + int64(len(s.Scrollback)+startRow)

	b64Copy := make([]byte, len(b64))
	copy(b64Copy, b64)

	s.Graphics.ITerm2 = append(s.Graphics.ITerm2, ITerm2Placement{
		AbsRow:     absRow,
		Col:        startCol,
		Cols:       cols,
		Rows:       rows,
		Args:       args,
		Base64Data: b64Copy,
		Seq:        t.Graphics.seq(),
	})

	if !doNotMoveCursor {
		s.PendingWrap = false
		if startRow+rows > s.Rows {
			delta := (startRow + rows) - s.Rows
			s.scrollUp(0, s.Rows-1, delta, t.Style.Bg)
			startRow -= delta
			if startRow < 0 {
				startRow = 0
			}
		}
		s.CursorRow = clamp(startRow+rows-1, 0, s.Rows-1)
		s.CursorCol = clamp(startCol+cols, 0, s.Cols-1)
	}

	t.enforceImageBudget()
}

func (t *Terminal) computeITerm2CellSize(widthSpec, heightSpec string, preserveAspect bool, imgW, imgH int, hasDim bool) (cols, rows int) {
	s := t.Active()
	cellW := t.CellWidthPx()
	cellH := t.CellHeightPx()

	parseDim := func(spec string, maxCells, cellPx int) (px float64, explicit bool) {
		spec = strings.TrimSpace(spec)
		if spec == "" || spec == "auto" {
			return 0, false
		}
		if strings.HasSuffix(spec, "px") {
			if v, err := strconv.ParseFloat(strings.TrimSuffix(spec, "px"), 64); err == nil && v > 0 {
				return v, true
			}
			return 0, false
		}
		if strings.HasSuffix(spec, "%") {
			if v, err := strconv.ParseFloat(strings.TrimSuffix(spec, "%"), 64); err == nil && v > 0 {
				return (v / 100.0) * float64(maxCells*cellPx), true
			}
			return 0, false
		}
		if v, err := strconv.ParseFloat(spec, 64); err == nil && v > 0 {
			return v * float64(cellPx), true
		}
		return 0, false
	}

	wPx, wSet := parseDim(widthSpec, s.Cols, cellW)
	hPx, hSet := parseDim(heightSpec, s.Rows, cellH)

	switch {
	case wSet && hSet:
		if preserveAspect && hasDim && imgW > 0 && imgH > 0 {
			scale := math.Min(wPx/float64(imgW), hPx/float64(imgH))
			wPx = float64(imgW) * scale
			hPx = float64(imgH) * scale
		}
	case wSet:
		if hasDim && imgW > 0 && imgH > 0 {
			hPx = wPx * float64(imgH) / float64(imgW)
		} else {
			hPx = float64(cellH)
		}
	case hSet:
		if hasDim && imgW > 0 && imgH > 0 {
			wPx = hPx * float64(imgW) / float64(imgH)
		} else {
			wPx = float64(cellW)
		}
	default:
		if hasDim && imgW > 0 && imgH > 0 {
			wPx = float64(imgW)
			hPx = float64(imgH)
			maxWPx := float64(s.Cols * cellW)
			if wPx > maxWPx && maxWPx > 0 {
				if preserveAspect {
					hPx = hPx * (maxWPx / wPx)
				}
				wPx = maxWPx
			}
		} else {
			return 1, 1
		}
	}

	cols = max(1, int(math.Ceil(wPx/float64(cellW))))
	rows = max(1, int(math.Ceil(hPx/float64(cellH))))
	if cols > s.Cols {
		cols = s.Cols
	}
	return cols, rows
}

// decodeImageDimensions reads pixel width & height from PNG, JPEG, GIF, or WebP headers.
func decodeImageDimensions(data []byte) (int, int, bool) {
	if len(data) < 12 {
		return 0, 0, false
	}
	// Check WebP first since Go's stdlib image package doesn't register WebP.
	if w, h, ok := decodeWebPDimensions(data); ok {
		return w, h, true
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func decodeWebPDimensions(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8 ":
		if data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
			w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3FFF)
			h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3FFF)
			if w > 0 && h > 0 {
				return w, h, true
			}
		}
	case "VP8L":
		if data[20] == 0x2f {
			bits := binary.LittleEndian.Uint32(data[21:25])
			w := int(bits&0x3FFF) + 1
			h := int((bits>>14)&0x3FFF) + 1
			if w > 0 && h > 0 {
				return w, h, true
			}
		}
	case "VP8X":
		w := (int(data[24]) | int(data[25])<<8 | int(data[26])<<16) + 1
		h := (int(data[27]) | int(data[28])<<8 | int(data[29])<<16) + 1
		if w > 0 && h > 0 {
			return w, h, true
		}
	}
	return 0, 0, false
}

// --- Memory Budget Enforcement ---

func (t *Terminal) totalImageBytes() int64 {
	return t.Main.Graphics.byteSize() + t.Alt.Graphics.byteSize()
}

func (t *Terminal) enforceImageBudget() {
	if t.totalImageBytes() <= maxSessionImageBytes {
		return
	}
	t.pruneOrphanedAnonKittyImages()
	if t.totalImageBytes() <= maxSessionImageBytes {
		return
	}

	type evictItem struct {
		kind    byte // 'k' kitty img, 's' sixel, 'i' iterm2
		alt     bool
		seq     uint64
		kittyID uint32
		visible bool
	}

	visTopMain := t.Main.BaseLine + int64(len(t.Main.Scrollback))
	isMainRowVisible := func(absRow int64, rows int) bool {
		return absRow+int64(max(rows, 1))-1 >= visTopMain
	}
	isMainKittyVisible := func(id uint32) bool {
		for _, p := range t.Main.Graphics.Kitty {
			if p.ImageID == id && (p.Virtual || p.ParentID > 0 || isMainRowVisible(p.AbsRow, p.Rows)) {
				return true
			}
		}
		return false
	}

	var items []evictItem
	for id, img := range t.Main.Graphics.KittyImages {
		items = append(items, evictItem{
			kind:    'k',
			alt:     false,
			seq:     img.Seq,
			kittyID: id,
			visible: isMainKittyVisible(id),
		})
	}
	for id, img := range t.Alt.Graphics.KittyImages {
		items = append(items, evictItem{
			kind:    'k',
			alt:     true,
			seq:     img.Seq,
			kittyID: id,
			visible: t.InAltScreen,
		})
	}
	for _, p := range t.Main.Graphics.Sixel {
		items = append(items, evictItem{kind: 's', seq: p.Seq, visible: isMainRowVisible(p.AbsRow, p.Rows)})
	}
	for _, p := range t.Alt.Graphics.Sixel {
		items = append(items, evictItem{kind: 's', alt: true, seq: p.Seq, visible: t.InAltScreen})
	}
	for _, p := range t.Main.Graphics.ITerm2 {
		items = append(items, evictItem{kind: 'i', seq: p.Seq, visible: isMainRowVisible(p.AbsRow, p.Rows)})
	}
	for _, p := range t.Alt.Graphics.ITerm2 {
		items = append(items, evictItem{kind: 'i', alt: true, seq: p.Seq, visible: t.InAltScreen})
	}

	// Evict non-visible (scrollback/unplaced) oldest images first, then oldest visible images.
	sort.Slice(items, func(i, j int) bool {
		if items[i].visible != items[j].visible {
			return !items[i].visible
		}
		return items[i].seq < items[j].seq
	})

	for _, it := range items {
		if t.totalImageBytes() <= maxSessionImageBytes {
			break
		}
		sc := t.Main
		if it.alt {
			sc = t.Alt
		}
		switch it.kind {
		case 'k':
			sc.Graphics.removeKittyPlacementsByImageID(it.kittyID)
			if img, ok := sc.Graphics.KittyImages[it.kittyID]; ok {
				if img.Number > 0 && sc.Graphics.KittyByNumber[img.Number] == it.kittyID {
					delete(sc.Graphics.KittyByNumber, img.Number)
				}
				delete(sc.Graphics.KittyImages, it.kittyID)
			}
		case 's':
			for idx, p := range sc.Graphics.Sixel {
				if p.Seq == it.seq {
					sc.Graphics.Sixel = append(sc.Graphics.Sixel[:idx], sc.Graphics.Sixel[idx+1:]...)
					break
				}
			}
		case 'i':
			for idx, p := range sc.Graphics.ITerm2 {
				if p.Seq == it.seq {
					sc.Graphics.ITerm2 = append(sc.Graphics.ITerm2[:idx], sc.Graphics.ITerm2[idx+1:]...)
					break
				}
			}
		}
	}
}

func ceilDiv(a, b int) int {
	if b <= 0 {
		return 0
	}
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

// --- Replay Encoding Helpers ---

func writeKittyImageTransmit(buf *bytes.Buffer, img *KittyImage) {
	if len(img.Data) == 0 {
		return
	}
	encBuf := make([]byte, base64.StdEncoding.EncodedLen(kittyChunkRawSize))
	total := len(img.Data)
	for off := 0; off < total; off += kittyChunkRawSize {
		end := off + kittyChunkRawSize
		more := 1
		if end >= total {
			end = total
			more = 0
		}
		chunk := img.Data[off:end]
		n := base64.StdEncoding.EncodedLen(len(chunk))
		base64.StdEncoding.Encode(encBuf[:n], chunk)

		buf.WriteString("\x1b_G")
		if off == 0 {
			fmt.Fprintf(buf, "a=t,q=2,t=d,f=%d,i=%d", img.Format, img.ID)
			if img.Format != 100 && img.PixelW > 0 && img.PixelH > 0 {
				fmt.Fprintf(buf, ",s=%d,v=%d", img.PixelW, img.PixelH)
			}
			if img.Compressed {
				buf.WriteString(",o=z")
			}
			if more == 1 {
				buf.WriteString(",m=1")
			}
		} else {
			fmt.Fprintf(buf, "m=%d", more)
		}
		buf.WriteByte(';')
		buf.Write(encBuf[:n])
		buf.WriteString("\x1b\\")
	}

	// Replay any animation frames (a=f) and animation state (a=a).
	for _, fr := range img.Frames {
		if len(fr.Data) == 0 {
			continue
		}
		ftotal := len(fr.Data)
		for off := 0; off < ftotal; off += kittyChunkRawSize {
			end := off + kittyChunkRawSize
			more := 1
			if end >= ftotal {
				end = ftotal
				more = 0
			}
			chunk := fr.Data[off:end]
			n := base64.StdEncoding.EncodedLen(len(chunk))
			base64.StdEncoding.Encode(encBuf[:n], chunk)

			buf.WriteString("\x1b_G")
			if off == 0 {
				fmt.Fprintf(buf, "a=f,q=2,t=d,i=%d", img.ID)
				if fr.RawKeys != "" {
					buf.WriteByte(',')
					buf.WriteString(fr.RawKeys)
				}
				if more == 1 {
					buf.WriteString(",m=1")
				}
			} else {
				fmt.Fprintf(buf, "m=%d", more)
			}
			buf.WriteByte(';')
			buf.Write(encBuf[:n])
			buf.WriteString("\x1b\\")
		}
	}
	if img.AnimCtrl != "" {
		fmt.Fprintf(buf, "\x1b_Ga=a,q=2,i=%d,%s\x1b\\", img.ID, img.AnimCtrl)
	}
}

func writeKittyPlacement(buf *bytes.Buffer, p KittyPlacement) {
	fmt.Fprintf(buf, "\x1b_Ga=p,q=2,i=%d", p.ImageID)
	if p.PlacementID > 0 {
		fmt.Fprintf(buf, ",p=%d", p.PlacementID)
	}
	if p.Virtual {
		buf.WriteString(",U=1")
	} else if p.ParentID > 0 {
		fmt.Fprintf(buf, ",P=%d", p.ParentID)
		if p.ParentPlace > 0 {
			fmt.Fprintf(buf, ",Q=%d", p.ParentPlace)
		}
		if p.RelH != 0 {
			fmt.Fprintf(buf, ",H=%d", p.RelH)
		}
		if p.RelV != 0 {
			fmt.Fprintf(buf, ",V=%d", p.RelV)
		}
	} else {
		buf.WriteString(",C=1")
	}
	if p.OrigCols > 0 {
		fmt.Fprintf(buf, ",c=%d", p.OrigCols)
	}
	if p.OrigRows > 0 {
		fmt.Fprintf(buf, ",r=%d", p.OrigRows)
	}
	if p.SrcX > 0 {
		fmt.Fprintf(buf, ",x=%d", p.SrcX)
	}
	if p.SrcY > 0 {
		fmt.Fprintf(buf, ",y=%d", p.SrcY)
	}
	if p.SrcW > 0 {
		fmt.Fprintf(buf, ",w=%d", p.SrcW)
	}
	if p.SrcH > 0 {
		fmt.Fprintf(buf, ",h=%d", p.SrcH)
	}
	if p.CellXOffset > 0 {
		fmt.Fprintf(buf, ",X=%d", p.CellXOffset)
	}
	if p.CellYOffset > 0 {
		fmt.Fprintf(buf, ",Y=%d", p.CellYOffset)
	}
	if p.ZIndex != 0 {
		fmt.Fprintf(buf, ",z=%d", p.ZIndex)
	}
	buf.WriteString("\x1b\\")
}

func writeSixelPlacement(buf *bytes.Buffer, p SixelPlacement) {
	buf.WriteString("\x1bP")
	buf.WriteString(p.Params)
	buf.WriteByte('q')
	buf.Write(p.Data)
	buf.WriteString("\x1b\\")
}

func writeITerm2Placement(buf *bytes.Buffer, p ITerm2Placement) {
	buf.WriteString("\x1b]1337;File=")
	buf.WriteString(p.Args)
	buf.WriteByte(':')
	buf.Write(p.Base64Data)
	buf.WriteString("\x1b\\")
}
