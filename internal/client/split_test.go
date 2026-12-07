package client

import (
	"testing"

	"github.com/EricWF/mplex/internal/layout"
	"github.com/EricWF/mplex/internal/protocol"
)

func TestParseSGRMouseAndEncodePaneMouse(t *testing.T) {
	btn, x, y, rel, consumed, ok := parseSGRMousePrefix([]byte("\x1b[<0;45;12Mextra"))
	if !ok || btn != 0 || x != 45 || y != 12 || rel || consumed != 11 {
		t.Fatalf("parseSGRMousePrefix press = (%d,%d,%d,%v,%d,%v)", btn, x, y, rel, consumed, ok)
	}
	btn, x, y, rel, consumed, ok = parseSGRMousePrefix([]byte("\x1b[<0;45;12m"))
	if !ok || !rel || consumed != 11 {
		t.Fatalf("parseSGRMousePrefix release = (%d,%d,%d,%v,%d,%v)", btn, x, y, rel, consumed, ok)
	}

	// SGR 1006 press forwarding
	if got := string(encodePaneMouse(0, 5, 3, false, 1000, 1006)); got != "\x1b[<0;5;3M" {
		t.Fatalf("SGR 1006 press = %q", got)
	}
	// Motion with no button (btn=35) suppressed unless mode 1003
	if got := encodePaneMouse(35, 5, 3, false, 1002, 1006); got != nil {
		t.Fatalf("expected nil for hover motion in mode 1002, got %q", got)
	}
	if got := string(encodePaneMouse(35, 5, 3, false, 1003, 1006)); got != "\x1b[<35;5;3M" {
		t.Fatalf("expected hover motion in mode 1003, got %q", got)
	}
	// Drag motion (btn=32) allowed in 1002, suppressed in 1000
	if got := encodePaneMouse(32, 5, 3, false, 1000, 1006); got != nil {
		t.Fatalf("expected nil for drag motion in mode 1000, got %q", got)
	}
	if got := string(encodePaneMouse(32, 5, 3, false, 1002, 1006)); got != "\x1b[<32;5;3M" {
		t.Fatalf("expected drag motion in mode 1002, got %q", got)
	}
	// X10 encoding
	if got := encodePaneMouse(0, 1, 1, false, 1000, 0); string(got) != "\x1b[M !!" {
		t.Fatalf("X10 press = %q", got)
	}
}

func TestSplitControllerLifecycleAndLastOtherSession(t *testing.T) {
	sc := newSplitController()
	if !sc.startFromSingle(protocol.SessionInfo{ID: "s1", Name: "alpha"}, layout.SplitVertical, "s2") {
		t.Fatalf("startFromSingle failed")
	}
	if !sc.isActive() || sc.focusedSessionID() != "s2" {
		t.Fatalf("expected active split focused on s2, got active=%v focused=%q", sc.isActive(), sc.focusedSessionID())
	}
	if got := sc.lastOtherSession("s2"); got != "s1" {
		t.Fatalf("lastOtherSession(s2) = %q, want s1", got)
	}

	// Split right pane horizontally with s3 -> 3 panes.
	if !sc.splitFocused(layout.SplitHorizontal, "s3") {
		t.Fatalf("splitFocused failed")
	}
	if sc.focusedSessionID() != "s3" || sc.lastOtherSession("s3") != "s2" {
		t.Fatalf("expected focused=s3, lastOther=s2, got focused=%q lastOther=%q", sc.focusedSessionID(), sc.lastOtherSession("s3"))
	}

	// Removing s3 collapses back to 2 panes focused on sibling s2.
	found, rem, surv := sc.removeSession("s3")
	if !found || rem != 2 || surv != "s2" {
		t.Fatalf("removeSession(s3) = (%v, %d, %q), want (true, 2, s2)", found, rem, surv)
	}

	// Removing s1 collapses down to 1 surviving session s2.
	found, rem, surv = sc.removeSession("s1")
	if !found || rem != 1 || surv != "s2" {
		t.Fatalf("removeSession(s1) = (%v, %d, %q), want (true, 1, s2)", found, rem, surv)
	}
}
