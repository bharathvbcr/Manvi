package devcouncil

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestAnnotateAndAnnotateAllPopulatePolicyReasonSeparateFromText(t *testing.T) {
	d := policy.Decision{
		Action:   policy.Allow,
		Rule:     policy.RuleCommandNoLease,
		Severity: policy.Soft,
		Reason:   "Shell commands require an active task lease.",
		Demoted:  "policy.command.mode=advisory (harness.posture=dev/default)",
	}
	res := annotate(tools.Result{Text: "raw stdout"}, d)
	if res.PolicyReason != d.Reason {
		t.Fatalf("annotate PolicyReason = %q, want %q", res.PolicyReason, d.Reason)
	}
	if !strings.Contains(res.Text, "raw stdout") || !strings.Contains(res.Text, "would have blocked this") {
		t.Fatalf("annotate should keep model-facing text intact, got %q", res.Text)
	}

	d2 := policy.Decision{
		Action:   policy.Allow,
		Rule:     policy.RuleNoTask,
		Severity: policy.Soft,
		Reason:   "outside planned scope",
		Demoted:  "policy.file.mode=advisory",
	}
	all := annotateAll(tools.Result{Text: "ok"}, d, d2)
	if !strings.Contains(all.PolicyReason, d.Reason) || !strings.Contains(all.PolicyReason, d2.Reason) {
		t.Fatalf("annotateAll PolicyReason = %q, want both reasons", all.PolicyReason)
	}
}
