package tui

import (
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
