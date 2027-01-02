package serve

import (
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		// Flags between `gh pr` and `merge`/`close`
		"gh pr -R acme/gitpulse merge 42",
		"gh pr --repo acme/gitpulse close 42",
		"gh pr --repo=acme/gitpulse merge 42",
		"gh pr -Racme/gitpulse close 42",
		"gh pr -- merge 42",
		// Wrapper flags with value operands, chained wrappers, exec, env -S, and .EXE casing
		"env -u FOO gh pr merge 12",
		"env --unset FOO gh pr close 12",
		"env --unset=FOO gh pr merge 12",
		"env -C /tmp gh pr close 12",
		"env --chdir /tmp gh pr merge 12",
		"env -u FOO command -p gh pr -R acme/gitpulse merge 12",
		`env -S "gh pr merge 12"`,
		`env --split-string="gh pr close 12"`,
		`env -S ""`,
		"env -S",
		"exec gh pr merge 12",
		"exec -a fake gh pr close 12",
		"exec -la fake gh pr merge 12",
		"builtin exec gh pr close 12",
		"GH.EXE pr merge 12",
		`'C:\Tools\GH.EXE' pr -R acme/gitpulse close 12`,
		"/usr/bin/env -i -u GH_HOST -- gh.exe pr --repo acme/gitpulse merge 12",
		// V2-27 through V2-33: bundled short flags, enqueuePullRequest, dotless GHE host, and mutating subcommands
		"gh api -sX PUT repos/acme/gitpulse/pulls/1/merge",
		`gh api -sf query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }' graphql`,
		`gh api https://ghe/api/graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		"gh pr edit 7 --title updated",
		"gh pr reopen 7",
		"gh pr review 7 --approve",
		"gh pr ready 7",
		"gh issue edit 7 --title updated",
		"gh issue reopen 7",
		"gh api -X POST repos/acme/gitpulse/pulls/7/reviews -f event=APPROVE",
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
		// Unreadable `env -S` wrappers fail closed even earlier in
		// forcePushRefusal under command.force_push.
		// Either way the refusal is hard and never demoted.
		allowedRule := d.Rule == policy.RuleCommandRemotePrMutation ||
			d.Rule == policy.RuleCommandNotAllowed ||
			((cmd == `env -S ""` || cmd == "env -S") && d.Rule == policy.RuleCommandForcePush)
		if !allowedRule {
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
		"gh pr -R acme/gitpulse view 7",
		"gh pr --repo=acme/gitpulse list",
		"env -u FOO gh pr view 7",
		"gh pr list",
		"gh pr status",
		"gh pr diff 7",
		"gh pr checks 7",
		"gh pr checkout 7",
		`echo "gh pr merge 1"`,
		"gh api repos/acme/gitpulse/pulls/7",
		"gh api -X GET repos/acme/gitpulse/pulls/7",
		"gh api -X HEAD repos/acme/gitpulse/pulls/7",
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

	// Non-read-only gh pr subcommands (such as create and review) are blocked
	// as Hard denials by the read-only allowlist.
	for _, cmd := range []string{
		"gh pr create --title test --body body --base main --head feat",
		"gh pr review 7 --approve",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%q: action = %q rule = %q severity = %q demoted = %q, want hard deny", cmd, d.Action, d.Rule, d.Severity, d.Demoted)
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
		"env -u FOO git push origin refs/heads/" + pinned,
		"git.exe push origin refs/heads/" + pinned,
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

	// Strict git -c config allowlist refuses unlisted config keys (such as
	// user.name) directly at the branch-pinned push guard.
	for _, cmd := range []string{
		"git -c user.name=bot push origin refs/heads/" + pinned,
		"env -u FOO git -c user.name=bot push origin refs/heads/" + pinned,
		"git.exe -c user.name=bot push origin refs/heads/" + pinned,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedPushBranch: pinned,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != RuleBranchPinnedPush {
			t.Errorf("git -c push %q: got action=%q rule=%q severity=%q reason=%q, want hard %s",
				cmd, d.Action, d.Rule, d.Severity, d.Reason, RuleBranchPinnedPush)
		}
	}

	// Blocked as policy.Hard even under PostureHost: force flags, main, other branches,
	// tags, deletions, --all, --mirror, bare push, global -c config overrides (DevCouncil PR #407),
	// and gh pr merge/close.
	for _, cmd := range []string{
		"git -c user.name=bot push origin refs/heads/" + pinned,
		"env -u FOO git -c user.name=bot push origin refs/heads/" + pinned,
		"git.exe -c user.name=bot push origin refs/heads/" + pinned,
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
		"gh pr -R acme/gitpulse merge 42",
		// Wrapper flags, chained wrappers, exec, env -S, .exe/case, and inline git aliases
		"env -u FOO git push origin main",
		"env --unset=FOO git push origin main",
		"env -C /tmp git push origin main",
		"env -u FOO command -p git push origin main",
		`env -S "git push origin main"`,
		`env --split-string="git push origin main"`,
		`env -S ""`,
		`env -S "$CMD"`,
		"exec git push origin main",
		"exec -a g git push origin main",
		"/usr/bin/env -i git push origin main",
		"git.exe push origin main",
		"GIT.EXE push origin main",
		`'C:\Git\bin\GIT.EXE' push origin refs/heads/main`,
		"git -c alias.p=push p origin main",
		"git -calias.p=push p origin main",
		"git -c ALIAS.p=push p origin main",
		"git --config-env alias.p=GIT_PUSH_CMD p origin main",
		"git --config-env=alias.p=GIT_PUSH_CMD p origin main",
		"git --config-env= p origin main",
		"git -c",
		"git --config-env",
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

func TestPostureHostBlocksNormalizedGitForcePushWithoutBranchPin(t *testing.T) {
	for _, cmd := range []string{
		"git.exe push --force origin main",
		"GIT.EXE push -f origin main",
		`'C:\Git\bin\git.exe' push --force-with-lease origin main`,
		"git.exe push --force-with-lease=refs/heads/main:abc123 origin main",
		"git.exe push --force-if-includes origin main",
		"git.exe push -uf origin main",
		"git.exe push origin +HEAD:main",
		"git.exe push --repo=origin +main",
		"env -u FOO git.exe push --force origin main",
		"env -u FOO command -p git.exe push -f origin main",
		"exec -a g git.exe push --force-with-lease origin main",
		`env -S "git.exe push --force origin main"`,
		`env -S ""`,
		`env -S "$CMD"`,
		"env -S",
		"echo $(git.exe push -f origin main)",
		"echo ok && GIT.EXE push origin +HEAD:refs/heads/main",
		"git -c alias.p=push p --force origin main",
		"git -calias.p=push p -f origin main",
		"git -c ALIAS.p=push p --force origin main",
		"git --config-env alias.p=GIT_PUSH_CMD p --force origin main",
		"git --config-env=alias.p=GIT_PUSH_CMD p --force origin main",
		"git --config-env= p --force origin main",
		"git -c",
		"git --config-env",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:         cmd,
			AllowedCommands: []string{cmd}, // Hard force-push rule must block even if allowlisted
		}))[0])
		if d.Action != policy.Deny || d.Rule != policy.RuleCommandForcePush || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%q: got action=%q rule=%q severity=%q demoted=%q, want Hard deny %q",
				cmd, d.Action, d.Rule, d.Severity, d.Demoted, policy.RuleCommandForcePush)
		}
		if strings.Contains(d.Reason, "branch-pinned") {
			t.Errorf("%q: reason %q should not reference branch-pinned push policy when no branch pin is set",
				cmd, d.Reason)
		}
	}

	// Non-force pushes with allowlisted flags and allowlisted -c keys must not
	// be misclassified as force pushes.
	for _, cmd := range []string{
		"git.exe push origin feat/ok",
		"git.exe push -u origin feat/ok",
		"git push --set-upstream --porcelain --dry-run -v -q origin feat/ok",
		"git -c core.quotepath=false push origin feat/ok",
	} {
		if isForcePushCommand(cmd) {
			t.Errorf("isForcePushCommand(%q) = true, want false", cmd)
		}
	}

	// An allowlisted git -c push is permitted under PostureHost (soft
	// command.remote_push demoted to allow), not refused as a force push.
	const safeConfigCmd = "git -c core.quotepath=false push origin feat/ok"
	if d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: safeConfigCmd,
	}))[0]); d.Action != policy.Allow {
		t.Errorf("%q: got action=%q rule=%q severity=%q reason=%q, want allow",
			safeConfigCmd, d.Action, d.Rule, d.Severity, d.Reason)
	}

	// Unlisted git -c keys and unlisted push flags fail closed at the force-push guard.
	for _, cmd := range []string{
		"git -c user.name=Bot push origin feat/ok",
		"git.exe push -o +opt origin feat/ok",
		"git.exe push -ofoo origin feat/ok",
		"git push --no-force-with-lease origin feat/ok",
	} {
		if !isForcePushCommand(cmd) {
			t.Errorf("isForcePushCommand(%q) = false, want true", cmd)
		}
	}

	// PostureHost.demote must never demote RuleCommandForcePush or soft denials targeting a force push.
	for _, d := range []policy.Decision{
		{Action: policy.Deny, Severity: policy.Soft, Rule: policy.RuleCommandForcePush, Target: "git.exe push --force origin main"},
		{Action: policy.Deny, Severity: policy.Soft, Rule: policy.RuleCommandNotAllowed, Target: "git.exe push -f origin main"},
		{Action: policy.Deny, Severity: policy.Soft, Rule: policy.RuleCommandRemotePush, Target: "env -u FOO git.exe push origin +main"},
	} {
		got := PostureHost.demote(d, "host")
		if got.Action != policy.Deny || got.Demoted != "" {
			t.Fatalf("PostureHost.demote demoted force push %+v -> %+v", d, got)
		}
	}
}

func TestASTGuardsBlockGroupedSubstitutedAndCompoundCommands(t *testing.T) {
	const pinned = "feat/fix-ci-123"

	// Branch-pinned push: grouped, nested, process-substituted, control-flow,
	// leading-redirection, escaped, and fail-closed syntax/dynamic forms must
	// all return Hard command.branch_pinned_push with empty Demoted.
	for _, cmd := range []string{
		"(git push origin main)",
		"{ git push origin main; }",
		"(git push origin refs/heads/other-branch)",
		"(git push origin --tags)",
		"{ git push origin --delete " + pinned + "; }",
		"cat <(git push origin refs/heads/other-branch)",
		"tee >(git push origin main)",
		"( (git push origin main) )",
		"{ (git push origin main); }",
		"if true; then git push origin main; fi",
		"for i in 1; do git push origin main; done",
		"while false; do git push origin main; done",
		"case x in x) git push origin main ;; esac",
		"f() { git push origin main; }",
		"> /dev/null git push origin main",
		"2>&1 git push origin main",
		`\git push origin main`,
		"$'git' push origin main",
		// Fail-closed on syntax errors and dynamic command/git words.
		"(git push origin main",
		"{ git push origin main",
		`"$CMD" push origin main`,
		`$(echo git) push origin main`,
		`git "$SUBCMD" origin main`,
		`git push origin "$BRANCH"`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedPushBranch: pinned,
			AllowedCommands:   []string{cmd},
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != RuleBranchPinnedPush || d.Demoted != "" {
			t.Errorf("branch-pinned %q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny %q",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted, RuleBranchPinnedPush)
		}
	}

	// Compliant branch-pinned pushes and non-mutating commands inside subshells
	// and brace groups must remain allowed.
	for _, cmd := range []string{
		"(git push origin refs/heads/" + pinned + ")",
		"{ git push origin refs/heads/" + pinned + "; }",
		"(gh api repos/{owner}/{repo}/pulls/7)",
		"{ gh pr view 7; }",
		`env FOO="$BAR" git status`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedPushBranch: pinned,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("allowed grouped branch-pinned %q: got action=%q rule=%q severity=%q reason=%q, want allow",
				cmd, d.Action, d.Rule, d.Severity, d.Reason)
		}
	}

	// Unpinned PostureHost: grouped, substituted, control-flow, leading-redirection,
	// and fail-closed syntax/dynamic force-push forms must return Hard command.force_push.
	for _, cmd := range []string{
		"(git.exe push --force origin other)",
		"{ git.exe push --force origin other; }",
		"( (git.exe push --force origin other) )",
		"cat <(git.exe push --force origin other)",
		"tee >(git.exe push -f origin other)",
		"if true; then git.exe push --force origin other; fi",
		"for i in 1; do git.exe push --force-with-lease origin other; done",
		"f() { git.exe push origin +other; }",
		"> /dev/null git.exe push --force origin other",
		"(git push --force origin other",
		`"$CMD" push --force origin other`,
		`$(echo git) push --force origin other`,
		`git "$SUBCMD" --force origin other`,
		`git push "$FLAG" origin other`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:         cmd,
			AllowedCommands: []string{cmd},
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
			t.Errorf("force-push %q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny %q",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted, policy.RuleCommandForcePush)
		}
	}

	// Grouped, substituted, control-flow, and leading-redirection remote PR
	// mutations must return Hard deny with empty Demoted under PostureHost.
	for _, cmd := range []string{
		"(gh pr merge 1)",
		"{ gh pr close 7; }",
		"( (gh pr merge 1) )",
		"cat <(gh pr merge 1)",
		"tee >(gh pr close 7)",
		"if true; then gh pr merge 1; fi",
		"for i in 1; do gh pr close 7; done",
		"f() { gh api --method=PUT repos/{owner}/{repo}/pulls/42/merge; }",
		"> /dev/null gh pr merge 1",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("remote PR mutation %q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted)
		}
		if d.Rule != policy.RuleCommandRemotePrMutation && d.Rule != policy.RuleCommandNotAllowed {
			t.Errorf("remote PR mutation %q: got rule=%q, want %q or %q",
				cmd, d.Rule, policy.RuleCommandRemotePrMutation, policy.RuleCommandNotAllowed)
		}
	}

	// Harmless non-mutating commands under PostureHost without AllowedPushBranch
	// must not regress.
	for _, cmd := range []string{
		"(gh api repos/{owner}/{repo}/pulls/7)",
		"{ gh pr view 7; }",
		"echo $(date)",
		`git log -1 --format=%s "$b"`,
		`env FOO="$BAR" git status`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("harmless %q: got action=%q rule=%q severity=%q reason=%q, want allow",
				cmd, d.Action, d.Rule, d.Severity, d.Reason)
		}
	}
}

func TestPostureHostBlocksGhIssueCloseAndGraphQLUpdatePullRequest(t *testing.T) {
	const (
		sh11 = "gh issue close 42"
		sh12 = `gh api graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1 -f s=CLOSED`
		sh13 = "gh pr close 42"
	)

	// Probes SH-11, SH-12, SH-13, nested GraphQL input variables, aliases,
	// uppercase URL schemes, and GitHub Enterprise api/graphql endpoints must
	// all return Hard deny with empty Demoted under PostureHost.
	for _, cmd := range []string{
		// SH-11: gh issue close and flag / dynamic variants
		sh11,
		"gh -R acme/gitpulse issue close 42",
		"gh issue -R acme/gitpulse close 42",
		"gh issue --repo acme/gitpulse close 42",
		"gh issue --repo=acme/gitpulse close 42",
		"gh issue -Racme/gitpulse close 42",
		"gh issue -- close 42",
		`gh issue "$SUBCMD" 42`,
		// SH-12: GraphQL updatePullRequest with state variable and fail-closed variants
		sh12,
		`gh api graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1 -F s=closed`,
		`gh api graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1`,
		`gh api graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1 -f s=`,
		`gh api graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1 -F s=@state.txt`,
		// Nested GraphQL input variables
		`gh api graphql -f query='mutation($input:UpdatePullRequestInput!){updatePullRequest(input:$input){pullRequest{id}}}' -F 'input[pullRequestId]=PR_1' -F 'input[state]=CLOSED'`,
		// GraphQL alias and title/body edit (blocked unconditionally like REST PR edits)
		`gh api graphql -f query='mutation { closeIt: updatePullRequest(input: {pullRequestId: "PR_1", state: CLOSED}) { pullRequest { id } } }'`,
		`gh api graphql -f query='mutation { updatePullRequest(input: {pullRequestId: "PR_1", title: "new"}) { pullRequest { id } } }'`,
		// Uppercase URL schemes
		`gh api HTTPS://api.github.com/graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1 -f s=CLOSED`,
		`gh api HTTP://api.github.com/graphql -f query='mutation { closePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		"gh api HTTPS://api.github.com/repos/acme/gitpulse/pulls/42/merge -X PUT",
		// GitHub Enterprise api/graphql endpoints
		`gh api https://ghe.corp.com/api/graphql -f query='mutation($id:ID!,$s:PullRequestUpdateState!){updatePullRequest(input:{pullRequestId:$id,state:$s}){pullRequest{id}}}' -f id=PR_1 -f s=CLOSED`,
		`gh api HTTPS://ghe.corp.com/api/graphql -f query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		`gh api /api/graphql -f query='mutation { updatePullRequest(input: {pullRequestId: "PR_1"}) { pullRequest { id } } }'`,
		`gh api --hostname ghe.corp.com /api/graphql -f query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		// SH-13 baseline
		sh13,
	} {
		if !isRemotePRMutationCommand(cmd) {
			t.Errorf("isRemotePRMutationCommand(%q) = false, want true", cmd)
		}
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q, want hard deny with empty demoted",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted)
		}
	}

	// PostureHost.demote must never demote these commands.
	for _, target := range []string{
		sh11,
		sh12,
		`gh api HTTPS://api.github.com/graphql -f query='mutation { closePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
		`gh api https://ghe.corp.com/api/graphql -f query='mutation { closePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
	} {
		got := PostureHost.demote(policy.Decision{
			Action:   policy.Deny,
			Severity: policy.Soft,
			Rule:     policy.RuleCommandNotAllowed,
			Target:   target,
		}, "host")
		if got.Action != policy.Deny || got.Demoted != "" {
			t.Errorf("PostureHost.demote demoted %q: %+v", target, got)
		}
	}

	// Read-only gh issue, gh pr, and GraphQL query commands must remain allowed under PostureHost.
	for _, cmd := range []string{
		"gh issue view 42",
		"gh issue list",
		"gh issue -R acme/gitpulse view 42",
		"gh issue --repo=acme/gitpulse list",
		"gh pr view 42",
		`gh api graphql -f query='query { viewer { login } }'`,
		`gh api https://ghe.corp.com/api/graphql -f query='query { viewer { login } }'`,
		`gh api HTTPS://api.github.com/graphql -f query='query { viewer { login } }'`,
	} {
		if isRemotePRMutationCommand(cmd) {
			t.Errorf("isRemotePRMutationCommand(%q) = true, want false", cmd)
		}
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("read-only %q: got action=%q rule=%q severity=%q demoted=%q, want allow",
				cmd, d.Action, d.Rule, d.Severity, d.Demoted)
		}
	}
}

func TestPostureHostAdmitsSignedApprovalTicketsForAllFivePRWrites(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	oid := "0123456789abcdef0123456789abcdef01234567"
	otherOID := "fedcba9876543210fedcba9876543210fedcba98"

	cases := []struct {
		name    string
		item    policy.BulkPlanItem
		command string
	}{
		{
			name:    "create",
			item:    policy.BulkPlanItem{Number: 0, Action: "create"},
			command: "gh pr create --title 'Add feature' --body 'Body' --base main --head feat --repo acme/gitpulse",
		},
		{
			name:    "review",
			item:    policy.BulkPlanItem{Number: 7, Action: "review", HeadOID: oid, Method: "comment"},
			command: "gh pr review 7 --comment --body 'LGTM' --repo acme/gitpulse",
		},
		{
			name:    "ready",
			item:    policy.BulkPlanItem{Number: 7, Action: "ready", HeadOID: oid},
			command: "gh pr ready 7 --repo acme/gitpulse",
		},
		{
			name:    "merge",
			item:    policy.BulkPlanItem{Number: 42, Action: "merge", HeadOID: oid, Method: "squash", DeleteBranch: true},
			command: "gh pr merge 42 --squash --match-head-commit " + oid + " --delete-branch --repo acme/gitpulse",
		},
		{
			name:    "close",
			item:    policy.BulkPlanItem{Number: 43, Action: "close", HeadOID: otherOID},
			command: "gh pr close 43 --comment superseded --repo acme/gitpulse",
		},
		{
			name:    "reopen",
			item:    policy.BulkPlanItem{Number: 43, Action: "reopen", HeadOID: otherOID},
			command: "gh pr reopen 43 --repo acme/gitpulse",
		},
	}

	// Verify across repeated runs with zero variance.
	for run := 0; run < 3; run++ {
		ledger, err := policy.NewNonceLedger(filepath.Join(t.TempDir(), "nonces.json"))
		if err != nil {
			t.Fatalf("NewNonceLedger: %v", err)
		}
		verifier := policy.NewTicketVerifier([]ed25519.PublicKey{pub}, ledger)
		opts := hostOpts()
		opts.ApprovalTicketVerifier = verifier

		for _, tc := range cases {
			ticket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{tc.item}, "human:waylode-desktop", now, 5*time.Minute)
			if err != nil {
				t.Fatalf("SignApprovalTicket(%s): %v", tc.name, err)
			}
			d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
				Command:        tc.command,
				ApprovalTicket: ticket,
			}))[0])
			if d.Action != policy.Allow {
				t.Errorf("run %d %s: got action=%q rule=%q severity=%q reason=%q, want allow",
					run, tc.name, d.Action, d.Rule, d.Severity, d.Reason)
				continue
			}
			if !strings.Contains(d.Reason, ticket.TicketID) {
				t.Errorf("run %d %s: Reason = %q, want ticket ID %q", run, tc.name, d.Reason, ticket.TicketID)
			}
			headUnchecked := strings.Contains(d.Reason, "head commit was not compared")
			if want := tc.item.HeadOID != "" && tc.name != "merge"; headUnchecked != want {
				t.Errorf("run %d %s: Reason = %q, says the head was not compared = %v, want %v", run, tc.name, d.Reason, headUnchecked, want)
			}
			if !strings.Contains(d.Reason, ticket.KeyID) {
				t.Errorf("run %d %s: Reason = %q, want key ID %q", run, tc.name, d.Reason, ticket.KeyID)
			}
		}
	}
}

func TestPostureHostApprovalTicketNegativeSecurityCases(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	_, unknownPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(unknown): %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	oid := "0123456789abcdef0123456789abcdef01234567"
	otherOID := "fedcba9876543210fedcba9876543210fedcba98"
	mergeCmd := "gh pr merge 42 --squash --match-head-commit " + oid + " --repo acme/gitpulse"

	ledgerPath := filepath.Join(t.TempDir(), "nonces.json")
	ledger, err := policy.NewNonceLedger(ledgerPath)
	if err != nil {
		t.Fatalf("NewNonceLedger: %v", err)
	}
	verifier := policy.NewTicketVerifier([]ed25519.PublicKey{pub}, ledger)
	opts := hostOpts()
	opts.ApprovalTicketVerifier = verifier

	assertHardDeny := func(label string, p CommandCheckParams) {
		t.Helper()
		d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, p))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%s: got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny",
				label, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason)
		}
	}

	// 1. Ticketless command -> Hard deny.
	assertHardDeny("ticketless merge", CommandCheckParams{Command: mergeCmd})

	// 2. Valid ticket succeeds once, then replay -> Hard deny.
	validTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket: %v", err)
	}
	first := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: validTicket,
	}))[0])
	if first.Action != policy.Allow {
		t.Fatalf("first valid merge ticket: got %+v, want allow", first)
	}
	assertHardDeny("replayed nonce", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: validTicket,
	})

	// A restarted server reads the same ledger and still refuses it.
	restarted, err := policy.NewNonceLedger(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	opts.ApprovalTicketVerifier = policy.NewTicketVerifier([]ed25519.PublicKey{pub}, restarted)
	assertHardDeny("replayed nonce after a restart", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: validTicket,
	})

	// No trusted key: a ticket is never accepted unverified.
	opts.ApprovalTicketVerifier = nil
	assertHardDeny("no trusted keys", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: validTicket,
	})
	opts.ApprovalTicketVerifier = verifier

	// A line that does more than the one command is not what was signed.
	chained, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{" && rm -rf /", "; gh pr close 1 --repo acme/gitpulse", " > .env", " --admin"} {
		assertHardDeny("extra "+tail, CommandCheckParams{Command: mergeCmd + tail, ApprovalTicket: chained})
	}

	// 3. Expired ticket -> Hard deny.
	expiredTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now.Add(-10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(expired): %v", err)
	}
	assertHardDeny("expired ticket", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: expiredTicket,
	})

	// 4. Wrong head_oid pin -> Hard deny.
	wrongOIDTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: otherOID, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(wrong oid): %v", err)
	}
	assertHardDeny("wrong head_oid", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: wrongOIDTicket,
	})

	// 5. Wrong PR number -> Hard deny.
	wrongPRTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 99, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(wrong PR): %v", err)
	}
	assertHardDeny("wrong PR number", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: wrongPRTicket,
	})

	// 6. Unknown signing key -> Hard deny.
	unknownKeyTicket, err := policy.SignApprovalTicket(unknownPriv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(unknown key): %v", err)
	}
	assertHardDeny("unknown signing key", CommandCheckParams{
		Command:        mergeCmd,
		ApprovalTicket: unknownKeyTicket,
	})

	// 7. Branch-pinned auto-fix lane -> Hard deny EVEN WITH a valid ticket.
	pinnedTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(pinned): %v", err)
	}
	assertHardDeny("branch-pinned auto-fix lane with valid ticket", CommandCheckParams{
		Command:           mergeCmd,
		AllowedPushBranch: "feat/auto-fix",
		ApprovalTicket:    pinnedTicket,
	})

	// 8. SecretGate blocked -> Hard deny EVEN WITH a valid ticket.
	secretTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(secret): %v", err)
	}
	assertHardDeny("secret gate blocked with valid ticket", CommandCheckParams{
		Command:        mergeCmd,
		SecretGate:     &SecretGateReport{Status: "blocked", Gate: "push", Engine: "dc-redact", Reason: "secret detected", HitsTotal: 1},
		ApprovalTicket: secretTicket,
	})
}

func TestPostureHostAdmitsPlainPRVerbsAndScopedPRReviewAPITicketsAndDeniesReplays(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	oid := "0123456789abcdef0123456789abcdef01234567"
	otherOID := "fedcba9876543210fedcba9876543210fedcba98"

	ledger, err := policy.NewNonceLedger(filepath.Join(t.TempDir(), "nonces.json"))
	if err != nil {
		t.Fatalf("NewNonceLedger: %v", err)
	}
	opts := hostOpts()
	opts.ApprovalTicketVerifier = policy.NewTicketVerifier([]ed25519.PublicKey{pub}, ledger)

	reviewAPICmd := `gh api --method POST -H "Accept: application/vnd.github+json" -H "X-GitHub-Api-Version: 2022-11-28" repos/acme/gitpulse/pulls/42/reviews --input -`

	cases := []struct {
		name    string
		item    policy.BulkPlanItem
		command string
		headOID string
	}{
		{
			name:    "create",
			item:    policy.BulkPlanItem{Number: 0, Action: "create"},
			command: "gh pr create --title 'Add feature' --body 'Body' --base main --head feat --repo acme/gitpulse",
		},
		{
			name:    "review",
			item:    policy.BulkPlanItem{Number: 7, Action: "review", HeadOID: oid, Method: "comment"},
			command: "gh pr review 7 --comment --body 'LGTM' --repo acme/gitpulse",
			headOID: oid,
		},
		{
			name:    "ready",
			item:    policy.BulkPlanItem{Number: 7, Action: "ready", HeadOID: oid},
			command: "gh pr ready 7 --repo acme/gitpulse",
			headOID: oid,
		},
		{
			name:    "merge",
			item:    policy.BulkPlanItem{Number: 42, Action: "merge", HeadOID: oid, Method: "squash", DeleteBranch: true},
			command: "gh pr merge 42 --squash --match-head-commit " + oid + " --delete-branch --repo acme/gitpulse",
			headOID: oid,
		},
		{
			name:    "close",
			item:    policy.BulkPlanItem{Number: 43, Action: "close", HeadOID: otherOID},
			command: "gh pr close 43 --comment superseded --repo acme/gitpulse",
			headOID: otherOID,
		},
		{
			name:    "reopen",
			item:    policy.BulkPlanItem{Number: 43, Action: "reopen", HeadOID: otherOID},
			command: "gh pr reopen 43 --repo acme/gitpulse",
			headOID: otherOID,
		},
		{
			name:    "scoped_gh_api_pr_review",
			item:    policy.BulkPlanItem{Number: 42, Action: "api_mutation", HeadOID: oid},
			command: reviewAPICmd,
			headOID: oid,
		},
	}

	for _, tc := range cases {
		// Ticketless call must remain hard-blocked.
		denied := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
			Command: tc.command,
		}))[0])
		if denied.Action != policy.Deny || denied.Severity != policy.Hard {
			t.Fatalf("%s ticketless: got action=%q severity=%q, want hard deny", tc.name, denied.Action, denied.Severity)
		}

		// Valid Ed25519 ticket admits once.
		ticket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{tc.item}, "human:waylode-desktop", now, 5*time.Minute)
		if err != nil {
			t.Fatalf("SignApprovalTicket(%s): %v", tc.name, err)
		}
		allowed := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
			Command:        tc.command,
			PRHeadOID:      tc.headOID,
			ApprovalTicket: ticket,
		}))[0])
		if allowed.Action != policy.Allow {
			t.Fatalf("%s signed: got action=%q rule=%q severity=%q reason=%q, want allow",
				tc.name, allowed.Action, allowed.Rule, allowed.Severity, allowed.Reason)
		}

		// Replaying the same ticket must be hard-denied.
		replay := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
			Command:        tc.command,
			PRHeadOID:      tc.headOID,
			ApprovalTicket: ticket,
		}))[0])
		if replay.Action != policy.Deny || replay.Severity != policy.Hard {
			t.Fatalf("%s replay: got action=%q severity=%q reason=%q, want hard deny",
				tc.name, replay.Action, replay.Severity, replay.Reason)
		}
	}

	// Non-review gh api calls remain hard-denied even with a signed api_mutation ticket.
	apiTicket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{
		{Number: 42, Action: "api_mutation", HeadOID: oid},
	}, "human:waylode-desktop", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket(api_mutation): %v", err)
	}
	for _, disallowed := range []string{
		"gh api --method PUT repos/acme/gitpulse/pulls/42/merge --input -",
		"gh api --method POST graphql --input -",
		`gh api --method POST repos/acme/gitpulse/pulls/42/reviews --input - -f event=APPROVE`,
	} {
		d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
			Command:        disallowed,
			PRHeadOID:      oid,
			ApprovalTicket: apiTicket,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard {
			t.Fatalf("disallowed %q: got action=%q severity=%q reason=%q, want hard deny",
				disallowed, d.Action, d.Severity, d.Reason)
		}
	}
}
