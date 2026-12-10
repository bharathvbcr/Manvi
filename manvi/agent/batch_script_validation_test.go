package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBatchTopLevelSchemaValidationViaValidateCall(t *testing.T) {
	cases := []struct {
		name     string
		args     string
		wantSubs []string
	}{
		{"unknown top-level key", `{"calls":[{"tool":"probe"}],"extra":1}`, []string{"devcouncil_batch", "extra", "calls"}},
		{"missing required calls", `{}`, []string{"devcouncil_batch", "calls"}},
		{"unknown item key", `{"calls":[{"tool":"probe","unknown_opt":true}]}`, []string{"devcouncil_batch", "calls[0].unknown_opt", "tool"}},
		{"null payload", `null`, []string{"devcouncil_batch", "object"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{
				toolTurn("b1", tools.BatchToolName, tc.args),
				textTurn("done"),
			}, nil)
			withBatch(t, h)
			ran := 0
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
				ran++
				return tools.Result{Text: "ok"}
			})

			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if ran != 0 {
				t.Fatalf("invalid batch ran %d lookup(s), want 0", ran)
			}
			if out.Denied != 0 {
				t.Errorf("validation failure must not be counted as a policy block, got Denied=%d", out.Denied)
			}
			text := toolResults(t, h)["b1"]
			for _, sub := range tc.wantSubs {
				if !strings.Contains(text, sub) {
					t.Errorf("batch error %q missing expected substring %q", text, sub)
				}
			}
		})
	}
}

func TestScriptTopLevelSchemaValidationViaValidateCall(t *testing.T) {
	cases := []struct {
		name     string
		args     string
		wantSubs []string
	}{
		{"unknown top-level key", `{"script":"print(1)","extra":1}`, []string{"devcouncil_script", "extra", "script"}},
		{"missing required script", `{}`, []string{"devcouncil_script", "script"}},
		{"wrong script type", `{"script":123}`, []string{"devcouncil_script", "script", "string"}},
		{"null payload", `null`, []string{"devcouncil_script", "object"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, []replay.Turn{
				toolTurn("s1", tools.ScriptToolName, tc.args),
				textTurn("done"),
			}, nil)
			if err := h.tools.Register(tools.ScriptTool("probe")); err != nil {
				t.Fatal(err)
			}
			ran := 0
			registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
				ran++
				return tools.Result{Text: "ok"}
			})

			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatal(err)
			}
			if ran != 0 {
				t.Fatalf("invalid script ran %d lookup(s), want 0", ran)
			}
			if out.Denied != 0 {
				t.Errorf("validation failure must not be counted as a policy block, got Denied=%d", out.Denied)
			}
			text := toolResults(t, h)["s1"]
			for _, sub := range tc.wantSubs {
				if !strings.Contains(text, sub) {
					t.Errorf("script error %q missing expected substring %q", text, sub)
				}
			}
		})
	}
}
