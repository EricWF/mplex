package vt

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestKittyQueryAndQuietReplies(t *testing.T) {
	term := New(24, 80, 100)
	var replies []string
	term.OnQueryReply = func(r []byte) {
		replies = append(replies, string(r))
	}

	// Standard Kitty probe query.
	term.Write([]byte("\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\"))
	// Quiet q=1 suppresses OK.
	term.Write([]byte("\x1b_Gi=32,s=1,v=1,a=q,t=d,f=24,q=1;AAAA\x1b\\"))
	// Query with no id/number still replies ;OK.
	term.Write([]byte("\x1b_Gs=1,v=1,a=q,t=d,f=24;AAAA\x1b\\"))
	// Explicit ID transmit with q=0 replies OK; q=1 silent; anonymous silent.
	pngBytes := makeTestPNG(t, 20, 20, color.RGBA{255, 0, 0, 255})
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	term.Write([]byte("\x1b_Ga=t,f=100,i=5;" + b64 + "\x1b\\"))
	term.Write([]byte("\x1b_Ga=t,f=100,i=6,q=1;" + b64 + "\x1b\\"))
	term.Write([]byte("\x1b_Ga=T,f=100;" + b64 + "\x1b\\"))
	// Put on missing image replies ENOENT unless q=2.
	term.Write([]byte("\x1b_Ga=p,i=999\x1b\\"))
	term.Write([]byte("\x1b_Ga=p,i=999,q=2\x1b\\"))

	// Probe with Caps.Kitty=false yields no reply.
	term.Caps.Kitty = false
	term.Write([]byte("\x1b_Gi=33,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\"))

	want := []string{
		"\x1b_Gi=31;OK\x1b\\",
		"\x1b_G;OK\x1b\\",
		"\x1b_Gi=5;OK\x1b\\",
		"\x1b_Gi=999;ENOENT:Image not found\x1b\\",
	}
	if len(replies) != len(want) {
		t.Fatalf("got %d replies %q, want %d %q", len(replies), replies, len(want), want)
	}
	for i := range want {
		if replies[i] != want[i] {
			t.Fatalf("reply[%d] = %q, want %q", i, replies[i], want[i])
		}
	}
}

func TestKittyChunkedTransmitDisplayAndScrollbackReplayRoundTrip(t *testing.T) {
	termA := New(10, 40, 200)
	termA.SetPixelSize(400, 200) // cell = 10x20

	png1 := makeTestPNG(t, 40, 40, color.RGBA{10, 120, 240, 255}) // 4x2 cells
	png2 := makeTestPNG(t, 30, 60, color.RGBA{240, 50, 50, 255})  // 3x3 cells
	b64_1 := base64.StdEncoding.EncodeToString(png1)
	b64_2 := base64.StdEncoding.EncodeToString(png2)

	termA.Write([]byte("header-0\r\nheader-1\r\n"))

	// Send png1 in 3 chunks with a=T (default C=0 cursor movement) split across arbitrary byte chunks.
	mid1 := len(b64_1) / 3
	mid2 := (2 * len(b64_1)) / 3
	chunkedSeq := fmt.Sprintf(
		"\x1b_Ga=T,f=100,i=7,m=1;%s\x1b\\\x1b_Gm=1;%s\x1b\\\x1b_Gm=0;%s\x1b\\",
		b64_1[:mid1], b64_1[mid1:mid2], b64_1[mid2:],
	)
	for i := 0; i < len(chunkedSeq); i += 7 {
		end := min(i+7, len(chunkedSeq))
		termA.Write([]byte(chunkedSeq[i:end]))
	}
	termA.Write([]byte("\r\n"))

	// Push 15 more lines so image 7 scrolls well into scrollback!
	for i := 0; i < 15; i++ {
		termA.Write([]byte(fmt.Sprintf("log-line-%02d\r\n", i)))
	}

	// Transmit png2 separately (a=t) and place it on visible screen with C=1, explicit c/r, z=-1.
	termA.Write([]byte("\x1b_Ga=t,f=100,i=8;" + b64_2 + "\x1b\\"))
	termA.Write([]byte("\x1b[3;5H\x1b_Ga=p,i=8,p=2,c=6,r=3,z=-1,C=1\x1b\\"))
	termA.Write([]byte("\x1b[10;1Hprompt$ "))

	if len(termA.Main.Scrollback) < 5 {
		t.Fatalf("expected scrollback >= 5, got %d", len(termA.Main.Scrollback))
	}
	if len(termA.Main.Graphics.Kitty) != 2 {
		t.Fatalf("expected 2 Kitty placements on termA, got %d", len(termA.Main.Graphics.Kitty))
	}

	// Dirty outer terminal B has a stale Kitty image i=99 that must be wiped on replay!
	termB := New(10, 40, 200)
	termB.SetPixelSize(400, 200)
	termB.Write([]byte("\x1b_Ga=T,f=100,i=99;" + b64_1 + "\x1b\\OLD TEXT"))

	replay := termA.BuildReplay(200)
	// Verify every Kitty APC in replay carries q=2 so outer terminal stays silent.
	for idx := 0; idx < len(replay); {
		pos := bytes.Index(replay[idx:], []byte("\x1b_G"))
		if pos < 0 {
			break
		}
		start := idx + pos + 3
		end := bytes.Index(replay[start:], []byte("\x1b\\"))
		if end < 0 {
			t.Fatalf("unterminated Kitty APC in replay")
		}
		apc := string(replay[start : start+end])
		// Continuation chunks (m=0/m=1 without a=) inherit q=2 from first chunk.
		if strings.Contains(apc, "a=") && !strings.Contains(apc, "q=2") {
			t.Fatalf("replayed Kitty APC missing q=2: %q", apc)
		}
		idx = start + end + 2
	}

	termB.Write(replay)

	assertTerminalScreenEq(t, "kitty-main", termA.Main, termB.Main)
	if _, stale := termB.Main.Graphics.KittyImages[99]; stale {
		t.Fatalf("stale Kitty image i=99 survived replay")
	}
	if len(termB.Main.Graphics.KittyImages) != 2 {
		t.Fatalf("termB KittyImages count = %d, want 2", len(termB.Main.Graphics.KittyImages))
	}
	if !bytes.Equal(termB.Main.Graphics.KittyImages[7].Data, png1) {
		t.Fatalf("replayed PNG data mismatch for i=7")
	}
	if !bytes.Equal(termB.Main.Graphics.KittyImages[8].Data, png2) {
		t.Fatalf("replayed PNG data mismatch for i=8")
	}
	if len(termB.Main.Graphics.Kitty) != 2 {
		t.Fatalf("termB placements = %d, want 2", len(termB.Main.Graphics.Kitty))
	}

	// Verify exact placement positions (one in scrollback, one visible) match termA!
	pA0, pB0 := termA.Main.Graphics.Kitty[0], termB.Main.Graphics.Kitty[0]
	if pA0.ImageID != pB0.ImageID || pA0.AbsRow != pB0.AbsRow || pA0.Col != pB0.Col || pA0.Cols != pB0.Cols || pA0.Rows != pB0.Rows {
		t.Fatalf("scrollback placement mismatch:\n got: %+v\nwant: %+v", pB0, pA0)
	}
	pA1, pB1 := termA.Main.Graphics.Kitty[1], termB.Main.Graphics.Kitty[1]
	if pA1.ImageID != pB1.ImageID || pA1.PlacementID != pB1.PlacementID ||
		pA1.AbsRow != pB1.AbsRow || pA1.Col != pB1.Col ||
		pA1.OrigCols != pB1.OrigCols || pA1.OrigRows != pB1.OrigRows || pA1.ZIndex != pB1.ZIndex {
		t.Fatalf("visible placement mismatch:\n got: %+v\nwant: %+v", pB1, pA1)
	}

	// Idempotency: replay termB into termC.
	termC := New(10, 40, 200)
	termC.SetPixelSize(400, 200)
	termC.Write(termB.BuildReplay(200))
	assertTerminalScreenEq(t, "kitty-idempotent", termB.Main, termC.Main)
	if len(termC.Main.Graphics.Kitty) != 2 || termC.Main.Graphics.Kitty[0].AbsRow != pA0.AbsRow || termC.Main.Graphics.Kitty[1].AbsRow != pA1.AbsRow {
		t.Fatalf("second replay shifted placements: %+v", termC.Main.Graphics.Kitty)
	}
}

func TestKittyFileAndTempFileMedium(t *testing.T) {
	pngBytes := makeTestPNG(t, 20, 20, color.RGBA{0, 200, 100, 255})

	// 1. Regular file (t=f): read into memory, never deleted even when detached.
	regFile := filepath.Join(t.TempDir(), "chart.png")
	if err := os.WriteFile(regFile, pngBytes, 0o600); err != nil {
		t.Fatalf("write regFile: %v", err)
	}

	// 2. Temp file (t=t) with Kitty's required "tty-graphics-protocol" marker under /tmp.
	tmpDir, err := os.MkdirTemp("/tmp", "mplex-kimg-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	tmpAttached := filepath.Join(tmpDir, "tty-graphics-protocol-attached.png")
	tmpDetached := filepath.Join(tmpDir, "tty-graphics-protocol-detached.png")
	tmpProbe := filepath.Join(tmpDir, "tty-graphics-protocol-probe.bin")
	for _, p := range []string{tmpAttached, tmpDetached, tmpProbe} {
		if err := os.WriteFile(p, pngBytes, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	// Attached mode (OnQueryReply == nil): MUST NOT delete t=t temp file!
	term := New(10, 40, 100)
	term.Write([]byte("\x1b_Ga=T,f=100,t=t,i=1;" + base64.StdEncoding.EncodeToString([]byte(tmpAttached)) + "\x1b\\"))
	if _, err := os.Stat(tmpAttached); err != nil {
		t.Fatalf("attached mode unexpectedly deleted temp file: %v", err)
	}
	if img := term.Main.Graphics.KittyImages[1]; img == nil || !bytes.Equal(img.Data, pngBytes) {
		t.Fatalf("attached mode did not capture t=t image bytes")
	}

	// Delete tmpAttached (simulating outer terminal unlinking it) and verify replay still works via t=d!
	_ = os.Remove(tmpAttached)
	termB := New(10, 40, 100)
	termB.Write(term.BuildReplay(100))
	if img := termB.Main.Graphics.KittyImages[1]; img == nil || !bytes.Equal(img.Data, pngBytes) {
		t.Fatalf("replayed t=t image missing after temp file deletion")
	}

	// Detached mode (OnQueryReply != nil): MUST read AND unlink t=t, MUST NOT unlink t=f!
	var replies []string
	term.OnQueryReply = func(r []byte) { replies = append(replies, string(r)) }
	term.Write([]byte("\x1b_Ga=T,f=100,t=t,i=2;" + base64.StdEncoding.EncodeToString([]byte(tmpDetached)) + "\x1b\\"))
	term.Write([]byte("\x1b_Ga=T,f=100,t=f,i=3;" + base64.StdEncoding.EncodeToString([]byte(regFile)) + "\x1b\\"))
	term.Write([]byte("\x1b_Ga=q,f=100,t=t,i=31;" + base64.StdEncoding.EncodeToString([]byte(tmpProbe)) + "\x1b\\"))

	if _, err := os.Stat(tmpDetached); !os.IsNotExist(err) {
		t.Fatalf("detached mode did not unlink t=t temp file (err=%v)", err)
	}
	if _, err := os.Stat(tmpProbe); !os.IsNotExist(err) {
		t.Fatalf("detached mode did not unlink a=q,t=t probe temp file (err=%v)", err)
	}
	if _, err := os.Stat(regFile); err != nil {
		t.Fatalf("detached mode unexpectedly deleted t=f regular file: %v", err)
	}
	if len(replies) != 3 || replies[0] != "\x1b_Gi=2;OK\x1b\\" || replies[1] != "\x1b_Gi=3;OK\x1b\\" || replies[2] != "\x1b_Gi=31;OK\x1b\\" {
		t.Fatalf("unexpected detached file replies: %q", replies)
	}
}

func TestKittyUnicodePlaceholdersReplayAndCaptureFiltering(t *testing.T) {
	termA := New(8, 30, 100)
	pngBytes := makeTestPNG(t, 40, 40, color.RGBA{20, 200, 220, 255})
	b64 := base64.StdEncoding.EncodeToString(pngBytes)

	// Transmit image i=12 and create virtual placement U=1, p=3, c=4, r=2.
	termA.Write([]byte("\x1b_Ga=t,f=100,i=12;" + b64 + "\x1b\\"))
	termA.Write([]byte("\x1b_Ga=p,U=1,i=12,p=3,c=4,r=2\x1b\\"))
	// Write placeholder cells (U+10EEEE + combining diacritics) with fg RGB & underline color.
	termA.Write([]byte("AB \x1b[38;2;0;0;12;58:2::0:0:3m\U0010EEEE\u0305\u0305\U0010EEEE\u0305\u030D\x1b[0m CD"))

	// Capture & Preview must strip U+10EEEE and its combining diacritics cleanly.
	captured := termA.Capture(CaptureOptions{})
	if len(captured) == 0 || strings.ContainsRune(captured[0], kittyPlaceholderRune) || strings.ContainsRune(captured[0], '\u0305') {
		t.Fatalf("capture leaked Kitty placeholder rune/diacritic: %q", captured)
	}
	if captured[0] != "AB    CD" {
		t.Fatalf("capture line = %q, want %q", captured[0], "AB    CD")
	}
	preview := termA.RenderPreview(4, 30)
	if len(preview) == 0 || strings.ContainsRune(preview[0], kittyPlaceholderRune) || strings.ContainsRune(preview[0], '\u0305') {
		t.Fatalf("preview leaked Kitty placeholder rune/diacritic: %q", preview)
	}

	// Replay MUST preserve virtual placement AND exact U+10EEEE + combining diacritics + colors!
	termB := New(8, 30, 100)
	termB.Write(termA.BuildReplay(100))

	if len(termB.Main.Graphics.Kitty) != 1 || !termB.Main.Graphics.Kitty[0].Virtual {
		t.Fatalf("virtual placement lost on replay: %+v", termB.Main.Graphics.Kitty)
	}
	vp := termB.Main.Graphics.Kitty[0]
	if vp.ImageID != 12 || vp.PlacementID != 3 || vp.OrigCols != 4 || vp.OrigRows != 2 {
		t.Fatalf("virtual placement fields mismatch: %+v", vp)
	}
	c3 := termB.Main.Lines[0].Cells[3]
	if c3.Rune != kittyPlaceholderRune || c3.Extra != "\u0305\u0305" {
		t.Fatalf("placeholder cell 3 lost on replay: rune=%U extra=%q", c3.Rune, c3.Extra)
	}
	if c3.Style.Fg != (Color{Kind: ColorRGB, R: 0, G: 0, B: 12}) || c3.Style.UnderlineColor != (Color{Kind: ColorRGB, R: 0, G: 0, B: 3}) {
		t.Fatalf("placeholder cell colors mismatch: fg=%+v ul=%+v", c3.Style.Fg, c3.Style.UnderlineColor)
	}
}

func TestKittyAltScreenIsolationAndDeleteSelectors(t *testing.T) {
	termA := New(10, 40, 100)
	pngBytes := makeTestPNG(t, 20, 20, color.RGBA{100, 100, 255, 255})
	b64 := base64.StdEncoding.EncodeToString(pngBytes)

	// Main screen image i=1.
	termA.Write([]byte("MAIN_LINE\r\n\x1b_Ga=T,f=100,i=1,c=4,r=2;" + b64 + "\x1b\\"))

	// Enter alt screen and place i=2 (p=1, p=2) and i=3 (z=5).
	termA.Write([]byte("\x1b[?1049h\x1b[1;1HALT_UI"))
	termA.Write([]byte("\x1b[2;2H\x1b_Ga=T,f=100,i=2,p=1,c=4,r=2,C=1;" + b64 + "\x1b\\"))
	termA.Write([]byte("\x1b[5;2H\x1b_Ga=p,i=2,p=2,c=4,r=2,C=1\x1b\\"))
	termA.Write([]byte("\x1b[2;10H\x1b_Ga=T,f=100,i=3,c=4,r=2,z=5,C=1;" + b64 + "\x1b\\"))

	// Delete only placement p=1 of i=2 (lowercase d=i keeps image 2 and p=2).
	termA.Write([]byte("\x1b_Ga=d,d=i,i=2,p=1\x1b\\"))
	if len(termA.Alt.Graphics.Kitty) != 2 {
		t.Fatalf("after d=i p=1, alt placements = %d, want 2", len(termA.Alt.Graphics.Kitty))
	}
	// Delete by z-index z=5 with uppercase Z frees image 3 data too.
	termA.Write([]byte("\x1b_Ga=d,d=Z,z=5\x1b\\"))
	if _, exists := termA.Alt.Graphics.KittyImages[3]; exists {
		t.Fatalf("d=Z did not free image 3 data")
	}
	if len(termA.Alt.Graphics.Kitty) != 1 || termA.Alt.Graphics.Kitty[0].ImageID != 2 || termA.Alt.Graphics.Kitty[0].PlacementID != 2 {
		t.Fatalf("unexpected alt placements after d=Z: %+v", termA.Alt.Graphics.Kitty)
	}

	// Also place a DIFFERENT image reusing i=1 on Alt screen to prove per-screen ID isolation!
	pngAlt1 := makeTestPNG(t, 20, 20, color.RGBA{255, 255, 0, 255})
	b64Alt1 := base64.StdEncoding.EncodeToString(pngAlt1)
	termA.Write([]byte("\x1b[7;2H\x1b_Ga=T,f=100,i=1,c=4,r=2,C=1;" + b64Alt1 + "\x1b\\"))

	// Replay while in alt screen -> preserves BOTH main screen (i=1) and alt screen (i=2, i=1) independently!
	termB := New(10, 40, 100)
	termB.Write(termA.BuildReplay(100))
	if !termB.InAltScreen {
		t.Fatalf("expected termB in alt screen")
	}
	if len(termB.Main.Graphics.Kitty) != 1 || termB.Main.Graphics.Kitty[0].ImageID != 1 {
		t.Fatalf("main screen Kitty placement lost under alt screen: %+v", termB.Main.Graphics.Kitty)
	}
	if !bytes.Equal(termB.Main.Graphics.KittyImages[1].Data, pngBytes) {
		t.Fatalf("main screen i=1 data was clobbered by alt screen i=1")
	}
	if len(termB.Alt.Graphics.Kitty) != 2 || !bytes.Equal(termB.Alt.Graphics.KittyImages[1].Data, pngAlt1) {
		t.Fatalf("alt screen Kitty placements/data lost: placements=%+v", termB.Alt.Graphics.Kitty)
	}

	// Exit alt screen on both -> alt placements cleared, main screen i=1 remains intact!
	termA.Write([]byte("\x1b[?1049l"))
	termB.Write([]byte("\x1b[?1049l"))
	if len(termB.Alt.Graphics.Kitty) != 0 {
		t.Fatalf("expected alt placements cleared on exit")
	}
	if len(termB.Main.Graphics.Kitty) != 1 || termB.Main.Graphics.Kitty[0].ImageID != 1 {
		t.Fatalf("main placement disturbed on alt exit: %+v", termB.Main.Graphics.Kitty)
	}
}

func TestKittyImageNumberSnoopRemappingAndAnimationRelative(t *testing.T) {
	termA := New(10, 40, 100)
	// Attached mode: app transmits with I=5 (no i), outer terminal replies i=77,I=5;OK.
	rawRGB := bytes.Repeat([]byte{255, 0, 128}, 10*20)
	b64 := base64.StdEncoding.EncodeToString(rawRGB)
	termA.Write([]byte("\x1b_Ga=T,f=24,s=10,v=20,I=5,p=1;" + b64 + "\x1b\\"))
	termA.SnoopClientInput([]byte("\x1b_Gi=77,I=5;OK\x1b\\"))

	if !termA.Graphics.SnoopedKittyOK {
		t.Fatalf("expected SnoopedKittyOK=true")
	}
	if termA.Main.Graphics.KittyImages[77] == nil {
		t.Fatalf("expected image remapped to i=77, got keys: %v", termA.Main.Graphics.KittyImages)
	}
	if len(termA.Main.Graphics.Kitty) != 1 || termA.Main.Graphics.Kitty[0].ImageID != 77 {
		t.Fatalf("placement not remapped to i=77: %+v", termA.Main.Graphics.Kitty)
	}

	// Add animation frame, animation control, and relative placement attached to i=77,p=1.
	termA.Write([]byte("\x1b_Ga=f,i=77,f=24,s=10,v=20,z=100;" + b64 + "\x1b\\"))
	termA.Write([]byte("\x1b_Ga=a,i=77,s=3,v=1\x1b\\"))
	termA.Write([]byte("\x1b_Ga=p,i=77,p=2,P=77,Q=1,H=3,V=1,c=2,r=2\x1b\\"))

	termB := New(10, 40, 100)
	termB.Write(termA.BuildReplay(100))

	imgB := termB.Main.Graphics.KittyImages[77]
	if imgB == nil || len(imgB.Frames) != 1 || imgB.AnimCtrl != "s=3,v=1" {
		t.Fatalf("animation state lost on replay: img=%+v", imgB)
	}
	if len(termB.Main.Graphics.Kitty) != 2 {
		t.Fatalf("expected 2 placements (parent + relative), got %+v", termB.Main.Graphics.Kitty)
	}
	rel := termB.Main.Graphics.Kitty[1]
	if rel.ParentID != 77 || rel.ParentPlace != 1 || rel.RelH != 3 || rel.RelV != 1 {
		t.Fatalf("relative placement mismatch: %+v", rel)
	}
}

func TestSixelTrackingCursorModesAndScrollbackReplayRoundTrip(t *testing.T) {
	termA := New(10, 40, 200)
	termA.SetPixelSize(400, 200) // cell = 10x20

	// 40x40 pixel Sixel (exact 2 rows tall -> tests zero extra-scroll on replay!).
	sixel40x40 := `"1;1;40;40#0;2;100;0;0#0!40~-!40~-!40~-!40~-!40~-!40~-!40~`
	termA.Write([]byte("before-sixel\r\n"))
	termA.Write([]byte("\x1bP0;1;0q" + sixel40x40 + "\x1b\\"))
	termA.Write([]byte("after-sixel-1\r\n"))

	// Scroll first sixel into scrollback.
	for i := 0; i < 12; i++ {
		termA.Write([]byte(fmt.Sprintf("mid-%02d\r\n", i)))
	}

	// Place a second sixel on visible screen with ?8452h (cursor right).
	termA.Write([]byte("\x1b[?8452h\x1b[4;3H\x1bP0;1;0q" + sixel40x40 + "\x1b\\RIGHT_OF_SIXEL"))

	if len(termA.Main.Graphics.Sixel) != 2 {
		t.Fatalf("expected 2 Sixel placements on termA, got %d", len(termA.Main.Graphics.Sixel))
	}
	if termA.Main.Graphics.Sixel[0].PixelW != 40 || termA.Main.Graphics.Sixel[0].PixelH != 42 {
		t.Fatalf("unexpected Sixel dims: %dx%d", termA.Main.Graphics.Sixel[0].PixelW, termA.Main.Graphics.Sixel[0].PixelH)
	}

	termB := New(10, 40, 200)
	termB.SetPixelSize(400, 200)
	termB.Write(termA.BuildReplay(200))

	assertTerminalScreenEq(t, "sixel-main", termA.Main, termB.Main)
	if !termB.SixelCursorRight {
		t.Fatalf("expected ?8452 SixelCursorRight restored on termB")
	}
	if len(termB.Main.Graphics.Sixel) != 2 {
		t.Fatalf("termB Sixel placements = %d, want 2", len(termB.Main.Graphics.Sixel))
	}
	for i := 0; i < 2; i++ {
		a, b := termA.Main.Graphics.Sixel[i], termB.Main.Graphics.Sixel[i]
		if a.AbsRow != b.AbsRow || a.Col != b.Col || a.Params != b.Params || !bytes.Equal(a.Data, b.Data) {
			t.Fatalf("Sixel[%d] mismatch:\n got: %+v\nwant: %+v", i, b, a)
		}
	}
}

func TestITerm2InlineAndMultipartReplayRoundTrip(t *testing.T) {
	termA := New(10, 40, 200)
	termA.SetPixelSize(400, 200) // cell = 10x20

	pngBytes := makeTestPNG(t, 50, 40, color.RGBA{255, 180, 0, 255}) // 5x2 cells
	b64 := base64.StdEncoding.EncodeToString(pngBytes)

	termA.Write([]byte("start\r\n"))
	// Direct inline image.
	termA.Write([]byte("\x1b]1337;File=inline=1;width=5;height=2:" + b64 + "\x07\r\n"))
	// Non-inline file download (inline=0) must be ignored.
	termA.Write([]byte("\x1b]1337;File=inline=0:" + b64 + "\x07"))

	for i := 0; i < 11; i++ {
		termA.Write([]byte(fmt.Sprintf("row-%02d\r\n", i)))
	}

	// Multipart inline image on visible screen.
	half := len(b64) / 2
	termA.Write([]byte("\x1b]1337;MultipartFile=inline=1;width=40px;preserveAspectRatio=1\x07"))
	termA.Write([]byte("\x1b]1337;FilePart=" + b64[:half] + "\x07"))
	termA.Write([]byte("\x1b]1337;FilePart=" + b64[half:] + "\x07"))
	termA.Write([]byte("\x1b]1337;FileEnd\x07\r\ndone"))

	if len(termA.Main.Graphics.ITerm2) != 2 {
		t.Fatalf("expected 2 iTerm2 placements, got %d", len(termA.Main.Graphics.ITerm2))
	}

	termB := New(10, 40, 200)
	termB.SetPixelSize(400, 200)
	termB.Write(termA.BuildReplay(200))

	assertTerminalScreenEq(t, "iterm2-main", termA.Main, termB.Main)
	if len(termB.Main.Graphics.ITerm2) != 2 {
		t.Fatalf("termB iTerm2 placements = %d, want 2", len(termB.Main.Graphics.ITerm2))
	}
	for i := 0; i < 2; i++ {
		a, b := termA.Main.Graphics.ITerm2[i], termB.Main.Graphics.ITerm2[i]
		if a.AbsRow != b.AbsRow || a.Col != b.Col || a.Args != b.Args || !bytes.Equal(a.Base64Data, b.Base64Data) {
			t.Fatalf("iTerm2[%d] mismatch:\n got: %+v\nwant: %+v", i, b, a)
		}
	}
}

func TestDetachedGraphicsQueriesAndSnooping(t *testing.T) {
	term := New(24, 80, 100)
	term.SetPixelSize(960, 528) // cell = 12x22
	var replies []string
	term.OnQueryReply = func(r []byte) {
		replies = append(replies, string(r))
	}

	term.Write([]byte("\x1b[14t"))              // window pixel size
	term.Write([]byte("\x1b[16t"))              // cell pixel size
	term.Write([]byte("\x1b[18t"))              // window char size
	term.Write([]byte("\x1b[?1;1S"))            // XTSMGRAPHICS color registers
	term.Write([]byte("\x1b[?2;1S"))            // XTSMGRAPHICS geometry
	term.Write([]byte("\x1b]1337;ReportCellSize\x07"))
	term.Write([]byte("\x1b[?8452h\x1b[?8452$p")) // DECRQM Sixel cursor right

	want := []string{
		"\x1b[4;528;960t",
		"\x1b[6;22;12t",
		"\x1b[8;24;80t",
		"\x1b[?1;0;1024S",
		"\x1b[?2;0;960;528S",
		"\x1b]1337;ReportCellSize=22;12;1.0\x1b\\",
		"\x1b[?8452;1$y",
	}
	if len(replies) != len(want) {
		t.Fatalf("got %d replies %q, want %d %q", len(replies), replies, len(want), want)
	}
	for i := range want {
		if replies[i] != want[i] {
			t.Fatalf("reply[%d] = %q, want %q", i, replies[i], want[i])
		}
	}

	// Test snooping back-to-back outer terminal replies (Kitty OK + Ghostty DA1 without Sixel + XTVERSION + cell size).
	term2 := New(24, 80, 100)
	term2.SnoopClientInput([]byte("\x1b_Gi=31;OK\x1b\\\x1b[?62;22;52c\x1bP>|ghostty 1.1.3\x1b\\\x1b[6;24;12t"))
	if !term2.Graphics.SnoopedKittyOK {
		t.Fatalf("expected SnoopedKittyOK=true")
	}
	if term2.CachedDA1 != "\x1b[?62;22;52c" || term2.Caps.Sixel {
		t.Fatalf("expected Ghostty DA1 snooped with Caps.Sixel=false, got da1=%q sixel=%v", term2.CachedDA1, term2.Caps.Sixel)
	}
	if term2.CachedXTVersion != "\x1bP>|ghostty 1.1.3\x1b\\" {
		t.Fatalf("CachedXTVersion = %q", term2.CachedXTVersion)
	}
	if term2.CellHeightPx() != 24 || term2.CellWidthPx() != 12 {
		t.Fatalf("snooped cell size = %dx%d, want 12x24", term2.CellWidthPx(), term2.CellHeightPx())
	}

	// Verify XTVERSION reply uses cached outer version and XTSMGRAPHICS returns failure when Caps.Sixel=false.
	replies = nil
	term2.OnQueryReply = func(r []byte) { replies = append(replies, string(r)) }
	term2.Write([]byte("\x1b[>q\x1b[?2;1S"))
	if len(replies) != 2 || replies[0] != "\x1bP>|ghostty 1.1.3\x1b\\" || replies[1] != "\x1b[?2;3S" {
		t.Fatalf("unexpected replies after snooping Ghostty: %q", replies)
	}
}

func TestDetectGraphicsCaps(t *testing.T) {
	cases := []struct {
		name    string
		term    string
		prog    string
		env     []string
		want    GraphicsCaps
		certain bool
	}{
		{"ghostty", "xterm-ghostty", "ghostty", nil, GraphicsCaps{Kitty: true}, true},
		{"kitty", "xterm-kitty", "", nil, GraphicsCaps{Kitty: true}, true},
		{"wezterm", "xterm-256color", "WezTerm", nil, GraphicsCaps{Kitty: true, Sixel: true, ITerm2: true}, true},
		{"iterm2", "xterm-256color", "iTerm.app", nil, GraphicsCaps{Sixel: true, ITerm2: true}, true},
		{"foot", "foot", "", nil, GraphicsCaps{Sixel: true}, true},
		{"apple_terminal", "xterm-256color", "Apple_Terminal", nil, GraphicsCaps{}, true},
		{"alacritty", "alacritty", "", nil, GraphicsCaps{}, true},
		{"generic_ssh", "xterm-256color", "", nil, GraphicsCaps{Kitty: true, Sixel: true, ITerm2: true}, false},
	}
	for _, tc := range cases {
		got, certain := DetectGraphicsCaps(tc.term, tc.prog, tc.env)
		if got != tc.want || certain != tc.certain {
			t.Errorf("%s: got (%+v, %v), want (%+v, %v)", tc.name, got, certain, tc.want, tc.certain)
		}
	}
}

func TestResizeReflowPreservesImageRowAnchors(t *testing.T) {
	term := New(12, 10, 100)
	pngBytes := makeTestPNG(t, 20, 20, color.RGBA{0, 255, 0, 255})
	b64 := base64.StdEncoding.EncodeToString(pngBytes)

	// 20-char line wraps across 2 rows (rows 0 and 1) at width 10.
	// Image is placed on row 2, followed by "AFTER" on row 3.
	term.Write([]byte("0123456789abcdefghij\r\n"))
	term.Write([]byte("\x1b_Ga=T,f=100,i=4,c=2,r=1;" + b64 + "\x1b\\\r\nAFTER"))

	if len(term.Main.Graphics.Kitty) != 1 || term.Main.Graphics.Kitty[0].AbsRow != 2 {
		t.Fatalf("initial image row = %+v, want AbsRow=2", term.Main.Graphics.Kitty)
	}

	// Widen to 30 cols: "0123456789abcdefghij" unwraps onto row 0 -> image MUST shift to row 1!
	term.Resize(12, 30)
	if term.Main.Graphics.Kitty[0].AbsRow != 1 {
		t.Fatalf("after widen, image AbsRow = %d, want 1", term.Main.Graphics.Kitty[0].AbsRow)
	}
	if got := lineText(term.Main.Lines[2]); got != "AFTER" {
		t.Fatalf("row 2 = %q, want AFTER", got)
	}

	// Narrow back to 10 cols: wrapped line takes rows 0..1 again -> image returns to row 2!
	term.Resize(12, 10)
	if term.Main.Graphics.Kitty[0].AbsRow != 2 {
		t.Fatalf("after narrow, image AbsRow = %d, want 2", term.Main.Graphics.Kitty[0].AbsRow)
	}
}

func TestClearOuterKittyOptionNoLeakOnNonKittyTerminal(t *testing.T) {
	term := New(6, 20, 50)
	term.Write([]byte("plain text only"))

	noKitty := term.BuildReplayWithOptions(ReplayOptions{MaxScrollbackLines: 50, ClearOuterKitty: false})
	if bytes.Contains(noKitty, []byte("\x1b_G")) {
		t.Fatalf("plain replay unexpectedly emitted Kitty APC: %q", string(noKitty))
	}

	withClear := term.BuildReplayWithOptions(ReplayOptions{MaxScrollbackLines: 50, ClearOuterKitty: true})
	if !bytes.Contains(withClear, []byte("\x1b_Ga=d,d=A,q=2\x1b\\")) {
		t.Fatalf("ClearOuterKitty replay did not emit Kitty delete-all")
	}
}

func TestPendingKittyQueryFlushAndBudgetEviction(t *testing.T) {
	term := New(10, 40, 100)
	// Attached mode: a=q marks PendingKittyQuery.
	term.Write([]byte("\x1b_Gi=31,a=q,s=1,v=1,t=d,f=24;AAAA\x1b\\"))
	if term.Graphics.PendingKittyQuery == nil {
		t.Fatalf("expected PendingKittyQuery to be recorded while attached")
	}
	// Detach/pause flush produces the OK reply and clears pending state.
	if got := term.FlushPendingKittyQuery(); got != "\x1b_Gi=31;OK\x1b\\" {
		t.Fatalf("FlushPendingKittyQuery() = %q, want \\x1b_Gi=31;OK\\x1b\\\\", got)
	}
	if got := term.FlushPendingKittyQuery(); got != "" {
		t.Fatalf("second FlushPendingKittyQuery() = %q, want empty", got)
	}

	// If outer terminal already replied via SnoopClientInput, flush returns empty.
	term.Write([]byte("\x1b_Gi=32,a=q,s=1,v=1,t=d,f=24;AAAA\x1b\\"))
	term.SnoopClientInput([]byte("\x1b_Gi=32;OK\x1b\\"))
	if got := term.FlushPendingKittyQuery(); got != "" {
		t.Fatalf("expected PendingKittyQuery cleared after snoop, got %q", got)
	}
}
