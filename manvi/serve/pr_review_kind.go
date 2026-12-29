package serve

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
)

// PRReviewKind says what read the change: the first thing to know before
// deciding what a review is worth.
type PRReviewKind string

const (
	// PRReviewKindAgent: at least one reviewer persona on a language model read
	// the diff and finished.
	PRReviewKindAgent PRReviewKind = "agent"
	// PRReviewKindLappiTriage: only the local triage model read it, and it gave
	// an answer.
	PRReviewKindLappiTriage PRReviewKind = "lappi_triage"
	// PRReviewKindDeterministic: no model's reading is in this review, because
	// none was asked or none finished.
	PRReviewKindDeterministic PRReviewKind = "deterministic"
)

// prReviewKind is the kind of a review the triage router decided and completed
// reviewer personas finished. A model that was not asked, failed or abstained
// read nothing out of the change, so it does not make the review its own.
func prReviewKind(d PRTriageDecision, completed int) PRReviewKind {
	switch {
	case d.Route == PRTriageRouteEscalateLLM && completed > 0:
		return PRReviewKindAgent
	case prLappiAnswered(d.FirstPass):
		return PRReviewKindLappiTriage
	default:
		return PRReviewKindDeterministic
	}
}

func prLappiAnswered(fp PRLappiFirstPass) bool {
	return fp.Reading == lappi.ModelAnswered.String()
}

// prLappiNoAnswer is why the triage reviewer counts as failed: "" when the
// model answered.
func prLappiNoAnswer(fp PRLappiFirstPass) string {
	if prLappiAnswered(fp) {
		return ""
	}
	if fp.EscalationReason == prNoReadableDiff {
		return "no model was asked: " + prNoReadableDiff
	}
	why := "lappi-pr gave no answer (" + fp.Reading + ")"
	if fp.EscalationReason != "" {
		why += ": " + fp.EscalationReason
	}
	return sanitizeReviewText(why, 1024)
}

// prReviewKindHeadline is the first line of the review's summary, for the kinds
// a reader would otherwise take for more than they are; "" for the rest. runs
// are the reviewers that were asked, whether or not they finished.
func prReviewKindHeadline(kind PRReviewKind, d PRTriageDecision, endpointClass string, runs []dc.ReviewerRun) string {
	switch {
	case d.Route == PRTriageRouteEscalateLLM && kind == PRReviewKindLappiTriage:
		return "No reviewer finished. Only the local triage model read this change."
	case d.Route == PRTriageRouteEscalateLLM && kind == PRReviewKindDeterministic:
		// The change was sent to them, so "no model read it" could be false.
		return "No reviewer finished, so no AI review of this change is in this result. Deterministic checks only."
	case kind == PRReviewKindDeterministic && d.FirstPass.Reading == lappi.ModelAbstained.String():
		// The change was sent to the triage model, so "no model read it" would
		// be false here.
		return "Deterministic checks only. The local triage model was asked about this change and gave no answer."
	case kind == PRReviewKindDeterministic:
		return "Deterministic checks only. No AI model read this change."
	case kind == PRReviewKindAgent && endpointClass == PRReviewEndpointLoopback:
		var models []string
		for _, r := range runs {
			if r.Status != dc.ReviewerCompleted {
				continue
			}
			if m := sanitizeReviewSingleLine(strings.ReplaceAll(r.Model, "`", ""), 128); m != "" && !slices.Contains(models, m) {
				models = append(models, m)
			}
		}
		if len(models) == 0 {
			return "Reviewed by a local model."
		}
		return fmt.Sprintf("Reviewed by a local model (`%s`).", strings.Join(models, "`, `"))
	default:
		return ""
	}
}
