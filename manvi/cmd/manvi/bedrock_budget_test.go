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

// The Bedrock adapter does not route its HTTP attempts through the transport
// admission gate, so under a spend cap it must be refused rather than run
// outside the ledger.
func TestBedrockIsMeteredAndRefusedUnderASpendCap(t *testing.T) {
	t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "ledger.json"))
	t.Setenv(envBudgetDaily, "25")
	t.Setenv(envBudgetRun, "5")
	t.Setenv(envAnthropicBudget, "")

	p, err := buildProvider(context.Background(), bedrock.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(*budget.Provider); !ok {
		t.Fatalf("bedrock provider = %T, want *budget.Provider so a spend cap applies", p)
	}
	_, err = p.Stream(context.Background(), llm.Request{
		Model:     bedrock.DefaultModel,
		MaxTokens: 10,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "admission gate") {
		t.Fatalf("Stream under a spend cap = %v, want a refusal naming the admission gate", err)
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
