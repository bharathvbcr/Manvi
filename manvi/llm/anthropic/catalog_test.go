package anthropic

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func repoRootFromTest(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// file is <repo>/manvi/llm/anthropic/catalog_test.go -> 4 levels up is <repo>
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func TestExportedPricingCatalogUpToDate(t *testing.T) {
	cat, err := budget.BuildCatalog(budget.PricingCatalogVersion, Name, AllPrices(), true)
	if err != nil {
		t.Fatalf("BuildCatalog: %v", err)
	}
	wantBytes, err := budget.MarshalCatalog(cat)
	if err != nil {
		t.Fatalf("MarshalCatalog: %v", err)
	}

	catalogPath := filepath.Join(repoRootFromTest(t), "contracts", "pricing-catalog.v1.json")
	gotBytes, err := os.ReadFile(catalogPath)
	if err != nil {
		t.Fatalf("read %s: %v", catalogPath, err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("%s drifted from anthropic.AllPrices(); regenerate with `cd manvi && go run ./cmd/export-pricing`", catalogPath)
	}

	var parsed budget.PricingCatalog
	if err := json.Unmarshal(gotBytes, &parsed); err != nil {
		t.Fatalf("unmarshal %s: %v", catalogPath, err)
	}
	if parsed.SchemaVersion != budget.CatalogSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", parsed.SchemaVersion, budget.CatalogSchemaVersion)
	}
	sum, err := budget.ComputeModelsChecksum(parsed.Models)
	if err != nil {
		t.Fatalf("ComputeModelsChecksum: %v", err)
	}
	if parsed.ChecksumSHA256 != sum {
		t.Fatalf("checksum_sha256 = %s, want %s", parsed.ChecksumSHA256, sum)
	}
}

func TestPricingGoldenVectors(t *testing.T) {
	vectorsPath := filepath.Join(repoRootFromTest(t), "contracts", "pricing-golden-vectors.v1.json")
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read %s: %v", vectorsPath, err)
	}
	var suite budget.GoldenVectorSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("unmarshal %s: %v", vectorsPath, err)
	}
	if suite.SchemaVersion != budget.CatalogSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", suite.SchemaVersion, budget.CatalogSchemaVersion)
	}
	if suite.CatalogVersion != budget.PricingCatalogVersion {
		t.Fatalf("catalog_version = %q, want %q", suite.CatalogVersion, budget.PricingCatalogVersion)
	}
	if len(suite.Vectors) == 0 {
		t.Fatal("golden vector suite is empty")
	}

	for _, vec := range suite.Vectors {
		t.Run(vec.Name, func(t *testing.T) {
			p, ok := PriceOf(vec.ModelID)
			if !ok {
				t.Fatalf("model %q missing from anthropic.PriceOf", vec.ModelID)
			}
			inputTokens := vec.Usage.InputTokens
			if !vec.Usage.InputIncludesCached {
				// Manvi's llm.Usage.InputTokens always represents total prompt tokens (uncached + cached).
				inputTokens += vec.Usage.CacheReadTokens + vec.Usage.CacheWriteTokens
			}
			u := llm.Usage{
				InputTokens:       inputTokens,
				OutputTokens:      vec.Usage.OutputTokens,
				CacheReadTokens:   vec.Usage.CacheReadTokens,
				CacheWriteTokens:  vec.Usage.CacheWriteTokens,
				ReasoningTokens:   vec.Usage.ReasoningTokens,
				WebSearchRequests: vec.Usage.WebSearchRequests,
			}
			got, err := p.Charge(u)
			if vec.ExpectError {
				if err == nil {
					t.Fatalf("expected error for %s, got charge=%d", vec.Name, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Charge(%+v) failed: %v", u, err)
			}
			if vec.ExpectedCostNanoUSD == nil {
				t.Fatalf("vector %s missing expected_cost_nano_usd", vec.Name)
			}
			if got != *vec.ExpectedCostNanoUSD {
				t.Fatalf("charge = %d nano-USD, want %d", got, *vec.ExpectedCostNanoUSD)
			}
		})
	}
}
