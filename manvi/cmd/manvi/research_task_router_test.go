//go:build research_task_router

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestTaskRouterMechanicalEffortPlacement(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")

	p := &modelProvider{
		reasons: map[string][]string{
			"lite-model":  {"none", "low", "medium", "high"},
			"heavy-model": {"none", "low", "medium", "high"},
		},
		answer: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
			return llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
			}, nil
		},
	}
	models := llm.NewRegistry()
	if err := models.Register(p); err != nil {
		t.Fatal(err)
	}
	r := &subAgentRunner{}
	cfg := subAgentConfig{
		provider:      p,
		models:        models,
		model:         "heavy-model",
		effort:        "high",
		effortCeiling: "high",
		tiers: agents.TierProfile{
			agents.TierLite:  {Model: "lite-model", Effort: "high"},
			agents.TierHeavy: {Model: "heavy-model", Effort: "high"},
		},
		registry:     surfaceRegistry(t),
		systemPrompt: "PARENT",
		meter:        &subAgentMeter{},
	}
	r.attach(cfg)

	placed, err := r.placeOnTier(&cfg, devcouncil.SubAgentRequest{
		Label:      "mech",
		Tier:       agents.TierLite,
		Mechanical: true,
	})
	if err != nil {
		t.Fatalf("placeOnTier mechanical: %v", err)
	}
	if placed.model != "lite-model" {
		t.Fatalf("placed.model = %q, want lite-model", placed.model)
	}
	if placed.effort != "low" {
		t.Fatalf("placed.effort = %q, want low", placed.effort)
	}
	if placed.effortCeiling != "medium" {
		t.Fatalf("placed.effortCeiling = %q, want medium (capped to at most 1 climb)", placed.effortCeiling)
	}
}

func TestTaskRouterCoordinatedEscalationAtMostOnce(t *testing.T) {
	t.Run("refusal climbs effort once on TierLite without cold-cache tier switch", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		p := &modelProvider{
			reasons: map[string][]string{
				"lite-model":  {"none", "low", "medium", "high"},
				"heavy-model": {"none", "low", "medium", "high"},
			},
			answer: func(_ context.Context, req llm.Request, n int) (llm.Response, error) {
				if n <= 2 {
					// Initial + bounded empty-reply bounce triggers progress refusal escalation.
					resp := endTurn("")
					resp.Usage = llm.Usage{InputTokens: 10, OutputTokens: 1}
					return resp, nil
				}
				return endTurn("recovered at medium"), nil
			},
		}
		models := llm.NewRegistry()
		if err := models.Register(p); err != nil {
			t.Fatal(err)
		}
		r := &subAgentRunner{}
		r.attach(subAgentConfig{
			provider:      p,
			models:        models,
			model:         "heavy-model",
			effort:        "high",
			effortCeiling: "high",
			tiers: agents.TierProfile{
				agents.TierLite:  {Model: "lite-model"},
				agents.TierHeavy: {Model: "heavy-model"},
			},
			registry:     surfaceRegistry(t),
			systemPrompt: "PARENT",
			meter:        &subAgentMeter{},
		})

		res, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
			Label:      "mech-worker",
			Prompt:     "apply fix",
			Tier:       agents.TierLite,
			Role:       agents.Definition{Name: "builder", EnableWriteTools: true, Tier: agents.TierHeavy},
			Mechanical: true,
			Escalation: devcouncil.NewEscalationBudget(1),
		})
		if err != nil {
			t.Fatalf("RunSubAgent failed: %v", err)
		}
		reqs := p.requests()
		if len(reqs) != 3 {
			t.Fatalf("expected 3 requests (initial + empty bounce + 1 effort climb), got %d", len(reqs))
		}
		if reqs[0].Model != "lite-model" || reqs[0].Effort != "low" {
			t.Fatalf("attempt 1 = (%s, %s), want (lite-model, low)", reqs[0].Model, reqs[0].Effort)
		}
		if reqs[2].Model != "lite-model" || reqs[2].Effort != "medium" {
			t.Fatalf("escalated attempt = (%s, %s), want (lite-model, medium)", reqs[2].Model, reqs[2].Effort)
		}
		if len(res.Escalations) != 1 || res.Escalations[0].ColdCache {
			t.Fatalf("expected 1 intra-model escalation, got %+v", res.Escalations)
		}
	})

	t.Run("verification failure climbs tier once from TierLite to TierHeavy and excludes TierMain", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		p := &modelProvider{
			reasons: map[string][]string{
				"lite-model":  {"none", "low", "medium", "high"},
				"heavy-model": {"none", "low", "medium", "high"},
				"main-model":  {"none", "low", "medium", "high"},
			},
			answer: func(_ context.Context, req llm.Request, _ int) (llm.Response, error) {
				if req.Model == "lite-model" {
					// Missing verdict marker triggers TriggerVerificationFailure.
					return llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "not sure"}}},
						StopReason: llm.StopEndTurn,
					}, nil
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "VERDICT-nonce: PASS"}}},
					StopReason: llm.StopEndTurn,
				}, nil
			},
		}
		models := llm.NewRegistry()
		if err := models.Register(p); err != nil {
			t.Fatal(err)
		}
		r := &subAgentRunner{}
		r.attach(subAgentConfig{
			provider:      p,
			models:        models,
			model:         "main-model",
			effort:        "high",
			effortCeiling: "high",
			tiers: agents.TierProfile{
				agents.TierLite:  {Model: "lite-model"},
				agents.TierHeavy: {Model: "heavy-model"},
				agents.TierMain:  {Model: "main-model"},
			},
			registry:     surfaceRegistry(t),
			systemPrompt: "PARENT",
			meter:        &subAgentMeter{},
			verdictNonce: func() string { return "nonce" },
		})

		res, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
			Label:      "verdict-worker",
			Prompt:     "verify edit",
			Tier:       agents.TierLite,
			Verdict:    "VERDICT",
			Role:       agents.Definition{Name: "builder", EnableWriteTools: true, Tier: agents.TierHeavy},
			Mechanical: true,
			Escalation: devcouncil.NewEscalationBudget(1),
		})
		if err != nil {
			t.Fatalf("RunSubAgent failed: %v", err)
		}
		if p.count("lite-model") != 1 || p.count("heavy-model") != 1 || p.count("main-model") != 0 {
			t.Fatalf("unexpected model call counts: lite=%d heavy=%d main=%d",
				p.count("lite-model"), p.count("heavy-model"), p.count("main-model"))
		}
		if len(res.Escalations) != 1 || res.Escalations[0].To != agents.TierHeavy || !res.Escalations[0].ColdCache {
			t.Fatalf("expected 1 cold-cache escalation to heavy, got %+v", res.Escalations)
		}
		if !strings.Contains(res.Summary, "escalated from lite to heavy") {
			t.Fatalf("summary missing escalation note: %q", res.Summary)
		}
	})
}
