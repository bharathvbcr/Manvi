package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBatchStrictDecoding(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"null payload", `null`},
		{"empty payload", ``},
		{"array payload", `[]`},
		{"unknown top-level key", `{"calls":[{"tool":"look"}],"extra":true}`},
		{"unknown item key", `{"calls":[{"tool":"look","unknown_key":1}]}`},
		{"duplicate top-level key", `{"calls":[{"tool":"look"}],"calls":[{"tool":"look"}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			h := build(t, []replay.Turn{
				toolTurn("b1", tools.BatchToolName, tc.raw),
				textTurn("done"),
			}, nil)
			withBatch(t, h)
			registerBatchable(t, h, "look", func(context.Context, tools.Call) tools.Result {
				called = true
				return tools.Result{Text: "ok"}
			})

			if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
				t.Fatal(err)
			}
			if called {
				t.Fatalf("inner tool was called despite invalid batch arguments: %s", tc.raw)
			}
			res := toolResultBlock(t, h, "b1")
			if !res.IsError {
				t.Fatalf("expected IsError=true for %s, got: %s", tc.name, toolResults(t, h)["b1"])
			}
			if !strings.Contains(toolResults(t, h)["b1"], "bad arguments") {
				t.Errorf("expected bad arguments error, got: %s", toolResults(t, h)["b1"])
			}
		})
	}

	t.Run("trailing token rejected directly", func(t *testing.T) {
		h := build(t, []replay.Turn{textTurn("done")}, nil)
		res, err := h.loop.runBatch(context.Background(), &Outcome{}, &stepTally{}, llm.ToolCallBlock{
			ID:        "b1",
			Name:      tools.BatchToolName,
			Arguments: []byte(`{"calls":[{"tool":"look"}]} {}`),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.IsError || res.Blocked {
			t.Fatalf("expected IsError=true, Blocked=false; got IsError=%v Blocked=%v text=%q", res.IsError, res.Blocked, res.Text)
		}
	})
}

func TestScriptStrictDecoding(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"null payload", `null`},
		{"empty payload", ``},
		{"array payload", `[]`},
		{"unknown top-level key", `{"script":"print(1)","code":"print(2)"}`},
		{"duplicate top-level key", `{"script":"print(1)","script":"print(2)"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{
				toolTurn("s1", tools.ScriptToolName, tc.raw),
				textTurn("done"),
			}, nil)
			withScript(t, h)

			if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
				t.Fatal(err)
			}
			res := toolResultBlock(t, h, "s1")
			if !res.IsError {
				t.Fatalf("expected IsError=true for %s, got: %s", tc.name, toolResults(t, h)["s1"])
			}
			if !strings.Contains(toolResults(t, h)["s1"], "bad arguments") {
				t.Errorf("expected bad arguments error, got: %s", toolResults(t, h)["s1"])
			}
		})
	}

	t.Run("trailing token rejected directly", func(t *testing.T) {
		h := build(t, []replay.Turn{textTurn("done")}, nil)
		res, err := h.loop.runScript(context.Background(), &Outcome{}, &stepTally{}, llm.ToolCallBlock{
			ID:        "s1",
			Name:      tools.ScriptToolName,
			Arguments: []byte(`{"script":"print(1)"} {}`),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.IsError || res.Blocked {
			t.Fatalf("expected IsError=true, Blocked=false; got IsError=%v Blocked=%v text=%q", res.IsError, res.Blocked, res.Text)
		}
	})
}

func toolResultBlock(t *testing.T, h *harness, id llm.CallID) llm.ToolResultBlock {
	t.Helper()
	msgs, err := h.log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		for _, block := range m.Content {
			if r, ok := block.(llm.ToolResultBlock); ok && r.ToolCallID == id {
				return r
			}
		}
	}
	t.Fatalf("no ToolResultBlock found for call ID %q", id)
	return llm.ToolResultBlock{}
}
