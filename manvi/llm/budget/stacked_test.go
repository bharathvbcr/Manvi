package budget

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func openStackLedger(t *testing.T, limit int64) *Ledger {
	t.Helper()
	l, err := Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), limit)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func stackSnapshot(t *testing.T, l *Ledger) Snapshot {
	t.Helper()
	s, err := l.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestStackAdmitsOnlyWhatEveryLayerAdmits pins both directions: the narrower
// inner envelope refuses what the outer authority would admit, and the outer
// authority refuses what the inner envelope would admit. A refusal releases
// the reservation an earlier layer made.
func TestStackAdmitsOnlyWhatEveryLayerAdmits(t *testing.T) {
	ctx := context.Background()
	req := ReserveRequest{Provider: "anthropic", Model: "m", AmountNanoUSD: 600}

	outer, inner := openStackLedger(t, 10_000), openStackLedger(t, 1_000)
	auth := Stack(outer, inner)
	id, err := auth.Reserve(ctx, req)
	if err != nil {
		t.Fatalf("first reservation: %v", err)
	}
	if _, err := auth.Reserve(ctx, req); err == nil {
		t.Fatal("the inner envelope's ceiling did not refuse the second reservation")
	}
	if n := len(stackSnapshot(t, outer).InFlight); n != 1 {
		t.Fatalf("outer in-flight after the inner refusal = %d, want 1 (the refused attempt's reservation released)", n)
	}
	if err := auth.TransportResult(ctx, id, transport.AttemptResult{State: transport.AttemptAccepted}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Settle(ctx, SettleRequest{AttemptID: id, Provider: "anthropic", Model: "m", Usage: llm.Usage{}, ChargeNanoUSD: 500}); err != nil {
		t.Fatal(err)
	}
	if got := stackSnapshot(t, outer).SpentNanoUSD; got != 500 {
		t.Fatalf("outer spent = %d, want 500: the outer authority must see every settled charge", got)
	}
	if got := stackSnapshot(t, inner).SpentNanoUSD; got != 500 {
		t.Fatalf("inner spent = %d, want 500", got)
	}

	tightOuter, roomyInner := openStackLedger(t, 1_000), openStackLedger(t, 10_000)
	auth = Stack(tightOuter, roomyInner)
	if _, err := auth.Reserve(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Reserve(ctx, req); err == nil {
		t.Fatal("the outer authority's ceiling did not refuse: the inner envelope bypassed it")
	}
	if n := len(stackSnapshot(t, roomyInner).InFlight); n != 1 {
		t.Fatalf("inner in-flight = %d, want 1", n)
	}
}

func TestStackReleasesNotSentOnEveryLayerAndForgetsTheAttempt(t *testing.T) {
	ctx := context.Background()
	outer, inner := openStackLedger(t, 10_000), openStackLedger(t, 10_000)
	auth := Stack(outer, inner)
	id, err := auth.Reserve(ctx, ReserveRequest{Provider: "p", Model: "m", AmountNanoUSD: 100})
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.TransportResult(ctx, id, transport.AttemptResult{State: transport.AttemptNotSent}, false); err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]*Ledger{"outer": outer, "inner": inner} {
		if n := len(stackSnapshot(t, l).InFlight); n != 0 {
			t.Fatalf("%s in-flight = %d after not_sent, want 0", name, n)
		}
	}
	if err := auth.Retain(ctx, RetainRequest{AttemptID: id, BoundNanoUSD: -1}); err == nil {
		t.Fatal("a resolved stacked attempt was still known")
	}
}

type refusingAuthorizer struct{ Authorizer }

func (refusingAuthorizer) Reserve(context.Context, ReserveRequest) (uint64, error) {
	return 0, errors.New("refused")
}

func TestStackWithNoLayersRefuses(t *testing.T) {
	if _, err := Stack().Reserve(context.Background(), ReserveRequest{}); err == nil {
		t.Fatal("an empty stack admitted an attempt")
	}
	if _, err := Stack(nil, refusingAuthorizer{}).Reserve(context.Background(), ReserveRequest{}); err == nil {
		t.Fatal("a refusing layer was bypassed")
	}
}

func TestProviderAuthorityPrefersAuthorizerOverLedger(t *testing.T) {
	l := openStackLedger(t, 100)
	if (&Provider{Ledger: l}).Authority() != Authorizer(l) {
		t.Fatal("Authority did not return the ledger")
	}
	if (&Provider{}).Authority() != nil {
		t.Fatal("Authority of an unmetered provider is not nil")
	}
	other := refusingAuthorizer{}
	if (&Provider{Ledger: l, Authorizer: other}).Authority() != Authorizer(other) {
		t.Fatal("Authority did not prefer the Authorizer")
	}
}
