package budget

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
)

//go:embed pricing_catalog.json
var embeddedPricingCatalog []byte

// CatalogSchemaVersion is the supported schema version of pricing catalogs.
const CatalogSchemaVersion = 1

// PricingCatalogVersion identifies the canonical Manvi pricing catalog revision.
const PricingCatalogVersion = "2026.12.1-manvi-v1"

// CatalogModel is one model entry in the embedded shared pricing catalog.
type CatalogModel struct {
	ModelID           string `json:"model_id"`
	Provider          string `json:"provider"`
	Rates             Rates  `json:"rates"`
	LongPromptAbove   int    `json:"long_prompt_above,omitempty"`
	LongRates         Rates  `json:"long_rates,omitempty"`
	ReasoningInOutput bool   `json:"reasoning_in_output,omitempty"`
	SearchRequest     int64  `json:"search_request,omitempty"`
}

// Prices converts a catalog entry into the budget package's Prices struct.
func (m CatalogModel) Prices() Prices {
	return Prices{
		Rates:             m.Rates,
		LongPromptAbove:   m.LongPromptAbove,
		LongRates:         m.LongRates,
		ReasoningInOutput: m.ReasoningInOutput,
		SearchRequest:     m.SearchRequest,
	}
}

// Catalog is the versioned shared pricing catalog loaded by both Manvi and GitPulse.
type Catalog struct {
	SchemaVersion int            `json:"schema_version"`
	Models        []CatalogModel `json:"models"`
}

// ParseCatalog decodes and validates a versioned JSON pricing catalog.
func ParseCatalog(raw []byte) (*Catalog, error) {
	var cat Catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		return nil, fmt.Errorf("budget: parse pricing catalog: %w", err)
	}
	if cat.SchemaVersion != CatalogSchemaVersion {
		return nil, fmt.Errorf("budget: pricing catalog schema_version=%d, want %d", cat.SchemaVersion, CatalogSchemaVersion)
	}
	seen := make(map[string]bool, len(cat.Models))
	for _, m := range cat.Models {
		if m.ModelID == "" || m.Provider == "" {
			return nil, fmt.Errorf("budget: pricing catalog entry missing model_id or provider: %+v", m)
		}
		if seen[m.ModelID] {
			return nil, fmt.Errorf("budget: duplicate model_id %q in pricing catalog", m.ModelID)
		}
		seen[m.ModelID] = true
		if err := m.Prices().Validate(); err != nil {
			return nil, fmt.Errorf("budget: pricing catalog model %q: %w", m.ModelID, err)
		}
	}
	return &cat, nil
}

// PricesForProvider returns a map of model_id -> Prices for all entries matching
// provider. When allow is non-nil, only model IDs present in allow are included.
func (c *Catalog) PricesForProvider(provider string, allow map[string]bool) map[string]Prices {
	out := make(map[string]Prices)
	for _, m := range c.Models {
		if m.Provider != provider {
			continue
		}
		if allow != nil && !allow[m.ModelID] {
			continue
		}
		out[m.ModelID] = m.Prices()
	}
	return out
}

var (
	defaultCatalogOnce sync.Once
	defaultCatalog     *Catalog
	defaultCatalogErr  error
)

// DefaultCatalog returns the compile-time embedded shared pricing catalog.
func DefaultCatalog() (*Catalog, error) {
	defaultCatalogOnce.Do(func() {
		defaultCatalog, defaultCatalogErr = ParseCatalog(embeddedPricingCatalog)
	})
	return defaultCatalog, defaultCatalogErr
}

// ExportedRates is one price tier in the v1 exported pricing contract.
type ExportedRates struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
}

// ExportedCatalogModel is the cross-repo JSON contract entry for one priced model.
// All rates are integer nano-USD per token ($1/MTok = 1000 nano-USD/token).
type ExportedCatalogModel struct {
	ModelID             string         `json:"model_id"`
	Provider            string         `json:"provider"`
	Input               int64          `json:"input"`
	Output              int64          `json:"output"`
	CacheWrite          int64          `json:"cache_write"`
	CacheRead           int64          `json:"cache_read"`
	LongPromptAbove     int            `json:"long_prompt_above"`
	LongRates           *ExportedRates `json:"long_rates,omitempty"`
	ReasoningInOutput   bool           `json:"reasoning_in_output"`
	SearchRequest       int64          `json:"search_request"`
	InputIncludesCached bool           `json:"input_includes_cached"`
	Aliases             []string       `json:"aliases,omitempty"`
}

// PricingCatalog is the versioned, checksummed JSON pricing contract exported
// by Manvi and embedded by Waylode (GitPulse and GitPulse-labs).
type PricingCatalog struct {
	SchemaVersion  int                    `json:"schema_version"`
	CatalogVersion string                 `json:"catalog_version"`
	Source         string                 `json:"source"`
	ChecksumSHA256 string                 `json:"checksum_sha256"`
	Models         []ExportedCatalogModel `json:"models"`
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
func ComputeModelsChecksum(models []ExportedCatalogModel) (string, error) {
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

	models := make([]ExportedCatalogModel, 0, len(names))
	for _, modelID := range names {
		p := table[modelID]
		if err := p.Validate(); err != nil {
			return PricingCatalog{}, fmt.Errorf("budget: invalid prices for %s: %w", modelID, err)
		}
		var longRates *ExportedRates
		if p.LongPromptAbove > 0 {
			longRates = &ExportedRates{
				Input:      p.LongRates.Input,
				Output:     p.LongRates.Output,
				CacheWrite: p.LongRates.CacheWrite,
				CacheRead:  p.LongRates.CacheRead,
			}
		}
		models = append(models, ExportedCatalogModel{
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
