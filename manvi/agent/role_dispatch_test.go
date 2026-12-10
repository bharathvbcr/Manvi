package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestLoopDispatchesBatchAndScriptByRoleWithCustomNames verifies that the
// agent loop dispatches batch and script tools by declared Role rather than
// hardcoded DevCouncil names, and resolves short-name hints via the registry's
// configured namespace prefix.
func TestLoopDispatchesBatchAndScriptByRoleWithCustomNames(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("b1", "acme_batch", `{"calls":[{"tool":"probe"},{"tool":"acme_probe"}]}`),
		toolTurn("s1", "acme_script", `{"script":"r = acme_probe()\nprint(r.text)"}`),
		textTurn("done"),
	}, nil)

	h.tools.SetNamespacePrefix("acme_")
	registerBatchable(t, h, "acme_probe", func(ctx context.Context, c tools.Call) tools.Result {
		return tools.Result{Text: "probe-ok"}
	})
	if err := h.tools.Register(tools.BatchToolNamed("acme_batch", "acme_probe")); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.ScriptToolNamed("acme_script", "acme_batch", "acme_probe")); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("run custom batch and script")); err != nil {
		t.Fatal(err)
	}

	res := toolResults(t, h)
	if !strings.Contains(res["b1"], "acme_probe") || !strings.Contains(res["b1"], "probe-ok") {
		t.Fatalf("custom batch result unexpected: %q", res["b1"])
	}
	if !strings.Contains(res["s1"], "probe-ok") {
		t.Fatalf("custom script result unexpected: %q", res["s1"])
	}
}

// TestLoopSuggestsCustomActivateToolNameByRole verifies that when dynamic tool
// activation is enabled with a custom-named RoleActivate tool, calling an
// inactive tool suggests the registered RoleActivate tool's name.
func TestLoopSuggestsCustomActivateToolNameByRole(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("c1", "acme_extended", `{}`),
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "acme_activate", InputSchema: []byte(`{"type":"object"}`)},
		ReadOnly: true,
		Group:    tools.GroupCore,
		Role:     tools.RoleActivate,
		Handler:  func(ctx context.Context, c tools.Call) tools.Result { return tools.Result{Text: "activated"} },
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "acme_extended", InputSchema: []byte(`{"type":"object"}`)},
		ReadOnly: true,
		Extended: true,
		Group:    "special",
		Handler:  func(ctx context.Context, c tools.Call) tools.Result { return tools.Result{Text: "ran"} },
	}); err != nil {
		t.Fatal(err)
	}
	h.tools.EnableDynamic("acme_activate")

	if _, err := h.loop.Run(context.Background(), userMsg("call inactive tool")); err != nil {
		t.Fatal(err)
	}

	got := toolResults(t, h)["c1"]
	if !strings.Contains(got, "acme_activate") {
		t.Fatalf("inactive tool refusal = %q, want suggestion naming acme_activate", got)
	}
	if strings.Contains(got, "devcouncil_") {
		t.Fatalf("inactive tool refusal leaked hardcoded devcouncil_ name: %q", got)
	}
}
