//go:build research_task_router

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func useMechanicalEffortPlan(req devcouncil.SubAgentRequest) bool {
	return agents.TaskRouterEnabled() && req.Mechanical
}

func planChildTierEffort(capability llm.Capability, effort, sessionCeiling string, mechanical bool) (agent.EffortPlan, string, string, error) {
	plan, base, err := agent.PlanMechanicalTierEffort(capability, effort, sessionCeiling, mechanical)
	if err != nil {
		return agent.EffortPlan{}, "", "", err
	}
	ceiling := sessionCeiling
	if agents.TaskRouterEnabled() && mechanical {
		if next, ok := plan.Next(base); ok {
			ceiling = next
		} else {
			ceiling = ""
		}
	}
	return plan, base, ceiling, nil
}

func escalationTriggerFor(req devcouncil.SubAgentRequest, first attemptResult) agents.EscalationTrigger {
	if (first.outcome.Sensor == agent.SensorFailed && first.outcome.BouncesExhausted) ||
		(req.Verdict != "" && !first.result.Verdict.Judged) {
		return agents.TriggerVerificationFailure
	}
	if first.outcome.MalformedExhausted {
		return agents.TriggerRepeatRefusal
	}
	return agents.TriggerProgressRefusal
}

func roleForEscalation(req devcouncil.SubAgentRequest) agents.Definition {
	role := req.Role
	if role.Name == "" && !role.EnableWriteTools && !req.ReadOnly {
		role.EnableWriteTools = true
	}
	return role
}

func tierCapabilityLookup(cfg *subAgentConfig) func(agents.TierSpec) (llm.Capability, bool) {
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

func (r *subAgentRunner) escalateWithTaskRouter(
	ctx context.Context,
	cfg *subAgentConfig,
	req devcouncil.SubAgentRequest,
	first attemptResult,
	firstErr error,
) (devcouncil.SubAgentResult, error, bool) {
	if !agents.TaskRouterEnabled() {
		return devcouncil.SubAgentResult{}, nil, false
	}

	declined := func(why string) (devcouncil.SubAgentResult, error, bool) {
		if firstErr == nil && first.result.Summary != "" {
			first.result.Summary = devcouncil.AppendSubAgentNote(first.result.Summary,
				"showed evidence of being stuck ("+first.evidence+") and was not escalated: "+why)
		}
		return first.result, firstErr, true
	}

	switch {
	case req.Tier == "":
		return declined("it was placed on the parent's model, not a tier")
	case !agents.ParsePlacement(req.ModelSpec, nil).Inherits():
		return declined("its role is pinned to a model by the operator")
	case strings.TrimSpace(req.Member) != "":
		return declined("it runs on team member " + req.Member + ", which the operator placed")
	case req.Tier == agents.TierAdvisor:
		return declined("the advisor is the top tier")
	case ctx.Err() != nil:
		return declined("the dispatch was cancelled")
	}

	trigger := escalationTriggerFor(req, first)
	role := roleForEscalation(req)

	var esc agent.CoordinatedEscalator
	action, err := esc.HandleTrigger(
		cfg.tiers,
		req.Tier,
		role,
		first.placedEffort,
		first.effortPlan,
		cfg.effortCeiling,
		trigger,
		tierCapabilityLookup(cfg),
	)
	if err != nil {
		return declined(err.Error())
	}
	if !action.Escalated {
		return declined("no effort rung or eligible tier above " + req.Tier.String() + " within role ceiling")
	}
	if !req.Escalation.Take() {
		return declined(fmt.Sprintf("this fan-out's escalation cap (%d) is spent", req.Escalation.Cap()))
	}

	rerun := req
	rerun.Tier = action.NextTier
	rerun.Mechanical = false
	rerun.Prompt = escalatedPrompt(req.Prompt, req.Tier, first)

	effortOverride := ""
	if !action.TierChanged {
		effortOverride = action.NextEffort
	}

	second, runErr := r.attemptWithEffort(ctx, cfg, rerun, effortOverride)
	record := devcouncil.Escalation{
		Child:     req.Label,
		From:      req.Tier,
		To:        action.NextTier,
		Evidence:  first.evidence,
		ColdCache: action.TierChanged,
	}
	merged := mergeAttempts(first.result, second.result)
	merged.Escalations = []devcouncil.Escalation{record}
	if second.evidence != "" {
		return merged, &devcouncil.ExhaustedError{
			Child: req.Label, From: req.Tier, To: action.NextTier, Evidence: second.evidence,
		}, true
	}
	if runErr != nil {
		var typed *devcouncil.EscalationError
		if errors.As(runErr, &typed) {
			return merged, runErr, true
		}
		return merged, &devcouncil.EscalationError{
			Child: req.Label, From: req.Tier, To: action.NextTier, Evidence: first.evidence, Err: runErr,
		}, true
	}
	if action.TierChanged {
		merged.Summary = devcouncil.AppendSubAgentNote(merged.Summary,
			"escalated from "+req.Tier.String()+" to "+action.NextTier.String()+" after "+first.evidence)
	} else {
		merged.Summary = devcouncil.AppendSubAgentNote(merged.Summary,
			"escalated effort on "+req.Tier.String()+" to "+action.NextEffort+" after "+first.evidence)
	}
	return merged, nil, true
}
