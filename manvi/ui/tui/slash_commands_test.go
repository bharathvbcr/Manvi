package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// slashTestHost exposes overlapping command pairs (tools/tool, leases/lease),
// optional-arg commands, required-arg commands, and a mutating command whose
// summary contains "refuses" (substring "use") to pin completion ranking and
// execution semantics.
type slashTestHost struct {
	stubHost
}

func (h *slashTestHost) Commands() []CommandSpec {
	return []CommandSpec{
		{Name: "doctor", Summary: "configuration, store reachability, and weakened gates"},
		{Name: "compact", ArgPolicy: ArgsNone, Summary: "summarize the conversation to free context"},
		{Name: "flags", Args: "[--all] | set KEY VALUE", Summary: "settings, their values, and how to move one"},
		{Name: "providers", Summary: "model backends and whether each one is usable"},
		{Name: "local", Args: "[--resolve] [--timeout DURATION]", Summary: "find local model servers"},
		{Name: "pull", Summary: "fast-forward the current branch; refuses a dirty tree", Mutating: true},
		{Name: "tools", Args: "[--json]", Summary: "the native DevCouncil tools"},
		{Name: "leases", Summary: "show active leases"},
		{Name: "lease", Args: "list|acquire|release", Summary: "manage leases in the store"},
		{Name: "check", Args: "PATH [--task ID]", Summary: "evaluate a write against policy"},
		{Name: "allow", Args: "PATH --reason TEXT", Summary: "record a human override", Mutating: true},
		{Name: "tool", Args: "NAME [--json ARGS]", Summary: "call a native tool directly", Mutating: true},
		{Name: "map", Args: "[status|build|rebuild]", Summary: "repository index"},
		{Name: "budget", Args: "[reconcile]", Summary: "Anthropic spend"},
		{Name: "logo", Args: "[--svg]", Summary: "show the logo mark"},
		{Name: "probe", Args: "PROVIDER [--model NAME]", Summary: "test a live provider request"},
	}
}

func newSlashTestApp() *App {
	a := NewApp(Dark(), &slashTestHost{})
	a.Dispatch(ActionResize{W: 100, H: 30})
	a.AddSession("S1", "session one")
	return a
}

func TestSlashCommandOutputOpensUnfoldedAndSkipsWorkCapsules(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	// Simulate /doctor followed by /providers (two consecutive slash commands).
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "/doctor", Text: "manvi doctor\n  posture strict\n  store reachable"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/providers"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "/providers", Text: "providers  1 of 4 ready\n  anthropic  ready\n  local      unavailable"})

	// Both results must start unfolded while remaining Foldable.
	for _, idx := range []int{1, 3} {
		e := s.Entries()[idx]
		if !e.Foldable {
			t.Fatalf("entry %d (%s) should remain Foldable", idx, e.Event.Tool)
		}
		if e.Folded {
			t.Fatalf("entry %d (%s) opened folded; slash-command output must be immediately visible", idx, e.Event.Tool)
		}
	}

	// Render with StackWork=true: neither entry may be swallowed into a work capsule.
	rows := s.rows(th, 100)
	var rendered strings.Builder
	for _, r := range rows {
		if r.capsuleStart >= 0 {
			t.Fatalf("slash commands collapsed into a work capsule: %q", r.line.Text())
		}
		rendered.WriteString(r.line.Text())
		rendered.WriteByte('\n')
	}
	all := rendered.String()
	for _, want := range []string{"manvi doctor", "posture strict", "store reachable", "providers  1 of 4 ready", "anthropic  ready"} {
		if !strings.Contains(all, want) {
			t.Fatalf("rendered transcript omitted %q:\n%s", want, all)
		}
	}

	// Operator can still manually fold a slash-command result if desired.
	s.selected = 1
	if !s.ToggleFold() || !s.Entries()[1].Folded {
		t.Fatal("operator could not manually fold a slash-command result")
	}
}

func TestSlashCommandUnfoldedEvenWithoutToolFieldOnResult(t *testing.T) {
	// Defensive check: even if a producer omits Tool on KindToolResult, pairing
	// with KindToolStart{Tool: "/doctor"} must still unfold and exclude from capsules.
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Text: "line1\nline2\nline3"})
	if s.Entries()[1].Folded {
		t.Fatal("paired slash-command result without Event.Tool opened folded")
	}
}

func TestFoldedMultiLineSlashCommandShowsFoldCue(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "/doctor", Text: "one\ntwo\nthree\nfour"})

	// Slash commands open unfolded; manually folding one shows the collapse chevron.
	s.selected = 1
	if !s.ToggleFold() || !s.Entries()[1].Folded {
		t.Fatal("could not fold slash-command result")
	}
	rows := s.rows(th, 80)
	if len(rows) != 1 {
		t.Fatalf("expected 1 folded row, got %d", len(rows))
	}
	got := rows[0].line.Text()
	if !strings.Contains(got, th.Glyphs().Collapsed) || !strings.Contains(got, "4 lines") {
		t.Fatalf("folded multi-line slash-command result = %q, want chevron %q and line count", got, th.Glyphs().Collapsed)
	}
}

func TestExactMatchBeatsPrefixInSlashCompletion(t *testing.T) {
	a := newSlashTestApp()

	// /tool must select "tool" (not "tools"), which requires args and arms "/tool ".
	typeText(a, "/tool")
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatal("expected completion overlay for /tool")
	}
	item, ok := a.overlay.Selected()
	if !ok || item.Value != "tool" {
		t.Fatalf("/tool selected %q, want exact match \"tool\"", item.Value)
	}
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/tool+Enter ran %#v instead of arming required args", effects)
	}
	if got := currentView(t, a).Prompt.Value(); got != "/tool " {
		t.Fatalf("prompt = %q, want \"/tool \"", got)
	}

	// /lease must select "lease" (not "leases").
	currentView(t, a).Prompt.Clear()
	typeText(a, "/lease")
	item, ok = a.overlay.Selected()
	if !ok || item.Value != "lease" {
		t.Fatalf("/lease selected %q, want exact match \"lease\"", item.Value)
	}
}

func TestSlashCompletionNeverHijacksViaDetailSubstrings(t *testing.T) {
	a := newSlashTestApp()

	// "/use" is NOT in slashTestHost.Commands(), while /pull's summary contains
	// "refuses" (substring "use"). The dropdown may list /pull as a summary
	// match (slash_enter_test.go), but Enter must not run a command whose name
	// "/use" does not start with. Merge note (2026-11-30): the integration
	// branch's rule, which keeps the summary rows visible, replaced the
	// name-only filter this test first asserted.
	typeText(a, "/use")
	effects := key(a, "enter")
	if len(effects) != 0 {
		t.Fatalf("typing unknown /use+Enter executed %#v!", effects)
	}
	notice, kind := a.Notice()
	if !strings.Contains(notice, "no command /use") || kind != StatusWarn {
		t.Fatalf("notice = %q (%v), want unknown-command warning", notice, kind)
	}

	// "/model" must not hijack to /providers ("model backends...").
	typeText(a, "/model")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("typing unknown /model+Enter executed %#v", effects)
	}

	// Ctrl+P palette SHOULD still search descriptions so operators can discover commands.
	currentView(t, a).Prompt.Clear()
	key(a, "ctrl+p")
	typeText(a, "backends")
	if a.overlay == nil || a.overlay.Empty() {
		t.Fatal("Ctrl+P palette should still match command descriptions")
	}
	if item, ok := a.overlay.Selected(); !ok || item.Value != "providers" {
		t.Fatalf("palette search for 'backends' selected %q, want providers", item.Value)
	}
}

func TestOptionalArgCommandsRunOnSingleEnter(t *testing.T) {
	for _, name := range []string{"flags", "local", "map", "logo", "budget", "tools"} {
		t.Run("dropdown/"+name, func(t *testing.T) {
			a := newSlashTestApp()
			typeText(a, "/"+name)
			effects := key(a, "enter")
			if len(effects) != 1 {
				t.Fatalf("/%s+Enter produced %#v, want single EffectCommand", name, effects)
			}
			cmd, ok := effects[0].(EffectCommand)
			if !ok || cmd.Name != name {
				t.Fatalf("got %#v, want EffectCommand{%q}", effects[0], name)
			}
		})
		// The palette is browsing, so it arms a command with any usage rather
		// than running it: that is how its options stay reachable. Merge note
		// (2026-11-30): the integration branch's rule
		// (TestPaletteStillArmsAnOptionalArgsCommand) replaced "run on Enter".
		t.Run("palette/"+name, func(t *testing.T) {
			a := newSlashTestApp()
			key(a, "ctrl+p")
			typeText(a, name)
			if effects := key(a, "enter"); len(effects) != 0 {
				t.Fatalf("palette %s+Enter ran %#v, want it armed", name, effects)
			}
			if got := a.Current().Prompt.Value(); got != "/"+name+" " {
				t.Fatalf("prompt = %q, want /%s armed", got, name)
			}
		})
	}

	// Required-arg commands still arm the composer instead of running bare.
	for _, name := range []string{"check", "allow", "tool", "probe", "lease"} {
		t.Run("required/"+name, func(t *testing.T) {
			a := newSlashTestApp()
			typeText(a, "/"+name)
			effects := key(a, "enter")
			if len(effects) != 0 {
				t.Fatalf("/%s+Enter ran bare: %#v", name, effects)
			}
			if got := a.Current().Prompt.Value(); got != "/"+name+" " {
				t.Fatalf("prompt = %q, want %q", got, "/"+name+" ")
			}
		})
	}
}

func TestQuitSlashCommandIdleVsBusy(t *testing.T) {
	// Idle: /quit and /exit quit on a single submit.
	for _, cmd := range []string{"/quit", "/exit"} {
		a := newSlashTestApp()
		typeText(a, cmd)
		effects := key(a, "enter")
		if !a.Quitting() || len(effects) != 1 {
			t.Fatalf("%s while idle did not quit immediately: quitting=%v effects=%#v", cmd, a.Quitting(), effects)
		}
		if _, ok := effects[0].(EffectQuit); !ok {
			t.Fatalf("%s returned %#v, want EffectQuit", cmd, effects[0])
		}
	}

	// Busy: /quit asks for confirmation instead of silently dropping the turn.
	a := newSlashTestApp()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	typeText(a, "/quit")
	effects := key(a, "enter")
	if a.Quitting() || len(effects) != 0 {
		t.Fatalf("/quit while busy quit without confirmation: quitting=%v effects=%#v", a.Quitting(), effects)
	}
	if notice, kind := a.Notice(); !strings.Contains(notice, "still running") || kind != StatusWarn {
		t.Fatalf("notice = %q (%v), want busy warning", notice, kind)
	}
}

// TestCompactReachesTheHostAndLeavesTheViewAlone: /compact was the first name of
// the stacked-view toggle and stayed on as its alias after the rename to /stack,
// so typing it folded the transcript on screen and left the model's context as
// full as it was. It is the host's command now, and /stack alone moves the view.
func TestCompactReachesTheHostAndLeavesTheViewAlone(t *testing.T) {
	a := newSlashTestApp()
	before := currentView(t, a).Scroll.StackWork
	effects := a.runCommand("compact", "")
	if len(effects) != 1 {
		t.Fatalf("/compact produced %#v, want one EffectCommand", effects)
	}
	if cmd, ok := effects[0].(EffectCommand); !ok || cmd.Name != "compact" {
		t.Fatalf("/compact produced %#v, want EffectCommand{compact}", effects[0])
	}
	if currentView(t, a).Scroll.StackWork != before {
		t.Fatal("/compact moved the stacked view")
	}
	if spec, ok := uiCommandSpec("compact"); ok {
		t.Fatalf("the UI still answers /compact itself, as /%s", spec.Name)
	}

	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	if effects := a.runCommand("compact", ""); len(effects) != 0 {
		t.Fatalf("/compact during a turn produced %#v, want it refused", effects)
	}
}

func TestStackToggleAndClearPreservesStackWork(t *testing.T) {
	a := newSlashTestApp()
	currentView(t, a).Scroll.StackWork = true

	// /stack must resolve with a non-nil Host and toggle StackWork.
	typeText(a, "/stack")
	key(a, "enter")
	if currentView(t, a).Scroll.StackWork {
		t.Fatal("/stack did not toggle StackWork off")
	}
	if notice, kind := a.Notice(); kind == StatusWarn || strings.Contains(notice, "no command") {
		t.Fatalf("/stack was rejected: %q (%v)", notice, kind)
	}

	// Toggle back on, add entries, run /clear, verify StackWork stays true.
	typeText(a, "/stack")
	key(a, "enter")
	if !currentView(t, a).Scroll.StackWork {
		t.Fatal("second /stack did not toggle StackWork back on")
	}
	mustCurrent(a).Apply(ui.Event{Kind: ui.KindNotice, Text: "entry"})
	typeText(a, "/clear")
	key(a, "enter")
	if currentView(t, a).Scroll.Len() != 0 {
		t.Fatal("/clear did not clear scrollback")
	}
	if !currentView(t, a).Scroll.StackWork {
		t.Fatal("/clear silently disabled StackWork")
	}
}

func TestGlobalShortcutsSessionsAndTheme(t *testing.T) {
	a := newSlashTestApp()

	key(a, "ctrl+s")
	if a.overlay == nil || a.overlay.Kind != OverlaySessions {
		t.Fatalf("ctrl+s did not open sessions overlay: %+v", a.overlay)
	}
	key(a, "esc")

	// Global CmdTheme (ctrl+y) is no longer shadowed in CtxPrompt.
	key(a, "ctrl+y")
	if a.overlay == nil || a.overlay.Kind != OverlayTheme {
		t.Fatalf("ctrl+y did not open theme overlay from CtxPrompt: %+v", a.overlay)
	}
}

func TestGlobalUICommandsWorkWithNoOpenSession(t *testing.T) {
	a := NewApp(Dark(), &slashTestHost{})
	a.Dispatch(ActionResize{W: 100, H: 30})
	if a.Current() != nil {
		t.Fatal("expected no open session")
	}

	// /help opens help overlay on empty screen.
	a.runCommand("help", "")
	if a.overlay == nil || a.overlay.Kind != OverlayHelp {
		t.Fatalf("/help with no session did not open OverlayHelp: %+v", a.overlay)
	}
	a.overlay = nil

	// /theme opens theme overlay on empty screen.
	a.runCommand("theme", "")
	if a.overlay == nil || a.overlay.Kind != OverlayTheme {
		t.Fatalf("/theme with no session did not open OverlayTheme: %+v", a.overlay)
	}
	a.overlay = nil

	// /settings opens settings overlay on empty screen.
	a.runCommand("settings", "")
	if a.overlay == nil || a.overlay.Kind != OverlaySettings {
		t.Fatalf("/settings with no session did not open OverlaySettings: %+v", a.overlay)
	}
	a.overlay = nil

	// /sessions reports helpful notice when no sessions exist.
	a.runCommand("sessions", "")
	if notice, _ := a.Notice(); !strings.Contains(notice, "no open sessions") {
		t.Fatalf("/sessions with no session notice = %q", notice)
	}

	// Session-scoped host command reports helpful warning rather than silent nil.
	if effects := a.runCommand("doctor", ""); len(effects) != 0 {
		t.Fatalf("/doctor with no session returned %#v", effects)
	}
	if notice, kind := a.Notice(); !strings.Contains(notice, "open session") || kind != StatusWarn {
		t.Fatalf("/doctor with no session notice = %q (%v)", notice, kind)
	}

	// /quit quits cleanly even with no open session.
	effects := a.runCommand("quit", "")
	if !a.Quitting() || len(effects) != 1 {
		t.Fatalf("/quit with no session failed: quitting=%v effects=%#v", a.Quitting(), effects)
	}
	_ = context.Background()
}

func TestSlashTriggerCursorAtZeroDoesNotPanic(t *testing.T) {
	for _, binding := range []string{"left", "home", "ctrl+a", "alt+left", "alt+b"} {
		t.Run("key/"+binding, func(t *testing.T) {
			a := newSlashTestApp()
			typeText(a, "/")
			if a.overlay == nil || a.overlay.Kind != OverlayComplete {
				t.Fatal("expected OverlayComplete after typing '/'")
			}

			a.Dispatch(ActionKey{Binding: binding})
			if got := a.Current().Prompt.cursor; got != 0 {
				t.Fatalf("after %q: cursor = %d, want 0", binding, got)
			}
			if a.overlay != nil {
				t.Fatalf("after %q at cursor 0: overlay = %+v, want nil", binding, a.overlay)
			}
			if got := a.Current().Prompt.Value(); got != "/" {
				t.Fatalf("after %q: prompt = %q, want \"/\"", binding, got)
			}

			a.Dispatch(ActionKey{Binding: "right"})
			if got := a.Current().Prompt.cursor; got != 1 {
				t.Fatalf("after right: cursor = %d, want 1", got)
			}
			if a.overlay == nil || a.overlay.Kind != OverlayComplete {
				t.Fatalf("after right: overlay = %+v, want OverlayComplete", a.overlay)
			}
			if got := a.Current().Prompt.Value(); got != "/" {
				t.Fatalf("after right: prompt = %q, want \"/\"", got)
			}
		})
	}

	t.Run("set-cursor-zero-then-key", func(t *testing.T) {
		a := newSlashTestApp()
		typeText(a, "/check")
		if a.overlay == nil || a.overlay.Kind != OverlayComplete {
			t.Fatal("expected OverlayComplete after typing '/check'")
		}
		// Match composer mouse click at column 0 (mouse.go), which sets cursor
		// without immediately calling refreshCompletion.
		a.Current().Prompt.SetCursor(0)
		a.Dispatch(ActionKey{Binding: "left"})
		if a.overlay != nil {
			t.Fatalf("overlay = %+v, want nil at cursor 0", a.overlay)
		}
		if got := a.Current().Prompt.Value(); got != "/check" {
			t.Fatalf("prompt = %q, want \"/check\"", got)
		}
	})

	t.Run("set-cursor-zero-then-paste", func(t *testing.T) {
		a := newSlashTestApp()
		typeText(a, "/check")
		a.Current().Prompt.SetCursor(0)
		// Empty paste leaves cursor at 0 and still invokes refreshCompletion.
		a.Dispatch(ActionPaste{Text: ""})
		if a.overlay != nil {
			t.Fatalf("overlay = %+v, want nil at cursor 0 after empty paste", a.overlay)
		}
		// Non-empty paste before '/' turns buffer into non-slash text without panicking.
		a.Dispatch(ActionPaste{Text: "run "})
		if got := a.Current().Prompt.Value(); got != "run /check" {
			t.Fatalf("prompt = %q, want \"run /check\"", got)
		}
		if a.overlay != nil {
			t.Fatalf("overlay = %+v, want nil after pasting before '/'", a.overlay)
		}
	})
}

func TestArgsNoneUICommandsHelpAndRejectUnexpectedArgs(t *testing.T) {
	var zeroArgSpecs []CommandSpec
	for _, spec := range uiCommands {
		if spec.ArgPolicy == ArgsNone {
			zeroArgSpecs = append(zeroArgSpecs, spec)
		}
	}
	if len(zeroArgSpecs) == 0 {
		t.Fatal("expected at least one ArgsNone UI command")
	}

	for _, spec := range zeroArgSpecs {
		names := append([]string{spec.Name}, spec.Aliases...)
		for _, invoked := range names {
			t.Run(invoked+"/help", func(t *testing.T) {
				for _, helpArg := range []string{"-h", "--help", "extra --help"} {
					a := newSlashTestApp()
					mustCurrent(a).Apply(ui.Event{Kind: ui.KindNotice, Text: "keep-me"})
					beforeLen := a.Current().Scroll.Len()

					effects := a.runCommand(invoked, helpArg)
					if len(effects) != 0 {
						t.Fatalf("/%s %s returned effects %#v, want none", invoked, helpArg, effects)
					}
					if a.Quitting() {
						t.Fatalf("/%s %s triggered quit", invoked, helpArg)
					}
					if a.overlay != nil {
						t.Fatalf("/%s %s opened overlay %+v", invoked, helpArg, a.overlay)
					}
					if a.Current().Scroll.Len() != beforeLen {
						t.Fatalf("/%s %s mutated scrollback len %d -> %d", invoked, helpArg, beforeLen, a.Current().Scroll.Len())
					}
					notice, kind := a.Notice()
					if kind != StatusInfo || !strings.Contains(notice, "usage: /"+spec.Name) {
						t.Fatalf("/%s %s notice = %q (%v), want StatusInfo usage for /%s", invoked, helpArg, notice, kind, spec.Name)
					}
				}
			})

			t.Run(invoked+"/reject-args", func(t *testing.T) {
				for _, badArg := range []string{"--bogus", "unexpected", "-- --help"} {
					a := newSlashTestApp()
					mustCurrent(a).Apply(ui.Event{Kind: ui.KindNotice, Text: "keep-me"})
					beforeLen := a.Current().Scroll.Len()

					effects := a.runCommand(invoked, badArg)
					if len(effects) != 0 {
						t.Fatalf("/%s %s returned effects %#v, want none", invoked, badArg, effects)
					}
					if a.Quitting() {
						t.Fatalf("/%s %s triggered quit", invoked, badArg)
					}
					if a.overlay != nil {
						t.Fatalf("/%s %s opened overlay %+v", invoked, badArg, a.overlay)
					}
					if a.Current().Scroll.Len() != beforeLen {
						t.Fatalf("/%s %s mutated scrollback len %d -> %d", invoked, badArg, beforeLen, a.Current().Scroll.Len())
					}
					notice, kind := a.Notice()
					if kind != StatusWarn || !strings.Contains(notice, "usage: /"+spec.Name) {
						t.Fatalf("/%s %s notice = %q (%v), want StatusWarn usage for /%s", invoked, badArg, notice, kind, spec.Name)
					}
				}
			})
		}
	}
}

func TestToggleUICommandsExplicitOnOffBareHelpAndInvalid(t *testing.T) {
	cases := []struct {
		invoked   string
		canonical string
		state     func(*App) bool
		reset     func(*App, bool)
	}{
		{
			invoked:   "multiline",
			canonical: "multiline",
			state:     func(a *App) bool { return a.Current().Prompt.Multiline },
			reset:     func(a *App, v bool) { a.Current().Prompt.Multiline = v },
		},
		{
			invoked:   "stack",
			canonical: "stack",
			state:     func(a *App) bool { return a.Current().Scroll.StackWork },
			reset:     func(a *App, v bool) { a.Current().Scroll.StackWork = v },
		},
		{
			invoked:   "inspector",
			canonical: "inspector",
			state:     func(a *App) bool { return a.Current().Inspector.Open },
			reset:     func(a *App, v bool) { a.Current().Inspector.Open = v },
		},
		{
			invoked:   "verbose",
			canonical: "verbose",
			state:     func(a *App) bool { return a.Current().Scroll.Verbosity == VerbosityVerbose },
			reset: func(a *App, v bool) {
				if v {
					a.Current().Scroll.Verbosity = VerbosityVerbose
				} else {
					a.Current().Scroll.Verbosity = VerbosityQuiet
				}
			},
		},
		{
			// /quiet is the inverse of /verbose: its state is quiet mode, so
			// "on" means routine notices are hidden.
			invoked:   "quiet",
			canonical: "quiet",
			state:     func(a *App) bool { return a.Current().Scroll.Verbosity == VerbosityQuiet },
			reset: func(a *App, v bool) {
				if v {
					a.Current().Scroll.Verbosity = VerbosityQuiet
				} else {
					a.Current().Scroll.Verbosity = VerbosityVerbose
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.invoked, func(t *testing.T) {
			a := newSlashTestApp()
			// Wide viewport so inspector opens as side drawer cleanly.
			a.Dispatch(ActionResize{W: 140, H: 30})
			tc.reset(a, false)

			// Explicit on (idempotent across repeated calls).
			a.runCommand(tc.invoked, "on")
			if !tc.state(a) {
				t.Fatalf("/%s on did not enable state", tc.invoked)
			}
			a.runCommand(tc.invoked, "ON")
			if !tc.state(a) {
				t.Fatalf("second /%s ON toggled state off instead of staying on", tc.invoked)
			}

			// Explicit off (idempotent across repeated calls).
			a.runCommand(tc.invoked, "off")
			if tc.state(a) {
				t.Fatalf("/%s off did not disable state", tc.invoked)
			}
			a.runCommand(tc.invoked, "OFF")
			if tc.state(a) {
				t.Fatalf("second /%s OFF toggled state on instead of staying off", tc.invoked)
			}

			// Bare invocation toggles state.
			a.runCommand(tc.invoked, "")
			if !tc.state(a) {
				t.Fatalf("bare /%s did not toggle false -> true", tc.invoked)
			}
			a.runCommand(tc.invoked, "")
			if tc.state(a) {
				t.Fatalf("second bare /%s did not toggle true -> false", tc.invoked)
			}

			// Help flags answer without mutating state.
			for _, helpArg := range []string{"-h", "--help"} {
				before := tc.state(a)
				a.runCommand(tc.invoked, helpArg)
				if tc.state(a) != before {
					t.Fatalf("/%s %s mutated state %v -> %v", tc.invoked, helpArg, before, tc.state(a))
				}
				notice, kind := a.Notice()
				if kind != StatusInfo || !strings.Contains(notice, "usage: /"+tc.canonical+" [on|off]") {
					t.Fatalf("/%s %s notice = %q (%v), want StatusInfo usage", tc.invoked, helpArg, notice, kind)
				}
			}

			// Invalid tokens return StatusWarn without mutating state.
			for _, badArg := range []string{"maybe", "--bogus", "on off", "-- --help"} {
				before := tc.state(a)
				a.runCommand(tc.invoked, badArg)
				if tc.state(a) != before {
					t.Fatalf("/%s %s mutated state %v -> %v", tc.invoked, badArg, before, tc.state(a))
				}
				notice, kind := a.Notice()
				if kind != StatusWarn || !strings.Contains(notice, "usage: /"+tc.canonical+" [on|off]") {
					t.Fatalf("/%s %s notice = %q (%v), want StatusWarn usage", tc.invoked, badArg, notice, kind)
				}
			}

			// Inline completion Enter still runs canonical toggle commands bare.
			if tc.invoked == tc.canonical {
				a.Current().Prompt.Clear()
				before := tc.state(a)
				typeText(a, "/"+tc.invoked)
				key(a, "enter")
				if tc.state(a) == before {
					t.Fatalf("/%s + Enter from inline dropdown did not run bare", tc.invoked)
				}
			}
		})
	}
}

// TestQuietIsTheInverseOfVerbose pins every form of the two commands against
// the transcript's verbosity itself, from both starting states: /quiet on hides
// routine notices and /quiet off shows them, the opposite of /verbose on and
// off, and a bare command of either kind flips whichever mode is in force.
func TestQuietIsTheInverseOfVerbose(t *testing.T) {
	cases := []struct {
		command string
		args    string
		from    Verbosity
		want    Verbosity
	}{
		{"quiet", "on", VerbosityVerbose, VerbosityQuiet},
		{"quiet", "on", VerbosityQuiet, VerbosityQuiet},
		{"quiet", "off", VerbosityVerbose, VerbosityVerbose},
		{"quiet", "off", VerbosityQuiet, VerbosityVerbose},
		{"quiet", "", VerbosityVerbose, VerbosityQuiet},
		{"quiet", "", VerbosityQuiet, VerbosityVerbose},
		{"verbose", "on", VerbosityVerbose, VerbosityVerbose},
		{"verbose", "on", VerbosityQuiet, VerbosityVerbose},
		{"verbose", "off", VerbosityVerbose, VerbosityQuiet},
		{"verbose", "off", VerbosityQuiet, VerbosityQuiet},
		{"verbose", "", VerbosityVerbose, VerbosityQuiet},
		{"verbose", "", VerbosityQuiet, VerbosityVerbose},
	}
	for _, tc := range cases {
		name := "/" + tc.command
		if tc.args != "" {
			name += " " + tc.args
		}
		t.Run(strings.TrimSpace(fmt.Sprintf("%s %s from %v", tc.command, tc.args, tc.from)), func(t *testing.T) {
			a := newSlashTestApp()
			a.Current().Scroll.Verbosity = tc.from
			if effects := a.runCommand(tc.command, tc.args); len(effects) != 0 {
				t.Fatalf("%s returned effects %#v; it is answered by the UI", name, effects)
			}
			if got := a.Current().Scroll.Verbosity; got != tc.want {
				t.Fatalf("%s from %v left verbosity %v, want %v", name, tc.from, got, tc.want)
			}
		})
	}

	spec, ok := uiCommandSpec("quiet")
	if !ok || spec.Name != "quiet" {
		t.Fatalf("/quiet resolves to %+v (found %v), want its own row: as an alias its usage line would be /verbose's", spec, ok)
	}
	if verbose, _ := uiCommandSpec("verbose"); slices.Contains(verbose.Aliases, "quiet") {
		t.Fatal("/quiet is an alias of /verbose; an alias is a second spelling, and /quiet means the opposite")
	}
}
