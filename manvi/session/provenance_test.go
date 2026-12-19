package session

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func provenanceDropsInLog(t *testing.T, log *Log) (events int, drops []llm.Drop) {
	t.Helper()
	for _, e := range log.Events() {
		if e.Type != ProvenanceDropped {
			continue
		}
		var data DropData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatalf("unmarshal event %d: %v", e.Seq, err)
		}
		if data.Reason != "" {
			continue
		}
		events++
		drops = append(drops, data.Drops...)
	}
	return events, drops
}

func localDrop(idx int) llm.Drop {
	return llm.Drop{
		MessageIndex: idx,
		FromProvider: "local",
		FromModel:    "qwen3",
		ToProvider:   "local",
		ToModel:      "qwen3",
		Blocks:       []string{"reasoning"},
	}
}

func TestProvenanceDropsDeduplicateGrowingSlices(t *testing.T) {
	log := NewLog()
	var growing []llm.Drop
	for step := 1; step <= 40; step++ {
		if err := log.RecordProvenanceDrops(growing); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		growing = append(growing, localDrop(step*2-1))
	}

	evCount, allDrops := provenanceDropsInLog(t, log)
	if evCount != 39 {
		t.Fatalf("events = %d, want 39", evCount)
	}
	if len(allDrops) != 39 {
		t.Fatalf("total persisted drops = %d, want 39 (linear, not 780 quadratic)", len(allDrops))
	}
	for i, d := range allDrops {
		wantIdx := (i+1)*2 - 1
		if d.MessageIndex != wantIdx {
			t.Errorf("drop[%d].MessageIndex = %d, want %d", i, d.MessageIndex, wantIdx)
		}
	}

	// Repeating the exact same full slice appends zero new events.
	before := len(log.Events())
	if err := log.RecordProvenanceDrops(growing[:39]); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if got := len(log.Events()); got != before {
		t.Fatalf("repeat appended %d event(s), want 0", got-before)
	}
}

func TestProvenanceDropsDeduplicateWithinSingleBatch(t *testing.T) {
	log := NewLog()
	d := localDrop(1)
	if err := log.RecordProvenanceDrops([]llm.Drop{d, d}); err != nil {
		t.Fatalf("record: %v", err)
	}
	evCount, allDrops := provenanceDropsInLog(t, log)
	if evCount != 1 || len(allDrops) != 1 {
		t.Fatalf("events=%d drops=%d, want 1 and 1", evCount, len(allDrops))
	}
}

func TestProvenanceDropsRestoreLogSkipsDuplicatesOnSameTarget(t *testing.T) {
	log := NewLog()
	drops := []llm.Drop{localDrop(1), localDrop(3), localDrop(5)}
	if err := log.RecordProvenanceDrops(drops); err != nil {
		t.Fatalf("record: %v", err)
	}

	restored, err := RestoreLog(log.Events())
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	before := len(restored.Events())
	if err := restored.RecordProvenanceDrops(drops); err != nil {
		t.Fatalf("record after restore: %v", err)
	}
	if got := len(restored.Events()); got != before {
		t.Fatalf("restored log appended %d duplicate event(s), want 0", got-before)
	}

	// Adding one new message index records only that delta.
	withNew := append(drops, localDrop(7))
	if err := restored.RecordProvenanceDrops(withNew); err != nil {
		t.Fatalf("record delta after restore: %v", err)
	}
	evCount, allDrops := provenanceDropsInLog(t, restored)
	if evCount != 2 || len(allDrops) != 4 {
		t.Fatalf("events=%d drops=%d, want 2 and 4", evCount, len(allDrops))
	}
}

func TestProvenanceDropsCrossTargetSwitchRecordedOnce(t *testing.T) {
	log := NewLog()
	sameTarget := []llm.Drop{localDrop(1), localDrop(3)}
	if err := log.RecordProvenanceDrops(sameTarget); err != nil {
		t.Fatalf("same target: %v", err)
	}

	// Switch target to anthropic/claude-sonnet: genuine handoff drops must be recorded once.
	handoff := []llm.Drop{
		{
			MessageIndex: 1,
			FromProvider: "local", FromModel: "qwen3",
			ToProvider: "anthropic", ToModel: "claude-sonnet",
			Blocks: []string{"reasoning"},
		},
		{
			MessageIndex: 3,
			FromProvider: "local", FromModel: "qwen3",
			ToProvider: "anthropic", ToModel: "claude-sonnet",
			Blocks: []string{"reasoning"},
		},
	}
	if err := log.RecordProvenanceDrops(handoff); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	evCount, allDrops := provenanceDropsInLog(t, log)
	if evCount != 2 || len(allDrops) != 4 {
		t.Fatalf("after handoff: events=%d drops=%d, want 2 and 4", evCount, len(allDrops))
	}

	// Later steps on the new target do not repeat the handoff drops.
	before := len(log.Events())
	if err := log.RecordProvenanceDrops(handoff); err != nil {
		t.Fatalf("handoff repeat: %v", err)
	}
	if got := len(log.Events()); got != before {
		t.Fatalf("handoff repeat appended %d event(s), want 0", got-before)
	}

	// Switching only ToModel also produces new keys once.
	modelSwitch := []llm.Drop{
		{
			MessageIndex: 1,
			FromProvider: "local", FromModel: "qwen3",
			ToProvider: "anthropic", ToModel: "claude-opus",
			Blocks: []string{"reasoning"},
		},
	}
	if err := log.RecordProvenanceDrops(modelSwitch); err != nil {
		t.Fatalf("model switch: %v", err)
	}
	if err := log.RecordProvenanceDrops(modelSwitch); err != nil {
		t.Fatalf("model switch repeat: %v", err)
	}
	evCount, allDrops = provenanceDropsInLog(t, log)
	if evCount != 3 || len(allDrops) != 5 {
		t.Fatalf("after model switch: events=%d drops=%d, want 3 and 5", evCount, len(allDrops))
	}
}

func TestProvenanceDropsDoNotCollideWithRecordStale(t *testing.T) {
	log := NewLog()
	staleDrops := []StaleDrop{
		{MessageIndex: 1, Blocks: 1, Reason: DropReasonRetentionTrim},
		{MessageIndex: 3, Blocks: 1, Reason: DropReasonHistoryEdit},
	}
	if err := log.RecordStale(staleDrops, "local", "qwen3"); err != nil {
		t.Fatalf("RecordStale: %v", err)
	}

	// Empty-reason provenance drops at the exact same message indexes and
	// provider/model must NOT be suppressed by RecordStale events.
	provDrops := []llm.Drop{localDrop(1), localDrop(3)}
	if err := log.RecordProvenanceDrops(provDrops); err != nil {
		t.Fatalf("RecordProvenanceDrops: %v", err)
	}

	evCount, allDrops := provenanceDropsInLog(t, log)
	if evCount != 1 || len(allDrops) != 2 {
		t.Fatalf("empty-reason provenance events=%d drops=%d, want 1 and 2", evCount, len(allDrops))
	}

	// Conversely, RecordStale must still see its own records and not be affected.
	before := len(log.Events())
	if err := log.RecordStale(staleDrops, "local", "qwen3"); err != nil {
		t.Fatalf("RecordStale repeat: %v", err)
	}
	if got := len(log.Events()); got != before {
		t.Fatalf("RecordStale repeat appended %d event(s), want 0", got-before)
	}
}

func TestProvenanceDropsDistinguishEmptiedReplayStateAndBlocks(t *testing.T) {
	log := NewLog()
	base := localDrop(1)
	emptied := base
	emptied.Emptied = true
	emptiedMerged := emptied
	emptiedMerged.MergedAdjacentUser = true
	withReplay := base
	withReplay.ReplayState = true
	twoBlocks := base
	twoBlocks.Blocks = []string{"reasoning", "reasoning"}

	for i, d := range []llm.Drop{base, emptied, emptiedMerged, withReplay, twoBlocks} {
		if err := log.RecordProvenanceDrops([]llm.Drop{d}); err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
	}
	evCount, allDrops := provenanceDropsInLog(t, log)
	if evCount != 5 || len(allDrops) != 5 {
		t.Fatalf("events=%d drops=%d, want 5 distinct records", evCount, len(allDrops))
	}
}

func TestProvenanceDropsResetBoundaryAfterCarriedWireFrame(t *testing.T) {
	// Simulate a trimmed file where Store.Save prepended a carried WireFrame
	// with Through = 8 (the last surviving event's Seq) over surviving pre-trim
	// events (Seq 6..8).
	carriedData, err := json.Marshal(FrameData{
		System:  "sys",
		Why:     WhyCarried,
		Through: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	preTrimDropData, err := json.Marshal(DropData{
		Drops: []llm.Drop{localDrop(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	events := []Event{
		{Seq: 5, Type: WireFrame, Turn: 1, Data: carriedData},
		{Seq: 8, Type: ProvenanceDropped, Turn: 2, Data: preTrimDropData},
	}

	log, err := RestoreLog(events)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	// Pre-trim drop at Seq 8 (<= Through 8) must not suppress post-trim
	// MessageIndex 1 after resume.
	if err := log.RecordProvenanceDrops([]llm.Drop{localDrop(1)}); err != nil {
		t.Fatalf("post-trim record: %v", err)
	}
	if len(log.Events()) != 3 {
		t.Fatalf("len(events) = %d, want 3 (post-trim drop recorded once)", len(log.Events()))
	}

	// A second call on the resumed log must be deduplicated (Seq 9 > Through 8).
	if err := log.RecordProvenanceDrops([]llm.Drop{localDrop(1)}); err != nil {
		t.Fatalf("post-trim repeat: %v", err)
	}
	if len(log.Events()) != 3 {
		t.Fatalf("len(events) = %d, want 3 (no duplicate after post-trim record)", len(log.Events()))
	}
}

func TestProvenanceDropsPersistence350StepsStaysUnderDefaultMaxBytes(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(UserMessage, MessageData{Message: llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "implement feature"}},
	}}); err != nil {
		t.Fatal(err)
	}

	const steps = 350
	var drops []llm.Drop
	for step := 1; step <= steps; step++ {
		if _, err := log.Append(StepStart, nil); err != nil {
			t.Fatal(err)
		}
		if err := log.RecordProvenanceDrops(drops); err != nil {
			t.Fatalf("step %d RecordProvenanceDrops: %v", step, err)
		}
		callID := llm.CallID(fmt.Sprintf("call-%d", step))
		if _, err := log.Append(AssistantMessage, MessageData{Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: fmt.Sprintf("thinking for step %d", step)},
				llm.ToolCallBlock{ID: callID, Name: "read", Arguments: json.RawMessage(`{"path":"main.go"}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-32b"},
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ToolResult, ToolResultData{
			ToolCallID: callID,
			Text:       fmt.Sprintf("result %d", step),
		}); err != nil {
			t.Fatal(err)
		}
		// Assistant message index in projected history grows by 2 per step (1, 3, 5, ...).
		drops = append(drops, llm.Drop{
			MessageIndex: step*2 - 1,
			FromProvider: "local",
			FromModel:    "qwen3-32b",
			ToProvider:   "local",
			ToModel:      "qwen3-32b",
			Blocks:       []string{"reasoning"},
		})
	}
	if _, err := log.Append(TurnEnd, nil); err != nil {
		t.Fatal(err)
	}

	store := newTestStore(t, t.TempDir())
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.Save(id, log)
	if err != nil {
		t.Fatalf("Store.Save: %v", err)
	}
	if report.TrimmedTurns != 0 {
		t.Fatalf("TrimmedTurns = %d, want 0", report.TrimmedTurns)
	}
	if report.Oversize {
		t.Fatalf("Oversize = true, want false")
	}

	info, err := os.Stat(report.Path)
	if err != nil {
		t.Fatalf("stat %s: %v", report.Path, err)
	}
	if info.Size() >= DefaultMaxBytes {
		t.Fatalf("session file size = %d bytes, want < DefaultMaxBytes (%d)", info.Size(), DefaultMaxBytes)
	}

	evCount, allDrops := provenanceDropsInLog(t, log)
	if evCount != steps-1 || len(allDrops) != steps-1 {
		t.Fatalf("events=%d drops=%d, want %d and %d", evCount, len(allDrops), steps-1, steps-1)
	}
}
