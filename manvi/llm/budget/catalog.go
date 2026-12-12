package budget

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

//go:embed pricing_catalog.json
var embeddedPricingCatalog []byte

// CatalogSchemaVersion is the supported schema version of pricing_catalog.json.
const CatalogSchemaVersion = 1

// CatalogModel is one model entry in the shared pricing catalog.
type CatalogModel struct {
	ModelID           string                    `json:"model_id"`
	Provider          string                    `json:"provider"`
	Rates             Rates                     `json:"rates"`
	LongPromptAbove   int                       `json:"long_prompt_above,omitempty"`
	LongRates         Rates                     `json:"long_rates,omitempty"`
	TierRates         map[llm.ServiceTier]Rates `json:"tier_rates,omitempty"`
	ReasoningInOutput bool                      `json:"reasoning_in_output,omitempty"`
	SearchRequest     int64                     `json:"search_request,omitempty"`
}

// Prices converts a catalog entry into the budget package's Prices struct.
func (m CatalogModel) Prices() Prices {
	var tierRates map[llm.ServiceTier]Rates
	if len(m.TierRates) > 0 {
		tierRates = maps.Clone(m.TierRates)
	}
	return Prices{
		Rates:             m.Rates,
		LongPromptAbove:   m.LongPromptAbove,
		LongRates:         m.LongRates,
		TierRates:         tierRates,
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
