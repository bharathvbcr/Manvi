package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func buildCapsuleTestScrollback() *Scrollback {
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "fix the bug"})                                          // 0
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "needle-in-thought: checking parser"})                   // 1 (capsule start)
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`)})      // 2 (absorbed)
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "needle-in-read\nline2\n"})          // 3 (hidden in collapsed capsule)
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", Arguments: []byte(`{"cmd":"go test"}`)}) // 4 (absorbed)
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", IsError: true, Text: "FAIL pkg/x"})     // 5 (pinned!)
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "path.protected", Severity: "hard", Text: "blocked .env"})  // 6 (pinned!)
	s.Append(ui.Event{Kind: ui.KindText, Text: "final answer"})                                              // 7
	return s
}

func TestSelectDeltaCollapsedCapsuleStopsAtHeaderAndPinned(t *testing.T) {
	th := Dark()
	s := buildCapsuleTestScrollback()
	buf := render.NewBuffer(90, 20)
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 20}, th, true)

	// Walk upward from bottom with k (SelectDelta(-1)):
	// Expect stops: 7 (reply) -> 6 (pinned policy) -> 5 (pinned error) -> 1 (capsule header) -> 0 (turn start).
	wantUp := []selectStop{
		{entry: 7, header: false},
		{entry: 6, header: false},
		{entry: 5, header: false},
		{entry: 1, header: true},
		{entry: 0, header: false},
	}
	for step, want := range wantUp {
		s.SelectDelta(-1, th)
		if s.selected != want.entry || s.selectedHeader != want.header {
			t.Fatalf("up step %d: selected=(%d, header=%v), want (%d, header=%v)", step, s.selected, s.selectedHeader, want.entry, want.header)
		}
		if s.expandedCapsules[1] {
			t.Fatalf("up step %d: SelectDelta must not auto-expand collapsed capsule", step)
		}
	}

	// Walk downward with j (SelectDelta(+1)):
	// Expect stops: 1 (capsule header) -> 5 (pinned error) -> 6 (pinned policy) -> 7 (reply).
	wantDown := []selectStop{
		{entry: 1, header: true},
		{entry: 5, header: false},
		{entry: 6, header: false},
		{entry: 7, header: false},
	}
	for step, want := range wantDown {
		s.SelectDelta(1, th)
		if s.selected != want.entry || s.selectedHeader != want.header {
			t.Fatalf("down step %d: selected=(%d, header=%v), want (%d, header=%v)", step, s.selected, s.selectedHeader, want.entry, want.header)
		}
		if s.expandedCapsules[1] {
			t.Fatalf("down step %d: SelectDelta must not auto-expand collapsed capsule", step)
		}
	}

	// Pressing Enter (ToggleFold) on the capsule header expands it so entry 1
	// and interior entry 3 become reachable as distinct stops.
	s.selected = 1
	s.selectedHeader = true
	if !s.ToggleFold() {
		t.Fatal("ToggleFold on capsule header returned false")
	}
	if !s.expandedCapsules[1] {
		t.Fatal("ToggleFold on capsule header did not expand capsule")
	}
	s.SelectDelta(1, th)
	if s.selected != 1 || s.selectedHeader {
		t.Fatalf("after expanding capsule, SelectDelta(+1) from header landed on (%d, header=%v), want (1, header=false)", s.selected, s.selectedHeader)
	}
	s.SelectDelta(1, th)
	if s.selected != 3 || s.selectedHeader {
		t.Fatalf("after entry 1, SelectDelta(+1) landed on (%d, header=%v), want (3, header=false)", s.selected, s.selectedHeader)
	}
	s.SelectDelta(-1, th)
	if s.selected != 1 || s.selectedHeader {
		t.Fatalf("SelectDelta(-1) from entry 3 landed on (%d, header=%v), want (1, header=false)", s.selected, s.selectedHeader)
	}
	s.SelectDelta(-1, th)
	if s.selected != 1 || !s.selectedHeader {
		t.Fatalf("SelectDelta(-1) from entry 1 landed on (%d, header=%v), want (1, header=true)", s.selected, s.selectedHeader)
	}
}

func TestExpandedCapsuleFirstEntryUnfoldAndSingleRowHighlight(t *testing.T) {
	th := Dark()
	s := buildCapsuleTestScrollback()
	if !s.ToggleCapsule(1) {
		t.Fatal("ToggleCapsule(1) failed")
	}
	// Find screen rows of the capsule header and entry 1.
	findHeaderAndFirst := func(buf *render.Buffer) (hdrY, firstY int) {
		s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 20}, th, true)
		hdrY, firstY = -1, -1
		for i, r := range s.layout {
			if r.gap {
				continue
			}
			y := s.pad + i
			if r.entry == 1 && r.capsuleStart == 1 {
				hdrY = y
			}
			if r.entry == 1 && r.capsuleStart < 0 && r.first {
				firstY = y
			}
		}
		if hdrY < 0 || firstY < 0 {
			t.Fatalf("missing header (%d) or first entry (%d) row in expanded capsule", hdrY, firstY)
		}
		return hdrY, firstY
	}

	caret := th.Glyphs().Caret
	caretAt := func(buf *render.Buffer, y int) bool {
		return string(buf.Cell(0, y).R) == caret
	}

	// Selecting the capsule header highlights only the header row.
	s.selected = 1
	s.selectedHeader = true
	buf := render.NewBuffer(90, 20)
	hdrY, firstY := findHeaderAndFirst(buf)
	if !caretAt(buf, hdrY) {
		t.Fatalf("expected caret on capsule header row y=%d", hdrY)
	}
	if caretAt(buf, firstY) {
		t.Fatalf("entry 1 row y=%d must not get caret when capsule header is selected", firstY)
	}
	if buf.Cell(10, firstY).Style.Bg != th.Bg {
		t.Fatalf("entry 1 row y=%d was tinted when capsule header was selected", firstY)
	}

	// Stepping to entry 1 highlights only entry 1's row, not the header.
	s.SelectDelta(1, th)
	if s.selected != 1 || s.selectedHeader {
		t.Fatalf("selected=(%d, header=%v), want (1, header=false)", s.selected, s.selectedHeader)
	}
	buf = render.NewBuffer(90, 20)
	hdrY, firstY = findHeaderAndFirst(buf)
	if caretAt(buf, hdrY) {
		t.Fatalf("capsule header row y=%d must not get caret when entry 1 is selected", hdrY)
	}
	if buf.Cell(10, hdrY).Style.Bg != th.Bg {
		t.Fatalf("capsule header row y=%d was tinted when entry 1 was selected", hdrY)
	}
	if !caretAt(buf, firstY) {
		t.Fatalf("expected caret on entry 1 row y=%d", firstY)
	}

	// Pressing e / Enter (ToggleFold) on entry 1 unfolds entry 1 without collapsing the capsule.
	if !s.entries[1].Folded {
		t.Fatal("expected settled reasoning entry 1 to start folded")
	}
	if !s.ToggleFold() {
		t.Fatal("ToggleFold on entry 1 returned false")
	}
	if !s.expandedCapsules[1] {
		t.Fatal("ToggleFold on entry 1 wrongly collapsed capsule 1")
	}
	if s.entries[1].Folded {
		t.Fatal("ToggleFold on entry 1 did not unfold entry 1")
	}

	// Stepping back to the header and pressing Enter collapses the capsule.
	s.SelectDelta(-1, th)
	if !s.ToggleFold() {
		t.Fatal("ToggleFold on capsule header returned false")
	}
	if s.expandedCapsules[1] {
		t.Fatal("ToggleFold on capsule header did not collapse capsule 1")
	}
}

func TestExpandedCapsuleFirstEntryDoubleClickUnfolds(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.Scroll.StackWork = true
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "inspect"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindReasoning, Text: "line1\nline2\nline3"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`)}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "ok\n"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "done"}})

	drawAt(a, 90, 20)
	sb := v.Scroll

	// Single-click the capsule header to expand it.
	hdrY := -1
	for i, r := range sb.layout {
		if r.capsuleStart == 1 {
			hdrY = sb.view.Y + sb.pad + i - sb.scroll
			break
		}
	}
	if hdrY < 0 {
		t.Fatal("capsule header row not found")
	}
	a.Dispatch(ActionClick{X: sb.view.X + 2, Y: hdrY, Button: 1})
	if !sb.expandedCapsules[1] {
		t.Fatal("single click on capsule header did not expand capsule")
	}
	drawAt(a, 90, 20)

	// Locate entry 1's own row beneath the header and double-click it.
	firstY := -1
	for i, r := range sb.layout {
		if r.entry == 1 && r.capsuleStart < 0 && r.first {
			firstY = sb.view.Y + sb.pad + i - sb.scroll
			break
		}
	}
	if firstY < 0 {
		t.Fatal("entry 1 row not found after expanding capsule")
	}
	if !sb.entries[1].Folded {
		t.Fatal("expected entry 1 to start folded")
	}
	a.Dispatch(ActionClick{X: sb.view.X + 2, Y: firstY, Button: 1})
	a.Dispatch(ActionClick{X: sb.view.X + 2, Y: firstY, Button: 1})

	if !sb.expandedCapsules[1] {
		t.Fatal("double-click on entry 1 wrongly collapsed the capsule")
	}
	if sb.entries[1].Folded {
		t.Fatal("double-click on entry 1 did not unfold entry 1")
	}
	if sb.selected != 1 || sb.selectedHeader {
		t.Fatalf("after double-click on entry 1, selected=(%d, header=%v), want (1, header=false)", sb.selected, sb.selectedHeader)
	}
}

func TestCollapsedCapsulePinsApprovalDoneDecisions(t *testing.T) {
	th := Dark()
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "deploy"})                                          // 0
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "checking deploy plan"})                            // 1 (capsule start)
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`)}) // 2 (absorbed)
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "package main\n"})              // 3 (hidden)
	s.Append(ui.Event{Kind: ui.KindApproval, Rule: "exec.write", Text: "allow deploy?"})                // 4 (pinned)
	s.Append(ui.Event{Kind: ui.KindApprovalDone, Text: "allowed: operator approved"})                   // 5 (pinned!)
	s.Append(ui.Event{Kind: ui.KindApproval, Text: "which environment?"})                               // 6 (pinned)
	s.Append(ui.Event{Kind: ui.KindApprovalDone, Text: "answered: staging"})                            // 7 (pinned!)
	s.Append(ui.Event{Kind: ui.KindText, Text: "deployed to staging"})                                  // 8

	// Entry.Status must keep StatusNeutral for KindApprovalDone so answered
	// questions are never miscoloured as grants.
	for _, idx := range []int{5, 7} {
		if got := s.entries[idx].Status(); got != StatusNeutral {
			t.Fatalf("entry %d KindApprovalDone Status() = %v, want StatusNeutral", idx, got)
		}
	}

	s.SetFoldAll(true)
	rows := s.rows(th, 100)
	var rendered strings.Builder
	for _, r := range rows {
		rendered.WriteString(r.line.Text())
		rendered.WriteByte('\n')
	}
	out := rendered.String()
	for _, want := range []string{"allow deploy?", "allowed: operator approved", "which environment?", "answered: staging"} {
		if !strings.Contains(out, want) {
			t.Fatalf("collapsed capsule hid approval/decision %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Read a.go") {
		t.Fatalf("collapsed capsule should still hide routine read:\n%s", out)
	}

	// Keyboard navigation stops at header and every pinned approval + decision.
	wantUp := []selectStop{
		{entry: 8, header: false},
		{entry: 7, header: false},
		{entry: 6, header: false},
		{entry: 5, header: false},
		{entry: 4, header: false},
		{entry: 1, header: true},
		{entry: 0, header: false},
	}
	for step, want := range wantUp {
		s.SelectDelta(-1, th)
		if s.selected != want.entry || s.selectedHeader != want.header {
			t.Fatalf("up step %d: selected=(%d, header=%v), want (%d, header=%v)", step, s.selected, s.selectedHeader, want.entry, want.header)
		}
	}
}

func TestCapsuleStartAbsorbedAndPinnedEdgeCases(t *testing.T) {
	th := Dark()

	// Case 1: First entry of capsule is absorbed (ToolStart absorbed by ToolResult).
	s1 := NewScrollback()
	s1.StackWork = true
	s1.Append(ui.Event{Kind: ui.KindTurnStart, Text: "read"})                                            // 0
	s1.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`)}) // 1 (absorbed, capsule start)
	s1.Append(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "hello\n"})                     // 2
	s1.Append(ui.Event{Kind: ui.KindReasoning, Text: "done reading"})                                    // 3
	s1.Append(ui.Event{Kind: ui.KindText, Text: "answer"})                                               // 4

	if !s1.entries[1].absorbed {
		t.Fatal("expected entry 1 to be absorbed")
	}
	if !s1.ToggleCapsule(1) {
		t.Fatal("ToggleCapsule(1) failed")
	}
	s1.selected = 1
	s1.selectedHeader = true
	// Stepping down from header must skip absorbed entry 1 and land on entry 2.
	s1.SelectDelta(1, th)
	if s1.selected != 2 || s1.selectedHeader {
		t.Fatalf("absorbed start: SelectDelta(+1) from header landed on (%d, header=%v), want (2, header=false)", s1.selected, s1.selectedHeader)
	}
	// Stepping back up from entry 2 must land on header (1, true), skipping absorbed (1, false).
	s1.SelectDelta(-1, th)
	if s1.selected != 1 || !s1.selectedHeader {
		t.Fatalf("absorbed start: SelectDelta(-1) from entry 2 landed on (%d, header=%v), want (1, header=true)", s1.selected, s1.selectedHeader)
	}
	// Turning StackWork off while on absorbed header must clear selectedHeader and snap off absorbed entry 1.
	s1.ToggleStackWork()
	if s1.selectedHeader {
		t.Fatal("ToggleStackWork(false) left selectedHeader=true")
	}
	if s1.selected != 2 {
		t.Fatalf("ToggleStackWork(false) from absorbed header landed on %d, want 2", s1.selected)
	}

	// Case 2: First entry of collapsed capsule is itself pinned.
	s2 := NewScrollback()
	s2.StackWork = true
	s2.Append(ui.Event{Kind: ui.KindTurnStart, Text: "check"})          // 0
	s2.Append(ui.Event{Kind: ui.KindApproval, Text: "approve run?"})    // 1 (pinned capsule start)
	s2.Append(ui.Event{Kind: ui.KindApprovalDone, Text: "allowed: ok"}) // 2 (pinned)
	s2.Append(ui.Event{Kind: ui.KindReasoning, Text: "hidden thought"}) // 3 (hidden)
	s2.Append(ui.Event{Kind: ui.KindText, Text: "done"})                // 4

	// Walking down from 0 must stop at header (1, true), then pinned entry (1, false), then pinned decision (2, false).
	s2.selected = 0
	s2.selectedHeader = false
	wantDown := []selectStop{
		{entry: 1, header: true},
		{entry: 1, header: false},
		{entry: 2, header: false},
		{entry: 4, header: false},
	}
	for step, want := range wantDown {
		s2.SelectDelta(1, th)
		if s2.selected != want.entry || s2.selectedHeader != want.header {
			t.Fatalf("pinned start down step %d: selected=(%d, header=%v), want (%d, header=%v)", step, s2.selected, s2.selectedHeader, want.entry, want.header)
		}
	}
	// ToggleFold on pinned start entry (1, false) must NOT expand the capsule.
	s2.selected = 1
	s2.selectedHeader = false
	s2.ToggleFold()
	if s2.expandedCapsules[1] {
		t.Fatal("ToggleFold on pinned start entry wrongly expanded capsule")
	}
	// ToggleFold on header (1, true) DOES expand the capsule.
	s2.selected = 1
	s2.selectedHeader = true
	if !s2.ToggleFold() || !s2.expandedCapsules[1] {
		t.Fatal("ToggleFold on capsule header failed to expand capsule")
	}
}

func TestSearchExpandsCollapsedCapsuleAndRevealsMatch(t *testing.T) {
	th := Dark()
	s := buildCapsuleTestScrollback()
	buf := render.NewBuffer(90, 20)
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 20}, th, true)

	if s.expandedCapsules[1] {
		t.Fatal("capsule should start collapsed")
	}
	if !s.SetSearch("needle-in", th) {
		t.Fatal("SetSearch found no matches for needle-in")
	}
	if !s.expandedCapsules[1] {
		t.Fatal("SetSearch must expand enclosing collapsed capsule")
	}
	if s.selected != 1 {
		t.Fatalf("first match selected=%d, want 1", s.selected)
	}

	// Collapse again and verify NextMatch expands it and unfolds the matched ToolResult (entry 3).
	if !s.ToggleCapsule(1) {
		t.Fatal("ToggleCapsule failed to collapse")
	}
	if s.expandedCapsules[1] {
		t.Fatal("capsule should be collapsed before NextMatch")
	}
	if !s.NextMatch(th) {
		t.Fatal("NextMatch returned false")
	}
	if !s.expandedCapsules[1] {
		t.Fatal("NextMatch must expand enclosing collapsed capsule")
	}
	if s.selected != 3 {
		t.Fatalf("NextMatch selected=%d, want 3", s.selected)
	}
	if s.entries[3].Folded {
		t.Fatal("NextMatch must unfold matched entry")
	}
	// Verify matched entry actually has a rendered row now.
	foundRow := false
	for _, r := range s.rows(th, 90) {
		if r.entry == 3 && !r.gap {
			foundRow = true
			break
		}
	}
	if !foundRow {
		t.Fatal("matched entry 3 has no visible row after NextMatch")
	}

	// Collapse again and verify PrevMatch expands it too.
	if !s.ToggleCapsule(1) {
		t.Fatal("ToggleCapsule failed to collapse")
	}
	if !s.PrevMatch(th) {
		t.Fatal("PrevMatch returned false")
	}
	if !s.expandedCapsules[1] {
		t.Fatal("PrevMatch must expand enclosing collapsed capsule")
	}
	if s.selected != 1 {
		t.Fatalf("PrevMatch selected=%d, want 1", s.selected)
	}
}

func TestPinnedRowsSurviveSetFoldAllTrue(t *testing.T) {
	th := Dark()
	s := buildCapsuleTestScrollback()
	// Add a granted and a degraded entry inside the same work run before the final reply.
	s.entries = s.entries[:7]
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "patch_file", Text: "patched", GrantID: "G-42", GrantedBy: "human"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", Text: "ran", Weakened: []string{"posture=relaxed"}})
	s.Append(ui.Event{Kind: ui.KindText, Text: "done"})

	// Expand everything, then fold everything.
	s.SetFoldAll(false)
	s.SetFoldAll(true)

	rows := s.rows(th, 100)
	var all strings.Builder
	for _, r := range rows {
		all.WriteString(r.line.Text())
		all.WriteByte('\n')
	}
	rendered := all.String()
	for _, mustKeep := range []string{"FAIL pkg/x", "blocked .env", "G-42", "posture=relaxed"} {
		if !strings.Contains(rendered, mustKeep) {
			t.Errorf("pinned safety detail %q disappeared after SetFoldAll(true):\n%s", mustKeep, rendered)
		}
	}
}

func TestDragSelectionClearsOnReflowAndPreservesAboveStreamingTail(t *testing.T) {
	th := Dark()
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "hello operator prompt"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "streaming reply line 1"})

	buf := render.NewBuffer(80, 12)
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 80, H: 12}, th, false)

	// Select text on row 0 (TurnStart), which sits above the streaming reply.
	s.sel.Begin(0, 0)
	s.sel.Update(0, 12)
	s.sel.End()
	if !s.sel.Active {
		t.Fatal("selection should be active")
	}

	// Stream more deltas into the reply at the tail: selection above must survive!
	s.Append(ui.Event{Kind: ui.KindText, Text: "\nstreaming reply line 2"})
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 80, H: 12}, th, false)
	if !s.sel.Active {
		t.Fatal("selection above streaming tail was wrongly cleared")
	}

	// Reflow via ToggleStackWork clears selection.
	s.ToggleStackWork()
	if s.sel.Active {
		t.Fatal("ToggleStackWork must clear drag selection")
	}

	// Reflow via width change clears selection.
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 80, H: 12}, th, false)
	s.sel.Begin(0, 0)
	s.sel.Update(0, 10)
	s.sel.End()
	bufNarrow := render.NewBuffer(60, 12)
	s.Draw(bufNarrow, render.Rect{X: 0, Y: 0, W: 60, H: 12}, th, false)
	if s.sel.Active {
		t.Fatal("width change in Draw must clear drag selection")
	}

	// Reflow via transition from non-scrollable (W) to scrollable (W-1) clears selection.
	s2 := NewScrollback()
	s2.Append(ui.Event{Kind: ui.KindTurnStart, Text: "row zero"})
	s2.Append(ui.Event{Kind: ui.KindText, Text: "line1\nline2"})
	bufSmall := render.NewBuffer(40, 6)
	s2.Draw(bufSmall, render.Rect{X: 0, Y: 0, W: 40, H: 6}, th, false)
	if s2.ScrollbarCol() != -1 {
		t.Fatalf("expected non-scrollable initially, barCol=%d", s2.ScrollbarCol())
	}
	s2.sel.Begin(0, 0)
	s2.sel.Update(0, 8)
	s2.sel.End()
	s2.Append(ui.Event{Kind: ui.KindText, Text: "\nline3\nline4\nline5\nline6\nline7"})
	s2.Draw(bufSmall, render.Rect{X: 0, Y: 0, W: 40, H: 6}, th, false)
	if s2.ScrollbarCol() == -1 {
		t.Fatal("expected scrollable after adding lines")
	}
	if s2.sel.Active {
		t.Fatal("W -> W-1 scrollbar transition must clear drag selection")
	}

	// Reflow via live work run collapsing into a capsule clears selection overlapping the run.
	s3 := NewScrollback()
	s3.StackWork = true
	s3.Append(ui.Event{Kind: ui.KindTurnStart, Text: "prompt"})
	s3.Append(ui.Event{Kind: ui.KindReasoning, Text: "first thought"})
	s3.Draw(buf, render.Rect{X: 0, Y: 0, W: 80, H: 12}, th, false)
	lastRow := len(s3.layout) - 1
	s3.sel.Begin(lastRow, 0)
	s3.sel.Update(lastRow, 10)
	s3.sel.End()
	// Adding a second work entry collapses entries 1..2 into a work capsule.
	s3.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	s3.Draw(buf, render.Rect{X: 0, Y: 0, W: 80, H: 12}, th, false)
	if s3.sel.Active {
		t.Fatal("live work run collapsing into capsule must clear overlapping drag selection")
	}
}

func TestNarrowWindowClearsInspectorFocusTrap(t *testing.T) {
	th := Dark()
	v := NewAgentView("s1", "test")
	v.Inspector.Open = true
	v.Focus = CtxInspector

	// Wide terminal keeps CtxInspector.
	wideBuf := render.NewBuffer(130, 30)
	v.Draw(wideBuf, render.Rect{X: 0, Y: 0, W: 130, H: 30}, th, 0, nil, false)
	if v.Focus != CtxInspector {
		t.Fatalf("wide terminal should keep CtxInspector, got %v", v.Focus)
	}

	// Narrow terminal (< 116 cols) hides drawer and must fall back Focus to CtxPrompt.
	narrowBuf := render.NewBuffer(100, 30)
	v.Draw(narrowBuf, render.Rect{X: 0, Y: 0, W: 100, H: 30}, th, 0, nil, false)
	if v.Focus != CtxPrompt {
		t.Fatalf("narrow terminal with hidden drawer trapped Focus=%v, want CtxPrompt", v.Focus)
	}
}

func TestToggleCapsuleRejectsNonCapsuleAndUpdateDragAutoscrolls(t *testing.T) {
	th := Dark()
	s := buildCapsuleTestScrollback()
	if s.ToggleCapsule(0) {
		t.Fatal("ToggleCapsule accepted TurnStart index 0")
	}
	if s.ToggleCapsule(3) {
		t.Fatal("ToggleCapsule accepted interior capsule index 3")
	}
	if s.ToggleCapsule(7) {
		t.Fatal("ToggleCapsule accepted Text index 7")
	}
	if !s.ToggleCapsule(1) {
		t.Fatal("ToggleCapsule rejected valid capsule start index 1")
	}

	// Build a scrollable transcript to test drag autoscroll past top and bottom edges.
	long := NewScrollback()
	for i := 0; i < 20; i++ {
		long.Append(ui.Event{Kind: ui.KindText, Text: "line " + itoa(i) + "\n"})
	}
	buf := render.NewBuffer(40, 5)
	long.Draw(buf, render.Rect{X: 0, Y: 2, W: 40, H: 5}, th, false)
	startScroll := long.scroll
	if startScroll == 0 {
		t.Fatal("expected scrolled transcript at bottom")
	}
	if !long.BeginDrag(4, 4) {
		t.Fatal("BeginDrag inside viewport failed")
	}
	// Drag above top edge (Y=2) -> must autoscroll up.
	long.UpdateDrag(4, 1)
	if long.scroll >= startScroll {
		t.Fatalf("UpdateDrag above top edge did not scroll up: scroll=%d, start=%d", long.scroll, startScroll)
	}
	afterUp := long.scroll
	// Drag below bottom edge (Bottom=7) -> must autoscroll down.
	long.UpdateDrag(4, 8)
	if long.scroll <= afterUp {
		t.Fatalf("UpdateDrag below bottom edge did not scroll down: scroll=%d, afterUp=%d", long.scroll, afterUp)
	}
}

func TestStackSlashCommand(t *testing.T) {
	app := NewApp(Dark(), nil)
	app.adaptiveWork = true
	v := app.AddSession("s1", "test")
	if !v.Scroll.StackWork {
		t.Fatal("expected StackWork default true with adaptiveWork enabled")
	}

	// /stack is this package's; /compact is the host's, which summarizes the
	// conversation, so it must not be listed here.
	hasStack, hasCompact := false, false
	for _, spec := range uiCommands {
		if spec.Name == "stack" {
			hasStack = true
		}
		if spec.Name == "compact" {
			hasCompact = true
		}
	}
	if !hasStack || hasCompact {
		t.Fatalf("uiCommands stack=%v compact=%v, want stack=true compact=false", hasStack, hasCompact)
	}

	// /stack toggles off.
	app.runCommand("stack", "")
	if v.Scroll.StackWork {
		t.Fatal("/stack did not toggle StackWork off")
	}
	app.runCommand("stack", "")
	if !v.Scroll.StackWork {
		t.Fatal("second /stack did not toggle StackWork on")
	}

	// /edit must be advertised in uiCommands and emit EffectExternalEditor.
	hasEdit := false
	for _, spec := range uiCommands {
		if spec.Name == "edit" {
			hasEdit = true
			break
		}
	}
	if !hasEdit {
		t.Fatal("uiCommands missing /edit")
	}
	v.Prompt.SetValue("draft via slash")
	effs := app.runCommand("edit", "")
	if len(effs) != 1 {
		t.Fatalf("/edit returned %d effects, want 1", len(effs))
	}
	ee, ok := effs[0].(EffectExternalEditor)
	if !ok || ee.SessionID != "s1" || ee.Initial != "draft via slash" {
		t.Fatalf("/edit effect = %#v, want EffectExternalEditor{SessionID:s1, Initial:draft via slash}", effs[0])
	}
}

func TestShortActionPasteSanitizesControlsAndCRLF(t *testing.T) {
	app := NewApp(Dark(), nil)
	v := app.AddSession("s1", "test")

	// Short paste (<=200 chars) with ESC, BEL, C1 CSI, DEL, and CRLF must be sanitized.
	app.Dispatch(ActionPaste{Text: "hello\x1b[31m\x07\r\nworld\u009b!\x7f"})
	if got := v.Prompt.Value(); got != "hello[31m\nworld!" {
		t.Fatalf("short ActionPaste value = %q, want %q", got, "hello[31m\nworld!")
	}
}

func TestInspectorTabDiffsUnifiedSteppingCompletedAndPending(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()

	// Two completed edits followed by one pending edit (no ToolResult yet).
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"alpha.go","target_content":"a := 1","replacement_content":"a := 2"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "patch_file", Text: "patched alpha.go",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "write_file",
		Arguments: []byte(`{"path":"beta.go","content":"package beta\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "write_file", Text: "wrote beta.go",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"gamma.go","target_content":"g := 1","replacement_content":"g := 2"}`),
	}})

	// CopyOverlay must continue to use editsOf (only completed edits).
	ov := CopyOverlay(v)
	if ov == nil {
		t.Fatal("CopyOverlay returned nil")
	}
	var lastEditDetail string
	for _, it := range ov.items {
		if it.Label == "Last edit diff" {
			lastEditDetail = it.Detail
		}
	}
	if !strings.Contains(lastEditDetail, "beta.go") || strings.Contains(lastEditDetail, "gamma.go") {
		t.Fatalf("CopyOverlay Last edit diff = %q, want beta.go (pending gamma.go excluded)", lastEditDetail)
	}

	verifyStepCycle := func(mode string, w, h int) {
		t.Helper()
		v.Inspector.SetTab(TabDiffs)
		v.Inspector.diffIdx = -1 // latest = gamma.go (index 2, pending)

		lbl, _ := v.Inspector.CopyContent(v)
		if !strings.Contains(lbl, "gamma.go") {
			t.Fatalf("%s: initial latest diff = %q, want gamma.go", mode, lbl)
		}
		// Step left/h -> beta.go (index 1).
		key(a, "left")
		lbl, _ = v.Inspector.CopyContent(v)
		if v.Inspector.diffIdx != 1 || !strings.Contains(lbl, "beta.go") {
			t.Fatalf("%s: after left, diffIdx=%d label=%q, want 1/beta.go", mode, v.Inspector.diffIdx, lbl)
		}
		// Step h -> alpha.go (index 0).
		a.Dispatch(ActionRune{Runes: []rune{'h'}})
		lbl, _ = v.Inspector.CopyContent(v)
		if v.Inspector.diffIdx != 0 || !strings.Contains(lbl, "alpha.go") {
			t.Fatalf("%s: after h, diffIdx=%d label=%q, want 0/alpha.go", mode, v.Inspector.diffIdx, lbl)
		}
		// Step right -> beta.go (index 1).
		key(a, "right")
		lbl, _ = v.Inspector.CopyContent(v)
		if v.Inspector.diffIdx != 1 || !strings.Contains(lbl, "beta.go") {
			t.Fatalf("%s: after right, diffIdx=%d label=%q, want 1/beta.go", mode, v.Inspector.diffIdx, lbl)
		}
		// Step l -> gamma.go (index 2 / -1 pending).
		a.Dispatch(ActionRune{Runes: []rune{'l'}})
		lbl, _ = v.Inspector.CopyContent(v)
		if v.Inspector.diffIdx != -1 || !strings.Contains(lbl, "gamma.go") {
			t.Fatalf("%s: after l, diffIdx=%d label=%q, want -1/gamma.go", mode, v.Inspector.diffIdx, lbl)
		}
		frame := bufferString(drawAt(a, w, h))
		if !strings.Contains(frame, "gamma.go") || !strings.Contains(frame, "(pending)") {
			t.Fatalf("%s: rendered TabDiffs missing pending gamma.go:\n%s", mode, frame)
		}
	}

	// Wide-drawer layout (160 cols).
	a.Dispatch(ActionResize{W: 160, H: 24})
	key(a, "ctrl+b")
	v.Focus = CtxInspector
	_ = drawAt(a, 160, 24)
	verifyStepCycle("wide-drawer", 160, 24)

	// Narrow-modal layout (80 cols).
	a.Dispatch(ActionResize{W: 80, H: 24})
	key(a, "ctrl+b")
	if !v.Inspector.modal || v.Focus != CtxInspector {
		t.Fatalf("narrow-modal setup failed: modal=%v focus=%v", v.Inspector.modal, v.Focus)
	}
	_ = drawAt(a, 80, 24)
	verifyStepCycle("narrow-modal", 80, 24)
}
