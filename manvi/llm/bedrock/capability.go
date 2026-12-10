// Package bedrock implements the AWS Bedrock ConverseStream adapter for Manvi
// using native AWS Signature Version 4 signing over Manvi's shared transport.
package bedrock

import (
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Name is the adapter's stable identifier. It lands in
// AssistantProvenance.Provider and must remain constant.
const Name = "bedrock"

// DefaultRegion is used when a BYOK AWS environment or profile does not specify
// a region. Brokered STS bundles always supply their own region.
const DefaultRegion = "us-east-1"

// DefaultProbeModel is the lightweight Bedrock model targeted by `manvi probe bedrock`
// when no explicit --model flag is given.
const DefaultProbeModel = "us.anthropic.claude-haiku-4-5-20251001-v1:0"

// Effort levels supported on reasoning-capable Bedrock models.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
)

// catalogue is the verified set of Bedrock models this adapter serves.
// Context windows and output caps reflect AWS Bedrock ConverseStream limits.
var catalogue = llm.Catalogue{
	"us.anthropic.claude-sonnet-4-5-20250929-v1:0": {
		Provider: Name, Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"us.anthropic.claude-haiku-4-5-20251001-v1:0": {
		Provider: Name, Model: "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"us.anthropic.claude-opus-4-1-20250805-v1:0": {
		Provider: Name, Model: "us.anthropic.claude-opus-4-1-20250805-v1:0",
		ContextWindow: 200_000, MaxOutputTokens: 32_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"anthropic.claude-sonnet-4-5-20250929-v1:0": {
		Provider: Name, Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"anthropic.claude-haiku-4-5-20251001-v1:0": {
		Provider: Name, Model: "anthropic.claude-haiku-4-5-20251001-v1:0",
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"anthropic.claude-3-5-sonnet-20241022-v2:0": {
		Provider: Name, Model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
		ContextWindow: 200_000, MaxOutputTokens: 8_192,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: false,
	},
	"anthropic.claude-3-5-haiku-20241022-v1:0": {
		Provider: Name, Model: "anthropic.claude-3-5-haiku-20241022-v1:0",
		ContextWindow: 200_000, MaxOutputTokens: 8_192,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: false,
		SupportsReasoning: false,
	},
	"amazon.nova-pro-v1:0": {
		Provider: Name, Model: "amazon.nova-pro-v1:0",
		ContextWindow: 300_000, MaxOutputTokens: 5_120,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: false,
	},
	"amazon.nova-lite-v1:0": {
		Provider: Name, Model: "amazon.nova-lite-v1:0",
		ContextWindow: 300_000, MaxOutputTokens: 5_120,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: false,
	},
}

// prices are AWS Bedrock on-demand rates in nano-USD per token ($1/MTok = 1000).
// Bedrock reports reasoning tokens inside outputTokens on ConverseStream.
var prices = map[string]budget.Prices{
	"us.anthropic.claude-sonnet-4-5-20250929-v1:0": flat(3_000, 15_000, 3_750, 300),
	"us.anthropic.claude-haiku-4-5-20251001-v1:0":  flat(1_000, 5_000, 1_250, 100),
	"us.anthropic.claude-opus-4-1-20250805-v1:0":   flat(15_000, 75_000, 18_750, 1_500),
	"anthropic.claude-sonnet-4-5-20250929-v1:0":    flat(3_000, 15_000, 3_750, 300),
	"anthropic.claude-haiku-4-5-20251001-v1:0":     flat(1_000, 5_000, 1_250, 100),
	"anthropic.claude-3-5-sonnet-20241022-v2:0":    flat(3_000, 15_000, 3_750, 300),
	"anthropic.claude-3-5-haiku-20241022-v1:0":     flat(800, 4_000, 1_000, 80),
	"amazon.nova-pro-v1:0":                         flat(800, 3_200, 800, 200),
	"amazon.nova-lite-v1:0":                        flat(60, 240, 60, 15),
}

func flat(input, output, cacheWrite, cacheRead int64) budget.Prices {
	return budget.Prices{
		Rates: budget.Rates{
			Input:      input,
			Output:     output,
			CacheWrite: cacheWrite,
			CacheRead:  cacheRead,
		},
		ReasoningInOutput: true,
	}
}

// Capability returns the descriptor for a Bedrock model, or false if unknown.
func Capability(model string) (llm.Capability, bool) {
	return catalogue.Lookup(model)
}

// Models returns the sorted list of Bedrock models this adapter serves.
func Models() []string {
	return catalogue.Models()
}

// PriceOf returns the nano-USD pricing table entry for a Bedrock model.
func PriceOf(model string) (budget.Prices, bool) {
	p, ok := prices[model]
	return p, ok
}
