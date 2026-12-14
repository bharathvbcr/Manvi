package tui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// The transcript has no line for the NDJSON-only kinds. Left to the default
// path each would become an entry with nothing to draw — a blank row in the
// scrollback for every step of every turn. KindStepUsage updates live status
// counters during a turn without adding a transcript row and is reconciled
// against the closing KindUsage without double-counting.
func TestTheTranscriptDropsWireOnlyKinds(t *testing.T) {
	events := []ui.Event{
		{Kind: ui.KindStepUsage, InputTokens: 10, OutputTokens: 2, Degraded: []string{"step_check"}, Weakened: []string{"step_flag"}},
		{Kind: ui.KindVerifyReport, Verdict: "failed", Findings: []string{"boom"}, Degraded: []string{"verify_check"}},
		{Kind: ui.KindDiagnostic, Type: "system/prompt_assembled", Data: json.RawMessage(`{}`), Weakened: []string{"diag_flag"}},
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
	if v.Status.InputTokens != 10 || v.Status.OutputTokens != 2 {
		t.Errorf("status totals after step.usage = %d in / %d out, want 10 in / 2 out",
			v.Status.InputTokens, v.Status.OutputTokens)
	}
	if !v.lastActivity.IsZero() {
		t.Errorf("lastActivity = %v, want zero for wire-only events", v.lastActivity)
	}
	if len(v.Status.Degraded) != 0 || len(v.Status.Weakened) != 0 {
		t.Errorf("wire-only events mutated qualifications: degraded=%v weakened=%v", v.Status.Degraded, v.Status.Weakened)
	}

	// Reconciling with the closing turn.usage must not double-count the step.
	v.Apply(ui.Event{Kind: ui.KindUsage, InputTokens: 10, OutputTokens: 2})
	if v.Status.InputTokens != 10 || v.Status.OutputTokens != 2 {
		t.Errorf("status totals after turn.usage = %d in / %d out, want 10 in / 2 out (no double-counting)",
			v.Status.InputTokens, v.Status.OutputTokens)
	}

	// A kind the transcript does show still gets its entry.
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "hello"})
	if s.Len() != 1 {
		t.Errorf("a notice produced %d entries, want 1", s.Len())
	}
}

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

			if v.Scroll.Len() != 0 {
				t.Errorf("scrollback len = %d, want 0 for wire-only diagnostic", v.Scroll.Len())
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
