package session

import (
	"encoding/json"
	"runtime"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// TestStaleSpansDoesNotDecodeImagePayloads pins that a cold staleSpans scan
// reads only the call id and sequence of tool results and user messages. The
// scan needs nothing else, and decoding a 200 KB image to learn that is what
// made a cold refresh on a computer-use session allocate megabytes.
func TestStaleSpansDoesNotDecodeImagePayloads(t *testing.T) {
	log := NewLog()
	benchAppend(t, log, WireFrame, FrameData{System: "sys", Why: WhyOpened})
	benchHistory(t, log, 5, 64, 10)
	for range 5 {
		benchAppend(t, log, UserMessage, MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ImageBlock{MediaType: "image/png", Data: make([]byte, 200<<10)}}}})
	}
	benchAppend(t, log, ToolResultCompacted, CompactionData{ToolCallID: "call-0", Text: "short"})
	events := log.snapshot()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := staleSpans(events, 0); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)

	// Fifteen 200 KB images sit in the log; decoding them allocates well over
	// 3 MB. A scan that skips them stays far below this bound.
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Errorf("staleSpans allocated %d bytes on a log of image payloads, want under %d", got, 1<<20)
	}
}

// TestStaleSpansFailsOnCorruptToolResult keeps the light decode honest: a
// tool-result event that is not JSON still fails the scan.
func TestStaleSpansFailsOnCorruptToolResult(t *testing.T) {
	log := NewLog()
	benchHistory(t, log, 1, 8, 0)
	events := log.snapshot()
	for i := range events {
		if events[i].Type == ToolResult {
			events[i].Data = json.RawMessage(`{corrupt-json`)
		}
	}
	if _, err := staleSpans(events, 0); err == nil {
		t.Fatal("staleSpans accepted a corrupt tool-result event")
	}
}
