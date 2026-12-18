//go:build research_task_router

package agent

import (
	"fmt"
	"slices"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// PlanMechanicalTierEffort coordinates Study 003's task-aware router with
// PlanTierEffort.
//
// When MANVI_RESEARCH_TASK_ROUTER != "1" or mechanical is false, this delegates
// directly to PlanTierEffort(capability, tierEffort, sessionCeiling) with zero
// behavioral change.
//
// When enabled on a mechanical task (low-blast, test-covered write routed to
// TierLite), the child starts on a low reasoning rung ("low" when supported,
// unless tierEffort is already lower, else the model's lowest rung) and caps
// the effort ladder to at most one climb above base so mechanical edits avoid
// the 2.6x token / 1.8x wall-clock reasoning penalty while still allowing a
// single step up on refusal.
func PlanMechanicalTierEffort(capability llm.Capability, tierEffort, sessionCeiling string, mechanical bool) (EffortPlan, string, error) {
	if !agents.TaskRouterEnabled() || !mechanical {
		plan, err := PlanTierEffort(capability, tierEffort, sessionCeiling)
		return plan, tierEffort, err
	}

	if !capability.SupportsReasoning || len(capability.EffortLevels) == 0 {
		plan, err := PlanTierEffort(capability, tierEffort, sessionCeiling)
		return plan, tierEffort, err
	}

	// Validate explicit caller effort/ceiling against capability before choosing
	// the mechanical rung so invalid operator settings still fail closed.
	if tierEffort != "" {
		if err := capability.Validate(llm.Request{Model: capability.Model, Effort: tierEffort}); err != nil {
			return EffortPlan{}, "", err
		}
	}
	if sessionCeiling != "" && slices.Index(capability.EffortLevels, sessionCeiling) < 0 {
		return EffortPlan{}, "", fmt.Errorf("model %s/%s supports effort %v, not the ceiling %q",
			capability.Provider, capability.Model, capability.EffortLevels, sessionCeiling)
	}

	base := pickLowEffortRung(capability.EffortLevels, tierEffort)
	baseAt := slices.Index(capability.EffortLevels, base)

	// Cap effort escalation to at most one rung above base, respecting
	// sessionCeiling when provided.
	ceiling := ""
	if baseAt >= 0 && baseAt+1 < len(capability.EffortLevels) {
		oneUp := capability.EffortLevels[baseAt+1]
		if sessionCeiling == "" {
			ceiling = oneUp
		} else if ceilAt := slices.Index(capability.EffortLevels, sessionCeiling); ceilAt > baseAt {
			if ceilAt < baseAt+1 {
				ceiling = sessionCeiling
			} else {
				ceiling = oneUp
			}
		}
	}

	plan, err := PlanTierEffort(capability, base, ceiling)
	if err != nil {
		return EffortPlan{}, "", err
	}
	return plan, base, nil
}

func pickLowEffortRung(levels []string, current string) string {
	lowAt := slices.Index(levels, "low")
	if lowAt < 0 {
		lowAt = 0
	}
	if curAt := slices.Index(levels, current); curAt >= 0 && curAt < lowAt {
		return current
	}
	return levels[lowAt]
}

// CoordinatedAction describes the single escalation step chosen when a
// cheap-first sub-agent hits a repeat refusal, progress refusal, or
// verification failure.
type CoordinatedAction struct {
	// Escalated is true when either effort or tier was raised.
	Escalated bool
	// TierChanged is true when escalation moved to a higher model tier rather
	// than raising effort on the current model.
	TierChanged bool
	// NextTier is the target tier when TierChanged is true, otherwise the
	// current tier.
	NextTier agents.Tier
	// NextEffort is the target effort rung when effort was raised (or the
	// planned base effort on the new tier).
	NextEffort string
	// NextPlan is the validated EffortPlan for the escalated execution.
	NextPlan EffortPlan
}

// CoordinatedEscalator enforces Study 003's at-most-once climb across effort
// and tier escalation for a single sub-agent.
//
// On a repeat or progress refusal, it first tries a single intra-model effort
// step if the current EffortPlan can climb; on verification failure or when
// effort cannot climb further, it climbs at most once along agents.Tiers() via
// agents.NextEscalationTier (respecting role.Ceiling(), TierMain exclusion,
// and TierSpec.Same deduplication) and validates the target tier's EffortPlan
// with PlanTierEffort.
type CoordinatedEscalator struct {
	climbed bool
}

// Climbed reports whether this sub-agent has already used its single
// escalation budget.
func (e *CoordinatedEscalator) Climbed() bool {
	return e != nil && e.climbed
}

// HandleTrigger resolves at most one escalation step for trigger.
func (e *CoordinatedEscalator) HandleTrigger(
	profile agents.TierProfile,
	currentTier agents.Tier,
	role agents.Definition,
	currentEffort string,
	currentPlan EffortPlan,
	sessionCeiling string,
	trigger agents.EscalationTrigger,
	capabilityFor func(agents.TierSpec) (llm.Capability, bool),
) (CoordinatedAction, error) {
	if e == nil || e.climbed {
		return CoordinatedAction{NextTier: currentTier, NextEffort: currentEffort, NextPlan: currentPlan}, nil
	}
	switch trigger {
	case agents.TriggerRepeatRefusal, agents.TriggerProgressRefusal, agents.TriggerVerificationFailure:
	default:
		return CoordinatedAction{NextTier: currentTier, NextEffort: currentEffort, NextPlan: currentPlan}, nil
	}

	// For loop refusals, prefer a single intra-model effort climb when the
	// current plan has a rung left (avoids cold-cache tier switch).
	if trigger != agents.TriggerVerificationFailure {
		if nextEffort, ok := currentPlan.Next(currentEffort); ok {
			e.climbed = true
			return CoordinatedAction{
				Escalated:   true,
				TierChanged: false,
				NextTier:    currentTier,
				NextEffort:  nextEffort,
				NextPlan:    currentPlan,
			}, nil
		}
	}

	// Otherwise escalate tier at most once along Tiers(), skipping TierSpec.Same
	// duplicates and respecting role.Ceiling() and TierMain exclusion.
	nextTier, ok := agents.NextEscalationTier(profile, currentTier, role)
	if !ok {
		return CoordinatedAction{NextTier: currentTier, NextEffort: currentEffort, NextPlan: currentPlan}, nil
	}

	nextSpec := profile[nextTier]
	var nextPlan EffortPlan
	if capabilityFor != nil {
		if cap, hasCap := capabilityFor(nextSpec); hasCap {
			plan, err := PlanTierEffort(cap, nextSpec.Effort, sessionCeiling)
			if err != nil {
				return CoordinatedAction{}, err
			}
			nextPlan = plan
		}
	}

	e.climbed = true
	return CoordinatedAction{
		Escalated:   true,
		TierChanged: true,
		NextTier:    nextTier,
		NextEffort:  nextSpec.Effort,
		NextPlan:    nextPlan,
	}, nil
}
