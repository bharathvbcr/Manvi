package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestOverlayShowsPositionAndScrollIndicatorWithoutNotes(t *testing.T) {
	th := Dark()
	th.Unicode = true

	makeItems := func(n int) []Item {
		items := make([]Item, n)
		for i := range items {
			items[i] = Item{Label: fmt.Sprintf("item-%02d", i+1), Detail: "desc", Value: fmt.Sprintf("v%d", i+1)}
		}
		return items
	}

	makeViews := func(n int) []*AgentView {
		views := make([]*AgentView, n)
		for i := range views {
			views[i] = NewAgentView(fmt.Sprintf("S%d", i+1), fmt.Sprintf("session %d", i+1))
		}
		return views
	}

	makeHistory := func(n int) []string {
		h := make([]string, n)
		for i := range h {
			h[i] = fmt.Sprintf("prompt command %d", i+1)
		}
		return h
	}

	cases := []struct {
		name string
		ov   *Overlay
	}{
		{name: "HelpOverlay", ov: HelpOverlay()},
		{name: "OverlayPalette", ov: NewOverlay(OverlayPalette, "commands", makeItems(20), true)},
		{name: "OverlaySessions", ov: SessionsOverlay(makeViews(20), 0)},
		{name: "OverlayHistory", ov: HistoryOverlay(makeHistory(20))},
		{name: "OverlayComplete", ov: NewOverlay(OverlayComplete, "complete", makeItems(20), false)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ov.notes {
				t.Fatalf("%s unexpectedly has notes=true", tc.name)
			}
			// Draw inside a short box so the list overflows.
			rect := render.Rect{X: 0, Y: 0, W: 50, H: 10}
			buf := render.NewBuffer(50, 10)
			tc.ov.Draw(buf, rect, th)

			pos := tc.ov.position()
			bottomRow := rectString(buf, render.Rect{X: rect.X, Y: rect.Bottom() - 1, W: rect.W, H: 1})
			if !strings.Contains(bottomRow, pos) {
				t.Errorf("%s bottom border %q missing position counter %q", tc.name, bottomRow, pos)
			}

			// Check for 1-column scrollbar thumb on the right inner edge (x = rect.Right() - 2).
			foundThumb := false
			for y := rect.Y + 1; y < rect.Bottom()-1; y++ {
				if buf.Cell(rect.Right()-2, y).R == '┃' {
					foundThumb = true
					break
				}
			}
			if !foundThumb {
				t.Errorf("%s overflowing list missing right-edge scrollbar thumb:\n%s", tc.name, rectString(buf, rect))
			}
		})
	}

	// Active filter on a non-overflowing result still shows filtered position counter ("1/1 of 20").
	ov := NewOverlay(OverlayPalette, "commands", makeItems(20), true)
	ov.SetFilter("item-05")
	buf := render.NewBuffer(50, 14)
	ov.Draw(buf, render.Rect{X: 0, Y: 0, W: 50, H: 14}, th)
	bottomRow := rectString(buf, render.Rect{X: 0, Y: 13, W: 50, H: 1})
	if !strings.Contains(bottomRow, "1/1 of 20") {
		t.Errorf("filtered overlay bottom border %q missing filtered position counter '1/1 of 20'", bottomRow)
	}
}

type paletteNoteHost struct {
	stubHost
	files []string
}

func (h *paletteNoteHost) Commands() []CommandSpec {
	return []CommandSpec{
		{
			Name:    "providers",
			Summary: "list model providers and status",
			Detail:  "Show model backends and whether each one is usable.",
		},
		{
			Name:     "use",
			Args:     "[cloud|local]",
			Summary:  "switch cloud or local model server",
			Detail:   "Run on the cloud or on a local model server, for this and every new manvi.",
			Aliases:  []string{"global"},
			Mutating: true,
		},
		{
			Name:    "lease",
			Args:    "[list|acquire|release]",
			Summary: "manage active leases",
			Detail:  "List, acquire, or release active leases in the store.",
			Aliases: []string{"leases"},
		},
	}
}

func (h *paletteNoteHost) Files(query string) []string {
	return h.files
}

func TestOverlayPaletteNoteStripAndShortTerminalFallback(t *testing.T) {
	host := &paletteNoteHost{}
	a := NewApp(Dark(), host)
	a.Dispatch(ActionResize{W: 100, H: 30})
	a.AddSession("S1", "session one")

	key(a, "ctrl+p")
	if a.overlay == nil || a.overlay.Kind != OverlayPalette {
		t.Fatalf("ctrl+p did not open OverlayPalette: %+v", a.overlay)
	}
	if !a.overlay.notes {
		t.Fatal("OverlayPalette from openPalette should enable notes")
	}

	// Tall terminal (100x30): highlighting /use renders Detail and alias in the note strip.
	typeText(a, "global")
	item, ok := a.overlay.Selected()
	if !ok || item.Value != "use" {
		t.Fatalf("palette search 'global' selected (%+v, %v), want 'use'", item, ok)
	}
	tall := bufferText(drawAt(a, 100, 30))
	if !strings.Contains(tall, "alias: /global") || !strings.Contains(tall, "local model server") {
		t.Errorf("100x30 palette note strip missing alias or detail:\n%s", tall)
	}

	// Searching 'leases' selects /lease; searching 'backends' selects /providers.
	a.overlay.SetFilter("leases")
	if item, ok := a.overlay.Selected(); !ok || item.Value != "lease" {
		t.Fatalf("palette search 'leases' selected (%+v, %v), want 'lease'", item, ok)
	}
	a.overlay.SetFilter("backends")
	if item, ok := a.overlay.Selected(); !ok || item.Value != "providers" {
		t.Fatalf("palette search 'backends' selected (%+v, %v), want 'providers'", item, ok)
	}

	// Highlighting /stack shows paste-expansion nuance in the note strip.
	a.overlay.SetFilter("stack")
	stackView := bufferText(drawAt(a, 100, 30))
	if !strings.Contains(stackView, "expands a paste first") {
		t.Errorf("100x30 palette note strip for /stack missing paste guidance:\n%s", stackView)
	}

	// Short terminal: note strip hides automatically and rows remain navigable.
	a.overlay.SetFilter("")
	shortBuf := render.NewBuffer(80, 9)
	a.overlay.Draw(shortBuf, render.Rect{X: 0, Y: 0, W: 80, H: 9}, Dark())
	shortText := rectString(shortBuf, render.Rect{X: 0, Y: 0, W: 80, H: 9})
	if strings.Contains(shortText, "Show model backends") {
		t.Errorf("short terminal should hide note strip, got:\n%s", shortText)
	}
	before, _ := a.overlay.Selected()
	key(a, "down")
	after, _ := a.overlay.Selected()
	if after.Value == before.Value {
		t.Errorf("down key did not move selection on short terminal (stuck on %q)", before.Value)
	}

	// Close palette and verify /global and /leases resolve and execute via knownCommand.
	key(a, "esc")
	for _, alias := range []string{"global", "leases"} {
		a.Current().Prompt.Clear()
		typeText(a, "/"+alias)
		effects := key(a, "enter")
		if len(effects) != 1 {
			t.Fatalf("/%s+Enter produced %#v, want single EffectCommand", alias, effects)
		}
		cmd, ok := effects[0].(EffectCommand)
		if !ok || cmd.Name != alias {
			t.Fatalf("/%s+Enter produced %#v, want EffectCommand{Name: %q}", alias, effects[0], alias)
		}
	}
}

func TestEmptyFilterDeduplicatesNoMatchWhenNoteStripDrawn(t *testing.T) {
	a, _ := newTestApp()
	a.openPalette()
	typeText(a, "zzzznotfound")
	tall := bufferText(drawAt(a, 100, 30))
	if !strings.Contains(tall, "nothing matches") {
		t.Errorf("empty-filter palette with note strip missing 'nothing matches':\n%s", tall)
	}
	if strings.Contains(tall, "no match") {
		t.Errorf("empty-filter palette with note strip painted duplicate 'no match':\n%s", tall)
	}

	// Short terminal (no note strip drawn) falls back to 'no match' without 'nothing matches'.
	shortBuf := render.NewBuffer(60, 7)
	a.overlay.Draw(shortBuf, render.Rect{X: 0, Y: 0, W: 60, H: 7}, Dark())
	shortText := rectString(shortBuf, render.Rect{X: 0, Y: 0, W: 60, H: 7})
	if !strings.Contains(shortText, "no match") {
		t.Errorf("short-terminal empty-filter palette missing 'no match':\n%s", shortText)
	}
	if strings.Contains(shortText, "nothing matches") {
		t.Errorf("short-terminal empty-filter palette unexpectedly painted 'nothing matches':\n%s", shortText)
	}
}

func TestOverlayCompleteStaysNoteFreeAndFileDetailEmpty(t *testing.T) {
	host := &paletteNoteHost{files: []string{"manvi/ui/tui/overlay.go", "manvi/ui/tui/commands.go"}}
	a := NewApp(Dark(), host)
	a.Dispatch(ActionResize{W: 100, H: 30})
	a.AddSession("S1", "session one")

	typeText(a, "/")
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatalf("typing '/' did not open OverlayComplete: %+v", a.overlay)
	}
	if a.overlay.notes {
		t.Fatal("OverlayComplete for '/' must remain note-free")
	}

	a.Current().Prompt.Clear()
	typeText(a, "@over")
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatalf("typing '@over' did not open OverlayComplete: %+v", a.overlay)
	}
	if a.overlay.notes {
		t.Fatal("OverlayComplete for '@' must remain note-free")
	}
	for _, it := range a.overlay.items {
		if it.Detail != "" {
			t.Errorf("file completion item %q has non-empty Detail %q, want empty", it.Label, it.Detail)
		}
	}
}

func TestCopyBudgetConstraints(t *testing.T) {
	const maxCols = 36

	for _, spec := range uiCommands {
		if w := render.StringWidth(spec.Summary); w > maxCols {
			t.Errorf("uiCommands /%s Summary %q is %d display columns, max %d", spec.Name, spec.Summary, w, maxCols)
		}
	}

	seenTips := map[string]bool{}
	for _, tip := range rotatingTips {
		if w := render.StringWidth(tip); w > maxCols {
			t.Errorf("rotatingTips entry %q is %d display columns, max %d", tip, w, maxCols)
		}
		lower := strings.ToLower(tip)
		if seenTips[lower] {
			t.Errorf("duplicate rotatingTips entry %q", tip)
		}
		seenTips[lower] = true
		if strings.Contains(lower, "tab") || strings.Contains(lower, "ctrl+p") {
			t.Errorf("rotatingTips entry %q repeats pinned footer shortcut (Tab or Ctrl+P)", tip)
		}
	}

	// Non-goal guard: ThemeOverlay and SessionsOverlay stay note-free.
	if ov := ThemeOverlay("dark"); ov.notes {
		t.Error("ThemeOverlay unexpectedly enabled notes")
	}
}
