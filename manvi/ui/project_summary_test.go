package ui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/session"
)

// TestAnAutomaticSummaryIsSaidInTheTranscript: nobody asked for it, and from
// then on the model works from the summary. One the operator asked for is
// reported by the command, not twice.
func TestAnAutomaticSummaryIsSaidInTheTranscript(t *testing.T) {
	notices := func(auto bool) []string {
		raw, err := json.Marshal(session.EvictionData{
			FromSeq: 1, ThroughSeq: 9, OmittedMessages: 42, Notice: "s", Summary: true, Auto: auto,
			BeforeTokens: 90000, AfterTokens: 1500,
		})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range Project(session.Event{Seq: 10, Type: session.HistoryEvicted, Data: raw}) {
			if e.Kind == KindNotice {
				out = append(out, e.Text)
			}
		}
		return out
	}
	if got := notices(false); len(got) != 0 {
		t.Errorf("a requested summary was announced: %q", got)
	}
	got := notices(true)
	if len(got) != 1 {
		t.Fatalf("notices = %q, want one", got)
	}
	for _, want := range []string{"automatically", "42", "90000", "1500"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("notice %q lacks %q", got[0], want)
		}
	}
}

// TestASummaryStepShowsItIsCompacting: the request streams nothing, so without
// this the screen sits on "working" for as long as the summary takes.
func TestASummaryStepShowsItIsCompacting(t *testing.T) {
	step := func(raw string) []Event {
		return Project(session.Event{Seq: 1, Type: session.StepStart, Data: json.RawMessage(raw)})
	}
	if got := step(`{"summarizing":true}`); len(got) != 1 || got[0].Kind != KindStatus || got[0].Phase != "compacting" {
		t.Errorf("summary step projected %+v", got)
	}
	for _, raw := range []string{"", "null", "{}"} {
		if got := step(raw); len(got) != 0 {
			t.Errorf("ordinary step %q projected %+v", raw, got)
		}
	}
}
