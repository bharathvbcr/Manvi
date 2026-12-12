package budget_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestTierPricingReserveChargeAndFailClosed(t *testing.T) {
	cat, err := budget.DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog: %v", err)
	}
	if cat.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", cat.SchemaVersion)
	}
	bedrockPrices := cat.PricesForProvider("bedrock", nil)
	p, ok := bedrockPrices["anthropic.claude-3-7-sonnet-20250219-v1:0"]
	if !ok {
		t.Fatal("missing bedrock claude-3-7-sonnet in pricing catalog")
	}

	// Standard tier reservation & charge.
	stdRes, err := p.ReserveForTier("", 1000, 500)
	if err != nil {
		t.Fatalf("ReserveForTier(standard): %v", err)
	}
	// Flex tier reservation & charge (50% of standard).
	flexRes, err := p.ReserveForTier(llm.ServiceTierFlex, 1000, 500)
	if err != nil {
		t.Fatalf("ReserveForTier(flex): %v", err)
	}
	if flexRes*2 != stdRes {
		t.Fatalf("flexRes=%d, stdRes=%d; want flexRes == stdRes/2", flexRes, stdRes)
	}
	// Batch tier reservation & charge (50% of standard).
	batchRes, err := p.ReserveForTier(llm.ServiceTierBatch, 1000, 500)
	if err != nil {
		t.Fatalf("ReserveForTier(batch): %v", err)
	}
	if batchRes*2 != stdRes {
		t.Fatalf("batchRes=%d, stdRes=%d; want batchRes == stdRes/2", batchRes, stdRes)
	}

	// Unpriced tier must fail closed.
	if _, err := p.ReserveForTier(llm.ServiceTierPriority, 1000, 500); err == nil || !strings.Contains(err.Error(), "unpriced service tier") {
		t.Fatalf("ReserveForTier(priority) = %v, want unpriced service tier error", err)
	}
	if _, err := p.Charge(llm.Usage{InputTokens: 100, OutputTokens: 50, ServiceTier: "nonexistent"}); err == nil {
		t.Fatal("Charge(nonexistent tier) succeeded, want fail-closed error")
	}

	stdCharge, err := p.Charge(llm.Usage{InputTokens: 1000, OutputTokens: 200})
	if err != nil {
		t.Fatalf("Charge(standard): %v", err)
	}
	flexCharge, err := p.Charge(llm.Usage{InputTokens: 1000, OutputTokens: 200, ServiceTier: llm.ServiceTierFlex})
	if err != nil {
		t.Fatalf("Charge(flex): %v", err)
	}
	batchCharge, err := p.Charge(llm.Usage{InputTokens: 1000, OutputTokens: 200, ServiceTier: llm.ServiceTierBatch})
	if err != nil {
		t.Fatalf("Charge(batch): %v", err)
	}
	if flexCharge*2 != stdCharge || batchCharge*2 != stdCharge {
		t.Fatalf("std=%d flex=%d batch=%d; want flex and batch == std/2", stdCharge, flexCharge, batchCharge)
	}
}

func TestHostAuthorizerForwardsServiceTier(t *testing.T) {
	var seenReserveTier, seenSettleTier, seenRetainTier string
	auth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		tier, _ := m["service_tier"].(string)
		switch op {
		case budget.OpBudgetReserve:
			seenReserveTier = tier
			return json.Unmarshal([]byte(`{"attempt_id":9,"reserved_nano_usd":1000}`), result)
		case budget.OpBudgetSettle:
			seenSettleTier = tier
			return json.Unmarshal([]byte(`{"cost_nano_usd":500}`), result)
		case budget.OpBudgetRetain:
			seenRetainTier = tier
			return json.Unmarshal([]byte(`{"retained_nano_usd":1000}`), result)
		}
		return nil
	}, time.Second)

	id, err := auth.Reserve(context.Background(), budget.ReserveRequest{
		Provider:     "bedrock",
		Model:        "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:  llm.ServiceTierFlex,
		PromptTokens: 100,
		OutputTokens: 50,
	})
	if err != nil || id != 9 {
		t.Fatalf("Reserve = (%d, %v), want (9, nil)", id, err)
	}
	if seenReserveTier != llm.ServiceTierFlex {
		t.Fatalf("reserve service_tier = %q, want %q", seenReserveTier, llm.ServiceTierFlex)
	}

	u := llm.Usage{InputTokens: 100, OutputTokens: 50, ServiceTier: llm.ServiceTierFlex}
	cost, err := auth.Settle(context.Background(), budget.SettleRequest{
		AttemptID:   id,
		Provider:    "bedrock",
		Model:       "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier: llm.ServiceTierFlex,
		Usage:       u,
	})
	if err != nil || cost != 500 {
		t.Fatalf("Settle = (%d, %v), want (500, nil)", cost, err)
	}
	if seenSettleTier != llm.ServiceTierFlex {
		t.Fatalf("settle service_tier = %q, want %q", seenSettleTier, llm.ServiceTierFlex)
	}
	if got, ok := auth.SettledCost("anthropic.claude-3-7-sonnet-20250219-v1:0", u); !ok || got != 500 {
		t.Fatalf("SettledCost(flex) = (%d, %v), want (500, true)", got, ok)
	}
	// Standard-tier lookup for identical token counts must not collide with flex cache entry.
	if _, ok := auth.SettledCost("anthropic.claude-3-7-sonnet-20250219-v1:0", llm.Usage{InputTokens: 100, OutputTokens: 50}); ok {
		t.Fatal("SettledCost collided across different service tiers")
	}

	if err := auth.Retain(context.Background(), budget.RetainRequest{
		AttemptID:    id,
		Provider:     "bedrock",
		Model:        "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:  llm.ServiceTierBatch,
		BoundNanoUSD: -1,
	}); err != nil {
		t.Fatalf("Retain failed: %v", err)
	}
	if seenRetainTier != llm.ServiceTierBatch {
		t.Fatalf("retain service_tier = %q, want %q", seenRetainTier, llm.ServiceTierBatch)
	}
}
