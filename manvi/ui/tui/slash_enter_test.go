package tui

import (
	"strings"
	"testing"
)

// slashHost is the stub host with the commands that made Enter in the slash
// dropdown unsafe: "use" is a substring of pull's summary, so typing /use
// filtered to pull, and tools/leases are listed before the commands whose names
// they extend.
type slashHost struct{ *stubHost }

func (h slashHost) Commands() []CommandSpec {
	return []CommandSpec{
		{Name: "pull", Summary: "fast-forward the branch; refuses a dirty tree", Mutating: true},
		{Name: "push", Summary: "send commits; refuses a diverged branch", Mutating: true},
		{Name: "tools", Summary: "list every tool"},
		{Name: "tool", Args: "NAME", Summary: "describe one tool"},
		{Name: "leases", Summary: "list all leases"},
		{Name: "lease", Args: "[list|acquire|release]", Summary: "one lease"},
		{Name: "flags", Args: "[--all] | set KEY VALUE", Summary: "settings"},
		{Name: "check", Args: "PATH", Summary: "evaluate a write"},
	}
}

func newSlashApp() *App {
	a := NewApp(Dark(), slashHost{&stubHost{}})
	a.Dispatch(ActionResize{W: 100, H: 30})
	a.AddSession("S1", "session one")
	return a
}

func commandName(t *testing.T, effects []Effect) string {
	t.Helper()
	if len(effects) != 1 {
		t.Fatalf("effects = %#v, want exactly one command", effects)
	}
	cmd, ok := effects[0].(EffectCommand)
	if !ok {
		t.Fatalf("effect = %#v, want a command", effects[0])
	}
	return cmd.Name
}

// A query that only matches by subsequence (not name prefix) must not run the first row.
func TestSlashEnterDoesNotRunACommandItsNameDoesNotStartWith(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/ls")
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatal("expected the dropdown to be open with the subsequence matches")
	}
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/ls + Enter ran %#v", effects)
	}
	if a.overlay != nil {
		t.Fatal("the dropdown stayed open")
	}
	if notice, _ := a.Notice(); !strings.Contains(notice, "no command /ls") {
		t.Fatalf("notice = %q, want the no-command notice", notice)
	}
}

// Inline slash completion matches command names only, so an unknown command
// whose text appears inside another command's summary must neither open a
// description-matched dropdown nor let Tab rewrite the prompt.
func TestSlashTabDoesNotRewriteUnknownCommandViaDescription(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/use")
	if a.overlay != nil {
		t.Fatalf("expected no description-matched dropdown for /use, got %+v", a.overlay.filtered)
	}
	if effects := key(a, "tab"); len(effects) != 0 {
		t.Fatalf("Tab ran %#v", effects)
	}
	if got := mustCurrent(a).Prompt.Value(); got != "/use" {
		t.Fatalf("prompt = %q, want /use unchanged after Tab", got)
	}

	// Pressing Enter directly on /use reports no command without running /pull.
	a = newSlashApp()
	typeText(a, "/use")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/use + Enter ran %#v", effects)
	}
	if notice, _ := a.Notice(); !strings.Contains(notice, "no command /use") {
		t.Fatalf("notice = %q, want the no-command notice", notice)
	}
}

// An ambiguous prefix names no command: /pu could be /pull or /push, both
// mutating, and running the highlighted one guessed for the operator.
func TestSlashEnterOnAnAmbiguousPrefixRunsNothing(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/pu")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/pu + Enter ran %#v", effects)
	}
	if a.overlay == nil {
		t.Fatal("the list closed; it stays open so one can be picked")
	}
	notice, _ := a.Notice()
	if !strings.Contains(notice, "/pull") || !strings.Contains(notice, "/push") {
		t.Fatalf("notice = %q, want both candidates named", notice)
	}
}

// A prefix only one command's name starts with names that command.
func TestSlashEnterRunsAUniquePrefix(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/fla")
	if got := commandName(t, key(a, "enter")); got != "flags" {
		t.Fatalf("/fla + Enter ran %q, want flags", got)
	}
}

func TestSlashEnterExactNameBeatsALongerCommand(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/lease")
	if got := commandName(t, key(a, "enter")); got != "lease" {
		t.Fatalf("/lease + Enter ran %q", got)
	}
	// tool takes a required NAME, so the exact match arms rather than runs;
	// what matters is that it is tool and not tools.
	a = newSlashApp()
	typeText(a, "/tool")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/tool + Enter ran %#v, want tool armed for its NAME", effects)
	}
	if got := mustCurrent(a).Prompt.Value(); got != "/tool " {
		t.Fatalf("prompt = %q, want /tool armed (not /tools)", got)
	}
}

func TestSlashEnterAcceptsAnExplicitlyNavigatedRow(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/pu")
	key(a, "down")
	if got := commandName(t, key(a, "enter")); got != "push" {
		t.Fatalf("Down then Enter ran %q, want the navigated push", got)
	}
}

func TestOverlayNavigationFlagResetsWhenTheFilterChanges(t *testing.T) {
	o := NewOverlay(OverlayComplete, "commands", []Item{{Label: "a", Value: "a"}, {Label: "ab", Value: "ab"}}, false)
	o.Move(1)
	if !o.navigated {
		t.Fatal("Move did not record the operator's choice")
	}
	o.SetFilter("a")
	if o.navigated {
		t.Fatal("a new filter kept the old navigation")
	}
	o.MoveTo(1)
	if !o.navigated {
		t.Fatal("MoveTo did not record the operator's choice")
	}
}

func TestSlashTabStillOnlyCompletes(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/pu")
	if effects := key(a, "tab"); len(effects) != 0 {
		t.Fatalf("Tab ran %#v", effects)
	}
	if got := mustCurrent(a).Prompt.Value(); got != "/pull" && got != "/pull " {
		t.Fatalf("prompt = %q, want the completed text", got)
	}
}

// The command palette (Ctrl+P) still searches summaries so operators can
// discover commands by behavior.
func TestPaletteStillMatchesCommandsBySummaryText(t *testing.T) {
	a := newSlashApp()
	key(a, "ctrl+p")
	typeText(a, "dirty")
	if a.overlay == nil || a.overlay.Kind != OverlayPalette {
		t.Fatalf("expected OverlayPalette to stay open, got %+v", a.overlay)
	}
	item, ok := a.overlay.Selected()
	if !ok || item.Value != "pull" {
		t.Fatalf("selected = (%+v, %v), want pull matched by summary text", item, ok)
	}
}

// Bug 2: a command whose usage starts with "[" has only optional arguments.
func TestSlashEnterRunsACommandWithOnlyOptionalArgs(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/flags")
	if got := commandName(t, key(a, "enter")); got != "flags" {
		t.Fatalf("ran %q", got)
	}
	a = newSlashApp()
	typeText(a, "/check")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("a required PATH ran: %#v", effects)
	}
	if got := mustCurrent(a).Prompt.Value(); got != "/check " {
		t.Fatalf("prompt = %q, want /check armed", got)
	}
}

func TestSlashTabOnOptionalArgsCommandOnlyCompletes(t *testing.T) {
	a := newSlashApp()
	typeText(a, "/fla")
	if effects := key(a, "tab"); len(effects) != 0 {
		t.Fatalf("Tab ran %#v", effects)
	}
}

// The palette is browsing: arming is how --all stays reachable from it.
func TestPaletteStillArmsAnOptionalArgsCommand(t *testing.T) {
	a := newSlashApp()
	key(a, "ctrl+p")
	typeText(a, "flags")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("the palette ran /flags: %#v", effects)
	}
	if got := mustCurrent(a).Prompt.Value(); got != "/flags " {
		t.Fatalf("prompt = %q, want /flags armed", got)
	}
}
