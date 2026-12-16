package agent

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

// A request sent unconstrained while the constrained-decoding experiment was
// on is reported once per adapter, so the turn has to keep that reason across
// later clean steps and carry it to the Outcome.
func TestConstrainedToolsSkippedSurvivesTheTurn(t *testing.T) {
	got := mergeDecoding(llm.DecodingReport{}, llm.DecodingReport{ConstrainedToolsSkipped: "first"})
	got = mergeDecoding(got, llm.DecodingReport{ConstrainedToolsSkipped: "second"})
	if got.ConstrainedToolsSkipped != "first" {
		t.Fatalf("mergeDecoding kept %q, want the first reason", got.ConstrainedToolsSkipped)
	}

	turn := textTurn("done")
	turn.Decoding = llm.DecodingReport{ConstrainedToolsSkipped: "constrained decoding unsupported on vLLM"}
	h := build(t, []replay.Turn{turn}, nil)
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Decoding.ConstrainedToolsSkipped != "constrained decoding unsupported on vLLM" {
		t.Fatalf("Outcome.Decoding.ConstrainedToolsSkipped = %q", out.Decoding.ConstrainedToolsSkipped)
	}
}
