package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"

	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
)

const ticketHead = "0123456789abcdef0123456789abcdef01234567"

// ticketServer is one server's options over the ledger at path, and a signer it
// trusts. Each call opens the ledger again, as another process would.
func ticketServer(t *testing.T, path string, pub ed25519.PublicKey) Options {
	t.Helper()
	ledger, err := policy.NewNonceLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	opts := hostOpts()
	opts.ApprovalTicketVerifier = policy.NewTicketVerifier([]ed25519.PublicKey{pub}, ledger)
	opts.ApprovalNonceLedgerPath = path
	return opts
}

func signTicket(t *testing.T, priv ed25519.PrivateKey, items ...policy.BulkPlanItem) *policy.ApprovalTicket {
	t.Helper()
	ticket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", items, "human:test", time.Now(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}

// Another server is between its check and its write when this one is asked about
// the same ticket. This one has to wait, and then see that the ticket is used.
func TestApprovalTicketWaitsForTheOtherServersLedgerWrite(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// The directory does not exist yet: the first server to need the lock makes it.
	path := filepath.Join(t.TempDir(), "state", "approval-nonces.json")
	first, second := ticketServer(t, path, pub), ticketServer(t, path, pub)
	check := func(opts Options, ticket *policy.ApprovalTicket) policy.Decision {
		t.Helper()
		return decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
			Command: "gh pr ready 7 --repo acme/gitpulse", ApprovalTicket: ticket,
		}))[0])
	}
	item := policy.BulkPlanItem{Number: 7, Action: "ready", HeadOID: ticketHead}
	if d := check(first, signTicket(t, priv, item)); d.Action != policy.Allow {
		t.Fatalf("a fresh ticket: %+v", d)
	}

	ticket := signTicket(t, priv, item)
	unlock, err := filelock.Lock(context.Background(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan policy.Decision, 1)
	go func() { result <- check(second, ticket) }()
	select {
	case d := <-result:
		unlock()
		t.Fatalf("a server decided while another held the ledger: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
	// The other server finishes: it records the ticket and lets go.
	if err := first.ApprovalTicketVerifier.VerifyAndConsumeForCommand(ticket, "gh pr ready 7 --repo acme/gitpulse", ""); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if d := <-result; d.Action != policy.Deny || d.Severity != policy.Hard || !strings.Contains(d.Reason, "already consumed") {
		t.Fatalf("the ticket was accepted twice: %+v", d)
	}
}

// A ledger nobody can lock leaves the write refused and the ticket unused.
func TestApprovalTicketIsRefusedWhenTheLedgerCannotBeLocked(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := approvalLedgerLockWait
	approvalLedgerLockWait = 50 * time.Millisecond
	t.Cleanup(func() { approvalLedgerLockWait = old })
	path := filepath.Join(t.TempDir(), "approval-nonces.json")
	opts := ticketServer(t, path, pub)
	ticket := signTicket(t, priv, policy.BulkPlanItem{Number: 7, Action: "ready", HeadOID: ticketHead})
	request := commandCheckWith(t, CommandCheckParams{Command: "gh pr ready 7 --repo acme/gitpulse", ApprovalTicket: ticket})

	unlock, err := filelock.Lock(context.Background(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	d := decodeDecision(t, roundTrip(t, opts, request)[0])
	unlock()
	if d.Action != policy.Deny || d.Severity != policy.Hard || !strings.Contains(d.Reason, "lock the approval nonce ledger") {
		t.Fatalf("with the ledger locked: %+v", d)
	}
	if d := decodeDecision(t, roundTrip(t, opts, request)[0]); d.Action != policy.Allow {
		t.Fatalf("the refused try used the ticket up: %+v", d)
	}
}

// A request that was given up stops waiting for the ledger, and its ticket is
// still good for the next one.
func TestApprovalTicketStopsWaitingForTheLedgerWhenTheRequestEnds(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := approvalLedgerLockWait
	approvalLedgerLockWait = time.Minute
	t.Cleanup(func() { approvalLedgerLockWait = old })
	path := filepath.Join(t.TempDir(), "approval-nonces.json")
	srv := New(nil, ticketServer(t, path, pub))
	params := CommandCheckParams{
		Command:        "gh pr ready 7 --repo acme/gitpulse",
		ApprovalTicket: signTicket(t, priv, policy.BulkPlanItem{Number: 7, Action: "ready", HeadOID: ticketHead}),
	}

	unlock, err := filelock.Lock(context.Background(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	started := time.Now()
	d, rpcErr := srv.checkCommand(ctx, params)
	waited := time.Since(started)
	unlock()
	if rpcErr != nil || d.Action != policy.Deny || d.Severity != policy.Hard || !strings.Contains(d.Reason, "lock the approval nonce ledger") {
		t.Fatalf("with the request ended: %+v, %v", d, rpcErr)
	}
	if waited > 30*time.Second {
		t.Fatalf("an ended request waited %s for the ledger", waited)
	}
	if d, rpcErr := srv.checkCommand(t.Context(), params); rpcErr != nil || d.Action != policy.Allow {
		t.Fatalf("the refused try used the ticket up: %+v, %v", d, rpcErr)
	}
}

// gh cannot pin a head for anything but a merge, so the host says what the head
// is now. One that moved since the signature is refused.
func TestApprovalTicketComparesTheHeadTheHostReports(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const pushed = "fedcba9876543210fedcba9876543210fedcba98"
	opts := ticketServer(t, filepath.Join(t.TempDir(), "approval-nonces.json"), pub)
	for _, tc := range []struct {
		action, method, command string
	}{
		{"review", "approve", "gh pr review 7 --approve --repo acme/gitpulse"},
		{"ready", "", "gh pr ready 7 --repo acme/gitpulse"},
		{"close", "", "gh pr close 7 --repo acme/gitpulse"},
		{"reopen", "", "gh pr reopen 7 --repo acme/gitpulse"},
	} {
		ticket := signTicket(t, priv, policy.BulkPlanItem{Number: 7, Action: tc.action, HeadOID: ticketHead, Method: tc.method})
		ask := func(head string) policy.Decision {
			t.Helper()
			return decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
				Command: tc.command, ApprovalTicket: ticket, PRHeadOID: head,
			}))[0])
		}
		for _, head := range []string{pushed, "0123456", "not a commit"} {
			if d := ask(head); d.Action != policy.Deny || d.Severity != policy.Hard || !strings.Contains(d.Reason, "head_oid mismatch") {
				t.Errorf("%s with the head at %q: %+v", tc.action, head, d)
			}
		}
		if d := ask(strings.ToUpper(ticketHead)); d.Action != policy.Allow || strings.Contains(d.Reason, "not compared") {
			t.Errorf("%s with the signed head: %+v", tc.action, d)
		}
	}

	// A blank head is no head, and a comment that names the merge flag pins nothing.
	ticket := signTicket(t, priv, policy.BulkPlanItem{Number: 7, Action: "review", HeadOID: ticketHead, Method: "comment"})
	d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
		Command: "gh pr review 7 --comment --body 'use --match-head-commit' --repo acme/gitpulse", ApprovalTicket: ticket, PRHeadOID: " ",
	}))[0])
	if d.Action != policy.Allow || !strings.Contains(d.Reason, "head commit was not compared") {
		t.Errorf("without a head: %+v", d)
	}
}
