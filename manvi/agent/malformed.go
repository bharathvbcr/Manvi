package agent

import (
	"slices"
	"strings"
)

// DefaultMaxMalformedTotal is the total number of steps carrying malformed tool
// calls a single turn tolerates before terminating with
// Outcome.MalformedExhausted. Unlike DefaultMaxMalformedRetries (consecutive
// malformed-only steps), this caps intermittent churn that alternates malformed
// calls with no-op valid calls.
const DefaultMaxMalformedTotal = 6

const (
	malformedActionNarrow      = "narrow_core_tools"
	malformedActionExhausted   = "exhausted"
	malformedReasonConsecutive = "consecutive"
	malformedReasonTotal       = "total"
)

// malformedDecision is what malformedController prescribes after observing one
// step's tool-call breakdown.
type malformedDecision struct {
	// escalateEffort asks chargeStep to climb one rung on EffortPlan. Never
	// set when hitOutputCap is true: adding reasoning tokens would worsen an
	// output-window truncation.
	escalateEffort bool
	// narrowTools asks the loop to enable turn-scoped CoreToolsOnly schemas
	// once per turn when not already active.
	narrowTools bool
	// exhausted stops the turn because either the consecutive or total
	// malformed cap was reached.
	exhausted bool
	// exhaustReason names which cap fired ("consecutive" or "total").
	exhaustReason string
	consecutive   int
	total         int
}

// malformedController owns per-turn malformed tool-call recovery state.
//
// It tracks both consecutive malformed-only steps and total malformed steps
// across a turn and drives a three-stage recovery ladder:
//   - Stage 1 (first malformed step): reportMalformed feedback + StallCost.
//   - Stage 2 (second consecutive malformed-only step): raise EffortPlan when
//     !hitOutputCap and narrow Loop.schemas() to CoreToolsOnly once per turn.
//   - Stage 3 (consecutive >= maxConsecutive or total >= maxTotal): exhaust
//     the turn, run finalCheck, and set Outcome.MalformedExhausted.
type malformedController struct {
	maxConsecutive int
	maxTotal       int
	consecutive    int
	total          int
	narrowed       bool
	retryTools     []string
}

func newMalformedController(maxConsecutive, maxTotal int) *malformedController {
	if maxConsecutive <= 0 {
		maxConsecutive = DefaultMaxMalformedRetries
	}
	if maxTotal <= 0 {
		maxTotal = DefaultMaxMalformedTotal
	}
	return &malformedController{
		maxConsecutive: maxConsecutive,
		maxTotal:       maxTotal,
	}
}

func (c *malformedController) observe(validCalls, malformedCalls int, retryTools []string, hitOutputCap, alreadyCoreOnly bool) malformedDecision {
	if malformedCalls <= 0 {
		c.consecutive = 0
		c.retryTools = nil
		return malformedDecision{consecutive: c.consecutive, total: c.total}
	}

	c.total++
	if validCalls > 0 {
		// Mixed step: at least one valid tool call ran, so the consecutive
		// malformed-only streak resets, while total malformed steps still
		// advance to bound intermittent churn.
		c.consecutive = 0
		c.retryTools = nil
		d := malformedDecision{consecutive: c.consecutive, total: c.total}
		if c.total >= c.maxTotal {
			d.exhausted = true
			d.exhaustReason = malformedReasonTotal
		}
		return d
	}

	c.consecutive++
	c.recordRetryTools(retryTools)
	d := malformedDecision{consecutive: c.consecutive, total: c.total}

	if c.consecutive >= c.maxConsecutive {
		d.exhausted = true
		d.exhaustReason = malformedReasonConsecutive
	} else if c.total >= c.maxTotal {
		d.exhausted = true
		d.exhaustReason = malformedReasonTotal
	}

	// Stage 2: raise reasoning effort on the second consecutive malformed-only
	// step when the failure was not caused by hitting the output cap.
	if c.consecutive >= 2 && !hitOutputCap {
		d.escalateEffort = true
	}

	// Stage 2: narrow the offered tool surface to CoreToolsOnly at most once
	// per turn (prompt-cache stability), only when another step will run.
	if c.consecutive >= 2 && !d.exhausted && !alreadyCoreOnly && !c.narrowed {
		d.narrowTools = true
	}

	return d
}

// recordRetryTools appends trimmed, non-empty, deduplicated tool names to the
// active consecutive malformed-only streak.
func (c *malformedController) recordRetryTools(names []string) {
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if slices.Contains(c.retryTools, name) {
			continue
		}
		c.retryTools = append(c.retryTools, name)
	}
}

// pinnedTools returns a sorted copy of the candidate retry tool names recorded
// during the active consecutive malformed-only streak.
func (c *malformedController) pinnedTools() []string {
	if len(c.retryTools) == 0 {
		return nil
	}
	out := slices.Clone(c.retryTools)
	slices.Sort(out)
	return out
}

// markNarrowed latches the one-shot per-turn narrowing decision so the loop
// never oscillates tool schemas across steps.
func (c *malformedController) markNarrowed() {
	c.narrowed = true
}
