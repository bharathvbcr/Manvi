package devcouncil

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// runResultThroughLoop executes a single tool call returning res through a real
// agent.Loop and returns the Outcome and all recorded session.PolicyDenied /
// session.PolicyQualified events.
func runResultThroughLoop(t *testing.T, toolName string, res tools.Result) (agent.Outcome, []session.DenialData, int) {
	t.Helper()
	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: toolName},
		Handler: func(context.Context, tools.Call) tools.Result {
			return res
		},
	}); err != nil {
		t.Fatal(err)
	}
	log := session.NewLog()

	call := llm.ToolCallBlock{ID: "call-1", Name: toolName, Arguments: json.RawMessage(`{}`)}
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Model: "test-model", Provider: "replay", ContextWindow: 100000, MaxOutputTokens: 4096, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: "call-1", ToolName: call.Name}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{call}},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
			},
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "done"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
			},
		},
	})
	loop, err := agent.NewLoop(agent.Config{
		Provider: provider, Model: "test-model", SystemPrompt: "builder",
		MaxSteps: 8, MaxTokens: 1024,
		SessionID: "test-session",
	}, b, log, reg)
	if err != nil {
		t.Fatalf("agent.NewLoop: %v", err)
	}
	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "run"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}

	var denials []session.DenialData
	qualified := 0
	for _, ev := range log.Events() {
		switch ev.Type {
		case session.PolicyDenied:
			var d session.DenialData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			denials = append(denials, d)
		case session.PolicyQualified:
			qualified++
		}
	}
	return out, denials, qualified
}

func TestRefactoredHandlersReturnBlockedRefusalsAndAuditTrail(t *testing.T) {
	t.Run("refuseDynamicRoles", func(t *testing.T) {
		f := newFixtureFull(t, map[string]string{flags.SubagentsDynamicEnabled: "false"}, &recordingRunner{})
		res := f.call("devcouncil_define_subagent", map[string]any{
			"name":          "custom",
			"description":   "custom role",
			"system_prompt": "do stuff",
		})
		if !res.IsError || !res.Blocked || res.Rule != flags.SubagentsDynamicEnabled || res.Severity != "hard" {
			t.Fatalf("unexpected refusal: %+v", res)
		}
		out, denials, _ := runResultThroughLoop(t, "devcouncil_define_subagent", res)
		if out.Denied != 1 || len(denials) != 1 || denials[0].Rule != flags.SubagentsDynamicEnabled {
			t.Fatalf("audit mismatch: out.Denied=%d denials=%+v", out.Denied, denials)
		}
	})

	t.Run("delegationBounds", func(t *testing.T) {
		f := newFixtureFull(t, map[string]string{flags.AgentsMaxSpawnDepth: "0"}, &recordingRunner{})
		_, res := f.reg.delegationBounds()
		if res == nil || !res.IsError || !res.Blocked || res.Rule != flags.AgentsMaxSpawnDepth || res.Severity != "hard" {
			t.Fatalf("unexpected refusal: %+v", res)
		}
		out, denials, _ := runResultThroughLoop(t, "devcouncil_dispatch_subagent", *res)
		if out.Denied != 1 || len(denials) != 1 || denials[0].Rule != flags.AgentsMaxSpawnDepth {
			t.Fatalf("audit mismatch: out.Denied=%d denials=%+v", out.Denied, denials)
		}
	})

	t.Run("authorisingTask_invalidLease", func(t *testing.T) {
		f := newFixture(t)
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		// Release directly in store while session still holds the stale token.
		state := f.reg.sessionFor(context.Background()).State()
		if _, err := f.reg.deps.Store.Release(context.Background(), state.TaskID, state.Token); err != nil {
			t.Fatal(err)
		}
		_, res := f.reg.authorisingTask(context.Background(), "writing")
		if res == nil || !res.IsError || !res.Blocked || res.Rule != "lease.invalid" || res.Severity != "hard" {
			t.Fatalf("unexpected refusal: %+v", res)
		}
		out, denials, _ := runResultThroughLoop(t, "devcouncil_write_file", *res)
		if out.Denied != 1 || len(denials) != 1 || denials[0].Rule != "lease.invalid" {
			t.Fatalf("audit mismatch: out.Denied=%d denials=%+v", out.Denied, denials)
		}
	})

	t.Run("refuseInherited", func(t *testing.T) {
		res := refuseInherited(SessionState{TaskID: "TASK-001", Token: "tok", Inherited: true}, "release")
		if res == nil || !res.IsError || !res.Blocked || res.Rule != "lease.not_owned" || res.Severity != "hard" {
			t.Fatalf("unexpected refusal: %+v", res)
		}
		out, denials, _ := runResultThroughLoop(t, "devcouncil_release_task", *res)
		if out.Denied != 1 || len(denials) != 1 || denials[0].Rule != "lease.not_owned" {
			t.Fatalf("audit mismatch: out.Denied=%d denials=%+v", out.Denied, denials)
		}
	})

	t.Run("workToolsRefuse", func(t *testing.T) {
		res := refuse("not_found", "no such task")
		if !res.IsError || !res.Blocked || res.Rule != "work.not_found" || res.Severity != "hard" {
			t.Fatalf("unexpected refusal: %+v", res)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
			t.Fatalf("work_tools refuse payload is not valid JSON: %v (%q)", err, res.Text)
		}
		if payload["error"] != "not_found" || payload["message"] != "no such task" {
			t.Fatalf("unexpected payload: %v", payload)
		}
		out, denials, _ := runResultThroughLoop(t, "devcouncil_work_show", res)
		if out.Denied != 1 || len(denials) != 1 || denials[0].Rule != "work.not_found" {
			t.Fatalf("audit mismatch: out.Denied=%d denials=%+v", out.Denied, denials)
		}
	})
}

type selectiveApprover struct {
	allowSubstr string
}

func (a *selectiveApprover) Approve(_ context.Context, req ui.Request) (ui.Decision, error) {
	if strings.Contains(req.Path, a.allowSubstr) {
		return ui.Decision{Allow: true, Reason: "operator approved", By: "test"}, nil
	}
	return ui.Decision{Allow: false, Reason: "operator declined"}, nil
}

func TestMCPListToolsMixedPermissionsRecordsPerServerDenials(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("setup checkout: %v", out)
	}
	mgr := mcp.NewManager(f.root)
	stub := mcpStub(t)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		marker := filepath.Join(t.TempDir(), "spawned-"+name)
		if err := mgr.RegisterServer(mcp.ServerConfig{
			Name:    name,
			Command: stub,
			Args:    []string{marker},
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr
	f.withApprover(&selectiveApprover{allowSubstr: "mcp_list_tools alpha"})

	res := f.call("mcp_list_tools", map[string]any{})
	if res.IsError || res.Blocked {
		t.Fatalf("partial MCP survey must not set IsError/Blocked when one server succeeded: %+v", res)
	}
	if !strings.Contains(res.Text, "run_shell") {
		t.Fatalf("allowed server tools missing from response: %s", res.Text)
	}
	if len(res.Denials) != 2 {
		t.Fatalf("len(res.Denials) = %d, want 2: %+v", len(res.Denials), res.Denials)
	}

	out, denials, qualified := runResultThroughLoop(t, "mcp_list_tools", res)
	if out.Denied != 2 || len(denials) != 2 {
		t.Fatalf("out.Denied=%d, PolicyDenied=%d, want 2", out.Denied, len(denials))
	}
	if out.Qualified != 1 || qualified != 1 {
		t.Fatalf("partial survey with qualified allow should record PolicyQualified: out.Qualified=%d qualified=%d", out.Qualified, qualified)
	}
}

func TestMCPListToolsAllRefusedSetsBlockedAndLogsEachDenial(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("setup checkout: %v", out)
	}
	mgr := mcp.NewManager(f.root)
	stub := mcpStub(t)
	for _, name := range []string{"beta", "gamma"} {
		marker := filepath.Join(t.TempDir(), "spawned-"+name)
		if err := mgr.RegisterServer(mcp.ServerConfig{
			Name:    name,
			Command: stub,
			Args:    []string{marker},
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	res := f.call("mcp_list_tools", map[string]any{})
	if !res.IsError || !res.Blocked {
		t.Fatalf("all-refused MCP survey must set IsError and Blocked: %+v", res)
	}
	if len(res.Denials) != 2 {
		t.Fatalf("len(res.Denials) = %d, want 2: %+v", len(res.Denials), res.Denials)
	}

	out, denials, _ := runResultThroughLoop(t, "mcp_list_tools", res)
	if out.Denied != 2 || len(denials) != 2 {
		t.Fatalf("out.Denied=%d, PolicyDenied=%d, want 2 (no double-counting)", out.Denied, len(denials))
	}
}

func TestRequestOverrideHardRuleRefusalAuditTrail(t *testing.T) {
	f := newFixture(t)
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

	res := f.call("devcouncil_request_override", map[string]string{
		"path": ".env", "rule": "path.secret", "reason": "I need it",
	})
	if !res.IsError || !res.Blocked {
		t.Fatalf("denied override must set IsError and Blocked: %+v", res)
	}
	if res.Rule != "path.secret" || res.Severity != "hard" {
		t.Fatalf("Rule/Severity = %q/%q, want path.secret/hard", res.Rule, res.Severity)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
		t.Fatalf("denied override payload is not valid JSON: %v (%q)", err, res.Text)
	}
	if payload["granted"] != false || payload["rule"] != "path.secret" || payload["severity"] != "hard" {
		t.Fatalf("unexpected payload: %v", payload)
	}
	if _, ok := payload["error"].(string); !ok {
		t.Fatalf("payload missing error field: %v", payload)
	}
	if _, ok := payload["suggested_action"].(string); !ok {
		t.Fatalf("payload missing suggested_action field: %v", payload)
	}

	out, denials, _ := runResultThroughLoop(t, "devcouncil_request_override", res)
	if out.Denied != 1 || len(denials) != 1 || denials[0].Rule != "path.secret" {
		t.Fatalf("audit mismatch: out.Denied=%d denials=%+v", out.Denied, denials)
	}
}
