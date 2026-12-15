package budget

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestTierRatesPricingAndCatalog(t *testing.T) {
	cat, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog: %v", err)
	}
	if cat.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", cat.SchemaVersion)
	}
	bedrockPrices := cat.PricesForProvider("bedrock", nil)
	p, ok := bedrockPrices["anthropic.claude-3-7-sonnet-20250219-v1:0"]
	if !ok {
		t.Fatal("missing bedrock claude-3-7-sonnet in catalog")
	}

	usage := llm.Usage{
		InputTokens:     1000,
		OutputTokens:    500,
		CacheReadTokens: 200,
	}
	stdCharge, err := p.Charge(usage)
	if err != nil {
		t.Fatalf("standard Charge: %v", err)
	}
	// 800*3000 + 200*300 + 500*15000 = 2400000 + 60000 + 7500000 = 9960000
	if stdCharge != 9_960_000 {
		t.Fatalf("standard charge = %d, want 9960000", stdCharge)
	}

	flexUsage := usage
	flexUsage.ServiceTier = llm.ServiceTierFlex
	flexCharge, err := p.Charge(flexUsage)
	if err != nil {
		t.Fatalf("flex Charge: %v", err)
	}
	// 800*2250 + 200*225 + 500*11250 = 1800000 + 45000 + 5625000 = 7470000
	if flexCharge != 7_470_000 {
		t.Fatalf("flex charge = %d, want 7470000", flexCharge)
	}

	batchUsage := usage
	batchUsage.ServiceTier = llm.ServiceTierBatch
	batchCharge, err := p.Charge(batchUsage)
	if err != nil {
		t.Fatalf("batch Charge: %v", err)
	}
	// 800*1500 + 200*150 + 500*7500 = 1200000 + 30000 + 3750000 = 4980000
	if batchCharge != 4_980_000 {
		t.Fatalf("batch charge = %d, want 4980000", batchCharge)
	}

	// Unsupported tier must fail closed.
	badUsage := usage
	badUsage.ServiceTier = "nonexistent"
	if _, err := p.Charge(badUsage); err == nil {
		t.Fatal("expected error for unsupported service tier")
	}

	// ReserveForTier must use tier-specific rates.
	stdRes, err := p.ReserveForTier("", 1000, 500)
	if err != nil {
		t.Fatalf("ReserveForTier standard: %v", err)
	}
	batchRes, err := p.ReserveForTier(llm.ServiceTierBatch, 1000, 500)
	if err != nil {
		t.Fatalf("ReserveForTier batch: %v", err)
	}
	if batchRes*2 != stdRes {
		t.Fatalf("batch reserve = %d, standard reserve = %d; want 50%% ratio", batchRes, stdRes)
	}
}

func TestHostAuthorizerForwardsServiceTier(t *testing.T) {
	var seenReserveTier, seenSettleTier, seenRetainTier string
	auth := NewHostAuthorizer(func(_ context.Context, op string, params any, result any) error {
		switch op {
		case OpBudgetReserve:
			p := params.(HostReserveParams)
			seenReserveTier = p.ServiceTier
			*(result.(*HostReserveResult)) = HostReserveResult{AttemptID: 42, ReservedNanoUSD: 1000}
		case OpBudgetSettle:
			p := params.(HostSettleParams)
			seenSettleTier = p.ServiceTier
			*(result.(*HostSettleResult)) = HostSettleResult{CostNanoUSD: 500}
		case OpBudgetRetain:
			p := params.(HostRetainParams)
			seenRetainTier = p.ServiceTier
			*(result.(*HostRetainResult)) = HostRetainResult{RetainedNanoUSD: 1000}
		}
		return nil
	}, 0)

	id, err := auth.Reserve(context.Background(), ReserveRequest{
		Provider:      "bedrock",
		Model:         "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:   llm.ServiceTierFlex,
		AmountNanoUSD: 1000,
		PromptTokens:  100,
		OutputTokens:  50,
	})
	if err != nil || id != 42 {
		t.Fatalf("Reserve = (%d, %v), want (42, nil)", id, err)
	}
	if seenReserveTier != llm.ServiceTierFlex {
		t.Fatalf("reserve service_tier = %q, want %q", seenReserveTier, llm.ServiceTierFlex)
	}

	flexUsage := llm.Usage{InputTokens: 100, OutputTokens: 50, ServiceTier: llm.ServiceTierFlex}
	cost, err := auth.Settle(context.Background(), SettleRequest{
		AttemptID:     42,
		Provider:      "bedrock",
		Model:         "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:   llm.ServiceTierFlex,
		Usage:         flexUsage,
		ChargeNanoUSD: 500,
	})
	if err != nil || cost != 500 {
		t.Fatalf("Settle = (%d, %v), want (500, nil)", cost, err)
	}
	if seenSettleTier != llm.ServiceTierFlex {
		t.Fatalf("settle service_tier = %q, want %q", seenSettleTier, llm.ServiceTierFlex)
	}
	if got, ok := auth.SettledCost("anthropic.claude-3-7-sonnet-20250219-v1:0", flexUsage); !ok || got != 500 {
		t.Fatalf("SettledCost(flex) = (%d, %v), want (500, true)", got, ok)
	}
	// Default tier with identical token counts must not collide with flex cached cost.
	stdUsage := llm.Usage{InputTokens: 100, OutputTokens: 50}
	if _, ok := auth.SettledCost("anthropic.claude-3-7-sonnet-20250219-v1:0", stdUsage); ok {
		t.Fatal("SettledCost(default) collided with flex entry")
	}

	if err := auth.Retain(context.Background(), RetainRequest{
		AttemptID:    42,
		Provider:     "bedrock",
		Model:        "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:  llm.ServiceTierBatch,
		BoundNanoUSD: 1000,
	}); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	if seenRetainTier != llm.ServiceTierBatch {
		t.Fatalf("retain service_tier = %q, want %q", seenRetainTier, llm.ServiceTierBatch)
	}
}

func TestBatchReservationSurvivesSubmittingProcessExitAndSettles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	deadPID := exitedPID(t, filepath.Join(t.TempDir(), "scratch.json"), 0)

	l, err := Open(context.Background(), path, 10_000_000)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	batchID, err := l.ReserveBatch(context.Background(), BatchReserveRequest{
		Provider:      "bedrock",
		Model:         "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:   llm.ServiceTierBatch,
		AmountNanoUSD: 2_000_000,
	})
	if err != nil {
		t.Fatalf("ReserveBatch: %v", err)
	}
	jobARN := "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/abc123"
	if err := l.AcceptBatch(context.Background(), batchID, jobARN); err != nil {
		t.Fatalf("AcceptBatch: %v", err)
	}

	// Simulate the submitting CLI process exiting (dead PID + foreign owner token),
	// alongside a regular non-batch dead attempt that SHOULD be reclaimed.
	if err := l.update(context.Background(), func(s *Snapshot) error {
		for i := range s.InFlight {
			if s.InFlight[i].ID == batchID {
				s.InFlight[i].PID = deadPID
				s.InFlight[i].Owner = "dead-submitting-cli-token"
			}
		}
		deadSyncID := s.NextID
		s.NextID++
		s.InFlight = append(s.InFlight, Attempt{
			ID:              deadSyncID,
			Provider:        "bedrock",
			Model:           "anthropic.claude-3-7-sonnet-20250219-v1:0",
			State:           stateAccepted,
			ReservedNanoUSD: 100_000,
			PID:             deadPID,
			Owner:           "dead-sync-cli-token",
		})
		return nil
	}); err != nil {
		t.Fatalf("inject dead owner: %v", err)
	}

	// Reconcile must reclaim the dead sync attempt but leave the durable batch attempt untouched.
	reclaimed, err := l.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0].ID == batchID {
		t.Fatalf("unexpected reclaimed attempts: %+v", reclaimed)
	}

	snap := snapshot(t, l)
	if len(snap.InFlight) != 1 || snap.InFlight[0].ID != batchID || snap.InFlight[0].RemoteJobID != jobARN {
		t.Fatalf("durable batch attempt did not survive Reconcile: %+v", snap.InFlight)
	}

	// A fresh worker process opens the ledger and settles the batch attempt out-of-band.
	workerLedger, err := Open(context.Background(), path, 10_000_000)
	if err != nil {
		t.Fatalf("Open worker ledger: %v", err)
	}
	if err := workerLedger.SettleBatch(context.Background(), batchID, 750_000); err != nil {
		t.Fatalf("SettleBatch: %v", err)
	}

	after := snapshot(t, workerLedger)
	if len(after.InFlight) != 0 {
		t.Fatalf("expected 0 in-flight after SettleBatch, got %+v", after.InFlight)
	}
	if after.SpentNanoUSD != 750_000 || after.Settled != 1 {
		t.Fatalf("spent=%d settled=%d, want 750000 and 1", after.SpentNanoUSD, after.Settled)
	}
	if after.RetainedNanoUSD != 100_000 || after.RetainedAttempts != 1 {
		t.Fatalf("retained=%d attempts=%d, want 100000 and 1", after.RetainedNanoUSD, after.RetainedAttempts)
	}
}

func TestBatchReleaseAndRetain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(context.Background(), path, 10_000_000)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	id1, err := l.ReserveBatch(context.Background(), BatchReserveRequest{
		Provider:      "bedrock",
		Model:         "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:   llm.ServiceTierBatch,
		AmountNanoUSD: 500_000,
	})
	if err != nil {
		t.Fatalf("ReserveBatch 1: %v", err)
	}
	if err := l.ReleaseBatch(context.Background(), id1); err != nil {
		t.Fatalf("ReleaseBatch: %v", err)
	}
	snap := snapshot(t, l)
	if len(snap.InFlight) != 0 || snap.RefusedAttempts != 1 || snap.CommittedNanoUSD() != 0 {
		t.Fatalf("after ReleaseBatch: %+v", snap)
	}

	id2, err := l.ReserveBatch(context.Background(), BatchReserveRequest{
		Provider:      "bedrock",
		Model:         "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:   llm.ServiceTierBatch,
		AmountNanoUSD: 800_000,
		RemoteJobID:   "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/ret",
	})
	if err != nil {
		t.Fatalf("ReserveBatch 2: %v", err)
	}
	if err := l.RetainBatch(context.Background(), id2, -1); err != nil {
		t.Fatalf("RetainBatch: %v", err)
	}
	snap2 := snapshot(t, l)
	if len(snap2.InFlight) != 0 || snap2.RetainedNanoUSD != 800_000 || snap2.RetainedAttempts != 1 {
		t.Fatalf("after RetainBatch: %+v", snap2)
	}
}
