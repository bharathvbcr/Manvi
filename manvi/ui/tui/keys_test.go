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
		// An open overlay takes ctrl+c to close itself rather than cancel the
		// turn behind it; everywhere else ctrl+c cancels the turn.
		want := CmdCancel
		if ctx == CtxOverlay {
			want = CmdDismiss
		}
		if got := resolve("ctrl+c", ctx); got != want {
			t.Errorf("ctrl+c in %v resolves to %v, want %v", ctx, got, want)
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
// CtxTextEdit, CtxOverlay, or CtxApproval shadows a CtxGlobal chord outside
// an explicit, documented allowlist.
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
		// An open overlay takes ctrl+c to close itself, so it never cancels
		// the turn behind it.
		{CtxOverlay, "ctrl+c"}: "close the modal overlay",
	}

	checked := map[Context]bool{
		CtxPrompt:   true,
		CtxTextEdit: true,
		CtxOverlay:  true,
		CtxApproval: true,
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
	if got := a.Current().Prompt.Value(); got != "hello " {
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
		if got := tc.ov.Query().Value(); got != "foo " {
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
	card := a.Current().Approval()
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
	if got := card.Prompt().Value(); got != "safe " {
		t.Fatalf("ctrl+w in approval reason prompt left %q, want %q", got, "safe ")
	}
	// If the card leaves screen (becomes inert), Ctrl+V and edits are blocked by approvalInert().
	card.leave()
	if effects := key(a, "ctrl+v"); len(effects) != 0 {
		t.Fatalf("inert approval reason prompt allowed ctrl+v: %#v", effects)
	}
	key(a, "backspace")
	if got := card.Prompt().Value(); got != "safe " {
		t.Fatalf("inert approval reason prompt allowed backspace: %q", got)
	}
	a.Dispatch(ActionPaste{Text: "blocked"})
	if got := card.Prompt().Value(); got != "safe " {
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
	if got := a.Current().Prompt.Value(); got != "hello world" {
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
	if got := a.Current().Prompt.Value(); got != "hello " {
		t.Fatalf("ctrl+_ undo produced %q, want %q", got, "hello ")
	}
	typeText(a, "again")
	key(a, "alt+u")
	if got := a.Current().Prompt.Value(); got == "hello again" {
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
	a.Current().Apply(ui.Event{Kind: ui.KindText, Text: "needle in transcript"})
	a.Current().Inspector.Open = true

	for _, focus := range []Context{CtxPrompt, CtxScrollback, CtxInspector} {
		a.Current().Focus = focus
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
		if a.Current().Focus != CtxScrollback {
			t.Fatalf("confirming search from %s left focus = %s, want transcript", ctxName(focus), ctxName(a.Current().Focus))
		}
		if a.Current().Scroll.MatchCount() == 0 {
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

// TestEditingKeysBoundInOverlayAndApprovalWithoutGlobalFallback verifies that
// yank (alt+y), undo (ctrl+_ / alt+u), paste (ctrl+v) and, in overlays,
// shift+enter / alt+enter resolve to editing commands whenever an overlay or
// approval card exposes a text target (CtxTextEdit is in the chain), while the
// global theme (ctrl+y) and suspend (ctrl+z) chords stay reachable.
func TestEditingKeysBoundInOverlayAndApprovalWithoutGlobalFallback(t *testing.T) {
	cases := []struct {
		key  string
		ctxs []Context
		want Cmd
	}{
		{"alt+y", []Context{CtxOverlay, CtxTextEdit}, CmdYank},
		{"ctrl+_", []Context{CtxOverlay, CtxTextEdit}, CmdUndo},
		{"alt+u", []Context{CtxOverlay, CtxTextEdit}, CmdUndo},
		{"ctrl+v", []Context{CtxOverlay, CtxTextEdit}, CmdPasteClipboard},
		{"shift+enter", []Context{CtxOverlay}, CmdNewline},
		{"alt+enter", []Context{CtxOverlay}, CmdNewline},
		{"alt+y", []Context{CtxApproval, CtxTextEdit}, CmdYank},
		{"ctrl+_", []Context{CtxApproval, CtxTextEdit}, CmdUndo},
		{"alt+u", []Context{CtxApproval, CtxTextEdit}, CmdUndo},
		{"ctrl+v", []Context{CtxApproval, CtxTextEdit}, CmdPasteClipboard},
		// Without a text target the editing layer is absent.
		{"ctrl+v", []Context{CtxApproval}, CmdNone},
		{"alt+y", []Context{CtxOverlay}, CmdNone},
		// Global theme and suspend stay intact.
		{"ctrl+y", []Context{CtxOverlay, CtxTextEdit}, CmdTheme},
		{"ctrl+z", []Context{CtxOverlay, CtxTextEdit}, CmdSuspend},
		{"ctrl+y", []Context{CtxScrollback}, CmdTheme},
		{"ctrl+z", []Context{CtxScrollback}, CmdSuspend},
		{"ctrl+y", []Context{CtxInspector}, CmdTheme},
		{"ctrl+z", []Context{CtxInspector}, CmdSuspend},
		{"ctrl+y", []Context{CtxDashboard}, CmdTheme},
		{"ctrl+z", []Context{CtxDashboard}, CmdSuspend},
		{"ctrl+y", []Context{CtxGlobal}, CmdTheme},
		{"ctrl+z", []Context{CtxGlobal}, CmdSuspend},
	}
	for _, tc := range cases {
		if got := resolve(tc.key, tc.ctxs...); got != tc.want {
			t.Errorf("resolve(%q, %v) = %v, want %v", tc.key, tc.ctxs, got, tc.want)
		}
	}
}

// TestEditingAndPasteKeysInApprovalStages verifies that undo, yank and paste
// are safe no-ops in stageChoose (where Prompt() is nil) and edit/paste into
// the reason prompt in stageReason.
func TestEditingAndPasteKeysInApprovalStages(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	raiseApprovalCold(a, true)
	drawAt(a, 100, 30)
	clk.advance(2 * approvalQuiet)

	// stageChoose: no text target, so editing/paste keys are safe no-ops.
	for _, k := range []string{"ctrl+_", "alt+u", "alt+y", "ctrl+v"} {
		if effects := key(a, k); len(effects) != 0 {
			t.Fatalf("%s in stageChoose produced %#v, want none", k, effects)
		}
		if a.overlay != nil {
			t.Fatalf("%s in stageChoose unexpectedly opened overlay %+v", k, a.overlay)
		}
	}

	// Move into stageReason ("allow once").
	a.Dispatch(ActionRune{Runes: []rune{'2'}})
	card := a.Current().Approval()
	if card == nil || card.stage != stageReason {
		t.Fatalf("expected approval card in stageReason, got %+v", card)
	}

	typeText(a, "hello world")
	key(a, "ctrl+w")
	if got := card.reason.Value(); got != "hello " {
		t.Fatalf("after ctrl+w reason = %q, want %q", got, "hello ")
	}
	if effects := key(a, "alt+y"); len(effects) != 0 || a.overlay != nil {
		t.Fatalf("alt+y in stageReason produced effects=%#v overlay=%+v", effects, a.overlay)
	}
	if got := card.reason.Value(); got != "hello world" {
		t.Fatalf("after alt+y reason = %q, want %q", got, "hello world")
	}
	if effects := key(a, "ctrl+_"); len(effects) != 0 {
		t.Fatalf("ctrl+_ in stageReason produced %#v, want none", effects)
	}
	if got := card.reason.Value(); got != "hello " {
		t.Fatalf("after ctrl+_ reason = %q, want %q", got, "hello ")
	}
	effects := key(a, "ctrl+v")
	if len(effects) != 1 {
		t.Fatalf("ctrl+v in stageReason produced %#v, want 1 EffectPasteClipboard", effects)
	}
	if _, ok := effects[0].(EffectPasteClipboard); !ok {
		t.Fatalf("ctrl+v in stageReason produced %T, want EffectPasteClipboard", effects[0])
	}
}

// TestNewlineAndPasteDuringOverlay verifies ctrl+v, undo, yank, shift+enter,
// and alt+enter while OverlayComplete or a non-searchable modal overlay is open.
func TestNewlineAndPasteDuringOverlay(t *testing.T) {
	for _, nl := range []string{"shift+enter", "alt+enter"} {
		a, _ := newTestApp()
		typeText(a, "/doc")
		if a.overlay == nil || a.overlay.Kind != OverlayComplete {
			t.Fatalf("expected OverlayComplete, got %+v", a.overlay)
		}
		if effects := key(a, "ctrl+v"); len(effects) != 1 {
			t.Fatalf("ctrl+v during OverlayComplete produced %#v, want EffectPasteClipboard", effects)
		} else if _, ok := effects[0].(EffectPasteClipboard); !ok {
			t.Fatalf("ctrl+v during OverlayComplete produced %T, want EffectPasteClipboard", effects[0])
		}
		if effects := key(a, "ctrl+_"); len(effects) != 0 {
			t.Fatalf("ctrl+_ during OverlayComplete produced %#v, want none", effects)
		}
		if effects := key(a, "alt+y"); len(effects) != 0 || (a.overlay != nil && a.overlay.Kind == OverlayTheme) {
			t.Fatalf("alt+y during OverlayComplete triggered theme/effects: effects=%#v overlay=%+v", effects, a.overlay)
		}

		// Re-open OverlayComplete cleanly and press newline chord.
		a.Current().Prompt.Clear()
		typeText(a, "/doc")
		if a.overlay == nil || a.overlay.Kind != OverlayComplete {
			t.Fatalf("expected OverlayComplete before %s, got %+v", nl, a.overlay)
		}
		if effects := key(a, nl); len(effects) != 0 {
			t.Fatalf("%s during OverlayComplete produced %#v, want none", nl, effects)
		}
		if got := a.Current().Prompt.Value(); got != "/doc\n" {
			t.Fatalf("prompt after %s = %q, want %q", nl, got, "/doc\n")
		}
		if a.overlay != nil {
			t.Fatalf("%s did not dismiss OverlayComplete: %+v", nl, a.overlay)
		}
	}

	// Non-searchable modal overlay has nil textTarget, so ctrl+v must not emit
	// EffectPasteClipboard.
	a, _ := newTestApp()
	a.overlay = NewOverlay(OverlayCopy, "copy", []Item{{Label: "last reply", Value: "reply"}}, false)
	if effects := key(a, "ctrl+v"); len(effects) != 0 {
		t.Fatalf("ctrl+v in non-searchable overlay produced %#v, want none", effects)
	}
}

// TestDisjointBindingsResolution pins the dashboard close binding and the
// portable multiline chords alongside the layered keymap.
func TestDisjointBindingsResolution(t *testing.T) {
	cases := []struct {
		key  string
		ctxs []Context
		want Cmd
	}{
		{"ctrl+y", []Context{CtxPrompt, CtxTextEdit}, CmdTheme},
		{"ctrl+y", []Context{CtxScrollback}, CmdTheme},
		{"ctrl+y", []Context{CtxInspector}, CmdTheme},
		{"ctrl+y", []Context{CtxDashboard}, CmdTheme},
		{"ctrl+z", []Context{CtxPrompt, CtxTextEdit}, CmdSuspend},
		{"ctrl+z", []Context{CtxScrollback}, CmdSuspend},
		{"ctrl+z", []Context{CtxInspector}, CmdSuspend},
		{"ctrl+z", []Context{CtxDashboard}, CmdSuspend},
		{"alt+y", []Context{CtxPrompt, CtxTextEdit}, CmdYank},
		{"ctrl+_", []Context{CtxPrompt, CtxTextEdit}, CmdUndo},
		{"ctrl+x", []Context{CtxDashboard}, CmdHelp},
		{"x", []Context{CtxDashboard}, CmdCloseSession},
		{"alt+m", []Context{CtxPrompt, CtxTextEdit}, CmdMultiline},
		{"ctrl+j", []Context{CtxPrompt, CtxTextEdit}, CmdForceSubmit},
		{"ctrl+j", []Context{CtxScrollback}, CmdScrollDown},
	}
	for _, tc := range cases {
		if got := resolve(tc.key, tc.ctxs...); got != tc.want {
			t.Errorf("resolve(%q, %v) = %v, want %v", tc.key, tc.ctxs, got, tc.want)
		}
	}
}

// TestQueueOverlayDeleteKeysResolveWithoutTextEdit pins that the queue
// overlay, which has no query field and so no CtxTextEdit layer, still gets
// Backspace/Delete to remove a queued prompt.
func TestQueueOverlayDeleteKeysResolveWithoutTextEdit(t *testing.T) {
	if got := resolve("backspace", CtxOverlay); got != CmdBackspace {
		t.Errorf("backspace in a non-editable overlay resolved to %v, want CmdBackspace", got)
	}
	if got := resolve("delete", CtxOverlay); got != CmdDelete {
		t.Errorf("delete in a non-editable overlay resolved to %v, want CmdDelete", got)
	}
}

// TestHelpOverlayIncludesEveryContextWithLabeledBindings ensures every context
// that declares labeled bindings — including CtxInspector and CtxTextEdit — is
// rendered in HelpOverlay with all of its labeled entries.
func TestHelpOverlayIncludesEveryContextWithLabeledBindings(t *testing.T) {
	ov := HelpOverlay()
	headers := map[string]bool{}
	entries := map[string]map[string]bool{}
	currentSection := ""
	for _, it := range ov.items {
		if it.Header {
			currentSection = strings.TrimSpace(strings.Trim(it.Label, "─ "))
			headers[currentSection] = true
			if entries[currentSection] == nil {
				entries[currentSection] = map[string]bool{}
			}
			continue
		}
		if entries[currentSection] == nil {
			entries[currentSection] = map[string]bool{}
		}
		entries[currentSection][it.Label+"="+it.Detail] = true
	}

	labeledByCtx := map[Context][]Binding{}
	for _, b := range allBindings() {
		if b.Label != "" {
			labeledByCtx[b.Ctx] = append(labeledByCtx[b.Ctx], b)
		}
	}
	for ctx, list := range labeledByCtx {
		name := ctxName(ctx)
		if !headers[name] {
			t.Errorf("HelpOverlay missing section header for context %q", name)
			continue
		}
		for _, b := range list {
			want := strings.Join(b.Keys, " / ") + "=" + b.Label
			if !entries[name][want] {
				t.Errorf("HelpOverlay section %q missing binding %q", name, want)
			}
		}
	}

	// Specifically verify the inspector and text editing sections carry every
	// one of their labeled bindings.
	for _, ctx := range []Context{CtxInspector, CtxTextEdit} {
		name := ctxName(ctx)
		if got, want := len(entries[name]), len(labeledByCtx[ctx]); got != want || want == 0 {
			t.Errorf("HelpOverlay %s section has %d bindings, want %d", name, got, want)
		}
	}
}
