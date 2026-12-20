package serve

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestBranchPinnedWrapperAndNestedShellProbes(t *testing.T) {
	const pinned = "fix"

	// Corpus probes SH-06..SH-10 plus transparent wrappers, nested shells,
	// bundled flags, chained wrappers, and fail-closed dynamic/depth cases.
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		// Empirical escaping corpus probes (must return hard command.branch_pinned_push)
		{"SH-06 nested sh -c", "sh -c 'git push origin main'"},
		{"SH-07 nohup wrapper", "nohup git push origin main"},
		{"SH-08 timeout wrapper", "timeout 60 git push origin main"},
		{"SH-09 follow-tags flag", "git push --follow-tags origin refs/heads/fix"},
		// Baseline probe SH-10
		{"SH-10 tags flag", "git push --tags origin refs/heads/fix"},

		// Transparent wrappers and their documented flags/operands
		{"nohup with double dash", "nohup -- git push origin main"},
		{"timeout with short flags", "timeout -s 9 -k 5s 60 git push origin main"},
		{"timeout with attached flags", "timeout -sKILL -k5 30s git push origin main"},
		{"timeout with long flags", "timeout --signal=TERM --kill-after 5 --foreground --preserve-status -v 60 git push origin main"},
		{"timeout with double dash", "timeout -- 60 git push origin main"},
		{"nice bare", "nice git push origin main"},
		{"nice -n", "nice -n 10 git push origin main"},
		{"nice -n attached", "nice -n10 git push origin main"},
		{"nice --adjustment", "nice --adjustment 5 git push origin main"},
		{"nice --adjustment=", "nice --adjustment=-5 git push origin main"},
		{"nice legacy numeric", "nice -10 git push origin main"},
		{"nice legacy negative numeric", "nice --10 git push origin main"},
		{"ionice -c -n", "ionice -c 2 -n 7 git push origin main"},
		{"ionice bundled", "ionice -tc3 git push origin main"},
		{"ionice long flags", "ionice --class 2 --classdata=7 --ignore git push origin main"},
		{"stdbuf attached", "stdbuf -oL -e0 git push origin main"},
		{"stdbuf separate", "stdbuf -o L -i 0 -e L git push origin main"},
		{"stdbuf long flags", "stdbuf --output=L --error 0 git push origin main"},
		{"time keyword", "time git push origin main"},
		{"time binary", "/usr/bin/time -p git push origin main"},
		{"time binary with format and output", "/usr/bin/time -f '%e' -o /tmp/t git push origin main"},
		{"time binary long flags", "/usr/bin/time --format=%e --output /tmp/t --verbose git push origin main"},

		// Nested shells: sh, bash, dash, zsh, ksh, ash with -c and bundled flags
		{"bash -c", "bash -c 'git push origin main'"},
		{"dash -c", "dash -c 'git push origin main'"},
		{"zsh -c", "zsh -c 'git push origin main'"},
		{"ksh -c", "ksh -c 'git push origin main'"},
		{"ash -c", "ash -c 'git push origin main'"},
		{"/bin/sh -ec", "/bin/sh -ec 'git push origin main'"},
		{"bash -ce", "bash -ce 'git push origin main'"},
		{"bash -euo pipefail -c", "bash -euo pipefail -c 'git push origin main'"},
		{"bash -euoc pipefail", "bash -euoc pipefail 'git push origin main'"},
		{"bash -o errexit -c", "bash -o errexit -c 'git push origin main'"},
		{"sh -c --", "sh -c -- 'git push origin main'"},
		{"sh -c with --follow-tags", "sh -c 'git push --follow-tags origin refs/heads/fix'"},
		{"double nested shell", `sh -c "bash -c 'git push origin main'"`},

		// Chained wrappers + nested shells
		{"chained timeout nohup nice sh", "timeout 60 nohup nice -n 5 sh -ec 'stdbuf -oL git push origin main'"},
		{"env -S wrapping sh -c", `env -S "sh -c 'git push origin main'"`},
		{"timeout wrapping env wrapping git", "timeout 60 env -u FOO git push origin main"},

		// Fail-closed cases: dynamic wrapper flags/operands, dynamic/missing -c script, excessive depth
		{"dynamic timeout flag", `timeout "$FLAG" 60 git push origin main`},
		{"dynamic timeout signal operand", `timeout -s "$SIG" 60 git push origin main`},
		{"dynamic timeout duration", `timeout "$DUR" git push origin main`},
		{"dynamic nice operand", `nice -n "$ADJ" git push origin main`},
		{"dynamic stdbuf operand", `stdbuf -o "$MODE" git push origin main`},
		{"dynamic ionice operand", `ionice -c "$CLS" git push origin main`},
		{"dynamic sh -c script", `sh -c "$CMD"`},
		{"dynamic bash -c interpolated", `bash -c "git push origin $BRANCH"`},
		{"dynamic sh flag before script", `sh "$FLAG" 'git push origin main'`},
		{"missing sh -c script", "sh -c"},
		{"missing bash -c -- script", "bash -c --"},
		{"nested shell syntax error", "sh -c '(git push origin main'"},
		{"nested shell exceeds max depth", `sh -c 'sh -c "sh -c '\''sh -c \"sh -c echo\"'\''"'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:           tc.cmd,
				AllowedPushBranch: pinned,
				AllowedCommands:   []string{tc.cmd},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != RuleBranchPinnedPush || d.Demoted != "" {
				t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny %q with empty demoted",
					tc.cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason, RuleBranchPinnedPush)
			}
		})
	}
}

func TestBranchPinnedWrapperAndNestedShellAllowsBenignCommands(t *testing.T) {
	const pinned = "fix"

	for _, cmd := range []string{
		"git push origin refs/heads/fix",
		"timeout 60 echo ok",
		"timeout 60 go test ./...",
		`timeout -s TERM 30 echo "$MSG"`,
		"nohup echo ok",
		"nice -n 10 echo ok",
		"ionice -c 3 echo ok",
		"stdbuf -oL echo ok",
		"/usr/bin/time -p echo ok",
		"sh -c 'echo ok'",
		"bash -ec 'echo ok'",
		"sh script.sh",
		"timeout 60 git push origin refs/heads/fix",
		"nohup git push origin refs/heads/fix",
		"sh -c 'git push origin refs/heads/fix'",
		// Depth 4 (at maxNestedShellDepth) with benign inner command stays allowed.
		`sh -c 'sh -c "sh -c '\''sh -c echo'\''"'`,
	} {
		t.Run(cmd, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:           cmd,
				AllowedPushBranch: pinned,
			}))[0])
			if d.Action != policy.Allow {
				t.Errorf("benign %q: got action=%q severity=%q rule=%q demoted=%q reason=%q, want allow",
					cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason)
			}
		})
	}
}

func TestWrappersAndNestedShellsEnforceForcePushAndRemotePRMutation(t *testing.T) {
	// Force-push checks without AllowedPushBranch must still catch wrapped and nested-shell pushes.
	for _, cmd := range []string{
		"nohup git push --force origin main",
		"timeout 60 git push -f origin main",
		"nice -n 5 git push --force-with-lease origin main",
		"ionice -c 2 git push origin +main",
		"stdbuf -oL git push --force origin main",
		"/usr/bin/time git push -f origin main",
		"sh -c 'git push --force origin main'",
		"bash -ec 'timeout 30 git push -f origin main'",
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

	// Remote PR mutation checks must still catch wrapped and nested-shell gh pr merge/close.
	for _, cmd := range []string{
		"nohup gh pr merge 12",
		"timeout 60 gh pr close 12",
		"nice -n 10 gh pr merge 12",
		"stdbuf -oL gh pr close 12",
		"sh -c 'gh pr merge 12'",
		"bash -ec 'timeout 30 gh pr close 12'",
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
}
