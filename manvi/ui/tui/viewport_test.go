package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestViewportTopClamping(t *testing.T) {
	cases := []struct {
		name                 string
		selected, count, vis int
		want                 int
	}{
		{name: "empty count", selected: 3, count: 0, vis: 5, want: 0},
		{name: "zero visible", selected: 3, count: 10, vis: 0, want: 0},
		{name: "fits without scroll", selected: 2, count: 5, vis: 5, want: 0},
		{name: "more visible than count", selected: 1, count: 2, vis: 6, want: 0},
		{name: "at bottom edge of first window", selected: 2, count: 10, vis: 3, want: 0},
		{name: "one past first window", selected: 3, count: 10, vis: 3, want: 1},
		{name: "last item", selected: 9, count: 10, vis: 3, want: 7},
		{name: "selected beyond count clamps", selected: 15, count: 10, vis: 3, want: 7},
		{name: "negative selected clamps", selected: -2, count: 10, vis: 3, want: 0},
		{name: "single visible row", selected: 4, count: 8, vis: 1, want: 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := viewportTop(tc.selected, tc.count, tc.vis); got != tc.want {
				t.Fatalf("viewportTop(%d, %d, %d) = %d, want %d",
					tc.selected, tc.count, tc.vis, got, tc.want)
			}
		})
	}
}

func TestViewportUpdateHitTestAndReset(t *testing.T) {
	var vp viewport
	if got := vp.HitTest(5, 5); got != -1 {
		t.Fatalf("zero viewport HitTest = %d, want -1", got)
	}
	if vp.Visible() != 0 || vp.Capacity() != 0 {
		t.Fatalf("zero viewport visible=%d cap=%d, want 0, 0", vp.Visible(), vp.Capacity())
	}

	// Height 7 with rowHeight 2 fits 3 full rows (y=10..15) and leaves y=16
	// as a partial trailing row (e.g. an overflow indicator).
	rect := render.Rect{X: 2, Y: 10, W: 40, H: 7}
	top := vp.Update(rect, 2, 12, 8)
	if top != 6 {
		t.Fatalf("top = %d, want 6", top)
	}
	if vp.Capacity() != 3 || vp.Visible() != 3 || vp.Top() != 6 || vp.Count() != 12 || vp.RowHeight() != 2 {
		t.Fatalf("viewport state mismatch: cap=%d vis=%d top=%d count=%d rh=%d",
			vp.Capacity(), vp.Visible(), vp.Top(), vp.Count(), vp.RowHeight())
	}

	// Both lines of each 2-row item map to its absolute index.
	for rel, want := range []int{6, 7, 8} {
		y := rect.Y + rel*2
		if got := vp.HitTest(rect.X, y); got != want {
			t.Fatalf("HitTest(%d, %d) = %d, want %d", rect.X, y, got, want)
		}
		if got := vp.HitTest(rect.Right()-1, y+1); got != want {
			t.Fatalf("HitTest(%d, %d) = %d, want %d", rect.Right()-1, y+1, got, want)
		}
		r, ok := vp.RowRect(want)
		if !ok || r != (render.Rect{X: rect.X, Y: y, W: rect.W, H: 2}) {
			t.Fatalf("RowRect(%d) = (%+v, %v), want Y=%d H=2", want, r, ok, y)
		}
	}

	// Points outside rect, above rect, or on the trailing partial row miss.
	misses := [][2]int{
		{rect.X - 1, rect.Y},
		{rect.Right(), rect.Y},
		{rect.X + 1, rect.Y - 1},
		{rect.X + 1, rect.Y + 6}, // trailing partial row
		{rect.X + 1, rect.Bottom()},
	}
	for _, pt := range misses {
		if got := vp.HitTest(pt[0], pt[1]); got != -1 {
			t.Fatalf("HitTest(%d, %d) = %d, want -1", pt[0], pt[1], got)
		}
	}

	// Non-visible items have no RowRect.
	if _, ok := vp.RowRect(5); ok {
		t.Fatal("RowRect(5) succeeded for scrolled-off item above window")
	}
	if _, ok := vp.RowRect(9); ok {
		t.Fatal("RowRect(9) succeeded for scrolled-off item below window")
	}

	// Explicit reset clears all hit targets.
	vp.Reset()
	if got := vp.HitTest(rect.X+1, rect.Y); got != -1 {
		t.Fatalf("after Reset, HitTest = %d, want -1", got)
	}
	if vp.Visible() != 0 {
		t.Fatalf("after Reset, Visible() = %d, want 0", vp.Visible())
	}
}

func TestViewportZeroAllocations(t *testing.T) {
	var vp viewport
	rect := render.Rect{X: 0, Y: 4, W: 80, H: 10}
	allocs := testing.AllocsPerRun(100, func() {
		vp.Update(rect, 2, 20, 12)
		_ = vp.HitTest(10, 6)
	})
	if allocs != 0 {
		t.Fatalf("viewport Update+HitTest allocated %.1f times per run, want 0", allocs)
	}
}

func TestDashboardScrolledHoverClickAndOverflow(t *testing.T) {
	host := &stubHost{}
	a := NewApp(Dark(), host)
	a.Dispatch(ActionResize{W: 100, H: 12})
	for i := 0; i < 12; i++ {
		a.AddSession("S"+itoa(i), "session "+itoa(i))
	}
	key(a, "ctrl+g")
	// Select session 8 so the list scrolls down (top > 0) while still having
	// sessions both above and below the visible window.
	a.dashboard.Select(8)
	buf := drawAt(a, 100, 12)
	frame := bufferString(buf)

	top := a.dashboard.view.Top()
	vis := a.dashboard.view.Visible()
	if top <= 0 || vis < 2 {
		t.Fatalf("expected scrolled dashboard with >=2 visible rows, got top=%d vis=%d\n%s", top, vis, frame)
	}

	// Hovering over the first visible row highlights session `top`, not 0.
	firstRow, ok := a.dashboard.view.RowRect(top)
	if !ok {
		t.Fatalf("missing RowRect for top=%d", top)
	}
	if !a.dashboard.HoverAt(firstRow.X+4, firstRow.Y) {
		t.Fatal("hovering scrolled row reported no change")
	}
	if a.dashboard.hover != top+1 {
		t.Fatalf("dashboard hover = %d, want %d (session %d)", a.dashboard.hover, top+1, top)
	}
	// Clicking the first visible row selects session `top`.
	a.Dispatch(ActionClick{X: firstRow.X + 4, Y: firstRow.Y, Button: 1})
	if a.dashboard.Selected() != top {
		t.Fatalf("click on scrolled row selected %d, want %d", a.dashboard.Selected(), top)
	}
	if a.mode != ModeDashboard {
		t.Fatal("first click on unselected scrolled row opened session instead of selecting it")
	}

	// Re-scroll to session 8, redraw, and double-click the highlighted row to open it.
	a.dashboard.Select(8)
	drawAt(a, 100, 12)
	row8, ok := a.dashboard.view.RowRect(8)
	if !ok {
		t.Fatal("missing RowRect for selected session 8")
	}
	a.Dispatch(ActionClick{X: row8.X + 4, Y: row8.Y, Button: 1})
	a.Dispatch(ActionClick{X: row8.X + 4, Y: row8.Y, Button: 1})
	if a.mode != ModeSession || a.active != 8 {
		t.Fatalf("second click on scrolled session 8 left mode=%v active=%d, want ModeSession active=8",
			a.mode, a.active)
	}

	// Return to dashboard scrolled to 8 and verify overflow lines are non-selectable.
	key(a, "ctrl+g")
	a.dashboard.Select(8)
	buf = drawAt(a, 100, 12)
	lines := strings.Split(bufferString(buf), "\n")
	foundAbove, foundMore := false, false
	for y, line := range lines {
		if strings.Contains(line, "above") {
			foundAbove = true
			if got := a.dashboard.HitTest(10, y); got != -1 {
				t.Fatalf("HitTest on 'above' overflow line y=%d returned %d, want -1", y, got)
			}
		}
		if strings.Contains(line, "more") {
			foundMore = true
			if got := a.dashboard.HitTest(10, y); got != -1 {
				t.Fatalf("HitTest on 'more' overflow line y=%d returned %d, want -1", y, got)
			}
		}
	}
	if !foundAbove || !foundMore {
		t.Fatalf("expected both 'above' and 'more' overflow lines (above=%v more=%v)\n%s",
			foundAbove, foundMore, strings.Join(lines, "\n"))
	}

	// Invalidate clears hit-testing immediately.
	a.dashboard.Invalidate()
	if got := a.dashboard.HitTest(row8.X+4, row8.Y); got != -1 {
		t.Fatalf("after Invalidate, HitTest = %d, want -1", got)
	}
}

func TestPromptScrolledClickPositionsCaretOnVisibleLine(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	// Build a 12-line multiline draft so the composer vertically scrolls past
	// its capped viewport height.
	var lines []string
	for i := 0; i < 12; i++ {
		lines = append(lines, "line-"+itoa(i)+"-abcdef")
	}
	v.Prompt.SetValue(strings.Join(lines, "\n"))
	drawAt(a, 80, 24)

	rect := v.promptRect
	top := v.Prompt.view.Top()
	if rect.Empty() || top <= 0 {
		t.Fatalf("expected scrolled prompt viewport, got rect=%+v top=%d", rect, top)
	}

	// Click column 5 on the first visible line (absolute line `top`).
	col := 5
	a.Dispatch(ActionClick{X: rect.X + col, Y: rect.Y, Button: 1})
	want := v.Prompt.IndexAt(rect.W, top, col)
	if got := v.Prompt.cursor; got != want {
		t.Fatalf("click on scrolled prompt line %d col %d placed caret at %d, want %d",
			top, col, got, want)
	}

	// Click column 3 on the second visible line (absolute line `top + 1`).
	if rect.H >= 2 {
		drawAt(a, 80, 24)
		top2 := v.Prompt.view.Top()
		a.Dispatch(ActionClick{X: rect.X + 3, Y: rect.Y + 1, Button: 1})
		want2 := v.Prompt.IndexAt(rect.W, top2+1, 3)
		if got := v.Prompt.cursor; got != want2 {
			t.Fatalf("click on scrolled prompt line %d col 3 placed caret at %d, want %d",
				top2+1, got, want2)
		}
	}
}

func TestApprovalCardScrolledReasonClickPositionsCaret(t *testing.T) {
	a, _ := newTestApp()
	raiseApproval(a, true)
	drawAt(a, 80, 24)
	card := a.Current().Approval()
	if card == nil || len(card.optionRows) < 2 {
		t.Fatalf("expected approval card with 2 options, got %+v", card)
	}

	// Two-step click on "allow" enters the reason stage.
	allow := card.optionRows[1]
	a.Dispatch(ActionClick{X: allow.X + 2, Y: allow.Y, Button: 1})
	a.Dispatch(ActionClick{X: allow.X + 2, Y: allow.Y, Button: 1})
	if card.Prompt() == nil {
		t.Fatal("two-step click on allow did not enter reason stage")
	}

	// Type a long reason that wraps across multiple lines inside the 1-row
	// reason input, forcing vertical scroll (top > 0).
	longReason := strings.Repeat("reviewed ", 25)
	typeText(a, longReason)
	drawAt(a, 80, 24)

	reasonRect := card.reasonRect
	top := card.reason.view.Top()
	if reasonRect.Empty() || reasonRect.H != 1 || top <= 0 {
		t.Fatalf("expected scrolled 1-row reason editor, got rect=%+v top=%d", reasonRect, top)
	}

	col := 4
	a.Dispatch(ActionClick{X: reasonRect.X + col, Y: reasonRect.Y, Button: 1})
	want := card.reason.IndexAt(reasonRect.W, top, col)
	if got := card.reason.cursor; got != want {
		t.Fatalf("click on scrolled approval reason line %d col %d placed caret at %d, want %d",
			top, col, got, want)
	}

	// Two-step grammar preserved: clicking the highlighted option row confirms.
	allow = card.optionRows[1]
	effects := a.Dispatch(ActionClick{X: allow.X + 2, Y: allow.Y, Button: 1})
	if len(effects) != 1 {
		t.Fatalf("confirming approval from reason stage produced %#v", effects)
	}
	d, ok := effects[0].(EffectDecide)
	if !ok || !d.Decision.Allow {
		t.Fatalf("expected allow decision, got %#v", effects[0])
	}
}

func TestOverlayScrolledClickHoverAndHeaders(t *testing.T) {
	var items []Item
	for g := 0; g < 6; g++ {
		items = append(items, Item{Label: "Group " + itoa(g), Header: true})
		for j := 0; j < 4; j++ {
			id := g*4 + j
			items = append(items, Item{
				Label: "item-" + itoa(id),
				Value: "val-" + itoa(id),
			})
		}
	}

	ov := NewOverlay(OverlayPalette, "Test", items, false)
	// Move selection deep into the list so the overlay scrolls.
	for i := 0; i < 18; i++ {
		ov.Move(1)
	}
	b := render.NewBuffer(60, 10)
	ov.Draw(b, render.Rect{X: 2, Y: 1, W: 50, H: 8}, Dark())

	top := ov.list.Top()
	listRect := ov.list.Rect()
	if top <= 0 {
		t.Fatalf("expected scrolled overlay (top > 0), got top=%d rect=%+v", top, listRect)
	}

	checkedHeader := false
	checkedItem := false
	for y := listRect.Y; y < listRect.Bottom(); y++ {
		abs := top + (y - listRect.Y)
		if abs >= len(ov.filtered) {
			break
		}
		got := ov.ItemAt(listRect.X+2, y)
		if ov.filtered[abs].Header {
			checkedHeader = true
			if got != -1 {
				t.Fatalf("scrolled header row abs=%d returned %d, want -1", abs, got)
			}
		} else {
			checkedItem = true
			if got != abs {
				t.Fatalf("scrolled item row abs=%d returned %d, want %d", abs, got, abs)
			}
			if !ov.HoverAt(listRect.X+2, y) && ov.hover != abs {
				t.Fatalf("HoverAt on scrolled item %d left hover=%d", abs, ov.hover)
			}
		}
	}
	if !checkedHeader || !checkedItem {
		t.Fatalf("expected both header and item rows in scrolled overlay (header=%v item=%v)",
			checkedHeader, checkedItem)
	}
}
