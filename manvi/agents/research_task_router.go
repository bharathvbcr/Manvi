//go:build research_task_router

package agents

import (
	"os"
	"strings"
)

// ResearchTaskRouterEnv is the runtime opt-in environment variable gating the
// Study 003 task-aware DevMap router and selective fan-out prototype.
//
// Even when compiled with `-tags research_task_router`, all routing and
// fan-out decisions bypass the prototype and match static Route unless this
// variable is set to "1".
const ResearchTaskRouterEnv = "MANVI_RESEARCH_TASK_ROUTER"

// TaskRouterEnabled reports whether the runtime opt-in flag
// MANVI_RESEARCH_TASK_ROUTER=1 is active.
func TaskRouterEnabled() bool {
	return strings.TrimSpace(os.Getenv(ResearchTaskRouterEnv)) == "1"
}

// BlastSignals carries pre-dispatch structural complexity metrics extracted
// from DevMap's `Blast` payload (DevCouncil/backend/go_orchestrator/dc/devmap/blast.go).
//
// A nil *BlastSignals or one with TimedOut == true indicates that pre-dispatch
// DevMap inspection was absent or exceeded its budget, in which case the router
// falls back to Manvi's existing static Route behavior.
type BlastSignals struct {
	// ImpactedFiles is the count of distinct files reached by the change's
	// inbound call-graph walk (including changed files).
	ImpactedFiles int `json:"impacted_files"`
	// ImpactedSymbols is the count of symbols reached by the inbound walk
	// (len(Blast.Impacted)).
	ImpactedSymbols int `json:"impacted_symbols"`
	// AffectedTests is the count of test-bearing files reached by the walk
	// (len(Blast.Tests)).
	AffectedTests int `json:"affected_tests"`
	// MaxDistance is the maximum call-graph hop distance across Blast.Impacted.
	MaxDistance int `json:"max_distance"`
	// Complete mirrors Blast.Complete: false whenever any Unavailable or
	// Unattributed signal makes the blast a lower bound.
	Complete bool `json:"complete"`
	// UnavailableCount is len(Blast.Unavailable).
	UnavailableCount int `json:"unavailable_count"`
	// TimedOut is true when pre-dispatch DevMap blast collection timed out.
	TimedOut bool `json:"timed_out,omitempty"`
}

// DispatchContext extends the static inputs of Route with optional pre-dispatch
// DevMap blast signals and verifier presence for selective fan-out.
type DispatchContext struct {
	Role        Definition
	ReadOnly    bool
	Verdict     bool
	Width       int
	Blast       *BlastSignals
	HasVerifier bool
}

// TaskRouterPolicy holds the structural thresholds for cheap-first routing and
// selective Best-of-N (N=2) fan-out.
type TaskRouterPolicy struct {
	// MaxMechanicalImpactedFiles is the largest impacted file count eligible
	// for cheap-first TierLite write dispatch.
	MaxMechanicalImpactedFiles int
	// MaxMechanicalImpactedSymbols is the largest impacted symbol count
	// eligible for cheap-first TierLite write dispatch.
	MaxMechanicalImpactedSymbols int
	// MaxMechanicalDistance is the deepest call-graph hop distance eligible
	// for cheap-first TierLite write dispatch.
	MaxMechanicalDistance int
	// MinMechanicalTests is the minimum affected test count required before
	// sending a write sub-agent to TierLite first.
	MinMechanicalTests int

	// FanoutHighRiskFiles triggers selective N=2 fan-out when ImpactedFiles
	// is at or above this threshold (with a verifier present).
	FanoutHighRiskFiles int
	// FanoutHighRiskSymbols triggers selective N=2 fan-out when ImpactedSymbols
	// is at or above this threshold (with a verifier present).
	FanoutHighRiskSymbols int
	// FanoutHighRiskDistance triggers selective N=2 fan-out when MaxDistance
	// is at or above this threshold (with a verifier present).
	FanoutHighRiskDistance int
}

// DefaultTaskRouterPolicy returns the pre-registered Study 003 thresholds.
func DefaultTaskRouterPolicy() TaskRouterPolicy {
	return TaskRouterPolicy{
		MaxMechanicalImpactedFiles:   2,
		MaxMechanicalImpactedSymbols: 6,
		MaxMechanicalDistance:        1,
		MinMechanicalTests:           1,
		FanoutHighRiskFiles:          5,
		FanoutHighRiskSymbols:        12,
		FanoutHighRiskDistance:       3,
	}
}

// RouteDecision is the output of the task-aware router.
type RouteDecision struct {
	// Tier is the selected starting tier for the sub-agent, always bounded by
	// role.Ceiling() and never TierMain.
	Tier Tier
	// Mechanical is true when a write-capable child was routed cheap-first to
	// TierLite based on low-blast, test-covered DevMap signals.
	Mechanical bool
	// FanoutN is the candidate count for selective fan-out: 1 by default, or 2
	// when a write child exceeds high-risk blast thresholds and a verifier is
	// present.
	FanoutN int
	// Fallback is true when the router bypassed the prototype (runtime flag
	// disabled, or DevMap blast absent/timed out) and used static Route.
	Fallback bool
	// Reason is a short human-readable explanation of the routing decision.
	Reason string
}

// RouteWithContext routes a sub-agent using DefaultTaskRouterPolicy.
func RouteWithContext(ctx DispatchContext) RouteDecision {
	return RouteTask(ctx, DefaultTaskRouterPolicy())
}

// RouteTask decides the starting tier and selective fan-out width for a
// sub-agent under policy.
//
// Guardrails:
//   - When MANVI_RESEARCH_TASK_ROUTER != "1", falls back to static Route with N=1.
//   - When ctx.Blast is nil or TimedOut, falls back to static Route with N=1.
//   - Never routes above role.Ceiling() (which falls back to PermissionCeiling()).
//   - Never routes any child to TierMain.
func RouteTask(ctx DispatchContext, policy TaskRouterPolicy) RouteDecision {
	staticTier := clampChildTier(Route(ctx.Role, ctx.ReadOnly, ctx.Verdict, ctx.Width), ctx.Role)

	if !TaskRouterEnabled() {
		return RouteDecision{
			Tier:     staticTier,
			FanoutN:  1,
			Fallback: true,
			Reason:   "research_task_router disabled via " + ResearchTaskRouterEnv,
		}
	}
	if ctx.Blast == nil || ctx.Blast.TimedOut {
		return RouteDecision{
			Tier:     staticTier,
			FanoutN:  1,
			Fallback: true,
			Reason:   "devmap blast absent or timed out; using static Route",
		}
	}

	readOnly := ctx.ReadOnly || !ctx.Role.EnableWriteTools
	if ctx.Verdict || readOnly {
		return RouteDecision{
			Tier:    staticTier,
			FanoutN: 1,
			Reason:  "read-only or verdict dispatch retains static Route",
		}
	}

	b := ctx.Blast
	if isMechanicalWrite(b, policy) {
		tier := clampChildTier(TierLite, ctx.Role)
		return RouteDecision{
			Tier:       tier,
			Mechanical: true,
			FanoutN:    1,
			Reason:     "low-blast test-covered write routed cheap-first to lite",
		}
	}

	tier := clampChildTier(TierHeavy, ctx.Role)
	fanoutN := selectiveFanoutForWrite(b, ctx.HasVerifier, policy)
	reason := "high-blast or untested write reserved for heavy"
	if !b.Complete || b.UnavailableCount > 0 {
		reason = "incomplete devmap blast reserved for heavy"
	} else if b.AffectedTests < policy.MinMechanicalTests {
		reason = "write without nearby test coverage reserved for heavy"
	}
	return RouteDecision{
		Tier:    tier,
		FanoutN: fanoutN,
		Reason:  reason,
	}
}

// SelectiveFanoutWidth returns the candidate count (1 or 2) for ctx under
// policy. It runs N=1 by default and returns N=2 only when the router is
// enabled, the child is a non-verdict writer, a verifier is present, and
// DevMap blast signals are present and exceed high-risk thresholds.
func SelectiveFanoutWidth(ctx DispatchContext, policy TaskRouterPolicy) int {
	return RouteTask(ctx, policy).FanoutN
}

func isMechanicalWrite(b *BlastSignals, p TaskRouterPolicy) bool {
	if b == nil || b.TimedOut || !b.Complete || b.UnavailableCount > 0 {
		return false
	}
	if b.ImpactedFiles < 0 || b.ImpactedSymbols < 0 || b.MaxDistance < 0 || b.AffectedTests < 0 {
		return false
	}
	return b.ImpactedFiles <= p.MaxMechanicalImpactedFiles &&
		b.ImpactedSymbols <= p.MaxMechanicalImpactedSymbols &&
		b.MaxDistance <= p.MaxMechanicalDistance &&
		b.AffectedTests >= p.MinMechanicalTests
}

func selectiveFanoutForWrite(b *BlastSignals, hasVerifier bool, p TaskRouterPolicy) int {
	if !hasVerifier || b == nil || b.TimedOut {
		return 1
	}
	highRisk := (p.FanoutHighRiskFiles > 0 && b.ImpactedFiles >= p.FanoutHighRiskFiles) ||
		(p.FanoutHighRiskSymbols > 0 && b.ImpactedSymbols >= p.FanoutHighRiskSymbols) ||
		(p.FanoutHighRiskDistance > 0 && b.MaxDistance >= p.FanoutHighRiskDistance)
	if highRisk {
		return 2
	}
	return 1
}

// clampChildTier enforces role.Ceiling() (which falls back to
// PermissionCeiling() when no explicit tier is declared) and ensures no child
// is ever placed on TierMain.
func clampChildTier(routed Tier, role Definition) Tier {
	ceiling := role.Ceiling()
	if ceiling == TierMain {
		ceiling = TierHeavy
	}
	if routed == TierMain {
		routed = TierHeavy
	}
	if ceiling.Rank() >= 0 && routed.Rank() > ceiling.Rank() {
		return ceiling
	}
	return routed
}

// EscalationTrigger names the evidence event that requests a tier or effort
// climb for a cheap-first sub-agent.
type EscalationTrigger string

const (
	TriggerRepeatRefusal       EscalationTrigger = "repeat_refusal"
	TriggerProgressRefusal     EscalationTrigger = "progress_refusal"
	TriggerVerificationFailure EscalationTrigger = "verification_failure"
)

// NextEscalationTier returns the nearest tier strictly above from along
// Tiers() that:
//   - is not TierMain (children never run on TierMain),
//   - does not exceed role.Ceiling() (or PermissionCeiling() when unstated),
//   - has a non-empty model in profile, and
//   - runs a different model/provider than profile[from] (skipping any tier
//     where TierSpec.Same holds so the harness never re-runs the same model on
//     a cold cache).
func NextEscalationTier(profile TierProfile, from Tier, role Definition) (Tier, bool) {
	if len(profile) == 0 || from.Rank() < 0 {
		return "", false
	}
	current, ok := profile[from]
	if !ok || strings.TrimSpace(current.Model) == "" {
		return "", false
	}
	ceiling := role.Ceiling()
	if ceiling == TierMain {
		ceiling = TierHeavy
	}
	if ceiling.Rank() < 0 {
		return "", false
	}

	for _, candidate := range Tiers() {
		if candidate.Rank() <= from.Rank() {
			continue
		}
		if candidate == TierMain {
			continue
		}
		if candidate.Rank() > ceiling.Rank() {
			break
		}
		spec, held := profile[candidate]
		if !held || strings.TrimSpace(spec.Model) == "" || spec.Same(current) {
			continue
		}
		return candidate, true
	}
	return "", false
}

// EscalationState enforces at-most-once tier escalation for a single child
// sub-agent across loop refusals and verification failures.
type EscalationState struct {
	Escalated bool
	FromTier  Tier
	ToTier    Tier
	Trigger   EscalationTrigger
}

// EscalateOnce climbs at most once from current along Tiers() when trigger is
// a recognized failure/refusal signal. Subsequent calls always return "", false.
func (s *EscalationState) EscalateOnce(profile TierProfile, current Tier, role Definition, trigger EscalationTrigger) (Tier, bool) {
	if s == nil || s.Escalated {
		return "", false
	}
	switch trigger {
	case TriggerRepeatRefusal, TriggerProgressRefusal, TriggerVerificationFailure:
	default:
		return "", false
	}
	next, ok := NextEscalationTier(profile, current, role)
	if !ok {
		return "", false
	}
	s.Escalated = true
	s.FromTier = current
	s.ToTier = next
	s.Trigger = trigger
	return next, true
}
