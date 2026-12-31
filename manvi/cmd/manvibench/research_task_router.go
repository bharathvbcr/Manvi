//go:build research_task_router

package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func taskRouterDevMapBin(req EpisodeRequest) string {
	if !agents.TaskRouterEnabled() || !req.DevMapEnabled {
		return ""
	}
	return req.DevMapBin
}

// taskRouterActive reports whether this run routes sub-agents by tier.
func taskRouterActive() bool { return agents.TaskRouterEnabled() }

func taskRouterTierProfile(provider llm.Provider, model, liteModel, heavyModel string) agents.TierProfile {
	if !agents.TaskRouterEnabled() || provider == nil {
		return nil
	}
	lite := strings.TrimSpace(liteModel)
	heavy := strings.TrimSpace(heavyModel)
	base := strings.TrimSpace(model)
	if lite != "" || heavy != "" {
		if heavy == "" {
			heavy = base
		}
		if lite == "" {
			lite = base
		}
		profile := agents.TierProfile{}
		if lite != "" {
			profile[agents.TierLite] = agents.TierSpec{Model: lite}
		}
		if heavy != "" {
			profile[agents.TierHeavy] = agents.TierSpec{Model: heavy}
		}
		if len(profile) > 0 {
			return profile
		}
	}
	defaults := agents.DefaultTierProfile()
	profile := agents.TierProfile{}
	for tier, spec := range defaults {
		if _, ok := provider.Capability(spec.Model); ok {
			profile[tier] = spec
		}
	}
	if len(profile) > 0 {
		return profile
	}
	if base == "" {
		return nil
	}
	return agents.TierProfile{
		agents.TierHeavy: {Model: base},
		agents.TierLite:  {Model: base},
	}
}

type benchChildPlacement struct {
	provider      llm.Provider
	model         string
	effort        string
	effortCeiling string
	effortPlan    agent.EffortPlan
}

func resolveBenchChildPlacement(cfg *benchSubAgentConfig, req devcouncil.SubAgentRequest, effortOverride string) (benchChildPlacement, error) {
	provider := cfg.provider
	model := cfg.model
	effort := cfg.effort

	if req.Tier != "" && len(cfg.tiers) > 0 {
		if spec, ok := cfg.tiers[req.Tier]; ok && strings.TrimSpace(spec.Model) != "" {
			if name := strings.TrimSpace(spec.Provider); name != "" && name != cfg.provider.Name() {
				if cfg.models == nil {
					return benchChildPlacement{}, fmt.Errorf("sub-agent %q cannot run: tier %s provider %q not available", req.Label, req.Tier, name)
				}
				p, held := cfg.models.Get(name)
				if !held {
					return benchChildPlacement{}, fmt.Errorf("sub-agent %q cannot run: tier %s provider %q not registered", req.Label, req.Tier, name)
				}
				provider = p
			}
			model = spec.Model
			if spec.Effort != "" {
				effort = spec.Effort
			}
		}
	}

	capability, served := provider.Capability(model)
	if !served {
		return benchChildPlacement{}, fmt.Errorf("sub-agent %q cannot run: provider %q does not serve model %q", req.Label, provider.Name(), model)
	}

	if effortOverride != "" {
		return benchChildPlacement{
			provider:      provider,
			model:         model,
			effort:        effortOverride,
			effortCeiling: "",
		}, nil
	}

	if effort != "" && capability.Validate(llm.Request{Model: model, Effort: effort}) != nil {
		effort = ""
	}
	plan, baseEffort, err := agent.PlanMechanicalTierEffort(capability, effort, cfg.effortCeiling, req.Mechanical)
	if err != nil {
		return benchChildPlacement{}, fmt.Errorf("sub-agent %q cannot plan effort on %q: %w", req.Label, model, err)
	}
	ceiling := ""
	if plan.Escalates() {
		if req.Mechanical {
			if next, ok := plan.Next(baseEffort); ok {
				ceiling = next
			}
		} else {
			ceiling = cfg.effortCeiling
		}
	}
	return benchChildPlacement{
		provider:      provider,
		model:         model,
		effort:        baseEffort,
		effortCeiling: ceiling,
		effortPlan:    plan,
	}, nil
}

func benchEscalationTrigger(outcome agent.Outcome, summary string) (agents.EscalationTrigger, string) {
	switch {
	case outcome.Sensor == agent.SensorFailed && outcome.BouncesExhausted:
		return agents.TriggerVerificationFailure, fmt.Sprintf("verification failed after %d bounce(s)", outcome.Bounces)
	case outcome.MalformedExhausted:
		return agents.TriggerRepeatRefusal, fmt.Sprintf("malformed tool calls exhausted (%d)", outcome.Malformed)
	case outcome.TruncatedBySteps:
		return agents.TriggerProgressRefusal, fmt.Sprintf("step ceiling (%d) reached before turn finished", maxBenchSubAgentSteps)
	case summary == "":
		return agents.TriggerProgressRefusal, fmt.Sprintf("empty summary after %d step(s)", outcome.Steps)
	default:
		return "", ""
	}
}

func benchCapabilityLookup(cfg *benchSubAgentConfig) func(agents.TierSpec) (llm.Capability, bool) {
	return func(spec agents.TierSpec) (llm.Capability, bool) {
		provider := cfg.provider
		if name := strings.TrimSpace(spec.Provider); name != "" && name != cfg.provider.Name() {
			if cfg.models == nil {
				return llm.Capability{}, false
			}
			var ok bool
			provider, ok = cfg.models.Get(name)
			if !ok {
				return llm.Capability{}, false
			}
		}
		if provider == nil {
			return llm.Capability{}, false
		}
		return provider.Capability(spec.Model)
	}
}

func runBenchChildAttempt(
	ctx context.Context,
	cfg *benchSubAgentConfig,
	req devcouncil.SubAgentRequest,
	childTools *tools.Registry,
	placed benchChildPlacement,
	meter *SubAgentMeter,
) (devcouncil.SubAgentResult, agent.Outcome, error) {
	repoPath := cfg.repoPath
	if wt := strings.TrimSpace(req.WorktreePath); wt != "" {
		repoPath = wt
	}
	childLog := session.NewLog()
	loop, err := harnessrun.NewTurnLoop(ctx, harnessrun.TurnFace{
		MaxSteps: maxBenchSubAgentSteps,
	}, harnessrun.TurnDeps{
		Provider:        placed.provider,
		Models:          cfg.models,
		Model:           placed.model,
		Effort:          placed.effort,
		EffortCeiling:   placed.effortCeiling,
		SystemPrompt:    cfg.systemPrompt,
		CoreToolsOnly:   cfg.coreToolsOnly,
		AssertInvariant: cfg.assertInvariant,
		SessionID:       cfg.sessionID,
		RepoPath:        repoPath,
		Log:             childLog,
		Tools:           childTools,
	})
	if err != nil {
		return devcouncil.SubAgentResult{}, agent.Outcome{}, fmt.Errorf("manvibench: build sub-agent loop: %w", err)
	}

	outcome, runErr := loop.Run(ctx, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: req.Prompt}},
	})
	usage := subAgentUsageFromOutcome(placed.provider, placed.model, outcome)
	res := devcouncil.SubAgentResult{
		Summary:        strings.TrimSpace(outcome.Final.Text()),
		Steps:          outcome.Steps,
		Usage:          usage,
		Wrote:          outcome.Wrote,
		WroteTruncated: outcome.WroteTruncated,
	}
	meter.Record(res)
	return res, outcome, runErr
}

func (r *meteredSubAgentRunner) runWithTaskRouter(
	ctx context.Context,
	cfg *benchSubAgentConfig,
	req devcouncil.SubAgentRequest,
	childTools *tools.Registry,
	meter *SubAgentMeter,
) (devcouncil.SubAgentResult, error, bool) {
	if !agents.TaskRouterEnabled() {
		return devcouncil.SubAgentResult{}, nil, false
	}

	placed, err := resolveBenchChildPlacement(cfg, req, "")
	if err != nil {
		return devcouncil.SubAgentResult{}, err, true
	}

	firstRes, firstOutcome, firstErr := runBenchChildAttempt(ctx, cfg, req, childTools, placed, meter)
	if firstErr != nil {
		return firstRes, fmt.Errorf("sub-agent %q failed: %w", req.Label, firstErr), true
	}

	trigger, evidence := benchEscalationTrigger(firstOutcome, firstRes.Summary)
	if trigger == "" {
		return firstRes, nil, true
	}

	role := req.Role
	if role.Name == "" && !role.EnableWriteTools && !req.ReadOnly {
		role.EnableWriteTools = true
	}

	var esc agent.CoordinatedEscalator
	action, escErr := esc.HandleTrigger(
		cfg.tiers,
		req.Tier,
		role,
		placed.effort,
		placed.effortPlan,
		cfg.effortCeiling,
		trigger,
		benchCapabilityLookup(cfg),
	)
	if escErr != nil || !action.Escalated {
		if firstRes.Summary == "" {
			return firstRes, fmt.Errorf("sub-agent %q ran %d step(s) and produced no answer", req.Label, firstOutcome.Steps), true
		}
		return firstRes, nil, true
	}
	if req.Escalation != nil && !req.Escalation.Take() {
		if firstRes.Summary == "" {
			return firstRes, fmt.Errorf("sub-agent %q ran %d step(s) and produced no answer", req.Label, firstOutcome.Steps), true
		}
		return firstRes, nil, true
	}

	rerun := req
	rerun.Tier = action.NextTier
	rerun.Mechanical = false
	effortOverride := ""
	if !action.TierChanged {
		effortOverride = action.NextEffort
	}

	nextPlaced, placeErr := resolveBenchChildPlacement(cfg, rerun, effortOverride)
	if placeErr != nil {
		return firstRes, placeErr, true
	}

	secondRes, secondOutcome, secondErr := runBenchChildAttempt(ctx, cfg, rerun, childTools, nextPlaced, meter)
	merged := secondRes
	merged.Steps += firstRes.Steps
	merged.Usage.Add(firstRes.Usage)
	merged.Wrote, merged.WroteTruncated = tools.MergeWrites(firstRes.Wrote, firstRes.WroteTruncated, secondRes.Wrote)
	merged.WroteTruncated = merged.WroteTruncated || secondRes.WroteTruncated
	merged.Escalations = []devcouncil.Escalation{{
		Child:     req.Label,
		From:      req.Tier,
		To:        action.NextTier,
		Evidence:  evidence,
		ColdCache: action.TierChanged,
	}}
	if secondErr != nil {
		return merged, fmt.Errorf("sub-agent %q failed after escalation: %w", req.Label, secondErr), true
	}
	if merged.Summary == "" {
		return merged, fmt.Errorf("sub-agent %q ran %d step(s) and produced no answer after escalation", req.Label, secondOutcome.Steps), true
	}
	return merged, nil, true
}
