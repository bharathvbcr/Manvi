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
