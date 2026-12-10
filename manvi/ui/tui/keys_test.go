package tui

import "testing"

// TestAKeyBoundInAContextShadowsTheGlobalOne is the resolution rule, and the
// consequences are not academic. Ctrl+U deletes to the start of the line while
// the composer has focus and scrolls half a page in the transcript; Ctrl+K
// deletes to the end of the line and scrolls up. Getting the fallback wrong in
// either direction destroys a draft the operator was in the middle of typing.
func TestAKeyBoundInAContextShadowsTheGlobalOne(t *testing.T) {
	cases := []struct {
		key  string
		ctx  Context
		want Cmd
	}{
		{"ctrl+u", CtxPrompt, CmdDeleteToStart},
		{"ctrl+u", CtxScrollback, CmdHalfPageUp},
		{"ctrl+k", CtxPrompt, CmdDeleteToEnd},
		{"ctrl+k", CtxScrollback, CmdScrollUp},
		{"enter", CtxPrompt, CmdSubmit},
		{"enter", CtxScrollback, CmdToggleFold},
		{"enter", CtxApproval, CmdAccept},
		{"enter", CtxDashboard, CmdAccept},
		{"esc", CtxPrompt, CmdClearDraft},
		{"esc", CtxScrollback, CmdDismiss},
		{"esc", CtxApproval, CmdDismiss},
		{"up", CtxPrompt, CmdHistoryPrev},
		{"up", CtxScrollback, CmdSelectPrev},
		{"up", CtxDashboard, CmdPrevItem},
		// Unbound in the context, so the global table answers.
		{"ctrl+c", CtxPrompt, CmdCancel},
		{"ctrl+c", CtxScrollback, CmdCancel},
		{"tab", CtxPrompt, CmdFocusToggle},
		{"ctrl+p", CtxScrollback, CmdPalette},
	}
	for _, tc := range cases {
		if got := resolve(tc.key, tc.ctx); got != tc.want {
			t.Errorf("resolve(%q, %v) = %v, want %v", tc.key, tc.ctx, got, tc.want)
		}
	}
}

// TestCtrlCIsNeverQuit. In raw mode it is the only way to interrupt a turn, and
// a harness that exits on it loses the transcript of whatever the operator was
// trying to stop. It is asserted across every context because a single context
// binding it to something else would be enough to lose that.
func TestCtrlCIsNeverQuit(t *testing.T) {
	for _, ctx := range []Context{
		CtxGlobal, CtxPrompt, CtxScrollback, CtxApproval, CtxDashboard, CtxOverlay,
	} {
		if got := resolve("ctrl+c", ctx); got == CmdQuit {
			t.Errorf("ctrl+c quits in %v", ctx)
		}
	}
}

// TestQuitIsReachableFromWhereverTheOperatorIs. Ctrl+D is bound to quit
// globally but shadowed by an editing command in both contexts an operator
// spends their time in, so it quits from the dashboard and deletes a character
// in the composer — the same keystroke, two very different outcomes. Ctrl+Q is
// what makes quit reachable everywhere, and this pins that.
func TestQuitIsReachableFromWhereverTheOperatorIs(t *testing.T) {
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxScrollback, CtxDashboard} {
		if got := resolve("ctrl+q", ctx); got != CmdQuit {
			t.Errorf("ctrl+q in %v resolves to %v, not quit", ctx, got)
		}
	}
	// The asymmetry, recorded so a change to it is deliberate rather than
	// accidental.
	if resolve("ctrl+d", CtxPrompt) == CmdQuit {
		t.Error("ctrl+d quits from the composer; a delete key that exits the app is a data-loss key")
	}
	if resolve("ctrl+d", CtxDashboard) != CmdQuit {
		t.Error("ctrl+d no longer quits from the dashboard; this test records the asymmetry and needs updating")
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
	for _, ctx := range []Context{CtxGlobal, CtxPrompt, CtxScrollback, CtxDashboard, CtxApproval} {
		if got := resolve("ctrl+alt+meta+zzz", ctx); got != CmdNone {
			t.Errorf("an unbound key in %v resolved to %v", ctx, got)
		}
	}
}

// TestEditingKeysBoundInOverlayAndApprovalWithoutGlobalFallback verifies that
// ctrl+y, ctrl+z, ctrl+_, ctrl+v, shift+enter, and alt+enter resolve to editing
// commands in CtxOverlay and CtxApproval instead of falling back to global
// CmdTheme / CmdSuspend, while global contexts keep their existing bindings.
func TestEditingKeysBoundInOverlayAndApprovalWithoutGlobalFallback(t *testing.T) {
	cases := []struct {
		key  string
		ctx  Context
		want Cmd
	}{
		{"ctrl+y", CtxOverlay, CmdYank},
		{"ctrl+z", CtxOverlay, CmdUndo},
		{"ctrl+_", CtxOverlay, CmdUndo},
		{"ctrl+v", CtxOverlay, CmdPasteClipboard},
		{"shift+enter", CtxOverlay, CmdNewline},
		{"alt+enter", CtxOverlay, CmdNewline},
		{"ctrl+y", CtxApproval, CmdYank},
		{"ctrl+z", CtxApproval, CmdUndo},
		{"ctrl+_", CtxApproval, CmdUndo},
		{"ctrl+v", CtxApproval, CmdPasteClipboard},
		// Global fallback remains intact outside overlay/approval/prompt.
		{"ctrl+y", CtxScrollback, CmdTheme},
		{"ctrl+z", CtxScrollback, CmdSuspend},
		{"ctrl+y", CtxInspector, CmdTheme},
		{"ctrl+z", CtxInspector, CmdSuspend},
		{"ctrl+y", CtxDashboard, CmdTheme},
		{"ctrl+z", CtxDashboard, CmdSuspend},
		{"ctrl+y", CtxGlobal, CmdTheme},
		{"ctrl+z", CtxGlobal, CmdSuspend},
	}
	for _, tc := range cases {
		if got := resolve(tc.key, tc.ctx); got != tc.want {
			t.Errorf("resolve(%q, %v) = %v, want %v", tc.key, tc.ctx, got, tc.want)
		}
	}
}

// TestEditingAndPasteKeysInApprovalStages verifies that ctrl+z, ctrl+y, and
// ctrl+v are safe no-ops in stageChoose (where Prompt() is nil) and edit/paste
// into the reason prompt in stageReason.
func TestEditingAndPasteKeysInApprovalStages(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	raiseApprovalCold(a, true)
	drawAt(a, 100, 30)
	clk.advance(2 * approvalQuiet)

	// stageChoose: no text target, so editing/paste keys are safe no-ops.
	for _, k := range []string{"ctrl+z", "ctrl+_", "ctrl+y", "ctrl+v"} {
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
	if effects := key(a, "ctrl+y"); len(effects) != 0 || a.overlay != nil {
		t.Fatalf("ctrl+y in stageReason produced effects=%#v overlay=%+v", effects, a.overlay)
	}
	if got := card.reason.Value(); got != "hello world" {
		t.Fatalf("after ctrl+y reason = %q, want %q", got, "hello world")
	}
	if effects := key(a, "ctrl+z"); len(effects) != 0 {
		t.Fatalf("ctrl+z in stageReason produced %#v, want none", effects)
	}
	if got := card.reason.Value(); got != "hello " {
		t.Fatalf("after ctrl+z reason = %q, want %q", got, "hello ")
	}
	effects := key(a, "ctrl+v")
	if len(effects) != 1 {
		t.Fatalf("ctrl+v in stageReason produced %#v, want 1 EffectPasteClipboard", effects)
	}
	if _, ok := effects[0].(EffectPasteClipboard); !ok {
		t.Fatalf("ctrl+v in stageReason produced %T, want EffectPasteClipboard", effects[0])
	}
}

// TestNewlineAndPasteDuringOverlay verifies ctrl+v, ctrl+z, ctrl+y,
// shift+enter, and alt+enter while OverlayComplete or a non-searchable modal
// overlay is open.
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
		if effects := key(a, "ctrl+z"); len(effects) != 0 {
			t.Fatalf("ctrl+z during OverlayComplete produced %#v, want none", effects)
		}
		if effects := key(a, "ctrl+y"); len(effects) != 0 || (a.overlay != nil && a.overlay.Kind == OverlayTheme) {
			t.Fatalf("ctrl+y during OverlayComplete triggered theme/effects: effects=%#v overlay=%+v", effects, a.overlay)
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
