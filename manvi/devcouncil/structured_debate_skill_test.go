package devcouncil

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type recordingSubAgentRunner struct {
	mu       sync.Mutex
	requests []SubAgentRequest
	reply    func(SubAgentRequest) (SubAgentResult, error)
}

func (r *recordingSubAgentRunner) RunSubAgent(_ context.Context, req SubAgentRequest) (SubAgentResult, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	return r.reply(req)
}

// TestStructuredDebateSkillLoadsAndExecutesMultiTierReview verifies that:
//  1. devcouncil_debate is no longer registered in the tool surface,
//  2. the shipped structured-debate skill is discoverable and loadable on demand
//     via devcouncil_load_skill (skill_tools.go), and
//  3. composing devcouncil_invoke_subagent across distinct read-only tiers
//     executes a multi-tier review and judge verdict cleanly.
func TestStructuredDebateSkillLoadsAndExecutesMultiTierReview(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	runner := &recordingSubAgentRunner{
		reply: func(req SubAgentRequest) (SubAgentResult, error) {
			switch req.Label {
			case "debate-participant-A":
				return SubAgentResult{Summary: "Checked handler.go.\nPOSITION: Use option 1 for simpler locking."}, nil
			case "debate-participant-B":
				return SubAgentResult{Summary: "Checked queue.go.\nPOSITION: Use option 2 to avoid contention."}, nil
			case "debate-judge":
				return SubAgentResult{Summary: "Weighed A and B.\nDECISION: Use option 1.\nCONFIDENCE: high\nDISSENT: Option 2 scales better under heavy write skew."}, nil
			default:
				return SubAgentResult{Summary: "ok"}, nil
			}
		},
	}

	pipeline := tools.NewRegistry(bus.New())
	reg := &Registry{
		deps: Deps{
			Root:             repoRoot,
			SubAgent:         runner,
			SubagentRegistry: agents.NewRegistry(),
			SubagentMgr:      agents.NewInstanceManager(),
		},
		session: &Session{},
	}
	if err := reg.Register(pipeline); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. devcouncil_debate must not be registered.
	if pipeline.Has("devcouncil_debate") {
		t.Fatal("devcouncil_debate must not be registered in tool schemas")
	}

	// 2. Load structured-debate on demand via devcouncil_load_skill.
	skills, err := reg.LoadSkills(context.Background())
	if err != nil {
		t.Fatalf("LoadSkills: %v", err)
	}
	if _, found := skills.Find("structured-debate"); !found {
		t.Fatalf("structured-debate skill not discovered under %s", repoRoot)
	}

	loadArgs, _ := json.Marshal(map[string]string{"name": "structured-debate"})
	loadRes := pipeline.Run(context.Background(), tools.Call{
		ID: "load-1", Name: loadSkillToolName, Arguments: loadArgs,
	})
	if loadRes.IsError {
		t.Fatalf("devcouncil_load_skill failed: %s", loadRes.Text)
	}
	for _, want := range []string{"devcouncil_invoke_subagent", "POSITION:", "DECISION:", "CONFIDENCE:", "DISSENT:"} {
		if !strings.Contains(loadRes.Text, want) {
			t.Errorf("structured-debate skill body missing %q", want)
		}
	}

	// 3. Execute Round 1 across distinct read-only tiers (lite and advisor).
	round1Args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{
				"type_name": "critic",
				"role":      "debate-participant-A",
				"model":     "lite",
				"prompt":    "You are participant A in a structured debate. Question: Option 1 vs Option 2? End with POSITION:",
			},
			{
				"type_name": "critic",
				"role":      "debate-participant-B",
				"model":     "advisor",
				"prompt":    "You are participant B in a structured debate. Question: Option 1 vs Option 2? End with POSITION:",
			},
		},
	})
	round1Res := pipeline.Run(context.Background(), tools.Call{
		ID: "round-1", Name: "devcouncil_invoke_subagent", Arguments: round1Args,
	})
	if round1Res.IsError {
		t.Fatalf("round 1 devcouncil_invoke_subagent failed: %s", round1Res.Text)
	}
	if !strings.Contains(round1Res.Text, "POSITION: Use option 1") || !strings.Contains(round1Res.Text, "POSITION: Use option 2") {
		t.Fatalf("round 1 results missing participant positions: %s", round1Res.Text)
	}

	// 4. Execute Judge step on advisor tier.
	judgeArgs, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{
				"type_name": "critic",
				"role":      "debate-judge",
				"model":     "advisor",
				"prompt":    "You are the judge. --- participant A --- Option 1. --- participant B --- Option 2. End with DECISION:, CONFIDENCE:, DISSENT:",
			},
		},
	})
	judgeRes := pipeline.Run(context.Background(), tools.Call{
		ID: "judge-1", Name: "devcouncil_invoke_subagent", Arguments: judgeArgs,
	})
	if judgeRes.IsError {
		t.Fatalf("judge devcouncil_invoke_subagent failed: %s", judgeRes.Text)
	}
	if !strings.Contains(judgeRes.Text, "DECISION: Use option 1") {
		t.Fatalf("judge result missing decision: %s", judgeRes.Text)
	}

	// Verify all dispatches were read-only and spanned distinct tiers.
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.requests) != 3 {
		t.Fatalf("dispatched %d sub-agents, want 3", len(runner.requests))
	}
	tiersSeen := map[agents.Tier]bool{}
	for _, req := range runner.requests {
		if !req.ReadOnly {
			t.Errorf("debate child %q was not read-only", req.Label)
		}
		tiersSeen[req.Tier] = true
	}
	if !tiersSeen[agents.TierLite] || !tiersSeen[agents.TierAdvisor] {
		t.Errorf("tiers seen = %v, want both lite and advisor", tiersSeen)
	}
}
