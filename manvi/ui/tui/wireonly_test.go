package tui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// The transcript has no line for the NDJSON-only kinds. Left to the default
// path each would become an entry with nothing to draw — a blank row in the
// scrollback for every step of every turn — and a step.usage must not be added
// to the status bar's totals either, because turn.usage already is.
func TestTheTranscriptDropsWireOnlyKinds(t *testing.T) {
	events := []ui.Event{
		{Kind: ui.KindStepUsage, InputTokens: 10, OutputTokens: 2},
		{Kind: ui.KindVerifyReport, Verdict: "failed", Findings: []string{"boom"}},
		{Kind: ui.KindDiagnostic, Type: "context/overflow", Data: json.RawMessage(`{}`)},
	}

	s := NewScrollback()
	for _, e := range events {
		s.Append(e)
	}
	if s.Len() != 0 {
		t.Errorf("the scrollback holds %d entries for wire-only events, want none", s.Len())
	}

	v := NewAgentView("t", "s")
	for _, e := range events {
		v.Apply(e)
	}
	if v.Scroll.Len() != 0 {
		t.Errorf("the agent view holds %d entries for wire-only events, want none", v.Scroll.Len())
	}
	if v.Status.InputTokens != 0 || v.Status.OutputTokens != 0 {
		t.Errorf("status totals = %d in / %d out; step.usage must not be summed beside turn.usage",
			v.Status.InputTokens, v.Status.OutputTokens)
	}

	// A kind the transcript does show still gets its entry.
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "hello"})
	if s.Len() != 1 {
		t.Errorf("a notice produced %d entries, want 1", s.Len())
	}
}

// Compaction reaches the view through ui.Project: the session record becomes a
// wire-only diagnostic and a KindStatus beside it. The status sets the
// compaction phase and refreshes activity; the diagnostic adds nothing.
func TestCompactionDiagnosticsUpdatePhaseAndActivityWithoutTranscriptLine(t *testing.T) {
	for _, evType := range []string{"context/tool_result_compacted", "context/overflow"} {
		t.Run(evType, func(t *testing.T) {
			v := NewAgentView("t", "s")
			v.SetBusy(true, "working")
			stale := v.lastActivity.Add(-25 * time.Second)
			v.lastActivity = stale

			v.Apply(ui.Event{
				Kind: ui.KindDiagnostic,
				Type: evType,
				Data: json.RawMessage(`{}`),
			})
			if v.phase != phaseWorking || !v.lastActivity.Equal(stale) {
				t.Errorf("a compaction diagnostic alone changed the view: phase %q, lastActivity %v", v.phase, v.lastActivity)
			}
			v.Apply(ui.Event{Kind: ui.KindStatus, Phase: "compacting", Text: "compacting context"})

			if v.Scroll.Len() != 0 {
				t.Errorf("scrollback len = %d, want 0 for wire-only diagnostic and status", v.Scroll.Len())
			}
			if v.phase != phaseCompacting {
				t.Errorf("phase = %q, want %q", v.phase, phaseCompacting)
			}
			if !v.lastActivity.After(stale) {
				t.Errorf("lastActivity = %v, want refreshed after %v", v.lastActivity, stale)
			}
			if got := v.activity(); got != phaseCompacting {
				t.Errorf("activity() = %q, want %q", got, phaseCompacting)
			}
		})
	}

	// Non-compaction diagnostics remain completely ignored.
	v := NewAgentView("t", "s")
	v.SetBusy(true, "working")
	stale := v.lastActivity.Add(-25 * time.Second)
	v.lastActivity = stale
	v.Apply(ui.Event{
		Kind: ui.KindDiagnostic,
		Type: "system/prompt_assembled",
		Data: json.RawMessage(`{}`),
	})
	if v.Scroll.Len() != 0 {
		t.Errorf("scrollback len = %d, want 0", v.Scroll.Len())
	}
	if v.phase != phaseWorking {
		t.Errorf("phase = %q, want %q", v.phase, phaseWorking)
	}
	if !v.lastActivity.Equal(stale) {
		t.Errorf("lastActivity changed on non-compaction diagnostic: got %v, want %v", v.lastActivity, stale)
	}
}
