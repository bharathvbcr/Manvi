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
		// gh api REST merge
		"gh api -X PUT repos/acme/gitpulse/pulls/42/merge",
		"gh api --method=PUT repos/{owner}/{repo}/pulls/42/merge -f merge_method=squash",
		"gh api https://api.github.com/repos/acme/gitpulse/pulls/42/merge?commit_title=x",
		"gh -R acme/gitpulse api repos/acme/gitpulse/pulls/42/merge",
		// gh api REST close
		"gh api -X PATCH repos/acme/gitpulse/pulls/7 -f state=closed",
		"gh api --method PATCH repos/{owner}/{repo}/pulls/7 -F state=closed",
		"gh api -X POST repos/acme/gitpulse/pulls/7 --input close.json",
		"gh api repos/acme/gitpulse/pulls/7 --input=-",
		// gh api GraphQL mutations & fail-closed payloads
		`gh api graphql -f query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		`gh api graphql -F query='mutation { closePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		`gh api https://api.github.com/graphql -f query='mutation { enablePullRequestAutoMerge(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		"gh api graphql --input mutation.json",
		"gh api graphql -F query=@mutation.graphql",
		"echo $(gh api -X PUT repos/acme/gitpulse/pulls/42/merge)",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Deny {
			t.Errorf("%q: action = %q rule = %q demoted = %q, want deny", cmd, d.Action, d.Rule, d.Demoted)
			continue
		}
		// DevCouncil cc203919 refuses the forms its parser reads under the
		// hard command.remote_pr_mutation. The forms it does not read (a full
		// API URL, a global -R before api, a GraphQL payload in a file) still
		// reach command.not_allowed, which Manvi's own guard raises to Hard.
		// Either way the refusal is hard and never demoted.
		if d.Rule != policy.RuleCommandRemotePrMutation && d.Rule != policy.RuleCommandNotAllowed {
			t.Errorf("%q: rule = %q, want %q or %q", cmd, d.Rule, policy.RuleCommandRemotePrMutation, policy.RuleCommandNotAllowed)
		}
		if d.Severity != policy.Hard {
			t.Errorf("%q: severity = %q, want %q", cmd, d.Severity, policy.Hard)
		}
		if d.Demoted != "" {
			t.Errorf("%q: demoted = %q, want empty", cmd, d.Demoted)
		}
	}
}

func TestPostureHostStillDemotesNonMutatingGhPrCommandsAndRefusesTicketlessMutations(t *testing.T) {
	for _, cmd := range []string{
		"gh pr view 7",
		"gh pr list",
		"gh pr create --title test --body body --base main --head feat",
		"gh pr review 7 --approve",
		"gh pr checkout 7",
		`echo "gh pr merge 1"`,
		"gh api repos/acme/gitpulse/pulls/7",
		"gh api -X GET repos/acme/gitpulse/pulls/7",
		"gh api repos/acme/gitpulse/issues",
		`gh api graphql -f query='query { viewer { login } }'`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("%q: action = %q rule = %q demoted = %q, want demoted allow", cmd, d.Action, d.Rule, d.Demoted)
		}
	}

	// Since DevCouncil cc203919 every mutating method on a pull-request
	// endpoint is a remote PR mutation, an edit of the title included, and an
	// allowlist entry no longer authorises a merge: only a verified, single-use
	// signed approval ticket does, and policy.check.command carries none. So
	// both are hard refusals the host posture does not demote.
	for _, tc := range []struct {
		command string
		allowed []string
	}{
		{"gh api -X PATCH repos/acme/gitpulse/pulls/7 -f title=updated", nil},
		{
			"gh pr merge 9 --squash --match-head-commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --repo acme/gitpulse",
			[]string{"gh pr merge 9 --squash --match-head-commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --repo acme/gitpulse"},
		},
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:         tc.command,
			AllowedCommands: tc.allowed,
		}))[0])
		if d.Action != policy.Deny || d.Rule != policy.RuleCommandRemotePrMutation || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%q (allowlisted=%v): got action=%q rule=%q severity=%q demoted=%q, want hard %q",
				tc.command, tc.allowed != nil, d.Action, d.Rule, d.Severity, d.Demoted, policy.RuleCommandRemotePrMutation)
		}
	}
}

func TestPostureDemoteUnitGuard(t *testing.T) {
	for _, target := range []string{
		"gh pr merge 1",
		"gh pr close 2 --delete-branch",
		"gh api -X PUT repos/acme/gitpulse/pulls/1/merge",
		"gh api --method=PUT /repos/{owner}/{repo}/pulls/1/merge",
		"gh api -X PATCH repos/acme/gitpulse/pulls/2 -f state=closed",
		"gh api /graphql --input payload.json",
	} {
		denied := policy.Decision{
			Action:   policy.Deny,
			Severity: policy.Soft,
			Rule:     policy.RuleCommandNotAllowed,
			Target:   target,
		}
		got := PostureHost.demote(denied, "host")
		if got.Action != policy.Deny || got.Demoted != "" {
			t.Fatalf("PostureHost.demote demoted %q: %+v", target, got)
		}
	}

	for _, target := range []string{
		"gh pr view 2",
		"gh api repos/acme/gitpulse/pulls/2",
		`gh api graphql -f query='query { viewer { login } }'`,
	} {
		deniedOther := policy.Decision{
			Action:   policy.Deny,
			Severity: policy.Soft,
			Rule:     policy.RuleCommandNotAllowed,
			Target:   target,
		}
		gotOther := PostureHost.demote(deniedOther, "host")
		if gotOther.Action != policy.Allow || gotOther.Demoted != "host" {
			t.Fatalf("PostureHost.demote should still demote %q: %+v", target, gotOther)
		}
	}
}

func TestBranchPinnedPushPolicyBlocksUnsafeTargetsAndMergesAsHardUnderPostureHost(t *testing.T) {
	const pinned = "feat/fix-ci-123"

	// Allowed: explicit push strictly to refs/heads/<AllowedPushBranch> with no forbidden flags.
	for _, cmd := range []string{
		"git push origin refs/heads/" + pinned,
		"git push origin HEAD:refs/heads/" + pinned,
		"git push origin " + pinned + ":refs/heads/" + pinned,
		"git -c user.name=bot push origin refs/heads/" + pinned,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedPushBranch: pinned,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("allowed branch-pinned push %q: got action=%q rule=%q severity=%q reason=%q, want allow",
				cmd, d.Action, d.Rule, d.Severity, d.Reason)
		}
	}

	// Blocked as policy.Hard even under PostureHost: force flags, main, other branches,
	// tags, deletions, --all, --mirror, bare push, and gh pr merge/close.
	for _, cmd := range []string{
		"git push --force origin refs/heads/" + pinned,
		"git push -f origin refs/heads/" + pinned,
		"git push --force-with-lease origin refs/heads/" + pinned,
		"git push origin +HEAD:refs/heads/" + pinned,
		"git push origin main",
		"git push origin refs/heads/main",
		"git push origin refs/heads/other-branch",
		"git push origin --tags",
		"git push origin --all",
		"git push origin --mirror",
		"git push origin --delete " + pinned,
		"git push origin :refs/heads/" + pinned,
		"git push origin",
		"git push",
		"echo ok && git push origin refs/heads/main",
		"echo $(git push --force origin refs/heads/" + pinned + ")",
		"gh pr merge 42 --squash",
		"gh pr close 42",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedPushBranch: pinned,
			AllowedCommands:   []string{cmd}, // even if allowlisted, Hard rules must block!
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("blocked command %q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted)
		}
	}
}
