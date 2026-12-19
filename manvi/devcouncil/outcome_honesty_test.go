package devcouncil

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// TestDecisionPayloadSetsCleanFalseWhenDegraded pins probe OC-02: any
// non-clean policy.Decision (including one that is allowed with Degraded
// entries) must report clean=false in decisionPayload.
func TestDecisionPayloadSetsCleanFalseWhenDegraded(t *testing.T) {
	f := newFixture(t)
	d := policy.Decision{
		Action:   policy.Allow,
		Rule:     policy.RuleNoTask,
		Severity: policy.Soft,
		Target:   "src/calc.go",
		Reason:   "allowed while hard rules disabled",
		Degraded: []string{"policy.hard_rules.disabled"},
	}
	payload := f.reg.decisionPayload(d)
	clean, ok := payload["clean"].(bool)
	if !ok || clean {
		t.Fatalf("decisionPayload(degraded) clean = %v (present=%v), want false", payload["clean"], ok)
	}
	degraded, ok := payload["degraded"].([]string)
	if !ok || !slices.Contains(degraded, "policy.hard_rules.disabled") {
		t.Fatalf("decisionPayload(degraded) degraded = %v, want policy.hard_rules.disabled", payload["degraded"])
	}
}

// TestPolicyCheckAndCommandPropagateDegradedViaAnnotate verifies that
// devcouncil_policy_check_write and devcouncil_policy_check_command both emit
// clean=false in their JSON payload and carry Result.Degraded for
// Loop.recordPolicy without corrupting their JSON text or marking the preview
// itself as Blocked.
func TestPolicyCheckAndCommandPropagateDegradedViaAnnotate(t *testing.T) {
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureYolo})
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout failed: %v", out)
	}

	for _, tc := range []struct {
		name string
		tool string
		args map[string]string
	}{
		{
			name: "policyCheck write",
			tool: "devcouncil_policy_check_write",
			args: map[string]string{"path": "src/calc.go"},
		},
		{
			name: "policyCheckCommand",
			tool: "devcouncil_policy_check_command",
			args: map[string]string{"command": "git status"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := f.call(tc.tool, tc.args)
			if res.IsError {
				t.Fatalf("%s returned error: %s", tc.tool, res.Text)
			}
			if res.Blocked {
				t.Fatalf("%s preview should not set Result.Blocked", tc.tool)
			}
			if !slices.Contains(res.Degraded, "policy.hard_rules.disabled") {
				t.Fatalf("%s Result.Degraded = %v, want policy.hard_rules.disabled", tc.tool, res.Degraded)
			}
			if !res.Qualified() {
				t.Fatalf("%s Result.Qualified() = false, want true", tc.tool)
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
				t.Fatalf("%s Text is not valid JSON: %v (%q)", tc.tool, err, res.Text)
			}
			if payload["clean"] != false {
				t.Fatalf("%s payload[clean] = %v, want false", tc.tool, payload["clean"])
			}
		})
	}
}

// TestAnnotateAllMergesMultipleQualificationsWithoutOverwriting verifies that
// annotateAll accumulates grants, demotions, widenings, and degraded notes
// across multiple decisions instead of overwriting earlier values.
func TestAnnotateAllMergesMultipleQualificationsWithoutOverwriting(t *testing.T) {
	d1 := policy.Decision{
		Action:    policy.Allow,
		Rule:      policy.RuleCommandNotAllowed,
		Severity:  policy.Soft,
		Target:    "mcp_list_tools alpha",
		Reason:    "unlisted command",
		GrantID:   "g-1",
		GrantedBy: "human",
		Demoted:   "--posture=dev",
		Widened:   "scope-a",
		Degraded:  []string{"check.a.skipped"},
	}
	d2 := policy.Decision{
		Action:    policy.Allow,
		Rule:      policy.RuleNoTask,
		Severity:  policy.Soft,
		Target:    "mcp_list_tools beta",
		Reason:    "unplanned",
		GrantID:   "g-2",
		GrantedBy: "agent",
		Demoted:   "--posture=yolo",
		Widened:   "scope-b",
		Degraded:  []string{"check.b.skipped", "check.a.skipped"},
	}

	res := annotateAll(tools.Result{Text: "ok"}, policy.Decision{Action: policy.Allow}, d1, d2)
	if len(res.Grants) != 2 {
		t.Fatalf("len(Grants) = %d, want 2: %+v", len(res.Grants), res.Grants)
	}
	if res.Grants[0].GrantID != "g-1" || res.Grants[1].GrantID != "g-2" {
		t.Fatalf("Grants = %+v, want g-1 and g-2", res.Grants)
	}
	if res.GrantID != "g-1" {
		t.Fatalf("GrantID = %q, want primary grant %q", res.GrantID, "g-1")
	}
	if res.GrantedBy != "human" {
		t.Fatalf("GrantedBy = %q, want primary grantor %q", res.GrantedBy, "human")
	}
	if !strings.Contains(res.Demoted, "--posture=dev") || !strings.Contains(res.Demoted, "--posture=yolo") {
		t.Fatalf("Demoted = %q, want both demotions", res.Demoted)
	}
	if !strings.Contains(res.Widened, "scope-a") || !strings.Contains(res.Widened, "scope-b") {
		t.Fatalf("Widened = %q, want both widenings", res.Widened)
	}
	if !slices.Contains(res.Degraded, "check.a.skipped") || !slices.Contains(res.Degraded, "check.b.skipped") {
		t.Fatalf("Degraded = %v, want both check.a.skipped and check.b.skipped", res.Degraded)
	}
	if !strings.Contains(strings.Join(res.Degraded, "\n"), "g-2") {
		t.Fatalf("Degraded = %v, want secondary grant g-2 noted", res.Degraded)
	}
}

// TestListAllMCPToolsAggregatesAllServerGrantsAndQualifications verifies that
// an all-servers MCP tool survey retains grants from every gated server (not
// just the first non-clean decision) and records all of them through
// Loop.recordPolicy.
func TestListAllMCPToolsAggregatesAllServerGrantsAndQualifications(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("setup checkout: %v", out)
	}
	mgr := mcp.NewManager(f.root)
	stub := mcpStub(t)
	for _, name := range []string{"alpha", "beta"} {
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
	// Approve every server listing; each server receives its own distinct grant.
	f.withApprover(&recordingApprover{
		decision: ui.Decision{Allow: true, Reason: "operator approved survey", By: "reviewer"},
	})

	res := f.call("mcp_list_tools", map[string]any{})
	if res.IsError || res.Blocked {
		t.Fatalf("approved multi-server MCP survey failed: %+v", res)
	}
	if len(res.Grants) != 2 {
		t.Fatalf("len(res.Grants) = %d, want 2 (one per granted server): %+v", len(res.Grants), res.Grants)
	}
	if res.Grants[0].GrantID == "" || res.Grants[1].GrantID == "" || res.Grants[0].GrantID == res.Grants[1].GrantID {
		t.Fatalf("expected two distinct grant IDs, got %+v", res.Grants)
	}
	if res.GrantID != res.Grants[0].GrantID {
		t.Fatalf("res.GrantID = %q, want primary grant %q", res.GrantID, res.Grants[0].GrantID)
	}
	if !strings.Contains(strings.Join(res.Degraded, "\n"), res.Grants[1].GrantID) {
		t.Fatalf("res.Degraded = %v, want secondary grant %q noted", res.Degraded, res.Grants[1].GrantID)
	}

	// Verify Loop.recordPolicy records both GrantApplied events and PolicyQualified.
	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "mcp_list_tools"},
		Handler: func(context.Context, tools.Call) tools.Result { return res },
	}); err != nil {
		t.Fatal(err)
	}
	log := session.NewLog()
	call := llm.ToolCallBlock{ID: "call-1", Name: "mcp_list_tools", Arguments: json.RawMessage(`{}`)}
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
	}, b, log, reg)
	if err != nil {
		t.Fatalf("agent.NewLoop: %v", err)
	}
	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "list tools"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Qualified != 1 {
		t.Fatalf("out.Qualified = %d, want 1", out.Qualified)
	}

	var recordedGrants []session.GrantData
	for _, ev := range log.Events() {
		if ev.Type == session.GrantApplied {
			var g session.GrantData
			if err := json.Unmarshal(ev.Data, &g); err != nil {
				t.Fatal(err)
			}
			recordedGrants = append(recordedGrants, g)
		}
	}
	if len(recordedGrants) != 2 {
		t.Fatalf("GrantApplied events = %d, want 2: %+v", len(recordedGrants), recordedGrants)
	}
	gotIDs := []string{recordedGrants[0].GrantID, recordedGrants[1].GrantID}
	if !slices.Contains(gotIDs, res.Grants[0].GrantID) || !slices.Contains(gotIDs, res.Grants[1].GrantID) {
		t.Fatalf("recorded GrantApplied IDs = %v, want %q and %q", gotIDs, res.Grants[0].GrantID, res.Grants[1].GrantID)
	}
}
