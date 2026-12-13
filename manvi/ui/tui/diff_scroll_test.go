package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestDiffSideBySideSeparatorDisplayWidthAndSyncPanning(t *testing.T) {
	th := unicodeDark()
	longBefore := "    oldLongExpression := computeSomethingVeryWideBefore(alpha, beta, gamma, delta, TAIL_BEFORE)"
	longAfter := "    newLongExpression := computeSomethingVeryWideAfter(alpha, beta, gamma, delta, TAIL_AFTER)"
	ed := fileEdit{
		Path:      "wide.go",
		Tool:      "patch_file",
		Added:     1,
		Removed:   1,
		StartLine: 42,
		Before:    "ctxA\n" + longBefore + "\nctxB\n",
		After:     "ctxA\n" + longAfter + "\nctxB\n",
	}

	const width = 110
	// Verify colW uses display width of " │ " (3 cols) rather than byte len (5 bytes):
	// (110 - 3) / 2 = 53, so the separator starts at column 53.
	lines0 := renderEditDiff(ed, th, width, 0, 0)
	if len(lines0) != 5 {
		t.Fatalf("expected 5 side-by-side rows (file header + BEFORE/AFTER + 3 rows), got %d", len(lines0))
	}
	headerCols := strings.Index(lines0[1].Text(), " │ ")
	if headerCols != 53 {
		t.Fatalf("BEFORE/AFTER separator starts at col %d, want 53 (using display width 3, not byte len 5)", headerCols)
	}
	for i, l := range lines0 {
		if w := l.Width(); w > width {
			t.Fatalf("row %d overflows width %d: got %d (%q)", i, width, w, l.Text())
		}
	}

	// Pan both columns together and verify both tails appear while line number 43 stays pinned on both sides.
	foundBoth := false
	for scrollX := 8; scrollX <= 96; scrollX += 8 {
		panned := renderEditDiff(ed, th, width, 0, scrollX)
		if len(panned) != 5 {
			t.Fatalf("scrollX %d: expected 5 rows, got %d", scrollX, len(panned))
		}
		for i, l := range panned {
			if w := l.Width(); w > width {
				t.Fatalf("scrollX %d row %d overflows width %d: got %d", scrollX, i, width, w)
			}
		}
		diffRow := panned[3].Text()
		parts := strings.Split(diffRow, " │ ")
		if len(parts) != 2 {
			t.Fatalf("scrollX %d: expected left │ right split, got %q", scrollX, diffRow)
		}
		if !strings.Contains(parts[0], "43") || !strings.Contains(parts[1], "43") {
			t.Fatalf("scrollX %d: line number 43 not pinned on both sides: %q", scrollX, diffRow)
		}
		if strings.Contains(parts[0], "TAIL_BEFORE") && strings.Contains(parts[1], "TAIL_AFTER") {
			foundBoth = true
			break
		}
	}
	if !foundBoth {
		t.Fatalf("synchronized panning never revealed both TAIL_BEFORE and TAIL_AFTER")
	}
}

func TestInspectorHorizontalDiffPanningCacheAndReset(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	longLine := "    result := " + strings.Repeat("segment_", 12) + "END_TOKEN"

	// Two file edits so we can test stepping between files.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"first.go","target_content":"a := 1\n","replacement_content":"a := 2\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "patch_file",
		Text: "patched first.go",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(fmt.Sprintf(`{"path":"second.go","target_content":"old := 1\n","replacement_content":%q}`, longLine+"\n")),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "patch_file",
		Text: "patched second.go",
	}})

	v.Inspector.Toggle()
	v.Inspector.SetTab(TabDiffs)
	v.Focus = CtxInspector

	drawInspector := func() string {
		p := render.NewPainter(140, 34, render.TrueColor)
		a.Draw(p.Buffer())
		return rectString(p.Buffer(), v.Inspector.rect)
	}

	frame0 := drawInspector()
	if strings.Contains(frame0, "END_TOKEN") {
		t.Fatalf("expected END_TOKEN to be off-screen at scrollX=0:\n%s", frame0)
	}

	// Copy content before panning for invariance check.
	_, copiedBefore := v.Inspector.CopyContent(v)

	// Pan right with 'L' and 'shift+right' until END_TOKEN is visible.
	keys := []string{"L", "shift+right", "L", "shift+right", "L", "shift+right", "L", "shift+right", "L", "shift+right", "L"}
	found := false
	for _, k := range keys {
		a.Dispatch(ActionKey{Binding: k})
		if frame := drawInspector(); strings.Contains(frame, "END_TOKEN") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("panning right in Inspector TabDiffs never revealed END_TOKEN (diffScrollX=%d)", v.Inspector.DiffScrollX())
	}
	if v.Inspector.DiffScrollX() <= 0 {
		t.Fatalf("expected positive diffScrollX, got %d", v.Inspector.DiffScrollX())
	}

	// Clipboard export must be unaffected by horizontal scroll state.
	_, copiedAfter := v.Inspector.CopyContent(v)
	if copiedAfter != copiedBefore {
		t.Fatalf("CopyContent changed after horizontal pan:\nbefore:\n%s\nafter:\n%s", copiedBefore, copiedAfter)
	}

	// Pan left with 'H' and 'shift+left' decrements diffScrollX.
	prevX := v.Inspector.DiffScrollX()
	a.Dispatch(ActionKey{Binding: "H"})
	if v.Inspector.DiffScrollX() != prevX-diffPanStep {
		t.Fatalf("after H: diffScrollX = %d, want %d", v.Inspector.DiffScrollX(), prevX-diffPanStep)
	}
	a.Dispatch(ActionKey{Binding: "shift+left"})
	if v.Inspector.DiffScrollX() != prevX-2*diffPanStep {
		t.Fatalf("after shift+left: diffScrollX = %d, want %d", v.Inspector.DiffScrollX(), prevX-2*diffPanStep)
	}

	// Stepping to previous file with 'h' still works and resets diffScrollX to 0.
	a.Dispatch(ActionKey{Binding: "h"})
	if v.Inspector.diffIdx != 0 {
		t.Fatalf("after 'h', diffIdx = %d, want 0", v.Inspector.diffIdx)
	}
	if v.Inspector.DiffScrollX() != 0 {
		t.Fatalf("after stepping files, diffScrollX = %d, want 0", v.Inspector.DiffScrollX())
	}

	// Switching tabs resets diffScrollX to 0.
	a.Dispatch(ActionKey{Binding: "l"})
	a.Dispatch(ActionKey{Binding: "L"})
	if v.Inspector.DiffScrollX() == 0 {
		t.Fatalf("expected non-zero diffScrollX before tab switch")
	}
	v.Inspector.NextTab(1)
	if v.Inspector.DiffScrollX() != 0 {
		t.Fatalf("after NextTab, diffScrollX = %d, want 0", v.Inspector.DiffScrollX())
	}
}

func TestScrollbackHorizontalDiffPanningAndReset(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	longLine := "    value := " + strings.Repeat("chunk_", 16) + "SCROLLBACK_TAIL"

	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindTurnStart,
		Text: "edit file",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(fmt.Sprintf(`{"path":"sb.go","target_content":"x := 1\n","replacement_content":%q}`, longLine+"\n")),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "patch_file",
		Text: "patched sb.go",
	}})

	// Unfold the tool result entry so its diff renders in the transcript.
	entries := v.Scroll.Entries()
	res := entries[len(entries)-1]
	res.Folded = false
	v.Scroll.changed(0)
	v.Focus = CtxScrollback
	v.Scroll.SelectDelta(-1, a.Theme)

	renderRows := func() string {
		rows := v.Scroll.rows(a.Theme, 70)
		var b strings.Builder
		for _, r := range rows {
			b.WriteString(r.line.Text())
			b.WriteByte('\n')
		}
		return b.String()
	}

	if strings.Contains(renderRows(), "SCROLLBACK_TAIL") {
		t.Fatalf("expected SCROLLBACK_TAIL to be off-screen at diffScrollX=0")
	}
	selectedBefore := v.Scroll.SelectedText()

	found := false
	for i := 0; i < 16; i++ {
		if i%2 == 0 {
			a.Dispatch(ActionKey{Binding: "L"})
		} else {
			a.Dispatch(ActionKey{Binding: "shift+right"})
		}
		if strings.Contains(renderRows(), "SCROLLBACK_TAIL") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("panning right in CtxScrollback never revealed SCROLLBACK_TAIL (diffScrollX=%d)", v.Scroll.DiffScrollX())
	}

	// SelectedText and search must be unaffected by diffScrollX.
	if got := v.Scroll.SelectedText(); got != selectedBefore {
		t.Fatalf("SelectedText changed after diffScrollX pan: got %q, want %q", got, selectedBefore)
	}
	if !v.Scroll.SetSearch("patched sb.go", a.Theme) {
		t.Fatalf("SetSearch failed while diffScrollX > 0")
	}

	// Moving selection to another entry resets diffScrollX to 0.
	a.Dispatch(ActionKey{Binding: "L"})
	if v.Scroll.DiffScrollX() == 0 {
		t.Fatalf("expected diffScrollX > 0 before changing selection")
	}
	v.Scroll.SelectDelta(-1, a.Theme)
	if v.Scroll.DiffScrollX() != 0 {
		t.Fatalf("changing selection did not reset Scrollback diffScrollX: got %d", v.Scroll.DiffScrollX())
	}
}

func TestDiffRenderMaxLinesCapInEntryAndInspector(t *testing.T) {
	// Construct a large write_file edit exceeding renderedMaxLines (2000).
	var sb strings.Builder
	for i := 0; i < renderedMaxLines+500; i++ {
		fmt.Fprintf(&sb, "line_%05d := %d\n", i, i)
	}
	bigContent := sb.String()

	a, _ := newTestApp()
	v := a.Current()
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "write_file",
		Arguments: []byte(fmt.Sprintf(`{"path":"huge.go","content":%q}`, bigContent)),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "write_file",
		Text: "wrote huge.go",
	}})

	// 1. Entry.build must enforce renderedMaxLines and emit omitted-rows marker.
	entries := v.Scroll.Entries()
	res := entries[len(entries)-1]
	res.Folded = false
	entryLines := res.Lines(a.Theme, 80)
	if len(entryLines) > renderedMaxLines+10 {
		t.Fatalf("Entry.Lines rendered %d rows for huge write_file; cap is %d", len(entryLines), renderedMaxLines)
	}
	entryText := lineText(entryLines)
	if !strings.Contains(entryText, "+500 more diff lines") {
		t.Fatalf("Entry.Lines missing omitted-row indicator for huge write_file")
	}

	// 2. Inspector.cachedDiffLines must also enforce renderedMaxLines and emit omitted-rows marker.
	eds := inspectorEditsOf(entries)
	if len(eds) != 1 {
		t.Fatalf("expected 1 inspector edit, got %d", len(eds))
	}
	insLines := v.Inspector.cachedDiffLines(eds[0], a.Theme, 60)
	if len(insLines) > renderedMaxLines+10 {
		t.Fatalf("Inspector.cachedDiffLines rendered %d rows; cap is %d", len(insLines), renderedMaxLines)
	}
	insText := lineText(insLines)
	if !strings.Contains(insText, "+500 more diff lines") {
		t.Fatalf("Inspector.cachedDiffLines missing omitted-row indicator")
	}
}
