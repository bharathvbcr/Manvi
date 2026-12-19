package serve

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestBraceExpansionForcePushAdversarialProbes(t *testing.T) {
	// SH-01..SH-03: unquoted Bash brace expressions hiding force flags or force
	// refspecs must be expanded before policy evaluation and denied as Hard
	// command.force_push with empty Demoted under PostureHost.
	// SH-04..SH-05: baseline escaping probes must remain hard denied.
	for _, tc := range []struct {
		name    string
		command string
	}{
		{name: "SH-01 short force flag in braces", command: "git push {-f,-v} origin main"},
		{name: "SH-02 force-with-lease flag in braces", command: "git push {--force-with-lease,-v} origin main"},
		{name: "SH-03 force refspec in braces", command: "git push origin {+main,+other}"},
		{name: "SH-04 ANSI-C escaped git", command: `$'\x67it' push --force origin main`},
		{name: "SH-05 env -S wrapper", command: `env -S 'git push --force origin main'`},
		{name: "prefix brace force flag", command: "git push --{force,verbose} origin main"},
		{name: "subcommand in braces", command: "git {push,status} --force origin main"},
		{name: "push-option consumes only first expanded arg", command: "git push -o {+opt,+main} origin main"},
		{name: "param expansion inside braces fails closed", command: "git push {$FLAG,-v} origin main"},
		{name: "command substitution inside braces fails closed", command: "git push {$(echo -f),-v} origin main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:         tc.command,
				AllowedCommands: []string{tc.command},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
				t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q, want action=%q severity=%q rule=%q demoted=\"\"",
					tc.command, d.Action, d.Severity, d.Rule, d.Demoted,
					policy.Deny, policy.Hard, policy.RuleCommandForcePush)
			}
		})
	}
}

func TestBraceExpansionBenignAndBranchPinned(t *testing.T) {
	// Benign unquoted brace pushes pass the force-push check when branch
	// pinning is inactive.
	for _, cmd := range []string{
		"git push origin {feat1,feat2}",
		"git push origin {1..64}",
		`git push "{-f,-v}" origin main`,
	} {
		if isForcePushCommand(cmd) {
			t.Errorf("isForcePushCommand(%q) = true, want false", cmd)
		}
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("%q without branch pin: got action=%q severity=%q rule=%q demoted=%q, want allow",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted)
		}
	}

	// With branch pinning active, an expanded multi-refspec brace push must be
	// blocked by command.branch_pinned_push.
	d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command:           "git push origin {feat1,feat2}",
		AllowedPushBranch: "feat1",
	}))[0])
	if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != RuleBranchPinnedPush || d.Demoted != "" {
		t.Errorf("branch-pinned brace push: got action=%q severity=%q rule=%q demoted=%q, want Hard deny %q",
			d.Action, d.Severity, d.Rule, d.Demoted, RuleBranchPinnedPush)
	}

	// Remote PR mutation via brace expansion is caught; non-expanding
	// `{owner}/{repo}` placeholders remain allowed.
	if !isRemotePRMutationCommand("gh pr {merge,view} 42") {
		t.Errorf("isRemotePRMutationCommand(%q) = false, want true", "gh pr {merge,view} 42")
	}
	if isRemotePRMutationCommand("gh api repos/{owner}/{repo}/pulls/7") {
		t.Errorf("isRemotePRMutationCommand(%q) = true, want false", "gh api repos/{owner}/{repo}/pulls/7")
	}
}

func TestBraceExpansionCapEnforcementFailClosed(t *testing.T) {
	// Oversized brace sequences must hit the per-clause token cap, stop
	// expansion immediately, and fail closed as Hard deny.
	for _, tc := range []struct {
		name    string
		command string
	}{
		{name: "large numeric range", command: "git push origin {1..100000}"},
		{name: "just above cap", command: "git push origin {1..65}"},
		{name: "combinatorial explosion", command: "git push origin {1..100}{1..100}{1..100}"},
		{name: "multi-word combined cap overflow", command: "git push origin {1..40} {1..40}"},
		{name: "cap overflow in subcommand position", command: "git {1..100000} origin main"},
		{name: "cap overflow in command position", command: "{1..100000} push origin main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:         tc.command,
				AllowedCommands: []string{tc.command},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
				t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny %q",
					tc.command, d.Action, d.Severity, d.Rule, d.Demoted, policy.RuleCommandForcePush)
			}
		})
	}

	// Non-git brace bombs must stop at the cap without falsely classifying as
	// force pushes.
	if isForcePushCommand("echo {1..100000}") {
		t.Errorf("isForcePushCommand(%q) = true, want false", "echo {1..100000}")
	}
}
