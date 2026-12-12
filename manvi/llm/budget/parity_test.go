package budget

import (
	_ "embed"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

//go:embed pricing_parity_cases.json
var embeddedParityCases []byte

type parityFixture struct {
	SchemaVersion int          `json:"schema_version"`
	Cases         []parityCase `json:"cases"`
}

type parityCase struct {
	Name              string `json:"name"`
	Model             string `json:"model"`
	UncachedInput     int    `json:"uncached_input"`
	Output            int    `json:"output"`
	CacheRead         int    `json:"cache_read"`
	CacheWrite5m      int    `json:"cache_write_5m"`
	CacheWrite1h      int    `json:"cache_write_1h"`
	Reasoning         int    `json:"reasoning"`
	WebSearchRequests int    `json:"web_search_requests"`
	ExpectedNanoUSD   int64  `json:"expected_nano_usd"`
}

func TestPricingParityCases(t *testing.T) {
	cat, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog: %v", err)
	}
	byModel := make(map[string]Prices, len(cat.Models))
	for _, m := range cat.Models {
		byModel[m.ModelID] = m.Prices()
	}

	var fx parityFixture
	if err := json.Unmarshal(embeddedParityCases, &fx); err != nil {
		t.Fatalf("unmarshal parity fixture: %v", err)
	}
	if fx.SchemaVersion != 1 || len(fx.Cases) == 0 {
		t.Fatalf("invalid parity fixture: version=%d cases=%d", fx.SchemaVersion, len(fx.Cases))
	}

	for _, tc := range fx.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			p, ok := byModel[tc.Model]
			if !ok {
				t.Fatalf("model %q missing from shared pricing catalog", tc.Model)
			}
			totalCacheWrite := tc.CacheWrite5m + tc.CacheWrite1h
			totalInput := tc.UncachedInput + tc.CacheRead + totalCacheWrite
			got, err := p.Charge(llm.Usage{
				InputTokens:        totalInput,
				OutputTokens:       tc.Output,
				CacheReadTokens:    tc.CacheRead,
				CacheWriteTokens:   totalCacheWrite,
				CacheWrite1hTokens: tc.CacheWrite1h,
				ReasoningTokens:    tc.Reasoning,
				WebSearchRequests:  tc.WebSearchRequests,
			})
			if err != nil {
				t.Fatalf("Charge(%s): %v", tc.Name, err)
			}
			if got != tc.ExpectedNanoUSD {
				t.Fatalf("Charge(%s) = %d nano-USD, want %d nano-USD", tc.Name, got, tc.ExpectedNanoUSD)
			}
		})
	}
}
