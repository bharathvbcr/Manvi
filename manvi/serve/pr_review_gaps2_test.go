package serve

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
)

// settled_nano_usd is the shared ledger's running total, so a second review
// on the same ledger reported both reviews' spend as its own. Each review now
// also reports what its own calls cost.
func TestPRReviewReportsItsOwnCostOnASharedLedger(t *testing.T) {
	root, base, head := budgetRepo(t, 2, 2<<10)
	ledger := filepath.Join(t.TempDir(), "ledger.json")
	var got [2]PRReviewBudgetSummary
	for i := range got {
		mod, _ := reviewModuleWith(t, nil)
		resp := reviewRaw(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, LedgerPath: ledger}})
		if !resp.OK {
			t.Fatalf("run %d: %+v", i, resp.Error)
		}
		var res PRReviewResult
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			t.Fatal(err)
		}
		got[i] = res.Budget
	}
	for i, b := range got {
		if b.ReviewNanoUSD == nil || *b.ReviewNanoUSD <= 0 {
			t.Fatalf("run %d: review_nano_usd = %v, want this review's priced cost", i, b.ReviewNanoUSD)
		}
	}
	if *got[1].ReviewNanoUSD != *got[0].ReviewNanoUSD {
		t.Fatalf("identical reviews cost %d then %d", *got[0].ReviewNanoUSD, *got[1].ReviewNanoUSD)
	}
	if got[1].SettledNanoUSD != *got[0].ReviewNanoUSD+*got[1].ReviewNanoUSD {
		t.Fatalf("ledger total %d, want both reviews (%d + %d)", got[1].SettledNanoUSD, *got[0].ReviewNanoUSD, *got[1].ReviewNanoUSD)
	}
}

// A finding the record cannot tie to a shown line is a claim nobody checked.
// It still counts against the change, but it asks for a person; it cannot by
// itself require changes.
func TestPRVerdictUnanchoredBlockerAsksForAPerson(t *testing.T) {
	clean := prgate.Report{Outcome: prgate.OutcomeSuccess}
	findings := []dc.ReviewFinding{{ID: "f-1", Severity: dc.SeverityBlocker}}
	v := prVerdict(clean, 2, 2, findings, 0, []string{"f-1"}, 0, "", 0, nil, nil, nil)
	if v.Recommendation != PRVerdictNeedsReview {
		t.Fatalf("unanchored blocker: %+v, want %s", v, PRVerdictNeedsReview)
	}
	if v := prVerdict(clean, 2, 2, findings, 0, nil, 0, "", 0, nil, nil, nil); v.Recommendation != PRVerdictChangesRequired {
		t.Fatalf("anchored blocker: %+v, want %s", v, PRVerdictChangesRequired)
	}
}
