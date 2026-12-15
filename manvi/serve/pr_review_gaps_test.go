package serve

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

// reviewRaw runs one review with the caller's own budget envelope and returns
// the response as the wire carries it, success or not.
func reviewRaw(t *testing.T, mod *PRReviewModule, params PRReviewParams) Response {
	t.Helper()
	if params.EgressConsent == nil {
		params.EgressConsent = &PRReviewEgressConsent{Approved: true}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "r", Op: OpWorkReviewPR, Params: raw})[0]
}

// reserveFor is what the budget ledger reserves, at the default model's flex
// price, for a request body of bodyBytes and the least reply bound a default
// reviewer can be given: its model's output limit lowered to the floor.
func reserveFor(t *testing.T, bodyBytes int) int64 {
	t.Helper()
	prices, ok := bedrock.New(bedrock.Config{Region: "us-east-1"}, nil).PriceOf(bedrock.DefaultModel)
	if !ok {
		t.Fatalf("no price table for %s", bedrock.DefaultModel)
	}
	n, err := prices.ReserveForTier(llm.ServiceTierFlex, bodyBytes, outputFloor(prReviewOutputTokens(bedrock.DefaultModel, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A ceiling that covers part of the diff used to refuse the whole review
// before any reviewer ran. The diff is now cut to what every reviewer's
// reservation fits, and what was cut is named as omitted for budget.
func TestPRReviewFitsTheDiffToTheBudgetInsteadOfRefusing(t *testing.T) {
	root, base, head := budgetRepo(t, 24, 12<<10)
	mod, calls := reviewModuleWith(t, nil)
	// Less than one reviewer's full-diff request reserves, so the unfitted
	// review is refused outright; two default reviewers share it.
	ceiling := reserveFor(t, 120<<10)
	resp := reviewRaw(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: ceiling}})
	if !resp.OK {
		t.Fatalf("review refused: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || len(*calls) != 2 {
		t.Fatalf("ok=%v calls=%d summary=%q", res.OK, len(*calls), res.Summary)
	}
	// The output allowance goes before the diff: each default reviewer was
	// lowered from its model's limit, and the result says so.
	if len(res.Budget.ReviewerOutput) != 2 {
		t.Fatalf("reviewer_output = %+v, want one entry per reviewer", res.Budget.ReviewerOutput)
	}
	for _, a := range res.Budget.ReviewerOutput {
		if !a.LoweredForBudget || a.Requested || a.MaxTokens != outputFloor(prReviewOutputTokens(bedrock.DefaultModel, 0)) {
			t.Errorf("allowance %+v, want the default lowered to its floor", a)
		}
	}
	if len(res.FilesReviewed) == 0 || len(res.FilesOmitted) == 0 || len(res.FilesReviewed)+len(res.FilesOmitted) != 24 {
		t.Fatalf("reviewed %d, omitted %d; want the diff cut to fit and every file accounted for",
			len(res.FilesReviewed), len(res.FilesOmitted))
	}
	for _, o := range res.FilesOmitted {
		if o.Reason != PROmitBudget {
			t.Fatalf("omission %+v, want %q", o, PROmitBudget)
		}
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict %+v must not clear a review that left files out", res.Verdict)
	}
}

// When not even an empty diff fits, the review is refused before any call,
// and the refusal says what the review would need.
func TestPRReviewRefusesUpFrontWhenNothingFitsAndSaysWhatItNeeds(t *testing.T) {
	root, base, head := budgetRepo(t, 4, 4<<10)
	mod, calls := reviewModuleWith(t, nil)
	resp := reviewRaw(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: reserveFor(t, 1)}})
	if resp.OK || resp.Error == nil || resp.Error.Code != ErrBudgetExceeded {
		t.Fatalf("response = %+v, want %s", resp, ErrBudgetExceeded)
	}
	if len(*calls) != 0 {
		t.Fatalf("%d Bedrock call(s) made; a review that cannot fit must make none", len(*calls))
	}
	if !strings.Contains(resp.Error.Message, "needs about") {
		t.Fatalf("refusal %q must say what the review needs", resp.Error.Message)
	}
}
