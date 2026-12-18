//go:build research_task_router

package agent

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestPlanMechanicalTierEffortBypassWhenDisabled(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "0")
	cap := localLadder()

	plan, base, err := PlanMechanicalTierEffort(cap, "high", "", true)
	if err != nil {
		t.Fatalf("PlanMechanicalTierEffort: %v", err)
	}
	if base != "high" || plan.Escalates() {
		t.Fatalf("disabled bypass altered plan: base=%q escalates=%v", base, plan.Escalates())
	}
}

func TestPlanMechanicalTierEffortStartsLowAndClimbsOnce(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")
	cap := localLadder() // ["none", "low", "medium", "high"]

	plan, base, err := PlanMechanicalTierEffort(cap, "high", "high", true)
	if err != nil {
		t.Fatalf("PlanMechanicalTierEffort: %v", err)
	}
	if base != "low" {
		t.Fatalf("mechanical base = %q, want low", base)
	}
	if !plan.Escalates() {
		t.Fatal("mechanical plan should allow one climb")
	}
	next, ok := plan.Next(base)
	if !ok || next != "medium" {
		t.Fatalf("first Next(%q) = %q, %v; want medium, true", base, next, ok)
	}
	if next2, ok2 := plan.Next(next); ok2 {
		t.Fatalf("second Next(%q) = %q, true; mechanical plan must climb at most once", next, next2)
	}

	// Preserves an already-lower effort ("none") and climbs at most one rung to "low".
	planNone, baseNone, err := PlanMechanicalTierEffort(cap, "none", "high", true)
	if err != nil {
		t.Fatalf("PlanMechanicalTierEffort(none): %v", err)
	}
	if baseNone != "none" {
		t.Fatalf("base = %q, want none", baseNone)
	}
	if n, ok := planNone.Next("none"); !ok || n != "low" {
		t.Fatalf("Next(none) = %q, %v; want low, true", n, ok)
	}
	if n2, ok2 := planNone.Next("low"); ok2 {
		t.Fatalf("second climb from low = %q, true; want false", n2)
	}

	// Non-mechanical task delegates directly to PlanTierEffort.
	planNonMech, baseNonMech, err := PlanMechanicalTierEffort(cap, "medium", "high", false)
	if err != nil {
		t.Fatalf("non-mechanical PlanMechanicalTierEffort: %v", err)
	}
	if baseNonMech != "medium" || !planNonMech.Escalates() {
		t.Fatalf("non-mechanical got base=%q escalates=%v", baseNonMech, planNonMech.Escalates())
	}
}

func TestPlanMechanicalTierEffortNonReasoningAndInvalidCeiling(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")

	// Non-reasoning model yields non-escalating plan without error.
	plan, base, err := PlanMechanicalTierEffort(caps("no-reason"), "", "high", true)
	if err != nil {
		t.Fatalf("non-reasoning model returned error: %v", err)
	}
	if base != "" || plan.Escalates() {
		t.Fatalf("non-reasoning got base=%q escalates=%v", base, plan.Escalates())
	}

	// Unsupported session ceiling still fails closed.
	if _, _, err := PlanMechanicalTierEffort(reasoningCaps("low", "medium"), "", "xhigh", true); err == nil {
		t.Fatal("expected unsupported session ceiling to fail closed")
	}
}

func TestCoordinatedEscalatorClimbsEffortOrTierAtMostOnce(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")
	profile := agents.DefaultTierProfile()
	writer := agents.Definition{Name: "builder", EnableWriteTools: true, Tier: agents.TierHeavy}
	cap := localLadder()
	capFor := func(spec agents.TierSpec) (llm.Capability, bool) {
		c := cap
		c.Model = spec.Model
		return c, true
	}

	t.Run("repeat refusal climbs effort once and blocks second climb", func(t *testing.T) {
		plan, base, err := PlanMechanicalTierEffort(cap, "", "high", true)
		if err != nil {
			t.Fatal(err)
		}
		var esc CoordinatedEscalator
		act, err := esc.HandleTrigger(profile, agents.TierLite, writer, base, plan, "high", agents.TriggerRepeatRefusal, capFor)
		if err != nil {
			t.Fatal(err)
		}
		if !act.Escalated || act.TierChanged || act.NextTier != agents.TierLite || act.NextEffort != "medium" {
			t.Fatalf("first action = %+v, want intra-model climb to medium", act)
		}
		// Second trigger (even verification failure) is blocked by at-most-once budget.
		act2, err := esc.HandleTrigger(profile, agents.TierLite, writer, act.NextEffort, act.NextPlan, "high", agents.TriggerVerificationFailure, capFor)
		if err != nil {
			t.Fatal(err)
		}
		if act2.Escalated {
			t.Fatalf("second trigger escalated: %+v; must climb at most once", act2)
		}
	})

	t.Run("verification failure escalates tier lite to heavy once with valid EffortPlan", func(t *testing.T) {
		plan, base, err := PlanMechanicalTierEffort(cap, "", "high", true)
		if err != nil {
			t.Fatal(err)
		}
		var esc CoordinatedEscalator
		act, err := esc.HandleTrigger(profile, agents.TierLite, writer, base, plan, "high", agents.TriggerVerificationFailure, capFor)
		if err != nil {
			t.Fatal(err)
		}
		if !act.Escalated || !act.TierChanged || act.NextTier != agents.TierHeavy {
			t.Fatalf("verification failure action = %+v, want tier climb to heavy", act)
		}
		if !esc.Climbed() {
			t.Fatal("Climbed() = false after escalation")
		}
	})

	t.Run("same model across lite and heavy skips duplicate cold-cache rerun", func(t *testing.T) {
		sameProfile := agents.TierProfile{
			agents.TierLite:  {Model: "claude-sonnet-5-5"},
			agents.TierHeavy: {Model: "claude-sonnet-5-5"},
		}
		var esc CoordinatedEscalator
		act, err := esc.HandleTrigger(sameProfile, agents.TierLite, writer, "", EffortPlan{}, "", agents.TriggerVerificationFailure, capFor)
		if err != nil {
			t.Fatal(err)
		}
		if act.Escalated {
			t.Fatalf("expected TierSpec.Same to prevent duplicate rerun, got %+v", act)
		}
	})
}
