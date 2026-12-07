package layout

import "fmt"

// Direction specifies how a container splits its space.
type Direction int

const (
	// SplitVertical divides space side-by-side (left | right) with a vertical divider.
	SplitVertical Direction = iota
	// SplitHorizontal divides space top-over-bottom (top / bottom) with a horizontal divider.
	SplitHorizontal
)

// FocusDir describes directional or cyclic pane focus navigation.
type FocusDir int

const (
	FocusLeft FocusDir = iota
	FocusRight
	FocusUp
	FocusDown
	FocusNext
	FocusPrev
)

// Minimum dimensions per pane (including the 1-row pane header bar).
const (
	MinPaneCols = 10
	MinPaneRows = 3 // 1 header row + at least 2 content rows
	MinRatio    = 0.15
	MaxRatio    = 0.85
)

// Rect is a 0-indexed rectangle in outer terminal cell coordinates.
type Rect struct {
	Row  int
	Col  int
	Rows int
	Cols int
}

// Contains reports whether 0-indexed outer cell (row, col) lies inside r.
func (r Rect) Contains(row, col int) bool {
	return row >= r.Row && row < r.Row+r.Rows && col >= r.Col && col < r.Col+r.Cols
}

// PaneRect describes the computed geometry for one leaf pane.
type PaneRect struct {
	PaneID    string
	SessionID string
	Outer     Rect // full pane rectangle (header + content)
	HeaderRow int  // 0-indexed outer row of the 1-row pane header
	Content   Rect // 0-indexed outer rectangle of the PTY content viewport
}

// Divider describes a 1-cell-thick separator line between sibling subtrees.
type Divider struct {
	NodeID     string
	Dir        Direction // SplitVertical => vertical '│', SplitHorizontal => horizontal '─'
	Row        int
	Col        int
	Length     int
	ParentRect Rect
}

// Contains reports whether 0-indexed outer cell (row, col) lies on this divider.
func (d Divider) Contains(row, col int) bool {
	if d.Dir == SplitVertical {
		return col == d.Col && row >= d.Row && row < d.Row+d.Length
	}
	return row == d.Row && col >= d.Col && col < d.Col+d.Length
}

type node struct {
	id        string
	paneID    string // non-empty for leaves
	sessionID string // non-empty for leaves
	dir       Direction
	ratio     float64 // fraction [MinRatio, MaxRatio] given to first child
	first     *node
	second    *node
	parent    *node
}

func (n *node) isLeaf() bool {
	return n.first == nil && n.second == nil
}

// Tree is a binary split-pane layout tree.
type Tree struct {
	root       *node
	nextNodeID int
}

// NewSingle creates a layout tree with a single pane holding sessionID.
func NewSingle(paneID, sessionID string) *Tree {
	return &Tree{
		root: &node{
			paneID:    paneID,
			sessionID: sessionID,
		},
	}
}

func (t *Tree) allocNodeID() string {
	t.nextNodeID++
	return fmt.Sprintf("n%d", t.nextNodeID)
}

func (t *Tree) findLeaf(paneID string) *node {
	if t == nil || t.root == nil {
		return nil
	}
	return findLeafRec(t.root, paneID)
}

func findLeafRec(n *node, paneID string) *node {
	if n == nil {
		return nil
	}
	if n.isLeaf() {
		if n.paneID == paneID {
			return n
		}
		return nil
	}
	if got := findLeafRec(n.first, paneID); got != nil {
		return got
	}
	return findLeafRec(n.second, paneID)
}

func (t *Tree) findSplit(nodeID string) *node {
	if t == nil || t.root == nil {
		return nil
	}
	return findSplitRec(t.root, nodeID)
}

func findSplitRec(n *node, nodeID string) *node {
	if n == nil || n.isLeaf() {
		return nil
	}
	if n.id == nodeID {
		return n
	}
	if got := findSplitRec(n.first, nodeID); got != nil {
		return got
	}
	return findSplitRec(n.second, nodeID)
}

// PaneCount returns the number of leaf panes in the tree.
func (t *Tree) PaneCount() int {
	if t == nil || t.root == nil {
		return 0
	}
	return countLeaves(t.root)
}

func countLeaves(n *node) int {
	if n == nil {
		return 0
	}
	if n.isLeaf() {
		return 1
	}
	return countLeaves(n.first) + countLeaves(n.second)
}

// PaneIDs returns all leaf pane IDs in left-to-right / top-to-bottom order.
func (t *Tree) PaneIDs() []string {
	if t == nil || t.root == nil {
		return nil
	}
	var ids []string
	collectPaneIDs(t.root, &ids)
	return ids
}

func collectPaneIDs(n *node, out *[]string) {
	if n == nil {
		return
	}
	if n.isLeaf() {
		*out = append(*out, n.paneID)
		return
	}
	collectPaneIDs(n.first, out)
	collectPaneIDs(n.second, out)
}

// SessionIDs returns all session IDs currently displayed in panes.
func (t *Tree) SessionIDs() []string {
	if t == nil || t.root == nil {
		return nil
	}
	var ids []string
	collectSessionIDs(t.root, &ids)
	return ids
}

func collectSessionIDs(n *node, out *[]string) {
	if n == nil {
		return
	}
	if n.isLeaf() {
		*out = append(*out, n.sessionID)
		return
	}
	collectSessionIDs(n.first, out)
	collectSessionIDs(n.second, out)
}

// SessionOf returns the session ID displayed by paneID.
func (t *Tree) SessionOf(paneID string) (string, bool) {
	leaf := t.findLeaf(paneID)
	if leaf == nil {
		return "", false
	}
	return leaf.sessionID, true
}

// SetSession updates the session ID shown inside paneID.
func (t *Tree) SetSession(paneID, sessionID string) bool {
	leaf := t.findLeaf(paneID)
	if leaf == nil {
		return false
	}
	leaf.sessionID = sessionID
	return true
}

// FindPaneBySession finds the pane displaying sessionID.
func (t *Tree) FindPaneBySession(sessionID string) (string, bool) {
	if t == nil || t.root == nil || sessionID == "" {
		return "", false
	}
	leaf := findBySessionRec(t.root, sessionID)
	if leaf == nil {
		return "", false
	}
	return leaf.paneID, true
}

func findBySessionRec(n *node, sessionID string) *node {
	if n == nil {
		return nil
	}
	if n.isLeaf() {
		if n.sessionID == sessionID {
			return n
		}
		return nil
	}
	if got := findBySessionRec(n.first, sessionID); got != nil {
		return got
	}
	return findBySessionRec(n.second, sessionID)
}

// CanSplit reports whether splitting targetPaneID along dir within a terminal
// of size totalRows x totalCols leaves both resulting panes above minimum size.
func (t *Tree) CanSplit(targetPaneID string, dir Direction, totalRows, totalCols int) bool {
	panes, _ := t.Compute(totalRows, totalCols)
	for _, p := range panes {
		if p.PaneID != targetPaneID {
			continue
		}
		if dir == SplitVertical {
			return p.Outer.Cols >= MinPaneCols*2+1
		}
		return p.Outer.Rows >= MinPaneRows*2+1
	}
	return false
}

// Split splits targetPaneID along dir, placing the existing pane in the first
// child (left/top) and newPaneID/newSessionID in the second child (right/bottom).
func (t *Tree) Split(targetPaneID string, dir Direction, newPaneID, newSessionID string) bool {
	leaf := t.findLeaf(targetPaneID)
	if leaf == nil {
		return false
	}
	firstChild := &node{
		paneID:    leaf.paneID,
		sessionID: leaf.sessionID,
		parent:    leaf,
	}
	secondChild := &node{
		paneID:    newPaneID,
		sessionID: newSessionID,
		parent:    leaf,
	}
	leaf.id = t.allocNodeID()
	leaf.paneID = ""
	leaf.sessionID = ""
	leaf.dir = dir
	leaf.ratio = 0.5
	leaf.first = firstChild
	leaf.second = secondChild
	return true
}

// Remove deletes paneID from the tree and promotes its sibling.
// It returns a recommended surviving pane ID to focus (the sibling's first leaf)
// and whether the removal succeeded.
func (t *Tree) Remove(paneID string) (nextFocusID string, ok bool) {
	leaf := t.findLeaf(paneID)
	if leaf == nil {
		return "", false
	}
	if leaf.parent == nil {
		t.root = nil
		return "", true
	}
	parent := leaf.parent
	var sibling *node
	if parent.first == leaf {
		sibling = parent.second
	} else {
		sibling = parent.first
	}

	grand := parent.parent
	sibling.parent = grand
	if grand == nil {
		t.root = sibling
	} else if grand.first == parent {
		grand.first = sibling
	} else {
		grand.second = sibling
	}
	return firstLeafID(sibling), true
}

func firstLeafID(n *node) string {
	for n != nil && !n.isLeaf() {
		n = n.first
	}
	if n == nil {
		return ""
	}
	return n.paneID
}

// KeepOnly collapses the tree down to a single leaf containing paneID.
func (t *Tree) KeepOnly(paneID string) bool {
	leaf := t.findLeaf(paneID)
	if leaf == nil {
		return false
	}
	t.root = &node{
		paneID:    leaf.paneID,
		sessionID: leaf.sessionID,
	}
	return true
}

// SetDividerRatio sets the split ratio of nodeID, clamped to [MinRatio, MaxRatio].
func (t *Tree) SetDividerRatio(nodeID string, ratio float64) bool {
	n := t.findSplit(nodeID)
	if n == nil {
		return false
	}
	n.ratio = clampRatio(ratio)
	return true
}

// AdjustRatio nudges the nearest ancestor split of paneID matching dir's axis.
// Left/Up shrinks the first child (or moves divider left/up); Right/Down grows it.
func (t *Tree) AdjustRatio(paneID string, dir FocusDir, delta float64) bool {
	leaf := t.findLeaf(paneID)
	if leaf == nil {
		return false
	}
	wantAxis := SplitVertical
	sign := 1.0
	switch dir {
	case FocusLeft:
		wantAxis = SplitVertical
		sign = -1.0
	case FocusRight:
		wantAxis = SplitVertical
		sign = 1.0
	case FocusUp:
		wantAxis = SplitHorizontal
		sign = -1.0
	case FocusDown:
		wantAxis = SplitHorizontal
		sign = 1.0
	default:
		return false
	}

	for cur := leaf.parent; cur != nil; cur = cur.parent {
		if cur.dir == wantAxis {
			cur.ratio = clampRatio(cur.ratio + sign*delta)
			return true
		}
	}
	return false
}

func clampRatio(r float64) float64 {
	if r < MinRatio {
		return MinRatio
	}
	if r > MaxRatio {
		return MaxRatio
	}
	return r
}

// Compute lays out all panes and dividers within an outer terminal of totalRows x totalCols.
func (t *Tree) Compute(totalRows, totalCols int) ([]PaneRect, []Divider) {
	if t == nil || t.root == nil || totalRows < 1 || totalCols < 1 {
		return nil, nil
	}
	var panes []PaneRect
	var dividers []Divider
	computeRec(t.root, Rect{Row: 0, Col: 0, Rows: totalRows, Cols: totalCols}, &panes, &dividers)
	return panes, dividers
}

func computeRec(n *node, area Rect, panes *[]PaneRect, dividers *[]Divider) {
	if n.isLeaf() {
		contentRow := area.Row + 1
		contentRows := area.Rows - 1
		if contentRows < 1 {
			contentRow = area.Row
			contentRows = max(1, area.Rows)
		}
		*panes = append(*panes, PaneRect{
			PaneID:    n.paneID,
			SessionID: n.sessionID,
			Outer:     area,
			HeaderRow: area.Row,
			Content: Rect{
				Row:  contentRow,
				Col:  area.Col,
				Rows: contentRows,
				Cols: max(1, area.Cols),
			},
		})
		return
	}

	if n.dir == SplitVertical {
		avail := area.Cols - 1 // 1 column for vertical divider
		if avail < 2 {
			// Degenerate ultra-narrow window: split without crashing.
			leftCols := max(1, area.Cols/2)
			rightCols := max(1, area.Cols-leftCols)
			computeRec(n.first, Rect{Row: area.Row, Col: area.Col, Rows: area.Rows, Cols: leftCols}, panes, dividers)
			computeRec(n.second, Rect{Row: area.Row, Col: area.Col + leftCols, Rows: area.Rows, Cols: rightCols}, panes, dividers)
			return
		}
		firstCols := int(float64(avail)*n.ratio + 0.5)
		minW := min(MinPaneCols, avail/2)
		if minW < 1 {
			minW = 1
		}
		if firstCols < minW {
			firstCols = minW
		}
		if avail-firstCols < minW {
			firstCols = avail - minW
		}
		secondCols := avail - firstCols
		divCol := area.Col + firstCols

		*dividers = append(*dividers, Divider{
			NodeID:     n.id,
			Dir:        SplitVertical,
			Row:        area.Row,
			Col:        divCol,
			Length:     area.Rows,
			ParentRect: area,
		})
		computeRec(n.first, Rect{Row: area.Row, Col: area.Col, Rows: area.Rows, Cols: firstCols}, panes, dividers)
		computeRec(n.second, Rect{Row: area.Row, Col: divCol + 1, Rows: area.Rows, Cols: secondCols}, panes, dividers)
		return
	}

	// SplitHorizontal
	avail := area.Rows - 1 // 1 row for horizontal divider
	if avail < 2 {
		topRows := max(1, area.Rows/2)
		botRows := max(1, area.Rows-topRows)
		computeRec(n.first, Rect{Row: area.Row, Col: area.Col, Rows: topRows, Cols: area.Cols}, panes, dividers)
		computeRec(n.second, Rect{Row: area.Row + topRows, Col: area.Col, Rows: botRows, Cols: area.Cols}, panes, dividers)
		return
	}
	firstRows := int(float64(avail)*n.ratio + 0.5)
	minH := min(MinPaneRows, avail/2)
	if minH < 1 {
		minH = 1
	}
	if firstRows < minH {
		firstRows = minH
	}
	if avail-firstRows < minH {
		firstRows = avail - minH
	}
	secondRows := avail - firstRows
	divRow := area.Row + firstRows

	*dividers = append(*dividers, Divider{
		NodeID:     n.id,
		Dir:        SplitHorizontal,
		Row:        divRow,
		Col:        area.Col,
		Length:     area.Cols,
		ParentRect: area,
	})
	computeRec(n.first, Rect{Row: area.Row, Col: area.Col, Rows: firstRows, Cols: area.Cols}, panes, dividers)
	computeRec(n.second, Rect{Row: divRow + 1, Col: area.Col, Rows: secondRows, Cols: area.Cols}, panes, dividers)
}

// HitTest classifies 0-indexed outer cell (row, col) as hitting a divider,
// a pane header, or a pane content cell.
func (t *Tree) HitTest(row, col, totalRows, totalCols int) (pane *PaneRect, divider *Divider, inHeader bool) {
	panes, dividers := t.Compute(totalRows, totalCols)
	for i := range dividers {
		if dividers[i].Contains(row, col) {
			d := dividers[i]
			return nil, &d, false
		}
	}
	for i := range panes {
		if panes[i].Outer.Contains(row, col) {
			p := panes[i]
			return &p, nil, row == p.HeaderRow
		}
	}
	return nil, nil, false
}

// FocusNeighbor finds the best pane to focus when moving from fromPaneID in dir.
func (t *Tree) FocusNeighbor(fromPaneID string, dir FocusDir, totalRows, totalCols int) (string, bool) {
	panes, _ := t.Compute(totalRows, totalCols)
	if len(panes) <= 1 {
		return "", false
	}

	curIdx := -1
	for i, p := range panes {
		if p.PaneID == fromPaneID {
			curIdx = i
			break
		}
	}
	if curIdx < 0 {
		return panes[0].PaneID, true
	}

	if dir == FocusNext {
		return panes[(curIdx+1)%len(panes)].PaneID, true
	}
	if dir == FocusPrev {
		return panes[(curIdx-1+len(panes))%len(panes)].PaneID, true
	}

	cur := panes[curIdx].Outer
	curMidRow := cur.Row*2 + cur.Rows
	curMidCol := cur.Col*2 + cur.Cols

	bestID := ""
	bestPrimary := 1 << 30
	bestSecondary := 1 << 30

	for i, p := range panes {
		if i == curIdx {
			continue
		}
		cand := p.Outer
		var primary, secondary int
		var ok bool

		switch dir {
		case FocusLeft:
			if cand.Col+cand.Cols <= cur.Col {
				gap := cur.Col - (cand.Col + cand.Cols)
				overlap := rangeOverlap(cur.Row, cur.Row+cur.Rows, cand.Row, cand.Row+cand.Rows)
				if overlap > 0 {
					primary = gap
					secondary = absInt((cand.Row*2 + cand.Rows) - curMidRow)
					ok = true
				}
			}
		case FocusRight:
			if cand.Col >= cur.Col+cur.Cols {
				gap := cand.Col - (cur.Col + cur.Cols)
				overlap := rangeOverlap(cur.Row, cur.Row+cur.Rows, cand.Row, cand.Row+cand.Rows)
				if overlap > 0 {
					primary = gap
					secondary = absInt((cand.Row*2 + cand.Rows) - curMidRow)
					ok = true
				}
			}
		case FocusUp:
			if cand.Row+cand.Rows <= cur.Row {
				gap := cur.Row - (cand.Row + cand.Rows)
				overlap := rangeOverlap(cur.Col, cur.Col+cur.Cols, cand.Col, cand.Col+cand.Cols)
				if overlap > 0 {
					primary = gap
					secondary = absInt((cand.Col*2 + cand.Cols) - curMidCol)
					ok = true
				}
			}
		case FocusDown:
			if cand.Row >= cur.Row+cur.Rows {
				gap := cand.Row - (cur.Row + cur.Rows)
				overlap := rangeOverlap(cur.Col, cur.Col+cur.Cols, cand.Col, cand.Col+cand.Cols)
				if overlap > 0 {
					primary = gap
					secondary = absInt((cand.Col*2 + cand.Cols) - curMidCol)
					ok = true
				}
			}
		}

		if ok && (primary < bestPrimary || (primary == bestPrimary && secondary < bestSecondary)) {
			bestPrimary = primary
			bestSecondary = secondary
			bestID = p.PaneID
		}
	}

	if bestID == "" {
		return "", false
	}
	return bestID, true
}

func rangeOverlap(aStart, aEnd, bStart, bEnd int) int {
	lo := max(aStart, bStart)
	hi := min(aEnd, bEnd)
	if hi <= lo {
		return 0
	}
	return hi - lo
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
