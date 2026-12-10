package session

import (
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A log written before step/end carried a payload, and one written after, are
// the same kind of log: both restore, both derive the same history, and the
// payload survives a save and a load. Jarvis links this package and reads
// whatever is on disk, so the old shape is not allowed to stop working.
func TestStepEndWithAndWithoutPayloadBothRestore(t *testing.T) {
	log := NewLog()
	streamedTurn(t, log, "old", 1) // step/end with no payload, as old logs have it
	mustAppend(t, log, TurnStart, nil)
	mustAppend(t, log, UserMessage, MessageData{Message: user("new")})
	mustAppend(t, log, StepStart, nil)
	mustAppend(t, log, AssistantMessage, MessageData{Message: assistant("answer to new")})
	want := StepEndData{
		Usage:       llm.Usage{InputTokens: 12, OutputTokens: 3, CacheReadTokens: 4},
		CostNanoUSD: 99, Priced: true,
	}
	mustAppend(t, log, StepEnd, want)
	mustAppend(t, log, TurnEnd, nil)

	store := NewStore(t.TempDir())
	id := newID(t)
	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if derived(t, loaded) != derived(t, log) {
		t.Fatal("the restored log derives different messages than the in-memory one")
	}

	var payloads, bare int
	for _, e := range loaded.Events() {
		if e.Type != StepEnd {
			continue
		}
		if len(e.Data) == 0 {
			bare++
			continue
		}
		var got StepEndData
		if err := json.Unmarshal(e.Data, &got); err != nil {
			t.Fatalf("step/end payload does not decode: %v", err)
		}
		if got != want {
			t.Errorf("step/end payload = %+v, want %+v", got, want)
		}
		payloads++
	}
	if payloads != 1 || bare != 1 {
		t.Errorf("restored %d payloaded and %d bare step/end events, want 1 and 1", payloads, bare)
	}
}

// TestLegacyStepEndJSONWithoutPartialDecodesCleanly verifies that older
// step/end JSON payloads written before the partial field existed decode
// cleanly with Partial set to false, and that partial records round-trip.
func TestLegacyStepEndJSONWithoutPartialDecodesCleanly(t *testing.T) {
	legacy := []byte(`{"usage":{"input_tokens":10,"output_tokens":5,"cache_read_tokens":2},"cost_nano_usd":42,"priced":true}`)
	var got StepEndData
	if err := json.Unmarshal(legacy, &got); err != nil {
		t.Fatalf("legacy step/end JSON failed to decode: %v", err)
	}
	want := StepEndData{
		Usage:       llm.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 2},
		CostNanoUSD: 42,
		Priced:      true,
		Partial:     false,
	}
	if got != want {
		t.Fatalf("decoded legacy step/end = %+v, want %+v", got, want)
	}

	partial := StepEndData{
		Usage:       llm.Usage{InputTokens: 100},
		CostNanoUSD: 300,
		Priced:      true,
		Partial:     true,
	}
	raw, err := json.Marshal(partial)
	if err != nil {
		t.Fatalf("marshal partial step/end: %v", err)
	}
	var roundTripped StepEndData
	if err := json.Unmarshal(raw, &roundTripped); err != nil {
		t.Fatalf("unmarshal partial step/end: %v", err)
	}
	if roundTripped != partial {
		t.Fatalf("round-tripped partial step/end = %+v, want %+v", roundTripped, partial)
	}
}
