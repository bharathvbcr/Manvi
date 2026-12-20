package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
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

// TestStructuredDebateSkillRoleCeilings verifies that every (type_name, tier)
// pairing advertised in .agents/skills/structured-debate/SKILL.md passes
// agents.ModelPlacement against agents.NewRegistry(), and that dispatching
// critic across basic/lite/heavy/advisor succeeds while research on heavy is
// still refused at its TierLite ceiling.
func TestStructuredDebateSkillRoleCeilings(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	skillPath := filepath.Join(repoRoot, ".agents", "skills", "structured-debate", "SKILL.md")
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read %s: %v", skillPath, err)
	}
	content := string(raw)

	// Extract the Step 2 `- `type_name`: ...` and `- `model`: ...` bullet lines
	// and validate every double-quoted role against every double-quoted tier.
	var typeNameLine, modelLine string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "- `type_name`:"):
			typeNameLine = trimmed
		case strings.HasPrefix(trimmed, "- `model`:"):
			modelLine = trimmed
		}
	}
	if typeNameLine == "" {
		t.Fatalf("%s: missing Step 2 `- `type_name`:` guidance line", skillPath)
	}
	if modelLine == "" {
		t.Fatalf("%s: missing Step 2 `- `model`:` guidance line", skillPath)
	}

	quoted := regexp.MustCompile(`"([^"]+)"`)
	roleMatches := quoted.FindAllStringSubmatch(typeNameLine, -1)
	tierMatches := quoted.FindAllStringSubmatch(modelLine, -1)

	reg := agents.NewRegistry()
	var advertisedRoles []string
	for _, m := range roleMatches {
		if _, ok := reg.Get(m[1]); ok {
			advertisedRoles = append(advertisedRoles, m[1])
		}
	}
	if len(advertisedRoles) == 0 {
		t.Fatalf("%s: no built-in role found on %q", skillPath, typeNameLine)
	}

	var advertisedTiers []agents.Tier
	for _, m := range tierMatches {
		if tier, ok := agents.ParseTier(m[1]); ok {
			advertisedTiers = append(advertisedTiers, tier)
		}
	}
	if len(advertisedTiers) == 0 {
		t.Fatalf("%s: no tier found on %q", skillPath, modelLine)
	}

	for _, roleName := range advertisedRoles {
		def, ok := reg.Get(roleName)
		if !ok {
			t.Fatalf("advertised role %q not found in built-in registry", roleName)
		}
		if def.EnableWriteTools {
			t.Errorf("advertised debate role %q must be read-only (EnableWriteTools=false)", roleName)
		}
		for _, tier := range advertisedTiers {
			if _, err := agents.ModelPlacement(string(tier), def.Ceiling()); err != nil {
				t.Errorf("SKILL.md advertises type_name %q with tier %q, which fails ModelPlacement: %v",
					roleName, tier, err)
			}
		}
	}

	// Verify SKILL.md explicitly documents that research is capped at lite.
	if !strings.Contains(content, "research") || !strings.Contains(content, "capped at `lite`") {
		t.Errorf("%s: expected explicit note that research is capped at `lite`", skillPath)
	}

	// Dispatch critic across all four tiers (basic, lite, heavy, advisor) via
	// devcouncil_invoke_subagent and verify all succeed as read-only children.
	runner := &recordingSubAgentRunner{
		reply: func(req SubAgentRequest) (SubAgentResult, error) {
			return SubAgentResult{Summary: "POSITION: " + req.Label}, nil
		},
	}
	pipeline := tools.NewRegistry(bus.New())
	dcReg := &Registry{
		deps: Deps{
			Root:             repoRoot,
			SubAgent:         runner,
			SubagentRegistry: agents.NewRegistry(),
			SubagentMgr:      agents.NewInstanceManager(),
		},
		session: &Session{},
	}
	if err := dcReg.Register(pipeline); err != nil {
		t.Fatalf("Register: %v", err)
	}

	allTiers := []agents.Tier{agents.TierBasic, agents.TierLite, agents.TierHeavy, agents.TierAdvisor}
	criticSubs := make([]map[string]any, 0, len(allTiers))
	for i, tier := range allTiers {
		criticSubs = append(criticSubs, map[string]any{
			"type_name": "critic",
			"role":      "debate-participant-" + string(rune('A'+i)),
			"model":     string(tier),
			"prompt":    "Debate opening position. End with POSITION:",
		})
	}
	criticArgs, _ := json.Marshal(map[string]any{"subagents": criticSubs})
	criticRes := pipeline.Run(context.Background(), tools.Call{
		ID: "critic-all-tiers", Name: "devcouncil_invoke_subagent", Arguments: criticArgs,
	})
	if criticRes.IsError {
		t.Fatalf("critic fan-out across all tiers failed: %s", criticRes.Text)
	}

	runner.mu.Lock()
	if len(runner.requests) != len(allTiers) {
		t.Fatalf("dispatched %d critic sub-agents, want %d", len(runner.requests), len(allTiers))
	}
	seen := make(map[agents.Tier]bool, len(allTiers))
	for _, req := range runner.requests {
		if !req.ReadOnly {
			t.Errorf("critic child %q was not read-only", req.Label)
		}
		seen[req.Tier] = true
	}
	runner.requests = nil
	runner.mu.Unlock()
	for _, tier := range allTiers {
		if !seen[tier] {
			t.Errorf("critic fan-out missing tier %q (seen=%v)", tier, seen)
		}
	}

	// Confirm research on heavy still fails at its TierLite ceiling and
	// aborts the entire fan-out without dispatching any child.
	researchHeavyArgs, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{
				"type_name": "critic",
				"role":      "debate-participant-A",
				"model":     "lite",
				"prompt":    "Opening position.",
			},
			{
				"type_name": "research",
				"role":      "debate-participant-B",
				"model":     "heavy",
				"prompt":    "Opening position.",
			},
		},
	})
	researchHeavyRes := pipeline.Run(context.Background(), tools.Call{
		ID: "research-heavy", Name: "devcouncil_invoke_subagent", Arguments: researchHeavyArgs,
	})
	if !researchHeavyRes.IsError {
		t.Fatalf("expected research on heavy to fail, got success: %s", researchHeavyRes.Text)
	}
	for _, want := range []string{"above", "Nothing was dispatched"} {
		if !strings.Contains(researchHeavyRes.Text, want) {
			t.Errorf("research on heavy refusal %q missing %q", researchHeavyRes.Text, want)
		}
	}
	runner.mu.Lock()
	if len(runner.requests) != 0 {
		t.Fatalf("dispatched %d sub-agents despite research/heavy ceiling refusal", len(runner.requests))
	}
	runner.mu.Unlock()

	// Confirm research remains valid for basic and lite participants.
	researchLiteArgs, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{
				"type_name": "research",
				"role":      "debate-participant-A",
				"model":     "basic",
				"prompt":    "Opening position.",
			},
			{
				"type_name": "research",
				"role":      "debate-participant-B",
				"model":     "lite",
				"prompt":    "Opening position.",
			},
		},
	})
	researchLiteRes := pipeline.Run(context.Background(), tools.Call{
		ID: "research-lite", Name: "devcouncil_invoke_subagent", Arguments: researchLiteArgs,
	})
	if researchLiteRes.IsError {
		t.Fatalf("expected research on basic/lite to succeed, got error: %s", researchLiteRes.Text)
	}
}
