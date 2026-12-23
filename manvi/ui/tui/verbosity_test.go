package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func allRowsText(rows []rowRef) string {
	var b strings.Builder
	for _, r := range rows {
		if r.gap {
			continue
		}
		b.WriteString(r.line.Text())
		b.WriteByte('\n')
	}
	return b.String()
}

func sameTargetDropEvent(t *testing.T, model string, count int) ui.Event {
	t.Helper()
	parts := strings.SplitN(model, "/", 2)
	drops := make([]llm.Drop, count)
	for i := range drops {
		drops[i] = llm.Drop{
			Blocks:       []string{"reasoning"},
			FromProvider: parts[0], FromModel: parts[1],
			ToProvider: parts[0], ToModel: parts[1],
		}
	}
	raw, err := json.Marshal(session.DropData{Drops: drops})
	if err != nil {
		t.Fatal(err)
	}
	evs := ui.Project(session.Event{Type: session.ProvenanceDropped, Data: raw})
	if len(evs) != 1 {
		t.Fatalf("expected 1 projected event, got %d", len(evs))
	}
	return evs[0]
}

func crossModelDropEvent(t *testing.T) ui.Event {
	t.Helper()
	raw, err := json.Marshal(session.DropData{
		Drops: []llm.Drop{{
			Blocks:       []string{"reasoning"},
			FromProvider: "anthropic", FromModel: "claude",
			ToProvider: "gemini", ToModel: "gemini-3.7-flash",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	evs := ui.Project(session.Event{Type: session.ProvenanceDropped, Data: raw})
	if len(evs) != 1 {
		t.Fatalf("expected 1 projected event, got %d", len(evs))
	}
	return evs[0]
}

func TestVerbosityQuietHidesRoutineEntriesAndRetainsThem(t *testing.T) {
	th := Dark()
	s := NewScrollback()
	if s.Verbosity != VerbosityQuiet {
		t.Fatalf("default Verbosity = %v, want VerbosityQuiet", s.Verbosity)
	}

	s.Append(ui.Event{Kind: ui.KindSessionStart, Posture: "strict", Model: "gemini/gemini-3.7-flash"})
	s.Append(ui.Event{Kind: ui.KindReport, Text: "repository index current — generation 7, 120 symbols, 340 edges"})
	s.Append(sameTargetDropEvent(t, "gemini/gemini-3.7-flash", 1))
	s.Append(sameTargetDropEvent(t, "gemini/gemini-3.7-flash", 2))
	s.Append(sameTargetDropEvent(t, "gemini/gemini-3.7-flash", 3))
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "hello"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "world"})

	if len(s.Entries()) != 7 {
		t.Fatalf("Entries() len = %d, want all 7 entries retained", len(s.Entries()))
	}

	quietText := allRowsText(s.rows(th, 100))
	if strings.Contains(quietText, "repository index current") {
		t.Fatalf("Quiet mode must hide healthy index report:\n%s", quietText)
	}
	if strings.Contains(quietText, "Quick:") {
		t.Fatalf("Quiet mode must not render static quick guide:\n%s", quietText)
	}
	if got := strings.Count(quietText, "replayed without their reasoning"); got != 1 {
		t.Fatalf("Quiet mode rendered %d same-target provenance notices, want 1:\n%s", got, quietText)
	}

	// Toggling Verbose reveals all retained routine entries cleanly via layoutSlot invalidation.
	if v := s.ToggleVerbosity(); v != VerbosityVerbose {
		t.Fatalf("ToggleVerbosity = %v, want VerbosityVerbose", v)
	}
	verboseText := allRowsText(s.rows(th, 100))
	if !strings.Contains(verboseText, "repository index current — generation 7") {
		t.Fatalf("Verbose mode must reveal retained healthy index report:\n%s", verboseText)
	}
	if got := strings.Count(verboseText, "replayed without their reasoning"); got != 3 {
		t.Fatalf("Verbose mode rendered %d same-target provenance notices, want 3:\n%s", got, verboseText)
	}

	// Toggling back to Quiet restores the clean view.
	if v := s.ToggleVerbosity(); v != VerbosityQuiet {
		t.Fatalf("second ToggleVerbosity = %v, want VerbosityQuiet", v)
	}
	quietAgain := allRowsText(s.rows(th, 100))
	if strings.Contains(quietAgain, "repository index current") {
		t.Fatalf("returning to Quiet mode must hide healthy index report again:\n%s", quietAgain)
	}
	if got := strings.Count(quietAgain, "replayed without their reasoning"); got != 1 {
		t.Fatalf("returning to Quiet mode rendered %d same-target provenance notices, want 1:\n%s", got, quietAgain)
	}
}

func TestVerbosityNeverSuppressesSafetyOrDegradationSignals(t *testing.T) {
	th := Dark()
	s := NewScrollback()

	// Relaxed posture session start.
	s.Append(ui.Event{Kind: ui.KindSessionStart, Posture: "dev", Model: "some-model"})
	// Degraded index warning.
	s.Append(ui.Event{
		Kind:     ui.KindNotice,
		Text:     "the repository index was built before the current working tree; rebuilding it in the background",
		Degraded: []string{"navigation answers describe the previous state until the rebuild lands"},
	})
	// Consolidated rebuild failure KindError with Detail and Degraded.
	s.Append(ui.Event{
		Kind:     ui.KindError,
		Text:     "the repository index could not be built: devmap build failed",
		Detail:   "run 'manvi map build' to see the whole error",
		Degraded: []string{"navigation tools and the neighbour rule report unavailable"},
	})
	// Cross-model provenance drop (degraded).
	s.Append(crossModelDropEvent(t))
	// Weakened, granted, demoted, error tool result, policy, approval done.
	s.Append(ui.Event{Kind: ui.KindReport, Text: "repository index current — generation 9", Weakened: []string{"policy.relaxed"}})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "scope.unplanned", Text: "allowed by override", GrantID: "G-1", GrantedBy: "human"})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "scope.unplanned", Text: "demoted check", Demoted: "dev posture"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", IsError: true, Text: "exit status 1"})
	s.Append(ui.Event{Kind: ui.KindApprovalDone, Text: "approved once"})

	got := allRowsText(s.rows(th, 100))
	for _, want := range []string{
		"still block",
		"before the current working tree",
		"could not be built",
		"run 'manvi map build' to see the whole error",
		"lost provider-private state in handoff",
		"repository index current — generation 9",
		"allowed by override",
		"demoted check",
		"exit status 1",
		"approved once",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Quiet mode suppressed mandatory safety/degradation signal %q:\n%s", want, got)
		}
	}
}

func TestVerbositySelectionHitTestAndSearchAlignment(t *testing.T) {
	th := Dark()
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindSessionStart, Posture: "strict", Model: "gemini/flash"})                        // 0 visible
	s.Append(ui.Event{Kind: ui.KindReport, Text: "repository index current — generation 3, 42 symbols, 80 edges"}) // 1 hidden in Quiet
	s.Append(sameTargetDropEvent(t, "gemini/flash", 1))                                                            // 2 visible (first same-target)
	s.Append(sameTargetDropEvent(t, "gemini/flash", 2))                                                            // 3 hidden in Quiet (repeat)
	s.Append(ui.Event{Kind: ui.KindText, Text: "final reply"})                                                     // 4 visible

	buf := render.NewBuffer(90, 20)
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 20}, th, true)

	// Stepping upward in Quiet mode visits only visible entries: 4 -> 2 -> 0.
	wantUp := []int{4, 2, 0}
	for step, want := range wantUp {
		s.SelectDelta(-1, th)
		if s.selected != want {
			t.Fatalf("Quiet up step %d: selected=%d, want %d", step, s.selected, want)
		}
	}

	// Search in Quiet mode must not match hidden index report.
	if s.SetSearch("generation 3", th) {
		t.Fatal("Quiet search matched hidden healthy index report")
	}

	// Toggle to Verbose: search now finds the hidden index report, and selecting it works.
	s.ToggleVerbosity()
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 20}, th, true)
	if !s.SetSearch("generation 3", th) || s.selected != 1 {
		t.Fatalf("Verbose search failed to select index report: selected=%d", s.selected)
	}

	// Toggling back to Quiet while hidden entry 1 is selected snaps selection to a visible entry.
	s.ToggleVerbosity()
	if s.selected == 1 || !s.stopSelectable(s.selected, s.selectedHeader) {
		t.Fatalf("toggling to Quiet left selection trapped on hidden entry %d", s.selected)
	}
}

func TestVerbosityCommandAndShortcutToggle(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	if v.Scroll.Verbosity != VerbosityQuiet {
		t.Fatalf("initial verbosity = %v, want Quiet", v.Scroll.Verbosity)
	}

	// /verbose command toggles to Verbose.
	a.runCommand("verbose", "")
	if v.Scroll.Verbosity != VerbosityVerbose {
		t.Fatal("/verbose did not toggle verbosity to Verbose")
	}

	// /clear preserves Verbosity.
	a.runCommand("clear", "")
	if v.Scroll.Verbosity != VerbosityVerbose {
		t.Fatal("/clear reset Verbosity back to Quiet")
	}

	// Global Alt+V shortcut toggles back to Quiet.
	a.Dispatch(ActionKey{Binding: "alt+v"})
	if v.Scroll.Verbosity != VerbosityQuiet {
		t.Fatal("alt+v did not toggle verbosity back to Quiet")
	}

	// Scrollback 'v' shortcut toggles to Verbose.
	v.Focus = CtxScrollback
	a.Dispatch(ActionKey{Binding: "v"})
	if v.Scroll.Verbosity != VerbosityVerbose {
		t.Fatal("scrollback 'v' did not toggle verbosity to Verbose")
	}
}

func TestWorkCapsuleHeaderHintsOnlyOnSelectedHoveredOrVerbose(t *testing.T) {
	th := Dark()
	s := buildCapsuleTestScrollback()
	buf := render.NewBuffer(90, 20)

	headerText := func() string {
		s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 20}, th, true)
		for _, r := range s.layout {
			if r.capsuleStart == 1 {
				return r.line.Text()
			}
		}
		t.Fatal("capsule header row not found")
		return ""
	}

	// Quiet, unselected, unhovered: no [Enter] or [collapse] hint.
	got := headerText()
	if strings.Contains(got, "[Enter]") || strings.Contains(got, "[collapse]") {
		t.Fatalf("unselected/unhovered Quiet capsule header must omit hint: %q", got)
	}

	// Selected header: shows [Enter], and [collapse] once expanded.
	s.selected = 1
	s.selectedHeader = true
	if got := headerText(); !strings.Contains(got, "[Enter]") {
		t.Fatalf("selected collapsed capsule header missing [Enter]: %q", got)
	}
	s.ToggleCapsule(1)
	if got := headerText(); !strings.Contains(got, "[collapse]") {
		t.Fatalf("selected expanded capsule header missing [collapse]: %q", got)
	}
	s.ToggleCapsule(1)

	// Unselecting removes hint immediately (layoutSlot invalidated).
	s.SelectNone()
	if got := headerText(); strings.Contains(got, "[Enter]") {
		t.Fatalf("unselecting capsule header left stale [Enter] hint: %q", got)
	}

	// Hovering over the capsule header reveals [Enter].
	hdrY := -1
	for i, r := range s.layout {
		if r.capsuleStart == 1 {
			hdrY = s.view.Y + s.pad + i - s.scroll
			break
		}
	}
	if hdrY < 0 {
		t.Fatal("missing capsule header screen row")
	}
	s.HoverAt(s.view.X+2, hdrY)
	if got := headerText(); !strings.Contains(got, "[Enter]") {
		t.Fatalf("hovered capsule header missing [Enter]: %q", got)
	}
	s.HoverAt(-1, -1)
	if got := headerText(); strings.Contains(got, "[Enter]") {
		t.Fatalf("clearing hover left stale [Enter] hint: %q", got)
	}

	// Verbose mode shows hint even when unselected and unhovered.
	s.ToggleVerbosity()
	if got := headerText(); !strings.Contains(got, "[Enter]") {
		t.Fatalf("Verbose capsule header missing [Enter]: %q", got)
	}
}

func TestStandingIndexHealthAndStatelessReasoningInPersistentChrome(t *testing.T) {
	v := NewAgentView("S1", "session one")
	v.Apply(ui.Event{
		Kind:          ui.KindSessionStart,
		Posture:       "strict",
		Model:         "gemini/gemini-3.7-flash",
		WorkspaceRoot: "/repo/manvi",
		GitBranch:     "main",
	})
	v.Apply(ui.Event{
		Kind: ui.KindReport,
		Text: "repository index current — generation 7, 120 symbols, 340 edges",
	})
	v.Apply(sameTargetDropEvent(t, "gemini/gemini-3.7-flash", 1))

	if v.Status.IndexHealth != "idx g7 120sym" {
		t.Fatalf("Status.IndexHealth = %q, want %q", v.Status.IndexHealth, "idx g7 120sym")
	}
	if v.Status.StatelessReasoning != "gemini/gemini-3.7-flash" {
		t.Fatalf("Status.StatelessReasoning = %q, want %q", v.Status.StatelessReasoning, "gemini/gemini-3.7-flash")
	}

	th := Dark()

	// Wide status bar displays standing index health and stateless reasoning.
	wideRect := render.Rect{X: 0, Y: 0, W: 140, H: 1}
	wide := render.NewBuffer(140, 1)
	DrawStatusBar(wide, wideRect, th, v.Status, 0, nil, false)
	wideLine := rectString(wide, wideRect)
	for _, want := range []string{"strict", "gemini/gemini-3.7-flash", "idx g7 120sym", "stateless reasoning"} {
		if !strings.Contains(wideLine, want) {
			t.Errorf("wide DrawStatusBar missing %q: %q", want, wideLine)
		}
	}

	// Narrow status bar drops stateless reasoning and index health before posture, grants, and model.
	stNarrow := v.Status
	stNarrow.Grants = 2
	narrowRect := render.Rect{X: 0, Y: 0, W: 50, H: 1}
	narrow := render.NewBuffer(50, 1)
	DrawStatusBar(narrow, narrowRect, th, stNarrow, 0, nil, false)
	narrowLine := rectString(narrow, narrowRect)
	for _, want := range []string{"strict", "2 granted", "gemini/gemini-3.7-flash"} {
		if !strings.Contains(narrowLine, want) {
			t.Errorf("narrow DrawStatusBar displaced higher-priority segment %q: %q", want, narrowLine)
		}
	}
	if strings.Contains(narrowLine, "idx g7") || strings.Contains(narrowLine, "stateless reasoning") {
		t.Errorf("narrow DrawStatusBar kept low-priority index/stateless segment: %q", narrowLine)
	}

	// Inspector Info tab exposes full standing index detail and stateless reasoning state.
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabInfo
	infoRect := render.Rect{X: 0, Y: 0, W: 80, H: 20}
	buf := render.NewBuffer(80, 20)
	ins.Draw(buf, infoRect, th, v, true)
	infoText := rectString(buf, infoRect)
	for _, want := range []string{"generation 7, 120 symbols", "stateless (gemini/gemini-3.7-flash)", "quiet"} {
		if !strings.Contains(infoText, want) {
			t.Errorf("Inspector Info tab missing %q:\n%s", want, infoText)
		}
	}
}
