package budget

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
)

// CatalogSchemaVersion is the wire schema version for exported pricing catalogs.
const CatalogSchemaVersion = 1

// PricingCatalogVersion identifies the canonical Manvi pricing catalog revision.
const PricingCatalogVersion = "2026.12.1-manvi-v1"

// CatalogModel is the cross-repo JSON contract entry for one priced model.
// All rates are integer nano-USD per token ($1/MTok = 1000 nano-USD/token).
type CatalogModel struct {
	ModelID             string   `json:"model_id"`
	Provider            string   `json:"provider"`
	Input               int64    `json:"input"`
	Output              int64    `json:"output"`
	CacheWrite          int64    `json:"cache_write"`
	CacheRead           int64    `json:"cache_read"`
	LongPromptAbove     int      `json:"long_prompt_above"`
	LongRates           *Rates   `json:"long_rates,omitempty"`
	ReasoningInOutput   bool     `json:"reasoning_in_output"`
	SearchRequest       int64    `json:"search_request"`
	InputIncludesCached bool     `json:"input_includes_cached"`
	Aliases             []string `json:"aliases,omitempty"`
}

// PricingCatalog is the versioned, checksummed JSON pricing contract exported
// by Manvi and embedded by Waylode (GitPulse and GitPulse-labs).
type PricingCatalog struct {
	SchemaVersion  int            `json:"schema_version"`
	CatalogVersion string         `json:"catalog_version"`
	Source         string         `json:"source"`
	ChecksumSHA256 string         `json:"checksum_sha256"`
	Models         []CatalogModel `json:"models"`
}

// GoldenVectorUsage is the cross-repo JSON representation of a single Charge input.
type GoldenVectorUsage struct {
	InputTokens         int  `json:"input"`
	OutputTokens        int  `json:"output"`
	CacheReadTokens     int  `json:"cache_read"`
	CacheWriteTokens    int  `json:"cache_creation"`
	ReasoningTokens     int  `json:"reasoning_tokens"`
	WebSearchRequests   int  `json:"web_search_requests"`
	InputIncludesCached bool `json:"input_includes_cached"`
}

// GoldenVector is one deterministic cross-repo pricing parity test case.
type GoldenVector struct {
	Name                string            `json:"name"`
	ModelID             string            `json:"model_id"`
	Usage               GoldenVectorUsage `json:"usage"`
	ExpectedCostNanoUSD *int64            `json:"expected_cost_nano_usd,omitempty"`
	ExpectError         bool              `json:"expect_error,omitempty"`
}

// GoldenVectorSuite holds the shared parity vectors executed by Manvi, GitPulse, and GitPulse-labs.
type GoldenVectorSuite struct {
	SchemaVersion  int            `json:"schema_version"`
	CatalogVersion string         `json:"catalog_version"`
	Vectors        []GoldenVector `json:"vectors"`
}

// ComputeModelsChecksum returns the lowercase hex SHA-256 digest of the
// canonical JSON encoding of models.
func ComputeModelsChecksum(models []CatalogModel) (string, error) {
	raw, err := json.Marshal(models)
	if err != nil {
		return "", fmt.Errorf("budget: marshal models for checksum: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// BuildCatalog constructs a deterministic, validated PricingCatalog from a
// provider's Prices map.
func BuildCatalog(version, provider string, table map[string]Prices, inputIncludesCached bool) (PricingCatalog, error) {
	if version == "" {
		return PricingCatalog{}, fmt.Errorf("budget: catalog version must not be empty")
	}
	if provider == "" {
		return PricingCatalog{}, fmt.Errorf("budget: provider must not be empty")
	}
	names := make([]string, 0, len(table))
	for modelID := range table {
		names = append(names, modelID)
	}
	slices.Sort(names)

	models := make([]CatalogModel, 0, len(names))
	for _, modelID := range names {
		p := table[modelID]
		if err := p.Validate(); err != nil {
			return PricingCatalog{}, fmt.Errorf("budget: invalid prices for %s: %w", modelID, err)
		}
		var longRates *Rates
		if p.LongPromptAbove > 0 {
			lr := p.LongRates
			longRates = &lr
		}
		models = append(models, CatalogModel{
			ModelID:             modelID,
			Provider:            provider,
			Input:               p.Input,
			Output:              p.Output,
			CacheWrite:          p.CacheWrite,
			CacheRead:           p.CacheRead,
			LongPromptAbove:     p.LongPromptAbove,
			LongRates:           longRates,
			ReasoningInOutput:   p.ReasoningInOutput,
			SearchRequest:       p.SearchRequest,
			InputIncludesCached: inputIncludesCached,
		})
	}

	checksum, err := ComputeModelsChecksum(models)
	if err != nil {
		return PricingCatalog{}, err
	}
	return PricingCatalog{
		SchemaVersion:  CatalogSchemaVersion,
		CatalogVersion: version,
		Source:         "manvi",
		ChecksumSHA256: checksum,
		Models:         models,
	}, nil
}

// MarshalCatalog formats a PricingCatalog as canonical indented JSON with a trailing newline.
func MarshalCatalog(cat PricingCatalog) ([]byte, error) {
	b, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("budget: marshal catalog: %w", err)
	}
	return append(b, '\n'), nil
}
