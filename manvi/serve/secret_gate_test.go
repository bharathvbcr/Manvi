package serve

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestPolicyCheckCommandSecretGateBlockedIsHardDeny(t *testing.T) {
	d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: "git commit --no-verify -m test",
		SecretGate: &SecretGateReport{
			Status:    "blocked",
			Gate:      "commit",
			Engine:    "dc-redact",
			Reason:    "Commit blocked by the secret scan. 1 added line looks like a credential: aws_access_key at src/config.ts:4",
			HitsTotal: 1,
		},
	}))[0])

	if d.Action != policy.Deny {
		t.Fatalf("action = %q, want %q", d.Action, policy.Deny)
	}
	if d.Rule != policy.RuleSecretPath {
		t.Fatalf("rule = %q, want %q", d.Rule, policy.RuleSecretPath)
	}
	if d.Severity != policy.Hard {
		t.Fatalf("severity = %q, want %q", d.Severity, policy.Hard)
	}
	if d.Demoted != "" {
		t.Fatalf("hard secret-gate denial must not be demoted, got %q", d.Demoted)
	}
	if d.Target != "git commit --no-verify -m test" {
		t.Fatalf("target = %q, want command", d.Target)
	}
	if !strings.Contains(d.Reason, "aws_access_key") {
		t.Fatalf("reason = %q, want redacted finding summary", d.Reason)
	}
}

func TestPolicyCheckCommandSecretGateErrorAndUnknownFailClosed(t *testing.T) {
	for _, status := range []string{"error", "unknown", ""} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: "git push origin main",
			Scope:   &HostScope{TaskID: "T-42"},
			SecretGate: &SecretGateReport{
				Status: status,
				Gate:   "push",
				Engine: "dc-redact",
			},
		}))[0])

		if d.Action != policy.Deny || d.Rule != policy.RuleSecretPath || d.Severity != policy.Hard {
			t.Errorf("status=%q: got action=%q rule=%q severity=%q, want hard deny/%s",
				status, d.Action, d.Rule, d.Severity, policy.RuleSecretPath)
		}
		if d.TaskID != "T-42" {
			t.Errorf("status=%q: task_id = %q, want T-42", status, d.TaskID)
		}
		if d.Reason == "" {
			t.Errorf("status=%q: expected non-empty synthesized reason", status)
		}
	}
}

func TestPolicyCheckCommandSecretGateCleanFallsThroughToLadder(t *testing.T) {
	d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command:          "git commit -m ok",
		AllowedCommands:  []string{"git commit *"},
		EnforceAllowlist: true,
		SecretGate: &SecretGateReport{
			Status: "clean",
			Gate:   "commit",
			Engine: "dc-redact",
		},
	}))[0])

	if d.Action != policy.Allow {
		t.Fatalf("action = %q rule = %q reason = %q, want allow", d.Action, d.Rule, d.Reason)
	}
}
