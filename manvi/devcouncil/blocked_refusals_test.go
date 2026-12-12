package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func runSingleToolThroughLoop(t *testing.T, ctx context.Context, pipe *tools.Registry, name string, args any) (agent.Outcome, []session.DenialData) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCallBlock{ID: "call-1", Name: name, Arguments: raw}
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
	log := session.NewLog()
	loop, err := agent.NewLoop(agent.Config{
		Provider: provider, Model: "test-model", SystemPrompt: "builder",
		MaxSteps: 8, MaxTokens: 1024,
		SessionID: "test-session",
	}, bus.New(), log, pipe)
	if err != nil {
		t.Fatal(err)
	}
	out, err := loop.Run(ctx, llm.Message{
		Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "run tool"}},
	})
	if err != nil {
		t.Fatalf("loop.Run(%s): %v", name, err)
	}
	var denials []session.DenialData
	for _, ev := range log.Events() {
		if ev.Type != session.PolicyDenied {
			continue
		}
		var data session.DenialData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal PolicyDenied: %v", err)
		}
		denials = append(denials, data)
	}
	return out, denials
}

func assertBlockedRefusal(t *testing.T, label string, res tools.Result, wantRule, wantSeverity string) {
	t.Helper()
	if !res.IsError {
		t.Errorf("%s: IsError = false, want true (text=%q)", label, res.Text)
	}
	if !res.Blocked {
		t.Errorf("%s: Blocked = false, want true (text=%q)", label, res.Text)
	}
	if wantRule != "" && res.Rule != wantRule {
		t.Errorf("%s: Rule = %q, want %q", label, res.Rule, wantRule)
	}
	if wantRule == "" && res.Rule == "" {
		t.Errorf("%s: Rule is empty, want non-empty", label)
	}
	if wantSeverity != "" && res.Severity != wantSeverity {
		t.Errorf("%s: Severity = %q, want %q", label, res.Severity, wantSeverity)
	}
	if wantSeverity == "" && res.Severity == "" {
		t.Errorf("%s: Severity is empty, want non-empty", label)
	}
}

func TestBlockedRefusalsUnit(t *testing.T) {
	t.Run("refuseDynamicRoles", func(t *testing.T) {
		f, _ := roleFixture(t, dynamicOff(), nil)
		res := f.call("devcouncil_define_subagent", map[string]any{
			"name":          "auditor",
			"description":   "invented mid-turn",
			"system_prompt": "You audit things.",
		})
		assertBlockedRefusal(t, "refuseDynamicRoles", res, flags.SubagentsDynamicEnabled, "hard")
	})

	t.Run("delegationBounds", func(t *testing.T) {
		f := newFixtureWith(t, map[string]string{
			flags.HarnessPosture:          flags.PostureStrict,
			flags.AgentsMaxSpawnDepth:     "0",
			flags.SubagentsDynamicEnabled: "true",
		})
		for _, tc := range []struct {
			name string
			args any
		}{
			{"devcouncil_spawn_subagents", map[string]any{
				"tasks": []map[string]any{{"label": "a", "prompt": "do a thing"}},
			}},
			{"devcouncil_invoke_subagent", map[string]any{
				"subagents": []map[string]any{{"type_name": "self", "role": "a", "prompt": "do a thing"}},
			}},
		} {
			res := f.call(tc.name, tc.args)
			assertBlockedRefusal(t, tc.name, res, flags.AgentsMaxSpawnDepth, "hard")
		}
	})

	t.Run("authorisingTask", func(t *testing.T) {
		f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureYolo})
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		client := storeguard.NewClient(t, storeBinary(t), f.db)
		if _, err := client.Acquire(context.Background(), store.AcquireRequest{
			TaskID: "TASK-001", Owner: "someone-else", TTL: 10 * time.Minute, Force: true,
		}); err != nil {
			t.Fatalf("stealing lease: %v", err)
		}
		res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "x"})
		assertBlockedRefusal(t, "authorisingTask", res, "lease.invalid", "hard")
	})

	t.Run("refuseInherited", func(t *testing.T) {
		f := newFixture(t)
		if got := f.payload("devcouncil_checkout_task", map[string]any{"task_id": "TASK-001"}); got["acquired"] != true {
			t.Fatalf("checkout failed: %v", got)
		}
		child := f.reg.RootSession().NewChildSession(nil)
		for _, name := range []string{"devcouncil_release_task", "devcouncil_renew_lease"} {
			res := f.callAs(child, name, map[string]any{})
			assertBlockedRefusal(t, name, res, "lease.not_owned", "hard")
		}
	})

	t.Run("work_tools_refuse", func(t *testing.T) {
		env := newWorkEnv(t, "run1")
		env.checkout("TASK-001")
		env.board.repoErr = errors.New("no repository row")
		res := env.call("work_list_items", map[string]any{})
		assertBlockedRefusal(t, "work_tools.refuse", res, "work.repository_unmapped", "hard")
		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
			t.Fatalf("work_tools.refuse payload is not valid JSON: %v (%q)", err, res.Text)
		}
		if payload["error"] != "repository_unmapped" {
			t.Errorf("payload.error = %v, want repository_unmapped", payload["error"])
		}
	})

	t.Run("requestOverride_denied", func(t *testing.T) {
		f := newFixture(t)
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		res := f.call("devcouncil_request_override", map[string]string{
			"path": ".env", "rule": "path.secret", "reason": "I need it",
		})
		assertBlockedRefusal(t, "requestOverride", res, "path.secret", "hard")
		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
			t.Fatalf("requestOverride payload is not valid JSON: %v (%q)", err, res.Text)
		}
		if payload["granted"] != false {
			t.Errorf("payload.granted = %v, want false", payload["granted"])
		}
		if action, _ := payload["suggested_action"].(string); !strings.Contains(action, "never grantable") {
			t.Errorf("payload.suggested_action = %q, want never grantable hint", action)
		}
	})

	t.Run("mcp_list_tools_survey_refused", func(t *testing.T) {
		f, _ := zadvDenyAllFixture(t)
		res := f.call("mcp_list_tools", map[string]any{})
		assertBlockedRefusal(t, "mcp_list_tools survey", res, "", "")
		var payload struct {
			Servers []struct {
				Server string `json:"server"`
				Error  string `json:"error"`
			} `json:"servers"`
		}
		if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
			t.Fatalf("mcp_list_tools survey payload is not valid JSON: %v (%q)", err, res.Text)
		}
		if len(payload.Servers) == 0 || payload.Servers[0].Error == "" {
			t.Fatalf("expected refused server entry in JSON payload, got %+v", payload)
		}
	})
}

func TestBlockedRefusalsRecordPolicyDeniedInLoop(t *testing.T) {
	t.Run("refuseDynamicRoles", func(t *testing.T) {
		f, _ := roleFixture(t, dynamicOff(), nil)
		out, denials := runSingleToolThroughLoop(t, context.Background(), f.pipe, "devcouncil_define_subagent", map[string]any{
			"name":          "auditor",
			"description":   "invented mid-turn",
			"system_prompt": "You audit things.",
		})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if len(denials) != 1 || denials[0].Rule != flags.SubagentsDynamicEnabled || denials[0].Severity != "hard" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial for %s/hard", denials, flags.SubagentsDynamicEnabled)
		}
	})

	t.Run("delegationBounds", func(t *testing.T) {
		f := newFixtureWith(t, map[string]string{
			flags.HarnessPosture:          flags.PostureStrict,
			flags.AgentsMaxSpawnDepth:     "0",
			flags.SubagentsDynamicEnabled: "true",
		})
		out, denials := runSingleToolThroughLoop(t, context.Background(), f.pipe, "devcouncil_spawn_subagents", map[string]any{
			"tasks": []map[string]any{{"label": "a", "prompt": "do a thing"}},
		})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if len(denials) != 1 || denials[0].Rule != flags.AgentsMaxSpawnDepth || denials[0].Severity != "hard" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial for %s/hard", denials, flags.AgentsMaxSpawnDepth)
		}
	})

	t.Run("authorisingTask", func(t *testing.T) {
		f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureYolo})
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		client := storeguard.NewClient(t, storeBinary(t), f.db)
		if _, err := client.Acquire(context.Background(), store.AcquireRequest{
			TaskID: "TASK-001", Owner: "someone-else", TTL: 10 * time.Minute, Force: true,
		}); err != nil {
			t.Fatalf("stealing lease: %v", err)
		}
		out, denials := runSingleToolThroughLoop(t, context.Background(), f.pipe, "devcouncil_write_file", map[string]string{
			"path": "src/calc.go", "content": "x",
		})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if len(denials) != 1 || denials[0].Rule != "lease.invalid" || denials[0].Severity != "hard" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial for lease.invalid/hard", denials)
		}
	})

	t.Run("refuseInherited", func(t *testing.T) {
		f := newFixture(t)
		if got := f.payload("devcouncil_checkout_task", map[string]any{"task_id": "TASK-001"}); got["acquired"] != true {
			t.Fatalf("checkout failed: %v", got)
		}
		child := f.reg.RootSession().NewChildSession(nil)
		ctx := WithSession(context.Background(), child)
		out, denials := runSingleToolThroughLoop(t, ctx, f.pipe, "devcouncil_release_task", map[string]any{})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if len(denials) != 1 || denials[0].Rule != "lease.not_owned" || denials[0].Severity != "hard" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial for lease.not_owned/hard", denials)
		}
	})

	t.Run("work_tools_refuse", func(t *testing.T) {
		env := newWorkEnv(t, "run1")
		env.checkout("TASK-001")
		env.board.repoErr = errors.New("no repository row")
		out, denials := runSingleToolThroughLoop(t, context.Background(), env.pipe, "work_list_items", map[string]any{})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if len(denials) != 1 || denials[0].Rule != "work.repository_unmapped" || denials[0].Severity != "hard" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial for work.repository_unmapped/hard", denials)
		}
	})

	t.Run("requestOverride_denied_not_mutated", func(t *testing.T) {
		f := newFixture(t)
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
		out, denials := runSingleToolThroughLoop(t, context.Background(), f.pipe, "devcouncil_request_override", map[string]string{
			"path": ".env", "rule": "path.secret", "reason": "I need it",
		})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if out.Mutated {
			t.Fatalf("Outcome.Mutated = true for denied override, want false")
		}
		if len(denials) != 1 || denials[0].Rule != "path.secret" || denials[0].Severity != "hard" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial for path.secret/hard", denials)
		}
	})

	t.Run("mcp_list_tools_survey_refused", func(t *testing.T) {
		f, _ := zadvDenyAllFixture(t)
		out, denials := runSingleToolThroughLoop(t, context.Background(), f.pipe, "mcp_list_tools", map[string]any{})
		if out.Denied != 1 {
			t.Fatalf("Outcome.Denied = %d, want 1", out.Denied)
		}
		if len(denials) != 1 || denials[0].Rule == "" {
			t.Fatalf("PolicyDenied = %+v, want 1 denial with non-empty Rule", denials)
		}
	})
}
