package serve

import (
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// minPRReviewerSteps is the least a tight budget lowers a reviewer's step
// allowance to: one reply that may call tools, and one to answer with what
// they returned. A review that was only ever given one step keeps it.
const minPRReviewerSteps = 2

// prReviewerSteps is how many model calls one reviewer may make. The budget
// reserves a whole call for each, so on a tight ceiling the allowance is
// lowered from asked before any context or diff is left out.
type prReviewerSteps struct {
	granted, asked int
}

func newPRReviewerSteps(asked int) prReviewerSteps {
	asked = max(asked, 1)
	return prReviewerSteps{granted: asked, asked: asked}
}

// floor is the least the budget may lower the allowance to.
func (s prReviewerSteps) floor() int { return min(minPRReviewerSteps, s.asked) }

func (s prReviewerSteps) lowered() bool { return s.granted < s.asked }

// promptNote tells a reviewer its allowance when the budget lowered it. A
// reviewer that still calls a tool on its last step has written no review and
// is counted as failed, so one with fewer steps than usual is told. At the
// full allowance the prompt says nothing, as before.
func (s prReviewerSteps) promptNote() string {
	if !s.lowered() {
		return ""
	}
	return fmt.Sprintf("\n--- Reply limit for this review ---\nYou have at most %d replies in total, counting every reply that calls a tool. "+
		"Ask for everything you need to look up together, and make your last reply the JSON review with no tool call.\n", s.granted)
}

// recordNote says in the signed record that the budget lowered the allowance.
func (s prReviewerSteps) recordNote() string {
	if !s.lowered() {
		return ""
	}
	return fmt.Sprintf(" The budget ceiling lowered each reviewer's allowance from %d steps to %d.", s.asked, s.granted)
}

// prReviewRequester builds the request a reviewer is sent for a scope, a
// context and a step allowance. RunPRReview makes one and uses it both to size
// the review and to run it, so what is sized is what is sent.
type prReviewRequester func(p PRReviewPersona, s prDiffScope, c prContextView, steps prReviewerSteps) llm.Request
