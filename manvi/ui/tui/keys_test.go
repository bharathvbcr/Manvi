package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// TestAKeyBoundInAContextShadowsTheGlobalOne is the resolution rule, and the
// consequences are not academic. Ctrl+U deletes to the start of the line while
// the composer has focus and scrolls half a page in the transcript; Ctrl+K
// deletes to the end of the line and scrolls up. Getting the fallback wrong in
// either direction destroys a draft the operator was in the middle of typing.
func TestAKeyBoundInAContextShadowsTheGlobalOne(t *testing.T) {
	cases := []struct {
		key  string
		ctxs []Context
		want Cmd
	}{
		{"ctrl+u", []Context{CtxPrompt, CtxTextEdit}, CmdDeleteToStart},
		{"ctrl+u", []Context{CtxScrollback}, CmdHalfPageUp},
		{"ctrl+k", []Context{CtxPrompt, CtxTextEdit}, CmdDeleteToEnd},
		{"ctrl+k", []Context{CtxScrollback}, CmdScrollUp},
		{"enter", []Context{CtxPrompt, CtxTextEdit}, CmdSubmit},
		{"enter", []Context{CtxScrollback}, CmdToggleFold},
		{"enter", []Context{CtxApproval}, CmdAccept},
		{"enter", []Context{CtxDashboard}, CmdAccept},
		{"esc", []Context{CtxPrompt, CtxTextEdit}, CmdClearDraft},
		{"esc", []Context{CtxScrollback}, CmdDismiss},
		{"esc", []Context{CtxApproval}, CmdDismiss},
		{"up", []Context{CtxPrompt, CtxTextEdit}, CmdHistoryPrev},
		{"up", []Context{CtxScrollback}, CmdSelectPrev},
		{"up", []Context{CtxDashboard}, CmdPrevItem},
		// Unbound in the context, so the global table answers.
		{"ctrl+c", []Context{CtxPrompt, CtxTextEdit}, CmdCancel},
		{"ctrl+c", []Context{CtxScrollback}, CmdCancel},
		{"tab", []Context{CtxPrompt, CtxTextEdit}, CmdFocusToggle},
		{"ctrl+p", []Context{CtxScrollback}, CmdPalette},
		{"ctrl+f", []Context{CtxPrompt, CtxTextEdit}, CmdSearch},
		{"ctrl+f", []Context{CtxScrollback}, CmdSearch},
		{"ctrl+f", []Context{CtxInspector}, CmdSearch},
	}
	for _, tc := range cases {
		if got := resolve(tc.key, tc.ctxs...); got != tc.want {
			t.Errorf("resolve(%q, %v) = %v, want %v", tc.key, tc.ctxs, got, tc.want)
		}
	}
}

// TestCtrlCIsNeverQuit. In raw mode it is the only way to interrupt a turn, and
// a harness that exits on it loses the transcript of whatever the operator was
// trying to stop. It is asserted across every context because a single context
// binding it to something else would be enough to lose that.
func TestCtrlCIsNeverQuit(t *testing.T) {
	for _, ctx := range []Context{
		CtxGlobal, CtxPrompt, CtxTextEdit, CtxScrollback, CtxInspector, CtxApproval, CtxDashboard, CtxOverlay,
	} {
		if got := resolve("ctrl+c", ctx); got == CmdQuit {
			t.Errorf("ctrl+c quits in %v", ctx)
		}
	}
}

// TestQuitIsReachableFromWhereverTheOperatorIs pins Ctrl+Q as the sole global
// quit binding and confirms Ctrl+D is reserved for delete / scrollback paging.
func TestQuitIsReachableFromWhereverTheOperatorIs(t *testing.T) {
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxTextEdit, CtxScrollback, CtxInspector, CtxDashboard, CtxApproval, CtxOverlay} {
		if got := resolve("ctrl+q", ctx); got != CmdQuit {
			t.Errorf("ctrl+q in %v resolves to %v, not quit", ctx, got)
		}
	}
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxTextEdit, CtxDashboard} {
		if got := resolve("ctrl+d", ctx); got == CmdQuit {
			t.Errorf("ctrl+d quits in %v; ctrl+q is the sole global quit binding", ctx)
		}
	}
	if got := resolve("ctrl+d", CtxPrompt, CtxTextEdit); got != CmdDelete {
		t.Errorf("ctrl+d in editable prompt resolved to %v, want CmdDelete", got)
	}
	if got := resolve("ctrl+d", CtxScrollback); got != CmdHalfPageDown {
		t.Errorf("ctrl+d in scrollback resolved to %v, want CmdHalfPageDown", got)
	}
}

// TestEveryBindingResolvesToItself catches a table entry whose keys are listed
// under a context it is not reachable from — a binding that exists in the
// source and can never fire.
func TestEveryBindingResolvesToItself(t *testing.T) {
	for _, b := range bindings {
		for _, k := range b.Keys {
			if got := resolve(k, b.Ctx); got != b.Cmd {
				t.Errorf("%q in %v resolves to %v, not the %v it is declared for — "+
					"an earlier entry shadows it and this binding can never fire",
					k, b.Ctx, got, b.Cmd)
			}
		}
	}
}

// TestAnUnboundKeyIsNoCommand rather than falling through to something.
func TestAnUnboundKeyIsNoCommand(t *testing.T) {
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxTextEdit, CtxScrollback, CtxInspector, CtxDashboard, CtxApproval} {
		if got := resolve("ctrl+alt+meta+zzz", ctx); got != CmdNone {
			t.Errorf("an unbound key in %v resolved to %v", ctx, got)
		}
	}
}

// TestNoUnintendedGlobalShadowing enforces that no binding in CtxPrompt,
// CtxTextEdit, CtxOverlay, CtxApproval, or CtxDashboard shadows a CtxGlobal
// chord outside an explicit, documented allowlist.
func TestNoUnintendedGlobalShadowing(t *testing.T) {
	globalKeys := map[string]Cmd{}
	for _, b := range bindings {
		if b.Ctx != CtxGlobal {
			continue
		}
		for _, k := range b.Keys {
			globalKeys[k] = b.Cmd
		}
	}

	type shadowKey struct {
		ctx Context
		key string
	}
	allowlist := map[shadowKey]string{
		// Ctrl+O in CtxPrompt expands paste chips first and falls through to
		// toggleStackWork() when none exist.
		{CtxPrompt, "ctrl+o"}: "expands paste chips first, then toggles verbose work",
		// Modal overlays intentionally own list navigation and completion keys.
		{CtxOverlay, "ctrl+n"}: "next item in modal overlay",
		{CtxOverlay, "ctrl+p"}: "prev item in modal overlay",
		{CtxOverlay, "tab"}:    "complete highlighted overlay item",
		// An open overlay is closed by Ctrl+C rather than cancelling the turn
		// behind it (TestCtrlCDismissesOverlayWithoutClearingDraft in
		// session_lifecycle_test.go).
		{CtxOverlay, "ctrl+c"}: "dismisses the overlay instead of cancelling the running turn",
	}

	checked := map[Context]bool{
		CtxPrompt:    true,
		CtxTextEdit:  true,
		CtxOverlay:   true,
		CtxApproval:  true,
		CtxDashboard: true,
	}
	for _, b := range bindings {
		if !checked[b.Ctx] {
			continue
		}
		for _, k := range b.Keys {
			if gCmd, shadowed := globalKeys[k]; shadowed {
				if _, ok := allowlist[shadowKey{b.Ctx, k}]; !ok {
					t.Errorf("binding %q (%v) in %s shadows global binding %v; add a conflict-free chord or explicit allowlist entry",
						k, b.Cmd, ctxName(b.Ctx), gCmd)
				}
			}
		}
	}
}

// TestSharedTextEditLayerAndPaste verifies that CtxPrompt, editable overlays
// (SearchOverlay, RenameOverlay), and approval reason prompts share CtxTextEdit
// including Ctrl+V paste, while non-editable overlays ignore Ctrl+V and
// approvalInert() blocks editing and paste until admitted.
func TestSharedTextEditLayerAndPaste(t *testing.T) {
	// 1. Composer supports Ctrl+V paste and editing chords via CtxTextEdit.
	a, _ := newTestApp()
	effects := key(a, "ctrl+v")
	if len(effects) != 1 {
		t.Fatalf("ctrl+v in CtxPrompt produced %d effects, want 1", len(effects))
	}
	if _, ok := effects[0].(EffectPasteClipboard); !ok {
		t.Fatalf("ctrl+v in CtxPrompt produced %T, want EffectPasteClipboard", effects[0])
	}
	typeText(a, "hello world")
	key(a, "ctrl+w")
	if got := currentView(t, a).Prompt.Value(); got != "hello " {
		t.Fatalf("ctrl+w in CtxPrompt left %q, want %q", got, "hello ")
	}

	// 2. SearchOverlay and RenameOverlay share CtxTextEdit and Ctrl+V paste.
	for _, tc := range []struct {
		name string
		ov   *Overlay
	}{
		{"SearchOverlay", SearchOverlay("")},
		{"RenameOverlay", RenameOverlay("")},
	} {
		a.overlay = tc.ov
		if a.textTarget() == nil {
			t.Fatalf("%s has nil textTarget", tc.name)
		}
		effects = key(a, "ctrl+v")
		if len(effects) != 1 {
			t.Fatalf("ctrl+v in %s produced %d effects, want 1", tc.name, len(effects))
		}
		if _, ok := effects[0].(EffectPasteClipboard); !ok {
			t.Fatalf("ctrl+v in %s produced %T, want EffectPasteClipboard", tc.name, effects[0])
		}
		typeText(a, "foo bar")
		key(a, "ctrl+w")
		if got := overlayQuery(t, tc.ov).Value(); got != "foo " {
			t.Fatalf("ctrl+w in %s left %q, want %q", tc.name, got, "foo ")
		}
		a.overlay = nil
	}

	// 3. Non-editable overlay does not activate CtxTextEdit and ignores Ctrl+V.
	a.overlay = NewOverlay(OverlayHelp, "help", []Item{{Label: "ctrl+q", Detail: "quit"}}, false)
	if a.textTarget() != nil {
		t.Fatal("non-editable overlay unexpectedly exposed a textTarget")
	}
	if effects := key(a, "ctrl+v"); len(effects) != 0 {
		t.Fatalf("ctrl+v in non-editable overlay produced %#v, want none", effects)
	}
	a.overlay = nil

	// 4. Approval reason prompt: inert card blocks Ctrl+V and edits; admitted card allows both.
	raiseApproval(a, true)
	card := currentCard(t, a)
	// Before opening the reason prompt, textTarget() is nil so Ctrl+V is ignored.
	if a.textTarget() != nil {
		t.Fatal("approval card without active reason prompt should have nil textTarget")
	}
	if effects := key(a, "ctrl+v"); len(effects) != 0 {
		t.Fatalf("ctrl+v on approval option list produced %#v, want none", effects)
	}
	// Move to the reason prompt stage via normal navigation.
	key(a, "down")
	key(a, "enter")
	if a.textTarget() == nil {
		t.Fatal("approval card in reason stage should expose textTarget")
	}
	effects = key(a, "ctrl+v")
	if len(effects) != 1 {
		t.Fatalf("ctrl+v in admitted approval reason prompt produced %d effects, want 1", len(effects))
	}
	if _, ok := effects[0].(EffectPasteClipboard); !ok {
		t.Fatalf("ctrl+v in admitted approval reason prompt produced %T, want EffectPasteClipboard", effects[0])
	}
	typeText(a, "safe reason")
	key(a, "ctrl+w")
	if got := reasonEditor(t, card).Value(); got != "safe " {
		t.Fatalf("ctrl+w in approval reason prompt left %q, want %q", got, "safe ")
	}
	// If the card leaves screen (becomes inert), Ctrl+V and edits are blocked by approvalInert().
	card.leave()
	if effects := key(a, "ctrl+v"); len(effects) != 0 {
		t.Fatalf("inert approval reason prompt allowed ctrl+v: %#v", effects)
	}
	key(a, "backspace")
	if got := reasonEditor(t, card).Value(); got != "safe " {
		t.Fatalf("inert approval reason prompt allowed backspace: %q", got)
	}
	a.Dispatch(ActionPaste{Text: "blocked"})
	if got := reasonEditor(t, card).Value(); got != "safe " {
		t.Fatalf("inert approval reason prompt allowed ActionPaste: %q", got)
	}
}

// TestMultilineToggleSubmitAndDynamicHints verifies Alt+M and /multiline toggle
// multiline mode, update shortcut bar hints dynamically, make Enter insert a
// newline, and allow submitting via Alt+Enter, Shift+Enter, and Ctrl+J.
func TestMultilineToggleSubmitAndDynamicHints(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()

	// Single-line hints should not advertise multiline-only submit chords.
	singleHints := hintsFor(CtxPrompt, false)
	for _, h := range singleHints {
		if h.Cmd == CmdForceSubmit {
			t.Fatalf("single-line hintsFor unexpectedly included CmdForceSubmit: %+v", h)
		}
	}

	// Toggle multiline on via Alt+M.
	key(a, "alt+m")
	if !v.Prompt.Multiline {
		t.Fatal("alt+m did not enable multiline mode")
	}

	// Multiline hints dynamically advertise enter newline and alt+enter / ctrl+j send.
	b := render.NewBuffer(140, 1)
	st := v.Status
	st.Posture = "strict"
	st.Multiline = v.Prompt.Multiline
	DrawFooter(b, b.Bounds(), Dark(), st, CtxPrompt, 0, nil, false)
	footer := strings.Join(strings.Fields(bufferString(b)), " ")
	if !strings.Contains(footer, "enter newline") || !strings.Contains(footer, "alt+enter / ctrl+j send") {
		t.Fatalf("multiline footer hints = %q, want enter newline and alt+enter / ctrl+j send", footer)
	}

	// Verify Enter inserts newline and each submit chord submits the multiline draft.
	for _, submitKey := range []string{"alt+enter", "shift+enter", "ctrl+j"} {
		typeText(a, "line one")
		if effects := key(a, "enter"); len(effects) != 0 {
			t.Fatalf("enter in multiline mode submitted instead of inserting newline: %#v", effects)
		}
		typeText(a, "line two")
		effects := key(a, submitKey)
		if len(effects) != 1 {
			t.Fatalf("%s in multiline mode produced %d effects, want 1", submitKey, len(effects))
		}
		sub, ok := effects[0].(EffectSubmit)
		if !ok || sub.Text != "line one\nline two" {
			t.Fatalf("%s submitted %#v, want EffectSubmit{Text: %q}", submitKey, effects[0], "line one\nline two")
		}
	}

	// Toggle multiline off via /multiline slash command (works via Enter even in multiline mode).
	typeText(a, "/multiline")
	key(a, "enter")
	if v.Prompt.Multiline {
		t.Fatal("/multiline did not disable multiline mode")
	}
}

// TestGlobalShortcutsWorkFromPromptRegardlessOfDraftState verifies that global
// quit (Ctrl+Q), theme (Ctrl+Y), and suspend (Ctrl+Z) resolve cleanly from
// CtxPrompt even when the composer has a draft, kill ring, and undo history,
// while Alt+Y and Ctrl+_ / Alt+U still perform yank and undo.
func TestGlobalShortcutsWorkFromPromptRegardlessOfDraftState(t *testing.T) {
	a, _ := newTestApp()
	typeText(a, "hello world")
	key(a, "ctrl+w") // populates kill ring and undo stack

	// Ctrl+Y opens theme overlay directly from CtxPrompt (not shadowed by yank).
	key(a, "ctrl+y")
	if a.overlay == nil || a.overlay.Kind != OverlayTheme {
		t.Fatalf("ctrl+y from CtxPrompt did not open theme overlay: %+v", a.overlay)
	}
	key(a, "esc")

	// Alt+Y yanks the killed word back.
	key(a, "alt+y")
	if got := currentView(t, a).Prompt.Value(); got != "hello world" {
		t.Fatalf("alt+y yank produced %q, want %q", got, "hello world")
	}

	// Ctrl+Z suspends directly from CtxPrompt (not shadowed by undo).
	effects := key(a, "ctrl+z")
	if len(effects) != 1 {
		t.Fatalf("ctrl+z from CtxPrompt produced %d effects, want 1", len(effects))
	}
	if _, ok := effects[0].(EffectSuspend); !ok {
		t.Fatalf("ctrl+z from CtxPrompt produced %T, want EffectSuspend", effects[0])
	}

	// Ctrl+_ and Alt+U undo in CtxPrompt.
	key(a, "ctrl+_")
	if got := currentView(t, a).Prompt.Value(); got != "hello " {
		t.Fatalf("ctrl+_ undo produced %q, want %q", got, "hello ")
	}
	typeText(a, "again")
	key(a, "alt+u")
	if got := currentView(t, a).Prompt.Value(); got == "hello again" {
		t.Fatalf("alt+u did not undo last edit: %q", got)
	}

	// Ctrl+Q arms quit cleanly from CtxPrompt with active draft.
	key(a, "ctrl+q")
	if notice, _ := a.Notice(); !strings.Contains(notice, "quit") {
		t.Fatalf("ctrl+q from CtxPrompt notice = %q, want quit confirmation", notice)
	}
	effects = key(a, "ctrl+q")
	if !a.Quitting() || len(effects) != 1 {
		t.Fatalf("second ctrl+q did not quit: quitting=%v effects=%#v", a.Quitting(), effects)
	}
}

// TestGlobalCtrlFSearchFromAnySessionPane verifies Ctrl+F opens SearchOverlay
// from CtxPrompt, CtxScrollback, and CtxInspector, and jumps to matches in
// CtxScrollback on confirm.
func TestGlobalCtrlFSearchFromAnySessionPane(t *testing.T) {
	a, _ := newTestApp()
	currentView(t, a).Apply(ui.Event{Kind: ui.KindText, Text: "needle in transcript"})
	currentView(t, a).Inspector.Open = true

	for _, focus := range []Context{CtxPrompt, CtxScrollback, CtxInspector} {
		currentView(t, a).Focus = focus
		a.overlay = nil
		key(a, "ctrl+f")
		if a.overlay == nil || a.overlay.Kind != OverlaySearch {
			t.Fatalf("ctrl+f in %s did not open SearchOverlay: %+v", ctxName(focus), a.overlay)
		}
		key(a, "ctrl+u") // clear any pre-filled previous query via shared CtxTextEdit
		typeText(a, "needle")
		key(a, "enter")
		if a.overlay != nil {
			t.Fatalf("enter did not close SearchOverlay from %s", ctxName(focus))
		}
		if currentView(t, a).Focus != CtxScrollback {
			t.Fatalf("confirming search from %s left focus = %s, want transcript", ctxName(focus), ctxName(a.Current().Focus))
		}
		if currentView(t, a).Scroll.MatchCount() == 0 {
			t.Fatalf("search from %s found 0 matches for needle", ctxName(focus))
		}
	}

	// Dashboard mode: Ctrl+F is a safe no-op.
	a.mode = ModeDashboard
	a.overlay = nil
	key(a, "ctrl+f")
	if a.overlay != nil {
		t.Fatalf("ctrl+f in dashboard unexpectedly opened overlay: %+v", a.overlay)
	}
}

// TestHelpOverlayHasTextEditingSection verifies HelpOverlay includes the shared
// text editing section.
func TestHelpOverlayHasTextEditingSection(t *testing.T) {
	ov := HelpOverlay()
	foundHeader := false
	foundPaste := false
	for _, it := range ov.items {
		if it.Header && strings.Contains(it.Label, "text editing") {
			foundHeader = true
		}
		if strings.Contains(it.Label, "ctrl+v") && it.Detail == "paste" {
			foundPaste = true
		}
	}
	if !foundHeader {
		t.Fatal("HelpOverlay missing shared text editing section header")
	}
	if !foundPaste {
		t.Fatal("HelpOverlay missing ctrl+v paste binding")
	}
}

func TestHelpOverlayIncludesScrollKeysAndSlashCommands(t *testing.T) {
	a, _ := newTestApp()
	key(a, "f1")
	if a.overlay == nil || a.overlay.Kind != OverlayHelp {
		t.Fatalf("f1 did not open HelpOverlay: %+v", a.overlay)
	}
	ov := a.overlay

	labels := map[string]bool{}
	var sawSlashHeader bool
	for _, it := range ov.items {
		if it.Header && strings.Contains(it.Label, "Slash Commands") {
			sawSlashHeader = true
		}
		labels[it.Label] = true
	}
	if !sawSlashHeader {
		t.Fatal("HelpOverlay missing Slash Commands section header")
	}

	// All CtxScrollback and CtxInspector scroll keys must have non-empty labels and appear in HelpOverlay.
	for _, b := range allBindings() {
		if b.Ctx != CtxScrollback && b.Ctx != CtxInspector {
			continue
		}
		if b.Label == "" {
			t.Errorf("binding %v (%v) in %s has empty Label", b.Keys, b.Cmd, ctxName(b.Ctx))
		}
		wantKey := strings.Join(b.Keys, " / ")
		if !labels[wantKey] {
			t.Errorf("HelpOverlay missing %s binding %q (%s)", ctxName(b.Ctx), wantKey, b.Label)
		}
	}

	// Slash commands from menuCommands() must appear in HelpOverlay.
	for _, spec := range a.menuCommands() {
		wantLbl := "/" + spec.Name
		if spec.Args != "" {
			wantLbl += " " + spec.Args
		}
		if !labels[wantLbl] {
			t.Errorf("HelpOverlay missing slash command %q", wantLbl)
		}
	}
}

func TestDashboardCtrlXDoesNotShadowGlobalHelp(t *testing.T) {
	if got := resolve("ctrl+x", CtxDashboard); got != CmdCloseSession {
		t.Fatalf("ctrl+x in CtxDashboard = %v, want CmdCloseSession", got)
	}
	if got := resolve("ctrl+x", CtxGlobal); got == CmdHelp {
		t.Fatal("ctrl+x must not be bound to CmdHelp in CtxGlobal")
	}
	if got := resolve("f1", CtxGlobal); got != CmdHelp {
		t.Fatalf("f1 in CtxGlobal = %v, want CmdHelp", got)
	}
	if got := resolve("f1", CtxDashboard); got != CmdHelp {
		t.Fatalf("f1 in CtxDashboard = %v, want CmdHelp", got)
	}
}

func TestHelpOverlayAlignsColumns(t *testing.T) {
	ov := HelpOverlay()
	if ov.Align <= 0 || ov.Align > 28 {
		t.Fatalf("HelpOverlay.Align = %d, want in (0, 28]", ov.Align)
	}

	for _, tc := range []struct {
		name string
		w, h int
	}{
		{name: "100x30", w: 100, h: 30},
		{name: "60x20", w: 60, h: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			key(a, "f1")
			if a.overlay == nil || a.overlay.Kind != OverlayHelp {
				t.Fatalf("f1 did not open HelpOverlay")
			}
			b := drawAt(a, tc.w, tc.h)
			listRect := a.overlay.list.Rect()
			if listRect.Empty() {
				t.Fatalf("HelpOverlay listRect empty at %dx%d", tc.w, tc.h)
			}
			top := a.overlay.list.Top()
			maxPadLabel := min(a.overlay.Align, listRect.W/2)
			wantCol := -1
			checked := 0
			for i := 0; i < listRect.H && top+i < len(a.overlay.filtered); i++ {
				it := a.overlay.filtered[top+i]
				if it.Header || it.Detail == "" || render.StringWidth(it.Label) > maxPadLabel {
					continue
				}
				rowText := rectString(b, render.Rect{X: listRect.X, Y: listRect.Y + i, W: listRect.W, H: 1})
				// Match the start of the description (or its first word when truncated on narrow boxes).
				probe := it.Detail
				if len(probe) > 8 {
					probe = probe[:8]
				}
				idx := strings.Index(rowText, probe)
				if idx < 0 {
					t.Fatalf("row %d (%q / %q) missing description probe %q in %q", i, it.Label, it.Detail, probe, rowText)
				}
				col := render.StringWidth(rowText[:idx])
				if wantCol < 0 {
					wantCol = col
				} else if col != wantCol {
					t.Errorf("row %d (%q) description starts at col %d, want %d (row=%q)", i, it.Label, col, wantCol, rowText)
				}
				checked++
			}
			if checked < 2 {
				t.Fatalf("checked only %d aligned rows at %dx%d, want >= 2", checked, tc.w, tc.h)
			}
		})
	}
}
