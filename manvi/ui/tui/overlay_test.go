package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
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
		currentView(t, a).Prompt.Clear()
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

	currentView(t, a).Prompt.Clear()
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

func TestOverlayFieldAndFilterSpacing(t *testing.T) {
	a, _ := newTestApp()
	for _, o := range []*Overlay{RenameOverlay("abcdef"), SearchOverlay("abcdef")} {
		a.overlay = o
		b := drawAt(a, 60, 14)
		if strings.Contains(rectString(b, a.overlayRect), "no match") || a.overlayRect.H != 3 {
			t.Errorf("redundant rows:\n%s", rectString(b, a.overlayRect))
		}
		field := overlayQuery(t, o).view.Rect()
		a.Dispatch(ActionClick{X: field.X + 2, Y: field.Y, Button: 1})
		typeText(a, "X")
		if overlayQuery(t, o).Value() != "abXcdef" {
			t.Errorf("query ignored pointer: %q", overlayQuery(t, o).Value())
		}
	}
	key(a, "esc")
	key(a, "ctrl+p")
	drawAt(a, 98, 30)
	before := overlayQuery(t, a.overlay).view.Rect()
	typeText(a, "suggestions")
	drawAt(a, 98, 30)
	if after := overlayQuery(t, a.overlay).view.Rect(); after.Y != before.Y {
		t.Errorf("query jumped %d to %d", before.Y, after.Y)
	}
}

func TestCompactPreviewAndWheel(t *testing.T) {
	a, _ := newTestApp()
	long := "echo " + strings.Repeat("sample ", 32) + "finished"
	a.overlay = NewOverlay(OverlaySuggestions, "Commands", []Item{commandItem(long), commandItem("pwd")}, true)
	b := drawAt(a, 60, 12)
	if !strings.Contains(rectString(b, a.overlayRect), "finished") && strings.Count(rectString(b, a.overlayRect), "sample") < 10 {
		t.Error("blank space instead of preview")
	}
	a.Dispatch(ActionScroll{X: a.overlayRect.X + 3, Y: a.overlayRect.Bottom() - 2, Delta: 10})
	b = drawAt(a, 60, 12)
	if a.overlay.Sel() != 0 || !strings.Contains(rectString(b, a.overlayRect), "finished") {
		t.Errorf("wheel did not scroll preview:\n%s", rectString(b, a.overlayRect))
	}
}

func TestShortCommandIsShownOnce(t *testing.T) {
	a, _ := newTestApp()
	a.overlay = NewOverlay(OverlaySuggestions, "commands", []Item{commandItem("git status")}, true)
	b := drawAt(a, 84, 24)
	if got := rectString(b, a.overlayRect); strings.Count(got, "git status") != 1 || a.overlayRect.H > 5 {
		t.Fatalf("redundant preview:\n%s", got)
	}
}

func TestPreviewKeysStayOnCommand(t *testing.T) {
	a, _ := newTestApp()
	a.overlay = NewOverlay(OverlaySuggestions, "commands", []Item{commandItem("first\n2\n3\n4\nlast"), commandItem("pwd")}, true)
	drawAt(a, 65, 20)
	key(a, "shift+down")
	b := drawAt(a, 65, 20)
	if a.overlay.Sel() != 0 || !strings.Contains(rectString(b, a.overlayRect), "last") {
		t.Fatal("hidden tail unreachable")
	}
	key(a, "down")
	drawAt(a, 65, 20)
	key(a, "up")
	drawAt(a, 65, 20)
	if a.overlay.preview.Top() != 0 {
		t.Fatal("scroll position carried to a new selection")
	}
}

func TestModalHidesInactiveShortcuts(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.suggestedCount = 2
	v.Status.Posture = "strict"
	a.overlay = SearchOverlay("")
	b := drawAt(a, 86, 20)
	last := bufRowText(b, b.H-1)
	if !strings.Contains(last, "strict") || strings.Contains(last, "alt+r") || strings.Contains(last, "ctrl+p") {
		t.Fatalf("inactive shortcuts: %q", last)
	}
	key(a, "esc")
	b = drawAt(a, 86, 20)
	if !strings.Contains(bufRowText(b, b.H-1), "alt+r") {
		t.Fatal("hints not restored")
	}
}

func TestCopyOverlayCollapsesNoteStripForNonSSHItems(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	sshCmd := "ssh -i ~/.ssh/id_ed25519 user@example.com 'tail -f /var/log/manvi/worker-alpha.log'"
	v.Scroll.Append(ui.Event{
		Kind: ui.KindText,
		Text: sshCmd + "\n\n```go\nfmt.Println(\"hello\")\n```",
	})

	ov := CopyOverlay(v)
	if ov == nil {
		t.Fatal("CopyOverlay returned nil")
	}
	if !ov.notes {
		t.Fatal("CopyOverlay with SSH command should enable notes")
	}
	a.overlay = ov

	// First item is "Last reply" (non-SSH, empty Note): note strip must collapse completely.
	it, ok := ov.Selected()
	if !ok || it.Note != "" {
		t.Fatalf("initial CopyOverlay selection = (%+v, %v), want non-SSH item with empty Note", it, ok)
	}
	b := drawAt(a, 100, 24)
	if got := ov.noteHeight(a.overlayRect.W); got != 0 {
		t.Errorf("non-SSH noteHeight = %d, want 0", got)
	}
	if !ov.preview.Rect().Empty() {
		t.Errorf("non-SSH item unexpectedly drew preview strip: %+v", ov.preview.Rect())
	}
	innerText := rectString(b, a.overlayRect.Pad(1, 1, 1, 1))
	hbar := strings.Repeat(a.Theme.Glyphs().HBar, 4)
	if strings.Contains(innerText, hbar) {
		t.Errorf("non-SSH CopyOverlay unexpectedly rendered a note divider:\n%s", rectString(b, a.overlayRect))
	}

	// Highlighting the SSH item reveals the wrapped command preview.
	sshIdx := -1
	for i, row := range ov.filtered {
		if row.Label == "SSH" {
			sshIdx = i
			break
		}
	}
	if sshIdx < 0 {
		t.Fatalf("CopyOverlay missing SSH item: %+v", ov.filtered)
	}
	for ov.Sel() != sshIdx {
		key(a, "down")
	}
	b = drawAt(a, 100, 24)
	if got := ov.noteHeight(a.overlayRect.W); got == 0 {
		t.Errorf("SSH noteHeight = 0, want > 0")
	}
	if ov.preview.Rect().Empty() {
		t.Errorf("SSH item did not draw preview strip:\n%s", rectString(b, a.overlayRect))
	}
	if got := rectString(b, ov.preview.Rect()); !strings.Contains(got, "worker-alpha.log") {
		t.Errorf("SSH preview strip missing command text:\n%s", got)
	}
}

func TestOverlayPaletteAndSettingsDynamicNoteSizing(t *testing.T) {
	// OverlayPalette on 100x24: 1-line notes use 1 note body row + 1 divider + 1 search + 2 frame = 5 chrome rows,
	// leaving 13 list rows (up from 9).
	host := &paletteNoteHost{}
	a := NewApp(Dark(), host)
	a.Dispatch(ActionResize{W: 100, H: 24})
	_ = a.AddSession("S1", "session one")

	key(a, "ctrl+p")
	if a.overlay == nil || a.overlay.Kind != OverlayPalette {
		t.Fatalf("ctrl+p did not open OverlayPalette")
	}
	// Move to a command with a 1-line note (e.g. /sessions).
	for i, it := range a.overlay.filtered {
		if it.Value == "sessions" {
			a.overlay.sel = i
			break
		}
	}
	drawAt(a, 100, 24)
	if got := a.overlay.noteHeight(a.overlayRect.W); got != 1 {
		t.Errorf("/sessions noteHeight = %d, want 1", got)
	}
	if got := a.overlay.list.Rect().H; got < 12 {
		t.Errorf("OverlayPalette 100x24 list height = %d, want >= 12 (3+ more than 9)", got)
	}
	q := a.overlay.Query()
	if q == nil {
		t.Fatal("OverlayPalette missing query input")
	}
	if a.overlay.list.Rect().Y != q.view.Rect().Y+1 {
		t.Errorf("blank spacer row still present: query.Y=%d list.Y=%d", q.view.Rect().Y, a.overlay.list.Rect().Y)
	}

	// Highlighting /lease (short detail + alias) expands note strip to 2 rows (12 list rows).
	for i, it := range a.overlay.filtered {
		if it.Value == "lease" {
			a.overlay.sel = i
			break
		}
	}
	drawAt(a, 100, 24)
	if got := a.overlay.noteHeight(a.overlayRect.W); got != 2 {
		t.Errorf("/lease noteHeight = %d, want 2", got)
	}
	if got := a.overlay.list.Rect().H; got < 12 {
		t.Errorf("OverlayPalette /lease 100x24 list height = %d, want >= 12", got)
	}

	// Highlighting /use (wrapped detail + alias) expands note strip to 3 rows (11 list rows).
	for i, it := range a.overlay.filtered {
		if it.Value == "use" {
			a.overlay.sel = i
			break
		}
	}
	drawAt(a, 100, 24)
	if got := a.overlay.noteHeight(a.overlayRect.W); got != 3 {
		t.Errorf("/use noteHeight = %d, want 3", got)
	}
	if got := a.overlay.list.Rect().H; got != 11 {
		t.Errorf("OverlayPalette /use 100x24 list height = %d, want 11", got)
	}

	// SettingsOverlay on 100x24 with 20 ordinary untruncated settings: >= 12 list rows (up from 9).
	specs := make([]SettingSpec, 0, 22)
	for i := range 20 {
		specs = append(specs, SettingSpec{
			Key:     fmt.Sprintf("ns.opt_%02d", i),
			Value:   "true",
			Origin:  "default",
			Mutable: "human",
			Summary: fmt.Sprintf("option %d summary", i),
		})
	}
	longURL := "http://127.0.0.1:11434/v1/" + strings.Repeat("segment/", 20) + "endpoint"
	specs = append(specs, SettingSpec{
		Key:     "ns.long_url",
		Value:   longURL,
		Origin:  "config",
		Mutable: "human",
		Summary: "long endpoint URL setting with a wrapped description that exceeds four rows when combined with the full value and choices",
		Choices: []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	})
	sh := &stubHost{settings: specs}
	sa := NewApp(Dark(), sh)
	sa.Dispatch(ActionResize{W: 100, H: 24})
	_ = sa.AddSession("S1", "session one")
	sa.openSettings()

	drawAt(sa, 100, 24)
	if got := sa.overlay.list.Rect().H; got < 12 {
		t.Errorf("SettingsOverlay 100x24 list height = %d, want >= 12 (3+ more than 9)", got)
	}
	sq := sa.overlay.Query()
	if sq == nil {
		t.Fatal("SettingsOverlay missing query input")
	}
	if sa.overlay.list.Rect().Y != sq.view.Rect().Y+1 {
		t.Errorf("SettingsOverlay blank spacer row present: query.Y=%d list.Y=%d", sq.view.Rect().Y, sa.overlay.list.Rect().Y)
	}

	// Selecting the long URL setting expands the note strip and keeps Shift+Down preview scrolling active.
	for i, it := range sa.overlay.filtered {
		if it.Value == "ns.long_url" {
			sa.overlay.sel = i
			break
		}
	}
	drawAt(sa, 100, 24)
	if got := sa.overlay.noteHeight(sa.overlayRect.W); got != noteRows {
		t.Errorf("long URL noteHeight = %d, want %d", got, noteRows)
	}
	if sa.overlay.preview.Count() <= noteRows {
		t.Fatalf("expected long URL note to wrap past %d rows, got %d", noteRows, sa.overlay.preview.Count())
	}
	key(sa, "shift+down")
	drawAt(sa, 100, 24)
	if sa.overlay.preview.Top() == 0 {
		t.Error("Shift+Down did not scroll wrapped settings note preview")
	}
}
