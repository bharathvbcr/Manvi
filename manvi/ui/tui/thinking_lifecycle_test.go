package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestAgentViewAndInspectorHandleOmittedAndRedactedThinking(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	t.Run("omitted thinking enters phaseThinking and renders placeholder with duration", func(t *testing.T) {
		v := NewAgentView("S1", "session")
		v.SetBusy(true, "working")
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: t0, ReasoningState: ui.ReasoningStarted})

		if v.phase != phaseThinking {
			t.Fatalf("phase = %q, want %q", v.phase, phaseThinking)
		}
		if got := v.activity(); got != "Thinking" {
			t.Fatalf("activity = %q, want %q", got, "Thinking")
		}

		th := Dark()
		ins := NewInspector()
		ins.Open = true
		ins.Tab = TabThink
		drawRect := render.Rect{X: 0, Y: 0, W: 64, H: 14}

		// Live thinking started shows active placeholder, not empty state.
		buf := render.NewBuffer(64, 14)
		ins.Draw(buf, drawRect, th, v, true)
		liveFrame := rectString(buf, drawRect)
		if strings.Contains(liveFrame, "No thinking trace in this session yet.") {
			t.Fatalf("TabThink showed empty state during live thinking:\n%s", liveFrame)
		}
		if !strings.Contains(liveFrame, "live") || !strings.Contains(liveFrame, "Thinking…") {
			t.Fatalf("TabThink live started frame missing indicator:\n%s", liveFrame)
		}

		// Omitted delta coalesces into the same step and keeps phaseThinking.
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: t0.Add(5 * time.Second), ReasoningState: ui.ReasoningOmitted})
		if v.phase != phaseThinking || v.activity() != "Thinking" {
			t.Fatalf("after omitted delta: phase=%q activity=%q", v.phase, v.activity())
		}

		// Follow-up text settles the omitted thinking step and captures elapsed duration.
		v.Apply(ui.Event{Kind: ui.KindText, At: t0.Add(12 * time.Second), Text: "Here is the answer."})
		buf2 := render.NewBuffer(64, 14)
		ins.Draw(buf2, drawRect, th, v, true)
		settledFrame := rectString(buf2, drawRect)
		if strings.Contains(settledFrame, "No thinking trace in this session yet.") {
			t.Fatalf("TabThink showed empty state after omitted thinking:\n%s", settledFrame)
		}
		if !strings.Contains(settledFrame, "Step 1/1") || !strings.Contains(settledFrame, "12s") {
			t.Fatalf("TabThink settled omitted frame missing step or duration:\n%s", settledFrame)
		}
		if !strings.Contains(settledFrame, "Thinking trace omitted by provider.") {
			t.Fatalf("TabThink settled omitted frame missing placeholder:\n%s", settledFrame)
		}
	})

	t.Run("redacted thinking enters phaseThinking and renders redacted placeholder", func(t *testing.T) {
		v := NewAgentView("S1", "session")
		v.SetBusy(true, "working")
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: t0, ReasoningState: ui.ReasoningRedacted})

		if v.phase != phaseThinking {
			t.Fatalf("phase = %q, want %q", v.phase, phaseThinking)
		}
		if got := v.activity(); got != "Thinking" {
			t.Fatalf("activity = %q, want %q", got, "Thinking")
		}

		v.Apply(ui.Event{Kind: ui.KindText, At: t0.Add(7 * time.Second), Text: "Done."})

		th := Dark()
		ins := NewInspector()
		ins.Open = true
		ins.Tab = TabThink
		drawRect := render.Rect{X: 0, Y: 0, W: 64, H: 14}
		buf := render.NewBuffer(64, 14)
		ins.Draw(buf, drawRect, th, v, true)
		frame := rectString(buf, drawRect)
		if strings.Contains(frame, "No thinking trace in this session yet.") {
			t.Fatalf("TabThink showed empty state after redacted thinking:\n%s", frame)
		}
		if !strings.Contains(frame, "Step 1/1") || !strings.Contains(frame, "7s") {
			t.Fatalf("TabThink redacted frame missing step or duration:\n%s", frame)
		}
		if !strings.Contains(frame, "Thinking trace redacted by provider.") {
			t.Fatalf("TabThink redacted frame missing placeholder:\n%s", frame)
		}
	})

	t.Run("summarized thinking coalesces start and streamed deltas into one step", func(t *testing.T) {
		v := NewAgentView("S1", "session")
		v.SetBusy(true, "working")
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: t0, ReasoningState: ui.ReasoningStarted})
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: t0.Add(2 * time.Second), Text: "Checking "})
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: t0.Add(4 * time.Second), Text: "the diff."})
		v.Apply(ui.Event{Kind: ui.KindText, At: t0.Add(6 * time.Second), Text: "All good."})

		thoughts := thoughtsOf(v.Scroll.Entries())
		if len(thoughts) != 1 {
			t.Fatalf("thoughts = %d, want 1", len(thoughts))
		}
		if got := thoughts[0].text(); got != "Checking the diff." {
			t.Fatalf("thought text = %q, want %q", got, "Checking the diff.")
		}

		th := Dark()
		ins := NewInspector()
		ins.Open = true
		ins.Tab = TabThink
		drawRect := render.Rect{X: 0, Y: 0, W: 64, H: 14}
		buf := render.NewBuffer(64, 14)
		ins.Draw(buf, drawRect, th, v, true)
		frame := rectString(buf, drawRect)
		if !strings.Contains(frame, "Checking the diff.") {
			t.Fatalf("TabThink missing summarized reasoning text:\n%s", frame)
		}
		if strings.Contains(frame, "omitted") || strings.Contains(frame, "redacted") {
			t.Fatalf("TabThink unexpectedly rendered placeholder for summarized thought:\n%s", frame)
		}
	})
}

func TestStep1LiveThinkingNoDuplicatePreview(t *testing.T) {
	a, _ := newTestApp()
	a.Theme = unicodeDark()
	v := a.Current()
	v.Scroll.StackWork = true
	v.Inspector.Open = false

	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindTurnStart, Text: "explain bug"},
	})
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event: ui.Event{
			Kind: ui.KindReasoning,
			Text: "line one\nline two\nunique-step1-tail-marker",
		},
	})

	buf := drawAt(a, 100, 24)
	frame := bufferString(buf)
	if count := strings.Count(frame, "unique-step1-tail-marker"); count != 1 {
		t.Fatalf("step 1 live reasoning appeared %d times, want exactly 1 (no duplicate preview strip):\n%s", count, frame)
	}
	if !strings.Contains(frame, "Thinking") {
		t.Fatalf("step 1 live reasoning should show Thinking heading in scrollback:\n%s", frame)
	}
	if v.shouldShowLiveThoughtPreview(a.Theme, false, 80, 20) {
		t.Fatal("step 1 live reasoning should not trigger compact liveThoughtPreview strip")
	}
}

func TestStep2PlusLiveThoughtVisibilityArbiter(t *testing.T) {
	setupStep2 := func() (*App, *AgentView) {
		a, _ := newTestApp()
		a.Theme = unicodeDark()
		v := a.Current()
		v.Scroll.StackWork = true
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "fix issue"}})
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindReasoning, Text: "step1 thought"}})
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file", Detail: "a.go"}})
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolResult, CallID: "c1", Tool: "read_file", Text: "ok"}})
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindReasoning, Text: "step2-live-marker"}})
		return a, v
	}

	t.Run("inspector_closed_shows_preview_strip", func(t *testing.T) {
		a, v := setupStep2()
		v.Inspector.Open = false
		frame := bufferString(drawAt(a, 160, 24))
		if count := strings.Count(frame, "step2-live-marker"); count != 1 {
			t.Fatalf("closed inspector: expected 1 live preview strip, got %d:\n%s", count, frame)
		}
		if !v.shouldShowLiveThoughtPreview(a.Theme, false, 80, 20) {
			t.Fatal("expected arbiter=true when inspector is closed on step 2+")
		}
	})

	t.Run("inspector_narrow_hidden_shows_preview_strip", func(t *testing.T) {
		a, v := setupStep2()
		v.Inspector.Open = true
		v.Inspector.SetTab(TabThink)
		frame := bufferString(drawAt(a, 100, 24))
		if count := strings.Count(frame, "step2-live-marker"); count != 1 {
			t.Fatalf("narrow hidden inspector: expected 1 live preview strip, got %d:\n%s", count, frame)
		}
	})

	for _, tc := range []struct {
		name string
		tab  InspectorTab
	}{
		{"TabSteps", TabSteps},
		{"TabDiffs", TabDiffs},
		{"TabInfo", TabInfo},
	} {
		t.Run("inspector_open_on_"+tc.name+"_shows_preview_strip", func(t *testing.T) {
			a, v := setupStep2()
			v.Inspector.Open = true
			v.Inspector.SetTab(tc.tab)
			buf := drawAt(a, 160, 24)
			frame := bufferString(buf)
			if count := strings.Count(frame, "step2-live-marker"); count != 1 {
				t.Fatalf("inspector open on %s: expected 1 live preview strip, got %d:\n%s", tc.name, count, frame)
			}
			if !v.shouldShowLiveThoughtPreview(a.Theme, true, 80, 20) {
				t.Fatalf("expected arbiter=true when inspector is open on %s", tc.name)
			}
			// Verify chromeStateFor agrees with AgentView.Draw at exact height boundary.
			v.Scroll.follow = false
			drawAt(a, 160, 12)
			if got, want := a.chromeStateFor(v).LatestPillVisible, !v.latestPill.Empty(); got != want {
				t.Fatalf("chrome height mismatch on %s: chromeStateFor.LatestPillVisible=%v drawn=%v", tc.name, got, want)
			}
		})
	}

	t.Run("inspector_open_on_TabThink_hides_duplicate_strip", func(t *testing.T) {
		a, v := setupStep2()
		v.Inspector.Open = true
		v.Inspector.SetTab(TabThink)
		buf := drawAt(a, 160, 24)
		// Main pane (left of Inspector) must NOT contain the duplicate strip,
		// while Inspector drawer DOES show the live thought.
		insFrame := rectString(buf, v.Inspector.rect)
		if !strings.Contains(insFrame, "step2-live-marker") {
			t.Fatalf("TabThink drawer missing live thought:\n%s", insFrame)
		}
		mainRect := render.Rect{X: 0, Y: 0, W: v.Inspector.rect.X, H: 24}
		mainFrame := rectString(buf, mainRect)
		if strings.Contains(mainFrame, "step2-live-marker") {
			t.Fatalf("main pane duplicated live thought while TabThink was visibly open:\n%s", mainFrame)
		}
		if v.shouldShowLiveThoughtPreview(a.Theme, true, 80, 20) {
			t.Fatal("expected arbiter=false when TabThink is visibly showing live thought")
		}
		// Verify chromeStateFor agrees with AgentView.Draw at exact height boundary.
		v.Scroll.follow = false
		drawAt(a, 160, 12)
		if got, want := a.chromeStateFor(v).LatestPillVisible, !v.latestPill.Empty(); got != want {
			t.Fatalf("chrome height mismatch on TabThink: chromeStateFor.LatestPillVisible=%v drawn=%v", got, want)
		}
	})

	t.Run("expanded_work_capsule_hides_duplicate_strip", func(t *testing.T) {
		a, v := setupStep2()
		v.Inspector.Open = false
		start := v.Scroll.capsuleOf(v.Scroll.Len() - 1)
		if start < 0 {
			t.Fatal("expected live reasoning to be inside a work capsule")
		}
		if v.Scroll.expandedCapsules == nil {
			v.Scroll.expandedCapsules = map[int]bool{}
		}
		v.Scroll.expandedCapsules[start] = true
		if v.shouldShowLiveThoughtPreview(a.Theme, false, 80, 20) {
			t.Fatal("expected arbiter=false when enclosing work capsule is expanded")
		}
	})
}

func TestReasoningAfterTurnEndCreatesNewLiveEntry(t *testing.T) {
	s := NewScrollback()
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	s.Append(ui.Event{Kind: ui.KindReasoning, At: t0, Text: "first thought"})
	s.Append(ui.Event{Kind: ui.KindReasoning, At: t0.Add(5 * time.Second), Text: " continued"})
	s.Append(ui.Event{Kind: ui.KindTurnEnd, At: t0.Add(6 * time.Second)})

	// Subsequent reasoning for the same agent must start a new live entry.
	s.Append(ui.Event{Kind: ui.KindReasoning, At: t0.Add(20 * time.Second), Text: "second turn thought"})

	entries := s.Entries()
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2 separate reasoning entries", len(entries))
	}
	first, second := entries[0], entries[1]
	if first.live || !first.Folded {
		t.Fatalf("first reasoning should be settled & folded: live=%v folded=%v", first.live, first.Folded)
	}
	if got := first.thoughtLabel(); got != "Thought for 5s" {
		t.Fatalf("first thoughtLabel() = %q, want %q", got, "Thought for 5s")
	}
	if !second.live || second.Folded {
		t.Fatalf("second reasoning should be live & unfolded: live=%v folded=%v", second.live, second.Folded)
	}
	if got := second.thoughtLabel(); got != "Thinking" {
		t.Fatalf("second thoughtLabel() = %q, want %q", got, "Thinking")
	}
	if strings.Contains(first.text(), "second turn thought") {
		t.Fatalf("settled first reasoning absorbed second turn delta: %q", first.text())
	}
}

func TestTurnEndedWithoutKindTurnEndSettlesLiveReasoning(t *testing.T) {
	t.Run("normal_completion_settles_and_folds", func(t *testing.T) {
		a, _ := newTestApp()
		a.Theme = unicodeDark()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Dispatch(ActionEvent{
			SessionID: "S1",
			Event:     ui.Event{Kind: ui.KindReasoning, Text: "still thinking when turn ended"},
		})

		// End turn directly without emitting ui.KindTurnEnd.
		a.Dispatch(ActionTurnEnded{SessionID: "S1"})

		entries := v.Scroll.Entries()
		if len(entries) != 1 {
			t.Fatalf("got %d entries, want 1", len(entries))
		}
		if entries[0].live || !entries[0].Folded {
			t.Fatalf("live reasoning not settled on turnEnded: live=%v folded=%v", entries[0].live, entries[0].Folded)
		}
		frame := bufferString(drawAt(a, 100, 24))
		if strings.Contains(frame, "Thinking") {
			t.Fatalf("idle session still displays Thinking after turnEnded:\n%s", frame)
		}
	})

	t.Run("preserves_operator_explicitly_opened_fold", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		a.Dispatch(ActionEvent{
			SessionID: "S1",
			Event:     ui.Event{Kind: ui.KindReasoning, Text: "line1\nline2"},
		})
		v.Scroll.selected = 0
		v.Scroll.ToggleFold() // fold
		v.Scroll.ToggleFold() // open explicitly (sets foldSet=true, Folded=false)

		a.Dispatch(ActionTurnEnded{SessionID: "S1"})

		e := v.Scroll.Entries()[0]
		if e.live {
			t.Fatal("expected live=false after turnEnded")
		}
		if e.Folded {
			t.Fatal("settling on turnEnded must preserve operator-opened fold state (foldSet)")
		}
	})
}

func TestStreamRetriedDiscardsPartialReasoning(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true

	// Step 1: completed reasoning + tool call + result.
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "run check"})
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "step 1 completed thought"})
	s.Append(ui.Event{Kind: ui.KindToolStart, CallID: "t1", Tool: "read_file", Detail: "main.go"})
	s.Append(ui.Event{Kind: ui.KindToolResult, CallID: "t1", Tool: "read_file", Text: "ok"})

	// Sub-agent reasoning that must NOT be discarded by parent stream retry.
	s.Append(ui.Event{Kind: ui.KindReasoning, Agent: "helper", Text: "subagent completed thought"})

	// Step 2: partial reasoning (abandoned on mid-stream provider error).
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "abandoned partial thought"})

	// Emit session.StreamRetried through ui.Project.
	rawData, err := json.Marshal(session.StreamRetryData{
		Step:        2,
		Attempt:     1,
		Of:          2,
		TurnAttempt: 1,
		TurnOf:      4,
		Reason:      "unexpected EOF",
		DelayMS:     250,
	})
	if err != nil {
		t.Fatalf("marshal StreamRetryData: %v", err)
	}
	projected := ui.Project(session.Event{
		Seq:  10,
		Type: session.StreamRetried,
		At:   time.Now().UTC(),
		Data: rawData,
	})
	if len(projected) != 1 || !projected[0].DiscardsPartial {
		t.Fatalf("expected single projected notice with DiscardsPartial=true, got %#v", projected)
	}
	s.Append(projected[0])

	// Replacement step 2 reasoning.
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "retried clean thought"})

	entries := s.Entries()
	var step1, subagent, abandoned, retried, notice *Entry
	for _, e := range entries {
		switch {
		case e.Event.Kind == ui.KindReasoning && e.text() == "step 1 completed thought":
			step1 = e
		case e.Event.Kind == ui.KindReasoning && e.Event.Agent == "helper":
			subagent = e
		case e.Event.Kind == ui.KindReasoning && e.text() == "abandoned partial thought":
			abandoned = e
		case e.Event.Kind == ui.KindReasoning && e.text() == "retried clean thought":
			retried = e
		case e.Event.Kind == ui.KindNotice && e.Event.DiscardsPartial:
			notice = e
		}
	}
	if step1 == nil || subagent == nil || abandoned == nil || retried == nil || notice == nil {
		t.Fatalf("missing expected entries: step1=%v subagent=%v abandoned=%v retried=%v notice=%v",
			step1 != nil, subagent != nil, abandoned != nil, retried != nil, notice != nil)
	}
	if !abandoned.discarded || abandoned.live {
		t.Fatalf("abandoned partial thought should be discarded & settled: discarded=%v live=%v", abandoned.discarded, abandoned.live)
	}
	if abandoned.thoughtLabel() != "Thought (discarded)" {
		t.Fatalf("abandoned thoughtLabel() = %q, want %q", abandoned.thoughtLabel(), "Thought (discarded)")
	}
	if step1.discarded {
		t.Fatal("earlier completed step 1 reasoning must not be marked discarded")
	}
	if subagent.discarded {
		t.Fatal("subagent reasoning must not be marked discarded by parent stream retry")
	}
	if retried.discarded || !retried.live {
		t.Fatalf("retried reasoning should be live & non-discarded: discarded=%v live=%v", retried.discarded, retried.live)
	}

	// thoughtsOf must exclude the discarded partial thought.
	ts := thoughtsOf(entries)
	if len(ts) != 3 {
		t.Fatalf("thoughtsOf returned %d entries, want 3 (step1, subagent, retried)", len(ts))
	}
	for _, thEntry := range ts {
		if thEntry == abandoned {
			t.Fatal("thoughtsOf included discarded partial thought")
		}
	}

	// Work capsule before the retry notice must exclude the discarded partial thought from cap.thoughts.
	capStart, capEnd, ok := s.capsuleRange(1)
	if !ok {
		t.Fatal("expected work capsule covering step 1 + abandoned partial thought")
	}
	cap := buildWorkCapsule(entries, capStart, capEnd)
	if cap.thoughts != 2 {
		t.Fatalf("workCapsule.thoughts = %d, want 2 (step1 + subagent, excluding abandoned partial)", cap.thoughts)
	}

	// The retry KindNotice must remain visible in the rendered transcript.
	frame := strings.Join(frameOf(s, unicodeDark(), 100, 20), "\n")
	if !strings.Contains(frame, "discarded partial output") {
		t.Fatalf("retry notice not visible in transcript:\n%s", frame)
	}
}

func TestReasoningMarkdownRenderingAllSurfaces(t *testing.T) {
	th := unicodeDark()
	md := strings.Join([]string{
		"### Plan heading",
		"Check **important** logic in `entry.go`",
		"- First bullet item",
		"1. Numbered step with **emphasis**",
	}, "\n")

	assertCleanMarkdown := func(t *testing.T, surface, out string) {
		t.Helper()
		for _, raw := range []string{"###", "**", "`"} {
			if strings.Contains(out, raw) {
				t.Fatalf("%s leaked raw Markdown marker %q:\n%s", surface, raw, out)
			}
		}
		for _, want := range []string{"Plan heading", "important", "entry.go", "First bullet item", "Numbered step with emphasis"} {
			if !strings.Contains(out, want) {
				t.Fatalf("%s missing rendered content %q:\n%s", surface, want, out)
			}
		}
	}

	// 1. Live scrollback tail.
	e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
	e.Body.WriteString(md)
	assertCleanMarkdown(t, "live scrollback tail", strings.Join(rowsOf(e, th, 80), "\n"))

	// 2. Expanded settled scrollback.
	e.settle()
	e.Folded = false
	e.Invalidate()
	assertCleanMarkdown(t, "expanded settled scrollback", strings.Join(rowsOf(e, th, 80), "\n"))

	// 3. Inspector TabThink.
	ins := NewInspector()
	var thinkOut strings.Builder
	for _, l := range ins.cachedThinkLines(e, th, 80) {
		thinkOut.WriteString(l.Text())
		thinkOut.WriteByte('\n')
	}
	assertCleanMarkdown(t, "Inspector TabThink", thinkOut.String())

	// 4. liveThoughtPreview / liveThoughtStrip (step 2+ collapsed capsule).
	a, _ := newTestApp()
	a.Theme = th
	v := a.Current()
	v.Scroll.StackWork = true
	v.Inspector.Open = false
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "go"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file", Detail: "a.go"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolResult, CallID: "c1", Tool: "read_file", Text: "ok"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindReasoning, Text: "### Check **bold** and `code`"}})

	strip, ok := v.liveThoughtStrip(th, false, 80, 20)
	if !ok {
		t.Fatal("expected liveThoughtStrip to render on step 2+ collapsed capsule")
	}
	stripText := strip.Text()
	for _, raw := range []string{"###", "**", "`"} {
		if strings.Contains(stripText, raw) {
			t.Fatalf("liveThoughtStrip leaked raw Markdown marker %q: %q", raw, stripText)
		}
	}
	if !strings.Contains(stripText, "Check bold and code") {
		t.Fatalf("liveThoughtStrip = %q, want formatted text %q", stripText, "Check bold and code")
	}
}

// One block of thinking is one step, wherever an "omitted" arrives in it, and
// text that did come is never called omitted.
func TestOmittedStateNeverSplitsOrHidesAThought(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	omitted := ui.Event{Kind: ui.KindReasoning, ReasoningState: ui.ReasoningOmitted}
	text := func(s string) ui.Event { return ui.Event{Kind: ui.KindReasoning, Text: s} }
	started := ui.Event{Kind: ui.KindReasoning, ReasoningState: ui.ReasoningStarted}
	for _, tc := range []struct {
		name   string
		events []ui.Event
		want   string
	}{
		{"after the text", []ui.Event{started, text("Checking "), text("the diff."), omitted}, "Checking the diff."},
		{"between two pieces", []ui.Event{started, text("Checking "), omitted, text("the diff.")}, "Checking the diff."},
		{"before the text", []ui.Event{started, omitted, text("Checking the diff.")}, "Checking the diff."},
		{"text without a start", []ui.Event{text("Checking the diff."), omitted}, "Checking the diff."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScrollback()
			for i, ev := range tc.events {
				ev.At = t0.Add(time.Duration(i) * time.Second)
				s.Append(ev)
			}
			s.Append(ui.Event{Kind: ui.KindText, At: t0.Add(9 * time.Second), Text: "Done."})
			thoughts := thoughtsOf(s.Entries())
			if len(thoughts) != 1 || thoughts[0].text() != tc.want || thoughtPlaceholder(thoughts[0]) != "" {
				t.Fatalf("thoughts = %d, want one step %q", len(thoughts), tc.want)
			}
		})
	}
}

// A block that was cut off, by an error or by the user, is not one the provider
// left empty.
func TestInterruptedThinkingIsNotCalledOmitted(t *testing.T) {
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindReasoning, ReasoningState: ui.ReasoningStarted})
	s.Append(ui.Event{Kind: ui.KindTurnEnd})
	if got := thoughtPlaceholder(s.Entries()[0]); got == "" || strings.Contains(got, "omitted") {
		t.Errorf("placeholder = %q, want one that does not blame the provider", got)
	}
}

// Rows of other work can come between a block's start and what it held. The
// thought is still one step, and what is said about it stays true.
func TestThoughtInterruptedByAnotherRowStaysOneStep(t *testing.T) {
	started := ui.Event{Kind: ui.KindReasoning, ReasoningState: ui.ReasoningStarted}
	omitted := ui.Event{Kind: ui.KindReasoning, ReasoningState: ui.ReasoningOmitted}
	notice := ui.Event{Kind: ui.KindNotice, Text: "index refreshed"}
	helper := ui.Event{Kind: ui.KindToolStart, Agent: "helper", CallID: "c", Tool: "read_file"}
	text := func(s string) ui.Event { return ui.Event{Kind: ui.KindReasoning, Text: s} }
	for _, tc := range []struct {
		name        string
		events      []ui.Event
		text        string
		placeholder string
	}{
		{"nothing came", []ui.Event{started, notice, omitted}, "", "Thinking trace omitted by provider."},
		{"nothing came, a helper worked", []ui.Event{started, helper, notice, omitted}, "", "Thinking trace omitted by provider."},
		{"the text came after", []ui.Event{started, notice, text("Checking the diff.")}, "Checking the diff.", ""},
		{"an omitted after the text", []ui.Event{started, text("Checking the diff."), notice, omitted}, "Checking the diff.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScrollback()
			s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "go"})
			for _, ev := range tc.events {
				s.Append(ev)
			}
			s.Append(ui.Event{Kind: ui.KindText, Text: "Done."})
			thoughts := thoughtsOf(s.Entries())
			if len(thoughts) != 1 {
				t.Fatalf("steps = %d, want 1", len(thoughts))
			}
			if got := thoughts[0]; got.text() != tc.text || thoughtPlaceholder(got) != tc.placeholder {
				t.Errorf("step = %q / %q, want %q / %q", got.text(), thoughtPlaceholder(got), tc.text, tc.placeholder)
			}
		})
	}

	// An earlier turn's thought that was cut off is not this one.
	s := NewScrollback()
	s.Append(started)
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "again"})
	s.Append(omitted)
	if got := thoughtPlaceholder(s.Entries()[0]); strings.Contains(got, "omitted") {
		t.Errorf("an earlier turn's thought became %q", got)
	}
}
