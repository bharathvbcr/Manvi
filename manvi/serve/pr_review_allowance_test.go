package serve

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

// reserveWith is what the budget ledger reserves, at the default model's flex
// price, for a request body of bodyBytes and a reply bound of outTokens.
func reserveWith(t *testing.T, bodyBytes, outTokens int) int64 {
	t.Helper()
	prices, ok := bedrock.New(bedrock.Config{Region: "us-east-1"}, nil).PriceOf(bedrock.DefaultModel)
	if !ok {
		t.Fatalf("no price table for %s", bedrock.DefaultModel)
	}
	n, err := prices.ReserveForTier(llm.ServiceTierFlex, bodyBytes, outTokens)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLargestFittingAllowance(t *testing.T) {
	under := func(limit int) func(int) bool { return func(c int) bool { return c <= limit } }
	cases := []struct {
		name               string
		floor, limit, room int
		want               int
		ok                 bool
	}{
		{"everything fits", 16_384, 64_000, 1 << 30, 63_488, true},
		{"a step-aligned bound in between", 16_384, 64_000, 40_000, 39_936, true},
		{"exactly the floor", 16_384, 64_000, 16_384, 16_384, true},
		{"nothing fits", 16_384, 64_000, 16_383, 0, false},
		{"a limit below the floor fits", 8_000, 8_000, 8_000, 8_000, true},
		{"a limit below the floor does not", 8_000, 8_000, 7_999, 0, false},
	}
	for _, c := range cases {
		got, ok := largestFittingAllowance(c.floor, c.limit, under(c.room))
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %d, %v; want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// A ceiling that cannot reserve every reviewer's whole output limit, but can
// carry the whole diff at a lower one, lowers the default allowance and keeps
// the diff: the reviewers read all of it, and what they were given is reported
// and is what was sent.
func TestATightBudgetLowersTheDefaultAllowanceBeforeCuttingTheDiff(t *testing.T) {
	root, base, head := budgetRepo(t, 2, 2<<10)
	mod, calls := reviewModuleWith(t, nil)
	limit := prReviewOutputTokens(bedrock.DefaultModel, 0)
	// Each reviewer's share is what a one-byte request reserves at the full
	// limit: less than the real prompt at the full limit, more than it at the
	// floor.
	resp := reviewRaw(t, mod, PRReviewParams{EgressConsent: &PRReviewEgressConsent{Approved: true}, CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 2 * reserveWith(t, 1, limit)}})
	if !resp.OK {
		t.Fatalf("review refused: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.FilesOmitted) != 0 {
		t.Errorf("files omitted %+v; the allowance should have been lowered instead", res.FilesOmitted)
	}
	if len(*calls) != 2 || len(res.Budget.ReviewerOutput) != 2 {
		t.Fatalf("calls %d, reviewer_output %+v", len(*calls), res.Budget.ReviewerOutput)
	}
	for i, a := range res.Budget.ReviewerOutput {
		if !a.LoweredForBudget || a.Requested || a.MaxTokens >= limit || a.MaxTokens < minPRReviewOutputTokens {
			t.Errorf("allowance %+v, want the default lowered between %d and %d", a, minPRReviewOutputTokens, limit)
		}
		if sent := (*calls)[i].InferenceConfig.MaxTokens; sent != a.MaxTokens {
			t.Errorf("reviewer %d was sent %d output tokens, reported %d", i, sent, a.MaxTokens)
		}
	}
}

// An allowance the persona set is the caller's, and is never lowered: a
// budget that cannot carry it is refused rather than spent on a shorter reply
// than the caller asked for.
func TestARequestedAllowanceIsNeverLowered(t *testing.T) {
	root, base, head := budgetRepo(t, 2, 2<<10)
	mod, calls := reviewModuleWith(t, nil)
	const asked = 40_000
	resp := reviewRaw(t, mod, PRReviewParams{EgressConsent: &PRReviewEgressConsent{Approved: true}, CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		Personas: []PRReviewPersona{
			{ID: "sec", Persona: "security-auditor", MaxTokens: asked},
			{ID: "cor", Persona: "correctness-reviewer", MaxTokens: asked},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 2 * reserveWith(t, 1, asked)}})
	if resp.OK || resp.Error == nil || resp.Error.Code != ErrBudgetExceeded {
		t.Fatalf("response = %+v, want %s: lowering the requested allowance would have fit", resp, ErrBudgetExceeded)
	}
	if len(*calls) != 0 {
		t.Fatalf("%d call(s) made", len(*calls))
	}
}

// The fix call is fitted to what the reviewers left. When even its floor
// does not fit, it is skipped before any call, saying why, rather than sent
// for the ledger to refuse.
func TestAutoFixIsSkippedWhenTheBudgetLeftCannotCarryIt(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	var sent []int
	var sentMu sync.Mutex
	srv, _ := startFakeBedrockStopping(t, func(int) string { return "end_turn" }, func(idx int, body recordedBedrockCall) string {
		sentMu.Lock()
		sent = append(sent, body.InferenceConfig.MaxTokens)
		sentMu.Unlock()
		if idx < 2 {
			return `{"summary":"Found bug","findings":[{"id":"bug-1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Return 42 instead of 10"}]}`
		}
		return "--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n package main\n \n-func A() int { return 10 }\n+func A() int { return 42 }\n"
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return fakeBedrockProvider(srv)
		},
		AllowBuiltinRedaction: true,
	}, noGateRigor: true}
	raw, err := json.Marshal(PRReviewParams{
		CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		// Reviewers that ask for little fit easily; the fix's own floor does not.
		Personas: []PRReviewPersona{
			{ID: "sec", Persona: "security-auditor", MaxTokens: 1024},
			{ID: "cor", Persona: "correctness-reviewer", MaxTokens: 1024},
		},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: reserveWith(t, 1, minPRReviewOutputTokens) - 1},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "r", Op: OpWorkReviewPR, Params: raw})[0]
	if !resp.OK {
		t.Fatalf("review failed: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 {
		t.Fatalf("%d calls; the fix must not be sent when its floor does not fit", len(sent))
	}
	if res.AutoFix == nil || !strings.Contains(res.AutoFix.SkippedReason, "budget left") {
		t.Fatalf("auto-fix = %+v, want it skipped for the budget left", res.AutoFix)
	}
}
