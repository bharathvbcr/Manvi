package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// The mouse grammar, uniform across surfaces: a click moves the highlight, a
// click on the highlighted thing confirms it, and a click outside a floating
// surface dismisses it. These tests exist because every one of those paths
// was once either absent — clicks on an open overlay were discarded whole —
// or one stale-geometry bug away from acting on the wrong row.

// drawAt renders the app so its hit-test geometry is recorded, the same
// arrangement the runner uses every frame.
func drawAt(a *App, w, h int) *render.Buffer {
	b := render.NewBuffer(w, h)
	a.Draw(b)
	return b
}

func TestPaletteAnswersClicks(t *testing.T) {
	a, _ := newTestApp()
	key(a, "ctrl+p")
	if a.overlay == nil || a.overlay.Kind != OverlayPalette {
		t.Fatalf("ctrl+p opened %+v", a.overlay)
	}
	drawAt(a, 100, 30)

	// The rows are the host's commands in order; click the second.
	listRect := a.overlay.list.Rect()
	row := listRect.Y + 1
	a.Dispatch(ActionClick{X: listRect.X + 2, Y: row, Button: 1})
	if a.overlay == nil {
		t.Fatal("the first click accepted rather than moving the highlight")
	}
	if got := a.overlay.Sel(); got != 1 {
		t.Fatalf("the click landed on row 1 but the highlight is on %d", got)
	}

	// Second click on the highlighted row accepts it. /check takes a PATH, so
	// accepting arms the composer rather than running it with no argument.
	effects := a.Dispatch(ActionClick{X: listRect.X + 2, Y: row, Button: 1})
	if a.overlay != nil {
		t.Fatal("the confirming click left the palette open")
	}
	if len(effects) != 0 {
		t.Fatalf("accepting ran a command that needs an argument: %#v", effects)
	}
	if got := currentView(t, a).Prompt.Value(); got != "/check " {
		t.Fatalf("prompt = %q, want /check waiting for its argument", got)
	}

	// A command with no arguments runs from the same two clicks.
	currentView(t, a).Prompt.Clear()
	key(a, "ctrl+p")
	drawAt(a, 100, 30)
	// One click, not two: row 0 is already the highlighted row, and a click on
	// the row the highlight is already on is the accepting one.
	listRect = a.overlay.list.Rect()
	first := listRect.Y
	effects = a.Dispatch(ActionClick{X: listRect.X + 2, Y: first, Button: 1})
	if len(effects) != 1 {
		t.Fatalf("accepting /doctor produced %#v", effects)
	}
	if cmd, ok := effects[0].(EffectCommand); !ok || cmd.Name != "doctor" {
		t.Fatalf("accepted %#v, want the /doctor command", effects[0])
	}
}

func TestOverlayClickAwayDismissesAndAMissDoesNot(t *testing.T) {
	a, _ := newTestApp()
	key(a, "ctrl+p")
	drawAt(a, 100, 30)

	// On the border, one cell outside the item rows: swallowed, not a
	// dismissal — a near-miss must not close the list.
	a.Dispatch(ActionClick{X: a.overlayRect.X, Y: a.overlayRect.Y, Button: 1})
	if a.overlay == nil {
		t.Fatal("a click on the frame dismissed the palette")
	}

	// Well outside it: dismissed, as Esc does.
	a.Dispatch(ActionClick{X: 0, Y: 0, Button: 1})
	if a.overlay != nil {
		t.Fatal("a click away from the palette did not dismiss it")
	}
}

func TestOverlayHoverFollowsThePointer(t *testing.T) {
	a, _ := newTestApp()
	key(a, "ctrl+p")
	drawAt(a, 100, 30)

	listRect := a.overlay.list.Rect()
	y := listRect.Y + 2
	if !a.overlay.HoverAt(listRect.X+4, y) {
		t.Fatal("the first hover reported no change")
	}
	if a.overlay.HoverAt(listRect.X+6, y) {
		t.Fatal("a second hover on the same row reported a change — that is a repaint per motion event")
	}
	// The hover is not the selection: the keyboard's Enter still lands on the
	// row the keys chose.
	if a.overlay.Sel() == 2 {
		t.Fatal("a hover moved the selection")
	}
}

func TestTabStripClickSwitchesSessions(t *testing.T) {
	a, _ := newTestApp()
	a.AddSession("S2", "session two")
	drawAt(a, 100, 30)
	if len(a.tabs) < 3 { // two tabs and the new button
		t.Fatalf("the strip recorded %d refs", len(a.tabs))
	}

	// Click the first session's tab.
	var tabRect render.Rect
	for _, tab := range a.tabs {
		if !tab.IsNewButton && tab.SessionIndex == 0 {
			tabRect = tab.Rect
		}
	}
	if tabRect.Empty() {
		t.Fatal("no tab was recorded for session 0")
	}
	a.Dispatch(ActionClick{X: tabRect.X + 1, Y: tabRect.Y, Button: 1})
	if a.active != 0 {
		t.Fatalf("clicking the first tab left session %d active", a.active)
	}
}

func TestTabStripNewButtonAsksForASession(t *testing.T) {
	a, _ := newTestApp()
	a.AddSession("S2", "session two")
	drawAt(a, 100, 30)

	for _, tab := range a.tabs {
		if !tab.IsNewButton {
			continue
		}
		effects := a.Dispatch(ActionClick{X: tab.Rect.X + 1, Y: tab.Rect.Y, Button: 1})
		if len(effects) != 1 {
			t.Fatalf("the new button produced %#v", effects)
		}
		if _, ok := effects[0].(EffectNewSession); !ok {
			t.Fatalf("the new button produced %#v", effects[0])
		}
		return
	}
	t.Fatal("no new-session button was recorded")
}

func TestTheStripIsNotDrawnForASingleSession(t *testing.T) {
	a, _ := newTestApp()
	drawAt(a, 100, 30)
	if len(a.tabs) != 0 {
		t.Fatal("a one-session UI paid a row for a strip that says nothing")
	}
}

func TestApprovalCardAnswersClicks(t *testing.T) {
	a, _ := newTestApp()
	reply := raiseApproval(a, true)
	drawAt(a, 100, 30)
	card := currentCard(t, a)
	if len(card.optionRows) != 2 {
		t.Fatalf("the card recorded %d option rows", len(card.optionRows))
	}

	// Deny is the highlighted row; clicking it confirms immediately.
	deny := card.optionRows[0]
	effects := a.Dispatch(ActionClick{X: deny.X + 3, Y: deny.Y, Button: 1})
	if len(effects) != 1 {
		t.Fatalf("the confirming click produced %#v", effects)
	}
	d, ok := effects[0].(EffectDecide)
	if !ok || d.Decision.Allow {
		t.Fatalf("deny produced %#v", effects[0])
	}
	select {
	case got := <-reply:
		if got.Allow {
			t.Fatal("the blocked caller was told allow")
		}
	default:
		t.Fatal("the decision never reached the blocked caller")
	}
}

func TestApprovalClickMovesBeforeItConfirms(t *testing.T) {
	a, _ := newTestApp()
	raiseApproval(a, true)
	drawAt(a, 100, 30)
	card := currentCard(t, a)
	allow := card.optionRows[1]

	// First click on the unhighlighted row: moves, decides nothing.
	if effects := a.Dispatch(ActionClick{X: allow.X + 3, Y: allow.Y, Button: 1}); len(effects) != 0 {
		t.Fatalf("the first click decided: %#v", effects)
	}
	if card.option != 1 {
		t.Fatalf("the highlight did not move to allow: %d", card.option)
	}

	// Second click: to the reason stage, still no decision.
	if effects := a.Dispatch(ActionClick{X: allow.X + 3, Y: allow.Y, Button: 1}); len(effects) != 0 {
		t.Fatalf("choosing allow decided before the reason: %#v", effects)
	}
	if card.Prompt() == nil {
		t.Fatal("the second click did not reach the reason stage")
	}
	typeText(a, "reviewed against the plan")

	// The chosen row is the confirm button from the reason stage.
	if effects := a.Dispatch(ActionClick{X: allow.X + 3, Y: allow.Y, Button: 1}); len(effects) != 1 {
		t.Fatalf("the reason-stage confirm produced %#v", effects)
	} else if d := effects[0].(EffectDecide); !d.Decision.Allow || d.Decision.Reason == "" {
		t.Fatalf("the grant went out without its reason: %+v", d.Decision)
	}
}

func TestClicksDoNotReachBehindAnApprovalCard(t *testing.T) {
	a, _ := newTestApp()
	for i := 0; i < 4; i++ {
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindNotice, Text: "entry"}})
	}
	raiseApproval(a, true)
	drawAt(a, 100, 30)

	// A click on the transcript region, far above the card, selects nothing.
	a.Dispatch(ActionClick{X: 5, Y: 2, Button: 1})
	if currentView(t, a).Scroll.Selected() != nil {
		t.Fatal("a click reached the transcript behind the modal card")
	}
	if a.Current().Approval() == nil {
		t.Fatal("the card vanished under a stray click")
	}
}

func TestDashboardSecondClickOpensTheSession(t *testing.T) {
	a, _ := newTestApp()
	a.AddSession("S2", "session two")
	key(a, "ctrl+g") // enters the dashboard with the highlight on the active session
	if a.mode != ModeDashboard {
		t.Fatal("ctrl+g did not open the dashboard")
	}
	drawAt(a, 100, 30)

	// The highlight starts on the active session (S2, index 1); the row the
	// pointer is NOT on is session 0. The hit test reads the rows the frame
	// above just drew, so finding the row is asking the frame.
	y := -1
	for row := 0; row < 30; row++ {
		if idx := a.dashboard.HitTest(10, row); idx == 0 {
			y = row
			break
		}
	}
	if y < 0 {
		t.Fatal("the dashboard hit test found no row for session 0")
	}

	a.Dispatch(ActionClick{X: 10, Y: y, Button: 1})
	if a.dashboard.Selected() != 0 {
		t.Fatalf("the click selected %d", a.dashboard.Selected())
	}
	if a.mode != ModeDashboard {
		t.Fatal("the first click opened the session rather than selecting it")
	}
	a.Dispatch(ActionClick{X: 10, Y: y, Button: 1})
	if a.mode != ModeSession || a.active != 0 {
		t.Fatalf("the second click left mode=%v active=%d", a.mode, a.active)
	}
}

func TestPromptClickPositionsTheCaret(t *testing.T) {
	a, _ := newTestApp()
	typeText(a, "hello world")
	drawAt(a, 100, 30)
	v := currentView(t, a)
	if v.promptRect.Empty() {
		t.Fatal("the composer recorded no geometry")
	}

	a.Dispatch(ActionClick{X: v.promptRect.X + 4, Y: v.promptRect.Y, Button: 1})
	if got := v.Prompt.cursor; got != 4 {
		t.Fatalf("the caret landed at %d, want 4", got)
	}
	if v.Focus != CtxPrompt {
		t.Fatal("clicking the composer did not focus it")
	}

	// A click past the line's end lands at the end, not on the next row.
	a.Dispatch(ActionClick{X: v.promptRect.Right() - 1, Y: v.promptRect.Y, Button: 1})
	if got := v.Prompt.cursor; got != len("hello world") {
		t.Fatalf("a click past the end left the caret at %d", got)
	}
}

func TestRightClickCopiesTheEntryUnderIt(t *testing.T) {
	a, _ := newTestApp()
	for i := 0; i < 5; i++ {
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
			Kind: ui.KindNotice, Text: "entry number " + itoa(i),
		}})
	}
	drawAt(a, 80, 20)

	sb := currentView(t, a).Scroll
	row := sb.view.Bottom() - 1 // the newest entry, bottom-aligned
	effects := a.Dispatch(ActionClick{X: 4, Y: row, Button: 3})
	if len(effects) != 1 {
		t.Fatalf("right-click produced %#v", effects)
	}
	cp, ok := effects[0].(EffectCopy)
	if !ok || !strings.Contains(cp.Text, "entry number 4") {
		t.Fatalf("right-click copied %q", cp.Text)
	}
}

func TestDoubleClickFoldsTheEntry(t *testing.T) {
	a, _ := newTestApp()
	addEntries(a, 3)
	drawAt(a, 80, 20)

	sb := currentView(t, a).Scroll
	row := sb.view.Bottom() - 1
	a.Dispatch(ActionClick{X: 4, Y: row, Button: 1})
	sel := sb.Selected()
	if sel == nil || !sel.Foldable {
		t.Fatal("the fixture's newest entry is not foldable")
	}
	a.Dispatch(ActionClick{X: 4, Y: row, Button: 1})
	if !sel.Folded {
		t.Fatal("the double click did not fold the entry")
	}
}

func TestScrollbarDragScrollsTheTranscript(t *testing.T) {
	a, _ := newTestApp()
	for i := 0; i < 200; i++ {
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
			Kind: ui.KindNotice, Text: "row " + itoa(i),
		}})
	}
	drawAt(a, 80, 20)

	sb := currentView(t, a).Scroll
	bar := sb.ScrollbarCol()
	if bar < 0 {
		t.Fatal("a 200-row transcript in 20 rows drew no scrollbar")
	}

	// Grab the thumb and drag it to the top of the track.
	a.Dispatch(ActionClick{X: bar, Y: sb.view.Bottom() - 1, Button: 1})
	if !a.dragBar {
		t.Fatal("pressing the scrollbar did not grab it")
	}
	a.Dispatch(ActionMotion{X: bar, Y: sb.view.Y, Button: 1})
	if sb.Following() {
		t.Fatal("dragging to the top left the viewport pinned to the newest row")
	}
	a.Dispatch(ActionRelease{X: bar, Y: sb.view.Y, Button: 1})
	if a.dragBar {
		t.Fatal("the release did not end the drag")
	}
}

func TestWheelOverAnOpenOverlayMovesItsSelection(t *testing.T) {
	a, _ := newTestApp()
	key(a, "ctrl+p")
	drawAt(a, 100, 30)

	a.Dispatch(ActionScroll{X: a.overlayRect.X + 1, Y: a.overlayRect.Y + 2, Delta: 3})
	if a.overlay.Sel() != 1 {
		t.Fatalf("the wheel moved the palette to %d", a.overlay.Sel())
	}
}

// framesDiffer reports whether two drawn frames differ in any cell.
func framesDiffer(a, b *render.Buffer) bool {
	if a.W != b.W || a.H != b.H {
		return true
	}
	for y := 0; y < a.H; y++ {
		for x := 0; x < a.W; x++ {
			ca, cb := a.Cell(x, y), b.Cell(x, y)
			if ca.R != cb.R || !ca.Style.Equal(cb.Style) {
				return true
			}
		}
	}
	return false
}

func TestTheEmptyPanesRainMovesWithTheTick(t *testing.T) {
	a, _ := newTestApp()
	a.RemoveSession("S1")
	before := drawAt(a, 80, 24)
	a.Dispatch(ActionTick{})
	after := drawAt(a, 80, 24)
	if !framesDiffer(before, after) {
		t.Fatal("the idle backdrop did not move between ticks")
	}
}

func TestAnimationIsAbsentUnderThePlainTheme(t *testing.T) {
	a, _ := newTestApp()
	a.RemoveSession("S1")
	a.Theme = NoColorTheme()
	for i := 0; i < 30; i++ {
		a.Dispatch(ActionTick{})
	}
	before := drawAt(a, 80, 24)
	a.Dispatch(ActionTick{})
	after := drawAt(a, 80, 24)
	if framesDiffer(before, after) {
		t.Fatal("the plain theme chose no animation, but the frame moved between ticks")
	}
}

func TestScrolledDashboardHoverAndClicksTargetVisibleSessions(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionResize{W: 100, H: 12})
	for i := 1; i < 12; i++ {
		a.AddSession("S"+itoa(i+1), "session "+itoa(i+1))
	}
	key(a, "ctrl+g")
	// Select a session far enough down that the list scrolls with rows both
	// above and below the visible window.
	a.dashboard.Select(8)
	frame := strings.Join(screen(a, 100, 12), "\n")
	if a.dashboard.view.Top() <= 0 {
		t.Fatalf("expected scrolled dashboard with top > 0, got top=%d", a.dashboard.view.Top())
	}
	if a.dashboard.view.Visible() < 2 {
		t.Fatalf("expected at least 2 visible rows, got %d", a.dashboard.view.Visible())
	}
	top := a.dashboard.view.Top()

	// Hovering visible row 0 must highlight session top (hover == top+1), not 0.
	firstRow, _ := a.dashboard.view.RowRect(top)
	a.Dispatch(ActionMotion{X: firstRow.X + 2, Y: firstRow.Y, Button: 0})
	if a.dashboard.hover != top+1 {
		t.Fatalf("hover on first visible row = %d, want %d (session %d)", a.dashboard.hover, top+1, top)
	}

	// Hovering and clicking overflow indicators ("above" / "more") must miss.
	for rowY, line := range strings.Split(frame, "\n") {
		if strings.Contains(line, "above") || strings.Contains(line, "more") {
			if got := a.dashboard.HitTest(firstRow.X+2, rowY); got != -1 {
				t.Fatalf("HitTest on overflow line %q returned %d, want -1", strings.TrimSpace(line), got)
			}
			a.Dispatch(ActionMotion{X: firstRow.X + 2, Y: rowY, Button: 0})
			if a.dashboard.hover != 0 {
				t.Fatalf("hover on overflow line %q = %d, want 0", strings.TrimSpace(line), a.dashboard.hover)
			}
			a.Dispatch(ActionClick{X: firstRow.X + 2, Y: rowY, Button: 1})
			if a.dashboard.Selected() != 8 {
				t.Fatalf("click on overflow line %q changed selection to %d", strings.TrimSpace(line), a.dashboard.Selected())
			}
		}
	}

	// Single-click on visible row 0 selects session top, staying in dashboard.
	a.Dispatch(ActionClick{X: firstRow.X + 2, Y: firstRow.Y, Button: 1})
	if a.dashboard.Selected() != top {
		t.Fatalf("single-click on first visible row selected %d, want %d", a.dashboard.Selected(), top)
	}
	if a.mode != ModeDashboard {
		t.Fatal("single-click opened the session instead of selecting it")
	}

	// Second click on the same cell opens that exact session.
	a.Dispatch(ActionClick{X: firstRow.X + 2, Y: firstRow.Y, Button: 1})
	if a.mode != ModeSession || a.active != top {
		t.Fatalf("double-click left mode=%v active=%d, want ModeSession active=%d", a.mode, a.active, top)
	}

	// Invalidate and empty renders clear the stored scroll offset.
	a.dashboard.Invalidate()
	if a.dashboard.view.Top() != 0 || a.dashboard.view.Visible() != 0 || a.dashboard.hover != 0 {
		t.Fatalf("Invalidate left top=%d rows=%d hover=%d", a.dashboard.view.Top(), a.dashboard.view.Visible(), a.dashboard.hover)
	}
	a.dashboard.view.Set(render.Rect{W: 100, H: 12}, 1, 20, 5)
	a.dashboard.Draw(render.NewBuffer(100, 12), render.Rect{W: 100, H: 12}, Dark(), nil, "", 0, false)
	if a.dashboard.view.Top() != 0 {
		t.Fatalf("empty Draw left top=%d, want 0", a.dashboard.view.Top())
	}
}

func TestScrolledComposerClickPlacesCaretOnVisibleLine(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	lines := []string{
		"line00", "line01", "line02", "line03", "line04",
		"line05", "line06", "line07", "line08", "line09",
	}
	v.Prompt.SetValue(strings.Join(lines, "\n"))
	drawAt(a, 80, 24)
	if v.promptRect.Empty() {
		t.Fatal("the composer recorded no geometry")
	}
	if v.Prompt.view.Top() <= 0 {
		t.Fatalf("expected scrolled composer with top > 0, got top=%d (promptRect=%+v)", v.Prompt.view.Top(), v.promptRect)
	}
	top := v.Prompt.view.Top()

	// Each line is 6 chars + '\n' = 7 runes. Clicking the first visible row
	// at column 3 must place the caret on lines[top], not lines[0].
	a.Dispatch(ActionClick{X: v.promptRect.X + 3, Y: v.promptRect.Y, Button: 1})
	wantFirst := top*7 + 3
	if got := v.Prompt.cursor; got != wantFirst {
		t.Fatalf("click on top visible row placed caret at %d, want %d (top=%d)", got, wantFirst, top)
	}

	// Clicking the last visible row at column 2 lands on lines[top+H-1].
	lastVisRow := v.promptRect.H - 1
	a.Dispatch(ActionClick{X: v.promptRect.X + 2, Y: v.promptRect.Y + lastVisRow, Button: 1})
	wantLast := (top+lastVisRow)*7 + 2
	if got := v.Prompt.cursor; got != wantLast {
		t.Fatalf("click on last visible row placed caret at %d, want %d (top=%d, h=%d)", got, wantLast, top, v.promptRect.H)
	}

	// Clearing resets the stored scroll offset so subsequent un-scrolled calls start at 0.
	v.Prompt.Clear()
	if v.Prompt.view.Top() != 0 {
		t.Fatalf("Clear left prompt top=%d, want 0", v.Prompt.view.Top())
	}
	v.Prompt.view.Set(render.Rect{W: 80, H: 3}, 1, 10, 3)
	v.Prompt.Draw(render.NewBuffer(40, 2), render.Rect{W: 40, H: 2}, Dark(), true)
	if v.Prompt.view.Top() != 0 {
		t.Fatalf("empty Draw left prompt top=%d, want 0", v.Prompt.view.Top())
	}
}

func TestScrolledApprovalReasonClickPlacesCaretOnVisibleWrappedLine(t *testing.T) {
	a, _ := newTestApp()
	raiseApproval(a, true)
	drawAt(a, 100, 30)
	card := currentCard(t, a)
	allow := card.optionRows[1]

	// Move highlight to Allow and enter the reason stage.
	a.Dispatch(ActionClick{X: allow.X + 3, Y: allow.Y, Button: 1})
	a.Dispatch(ActionClick{X: allow.X + 3, Y: allow.Y, Button: 1})
	drawAt(a, 100, 30)
	if card.reasonRect.Empty() || card.reasonRect.H != 1 {
		t.Fatalf("unexpected reasonRect: %+v", card.reasonRect)
	}

	w := card.reasonRect.W
	// Three wrapped lines in a 1-row reason field: top must scroll to row 2.
	reason := strings.Repeat("a", w) + strings.Repeat("b", w) + "hello world"
	card.reason.SetValue(reason)
	drawAt(a, 100, 30)
	if card.reason.view.Top() != 2 {
		t.Fatalf("reason.top = %d, want 2 (width=%d)", card.reason.view.Top(), w)
	}

	// Clicking column 0 of the single visible row lands on 'h' (index 2*w), not 0.
	a.Dispatch(ActionClick{X: card.reasonRect.X, Y: card.reasonRect.Y, Button: 1})
	if got := card.reason.cursor; got != 2*w {
		t.Fatalf("click at col 0 placed caret at %d, want %d", got, 2*w)
	}

	// Clicking column 4 of the visible row lands on 'o' (index 2*w + 4), not 4.
	a.Dispatch(ActionClick{X: card.reasonRect.X + 4, Y: card.reasonRect.Y, Button: 1})
	if got := card.reason.cursor; got != 2*w+4 {
		t.Fatalf("click at col 4 placed caret at %d, want %d", got, 2*w+4)
	}

	// Clicking past the end of the visible wrapped line lands at the end of the buffer.
	a.Dispatch(ActionClick{X: card.reasonRect.Right() - 1, Y: card.reasonRect.Y, Button: 1})
	if got := card.reason.cursor; got != len(reason) {
		t.Fatalf("click past end placed caret at %d, want %d", got, len(reason))
	}
}
