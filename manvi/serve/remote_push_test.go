package serve

import (
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func checkCommandDecision(t *testing.T, opts Options, p CommandCheckParams) policy.Decision {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	resps := roundTrip(t, opts, Request{ID: "1", Op: OpPolicyCheckCommand, Params: raw})
	return decodeDecision(t, resps[0])
}

func TestHostPostureDeniesRemotePushWithoutDemotion(t *testing.T) {
	for _, cmd := range []string{
		"git push",
		"git push origin feat/ok",
		"git push origin main",
	} {
		d := checkCommandDecision(t, hostOpts(), CommandCheckParams{Command: cmd})
		if d.Action != policy.Deny || d.Rule != policy.RuleCommandRemotePush || d.Severity != policy.Soft {
			t.Errorf("%q under PostureHost: got %s/%s/%s (demoted=%q), want deny/%s/soft",
				cmd, d.Action, d.Rule, d.Severity, d.Demoted, policy.RuleCommandRemotePush)
		}
		if d.Demoted != "" {
			t.Errorf("%q under PostureHost: must not be demoted, got %q", cmd, d.Demoted)
		}
	}

	// Dry-run pushes are not blocked by command.remote_push.
	dryRun := checkCommandDecision(t, hostOpts(), CommandCheckParams{Command: "git push --dry-run origin feat/ok"})
	if dryRun.Action == policy.Deny && dryRun.Rule == policy.RuleCommandRemotePush {
		t.Errorf("dry-run push must not be denied by command.remote_push: %+v", dryRun)
	}
}

func TestUserInitiatedPushClearsRemotePushButNotForcePush(t *testing.T) {
	uiPush := checkCommandDecision(t, hostOpts(), CommandCheckParams{
		Command:       "git push origin feat/ok",
		UserInitiated: true,
	})
	if uiPush.Action != policy.Allow {
		t.Fatalf("user-initiated non-force push should be allowed, got %+v", uiPush)
	}

	uiForce := checkCommandDecision(t, hostOpts(), CommandCheckParams{
		Command:       "git push --force origin main",
		UserInitiated: true,
	})
	if uiForce.Action != policy.Deny || uiForce.Rule != policy.RuleCommandForcePush || uiForce.Severity != policy.Hard {
		t.Fatalf("user-initiated force push must still be hard-denied, got %+v", uiForce)
	}
}
