package vt

import (
	"strings"
	"testing"
)

func TestRenderPanePreservesHyperlinksAndSelectionAndOSC52(t *testing.T) {
	term := New(4, 16, 100)

	var gotClipboard []byte
	term.OnClipboard = func(seq []byte) {
		gotClipboard = append([]byte(nil), seq...)
	}

	// Write OSC 52 clipboard sequence (must trigger callback) and OSC 52 query (must NOT).
	term.Write([]byte("\x1b]52;c;aGVsbG8=\x1b\\"))
	if string(gotClipboard) != "\x1b]52;c;aGVsbG8=\x1b\\" {
		t.Fatalf("unexpected OSC 52 callback: %q", gotClipboard)
	}
	gotClipboard = nil
	term.Write([]byte("\x1b]52;c;?\x1b\\"))
	if gotClipboard != nil {
		t.Fatalf("OSC 52 query must not be forwarded as clipboard write, got %q", gotClipboard)
	}

	// Write an OSC 8 hyperlink extending to the edge of the pane -> RenderPane MUST preserve
	// the hyperlink AND close it cleanly at the end of the line so it never bleeds across dividers!
	term.Write([]byte("\x1b]8;;https://example.com\x1b\\click here\x1b]8;;\x1b\\\r\n"))
	term.Write([]byte("0123456789abcdefWRAP")) // wraps across row 1 -> row 2

	snap := term.RenderPane(4, 16, 0, nil)
	if len(snap.Lines) != 4 {
		t.Fatalf("expected 4 rendered lines, got %d", len(snap.Lines))
	}
	if !strings.Contains(snap.Lines[0], "\x1b]8;;https://example.com\x1b\\click here\x1b]8;;\x1b\\") {
		t.Fatalf("expected preserved OSC 8 hyperlink in row 0, got %q", snap.Lines[0])
	}

	// Extract soft-wrapped selection across rows 1..2 -> must join seamlessly without newline!
	text := term.ExtractPaneSelection(4, 16, 0, PaneSelection{
		StartRow: 1, StartCol: 0,
		EndRow: 2, EndCol: 3,
	})
	if text != "0123456789abcdefWRAP" {
		t.Fatalf("ExtractPaneSelection = %q, want %q", text, "0123456789abcdefWRAP")
	}

	// Render with selection highlight -> must invert style on selected cells.
	snapSel := term.RenderPane(4, 16, 0, &PaneSelection{
		StartRow: 0, StartCol: 0,
		EndRow: 0, EndCol: 4,
	})
	if !strings.Contains(snapSel.Lines[0], "\x1b[7m") {
		t.Fatalf("expected reverse-video selection style in row 0, got %q", snapSel.Lines[0])
	}
}
