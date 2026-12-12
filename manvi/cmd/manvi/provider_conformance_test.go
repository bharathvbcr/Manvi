package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

// nonHostedProviders lists providers that are explicitly excluded from hosted
// USD metering and pricing_catalog.json conformance. Every other provider in
// providerNames() is treated as hosted and MUST satisfy checkHostedConformance.
var nonHostedProviders = map[string]bool{
	local.Name: true,
	labs.Name:  true,
}

func checkHostedConformance(ctx context.Context, name string, p llm.Provider) error {
	gated, ok := p.(transport.AttemptGatedProvider)
	if !ok || !gated.AttemptGateSupported() {
		return fmt.Errorf("hosted provider %q does not implement transport.AttemptGatedProvider with AttemptGateSupported()==true", name)
	}
	pricer, ok := p.(budget.Pricer)
	if !ok {
		return fmt.Errorf("hosted provider %q does not implement budget.Pricer", name)
	}
	models := modelsFor(ctx, name, p)
	if len(models) == 0 {
		return fmt.Errorf("hosted provider %q returned no catalogued models", name)
	}
	cat, err := budget.DefaultCatalog()
	if err != nil {
		return fmt.Errorf("load default pricing catalog: %w", err)
	}
	catalogPrices := cat.PricesForProvider(name, nil)
	for _, model := range models {
		prices, found := pricer.PriceOf(model)
		if !found {
			return fmt.Errorf("hosted provider %q model %q missing from Pricer.PriceOf", name, model)
		}
		if err := prices.Validate(); err != nil {
			return fmt.Errorf("hosted provider %q model %q invalid prices: %w", name, model, err)
		}
		if _, inCat := catalogPrices[model]; !inCat {
			return fmt.Errorf("hosted provider %q model %q missing from pricing_catalog.json", name, model)
		}
	}
	return nil
}

// TestHostedProvidersConformToMeteringAndPricingCatalog enforces at build time
// that every hosted provider constructed by buildProvider implements
// transport.AttemptGatedProvider and budget.Pricer backed by pricing_catalog.json.
func TestHostedProvidersConformToMeteringAndPricingCatalog(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-conformance")
	t.Setenv("GEMINI_API_KEY", "gemini-test-conformance")
	t.Setenv("XAI_API_KEY", "xai-test-conformance")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIACONFORMANCE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-conformance")
	t.Setenv("AWS_REGION", "us-east-1")
	// Clear any ambient budget caps so buildProvider returns the raw hosted adapters.
	t.Setenv(envBudgetDaily, "")
	t.Setenv(envBudgetRun, "")
	t.Setenv(envAnthropicBudget, "")

	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatalf("NewHarnessRegistry: %v", err)
	}
	resolver := credentials.NewResolver()
	ctx := context.Background()

	expectedHosted := map[string]bool{
		anthropic.Name: false,
		bedrock.Name:   false,
		gemini.Name:    false,
		xai.Name:       false,
	}

	for _, name := range providerNames() {
		if nonHostedProviders[name] {
			continue
		}
		p, err := buildProvider(ctx, name, reg, resolver, io.Discard, "")
		if err != nil {
			t.Fatalf("buildProvider(%q): %v", name, err)
		}
		if err := checkHostedConformance(ctx, name, p); err != nil {
			t.Errorf("%v", err)
		}
		expectedHosted[name] = true
	}

	for name, checked := range expectedHosted {
		if !checked {
			t.Errorf("expected hosted provider %q was not checked", name)
		}
	}
}

type uncompliantProvider struct{ name string }

func (u uncompliantProvider) Name() string                             { return u.name }
func (u uncompliantProvider) Capability(string) (llm.Capability, bool) { return llm.Capability{}, false }
func (u uncompliantProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}

type gatedWithoutPricer struct{ uncompliantProvider }

func (gatedWithoutPricer) AttemptGateSupported() bool { return true }

func TestHostedConformanceRejectsUncompliantProviders(t *testing.T) {
	ctx := context.Background()
	if err := checkHostedConformance(ctx, "mock", uncompliantProvider{name: "mock"}); err == nil {
		t.Fatal("expected conformance failure when AttemptGatedProvider is missing")
	}
	if err := checkHostedConformance(ctx, "mock", gatedWithoutPricer{uncompliantProvider{name: "mock"}}); err == nil {
		t.Fatal("expected conformance failure when budget.Pricer is missing")
	}
}

func TestLocalProviderRemainsUngatedUnderUSDBudgetCaps(t *testing.T) {
	t.Setenv(envBudgetDaily, "1.00")
	t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "budget.json"))
	t.Setenv("MANVI_LLM_LOCAL_BASE_URL", "http://127.0.0.1:11434/v1")

	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatalf("NewHarnessRegistry: %v", err)
	}
	resolver := credentials.NewResolver()
	p, err := buildProvider(context.Background(), local.Name, reg, resolver, io.Discard, "")
	if err != nil {
		t.Fatalf("buildProvider(local): %v", err)
	}
	if _, wrapped := p.(*budget.Provider); wrapped {
		t.Fatal("local provider must NOT be wrapped in budget.Provider under USD caps")
	}
}
