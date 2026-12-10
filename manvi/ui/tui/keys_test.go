package tui

import (
	"strings"
	"testing"
)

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
	for _, ctx := range helpContexts {
		if got := resolve("ctrl+c", ctx); got == CmdQuit {
			t.Errorf("ctrl+c quits in %v", ctx)
		}
		if got := resolve("ctrl+c", ctx); got != CmdCancel {
			t.Errorf("ctrl+c in %v resolves to %v, want CmdCancel", ctx, got)
		}
	}
}

// TestQuitIsReachableFromWhereverTheOperatorIs pins ctrl+q as the single global
// quit chord across every context and ensures ctrl+d never quits.
func TestQuitIsReachableFromWhereverTheOperatorIs(t *testing.T) {
	for _, ctx := range helpContexts {
		if got := resolve("ctrl+q", ctx); got != CmdQuit {
			t.Errorf("ctrl+q in %v resolves to %v, not quit", ctx, got)
		}
		if got := resolve("ctrl+d", ctx); got == CmdQuit {
			t.Errorf("ctrl+d quits in %v; ctrl+q must be the only global quit chord", ctx)
		}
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
	for _, ctx := range helpContexts {
		if got := resolve("ctrl+alt+meta+zzz", ctx); got != CmdNone {
			t.Errorf("an unbound key in %v resolved to %v", ctx, got)
		}
	}
}

// TestNoUnapprovedGlobalShadowing rejects any local binding that shadows a
// CtxGlobal chord unless explicitly allowlisted.
func TestNoUnapprovedGlobalShadowing(t *testing.T) {
	type shadowKey struct {
		ctx Context
		key string
	}
	// Only intentional, explicitly approved overrides of global chords live here:
	// - Overlays take tab/ctrl+n/ctrl+p for completion and list navigation.
	// - Prompt takes ctrl+o for paste expansion and falls back to toggleStackWork
	//   when no paste chips exist.
	approved := map[shadowKey]Cmd{
		{CtxOverlay, "tab"}:    CmdComplete,
		{CtxOverlay, "ctrl+n"}: CmdNextItem,
		{CtxOverlay, "ctrl+p"}: CmdPrevItem,
		{CtxPrompt, "ctrl+o"}:  CmdExpandPaste,
	}

	globalKeys := map[string]Cmd{}
	for _, b := range bindings {
		if b.Ctx != CtxGlobal {
			continue
		}
		for _, k := range b.Keys {
			globalKeys[k] = b.Cmd
		}
	}

	seenApproved := map[shadowKey]bool{}
	for _, ctx := range helpContexts {
		if ctx == CtxGlobal {
			continue
		}
		for k, globalCmd := range globalKeys {
			got := resolve(k, ctx)
			if got == globalCmd {
				continue
			}
			sk := shadowKey{ctx, k}
			if wantCmd, ok := approved[sk]; ok && got == wantCmd {
				seenApproved[sk] = true
				continue
			}
			t.Errorf("global key %q (%v) is shadowed in %s by %v", k, globalCmd, ctxName(ctx), got)
		}
	}
	for sk := range approved {
		if !seenApproved[sk] {
			t.Errorf("approved shadowing entry (%s, %q) is stale", ctxName(sk.ctx), sk.key)
		}
	}
}

// TestDisjointBindingsResolution pins the keymap changes that eliminate
// composer/dashboard shadowing and move multiline to portable chords.
func TestDisjointBindingsResolution(t *testing.T) {
	cases := []struct {
		key  string
		ctx  Context
		want Cmd
	}{
		{"alt+t", CtxPrompt, CmdTheme},
		{"alt+t", CtxScrollback, CmdTheme},
		{"alt+t", CtxInspector, CmdTheme},
		{"alt+t", CtxDashboard, CmdTheme},
		{"ctrl+z", CtxPrompt, CmdSuspend},
		{"ctrl+z", CtxScrollback, CmdSuspend},
		{"ctrl+z", CtxInspector, CmdSuspend},
		{"ctrl+z", CtxDashboard, CmdSuspend},
		{"ctrl+y", CtxPrompt, CmdYank},
		{"ctrl+_", CtxPrompt, CmdUndo},
		{"ctrl+x", CtxDashboard, CmdHelp},
		{"x", CtxDashboard, CmdCloseSession},
		{"alt+m", CtxPrompt, CmdMultiline},
		{"ctrl+j", CtxPrompt, CmdForceSubmit},
		{"ctrl+j", CtxScrollback, CmdScrollDown},
	}
	for _, tc := range cases {
		if got := resolve(tc.key, tc.ctx); got != tc.want {
			t.Errorf("resolve(%q, %s) = %v, want %v", tc.key, ctxName(tc.ctx), got, tc.want)
		}
	}
}

// TestHelpOverlayIncludesEveryContextWithLabeledBindings ensures every context
// that declares labeled bindings — including CtxInspector — is rendered in
// HelpOverlay with all of its labeled entries.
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

	// Specifically verify CtxInspector has its header and all 8 labeled bindings.
	if got := len(entries["inspector"]); got != 8 {
		t.Errorf("HelpOverlay inspector section has %d bindings, want 8", got)
	}
}
