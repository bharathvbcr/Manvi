package budget_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
)

const geminiFlashModel = "gemini-3.8-flash"

// geminiTurnSSE returns 1000 total input tokens (600 cached, 400 uncached),
// 50 output tokens, and 10 thought tokens.
const geminiTurnSSE = `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"done"}]}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":1000,"total_cached_tokens":600,"total_output_tokens":50,"total_thought_tokens":10}}}

event: done
data: [DONE]

`

func geminiRequest() llm.Request {
	return llm.Request{
		Model:     geminiFlashModel,
		MaxTokens: 100,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	}
}

func newGeminiSSEStub(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, geminiTurnSSE)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPricePolicyOnLedgerOverridesGeminiAdapterRates(t *testing.T) {
	conservative := budget.Prices{Rates: budget.Rates{
		Input:      1500,
		Output:     7500,
		CacheWrite: 1500,
		CacheRead:  1500,
	}}
	l, err := budget.OpenWithLimits(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), budget.Limits{
		LifetimeNanoUSD: 1_000_000_000,
		PricePolicy:     budget.FixedPricePolicy(conservative),
	})
	if err != nil {
		t.Fatal(err)
	}

	server := newGeminiSSEStub(t)
	rawGemini := gemini.New(server.URL, adaptertest.Secret("fixture-key"))
	if catalogPrices, ok := rawGemini.PriceOf(geminiFlashModel); !ok || catalogPrices.Input != 300 || catalogPrices.Output != 2500 || catalogPrices.CacheRead != 75 {
		t.Fatalf("unexpected gemini catalog baseline prices: %+v ok=%v", catalogPrices, ok)
	}

	p := &budget.Provider{Inner: rawGemini, Ledger: l}
	if got, ok := p.PriceOf(geminiFlashModel); !ok || got != conservative {
		t.Fatalf("Provider.PriceOf = %+v (%v), want conservative %+v", got, ok, conservative)
	}

	// Verify Estimate uses conservative override rates rather than gemini catalog rates.
	defaultLedger := ledger(t, 1_000_000_000)
	defaultProvider := &budget.Provider{Inner: rawGemini, Ledger: defaultLedger}
	overrideEst, err := p.Estimate(geminiRequest())
	if err != nil {
		t.Fatal(err)
	}
	catalogEst, err := defaultProvider.Estimate(geminiRequest())
	if err != nil {
		t.Fatal(err)
	}
	if overrideEst <= catalogEst*3 {
		t.Fatalf("override estimate %d did not exceed catalog estimate %d by conservative factor", overrideEst, catalogEst)
	}

	// Verify Stream reserves at conservative rates (a cap large enough for catalog
	// rates but smaller than conservative reservation must refuse before HTTP).
	tightLedger, err := budget.OpenWithLimits(context.Background(), filepath.Join(t.TempDir(), "tight.json"), budget.Limits{
		LifetimeNanoUSD: catalogEst + 100_000,
		PricePolicy:     budget.FixedPricePolicy(conservative),
	})
	if err != nil {
		t.Fatal(err)
	}
	tightProvider := &budget.Provider{Inner: rawGemini, Ledger: tightLedger}
	if _, err := tightProvider.Stream(context.Background(), geminiRequest()); !errors.Is(err, budget.ErrExhausted) {
		t.Fatalf("tight conservative cap error = %v, want ErrExhausted", err)
	}

	// Verify Stream settles at conservative override rates:
	// 400 uncached * 1500 + 600 cached * 1500 + (50 + 10) output/thought * 7500 = 1_950_000 nano-USD.
	// (Catalog rates would settle at 400*300 + 600*75 + 60*2500 = 315_000 nano-USD.)
	stream, err := p.Stream(context.Background(), geminiRequest())
	if err != nil {
		t.Fatal(err)
	}
	resp := drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	wantConservativeCharge := int64(400*1500 + 600*1500 + (50+10)*7500)
	if resp.Usage.SettledCostNanoUSD != wantConservativeCharge {
		t.Fatalf("SettledCostNanoUSD = %d, want %d", resp.Usage.SettledCostNanoUSD, wantConservativeCharge)
	}
	snap := snapshot(t, l)
	if snap.Settled != 1 || snap.SpentNanoUSD != wantConservativeCharge || len(snap.InFlight) != 0 {
		t.Fatalf("snapshot = %+v, want settled=1 spent=%d", snap, wantConservativeCharge)
	}

	// Verify backward compatibility when no PricePolicy is configured.
	defaultStream, err := defaultProvider.Stream(context.Background(), geminiRequest())
	if err != nil {
		t.Fatal(err)
	}
	defaultResp := drain(t, defaultStream)
	if err := defaultStream.Close(); err != nil {
		t.Fatal(err)
	}
	wantCatalogCharge := int64(400*300 + 600*75 + (50+10)*2500)
	if defaultResp.Usage.SettledCostNanoUSD != wantCatalogCharge {
		t.Fatalf("default SettledCostNanoUSD = %d, want %d", defaultResp.Usage.SettledCostNanoUSD, wantCatalogCharge)
	}
}

func TestProviderPricePolicyTakesPrecedenceAndFailsClosed(t *testing.T) {
	ledgerPolicy := budget.FixedPricePolicy(budget.Prices{Rates: budget.Rates{
		Input: 1000, Output: 5000, CacheWrite: 1000, CacheRead: 1000,
	}})
	providerPrices := budget.Prices{Rates: budget.Rates{
		Input: 2000, Output: 9000, CacheWrite: 2000, CacheRead: 2000,
	}}
	l, err := budget.OpenWithLimits(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), budget.Limits{
		LifetimeNanoUSD: 1_000_000_000,
		PricePolicy:     ledgerPolicy,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := newGeminiSSEStub(t)
	rawGemini := gemini.New(server.URL, adaptertest.Secret("fixture-key"))

	p := &budget.Provider{
		Inner:       rawGemini,
		Ledger:      l,
		PricePolicy: budget.FixedPricePolicy(providerPrices),
	}
	if got, ok := p.PriceOf(geminiFlashModel); !ok || got != providerPrices {
		t.Fatalf("Provider.PriceOf = %+v (%v), want %+v", got, ok, providerPrices)
	}

	// A PricePolicy that declines to price a model must fail closed rather than
	// silently falling back to Inner.PriceOf.
	denyAll := budget.PricePolicyFunc(func(string) (budget.Prices, bool) {
		return budget.Prices{}, false
	})
	closed := &budget.Provider{Inner: rawGemini, Ledger: l, PricePolicy: denyAll}
	if _, ok := closed.PriceOf(geminiFlashModel); ok {
		t.Fatal("deny-all PricePolicy unexpectedly fell back to Inner.PriceOf")
	}
	if _, err := closed.Stream(context.Background(), geminiRequest()); err == nil {
		t.Fatal("deny-all PricePolicy allowed unpriced stream")
	}
	// Someone else authorizing the spend does not widen what the policy allows.
	closed.Authorizer = l
	if _, err := closed.Stream(context.Background(), geminiRequest()); err == nil {
		t.Fatal("deny-all PricePolicy allowed a stream under an Authorizer")
	}

	// The same holds when another authorizer settles the attempts.
	hosted := &budget.Provider{Inner: rawGemini, Authorizer: l, PricePolicy: denyAll}
	if _, err := hosted.Stream(context.Background(), geminiRequest()); err == nil {
		t.Fatal("deny-all PricePolicy allowed an unpriced stream through an Authorizer")
	}
}
