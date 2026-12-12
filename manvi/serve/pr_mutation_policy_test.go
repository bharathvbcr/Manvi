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

	// Autonomous PR merging (`gh pr merge`) is Hard-blocked under both
	// PostureHost and PostureDevCouncil even when present in AllowedCommands.
	explicit := "gh pr merge 9 --squash --match-head-commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --repo acme/gitpulse"
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{name: "host", opts: hostOpts()},
		{name: "devcouncil", opts: Options{Posture: PostureDevCouncil, HardRules: true}},
	} {
		d := decodeDecision(t, roundTrip(t, tc.opts, commandCheckWith(t, CommandCheckParams{
			Command:         explicit,
			AllowedCommands: []string{explicit},
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%s explicit allowlisted merge: got action=%q severity=%q rule=%q demoted=%q, want Hard deny", tc.name, d.Action, d.Severity, d.Rule, d.Demoted)
		}
	}
}

func TestBranchPinnedGitPushHardRule(t *testing.T) {
	const branch = "gitpulse/fix-42"
	allowed := []string{
		"git push origin HEAD:refs/heads/gitpulse/fix-42",
		"git push -u origin refs/heads/gitpulse/fix-42",
		"git push origin gitpulse/fix-42:refs/heads/gitpulse/fix-42",
		"git --no-pager push origin HEAD:refs/heads/gitpulse/fix-42",
	}
	blocked := []struct {
		cmd  string
		rule policy.RuleID
	}{
		{"git push", policy.RuleCommandProtectedPush},
		{"git push origin", policy.RuleCommandProtectedPush},
		{"git push origin main", policy.RuleCommandProtectedPush},
		{"git push origin HEAD:refs/heads/main", policy.RuleCommandProtectedPush},
		{"git push origin HEAD:refs/heads/gitpulse/other", policy.RuleCommandProtectedPush},
		{"git push --force origin HEAD:refs/heads/gitpulse/fix-42", policy.RuleCommandForcePush},
		{"git push -f origin HEAD:refs/heads/gitpulse/fix-42", policy.RuleCommandForcePush},
		{"git push --force-with-lease origin HEAD:refs/heads/gitpulse/fix-42", policy.RuleCommandForcePush},
		{"git push origin +HEAD:refs/heads/gitpulse/fix-42", policy.RuleCommandForcePush},
		{"git push origin :refs/heads/gitpulse/fix-42", policy.RuleCommandForcePush},
		{"echo ok && git push origin HEAD:refs/heads/main", policy.RuleCommandProtectedPush},
	}

	for _, posture := range []struct {
		name string
		opts Options
	}{
		{name: "host", opts: hostOpts()},
		{name: "devcouncil", opts: Options{Posture: PostureDevCouncil, HardRules: true}},
	} {
		for _, cmd := range allowed {
			d := decodeDecision(t, roundTrip(t, posture.opts, commandCheckWith(t, CommandCheckParams{
				Command:           cmd,
				AllowedPushBranch: branch,
				AllowedCommands:   []string{"git push *", "git --no-pager push *"},
				Scope:             &HostScope{TaskID: "task-1", AllowedCommands: []string{"git push *", "git --no-pager push *"}},
			}))[0])
			if d.Action != policy.Allow {
				t.Errorf("%s allow %q: got action=%q severity=%q rule=%q reason=%q, want allow", posture.name, cmd, d.Action, d.Severity, d.Rule, d.Reason)
			}
		}
		for _, tc := range blocked {
			d := decodeDecision(t, roundTrip(t, posture.opts, commandCheckWith(t, CommandCheckParams{
				Command:           tc.cmd,
				AllowedPushBranch: branch,
				AllowedCommands:   []string{"git push *"},
				Scope:             &HostScope{TaskID: "task-1", AllowedCommands: []string{"git push *", "echo *"}},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != tc.rule {
				t.Errorf("%s block %q: got action=%q severity=%q rule=%q, want Hard deny %q", posture.name, tc.cmd, d.Action, d.Severity, d.Rule, tc.rule)
			}
		}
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
