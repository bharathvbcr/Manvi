package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestPreExecutePolicyRefusalsSetBlocked verifies that all four pre-handler
// policy checks (dynamic roles, spawn depth, invalid lease, and inherited
// lease ownership) short-circuit in PreExecute and receive Blocked: true from
// tools.Registry.Run.
func TestPreExecutePolicyRefusalsSetBlocked(t *testing.T) {
	t.Run("dynamic roles disabled", func(t *testing.T) {
		f := newFixtureWith(t, map[string]string{flags.SubagentsDynamicEnabled: "false"})
		res := f.call("devcouncil_define_subagent", map[string]any{
			"name":          "custom",
			"description":   "custom role",
			"system_prompt": "do things",
		})
		if !res.IsError || !res.Blocked || res.Rule != flags.SubagentsDynamicEnabled {
			t.Fatalf("want IsError=true Blocked=true Rule=%q, got %+v", flags.SubagentsDynamicEnabled, res)
		}
	})

	t.Run("spawn depth zero", func(t *testing.T) {
		f := newFixtureFull(t, map[string]string{flags.AgentsMaxSpawnDepth: "0"}, &recordingRunner{})
		cases := []struct {
			tool string
			args map[string]any
		}{
			{"devcouncil_spawn_subagents", map[string]any{"tasks": []map[string]any{{"label": "a", "prompt": "p"}}}},
			{"devcouncil_invoke_subagent", map[string]any{"subagents": []map[string]any{{"type_name": "explorer", "role": "r", "prompt": "p"}}}},
			{"devcouncil_debate", map[string]any{"question": "q?", "participants": []string{"basic", "lite"}}},
		}
		for _, tc := range cases {
			res := f.call(tc.tool, tc.args)
			if !res.IsError || !res.Blocked || res.Rule != flags.AgentsMaxSpawnDepth {
				t.Errorf("%s: want IsError=true Blocked=true Rule=%q, got %+v", tc.tool, flags.AgentsMaxSpawnDepth, res)
			}
		}
	})

	t.Run("invalid lease", func(t *testing.T) {
		f := newFixture(t)
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		// Invalidate the lease in the store directly while the session still holds it.
		state := f.reg.Session()
		if _, err := f.reg.deps.Store.Release(context.Background(), state.TaskID, state.Token); err != nil {
			t.Fatal(err)
		}
		res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "x"})
		if !res.IsError || !res.Blocked || res.Rule != "lease.invalid" {
			t.Fatalf("want IsError=true Blocked=true Rule=lease.invalid, got %+v", res)
		}
	})

	t.Run("inherited lease ownership", func(t *testing.T) {
		f := newFixture(t)
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		childSess := f.reg.RootSession().NewChildSession(nil)
		childCtx := WithSession(context.Background(), childSess)

		for _, toolName := range []string{"devcouncil_renew_lease", "devcouncil_release_task"} {
			res := f.pipe.Run(childCtx, tools.Call{ID: "c1", Name: toolName, Arguments: json.RawMessage(`{}`)})
			if !res.IsError || !res.Blocked || res.Rule != "lease.not_owned" {
				t.Errorf("%s: want IsError=true Blocked=true Rule=lease.not_owned, got %+v", toolName, res)
			}
		}
	})
}

// TestEmptyMCPListToolsEmitsOneAuditDenialPerRefusedServer verifies that an
// empty mcp_list_tools survey across multiple blocked servers records one
// PolicyDenial per refused server on the context PolicyAudit while preserving
// each server's error entry in the JSON survey payload.
func TestEmptyMCPListToolsEmitsOneAuditDenialPerRefusedServer(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})

	// Configure two MCP servers that require gating before startup.
	fakeBin := filepath.Join(f.root, "fake-mcp.sh")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mgr := mcp.NewManager(f.root)
	for _, name := range []string{"alpha", "beta"} {
		if err := mgr.RegisterServer(mcp.ServerConfig{Name: name, Command: fakeBin}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	audit := tools.NewPolicyAudit("call-survey", "mcp_list_tools")
	ctx := tools.WithPolicyAudit(context.Background(), audit)
	res := f.pipe.Run(ctx, tools.Call{ID: "call-survey", Name: "mcp_list_tools", Arguments: json.RawMessage(`{}`)})
	if res.IsError {
		t.Fatalf("empty survey should return JSON payload, not error: %+v", res)
	}
	var payload struct {
		Servers []mcp.ServerTools `json:"servers"`
	}
	if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
		t.Fatalf("unmarshal survey payload: %v (%s)", err, res.Text)
	}
	if len(payload.Servers) != 2 {
		t.Fatalf("got %d servers in survey, want 2: %+v", len(payload.Servers), payload.Servers)
	}
	for _, s := range payload.Servers {
		if s.Error == "" {
			t.Errorf("server %q expected per-server refusal error in JSON payload", s.Server)
		}
	}

	denials := audit.Denials()
	if len(denials) != 2 {
		t.Fatalf("got %d audited denials, want 2 (one per refused server): %+v", len(denials), denials)
	}
	for _, d := range denials {
		if d.ToolCallID != "call-survey" || d.Tool != "mcp_list_tools" || d.Rule == "" {
			t.Errorf("unexpected denial entry: %+v", d)
		}
	}
}

// TestDeniedRequestOverrideReturnsIsErrorAndAudits verifies that a denied
// devcouncil_request_override call returns IsError: true with the JSON
// guidance payload and emits a PolicyDenial to the context PolicyAudit.
func TestDeniedRequestOverrideReturnsIsErrorAndAudits(t *testing.T) {
	f := newFixture(t)
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

	audit := tools.NewPolicyAudit("call-ov", "devcouncil_request_override")
	ctx := tools.WithPolicyAudit(context.Background(), audit)
	args, _ := json.Marshal(map[string]string{
		"path":   ".env",
		"rule":   "path.secret",
		"reason": "I need it",
	})
	res := f.pipe.Run(ctx, tools.Call{ID: "call-ov", Name: "devcouncil_request_override", Arguments: args})
	if !res.IsError {
		t.Fatalf("denied override must return IsError: true, got %+v", res)
	}
	if res.Rule != "path.secret" || res.Severity != "hard" {
		t.Fatalf("denied override must set Rule and Severity, got %+v", res)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
		t.Fatalf("denied override must preserve JSON guidance payload: %v (%q)", err, res.Text)
	}
	if payload["granted"] != false {
		t.Fatalf("expected granted=false, got %v", payload)
	}
	if !strings.Contains(payload["suggested_action"].(string), "never grantable") {
		t.Fatalf("expected never grantable guidance, got %v", payload)
	}
	denials := audit.Denials()
	if len(denials) != 1 {
		t.Fatalf("got %d audited denials, want 1: %+v", len(denials), denials)
	}
	if denials[0].ToolCallID != "call-ov" || denials[0].Rule != "path.secret" || denials[0].Severity != "hard" {
		t.Fatalf("unexpected denial: %+v", denials[0])
	}
}

// TestWorkRefusalEmitsAuditDenial verifies that work_tools.go:refuse emits
// a PolicyDenial to the context PolicyAudit and returns IsError: true.
func TestWorkRefusalEmitsAuditDenial(t *testing.T) {
	audit := tools.NewPolicyAudit("call-work", "work_update")
	ctx := tools.WithPolicyAudit(context.Background(), audit)
	res := refuse(ctx, "status_refused", "cannot reopen done task")
	if !res.IsError || res.Rule != "work.status_refused" || res.Severity != "hard" {
		t.Fatalf("unexpected work refusal result: %+v", res)
	}
	denials := audit.Denials()
	if len(denials) != 1 {
		t.Fatalf("got %d audited denials, want 1: %+v", len(denials), denials)
	}
	if denials[0].ToolCallID != "call-work" || denials[0].Rule != "work.status_refused" || denials[0].Reason != res.Text {
		t.Fatalf("unexpected work denial: %+v", denials[0])
	}
}
