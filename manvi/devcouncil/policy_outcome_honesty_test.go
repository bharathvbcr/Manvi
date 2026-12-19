package devcouncil

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/grants"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

func TestDecisionPayloadMarksDegradedNotClean(t *testing.T) {
	f := newFixture(t)
	d := policy.Decision{
		Action:   policy.Allow,
		Rule:     policy.RuleNone,
		Severity: policy.Soft,
		Reason:   "allowed with degraded check",
		Target:   "src/calc.go",
		Degraded: []string{"repo map unavailable"},
	}

	payload := f.reg.decisionPayload(d)
	clean, ok := payload["clean"].(bool)
	if !ok || clean {
		t.Fatalf("decisionPayload clean = %v (present=%v), want false for degraded decision", payload["clean"], ok)
	}
	degraded, ok := payload["degraded"].([]string)
	if !ok || len(degraded) != 1 || degraded[0] != "repo map unavailable" {
		t.Fatalf("decisionPayload degraded = %#v, want [\"repo map unavailable\"]", payload["degraded"])
	}
}

func TestPolicyCheckAndCommandAnnotateDegradedDecisions(t *testing.T) {
	f := newFixtureWith(t, map[string]string{
		flags.HarnessPosture: flags.PostureYolo,
	})

	writeRes := f.call("devcouncil_policy_check_write", map[string]string{"path": ".env"})
	if writeRes.IsError {
		t.Fatalf("devcouncil_policy_check_write returned error: %s", writeRes.Text)
	}
	if len(writeRes.Degraded) == 0 {
		t.Fatalf("devcouncil_policy_check_write Result.Degraded is empty, want degraded annotation: %+v", writeRes)
	}
	var writePayload map[string]any
	if err := json.Unmarshal([]byte(writeRes.Text), &writePayload); err != nil {
		t.Fatalf("devcouncil_policy_check_write returned non-JSON text: %v (%q)", err, writeRes.Text)
	}
	if clean, ok := writePayload["clean"].(bool); !ok || clean {
		t.Fatalf("devcouncil_policy_check_write payload clean = %v (present=%v), want false", writePayload["clean"], ok)
	}

	cmdRes := f.call("devcouncil_policy_check_command", map[string]string{"command": "git push --force origin main"})
	if cmdRes.IsError {
		t.Fatalf("devcouncil_policy_check_command returned error: %s", cmdRes.Text)
	}
	if len(cmdRes.Degraded) == 0 {
		t.Fatalf("devcouncil_policy_check_command Result.Degraded is empty, want degraded annotation: %+v", cmdRes)
	}
	var cmdPayload map[string]any
	if err := json.Unmarshal([]byte(cmdRes.Text), &cmdPayload); err != nil {
		t.Fatalf("devcouncil_policy_check_command returned non-JSON text: %v (%q)", err, cmdRes.Text)
	}
	if clean, ok := cmdPayload["clean"].(bool); !ok || clean {
		t.Fatalf("devcouncil_policy_check_command payload clean = %v (present=%v), want false", cmdPayload["clean"], ok)
	}
}

func TestListAllMCPToolsPreservesSecondaryServerGrantsAndQualifications(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("setup: checkout = %v", out)
	}

	stub := mcpStub(t)
	mgr := mcp.NewManager(f.root)
	for _, name := range []string{"alpha", "beta"} {
		marker := filepath.Join(t.TempDir(), name+"-spawned")
		if err := mgr.RegisterServer(mcp.ServerConfig{
			Name:    name,
			Command: stub,
			Args:    []string{marker},
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	now := time.Now()
	if bad := f.reg.deps.Gate.Ledger.Restore([]grants.Grant{
		{
			ID:        "g-1",
			Grantor:   grants.Grantor{Authority: grants.Human, ID: "operator"},
			Reason:    "allow alpha listing",
			Scope:     grants.Scope{Rules: []policy.RuleID{policy.RuleCommandNotAllowed}, Paths: []string{"mcp_list_tools alpha"}},
			IssuedAt:  now,
			ExpiresAt: now.Add(time.Hour),
		},
		{
			ID:        "g-2",
			Grantor:   grants.Grantor{Authority: grants.Human, ID: "operator"},
			Reason:    "allow beta listing",
			Scope:     grants.Scope{Rules: []policy.RuleID{policy.RuleCommandNotAllowed}, Paths: []string{"mcp_list_tools beta"}},
			IssuedAt:  now,
			ExpiresAt: now.Add(time.Hour),
		},
	}); len(bad) > 0 {
		t.Fatalf("restore grants rejected: %v", bad)
	}

	res := f.call("mcp_list_tools", map[string]any{})
	if res.IsError || res.Blocked {
		t.Fatalf("mcp_list_tools failed: %+v", res)
	}
	if res.GrantID != "g-1" {
		t.Fatalf("Result.GrantID = %q, want %q", res.GrantID, "g-1")
	}
	joined := strings.Join(res.Degraded, "\n")
	if !strings.Contains(joined, "g-2") {
		t.Fatalf("Result.Degraded = %v, want secondary grant %q recorded", res.Degraded, "g-2")
	}
}
