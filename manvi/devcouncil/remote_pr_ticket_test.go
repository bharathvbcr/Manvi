package devcouncil

import (
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestExecCommandDeniesRemotePrMutationsAcrossDevAndStrictPostures(t *testing.T) {
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cmds := []string{
		"gh pr merge 42 --squash --match-head-commit " + oid,
		"gh pr close 42",
		"gh api -X PUT repos/acme/app/pulls/42/merge",
		"gh api repos/acme/app/pulls/42 -f state=closed",
	}

	for _, posture := range []string{flags.PostureDev, flags.PostureStrict} {
		t.Run(posture, func(t *testing.T) {
			f := newFixtureWith(t, map[string]string{flags.HarnessPosture: posture})
			checkout(t, f)

			for _, cmd := range cmds {
				res := f.call("devcouncil_exec_command", map[string]any{"command": cmd})
				if !res.IsError || res.Rule != string(policy.RuleCommandRemotePrMutation) || res.Severity != string(policy.Hard) {
					t.Errorf("posture=%s cmd=%q: got IsError=%v rule=%q severity=%q text=%q, want hard %s",
						posture, cmd, res.IsError, res.Rule, res.Severity, res.Text, policy.RuleCommandRemotePrMutation)
				}
			}
		})
	}
}

func TestExecCommandTicketReplayAndHeadOIDMismatchDeniedHard(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wrongOID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	checkout(t, f)

	ledger, err := policy.NewNonceLedger(filepath.Join(t.TempDir(), "nonces.json"))
	if err != nil {
		t.Fatalf("NewNonceLedger: %v", err)
	}
	f.reg.deps.TicketVerifier = policy.NewTicketVerifier([]ed25519.PublicKey{pub}, ledger).
		WithClock(func() time.Time { return now.Add(time.Minute) })

	ticket, err := policy.SignApprovalTicket(priv, "acme/app", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:alice", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket: %v", err)
	}

	// Mismatched head_oid is denied hard without consuming nonce.
	resBad := f.call("devcouncil_exec_command", map[string]any{
		"command":         "gh pr merge 42 --squash --match-head-commit " + wrongOID,
		"approval_ticket": ticket,
	})
	if !resBad.IsError || resBad.Rule != string(policy.RuleCommandRemotePrMutation) || !strings.Contains(resBad.Text, "head_oid mismatch") {
		t.Fatalf("expected hard head_oid mismatch denial, got %+v", resBad)
	}

	// Pre-consume the nonce to verify replay rejection even before spawning gh.
	if err := ledger.Consume(ticket.Nonce, ticket.TicketID, ticket.PlanDigest, now); err != nil {
		t.Fatalf("pre-consume nonce: %v", err)
	}
	resReplay := f.call("devcouncil_exec_command", map[string]any{
		"command":         "gh pr merge 42 --squash --match-head-commit " + oid,
		"approval_ticket": ticket,
	})
	if !resReplay.IsError || resReplay.Rule != string(policy.RuleCommandRemotePrMutation) || !strings.Contains(resReplay.Text, "replay") {
		t.Fatalf("expected hard replay denial, got %+v", resReplay)
	}
}
