package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// UnknownKinds is the only evidence that a settled turn is shorter than the
// stream. It has to survive the merge across steps and reach the Outcome and
// the evidence trail, or the report exists and nobody can read it.
func TestOpenB31SettleMergeDecodingKeepsUnknownKinds(t *testing.T) {
	got := mergeDecoding(llm.DecodingReport{}, llm.DecodingReport{UnknownKinds: []string{"mystery_block"}, UnknownKindsMore: 3})
	if len(got.UnknownKinds) != 1 || got.UnknownKinds[0] != "mystery_block" || got.UnknownKindsMore != 3 {
		t.Fatalf("mergeDecoding dropped the unknown-kind report: %+v", got)
	}
	got = mergeDecoding(llm.DecodingReport{UnknownKinds: []string{"a"}}, llm.DecodingReport{UnknownKinds: []string{"b"}})
	if len(got.UnknownKinds) != 2 {
		t.Fatalf("a later step's unknown kinds erased an earlier step's: %+v", got)
	}
	// Duplicates across steps stay distinct, and exceeding maxUnknownKinds (16)
	// spills into UnknownKindsMore while summing any pre-existing overflow.
	var step1, step2 llm.DecodingReport
	for i := 0; i < 12; i++ {
		step1.NoteUnknown(fmt.Sprintf("kind_%02d", i))
	}
	step1.UnknownKindsMore = 1
	step2.NoteUnknown("kind_00") // duplicate of step 1
	for i := 12; i < 20; i++ {
		step2.NoteUnknown(fmt.Sprintf("kind_%02d", i))
	}
	step2.UnknownKindsMore = 2
	merged := mergeDecoding(step1, step2)
	if len(merged.UnknownKinds) != 16 || merged.UnknownKindsMore != 7 {
		t.Fatalf("merged bounded unknown kinds = len:%d more:%d, want len:16 more:7 (%+v)",
			len(merged.UnknownKinds), merged.UnknownKindsMore, merged)
	}
}

func TestOpenB31SettleLoopReportsUnknownKindsOnTheOutcomeAndLog(t *testing.T) {
	turn := textTurn("done")
	turn.Decoding = llm.DecodingReport{UnknownKinds: []string{"mystery_block"}, UnknownKindsMore: 2}
	h := build(t, []replay.Turn{turn}, nil)
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Decoding.UnknownKinds) != 1 || out.Decoding.UnknownKinds[0] != "mystery_block" || out.Decoding.UnknownKindsMore != 2 {
		t.Errorf("Outcome.Decoding = %+v; the unknown type was reported by the adapter and lost by the loop", out.Decoding)
	}
	var logged int
	for _, e := range h.log.Events() {
		if e.Type == session.DecodingCompensated {
			logged++
			var data session.DecodingData
			if err := json.Unmarshal(e.Data, &data); err != nil {
				t.Fatalf("unmarshal DecodingCompensated: %v", err)
			}
			if len(data.UnknownKinds) != 1 || data.UnknownKinds[0] != "mystery_block" || data.UnknownKindsMore != 2 {
				t.Errorf("logged DecodingData = %+v, want UnknownKinds=[mystery_block] UnknownKindsMore=2 (raw: %s)", data, e.Data)
			}
		}
	}
	if logged == 0 {
		t.Fatal("no DecodingCompensated event at all")
	}
}
