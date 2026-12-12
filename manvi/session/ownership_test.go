package session

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestWarmProjectionUsesSanitizedOwnedPayload(t *testing.T) {
	l := scrubbingLog(t)
	mustAppend(t, l, UserMessage, MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}}}})
	if _, err := l.DeriveMessages(); err != nil {
		t.Fatal(err)
	}
	m := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: fakeKey}}}
	mustAppend(t, l, AssistantMessage, MessageData{Message: m})
	m.Content[0] = llm.TextBlock{Text: "caller changed the message"}
	mustAppend(t, l, ToolResult, ToolResultData{ToolCallID: "c1", Text: fakeKey})
	warm, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreLog(l.Events())
	if err != nil {
		t.Fatal(err)
	}
	cold, err := restored.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(warm)
	if err != nil {
		t.Fatal(err)
	}
	c, err := json.Marshal(cold)
	if err != nil {
		t.Fatal(err)
	}
	if string(w) != string(c) || strings.Contains(string(w), fakeKey) {
		t.Fatalf("warm history differs from canonical sanitized history: warm=%s cold=%s", w, c)
	}
}

func TestEventAndProjectionReadersCannotMutateJournal(t *testing.T) {
	l := NewLog()
	l.Observe(func(e Event) {
		if len(e.Data) > 0 {
			e.Data[0] = '!'
		}
	})
	e, err := l.Append(UserMessage, MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(l.Events()[0].Data) {
		t.Fatal("observer mutated journal")
	}
	e.Data[0] = '!'
	events := l.Events()
	events[0].Data[0] = '!'
	if !json.Valid(l.Events()[0].Data) {
		t.Fatal("returned event mutated journal")
	}
	messages, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	img, ok := messages[0].Content[0].(llm.ImageBlock)
	if !ok {
		t.Fatal("missing image")
	}
	img.Data[0] = 9
	unchanged, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	original, ok := unchanged[0].Content[0].(llm.ImageBlock)
	if !ok || original.Data[0] != 1 {
		t.Fatal("projection reader mutated retained image")
	}
	snapshot := l.Events()
	restored, err := RestoreLog(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snapshot[0].Data[0] = '!'
	if !json.Valid(restored.Events()[0].Data) {
		t.Fatal("restore retained caller-owned bytes")
	}
}

func TestDeriveMessagesViewMatchesAndIsolatesPendingCapacity(t *testing.T) {
	l := NewLog()
	mustAppend(t, l, UserMessage, MessageData{Message: llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.TextBlock{Text: "inspect"},
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
		},
	}})
	mustAppend(t, l, AssistantMessage, MessageData{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			llm.ToolCallBlock{ID: "c2", Name: "read", Arguments: json.RawMessage(`{"path":"b.go"}`)},
			llm.ToolCallBlock{ID: "c3", Name: "read", Arguments: json.RawMessage(`{"path":"c.go"}`)},
			llm.ToolCallBlock{ID: "c4", Name: "read", Arguments: json.RawMessage(`{"path":"d.go"}`)},
		},
	}})
	// Append 3 tool results so l.proj.pending has spare capacity (len 3, cap 4).
	mustAppend(t, l, ToolResult, ToolResultData{ToolCallID: "c1", Text: "r1"})
	mustAppend(t, l, ToolResult, ToolResultData{ToolCallID: "c2", Text: "r2"})
	mustAppend(t, l, ToolResult, ToolResultData{ToolCallID: "c3", Text: "r3"})

	// Cold path: projection is not warm yet.
	coldView, err := l.DeriveMessagesView()
	if err != nil {
		t.Fatal(err)
	}
	owned, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(coldView, owned) {
		t.Fatalf("cold DeriveMessagesView differs from DeriveMessages:\n got %#v\nwant %#v", coldView, owned)
	}
	coldPending := coldView[len(coldView)-1].Content
	if len(coldPending) != 3 {
		t.Fatalf("expected 3 pending tool results, got %d", len(coldPending))
	}
	if cap(coldPending) != len(coldPending) {
		t.Fatalf("cold DeriveMessagesView leaked pending capacity: len=%d cap=%d", len(coldPending), cap(coldPending))
	}

	// Warm path: projection is now warm.
	warmView, err := l.DeriveMessagesView()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(warmView, owned) {
		t.Fatalf("warm DeriveMessagesView differs from DeriveMessages:\n got %#v\nwant %#v", warmView, owned)
	}
	warmPending := warmView[len(warmView)-1].Content
	if cap(warmPending) != len(warmPending) {
		t.Fatalf("warm DeriveMessagesView leaked pending capacity: len=%d cap=%d", len(warmPending), cap(warmPending))
	}

	// A subsequent ToolResult append into l.proj.pending must not alias either
	// previously returned view, and a caller appending to the view's Content
	// slice must copy-on-write rather than overwrite the log's 4th result.
	mustAppend(t, l, ToolResult, ToolResultData{ToolCallID: "c4", Text: "r4"})
	_ = append(coldPending, llm.TextBlock{Text: "caller-cold"})
	_ = append(warmPending, llm.TextBlock{Text: "caller-warm"})

	after, err := l.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	afterPending := after[len(after)-1].Content
	if len(afterPending) != 4 {
		t.Fatalf("expected 4 pending tool results after append, got %d", len(afterPending))
	}
	tr4, ok := afterPending[3].(llm.ToolResultBlock)
	if !ok || tr4.ToolCallID != "c4" {
		t.Fatalf("4th pending tool result was clobbered: %#v", afterPending[3])
	}
	if len(coldPending) != 3 || len(warmPending) != 3 {
		t.Fatalf("prior views mutated length: cold=%d warm=%d", len(coldPending), len(warmPending))
	}
}
