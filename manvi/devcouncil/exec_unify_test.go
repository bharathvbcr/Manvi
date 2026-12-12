package devcouncil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestExecCommandChainedDeleteAndUnallowedCommandRequiresBothApprovals(t *testing.T) {
	const command = "rm src/calc.go && printf unallowed-ran"

	t.Run("denying scope.operation after command.not_allowed keeps command blocked", func(t *testing.T) {
		approver := &zfixtoolsRuleApprover{
			allowRules: map[string]bool{string(policy.RuleCommandNotAllowed): true},
		}
		f := newFixture(t)
		f.reg.deps.Approver = approver
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		target := filepath.Join(f.root, "src", "calc.go")
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("package src\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		res := f.call("devcouncil_exec_command", map[string]string{"command": command})
		if !res.IsError {
			t.Fatalf("expected refusal when scope.operation was denied, got: %s", res.Text)
		}
		if !strings.Contains(res.Text, string(policy.RuleOperation)) {
			t.Fatalf("expected %s refusal, got: %s", policy.RuleOperation, res.Text)
		}
		if len(approver.asked) != 2 {
			t.Fatalf("asked %d times, want 2: %+v", len(approver.asked), approver.asked)
		}
		if approver.asked[0].Rule != string(policy.RuleCommandNotAllowed) || approver.asked[0].Path != command {
			t.Errorf("prompt 1 = rule=%q path=%q, want %q on %q",
				approver.asked[0].Rule, approver.asked[0].Path, policy.RuleCommandNotAllowed, command)
		}
		if approver.asked[1].Rule != string(policy.RuleOperation) || approver.asked[1].Path != "src/calc.go" {
			t.Errorf("prompt 2 = rule=%q path=%q, want %q on src/calc.go",
				approver.asked[1].Rule, approver.asked[1].Path, policy.RuleOperation)
		}
		if !zfixtoolsExists(target) {
			t.Fatal("src/calc.go was deleted even though scope.operation was denied")
		}
	})

	t.Run("approving both command.not_allowed and scope.operation runs without duplicate prompts", func(t *testing.T) {
		approver := &zfixtoolsApprover{}
		f := newFixture(t)
		f.reg.deps.Approver = approver
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		target := filepath.Join(f.root, "src", "calc.go")
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("package src\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		res := f.call("devcouncil_exec_command", map[string]string{"command": command})
		if res.IsError {
			t.Fatalf("expected command to run after both approvals, got error: %s", res.Text)
		}
		if !strings.Contains(res.Text, "unallowed-ran") {
			t.Fatalf("expected command output to contain unallowed-ran, got: %s", res.Text)
		}
		if len(approver.asked) != 2 {
			t.Fatalf("asked %d times, want exactly 2 (no duplicate prompts): %+v", len(approver.asked), approver.asked)
		}
		if approver.asked[0].Rule != string(policy.RuleCommandNotAllowed) || approver.asked[0].Path != command {
			t.Errorf("prompt 1 = rule=%q path=%q, want %q on %q",
				approver.asked[0].Rule, approver.asked[0].Path, policy.RuleCommandNotAllowed, command)
		}
		if approver.asked[1].Rule != string(policy.RuleOperation) || approver.asked[1].Path != "src/calc.go" {
			t.Errorf("prompt 2 = rule=%q path=%q, want %q on src/calc.go",
				approver.asked[1].Rule, approver.asked[1].Path, policy.RuleOperation)
		}
		if zfixtoolsExists(target) {
			t.Fatal("expected src/calc.go to be deleted after both approvals")
		}
	})
}

func TestExecCommandHardRedirectDenialDoesNotPromptOperator(t *testing.T) {
	approver := &zfixtoolsApprover{}
	f := newFixture(t)
	f.reg.deps.Approver = approver
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

	res := f.call("devcouncil_exec_command", map[string]string{"command": "printf unallowed-ran > .env"})
	if !res.IsError {
		t.Fatalf("expected hard path.secret refusal, got: %s", res.Text)
	}
	if !strings.Contains(res.Text, string(policy.RuleSecretPath)) {
		t.Fatalf("expected %s refusal, got: %s", policy.RuleSecretPath, res.Text)
	}
	if len(approver.asked) != 0 {
		t.Fatalf("hard path.secret must not prompt operator, got %d prompts: %+v", len(approver.asked), approver.asked)
	}
	if zfixtoolsExists(filepath.Join(f.root, ".env")) {
		t.Fatal(".env was created despite hard path.secret refusal")
	}
}
