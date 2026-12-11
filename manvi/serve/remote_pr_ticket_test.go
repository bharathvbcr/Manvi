package serve

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestServeRemotePrMutationsNeverDemoteAcrossPostures(t *testing.T) {
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cmds := []string{
		"gh pr merge 42 --squash --match-head-commit " + oid,
		"gh pr close 42 --delete-branch",
		"gh api -X PUT repos/acme/app/pulls/42/merge",
		"gh api repos/acme/app/pulls/42 -f state=closed",
	}

	for _, posture := range []Posture{PostureHost, PostureDevCouncil} {
		t.Run(string(posture), func(t *testing.T) {
			s := New(&bytes.Buffer{}, Options{
				HardRules: true,
				Posture:   posture,
			})
			for _, cmd := range cmds {
				raw, _ := json.Marshal(CommandCheckParams{
					Command:          cmd,
					AllowedCommands:  []string{"gh *"},
					EnforceAllowlist: false,
				})
				res, wireErr := s.checkCommand(raw)
				if wireErr != nil {
					t.Fatalf("checkCommand(%q) unexpected wire error: %v", cmd, wireErr)
				}
				d := res.(policy.Decision)
				if d.Action != policy.Deny || d.Rule != policy.RuleCommandRemotePrMutation || d.Severity != policy.Hard || d.Demoted != "" {
					t.Errorf("posture=%s cmd=%q: got action=%s rule=%s severity=%s demoted=%q, want hard deny %s",
						posture, cmd, d.Action, d.Rule, d.Severity, d.Demoted, policy.RuleCommandRemotePrMutation)
				}
			}
		})
	}
}

func TestServeApprovalTicketVerifyReplayAndHeadOIDMismatch(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	oid := "1111111111111111111111111111111111111111"
	wrongOID := "2222222222222222222222222222222222222222"

	ledger, err := policy.NewNonceLedger(filepath.Join(t.TempDir(), "nonces.json"))
	if err != nil {
		t.Fatalf("NewNonceLedger: %v", err)
	}
	verifier := policy.NewTicketVerifier([]ed25519.PublicKey{pub}, ledger).
		WithClock(func() time.Time { return now.Add(time.Minute) })

	s := New(&bytes.Buffer{}, Options{
		HardRules:      true,
		Posture:        PostureHost,
		TicketVerifier: verifier,
	})

	ticket, err := policy.SignApprovalTicket(priv, "acme/app", []policy.BulkPlanItem{
		{Number: 42, Action: "merge", HeadOID: oid, Method: "squash"},
	}, "human:alice", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("SignApprovalTicket: %v", err)
	}

	// 1. Altered head_oid fails closed with hard denial and does not consume nonce.
	rawBadOID, _ := json.Marshal(CommandCheckParams{
		Command:        "gh pr merge 42 --squash --match-head-commit " + wrongOID,
		ApprovalTicket: ticket,
	})
	res, wireErr := s.checkCommand(rawBadOID)
	if wireErr != nil {
		t.Fatalf("unexpected wire error: %v", wireErr)
	}
	d := res.(policy.Decision)
	if d.Action != policy.Deny || d.Severity != policy.Hard || !strings.Contains(d.Reason, "head_oid mismatch") {
		t.Fatalf("expected hard head_oid mismatch denial, got %+v", d)
	}

	// 2. Valid signed ticket authorizes once.
	rawOK, _ := json.Marshal(CommandCheckParams{
		Command:        "gh pr merge 42 --squash --match-head-commit " + oid,
		ApprovalTicket: ticket,
	})
	res, wireErr = s.checkCommand(rawOK)
	if wireErr != nil {
		t.Fatalf("unexpected wire error: %v", wireErr)
	}
	d = res.(policy.Decision)
	if d.Action != policy.Allow || d.GrantID != ticket.TicketID || d.GrantedBy != "human:alice" {
		t.Fatalf("expected allow with grant attribution, got %+v", d)
	}

	// 3. Replaying the consumed nonce fails closed with hard denial.
	res, wireErr = s.checkCommand(rawOK)
	if wireErr != nil {
		t.Fatalf("unexpected wire error: %v", wireErr)
	}
	d = res.(policy.Decision)
	if d.Action != policy.Deny || d.Severity != policy.Hard || !strings.Contains(d.Reason, "replay") {
		t.Fatalf("expected hard replay denial, got %+v", d)
	}
}
