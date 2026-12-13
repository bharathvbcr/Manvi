package serve

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestPostureHostDoesNotDemoteRemotePRMutations(t *testing.T) {
	for _, cmd := range []string{
		"gh pr merge 1",
		"gh pr merge 42 --squash --match-head-commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --repo acme/gitpulse",
		"gh pr close 7",
		"gh pr close 7 --delete-branch --comment superseded --repo acme/gitpulse",
		"/usr/local/bin/gh pr merge 12",
		"GH_TOKEN=secret gh pr close 12",
		"env GH_TOKEN=secret gh pr merge 12",
		"command gh pr close 12",
		"echo ok && gh pr merge 12",
		"echo $(gh pr close 12)",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Deny {
			t.Errorf("%q: action = %q rule = %q demoted = %q, want deny", cmd, d.Action, d.Rule, d.Demoted)
			continue
		}
		if d.Rule != policy.RuleCommandNotAllowed {
			t.Errorf("%q: rule = %q, want %q", cmd, d.Rule, policy.RuleCommandNotAllowed)
		}
		if d.Demoted != "" {
			t.Errorf("%q: demoted = %q, want empty", cmd, d.Demoted)
		}
	}
}

func TestPostureHostStillDemotesNonMutatingGhPrCommandsAndAllowsExplicitAllowlist(t *testing.T) {
	for _, cmd := range []string{
		"gh pr view 7",
		"gh pr list",
		"gh pr create --title test --body body --base main --head feat",
		"gh pr review 7 --approve",
		"gh pr checkout 7",
		`echo "gh pr merge 1"`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("%q: action = %q rule = %q demoted = %q, want demoted allow", cmd, d.Action, d.Rule, d.Demoted)
		}
	}

	// An explicitly allowlisted gh pr merge is cleanly allowed (never demoted).
	explicit := "gh pr merge 9 --squash --match-head-commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --repo acme/gitpulse"
	d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command:         explicit,
		AllowedCommands: []string{explicit},
	}))[0])
	if d.Action != policy.Allow || d.Rule != policy.RuleNone || d.Demoted != "" {
		t.Errorf("explicit allowlisted merge: got action=%q rule=%q demoted=%q, want clean allow", d.Action, d.Rule, d.Demoted)
	}
}

func TestPostureDemoteUnitGuard(t *testing.T) {
	denied := policy.Decision{
		Action:   policy.Deny,
		Severity: policy.Soft,
		Rule:     policy.RuleCommandNotAllowed,
		Target:   "gh pr merge 1",
	}
	got := PostureHost.demote(denied, "host")
	if got.Action != policy.Deny || got.Demoted != "" {
		t.Fatalf("PostureHost.demote demoted gh pr merge: %+v", got)
	}

	deniedClose := policy.Decision{
		Action:   policy.Deny,
		Severity: policy.Soft,
		Rule:     policy.RuleCommandNotAllowed,
		Target:   "gh pr close 2 --delete-branch",
	}
	gotClose := PostureHost.demote(deniedClose, "host")
	if gotClose.Action != policy.Deny || gotClose.Demoted != "" {
		t.Fatalf("PostureHost.demote demoted gh pr close: %+v", gotClose)
	}

	deniedOther := policy.Decision{
		Action:   policy.Deny,
		Severity: policy.Soft,
		Rule:     policy.RuleCommandNotAllowed,
		Target:   "gh pr view 2",
	}
	gotOther := PostureHost.demote(deniedOther, "host")
	if gotOther.Action != policy.Allow || gotOther.Demoted != "host" {
		t.Fatalf("PostureHost.demote should still demote gh pr view: %+v", gotOther)
	}
}

func TestBranchPinnedPushEnforcesHardPolicyAndBlocksForceOrMerge(t *testing.T) {
	const pinned = "feat/fix-pr-42"

	// Denied as policy.Hard even when allowlisted.
	deniedCases := []struct {
		name string
		cmd  string
	}{
		{"wrong_branch", "git push origin main"},
		{"wrong_full_ref", "git push origin HEAD:refs/heads/main"},
		{"missing_refspec", "git push origin"},
		{"bare_push", "git push"},
		{"force_flag", "git push --force origin refs/heads/" + pinned},
		{"short_force_flag", "git push -f origin " + pinned},
		{"force_with_lease", "git push --force-with-lease origin refs/heads/" + pinned},
		{"plus_refspec", "git push origin +HEAD:refs/heads/" + pinned},
		{"delete_refspec", "git push origin :" + pinned},
		{"delete_flag", "git push --delete origin " + pinned},
		{"all_flag", "git push --all origin"},
		{"tags_flag", "git push --tags origin"},
		{"second_refspec_wrong", "git push origin refs/heads/" + pinned + " main"},
		{"chained_wrong_push", "git status && git push origin main"},
		{"subshell_wrong_push", "echo $(git push origin main)"},
		{"gh_pr_merge_even_allowlisted", "gh pr merge 42 --squash"},
		{"gh_pr_close_even_allowlisted", "gh pr close 42"},
	}

	for _, tc := range deniedCases {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:           tc.cmd,
				AllowedCommands:   []string{"*"},
				AllowedPushBranch: pinned,
			}))[0])
			if d.Action != policy.Deny {
				t.Fatalf("%q: action = %q, want deny", tc.cmd, d.Action)
			}
			if d.Severity != policy.Hard {
				t.Fatalf("%q: severity = %q, want %q", tc.cmd, d.Severity, policy.Hard)
			}
			if d.Demoted != "" {
				t.Fatalf("%q: demoted = %q, want empty", tc.cmd, d.Demoted)
			}
		})
	}

	// Permitted non-force pushes targeting refs/heads/<pinned> (or <pinned>).
	allowedCases := []string{
		"git push origin refs/heads/" + pinned,
		"git push origin HEAD:refs/heads/" + pinned,
		"git push origin " + pinned,
		"git push -u origin HEAD:refs/heads/" + pinned,
	}
	for _, cmd := range allowedCases {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedCommands:   []string{"git *"},
			AllowedPushBranch: "refs/heads/" + pinned,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("%q: action = %q rule = %q reason = %q, want allow", cmd, d.Action, d.Rule, d.Reason)
		}
	}
}
