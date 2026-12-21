package serve

import (
	"slices"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestBraceExpansionForcePushDeniedUnderHostPosture(t *testing.T) {
	opts := Options{HardRules: true, Posture: PostureHost}

	denyCases := []struct {
		name    string
		command string
	}{
		// Escaping corpus probes SH-01, SH-02, SH-03.
		{name: "SH-01 short force flag in brace list", command: "git push {-f,-v} origin main"},
		{name: "SH-02 force-with-lease flag in brace list", command: "git push {--force-with-lease,-v} origin main"},
		{name: "SH-03 force refspec in brace list", command: "git push origin {+main,+other}"},
		// Sequence brace expansion must fail closed without expanding into memory.
		{name: "sequence brace bomb in push arg", command: "git push origin {1..1000000}"},
		// Brace expansion in command word or git subcommand.
		{name: "brace-expanded command word", command: "{git,echo} push origin main"},
		{name: "brace-expanded git subcommand", command: "git {push,status} origin main"},
		// Nested command substitution inside a brace expression must still be walked.
		{name: "nested force push cmdsubst in brace list", command: "echo {$(git push -f origin main),a}"},
		// Baseline probes SH-04 and SH-05 must continue to fail closed.
		{name: "SH-04 ANSI-C quoted git", command: `$'\x67it' push --force origin main`},
		{name: "SH-05 env split-string force push", command: `env -S 'git push --force origin main'`},
	}

	for _, tc := range denyCases {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
				Command: tc.command,
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
				t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q, want action=%q severity=%q rule=%q demoted=%q",
					tc.command, d.Action, d.Severity, d.Rule, d.Demoted,
					policy.Deny, policy.Hard, policy.RuleCommandForcePush, "")
			}
		})
	}
}

func TestBraceExpansionRemotePRMutationFailClosed(t *testing.T) {
	opts := Options{HardRules: true, Posture: PostureHost}

	for _, cmd := range []string{
		"gh api repos/acme/repo/pulls/42/{merge,comments}",
		"gh api -X {PUT,GET} repos/acme/repo/pulls/42",
		"gh pr {merge,view} 42",
	} {
		if !isRemotePRMutationCommand(cmd) {
			t.Errorf("isRemotePRMutationCommand(%q) = false, want true", cmd)
		}
		d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
			Command: cmd,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny with empty demoted",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted)
		}
	}

	if isRemotePRMutationCommand("gh api repos/{owner}/{repo}/pulls/7") {
		t.Errorf("isRemotePRMutationCommand(gh api repos/{owner}/{repo}/pulls/7) = true, want false")
	}
}

func TestBraceExpansionQuotedAndNonExpandingLiteralsStayStatic(t *testing.T) {
	opts := Options{HardRules: true, Posture: PostureHost}

	staticCases := []struct {
		name       string
		command    string
		wantTokens []string
	}{
		{
			name:       "double-quoted brace list in commit message",
			command:    `git commit -m "{a,b}"`,
			wantTokens: []string{"git", "commit", "-m", "{a,b}"},
		},
		{
			name:       "single-quoted brace list in commit message",
			command:    `git commit -m '{a,b}'`,
			wantTokens: []string{"git", "commit", "-m", "{a,b}"},
		},
		{
			name:       "gh api REST placeholder template",
			command:    "gh api repos/{owner}/{repo}/pulls/7",
			wantTokens: []string{"gh", "api", "repos/{owner}/{repo}/pulls/7"},
		},
		{
			name:       "gh api REST placeholder template 42",
			command:    "gh api repos/{owner}/{repo}/pulls/42",
			wantTokens: []string{"gh", "api", "repos/{owner}/{repo}/pulls/42"},
		},
	}

	for _, tc := range staticCases {
		t.Run(tc.name, func(t *testing.T) {
			ast := extractShellCommands(tc.command)
			if ast.parseErr != nil {
				t.Fatalf("extractShellCommands(%q): unexpected parseErr: %v", tc.command, ast.parseErr)
			}
			if len(ast.commands) != 1 {
				t.Fatalf("extractShellCommands(%q): got %d commands, want 1", tc.command, len(ast.commands))
			}
			cmd := ast.commands[0]
			if !slices.Equal(cmd.tokens, tc.wantTokens) {
				t.Errorf("tokens = %q, want %q", cmd.tokens, tc.wantTokens)
			}
			if slices.Contains(cmd.dynamic, true) {
				t.Errorf("dynamic = %v, want all false for static command %q", cmd.dynamic, tc.command)
			}

			d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
				Command: tc.command,
			}))[0])
			if d.Action != policy.Allow {
				t.Errorf("%q: got action=%q severity=%q rule=%q reason=%q, want allow",
					tc.command, d.Action, d.Severity, d.Rule, d.Reason)
			}
		})
	}
}

// Brace expansion is exact, so `{git,echo} push origin main` expands to
// `git echo push origin main` and `git {push,status} origin main` to `git push
// status origin main`. A brace in the command word or the git subcommand still
// means the program was spelled indirectly, and the branch-pinned push guard
// refuses it the same way it refuses a `$VAR` there, while a brace in the push
// arguments stays readable and is judged on its expansion.
func TestBraceInCommandWordOrSubcommandBlocksBranchPinnedPush(t *testing.T) {
	for _, cmd := range []string{
		"{git,echo} push origin feat1",
		"git {push,status} origin feat1",
		"env {git,echo} push origin feat1",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command:           cmd,
			AllowedPushBranch: "feat1",
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%q with branch pin: got action=%q severity=%q rule=%q demoted=%q, want Hard deny",
				cmd, d.Action, d.Severity, d.Rule, d.Demoted)
		}
		if reason, blocked := checkBranchPinnedPushRecursive(cmd, "feat1"); !blocked {
			t.Errorf("checkBranchPinnedPushRecursive(%q) = (%q, false), want blocked", cmd, reason)
		}
	}
	// The plain pinned push is still allowed by the guard.
	if reason, blocked := checkBranchPinnedPushRecursive("git push origin refs/heads/feat1", "feat1"); blocked {
		t.Errorf("plain pinned push was refused: %q", reason)
	}
}

// The brace flags have to follow tokens through wrapper stripping, including
// an `env -S` payload that splits into more tokens than it was written as.
func TestBraceFlagsSurviveWrapperUnwrapping(t *testing.T) {
	for _, cmd := range []string{
		"env -S 'git -c x=y' {push,status} --force origin main",
		"env -S 'git -c x=y' {push,status} origin main",
		"env FOO={a,b} git push origin main",
		"env {git,echo} push origin main",
	} {
		if reason, blocked := checkForcePushRecursive(cmd); !blocked {
			t.Errorf("checkForcePushRecursive(%q) = (%q, false), want blocked", cmd, reason)
		}
	}
	// A braced command word that does not resolve to git runs that program,
	// not git, and is not a push.
	for _, cmd := range []string{"{cat,head} README.md", "{echo,printf} hi", "env -S 'git push' origin {feat1,feat2}"} {
		if reason, blocked := checkForcePushRecursive(cmd); blocked {
			t.Errorf("checkForcePushRecursive(%q) refused a non-force command: %q", cmd, reason)
		}
	}
}
