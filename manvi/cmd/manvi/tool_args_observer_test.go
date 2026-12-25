package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

func TestToolArgumentsAreReportedAtOnceThenOnceASecond(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	var w toolArgsWatch
	var got []tui.ActionToolArguments
	feed := func(c llm.Chunk) {
		t.Helper()
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if a, ok := w.action("S1", session.Event{Type: session.AssistantChunk, At: now, Data: b}); ok {
			got = append(got, a)
		}
	}
	feed(llm.Chunk{Kind: llm.ChunkReasoning, Text: `"tool_call_start"`})
	feed(llm.Chunk{Kind: llm.ChunkText, Text: "tool_call_delta"})
	if len(got) != 0 {
		t.Fatalf("text that names a chunk kind was reported: %+v", got)
	}
	feed(llm.Chunk{Kind: llm.ChunkToolCallStart, ToolName: "write_file", ToolCallID: "a"})
	for range 40 { // four seconds
		now = now.Add(100 * time.Millisecond)
		feed(llm.Chunk{Kind: llm.ChunkToolCallDelta, ToolName: "write_file", ToolCallID: "a", ArgumentsRaw: "x"})
	}
	feed(llm.Chunk{Kind: llm.ChunkToolCallStart, ToolName: "patch_file", ToolCallID: "b"})
	if len(got) != 6 {
		t.Fatalf("%d reports, want one for each start and one a second: %+v", len(got), got)
	}
	for i, a := range got[:5] {
		if a.Tool != "write_file" || a.SessionID != "S1" || a.At.IsZero() {
			t.Errorf("report %d = %+v", i, a)
		}
	}
	if got[5].Tool != "patch_file" {
		t.Errorf("a second call is reported as %+v", got[5])
	}
}

func TestSessionObserverReportsToolArguments(t *testing.T) {
	s := &tuiSession{id: "S1", log: session.NewLog()}
	var got []tui.Action
	attachLiveUsageObserver(s, func(a tui.Action) { got = append(got, a) })
	if _, err := s.log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkToolCallStart, ToolName: "write_file", ToolCallID: "a"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("posted %+v, want one report", got)
	}
	if a, ok := got[0].(tui.ActionToolArguments); !ok || a.Tool != "write_file" || a.At.IsZero() {
		t.Errorf("posted %+v", got[0])
	}
}
