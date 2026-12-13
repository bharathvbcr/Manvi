package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func newLocalProxyReplay(turns ...replay.Turn) *replay.Provider {
	return replay.New(replay.Fixture{
		Provider: local.Name,
		Capabilities: []llm.Capability{{
			Provider:          local.Name,
			Model:             "qwen-local",
			ContextWindow:     32768,
			MaxOutputTokens:   4096,
			SupportsTools:     true,
			SupportsStreaming: true,
		}},
		Turns: turns,
	})
}

func registerProxyFixtureTools(t *testing.T, reg *tools.Registry) (coreHits, extReadHits, extWriteHits *int) {
	t.Helper()
	coreHits = new(int)
	extReadHits = new(int)
	extWriteHits = new(int)

	for _, tl := range []tools.Tool{
		{
			Schema: llm.ToolSchema{
				Name:        "core_echo",
				Description: "core echo tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}},"additionalProperties":false}`),
			},
			Group:     tools.GroupCore,
			ReadOnly:  true,
			Batchable: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				*coreHits++
				return tools.Result{Text: "core:" + string(call.Arguments)}
			},
		},
		{
			Schema: llm.ToolSchema{
				Name:        tools.ActivateToolName,
				Description: "activate tools",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"tools":{"type":"array","items":{"type":"string"}}},"required":["tools"],"additionalProperties":false}`),
			},
			Group:       tools.GroupCore,
			ReadOnly:    true,
			Discovery:   true,
			DynamicOnly: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				var args struct {
					Tools []string `json:"tools"`
				}
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return tools.Errorf("bad args: %v", err)
				}
				activated, err := reg.Activate(args.Tools...)
				if err != nil {
					return tools.Errorf("activate: %v", err)
				}
				payload, _ := json.Marshal(map[string]any{
					"activated": activated,
					"schemas":   reg.SchemasFor(activated),
				})
				return tools.Result{Text: string(payload)}
			},
		},
		tools.CallTool(),
		tools.BatchTool("core_echo"),
		{
			Schema: llm.ToolSchema{
				Name:        "ext_outline",
				Description: "inspect code outline",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`),
			},
			Group:    tools.GroupNav,
			ReadOnly: true,
			Extended: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				*extReadHits++
				return tools.Result{Text: "outline:" + string(call.Arguments)}
			},
		},
		{
			Schema: llm.ToolSchema{
				Name:        "ext_mutate",
				Description: "extended mutating tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"file":{"type":"string"}},"required":["file"],"additionalProperties":false}`),
			},
			Group:    tools.GroupTask,
			ReadOnly: false,
			Extended: true,
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				*extWriteHits++
				return tools.Result{Text: "mutated", Wrote: []string{"a.go"}}
			},
		},
	} {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register(%q): %v", tl.Schema.Name, err)
		}
	}
	reg.SyncToolProfile(tools.ProfileMinimal)
	return coreHits, extReadHits, extWriteHits
}

// TestLocalDynamicProxyKeepsRequestToolsByteIdentical verifies that on a local
// dynamic session:
//   - Direct calls to core tools continue working without the proxy tool.
//   - Calling devcouncil_activate_tools returns full schemas in the tool result.
//   - Invoking an activated extended tool via devcouncil_call_tool succeeds and
//     tracks mutations/writes.
//   - request.Tools JSON bytes are byte-identical across every step and turn.
func TestLocalDynamicProxyKeepsRequestToolsByteIdentical(t *testing.T) {
	b := bus.New()
	reg := tools.NewRegistry(b)
	coreHits, extReadHits, extWriteHits := registerProxyFixtureTools(t, reg)
	log := session.NewLog()

	prov := newLocalProxyReplay(
		toolTurn("c1", "core_echo", `{"msg":"hi"}`),
		toolTurn("c2", tools.ActivateToolName, `{"tools":["ext_outline","ext_mutate"]}`),
		toolTurn("c3", tools.CallToolName, `{"name":"ext_outline","arguments":{"path":"main.go"}}`),
		toolTurn("c4", tools.CallToolName, `{"name":"ext_mutate","arguments":{"file":"a.go"}}`),
		textTurn("turn 1 done"),
		// Turn 2: invoke ext_outline immediately without re-activating.
		toolTurn("c5", tools.CallToolName, `{"name":"ext_outline","arguments":{"path":"other.go"}}`),
		textTurn("turn 2 done"),
	)

	loop1, err := NewLoop(Config{Provider: prov, Model: "qwen-local", MaxSteps: 10, MaxTokens: 1024}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	out1, err := loop1.Run(context.Background(), userMsg("activate and run"))
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if out1.Steps != 5 || out1.ToolCalls != 4 {
		t.Fatalf("turn 1 outcome = %+v, want 5 steps and 4 tool calls", out1)
	}
	if *coreHits != 1 || *extReadHits != 1 || *extWriteHits != 1 {
		t.Fatalf("hits = core:%d extRead:%d extWrite:%d, want 1,1,1", *coreHits, *extReadHits, *extWriteHits)
	}
	if !out1.Mutated || len(out1.Wrote) != 1 || out1.Wrote[0] != "a.go" {
		t.Fatalf("mutation tracking failed: Mutated=%v Wrote=%v", out1.Mutated, out1.Wrote)
	}

	// Verify activate_tools result carried the full schemas.
	actRes := loggedToolResult(t, log, "c2")
	var actPayload struct {
		Activated []string         `json:"activated"`
		Schemas   []llm.ToolSchema `json:"schemas"`
	}
	if err := json.Unmarshal([]byte(actRes.Text), &actPayload); err != nil {
		t.Fatalf("unmarshal activate_tools result: %v (%s)", err, actRes.Text)
	}
	if len(actPayload.Schemas) != 2 {
		t.Fatalf("activate_tools returned %d schemas, want 2: %+v", len(actPayload.Schemas), actPayload.Schemas)
	}

	// Turn 2: fresh Loop over the same log & registry preserves activated tools
	// without mutating request.Tools.
	loop2, err := NewLoop(Config{Provider: prov, Model: "qwen-local", MaxSteps: 10, MaxTokens: 1024}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	out2, err := loop2.Run(context.Background(), userMsg("use outline again"))
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if out2.Steps != 2 || out2.ToolCalls != 1 || *extReadHits != 2 {
		t.Fatalf("turn 2 outcome=%+v extReadHits=%d", out2, *extReadHits)
	}

	// Every single request across turn 1 and turn 2 must have byte-identical request.Tools.
	reqs := prov.Requests()
	if len(reqs) != 7 {
		t.Fatalf("captured %d requests, want 7", len(reqs))
	}
	baseline, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatal(err)
	}
	for i, req := range reqs {
		got, err := json.Marshal(req.Tools)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(baseline) {
			t.Fatalf("request %d Tools mutated!\nwant: %s\ngot:  %s", i, baseline, got)
		}
		for _, s := range req.Tools {
			if s.Name == "ext_outline" || s.Name == "ext_mutate" {
				t.Fatalf("request %d leaked extended tool %q into wire Tools", i, s.Name)
			}
		}
	}
}

// TestProxyRefusalsAndPolicyGates verifies that devcouncil_call_tool enforces
// inactive refusal, read-only refusal, recursive/batch refusal, and policy gates.
func TestProxyRefusalsAndPolicyGates(t *testing.T) {
	t.Run("inactive, recursive, and batch refusals", func(t *testing.T) {
		b := bus.New()
		reg := tools.NewRegistry(b)
		_, extReadHits, _ := registerProxyFixtureTools(t, reg)
		log := session.NewLog()

		prov := newLocalProxyReplay(
			toolTurn("c1", tools.CallToolName, `{"name":"ext_outline","arguments":{"path":"a.go"}}`),
			toolTurn("c2", tools.CallToolName, `{"name":"devcouncil_call_tool","arguments":{"name":"core_echo"}}`),
			toolTurn("c3", tools.CallToolName, `{"name":"devcouncil_batch","arguments":{"calls":[{"tool":"core_echo"}]}}`),
			textTurn("done"),
		)
		loop, err := NewLoop(Config{Provider: prov, Model: "qwen-local", MaxSteps: 10, MaxTokens: 1024}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loop.Run(context.Background(), userMsg("try refused calls")); err != nil {
			t.Fatal(err)
		}
		if *extReadHits != 0 {
			t.Fatalf("inactive tool handler executed %d times, want 0", *extReadHits)
		}
		r1 := loggedToolResult(t, log, "c1")
		if !r1.IsError || !strings.Contains(r1.Text, "not currently active") || !strings.Contains(r1.Text, tools.ActivateToolName) {
			t.Fatalf("inactive refusal = %+v, want InactiveNote", r1)
		}
		r2 := loggedToolResult(t, log, "c2")
		if !r2.IsError || !strings.Contains(r2.Text, "cannot invoke itself") {
			t.Fatalf("recursive refusal = %+v", r2)
		}
		r3 := loggedToolResult(t, log, "c3")
		if !r3.IsError || !strings.Contains(r3.Text, tools.BatchToolName) {
			t.Fatalf("batch refusal = %+v", r3)
		}
	})

	t.Run("read-only loop refuses mutating target via proxy", func(t *testing.T) {
		b := bus.New()
		reg := tools.NewRegistry(b)
		_, _, extWriteHits := registerProxyFixtureTools(t, reg)
		if _, err := reg.Activate("ext_mutate"); err != nil {
			t.Fatal(err)
		}
		log := session.NewLog()

		prov := newLocalProxyReplay(
			toolTurn("c1", tools.CallToolName, `{"name":"ext_mutate","arguments":{"file":"a.go"}}`),
			textTurn("done"),
		)
		loop, err := NewLoop(Config{Provider: prov, Model: "qwen-local", ReadOnly: true, MaxSteps: 5, MaxTokens: 1024}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loop.Run(context.Background(), userMsg("try write in readonly")); err != nil {
			t.Fatal(err)
		}
		if *extWriteHits != 0 {
			t.Fatalf("mutating handler executed %d times on ReadOnly loop, want 0", *extWriteHits)
		}
		r1 := loggedToolResult(t, log, "c1")
		if !r1.IsError || !strings.Contains(r1.Text, "was not offered in this step") {
			t.Fatalf("read-only refusal = %+v, want notOfferedText", r1)
		}
	})

	t.Run("policy gate denial is recorded once under target tool name", func(t *testing.T) {
		b := bus.New()
		reg := tools.NewRegistry(b)
		_, _, extWriteHits := registerProxyFixtureTools(t, reg)
		if _, err := reg.Activate("ext_mutate"); err != nil {
			t.Fatal(err)
		}
		if _, err := bus.OnWaterfall(b, func(ev tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
			if ev.Call.Name == "ext_mutate" {
				denied := tools.Result{
					IsError:  true,
					Blocked:  true,
					Rule:     "scope.readonly",
					Severity: "hard",
					Text:     "blocked by policy",
				}
				ev.Decided = &denied
				return ev
			}
			return next(ev)
		}); err != nil {
			t.Fatal(err)
		}
		log := session.NewLog()

		prov := newLocalProxyReplay(
			toolTurn("c1", tools.CallToolName, `{"name":"ext_mutate","arguments":{"file":"a.go"}}`),
			textTurn("done"),
		)
		loop, err := NewLoop(Config{Provider: prov, Model: "qwen-local", MaxSteps: 5, MaxTokens: 1024}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}
		out, err := loop.Run(context.Background(), userMsg("blocked write"))
		if err != nil {
			t.Fatal(err)
		}
		if *extWriteHits != 0 {
			t.Fatalf("blocked handler ran %d times, want 0", *extWriteHits)
		}
		if out.Denied != 1 {
			t.Fatalf("out.Denied = %d, want 1 (no double-counting)", out.Denied)
		}
		denials := 0
		for _, ev := range log.Events() {
			if ev.Type != session.PolicyDenied {
				continue
			}
			denials++
			var d session.DenialData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Tool != "ext_mutate" || d.Rule != "scope.readonly" {
				t.Fatalf("PolicyDenied = %+v, want tool=ext_mutate rule=scope.readonly", d)
			}
		}
		if denials != 1 {
			t.Fatalf("logged %d PolicyDenied events, want 1", denials)
		}
	})
}
