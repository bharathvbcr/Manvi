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

	store := newTestStore(t, t.TempDir())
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

func TestCalibrationSamplesMatchingRunAndRoundTrip(t *testing.T) {
	log := NewLog()
	appendStepEnd := func(d StepEndData) {
		mustAppend(t, log, TurnStart, nil)
		mustAppend(t, log, UserMessage, MessageData{Message: user("u")})
		mustAppend(t, log, StepStart, nil)
		mustAppend(t, log, AssistantMessage, MessageData{Message: assistant("a")})
		mustAppend(t, log, StepEnd, d)
		mustAppend(t, log, TurnEnd, nil)
	}

	appendStepEnd(StepEndData{
		Usage:                llm.Usage{InputTokens: 650, OutputTokens: 20},
		EstimatedInputTokens: 1000,
		Provider:             "local",
		Model:                "qwen3",
	})
	// Failed step with NoResponse must not reset prior samples.
	appendStepEnd(StepEndData{NoResponse: true})
	// Missing estimate or input tokens must be skipped without resetting.
	appendStepEnd(StepEndData{
		Usage:                llm.Usage{InputTokens: 0},
		EstimatedInputTokens: 1500,
		Provider:             "local",
		Model:                "qwen3",
	})
	appendStepEnd(StepEndData{
		Usage:                llm.Usage{InputTokens: 1300, OutputTokens: 30},
		EstimatedInputTokens: 2000,
		Provider:             "local",
		Model:                "qwen3",
	})

	want := []CalibrationSample{
		{Estimated: 1000, Actual: 650},
		{Estimated: 2000, Actual: 1300},
	}
	got, err := log.CalibrationSamples("local", "qwen3")
	if err != nil {
		t.Fatalf("CalibrationSamples: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d samples (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("sample[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Verify Store.Save / Store.Load round trip preserves calibration samples.
	store := newTestStore(t, t.TempDir())
	id := newID(t)
	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	restored, err := loaded.CalibrationSamples("local", "qwen3")
	if err != nil {
		t.Fatalf("restored CalibrationSamples: %v", err)
	}
	if len(restored) != len(want) {
		t.Fatalf("restored %d samples (%+v), want %d (%+v)", len(restored), restored, len(want), want)
	}
	for i := range want {
		if restored[i] != want[i] {
			t.Errorf("restored sample[%d] = %+v, want %+v", i, restored[i], want[i])
		}
	}
}

func TestCalibrationSamplesResetsOnModelOrProviderSwitch(t *testing.T) {
	log := NewLog()
	record := func(provider, model string, est, actual int) {
		mustAppend(t, log, StepStart, nil)
		mustAppend(t, log, StepEnd, StepEndData{
			Usage:                llm.Usage{InputTokens: actual},
			EstimatedInputTokens: est,
			Provider:             provider,
			Model:                model,
		})
	}

	record("local", "model-a", 1000, 650)
	record("local", "model-b", 1200, 1100)
	record("local", "model-a", 2000, 1300)

	// Only the trailing contiguous run for ("local", "model-a") should be returned.
	got, err := log.CalibrationSamples("local", "model-a")
	if err != nil {
		t.Fatalf("CalibrationSamples(model-a): %v", err)
	}
	if len(got) != 1 || got[0] != (CalibrationSample{Estimated: 2000, Actual: 1300}) {
		t.Fatalf("got %+v, want single trailing sample {2000 1300}", got)
	}

	// Querying an older model or different provider returns empty.
	if got, err := log.CalibrationSamples("local", "model-b"); err != nil || len(got) != 0 {
		t.Fatalf("CalibrationSamples(model-b) = (%+v, %v), want empty", got, err)
	}
	if got, err := log.CalibrationSamples("other", "model-a"); err != nil || len(got) != 0 {
		t.Fatalf("CalibrationSamples(other/model-a) = (%+v, %v), want empty", got, err)
	}
}

func TestCalibrationSamplesLegacyAndNilLog(t *testing.T) {
	var nilLog *Log
	if got, err := nilLog.CalibrationSamples("local", "qwen3"); err != nil || len(got) != 0 {
		t.Fatalf("nil log CalibrationSamples = (%+v, %v), want (nil, nil)", got, err)
	}

	log := NewLog()
	streamedTurn(t, log, "bare", 1) // bare step/end with nil payload
	mustAppend(t, log, TurnStart, nil)
	mustAppend(t, log, UserMessage, MessageData{Message: user("legacy")})
	mustAppend(t, log, StepStart, nil)
	mustAppend(t, log, AssistantMessage, MessageData{Message: assistant("answer")})
	// Legacy payload without EstimatedInputTokens, Provider, or Model.
	mustAppend(t, log, StepEnd, StepEndData{
		Usage:       llm.Usage{InputTokens: 500, OutputTokens: 20},
		CostNanoUSD: 42,
		Priced:      true,
	})
	mustAppend(t, log, TurnEnd, nil)

	got, err := log.CalibrationSamples("local", "qwen3")
	if err != nil {
		t.Fatalf("CalibrationSamples on legacy log: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("legacy log produced %d samples (%+v), want 0", len(got), got)
	}
}

func TestCalibrationSamplesRejectsCorruptPayload(t *testing.T) {
	log := NewLog()
	mustAppend(t, log, StepStart, nil)
	mustAppend(t, log, StepEnd, json.RawMessage(`{"usage":"not-an-object"}`))

	if _, err := log.CalibrationSamples("local", "qwen3"); err == nil {
		t.Fatal("expected error decoding corrupt step/end payload, got nil")
	}
}
