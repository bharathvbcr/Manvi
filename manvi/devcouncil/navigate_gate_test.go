package devcouncil

import (
	"context"
	"strings"
	"testing"
)

// graph_context answers from devmap's edges and notes for each file asked
// about, which quote text from that file. A path the read gate refuses is not
// asked about: no devmap process runs for it and nothing devmap knows of it is
// shown.
func TestGraphContextAppliesTheReadGateToItsInputs(t *testing.T) {
	reg, calls := stubDevmap(t, stubHealthy, 0)
	res := reg.graphContext(context.Background(), callOf(t, map[string][]string{"files": {".env", "pkg/ok.go"}}))
	if res.IsError {
		t.Fatalf("graph_context failed: %s", res.Text)
	}
	if strings.Contains(res.Text, "dep-of-.env") {
		t.Errorf("devmap's answer for a refused file reached the model: %s", res.Text)
	}
	if !strings.Contains(res.Text, "withheld") {
		t.Errorf("the refusal is not marked: %s", res.Text)
	}
	if !strings.Contains(res.Text, "dep-of-pkg/ok.go") {
		t.Errorf("a readable file lost its answer: %s", res.Text)
	}
	if got := spawns(calls(), "deps"); got != 1 {
		t.Errorf("devmap deps ran %d times, want 1 (the readable file only)", got)
	}
}

// payload deduplicates degraded notes and marks answer_is_partial.
func TestPayloadDeduplicatesDegradedNotes(t *testing.T) {
	res := payload(map[string]any{}, []string{"note A", "note A", "note B"}, false)
	if len(res.Degraded) != 2 || res.Degraded[0] != "note A" || res.Degraded[1] != "note B" {
		t.Fatalf("unexpected degraded notes: %v", res.Degraded)
	}
	if !strings.Contains(res.Text, `"answer_is_partial": true`) {
		t.Errorf("expected answer_is_partial in payload: %s", res.Text)
	}
	if got := DevmapNoteText([]byte(`"stopped at depth 2"`)); got != "stopped at depth 2" {
		t.Errorf("DevmapNoteText = %q, want %q", got, "stopped at depth 2")
	}
	if got := DevmapNoteText([]byte(`null`)); got != "" {
		t.Errorf("DevmapNoteText(null) = %q, want empty", got)
	}
}
