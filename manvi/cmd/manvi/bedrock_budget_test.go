package main

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Bedrock routes every HTTP attempt through the transport admission gate and
// publishes catalog pricing for known Claude models, while failing closed when
// a model ID has no catalog entry under a spend cap.
func TestBedrockIsMeteredAndRefusedUnderASpendCap(t *testing.T) {
	t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "ledger.json"))
	t.Setenv(envBudgetDaily, "25")
	t.Setenv(envBudgetRun, "5")
	t.Setenv(envAnthropicBudget, "")

	p, err := buildProvider(context.Background(), bedrock.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	bp, ok := p.(*budget.Provider)
	if !ok {
		t.Fatalf("bedrock provider = %T, want *budget.Provider so a spend cap applies", p)
	}
	pricer, ok := bp.Inner.(budget.Pricer)
	if !ok {
		t.Fatalf("bedrock inner = %T, want budget.Pricer", bp.Inner)
	}
	if _, ok := pricer.PriceOf(bedrock.DefaultModel); !ok {
		t.Fatalf("expected catalog price for %q", bedrock.DefaultModel)
	}
	_, err = p.Stream(context.Background(), llm.Request{
		Model:     "anthropic.claude-unpriced-99-v1:0",
		MaxTokens: 10,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "no price") {
		t.Fatalf("Stream for unpriced model under a spend cap = %v, want a fail-closed no-price refusal", err)
	}
}

func TestBedrockIsUnwrappedWithoutASpendCap(t *testing.T) {
	t.Setenv(envBudgetDaily, "")
	t.Setenv(envBudgetRun, "")
	t.Setenv(envAnthropicBudget, "")
	p, err := buildProvider(context.Background(), bedrock.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(*bedrock.Adapter); !ok {
		t.Fatalf("bedrock provider = %T, want *bedrock.Adapter when no cap is configured", p)
	}
}
