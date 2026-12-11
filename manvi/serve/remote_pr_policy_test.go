package serve

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestPostureDemoteNeverDemotesRemotePrMutation(t *testing.T) {
	for _, posture := range []Posture{PostureHost, PostureDevCouncil} {
		// Even if a caller artificially passed Soft severity with this rule,
		// Posture.demote must refuse to demote RuleCommandRemotePrMutation.
		for _, sev := range []policy.Severity{policy.Hard, policy.Soft} {
			in := policy.Decision{
				Action:   policy.Deny,
				Rule:     policy.RuleCommandRemotePrMutation,
				Severity: sev,
				Target:   "gh pr merge 42",
				Reason:   "remote pr mutation",
			}
			got := posture.demote(in, "serve.posture=host: test")
			if got.Action != policy.Deny {
				t.Errorf("posture=%s sev=%s: demoted to %q (Demoted=%q), want deny",
					posture, sev, got.Action, got.Demoted)
			}
			if got.Demoted != "" {
				t.Errorf("posture=%s sev=%s: Demoted=%q, want empty", posture, sev, got.Demoted)
			}
		}
	}
}

func TestCheckCommandDeniesUnapprovedRemotePrMutationUnderHostPosture(t *testing.T) {
	root := t.TempDir()
	cmds := []string{
		"gh pr merge 42 --squash --match-head-commit abcdef1234567890abcdef1234567890abcdef12",
		"gh pr close 42 --delete-branch",
		"gh pr ready 42",
		"gh pr reopen 42",
		"gh api -X PUT repos/owner/repo/pulls/42/merge",
		"gh api repos/owner/repo/pulls/42 -f state=closed",
	}

	for _, cmd := range cmds {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
			Root:    root,
		}))[0])
		if d.Action != policy.Deny {
			t.Errorf("%q: action=%q rule=%q demoted=%q, want deny/%q",
				cmd, d.Action, d.Rule, d.Demoted, policy.RuleCommandRemotePrMutation)
		}
		if d.Rule != policy.RuleCommandRemotePrMutation {
			t.Errorf("%q: rule=%q, want %q", cmd, d.Rule, policy.RuleCommandRemotePrMutation)
		}
		if d.Severity != policy.Hard {
			t.Errorf("%q: severity=%q, want %q", cmd, d.Severity, policy.Hard)
		}
		if d.Demoted != "" {
			t.Errorf("%q: unexpectedly demoted (%q)", cmd, d.Demoted)
		}
	}
}

func TestCheckCommandClearsRemotePrMutationOnlyWithMatchingHostApproval(t *testing.T) {
	root := t.TempDir()
	cmd := "gh pr merge 42 --squash --match-head-commit abcdef1234567890abcdef1234567890abcdef12"

	// 1. Valid approval bound to exact command digest clears the hard rule as Granted.
	approved := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: cmd,
		Root:    root,
		Approval: &HostApprovalRef{
			ApprovalID:    "prmut-abc123",
			CommandDigest: CommandDigest(cmd),
			ApprovedBy:    "waylode-host",
		},
	}))[0])
	if approved.Action != policy.Allow {
		t.Fatalf("approved command: action=%q rule=%q reason=%q, want allow",
			approved.Action, approved.Rule, approved.Reason)
	}
	if approved.GrantID != "prmut-abc123" || approved.GrantedBy != "waylode-host" {
		t.Fatalf("approved command: grant_id=%q granted_by=%q, want prmut-abc123/waylode-host",
			approved.GrantID, approved.GrantedBy)
	}
	if approved.Demoted != "" {
		t.Fatalf("approved command must not be demoted: %q", approved.Demoted)
	}

	// 2. Digest mismatch (e.g. different head commit or PR number) stays denied.
	staleDigest := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: cmd,
		Root:    root,
		Approval: &HostApprovalRef{
			ApprovalID:    "prmut-abc123",
			CommandDigest: CommandDigest("gh pr merge 42 --squash --match-head-commit 0000000000000000000000000000000000000000"),
			ApprovedBy:    "waylode-host",
		},
	}))[0])
	if staleDigest.Action != policy.Deny || staleDigest.Rule != policy.RuleCommandRemotePrMutation {
		t.Fatalf("mismatched digest: action=%q rule=%q, want deny/%q",
			staleDigest.Action, staleDigest.Rule, policy.RuleCommandRemotePrMutation)
	}

	// 3. Missing approval ID stays denied even with matching digest.
	emptyID := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: cmd,
		Root:    root,
		Approval: &HostApprovalRef{
			ApprovalID:    "   ",
			CommandDigest: CommandDigest(cmd),
		},
	}))[0])
	if emptyID.Action != policy.Deny || emptyID.Rule != policy.RuleCommandRemotePrMutation {
		t.Fatalf("empty approval id: action=%q rule=%q, want deny/%q",
			emptyID.Action, emptyID.Rule, policy.RuleCommandRemotePrMutation)
	}

	// 4. Approval never clears other hard rules (e.g. git push --force).
	forcePush := "git push --force origin main"
	otherHard := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: forcePush,
		Root:    root,
		Approval: &HostApprovalRef{
			ApprovalID:    "prmut-abc123",
			CommandDigest: CommandDigest(forcePush),
		},
	}))[0])
	if otherHard.Action != policy.Deny || otherHard.Rule != policy.RuleCommandForcePush {
		t.Fatalf("force push with PR approval: action=%q rule=%q, want deny/%q",
			otherHard.Action, otherHard.Rule, policy.RuleCommandForcePush)
	}

	// 5. Redirect into a secret path is still blocked even with a valid PR approval.
	redirectCmd := cmd + " > .env.local"
	redirectDenied := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: redirectCmd,
		Root:    root,
		Approval: &HostApprovalRef{
			ApprovalID:    "prmut-abc123",
			CommandDigest: CommandDigest(redirectCmd),
		},
	}))[0])
	if redirectDenied.Action != policy.Deny || redirectDenied.Rule != policy.RuleSecretPath {
		t.Fatalf("redirect to .env.local with PR approval: action=%q rule=%q, want deny/%q",
			redirectDenied.Action, redirectDenied.Rule, policy.RuleSecretPath)
	}
}
