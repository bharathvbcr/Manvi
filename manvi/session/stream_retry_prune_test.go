package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestStreamRetriedPrunesOnlyCurrentAttemptChunks(t *testing.T) {
	log := NewLog()

	var observed []Event
	log.Observe(func(e Event) {
		observed = append(observed, e)
	})

	must := func(typ Type, payload any) {
		t.Helper()
		if _, err := log.Append(typ, payload); err != nil {
			t.Fatalf("Append(%s): %v", typ, err)
		}
	}

	// Step 1 succeeds with a chunk and settled AssistantMessage.
	must(TurnStart, nil)
	must(UserMessage, MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}})
	must(StepStart, nil)
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "step1 kept"})
	must(AssistantMessage, MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "step1 kept"}}}})
	must(StepEnd, StepEndData{})

	// Step 2: WireNotice is logged, then attempt 1 emits partial chunks and retries,
	// then attempt 2 emits partial chunks and retries, then attempt 3 succeeds.
	must(StepStart, nil)
	must(WireNotice, NoticeData{Text: "updated rules"})
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "attempt1 dropped"})
	// Trigger a persistableEncoded call mid-stream to exercise enc cache truncation on prune.
	if _, _, err := log.persistableEncoded(); err != nil {
		t.Fatalf("persistableEncoded before retry: %v", err)
	}
	must(StreamRetried, StreamRetryData{Step: 2, Attempt: 1, Of: 2, TurnAttempt: 1, TurnOf: 4, Reason: "truncated"})
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "attempt2 dropped"})
	must(StreamRetried, StreamRetryData{Step: 2, Attempt: 2, Of: 2, TurnAttempt: 2, TurnOf: 4, Reason: "stalled"})
	must(AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "step2 final"})
	must(AssistantMessage, MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "step2 final"}}}})
	must(StepEnd, StepEndData{})
	must(TurnEnd, nil)

	// Live observers saw all chunks including dropped ones.
	var liveChunkCount int
	for _, e := range observed {
		if e.Type == AssistantChunk {
			liveChunkCount++
		}
	}
	if liveChunkCount != 4 {
		t.Fatalf("live observed AssistantChunk count = %d, want 4", liveChunkCount)
	}

	// Retained log.Events() keeps step1 chunk, WireNotice, both StreamRetried events, and step2 final chunk.
	var keptChunks []string
	var sawNotice bool
	var retryCount int
	for _, e := range log.Events() {
		switch e.Type {
		case WireNotice:
			sawNotice = true
		case StreamRetried:
			retryCount++
		case AssistantChunk:
			var c llm.Chunk
			if err := json.Unmarshal(e.Data, &c); err != nil {
				t.Fatal(err)
			}
			keptChunks = append(keptChunks, c.Text)
			if strings.Contains(c.Text, "dropped") {
				t.Fatalf("retained log leaked dropped chunk %q", c.Text)
			}
		}
	}
	if !sawNotice {
		t.Fatal("WireNotice was unexpectedly pruned")
	}
	if retryCount != 2 {
		t.Fatalf("StreamRetried count = %d, want 2", retryCount)
	}
	if len(keptChunks) != 2 || keptChunks[0] != "step1 kept" || keptChunks[1] != "step2 final" {
		t.Fatalf("kept AssistantChunks = %v, want [step1 kept, step2 final]", keptChunks)
	}

	// RestoreLog accepts the pruned event sequence (strictly increasing Seq) and persistableEncoded still excludes chunks.
	if _, err := RestoreLog(log.Events()); err != nil {
		t.Fatalf("RestoreLog on pruned events failed: %v", err)
	}
	persisted, _, err := log.persistableEncoded()
	if err != nil {
		t.Fatalf("persistableEncoded after retry: %v", err)
	}
	for _, e := range persisted {
		if e.Type == AssistantChunk {
			t.Fatalf("persistableEncoded unexpectedly included AssistantChunk seq %d", e.Seq)
		}
	}
}
