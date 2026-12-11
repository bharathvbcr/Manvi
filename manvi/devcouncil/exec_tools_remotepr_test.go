package devcouncil

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestExecCommandFailsClosedOnRemotePrMutationAcrossPostures(t *testing.T) {
	commands := []string{
		"gh pr merge 42 --squash",
		"gh pr close 42",
		"gh pr ready 42",
		"gh pr reopen 42",
		"gh api -X PUT repos/owner/repo/pulls/42/merge",
	}

	for _, posture := range []string{flags.PostureDev, flags.PostureStrict} {
		t.Run("posture_"+posture, func(t *testing.T) {
			f := newFixture(t)
			if err := f.reg.deps.Gate.Flags.LoadConfig(map[string]string{
				flags.HarnessPosture: posture,
			}); err != nil {
				t.Fatalf("set posture %s: %v", posture, err)
			}
			f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

			for _, cmd := range commands {
				res := f.call("devcouncil_exec_command", map[string]string{"command": cmd})
				if !res.IsError {
					t.Errorf("posture=%s %q: unexpectedly succeeded: %s", posture, cmd, res.Text)
					continue
				}
				if !strings.Contains(res.Text, string(policy.RuleCommandRemotePrMutation)) {
					t.Errorf("posture=%s %q: error %q does not cite %q",
						posture, cmd, res.Text, policy.RuleCommandRemotePrMutation)
				}
			}
		})
	}
}
