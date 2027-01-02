package devcouncil

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func yoloRefguardFixture(t *testing.T, stageLeak bool) *fixture {
	t.Helper()
	// No task lease checked out: matches the real `--yolo` workflow where
	// EvaluateCommand returns a demoted command.no_lease allow.
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureYolo})
	nameBranchMain(t, f.root)
	write(t, f.root, ".env", secretBody)
	write(t, f.root, "app.js", "const mode = 'yolo';\n")
	run(t, f.root, "add", "app.js")
	write(t, f.root, "notes.txt", secretBody)
	if stageLeak {
		run(t, f.root, "add", "notes.txt")
	}
	return f
}

func TestYoloBetweenCallsRefChangeIsAdvisoryNotHardBlock(t *testing.T) {
	f := yoloRefguardFixture(t, false)
	if res := f.call("devcouncil_exec_command", map[string]string{"command": "echo one"}); res.IsError {
		t.Fatalf("first yolo command failed: %+v", res)
	}

	// Simulate an external sibling branch moving between calls with a secret commit.
	run(t, f.root, "checkout", "-q", "-b", "lane-sec-866")
	run(t, f.root, "add", "notes.txt")
	run(t, f.root, "commit", "-qm", "external sibling commit")
	leak := headOf(t, f.root)
	run(t, f.root, "checkout", "-q", "main")

	res := f.call("devcouncil_exec_command", map[string]string{"command": "echo two"})
	if res.IsError {
		t.Fatalf("yolo between-calls external ref change should not fail an unrelated command: %+v", res)
	}
	if res.Blocked {
		t.Fatalf("yolo between-calls external ref change should not set Blocked: %+v", res)
	}
	if !res.Qualified() {
		t.Fatalf("yolo between-calls advisory must stay Qualified for durable audit logging: %+v", res)
	}
	if res.Rule != string(policy.RuleSecretPath) || res.Severity != "advisory" {
		t.Fatalf("rule/severity = %q/%q, want %q/advisory", res.Rule, res.Severity, policy.RuleSecretPath)
	}
	if strings.Contains(res.PolicyReason, "active task lease") || strings.Contains(res.PolicyReason, "devcouncil_checkout_task") {
		t.Errorf("stale command.no_lease PolicyReason leaked into ref_changed_between_calls: %q", res.PolicyReason)
	}
	if strings.Contains(res.PolicyReason, "Use the devcouncil git commit tool") {
		t.Errorf("between-calls reason should not tell the model to use git commit: %q", res.PolicyReason)
	}
	for _, want := range []string{
		`"operation":"ref_changed_between_calls"`,
		`"advisory":true`,
		`"action":"continue"`,
		`"refs/heads/lane-sec-866"`,
		leak,
		"notes.txt",
		"two",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("result text missing %q:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "AUDITsecretVALUE") {
		t.Errorf("result text leaked secret value:\n%s", res.Text)
	}

	// Reported once: the next call is clean.
	again := f.call("devcouncil_exec_command", map[string]string{"command": "echo three"})
	if again.IsError || strings.Contains(again.Text, "ref_changed_between_calls") {
		t.Fatalf("between-calls advisory repeated on next call: %+v", again)
	}
}

func TestYoloOwnCommandLeakStillHardBlockedWithCleanPolicyReason(t *testing.T) {
	f := yoloRefguardFixture(t, true)
	before := headOf(t, f.root)

	res := f.call("devcouncil_exec_command", map[string]string{"command": "git commit -m leak"})
	if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
		t.Fatalf("own command leak under yolo must still hard-block: %+v", res)
	}
	if res.Demoted != "" {
		t.Errorf("hard-blocked own leak kept stale Demoted = %q", res.Demoted)
	}
	if strings.Contains(res.PolicyReason, "active task lease") {
		t.Errorf("stale command.no_lease PolicyReason leaked onto hard path.secret block: %q", res.PolicyReason)
	}
	if !strings.Contains(res.PolicyReason, "carry a credential") {
		t.Errorf("PolicyReason should explain the credential leak, got: %q", res.PolicyReason)
	}
	if got := headOf(t, f.root); got != before {
		t.Fatalf("leaking commit under yolo was not rolled back: %s -> %s", before, got)
	}
}

func TestDevBetweenCallsRefChangeSetsPolicyReasonWithoutLeaseBleed(t *testing.T) {
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	nameBranchMain(t, f.root)
	write(t, f.root, ".env", secretBody)
	write(t, f.root, "notes.txt", secretBody)
	run(t, f.root, "add", "notes.txt")

	if res := f.call("devcouncil_exec_command", map[string]string{"command": "echo one"}); res.IsError {
		t.Fatalf("first dev command failed: %+v", res)
	}
	run(t, f.root, "commit", "-qm", "external leak")

	res := f.call("devcouncil_exec_command", map[string]string{"command": "echo two"})
	if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
		t.Fatalf("dev between-calls leak should stay hard-blocked: %+v", res)
	}
	if res.Demoted != "" {
		t.Errorf("hard-blocked dev between-calls leak kept stale Demoted = %q", res.Demoted)
	}
	if strings.Contains(res.PolicyReason, "active task lease") {
		t.Errorf("stale command.no_lease PolicyReason leaked onto dev between-calls block: %q", res.PolicyReason)
	}
	if !strings.Contains(res.PolicyReason, "between agent calls") {
		t.Errorf("PolicyReason should describe between-calls movement, got: %q", res.PolicyReason)
	}
	if strings.Contains(res.PolicyReason, "Use the devcouncil git commit tool") {
		t.Errorf("between-calls PolicyReason should not mention git commit tool: %q", res.PolicyReason)
	}
}

func TestYoloBetweenCallsUnscannedIsAdvisoryNotHardBlock(t *testing.T) {
	f := yoloRefguardFixture(t, false)
	run(t, f.root, "remote", "add", "up", upstreamWithCommits(t, maxGuardCommits+5))
	if res := f.call("devcouncil_exec_command", map[string]string{"command": "echo one"}); res.IsError {
		t.Fatalf("first yolo command failed: %+v", res)
	}
	run(t, f.root, "fetch", "-q", "up")

	res := f.call("devcouncil_exec_command", map[string]string{"command": "echo two"})
	if res.IsError || res.Blocked {
		t.Fatalf("yolo between-calls unscanned set should be advisory, not hard-blocked: %+v", res)
	}
	if !res.Qualified() {
		t.Fatalf("yolo between-calls unscanned advisory must stay Qualified: %+v", res)
	}
	if res.Rule != ruleRefUnscanned || res.Severity != "advisory" {
		t.Fatalf("rule/severity = %q/%q, want %q/advisory", res.Rule, res.Severity, ruleRefUnscanned)
	}
	if strings.Contains(res.PolicyReason, "active task lease") {
		t.Errorf("stale command.no_lease PolicyReason leaked: %q", res.PolicyReason)
	}
	if !strings.Contains(res.Text, `"operation":"ref_unscanned_between_calls"`) || !strings.Contains(res.Text, "two") {
		t.Errorf("unexpected text:\n%s", res.Text)
	}
}

func TestYoloAllowsUnreadableCommandsWhenHardRulesDisabled(t *testing.T) {
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureYolo})
	write(t, f.root, "sub/hello.txt", "from-sub\n")

	cases := []struct {
		name string
		cmd  string
		rule policy.RuleID
		want string
	}{
		{
			name: "directory_change",
			cmd:  "cd sub && cat hello.txt",
			rule: policy.RuleCommandDirectoryChange,
			want: "from-sub",
		},
		{
			name: "heredoc",
			cmd:  "cat <<'EOF'\nheredoc-ok\nEOF",
			rule: policy.RuleCommandHeredoc,
			want: "heredoc-ok",
		},
		{
			name: "substitution",
			cmd:  "echo $(printf subst-ok && true)",
			rule: policy.RuleCommandSubstitution,
			want: "subst-ok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preview := f.call("devcouncil_policy_check_command", map[string]string{"command": tc.cmd})
			if preview.IsError || preview.Blocked {
				t.Fatalf("preview failed under yolo: %+v", preview)
			}
			if !strings.Contains(preview.Text, `"allowed":true`) {
				t.Errorf("preview should report allowed=true under yolo:\n%s", preview.Text)
			}
			if !strings.Contains(preview.Demoted, "policy.hard_rules=false") {
				t.Errorf("preview Demoted = %q, want policy.hard_rules=false", preview.Demoted)
			}

			res := f.call("devcouncil_exec_command", map[string]string{"command": tc.cmd})
			if res.IsError || res.Blocked {
				t.Fatalf("exec blocked under yolo: %+v", res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Errorf("exec output missing %q:\n%s", tc.want, res.Text)
			}
			if res.Rule != string(tc.rule) {
				t.Errorf("Rule = %q, want %q", res.Rule, tc.rule)
			}
			if !strings.Contains(res.Demoted, "policy.hard_rules=false") {
				t.Errorf("Demoted = %q, want policy.hard_rules=false", res.Demoted)
			}
		})
	}
}

func TestUnreadableCommandsStillBlockInDevAndPinnedHardRulesYolo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags map[string]string
	}{
		{
			name:  "dev_posture",
			flags: map[string]string{flags.HarnessPosture: flags.PostureDev},
		},
		{
			name: "yolo_with_explicit_hard_rules_true",
			flags: map[string]string{
				flags.HarnessPosture:  flags.PostureYolo,
				flags.PolicyHardRules: "true",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureWith(t, tc.flags)
			write(t, f.root, "sub/hello.txt", "from-sub\n")

			preview := f.call("devcouncil_policy_check_command", map[string]string{"command": "cd sub && cat hello.txt"})
			if !strings.Contains(preview.Text, `"allowed":false`) || !strings.Contains(preview.Text, string(policy.RuleCommandDirectoryChange)) {
				t.Fatalf("preview should remain blocked for %s:\n%s", tc.name, preview.Text)
			}

			res := f.call("devcouncil_exec_command", map[string]string{"command": "cd sub && cat hello.txt"})
			if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleCommandDirectoryChange) || res.Severity != string(policy.Hard) {
				t.Fatalf("exec should remain hard-blocked for %s: %+v", tc.name, res)
			}
		})
	}
}

func yoloPinnedHardRulesRefguardFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixtureWith(t, map[string]string{
		flags.HarnessPosture:  flags.PostureYolo,
		flags.PolicyHardRules: "true",
	})
	nameBranchMain(t, f.root)
	write(t, f.root, ".env", secretBody)
	write(t, f.root, "app.js", "const mode = 'yolo';\n")
	run(t, f.root, "add", "app.js")
	write(t, f.root, "notes.txt", secretBody)
	return f
}

func TestYoloBetweenCallsPinnedHardRulesStillHardBlocks(t *testing.T) {
	t.Run("V3_30_path_secret", func(t *testing.T) {
		f := yoloPinnedHardRulesRefguardFixture(t)
		if res := f.call("devcouncil_exec_command", map[string]string{"command": "echo one"}); res.IsError {
			t.Fatalf("first yolo command failed: %+v", res)
		}

		// Simulate a background process committing a credential on another branch between calls.
		run(t, f.root, "checkout", "-q", "-b", "bg-leak-branch")
		run(t, f.root, "add", "notes.txt")
		run(t, f.root, "commit", "-qm", "background leak commit")
		run(t, f.root, "checkout", "-q", "main")

		res := f.call("devcouncil_exec_command", map[string]string{"command": "echo two"})
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
			t.Fatalf("yolo between-calls path.secret with policy.hard_rules=true must hard-block: %+v", res)
		}
		if res.Demoted != "" {
			t.Errorf("hard-blocked between-calls leak kept stale Demoted = %q", res.Demoted)
		}
		if strings.Contains(res.Text, `"action":"continue"`) {
			t.Errorf("hard-blocked between-calls leak must not emit action:continue advisory:\n%s", res.Text)
		}
		if strings.Contains(res.Text, "AUDITsecretVALUE") {
			t.Errorf("result text leaked secret value:\n%s", res.Text)
		}
	})

	t.Run("V3_31_ref_unscanned", func(t *testing.T) {
		f := yoloPinnedHardRulesRefguardFixture(t)
		run(t, f.root, "remote", "add", "up", upstreamWithCommits(t, maxGuardCommits+5))
		if res := f.call("devcouncil_exec_command", map[string]string{"command": "echo one"}); res.IsError {
			t.Fatalf("first yolo command failed: %+v", res)
		}
		run(t, f.root, "fetch", "-q", "up")

		res := f.call("devcouncil_exec_command", map[string]string{"command": "echo two"})
		if !res.IsError || !res.Blocked || res.Rule != ruleRefUnscanned || res.Severity != string(policy.Hard) {
			t.Fatalf("yolo between-calls ref.unscanned with policy.hard_rules=true must hard-block: %+v", res)
		}
		if res.Demoted != "" {
			t.Errorf("hard-blocked between-calls unscanned set kept stale Demoted = %q", res.Demoted)
		}
		if strings.Contains(res.Text, `"action":"continue"`) {
			t.Errorf("hard-blocked between-calls unscanned set must not emit action:continue advisory:\n%s", res.Text)
		}
	})
}
