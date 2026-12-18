package session

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// streamRetryFixture records a turn whose second step fails twice mid-stream
// before a third attempt succeeds, with a save in the middle of the first
// failed attempt.
func streamRetryFixture(t *testing.T) (*Log, []Event) {
	t.Helper()
	log := NewLog()
	var observed []Event
	log.Observe(func(e Event) { observed = append(observed, e) })
	must := func(typ Type, payload any) {
		t.Helper()
		if _, err := log.Append(typ, payload); err != nil {
			t.Fatalf("Append(%s): %v", typ, err)
		}
	}
	must(TurnStart, nil)
	must(UserMessage, MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}})
	must(StepStart, nil)
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "step1 kept"})
	must(AssistantMessage, MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "step1 kept"}}}})
	must(StepEnd, StepEndData{})

	must(StepStart, nil)
	must(WireNotice, NoticeData{Text: "updated rules"})
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "attempt1 dropped"})
	if _, _, err := log.persistableEncoded(); err != nil {
		t.Fatalf("persistableEncoded mid-stream: %v", err)
	}
	must(StreamRetried, StreamRetryData{Step: 2, Attempt: 1, Of: 2, TurnAttempt: 1, TurnOf: 4, Reason: "truncated"})
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "attempt2 dropped"})
	must(StreamRetried, StreamRetryData{Step: 2, Attempt: 2, Of: 2, TurnAttempt: 2, TurnOf: 4, Reason: "stalled"})
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "step2 final"})
	must(AssistantMessage, MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "step2 final"}}}})
	must(StepEnd, StepEndData{})
	must(TurnEnd, nil)
	return log, observed
}

func chunkTexts(t *testing.T, events []Event) []string {
	t.Helper()
	var out []string
	for _, e := range events {
		if e.Type != AssistantChunk {
			continue
		}
		var c llm.Chunk
		if err := json.Unmarshal(e.Data, &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c.Text)
	}
	return out
}

// The log is append-only: a StreamRetried must not remove the failed
// attempt's chunks from it, because live observers saw them and the encoded
// cache, the provenance drop cache and the save cursor all index into it.
func TestStreamRetriedKeepsTheLogAppendOnly(t *testing.T) {
	log, observed := streamRetryFixture(t)
	events := log.Events()
	if len(events) != len(observed) {
		t.Fatalf("log holds %d events, observers saw %d: a StreamRetried removed events", len(events), len(observed))
	}
	for i := range events {
		if events[i].Seq != observed[i].Seq || events[i].Type != observed[i].Type {
			t.Fatalf("event %d: log has (%d, %s), observers saw (%d, %s)",
				i, events[i].Seq, events[i].Type, observed[i].Seq, observed[i].Type)
		}
	}
	if got := chunkTexts(t, events); len(got) != 4 {
		t.Fatalf("log chunks = %v, want all four, the failed attempts' included", got)
	}
	if _, err := RestoreLog(events); err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}
	persisted, encoded, err := log.persistableEncoded()
	if err != nil {
		t.Fatalf("persistableEncoded: %v", err)
	}
	if len(persisted) != len(encoded) {
		t.Fatalf("persisted %d events with %d encodings", len(persisted), len(encoded))
	}
	for i, e := range persisted {
		if e.Type == AssistantChunk {
			t.Fatalf("persistableEncoded included AssistantChunk seq %d", e.Seq)
		}
		var back Event
		if err := json.Unmarshal(encoded[i], &back); err != nil {
			t.Fatalf("encoding %d: %v", i, err)
		}
		if back.Seq != e.Seq || back.Type != e.Type {
			t.Fatalf("encoding %d is (%d, %s), event is (%d, %s): the cache is misaligned", i, back.Seq, back.Type, e.Seq, e.Type)
		}
	}
}

func TestWithoutSupersededChunksDropsOnlyFailedAttempts(t *testing.T) {
	log, _ := streamRetryFixture(t)
	events := log.Events()
	settled := WithoutSupersededChunks(events)

	got := chunkTexts(t, settled)
	if len(got) != 2 || got[0] != "step1 kept" || got[1] != "step2 final" {
		t.Fatalf("settled chunks = %v, want [step1 kept step2 final]", got)
	}
	if len(settled) != len(events)-2 {
		t.Fatalf("settled view has %d events, want %d (only the two failed chunks dropped)", len(settled), len(events)-2)
	}
	var notices, retries int
	for _, e := range settled {
		switch e.Type {
		case WireNotice:
			notices++
		case StreamRetried:
			retries++
		}
	}
	if notices != 1 || retries != 2 {
		t.Fatalf("settled view kept %d WireNotice and %d StreamRetried, want 1 and 2", notices, retries)
	}
	for _, text := range chunkTexts(t, log.Events()) {
		if strings.Contains(text, "dropped") {
			return
		}
	}
	t.Fatal("WithoutSupersededChunks modified the log it was given")
}

func TestWithoutSupersededChunksLeavesAnUnretriedLogAlone(t *testing.T) {
	log := NewLog()
	for _, step := range []struct {
		typ     Type
		payload any
	}{
		{TurnStart, nil},
		{StepStart, nil},
		{AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "a"}},
		{AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "b"}},
		{AssistantMessage, MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ab"}}}}},
		// A retry after the message settled names no chunk: there is none
		// since the boundary.
		{StreamRetried, StreamRetryData{Step: 1, Attempt: 1, Of: 2}},
		{StepEnd, StepEndData{}},
		{TurnEnd, nil},
	} {
		if _, err := log.Append(step.typ, step.payload); err != nil {
			t.Fatal(err)
		}
	}
	events := log.Events()
	settled := WithoutSupersededChunks(events)
	if len(settled) != len(events) {
		t.Fatalf("settled view dropped %d event(s) from a log with no failed attempt", len(events)-len(settled))
	}
	if got := WithoutSupersededChunks(nil); len(got) != 0 {
		t.Fatalf("WithoutSupersededChunks(nil) = %v", got)
	}
}
