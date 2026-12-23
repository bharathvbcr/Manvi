package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestSelectionSoftWrappedCommand(t *testing.T) {
	// 120+ char command with spaces wrapped across 2+ rows in an 80-col viewport.
	cmd := "go test ./ui/tui -run TestSelectionSoftWrappedCommand -count=1 -v -race -timeout=120s --extra-flag=alpha-beta-gamma-delta"
	if len(cmd) < 120 {
		t.Fatalf("command length = %d, want >= 120", len(cmd))
	}

	// Also test a hard-broken 120-char unbroken URL/token with no spaces.
	url := "https://example.invalid/" + strings.Repeat("segment12345", 9)
	if len(url) < 120 {
		t.Fatalf("url length = %d, want >= 120", len(url))
	}

	for _, tc := range []struct {
		name string
		text string
	}{
		{name: "space_wrapped_command", text: cmd},
		{name: "hard_broken_url", text: url},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := NewScrollback()
			sb.Append(ui.Event{Kind: ui.KindText, Text: tc.text})

			th := PickTheme(render.TrueColor, true)
			b := render.NewBuffer(80, 20)
			sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 20}, th, true)

			rows := sb.rows(th, 80)
			if len(rows) < 2 {
				t.Fatalf("expected wrapped rows >= 2, got %d", len(rows))
			}
			if !rows[1].softWrapped {
				t.Fatalf("expected row 1 to be marked softWrapped, meta=%+v", rows[1])
			}

			sb.BeginDrag(0, sb.view.Y+sb.pad)
			sb.UpdateDrag(79, sb.view.Y+sb.pad+len(rows)-1)
			got := sb.EndDrag()
			if strings.Contains(got, "\n") {
				t.Fatalf("soft-wrapped extraction injected newline: %q", got)
			}
			if got != tc.text {
				t.Fatalf("extracted:\n got: %q\nwant: %q", got, tc.text)
			}
		})
	}
}

func TestSelectionCodeBlockPreservesIndentationAndStripsRule(t *testing.T) {
	code := "```python\ndef greet(name):\n    if name:\n        return f'hello {name}'\n    return 'hello'\n```"
	goCode := "```go\nfunc add(a, b int) int {\n    if a == 0 {\n        return b\n    }\n    return a + b\n}\n```"

	for _, unicode := range []bool{true, false} {
		mode := "unicode"
		if !unicode {
			mode = "ascii"
		}
		for _, tc := range []struct {
			name string
			md   string
			want string
		}{
			{
				name: "python_" + mode,
				md:   code,
				want: "def greet(name):\n    if name:\n        return f'hello {name}'\n    return 'hello'",
			},
			{
				name: "go_" + mode,
				md:   goCode,
				want: "func add(a, b int) int {\n    if a == 0 {\n        return b\n    }\n    return a + b\n}",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sb := NewScrollback()
				sb.Append(ui.Event{Kind: ui.KindText, Text: tc.md})

				th := PickTheme(render.TrueColor, unicode)
				b := render.NewBuffer(80, 20)
				sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 20}, th, true)

				rows := sb.rows(th, 80)
				// Find first and last code lines (skip header row if present).
				firstCode, lastCode := -1, -1
				for i, r := range rows {
					plain := r.line.Text()
					if strings.Contains(plain, "def greet") || strings.Contains(plain, "func add") {
						firstCode = i
					}
					if strings.Contains(plain, "return 'hello'") || strings.TrimSpace(strings.TrimLeft(plain, "│| ")) == "}" {
						lastCode = i
					}
				}
				if firstCode < 0 || lastCode < firstCode {
					t.Fatalf("could not locate code block rows in %d rows", len(rows))
				}

				sb.BeginDrag(0, sb.view.Y+sb.pad+firstCode)
				sb.UpdateDrag(79, sb.view.Y+sb.pad+lastCode)
				got := sb.EndDrag()
				if got != tc.want {
					t.Fatalf("code extraction mismatch:\n got: %q\nwant: %q", got, tc.want)
				}
				if strings.Contains(got, "│") || strings.Contains(got, "|") {
					t.Fatalf("code extraction retained rule bar: %q", got)
				}
			})
		}
	}
}

func TestSelectionNestedBlockquoteStripsChrome(t *testing.T) {
	md := "> outer line\n> > inner nested line\n> > > third level"
	for _, unicode := range []bool{true, false} {
		mode := "unicode"
		if !unicode {
			mode = "ascii"
		}
		t.Run(mode, func(t *testing.T) {
			sb := NewScrollback()
			sb.Append(ui.Event{Kind: ui.KindText, Text: md})

			th := PickTheme(render.TrueColor, unicode)
			b := render.NewBuffer(80, 20)
			sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 20}, th, true)

			rows := sb.rows(th, 80)
			if len(rows) < 3 {
				t.Fatalf("expected >= 3 blockquote rows, got %d", len(rows))
			}

			sb.BeginDrag(0, sb.view.Y+sb.pad)
			sb.UpdateDrag(79, sb.view.Y+sb.pad+len(rows)-1)
			got := sb.EndDrag()
			want := "outer line\ninner nested line\nthird level"
			if got != want {
				t.Fatalf("blockquote extraction mismatch:\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestSelectionInlineDiffStripsChromeAndJoinsWrap(t *testing.T) {
	longAdded := "return computeVeryLongExpression(firstParameter, secondParameter, thirdParameter, fourthParameter)"
	ed := fileEdit{
		Path:   "pkg/calc.go",
		Tool:   "edit_file",
		Before: "return 0",
		After:  longAdded,
	}

	for _, unicode := range []bool{true, false} {
		mode := "unicode"
		if !unicode {
			mode = "ascii"
		}
		t.Run(mode, func(t *testing.T) {
			th := PickTheme(render.TrueColor, unicode)
			lines, meta := renderEditDiffWithMeta(ed, th, 60, 0)
			if len(lines) != len(meta) {
				t.Fatalf("lines (%d) != meta (%d)", len(lines), len(meta))
			}
			refs := make([]rowRef, len(lines))
			for i := range lines {
				refs[i] = rowRef{
					line:          lines[i],
					softWrapped:   meta[i].softWrapped,
					softWrapSpace: meta[i].softWrapSpace,
					chromeCols:    meta[i].chromeCols,
				}
			}

			// Locate the removed and added rows (skip header row 0).
			var sel TextSelection
			sel.Begin(1, 0)
			sel.Update(len(refs)-1, 59)
			got := sel.Extract(refs)
			want := "return 0\n" + longAdded
			if got != want {
				t.Fatalf("diff extraction mismatch:\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestSelectionWideUnicodeRunes(t *testing.T) {
	text := "hello 日本語テスト 🚀✨ world"
	sb := NewScrollback()
	sb.Append(ui.Event{Kind: ui.KindText, Text: text})

	th := PickTheme(render.TrueColor, true)
	b := render.NewBuffer(80, 10)
	sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 10}, th, true)

	// Row has 3-col gutter + "hello " (6 cols) = col 9 is start of "日本語テスト".
	// "日本語テスト" is 6 CJK runes * 2 cols = 12 cols (cols 9..20).
	y := sb.view.Y + sb.pad
	sb.BeginDrag(sb.view.X+gutter+6, y)
	sb.UpdateDrag(sb.view.X+gutter+6+render.StringWidth("日本語テスト")-1, y)
	got := sb.EndDrag()
	if got != "日本語テスト" {
		t.Fatalf("wide rune slice got %q, want %q", got, "日本語テスト")
	}
}

func TestSelectionSynchronizedAcrossScrollbackTrim(t *testing.T) {
	t.Run("shifted_selection_survives_trim", func(t *testing.T) {
		sb := NewScrollback()
		sb.MaxEntries = 30
		for i := 0; i < 30; i++ {
			sb.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-" + itoa(i)})
		}
		th := PickTheme(render.TrueColor, true)
		b := render.NewBuffer(80, 20)
		sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 20}, th, true)

		// Select the last visible row ("entry-29").
		lastY := sb.view.Bottom() - 1
		sb.BeginDrag(sb.view.X, lastY)
		sb.UpdateDrag(sb.view.Right()-1, lastY)
		before := sb.DragSelectedText()
		want := "entry-29"
		if before != want {
			t.Fatalf("before trim got %q, want %q", before, want)
		}

		// Append 5 more entries to force trim() to drop the oldest 5 entries.
		for i := 0; i < 5; i++ {
			sb.Append(ui.Event{Kind: ui.KindNotice, Text: "after-" + itoa(i)})
		}

		// Immediately after trim (before Draw), DragSelectedText must still match.
		afterImmediate := sb.DragSelectedText()
		if afterImmediate != want {
			t.Fatalf("after trim (pre-Draw) got %q, want %q", afterImmediate, want)
		}

		// After Draw rebuilds layout rows, EndDrag must still return the exact same text.
		sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 20}, th, true)
		afterDraw := sb.EndDrag()
		if afterDraw != want {
			t.Fatalf("after trim (post-Draw) got %q, want %q", afterDraw, want)
		}
	})

	t.Run("evicted_selection_clears_on_trim", func(t *testing.T) {
		sb := NewScrollback()
		sb.MaxEntries = 30
		for i := 0; i < 30; i++ {
			sb.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-" + itoa(i)})
		}
		sb.ScrollToTop()
		th := PickTheme(render.TrueColor, true)
		b := render.NewBuffer(80, 20)
		sb.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 20}, th, true)

		// Select the very first row ("entry-0").
		sb.BeginDrag(sb.view.X, sb.view.Y)
		sb.UpdateDrag(sb.view.Right()-1, sb.view.Y)
		if got := sb.DragSelectedText(); got != "entry-0" {
			t.Fatalf("before eviction got %q, want %q", got, "entry-0")
		}

		// Append 10 entries so entry-0 is evicted by trim().
		for i := 0; i < 10; i++ {
			sb.Append(ui.Event{Kind: ui.KindNotice, Text: "evict-" + itoa(i)})
		}
		if sb.sel.Active || sb.sel.Dragging {
			t.Fatalf("expected evicted selection to be cleared, got %+v", sb.sel)
		}
		if got := sb.EndDrag(); got != "" {
			t.Fatalf("expected empty EndDrag after eviction, got %q", got)
		}
	})
}

func TestSelectionInspectorDockedAndModal(t *testing.T) {
	setup := func(t *testing.T, w, h int, modal bool) (*App, *AgentView) {
		t.Helper()
		a, _ := newTestApp()
		v := a.Current()
		v.Apply(ui.Event{
			Kind: ui.KindReasoning,
			Text: "Analyzing the protocol handler implementation carefully across modules.",
		})
		v.Inspector.SetTab(TabThink)
		v.Inspector.Open = true
		v.Inspector.modal = modal
		drawAt(a, w, h)
		return a, v
	}

	for _, tc := range []struct {
		name  string
		w, h  int
		modal bool
	}{
		{name: "docked", w: 140, h: 30, modal: false},
		{name: "modal", w: 90, h: 28, modal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, v := setup(t, tc.w, tc.h, tc.modal)
			ins := v.Inspector
			if ins.bodyRect.Empty() {
				t.Fatalf("inspector bodyRect is empty")
			}

			y := ins.bodyRect.Y
			a.Dispatch(ActionClick{X: ins.bodyRect.X, Y: y, Button: 1})
			a.Dispatch(ActionMotion{X: ins.bodyRect.Right() - 1, Y: y + 1, Button: 1})
			if !ins.Dragging() {
				t.Fatalf("expected inspector drag to be active")
			}

			// Verify highlight paints onto the frame while dragging.
			b := render.NewBuffer(tc.w, tc.h)
			a.Draw(b)
			cell := b.Cell(ins.bodyRect.X, y)
			if cell.Style.Bg == a.Theme.Bg {
				t.Fatalf("expected highlighted cell background in inspector body, still default Bg")
			}

			effs := a.Dispatch(ActionRelease{X: ins.bodyRect.Right() - 1, Y: y + 1, Button: 1})
			if len(effs) != 1 {
				t.Fatalf("release effects = %#v, want 1 EffectCopy", effs)
			}
			cp, ok := effs[0].(EffectCopy)
			if !ok {
				t.Fatalf("effect = %T, want EffectCopy", effs[0])
			}
			if !strings.Contains(cp.Text, "Analyzing the protocol handler") {
				t.Fatalf("copied inspector text = %q", cp.Text)
			}
		})
	}
}

func TestInspectorCopyButtonEmitsEffectCopy(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the test app has no current session")
	}
	v.Apply(ui.Event{Kind: ui.KindReasoning, Text: "thought payload for copy button"})
	v.Apply(ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "edit_file",
		CallID:    "c1",
		Path:      "foo.go",
		Arguments: []byte(`{"path":"foo.go","old_string":"oldVal","new_string":"newVal"}`),
	})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "edit_file", CallID: "c1"})
	v.Inspector.Open = true

	for _, tab := range []InspectorTab{TabThink, TabDiffs, TabSteps, TabInfo} {
		v.Inspector.SetTab(tab)
		drawAt(a, 140, 30)

		if v.Inspector.copyBtn.Empty() {
			t.Fatalf("tab %v: copyBtn rect is empty", tab)
		}
		_, want := v.Inspector.CopyContent(v)
		if want == "" {
			continue
		}
		effs := a.Dispatch(ActionClick{
			X:      v.Inspector.copyBtn.X,
			Y:      v.Inspector.copyBtn.Y,
			Button: 1,
		})
		if len(effs) != 1 {
			t.Fatalf("tab %v: click copyBtn produced %#v, want 1 EffectCopy", tab, effs)
		}
		cp, ok := effs[0].(EffectCopy)
		if !ok || cp.Text != want {
			t.Fatalf("tab %v: EffectCopy = %q, want %q", tab, cp.Text, want)
		}
	}
}

func TestSelectionApprovalCardBodyNeverConfirmsOrDenies(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	a, _ := newTestApp()
	a.now = func() time.Time { return now }

	reply := make(chan ui.Decision, 1)
	longCmd := "curl -fsSL https://example.invalid/install.sh --retry 5 --max-time 30 --output /tmp/install-script-payload.sh"
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   commandRequest(longCmd),
		Reply:     reply,
	})
	drawAt(a, 100, 30)

	card := a.Current().Approval()
	if card == nil {
		t.Fatal("expected active approval card")
	}
	if card.bodyRect.Empty() {
		t.Fatal("expected non-empty approval card bodyRect")
	}

	// 1. Drag inside the approval body while still inside the quiet period.
	a.Dispatch(ActionClick{X: card.bodyRect.X, Y: card.bodyRect.Y, Button: 1})
	a.Dispatch(ActionMotion{X: card.bodyRect.Right() - 1, Y: card.bodyRect.Y + 1, Button: 1})
	if !card.Dragging() {
		t.Fatal("expected approval card body drag to be active")
	}
	effs := a.Dispatch(ActionRelease{X: card.bodyRect.Right() - 1, Y: card.bodyRect.Y + 1, Button: 1})
	if len(effs) != 1 {
		t.Fatalf("release effects = %#v, want 1 EffectCopy", effs)
	}
	cp, ok := effs[0].(EffectCopy)
	if !ok || !strings.Contains(cp.Text, "curl -fsSL") {
		t.Fatalf("copied approval text = %q", cp.Text)
	}
	if a.Current().Approval() == nil {
		t.Fatal("dragging approval card body dismissed/answered the card")
	}
	select {
	case d := <-reply:
		t.Fatalf("dragging approval card body sent decision: %+v", d)
	default:
	}

	// 2. Advance past quiet period so card is armed; dragging body must still NEVER confirm/deny.
	now = now.Add(2 * time.Second)
	drawAt(a, 100, 30)
	a.Dispatch(ActionClick{X: card.bodyRect.X, Y: card.bodyRect.Y, Button: 1})
	a.Dispatch(ActionMotion{X: card.bodyRect.Right() - 1, Y: card.bodyRect.Y + 1, Button: 1})
	effs = a.Dispatch(ActionRelease{X: card.bodyRect.Right() - 1, Y: card.bodyRect.Y + 1, Button: 1})
	if len(effs) != 1 {
		t.Fatalf("armed release effects = %#v, want 1 EffectCopy", effs)
	}
	if a.Current().Approval() == nil {
		t.Fatal("armed body drag dismissed the approval card")
	}
	select {
	case d := <-reply:
		t.Fatalf("armed body drag sent decision: %+v", d)
	default:
	}
}

func TestMultiClickWordLineAndGutterFold(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	a, _ := newTestApp()
	a.now = func() time.Time { return now }

	line := "inspect manvi/ui/tui/selection.go for details about soft-wrapped logical lines spanning across viewport width"
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindText, Text: line},
	})
	drawAt(a, 70, 20)

	sb := a.Current().Scroll
	rows := sb.rows(a.Theme, sb.viewW)
	if len(rows) < 2 {
		t.Fatalf("expected wrapped line >= 2 rows, got %d", len(rows))
	}
	firstY := sb.view.Y + sb.pad
	// Click inside "manvi/ui/tui/selection.go" (after "inspect " = 8 cols past gutter).
	wordX := sb.view.X + gutter + len("inspect ") + 3

	// Double-click selects the word/path and does NOT fold the entry.
	a.Dispatch(ActionClick{X: wordX, Y: firstY, Button: 1})
	a.Dispatch(ActionRelease{X: wordX, Y: firstY, Button: 1})
	now = now.Add(100 * time.Millisecond)
	a.Dispatch(ActionClick{X: wordX, Y: firstY, Button: 1})
	effs := a.Dispatch(ActionRelease{X: wordX, Y: firstY, Button: 1})
	if len(effs) != 1 {
		t.Fatalf("double-click effects = %#v, want 1 EffectCopy", effs)
	}
	cp, ok := effs[0].(EffectCopy)
	if !ok || cp.Text != "manvi/ui/tui/selection.go" {
		t.Fatalf("double-click copied %q, want %q", cp.Text, "manvi/ui/tui/selection.go")
	}
	if sel := sb.Selected(); sel != nil && sel.Folded {
		t.Fatal("double-click in body folded the entry; only gutter double-click should fold")
	}

	// Triple-click selects the entire wrapped logical line without injecting '\n'.
	now = now.Add(100 * time.Millisecond)
	a.Dispatch(ActionClick{X: wordX, Y: firstY, Button: 1})
	effs = a.Dispatch(ActionRelease{X: wordX, Y: firstY, Button: 1})
	if len(effs) != 1 {
		t.Fatalf("triple-click effects = %#v, want 1 EffectCopy", effs)
	}
	cp, ok = effs[0].(EffectCopy)
	if !ok || cp.Text != line {
		t.Fatalf("triple-click copied:\n got: %q\nwant: %q", cp.Text, line)
	}

	// Double-click in the gutter toggles fold on a foldable entry.
	addEntries(a, 1)
	drawAt(a, 70, 20)
	foldY := sb.view.Bottom() - 1
	now = now.Add(2 * time.Second)
	gutterX := sb.view.X
	a.Dispatch(ActionClick{X: gutterX, Y: foldY, Button: 1})
	a.Dispatch(ActionRelease{X: gutterX, Y: foldY, Button: 1})
	now = now.Add(100 * time.Millisecond)
	a.Dispatch(ActionClick{X: gutterX, Y: foldY, Button: 1})
	a.Dispatch(ActionRelease{X: gutterX, Y: foldY, Button: 1})
	if sel := sb.Selected(); sel == nil || !sel.Folded {
		t.Fatal("double-click in gutter did not fold the entry")
	}
}

func TestEdgeAutoscrollDuringDrag(t *testing.T) {
	a, _ := newTestApp()
	for i := 0; i < 60; i++ {
		a.Dispatch(ActionEvent{
			SessionID: "S1",
			Event:     ui.Event{Kind: ui.KindNotice, Text: "line-" + itoa(i)},
		})
	}
	drawAt(a, 80, 20)

	sb := a.Current().Scroll
	startOff := sb.scroll
	if startOff <= 0 {
		t.Fatalf("expected scrollable transcript scrolled to bottom, offset=%d", startOff)
	}

	// Begin drag at bottom row, then move pointer above the top edge of scrollback.
	a.Dispatch(ActionClick{X: sb.view.X + gutter, Y: sb.view.Bottom() - 1, Button: 1})
	a.Dispatch(ActionMotion{X: sb.view.X + gutter + 5, Y: sb.view.Y - 1, Button: 1})

	if !sb.EdgeDragging() {
		t.Fatal("expected EdgeDragging() to be true when pointer is above viewport")
	}

	// Dispatch ticks; each tick should scroll upward and mark TickMoved().
	for i := 0; i < 5; i++ {
		a.Dispatch(ActionTick{})
		if !a.TickMoved() {
			t.Fatalf("tick %d: expected TickMoved() == true during edge autoscroll", i)
		}
	}
	if sb.scroll >= startOff {
		t.Fatalf("expected offset to decrease during upward edge autoscroll: start=%d now=%d", startOff, sb.scroll)
	}

	effs := a.Dispatch(ActionRelease{X: sb.view.X + gutter + 5, Y: sb.view.Y - 1, Button: 1})
	if len(effs) != 1 {
		t.Fatalf("release effects = %#v, want 1 EffectCopy", effs)
	}
	cp, ok := effs[0].(EffectCopy)
	if !ok {
		t.Fatalf("effect = %T, want EffectCopy", effs[0])
	}
	if strings.Count(cp.Text, "\n") < 10 {
		t.Fatalf("expected autoscrolled selection to span many lines, got %q", cp.Text)
	}
}
