package serve

import (
	"context"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

const (
	// minPRReviewFitDiffBytes is the smallest diff worth asking reviewers
	// about. A ceiling that cannot carry this much is refused, not spent on a
	// review of a few lines.
	minPRReviewFitDiffBytes = 4 << 10
	// prReviewFitStep is the granularity the diff budget is searched in.
	prReviewFitStep = 1 << 10
	// maxPRReviewFitRounds bounds the search. Cutting the diff names more
	// files as omitted, whose outlines then join the prompt, so each round
	// re-checks the prompt the reviewers will actually get.
	maxPRReviewFitRounds = 4
)

// prQuoteRequirement closes every reviewer's system prompt. A finding is tied
// to the code by its quote (prAnchors.locate), and a persona whose own format
// leaves `quote` out was measured to get none back from any reviewer, so every
// finding went unanchored. This op owns that contract, so it states it last,
// after whatever format the persona spells out.
const prQuoteRequirement = `Every finding object must also carry "quote": the exact text of the line it is about, copied from the diff as shown (without the leading + or space). A finding without a quote cannot be placed on the code.`

// prReviewRequest is the request one reviewer is sent: the only place it is
// built, so what is sized for the budget is what is sent.
func prReviewRequest(p PRReviewPersona, userPrompt string) llm.Request {
	return llm.Request{
		Model:       p.Model,
		System:      strings.TrimRight(p.SystemPrompt, " \n") + "\n\n" + prQuoteRequirement,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: userPrompt}}}},
		MaxTokens:   p.MaxTokens,
		NoToolCalls: true,
		ServiceTier: p.InferenceTier,
	}
}

// knownCost is n when it was measured, and nothing when it was not: an
// unpriced call is never reported as one that cost zero.
func knownCost(n int64, known bool) *int64 {
	if !known {
		return nil
	}
	return &n
}

// fitPRReviewToBudget cuts the diff until every reviewer's reservation fits
// its equal share of what the ceiling has left. The share assumes each
// reviewer spends its whole reservation, so no reviewer can be refused for
// the spend of the ones before it. The ledger still enforces the ceiling on
// every call; this only decides, before any is made, how much diff the
// ceiling can carry.
//
// Without a price table for a reviewer's model nothing can be sized, and the
// scope is returned as it is for the ledger to judge, as before.
func (m *PRReviewModule) fitPRReviewToBudget(ctx context.Context, ledger *budget.Ledger, provider *budget.Provider, ceiling int64,
	personas []PRReviewPersona, rubric dc.ReviewRubric, params PRReviewParams, scope prDiffScope, gate prgate.Report,
	pctx prContextView, intent, root string) (prDiffScope, prContextView, *Error) {
	snap, err := ledger.Snapshot(ctx)
	if err != nil {
		return scope, pctx, &Error{Code: ErrInternal, Message: fmt.Sprintf("read budget ledger: %v", err)}
	}
	available := ceiling - snap.SpentNanoUSD - snap.RetainedNanoUSD
	n := int64(len(personas))
	share := available / n

	// worst is the largest reservation any reviewer's request would make.
	worst := func(s prDiffScope, c prContextView) (int64, bool) {
		var w int64
		for _, p := range personas {
			r, err := provider.Estimate(prReviewRequest(p, buildIsolatedPersonaPrompt(p, rubric, params, s, gate, c, intent)))
			if err != nil {
				return 0, false
			}
			w = max(w, r)
		}
		return w, true
	}
	full, priced := worst(scope, pctx)
	if !priced || full <= share {
		return scope, pctx, nil
	}

	refuse := func() *Error {
		least, _ := worst(scope.repacked(minPRReviewFitDiffBytes), pctx)
		return &Error{Code: ErrBudgetExceeded, Message: fmt.Sprintf(
			"budget ceiling %d nano-USD leaves %d for %d reviewer(s), %d each; a review of the smallest useful diff (%d bytes) needs about %d each, "+
				"and the whole diff needs about %d each (%d in total)",
			ceiling, max(available, 0), n, max(share, 0), minPRReviewFitDiffBytes, least, full, full*n)}
	}

	hi := len(scope.DiffText)
	c := pctx
	for range maxPRReviewFitRounds {
		// Largest budget, in whole steps up to hi, whose prompts all fit.
		best := -1
		lo, top := 0, hi/prReviewFitStep
		for lo <= top {
			mid := (lo + top) / 2
			if w, ok := worst(scope.repacked(mid*prReviewFitStep), c); ok && w <= share {
				best, lo = mid*prReviewFitStep, mid+1
			} else {
				top = mid - 1
			}
		}
		if best < minPRReviewFitDiffBytes {
			return scope, pctx, refuse()
		}
		fitted := scope.repacked(best)
		fc := m.buildPRContext(ctx, root, params.HeadSHA, fitted)
		if w, ok := worst(fitted, fc); ok && w <= share {
			return fitted, fc, nil
		}
		hi, c = best-prReviewFitStep, fc
	}
	return scope, pctx, refuse()
}
