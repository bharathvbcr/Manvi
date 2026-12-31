package session

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestExecPlacementSessionRoundTripAndWireIsolation(t *testing.T) {
	l := NewLog()
	secret := "sk-super-secret-value"
	l.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, secret, "[redacted]")
	})

	if _, err := l.Append(UserMessage, MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: llm.Content{llm.TextBlock{Text: "run tests"}},
		},
	}); err != nil {
		t.Fatalf("append user message: %v", err)
	}
	if _, err := l.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: llm.Content{
				llm.ToolCallBlock{ID: "call_non_exec", Name: "devcouncil_read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				llm.ToolCallBlock{ID: "call_exec", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"cargo test && echo ok"}`)},
			},
		},
	}); err != nil {
		t.Fatalf("append assistant message: %v", err)
	}

	// Non-exec tool result must not serialize exec_placement.
	nonExecEv, err := l.Append(ToolResult, ToolResultData{
		ToolCallID: "call_non_exec",
		Text:       "package a",
	})
	if err != nil {
		t.Fatalf("append non-exec tool result: %v", err)
	}
	if strings.Contains(string(nonExecEv.Data), "exec_placement") {
		t.Fatalf("non-exec ToolResult unexpectedly serialized exec_placement: %s", nonExecEv.Data)
	}

	placement := &tools.ExecPlacement{
		Placement:   "split",
		RouteReason: "mixed compound command split into forge and local phases",
		ForgeJobID:  "20261230-101500-abc123",
		Phases: []tools.ExecPhasePlacement{
			{
				Index:          1,
				PlannedRoute:   "forge",
				ActualHost:     "forge",
				RouteReason:    "matched allowlisted heavy command: cargo test",
				ForgeJobID:     "20261230-101500-abc123",
				FallbackReason: "note " + secret,
			},
			{
				Index:        2,
				PlannedRoute: "local",
				ActualHost:   "mac",
				Operator:     "&&",
				RouteReason:  "command is not on the heavy build/test allowlist",
			},
		},
	}
	execEv, err := l.Append(ToolResult, ToolResultData{
		ToolCallID:    "call_exec",
		Text:          "[exec-placement: placement=split]\nexit code 0 (took 5ms)\nok",
		ExecPlacement: placement,
	})
	if err != nil {
		t.Fatalf("append exec tool result: %v", err)
	}
	if strings.Contains(string(execEv.Data), secret) {
		t.Fatalf("secret leaked into persisted ToolResult event: %s", execEv.Data)
	}

	// Round-trip through RestoreLog.
	restored, err := RestoreLog(l.Events())
	if err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}
	var gotExec ToolResultData
	var gotNonExec ToolResultData
	for _, ev := range restored.Events() {
		if ev.Type != ToolResult {
			continue
		}
		var d ToolResultData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("unmarshal ToolResult seq %d: %v", ev.Seq, err)
		}
		switch d.ToolCallID {
		case "call_exec":
			gotExec = d
		case "call_non_exec":
			gotNonExec = d
		}
	}
	if gotNonExec.ExecPlacement != nil {
		t.Fatalf("expected nil ExecPlacement for non-exec call, got %+v", gotNonExec.ExecPlacement)
	}
	wantPlacement := placement.Clone()
	if wantPlacement == nil {
		t.Fatal("Clone lost the placement")
	}
	wantPlacement.Phases[0].FallbackReason = "note [redacted]"
	if !reflect.DeepEqual(gotExec.ExecPlacement, wantPlacement) {
		t.Fatalf("round-tripped ExecPlacement mismatch:\ngot:  %+v\nwant: %+v", gotExec.ExecPlacement, wantPlacement)
	}

	// Wire projection isolation: DeriveMessages must emit standard ToolResultBlock
	// carrying only Text/Content, unaffected by ExecPlacement.
	msgs, err := restored.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 projected messages, got %d", len(msgs))
	}
	var sawExecBlock bool
	for _, blk := range msgs[2].Content {
		tr, ok := blk.(llm.ToolResultBlock)
		if !ok {
			t.Fatalf("expected ToolResultBlock, got %T", blk)
		}
		if tr.ToolCallID == "call_exec" {
			sawExecBlock = true
			if len(tr.Content) != 1 {
				t.Fatalf("expected 1 text block in wire projection, got %d", len(tr.Content))
			}
			tb, ok := tr.Content[0].(llm.TextBlock)
			if !ok || tb.Text != gotExec.Text {
				t.Fatalf("wire projection text mismatch: got %#v, want %q", tr.Content[0], gotExec.Text)
			}
		}
	}
	if !sawExecBlock {
		t.Fatal("missing call_exec ToolResultBlock in wire projection")
	}
}

func TestExecPlacementLegacyToolResultDecodesCleanly(t *testing.T) {
	legacyJSON := `{"tool_call_id":"call_legacy","text":"exit code 0\nok"}`
	var decoded ToolResultData
	if err := json.Unmarshal([]byte(legacyJSON), &decoded); err != nil {
		t.Fatalf("unmarshal legacy ToolResultData: %v", err)
	}
	if decoded.ToolCallID != "call_legacy" || decoded.Text != "exit code 0\nok" || decoded.ExecPlacement != nil {
		t.Fatalf("unexpected legacy decode: %+v", decoded)
	}
}
