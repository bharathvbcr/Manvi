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

// The Bedrock adapter routes its HTTP attempts through transport.Client and the
// transport admission gate, so under a spend cap it is wrapped in *budget.Provider
// and enforced against the configured USD budget before hitting AWS.
func TestBedrockIsMeteredAndRefusedUnderASpendCap(t *testing.T) {
	t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "ledger.json"))
	t.Setenv(envBudgetDaily, "0.000001")
	t.Setenv(envBudgetRun, "0.000001")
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
		MaxTokens: 1000,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "budget") {
		t.Fatalf("Stream under a tiny spend cap = %v, want a budget refusal", err)
	}
	if strings.Contains(err.Error(), "admission gate") {
		t.Fatalf("Stream refused for missing admission gate after transport.Client migration: %v", err)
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
