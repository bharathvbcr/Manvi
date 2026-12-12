package main

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

func TestBuildProviderWrapsAllHostedProvidersWhenHostBudgetActive(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-fixture")
	t.Setenv("GEMINI_API_KEY", "gem-fixture")
	t.Setenv("XAI_API_KEY", "xai-fixture")
	t.Setenv(envAnthropicBudget, "")

	hostAuth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		return nil
	}, time.Second)
	restore := setHostBudgetAuthorizer(func() budget.Authorizer { return hostAuth })
	defer restore()

	for _, name := range []string{anthropic.Name, gemini.Name, xai.Name} {
		p, err := buildProvider(context.Background(), name, registry(t), credentials.NewResolver(), io.Discard, "")
		if err != nil {
			t.Fatalf("buildProvider(%s) error = %v", name, err)
		}
		bp, ok := p.(*budget.Provider)
		if !ok {
			t.Fatalf("buildProvider(%s) = %T, want *budget.Provider", name, p)
		}
		if bp.Authorizer != hostAuth {
			t.Fatalf("buildProvider(%s) Authorizer mismatch", name)
		}
	}
}

func TestStepPriceReadsHostSettledCostAndFallsBackForGeminiAndXAI(t *testing.T) {
	hostAuth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		if op == budget.OpBudgetSettle {
			return json.Unmarshal([]byte(`{"cost_nano_usd":42424242}`), result)
		}
		return nil
	}, time.Second)

	usage := llm.Usage{InputTokens: 1000, OutputTokens: 200}
	if _, err := hostAuth.Settle(context.Background(), budget.SettleRequest{
		AttemptID: 1, Provider: xai.Name, Model: "grok-4.6", Usage: usage, ChargeNanoUSD: -1,
	}); err != nil {
		t.Fatal(err)
	}

	metered := &budget.Provider{
		Inner:      xai.New("", func() (credentials.Secret, error) { return credentials.Secret{}, nil }),
		Authorizer: hostAuth,
	}
	priceFn := stepPrice(metered, "grok-4.6")
	if priceFn == nil {
		t.Fatal("stepPrice(metered xai) = nil")
	}
	got, err := priceFn(usage)
	if err != nil || got != 42424242 {
		t.Fatalf("stepPrice(metered xai) = (%d, %v), want (42424242, nil)", got, err)
	}

	// Fallback pricing for bare Gemini and xAI providers outside host mode.
	for _, tc := range []struct {
		p     llm.Provider
		model string
	}{
		{gemini.New("", func() (credentials.Secret, error) { return credentials.Secret{}, nil }), "gemini-3.5-flash"},
		{xai.New("", func() (credentials.Secret, error) { return credentials.Secret{}, nil }), "grok-4.6"},
	} {
		fn := stepPrice(tc.p, tc.model)
		if fn == nil {
			t.Fatalf("stepPrice(%s, %s) = nil, want fallback pricer", tc.p.Name(), tc.model)
		}
		cost, err := fn(usage)
		if err != nil || cost <= 0 {
			t.Fatalf("stepPrice(%s, %s) = (%d, %v), want positive fallback cost", tc.p.Name(), tc.model, cost, err)
		}
	}
}
