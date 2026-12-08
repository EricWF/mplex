package vt

import (
	"bytes"
	"encoding/gob"
	"strings"
	"testing"
)

func TestTerminalSnapshotGobRoundTrip(t *testing.T) {
	orig := New(6, 20, 500)
	orig.SetPixelSize(200, 120)
	orig.Write([]byte(
		"\x1b]2;my-title\x07" +
			"\x1b]7;file://host/tmp/work\x1b\\" +
			"\x1b[?2004h\x1b[?1000h\x1b[?1006h\x1b[>5u" +
			"\x1b[38;2;255;128;0m\x1b]8;;https://example.com\x1b\\hello-link\x1b]8;;\x1b\\\x1b[0m\r\n" +
			"0123456789abcdefghijWRAPPED\r\n" +
			"line3\r\nline4\r\nline5\r\nline6\r\nline7\r\n" +
			"\x1b_Ga=T,f=24,s=1,v=1,i=7,q=2;////\x1b\\" +
			"\x07",
	))

	snap := orig.Snapshot()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(snap); err != nil {
		t.Fatalf("gob encode failed: %v", err)
	}

	var decoded TerminalSnapshot
	if err := gob.NewDecoder(&buf).Decode(&decoded); err != nil {
		t.Fatalf("gob decode failed: %v", err)
	}

	restored := RestoreTerminal(decoded)

	if restored.Title != "my-title" || restored.Cwd != "/tmp/work" {
		t.Fatalf("metadata mismatch: title=%q cwd=%q", restored.Title, restored.Cwd)
	}
	if !restored.BracketedPaste || restored.MouseMode != 1000 || restored.MouseEncoding != 1006 {
		t.Fatalf("modes mismatch: paste=%v mouse=%d/%d", restored.BracketedPaste, restored.MouseMode, restored.MouseEncoding)
	}
	if len(restored.Main.KittyStack) != 1 || restored.Main.KittyStack[0] != 5 {
		t.Fatalf("kitty stack mismatch: %v", restored.Main.KittyStack)
	}
	if restored.BellCount != 1 || restored.Generation != orig.Generation {
		t.Fatalf("counters mismatch: bell=%d gen=%d/%d", restored.BellCount, restored.Generation, orig.Generation)
	}
	if !restored.HasKittyGraphics() || len(restored.Main.Graphics.KittyImages) != 1 || len(restored.Main.Graphics.Kitty) != 1 {
		t.Fatalf("kitty graphics lost across snapshot: images=%d placements=%d", len(restored.Main.Graphics.KittyImages), len(restored.Main.Graphics.Kitty))
	}

	// Capture with scrollback & ANSI must match original byte-for-byte!
	wantCap := strings.Join(orig.Capture(CaptureOptions{IncludeScrollback: true, ANSI: true, JoinWrapped: true}), "\n")
	gotCap := strings.Join(restored.Capture(CaptureOptions{IncludeScrollback: true, ANSI: true, JoinWrapped: true}), "\n")
	if gotCap != wantCap {
		t.Fatalf("captured output mismatch:\ngot:\n%q\nwant:\n%q", gotCap, wantCap)
	}
	if !strings.Contains(gotCap, "0123456789abcdefghijWRAPPED") {
		t.Fatalf("soft-wrapped line lost: %q", gotCap)
	}

	// Verify BuildReplay on restored terminal produces identical output to original!
	wantReplay := orig.BuildReplay(100)
	gotReplay := restored.BuildReplay(100)
	if !bytes.Equal(gotReplay, wantReplay) {
		t.Fatalf("BuildReplay mismatch after snapshot restore (got %d bytes, want %d bytes)", len(gotReplay), len(wantReplay))
	}
}
