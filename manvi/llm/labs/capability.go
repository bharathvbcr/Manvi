// Package labs implements Manvi's metered AWS Bedrock adapter routed through
// the Waylode Labs gateway.
//
// Cohort users never hold AWS IAM keys or STS tokens: Manvi authenticates with
// a short-lived Manvi-scoped session token delivered over MANVI_CREDENTIAL_FD,
// signs each request with harness attestation headers and a fresh nonce, and
// lets the Waylode gateway enforce the server-authoritative $20.00 hard spend
// cap and SigV4-sign upstream Bedrock calls.
package labs

import (
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Name is the adapter's stable identifier.
const Name = "labs"

// DefaultBaseURL is the default Waylode Labs gateway origin.
const DefaultBaseURL = "https://relay.waylode.dev"

// Gateway endpoint paths.
const (
	MessagesPath = "/v1/labs/bedrock/messages"
	BalancePath  = "/v1/labs/bedrock/balance"
)

// DefaultProbeModel and DefaultModel are the approved Bedrock Claude models
// used for `manvi probe labs` and default `labs` runs when MANVI_MODEL is unset.
const (
	DefaultProbeModel = "claude-haiku-4-5"
	DefaultModel      = "claude-sonnet-4-5"
)

// HardGrantCapNanoUSD is the $20.00 per-user Labs cohort grant cap in nano-USD.
const HardGrantCapNanoUSD int64 = 20_000_000_000

// Effort levels supported on reasoning-capable Bedrock Claude models, ordered
// from least reasoning to most.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
)

var catalogue = llm.Catalogue{
	"claude-sonnet-4-5": {
		Provider: Name, Model: "claude-sonnet-4-5",
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"claude-haiku-4-5": {
		Provider: Name, Model: "claude-haiku-4-5",
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: false,
	},
	"claude-sonnet-5": {
		Provider: Name, Model: "claude-sonnet-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh},
	},
	"claude-haiku-5-5": {
		Provider: Name, Model: "claude-haiku-5-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh},
	},
}

// prices are per-token rates in nano-USD ($1/MTok = 1000 nano-USD/token),
// matching the Waylode Labs gateway's Bedrock allowlist pricing table.
var prices = map[string]budget.Prices{
	"claude-sonnet-4-5": flat(3_000, 15_000, 300),
	"claude-haiku-4-5":  flat(1_000, 5_000, 100),
	"claude-sonnet-5":   flat(2_000, 10_000, 200),
	"claude-haiku-5-5": {
		Rates:             budget.Rates{Input: 100, Output: 500, CacheWrite: 125, CacheRead: 10},
		LongPromptAbove:   100_000,
		LongRates:         budget.Rates{Input: 500, Output: 2_500, CacheWrite: 625, CacheRead: 50},
		ReasoningInOutput: true,
	},
}

func flat(input, output, cacheRead int64) budget.Prices {
	return budget.Prices{
		Rates: budget.Rates{
			Input:      input,
			Output:     output,
			CacheWrite: input * 5 / 4,
			CacheRead:  cacheRead,
		},
		ReasoningInOutput: true,
	}
}

// Capability returns the descriptor for a Labs-approved Bedrock model.
func Capability(model string) (llm.Capability, bool) { return catalogue.Lookup(model) }

// Models lists every Labs-approved Bedrock model, sorted.
func Models() []string { return catalogue.Models() }

// PriceOf returns the nano-USD pricing table for a Labs-approved model.
func PriceOf(model string) (budget.Prices, bool) {
	p, ok := prices[model]
	return p, ok
}

// ValidateRequest checks that a request targets an approved Labs model and
// satisfies its capability contract before leaving the process.
func ValidateRequest(req llm.Request) error {
	if err := catalogue.Validate(Name, req); err != nil {
		return err
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 1) {
		return fmt.Errorf("%s: temperature %v outside [0, 1]", Name, *req.Temperature)
	}
	return nil
}
