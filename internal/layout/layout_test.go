package layout

import "testing"

func TestSplitComputeFocusAndCollapse(t *testing.T) {
	tr := NewSingle("p1", "s1")
	if tr.PaneCount() != 1 {
		t.Fatalf("expected 1 pane, got %d", tr.PaneCount())
	}

	if !tr.CanSplit("p1", SplitVertical, 40, 100) {
		t.Fatalf("expected CanSplit vertical on 40x100")
	}
	if tr.CanSplit("p1", SplitVertical, 40, 18) {
		t.Fatalf("expected CanSplit vertical false on narrow 40x18")
	}

	// Vertical split: p1 | p2
	if !tr.Split("p1", SplitVertical, "p2", "s2") {
		t.Fatalf("Split vertical failed")
	}
	// Horizontal split on right pane: p1 | (p2 / p3)
	if !tr.Split("p2", SplitHorizontal, "p3", "s3") {
		t.Fatalf("Split horizontal failed")
	}

	panes, dividers := tr.Compute(40, 101)
	if len(panes) != 3 {
		t.Fatalf("expected 3 panes, got %d", len(panes))
	}
	if len(dividers) != 2 {
		t.Fatalf("expected 2 dividers, got %d", len(dividers))
	}

	byID := map[string]PaneRect{}
	for _, p := range panes {
		byID[p.PaneID] = p
	}
	p1, p2, p3 := byID["p1"], byID["p2"], byID["p3"]
	if p1.Outer != (Rect{Row: 0, Col: 0, Rows: 40, Cols: 50}) {
		t.Fatalf("unexpected p1 rect: %+v", p1.Outer)
	}
	if p1.Content != (Rect{Row: 1, Col: 0, Rows: 39, Cols: 50}) {
		t.Fatalf("unexpected p1 content rect: %+v", p1.Content)
	}
	if p2.Outer.Col != 51 || p2.Outer.Cols != 50 {
		t.Fatalf("unexpected p2 cols: %+v", p2.Outer)
	}
	if p3.Outer.Col != 51 || p3.Outer.Cols != 50 || p3.Outer.Row != p2.Outer.Rows+1 {
		t.Fatalf("unexpected p3 rect: %+v (p2=%+v)", p3.Outer, p2.Outer)
	}

	// Spatial navigation
	if got, ok := tr.FocusNeighbor("p1", FocusRight, 40, 101); !ok || (got != "p2" && got != "p3") {
		t.Fatalf("FocusRight from p1 = %q, %v", got, ok)
	}
	if got, ok := tr.FocusNeighbor("p2", FocusDown, 40, 101); !ok || got != "p3" {
		t.Fatalf("FocusDown from p2 = %q, %v, want p3", got, ok)
	}
	if got, ok := tr.FocusNeighbor("p3", FocusUp, 40, 101); !ok || got != "p2" {
		t.Fatalf("FocusUp from p3 = %q, %v, want p2", got, ok)
	}
	if got, ok := tr.FocusNeighbor("p3", FocusLeft, 40, 101); !ok || got != "p1" {
		t.Fatalf("FocusLeft from p3 = %q, %v, want p1", got, ok)
	}

	// HitTest divider, header, content
	if p, d, hdr := tr.HitTest(10, 50, 40, 101); p != nil || d == nil || hdr {
		t.Fatalf("expected vertical divider hit at (10,50), got p=%v d=%v hdr=%v", p, d, hdr)
	}
	if p, d, hdr := tr.HitTest(0, 5, 40, 101); p == nil || p.PaneID != "p1" || d != nil || !hdr {
		t.Fatalf("expected p1 header hit at (0,5), got p=%v d=%v hdr=%v", p, d, hdr)
	}
	if p, d, hdr := tr.HitTest(5, 55, 40, 101); p == nil || p.PaneID != "p2" || d != nil || hdr {
		t.Fatalf("expected p2 content hit at (5,55), got p=%v d=%v hdr=%v", p, d, hdr)
	}

	// Resize divider & check ratio
	if !tr.AdjustRatio("p1", FocusRight, 0.1) {
		t.Fatalf("AdjustRatio failed")
	}
	panes2, _ := tr.Compute(40, 101)
	if panes2[0].Outer.Cols <= 50 {
		t.Fatalf("expected p1 to widen after FocusRight AdjustRatio, got %d", panes2[0].Outer.Cols)
	}

	// Remove p3 -> collapses to [p1 | p2]
	nextFocus, ok := tr.Remove("p3")
	if !ok || nextFocus != "p2" || tr.PaneCount() != 2 {
		t.Fatalf("Remove(p3) = (%q, %v), count=%d", nextFocus, ok, tr.PaneCount())
	}

	// KeepOnly p2 (unsplit!) -> collapses to single pane p2
	if !tr.KeepOnly("p2") || tr.PaneCount() != 1 {
		t.Fatalf("KeepOnly(p2) failed, count=%d", tr.PaneCount())
	}
	if sid, ok := tr.SessionOf("p2"); !ok || sid != "s2" {
		t.Fatalf("SessionOf(p2) = %q, %v", sid, ok)
	}
}
