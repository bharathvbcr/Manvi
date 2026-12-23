// Package labs implements the metered Bedrock proxy provider adapter for
// Waylode sandboxed Labs VMs.
//
// Unlike direct vendor adapters, labs-vm never holds AWS credentials and never
// talks over TCP/HTTP to a remote endpoint. Every inference turn travels over a
// permission-restricted Unix domain socket to the VM's isolated
// waylode-bedrock-proxy daemon, which enforces the user's central $20.00 hard
// cap and signs Bedrock requests under a dedicated non-agent OS user.
package labs

import (
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func init() {
	if err := flags.DeclareRuntimeEnv(SocketEnvVar, TokenEnvVar); err != nil {
		panic(err)
	}
}

// Name is the adapter's stable provider identifier.
const Name = "labs-vm"

// DefaultSocketPath is the permission-restricted Unix domain socket created by
// waylode-bedrock-proxy inside sandboxed Labs VMs.
const DefaultSocketPath = "/run/waylode-bedrock-proxy/proxy.sock"

// SocketEnvVar optionally overrides the Unix domain socket path (must still be
// an absolute path to a local Unix socket; network URLs are refused).
const SocketEnvVar = "MANVI_LABS_PROXY_SOCKET"

// TokenEnvVar is the required relay-signed Manvi capability session token
// forwarded to the local VM forwarder and verified by the central Waylode
// Bedrock Gateway. Metered runs fail closed when absent.
const TokenEnvVar = "MANVI_LABS_SESSION_TOKEN"

// SessionTokenHeader is the HTTP header carrying the required capability token
// over the Unix domain socket.
const SessionTokenHeader = "X-Waylode-Labs-Token"

// DefaultModel is used when MANVI_MODEL is not explicitly set on a labs-vm run.
const DefaultModel = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"

// ProbeModel is the lightweight model used by `manvi probe labs-vm`.
const ProbeModel = "us.anthropic.claude-haiku-4-5-20251001-v1:0"

const (
	effortLow    = "low"
	effortMedium = "medium"
	effortHigh   = "high"
	effortMax    = "max"
)

// catalogue enumerates the Bedrock Claude models served by the sandboxed Labs
// VM metered proxy. Unknown models are rejected before any request leaves the
// process. Built on first use: most runs never reach
// Labs, and startup has an allocation budget.
var catalogue = sync.OnceValue(func() llm.Catalogue {
	return llm.Catalogue{
		"us.anthropic.claude-sonnet-4-5-20250929-v1:0": {
			Provider: Name, Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			ContextWindow: 200_000, MaxOutputTokens: 64_000,
			SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
			SupportsReasoning: true, RejectsSampling: true,
			EffortLevels: []string{effortLow, effortMedium, effortHigh, effortMax},
		},
		"anthropic.claude-sonnet-4-5-20250929-v1:0": {
			Provider: Name, Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
			ContextWindow: 200_000, MaxOutputTokens: 64_000,
			SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
			SupportsReasoning: true, RejectsSampling: true,
			EffortLevels: []string{effortLow, effortMedium, effortHigh, effortMax},
		},
		"us.anthropic.claude-haiku-4-5-20251001-v1:0": {
			Provider: Name, Model: "us.anthropic.claude-haiku-4-5-20251001-v1:0",
			ContextWindow: 200_000, MaxOutputTokens: 64_000,
			SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
			SupportsReasoning: false, RejectsSampling: true,
		},
		"anthropic.claude-haiku-4-5-20251001-v1:0": {
			Provider: Name, Model: "anthropic.claude-haiku-4-5-20251001-v1:0",
			ContextWindow: 200_000, MaxOutputTokens: 64_000,
			SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
			SupportsReasoning: false, RejectsSampling: true,
		},
		"us.anthropic.claude-opus-4-5-20251101-v1:0": {
			Provider: Name, Model: "us.anthropic.claude-opus-4-5-20251101-v1:0",
			ContextWindow: 200_000, MaxOutputTokens: 64_000,
			SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
			SupportsReasoning: true, RejectsSampling: true,
			EffortLevels: []string{effortLow, effortMedium, effortHigh, effortMax},
		},
		"anthropic.claude-opus-4-5-20251101-v1:0": {
			Provider: Name, Model: "anthropic.claude-opus-4-5-20251101-v1:0",
			ContextWindow: 200_000, MaxOutputTokens: 64_000,
			SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
			SupportsReasoning: true, RejectsSampling: true,
			EffortLevels: []string{effortLow, effortMedium, effortHigh, effortMax},
		},
	}
})

// prices holds Bedrock on-demand rates in nano-USD per token ($1/MTok = 1000).
// Authoritative enforcement lives in the VM proxy + Waylode central credit
// ledger; these mirror the proxy's pricing for local reporting and estimates.
var prices = sync.OnceValue(func() map[string]budget.Prices {
	return map[string]budget.Prices{
		"us.anthropic.claude-sonnet-4-5-20250929-v1:0": flatPrice(3_000, 15_000, 300),
		"anthropic.claude-sonnet-4-5-20250929-v1:0":    flatPrice(3_000, 15_000, 300),
		"us.anthropic.claude-haiku-4-5-20251001-v1:0":  flatPrice(1_000, 5_000, 100),
		"anthropic.claude-haiku-4-5-20251001-v1:0":     flatPrice(1_000, 5_000, 100),
		"us.anthropic.claude-opus-4-5-20251101-v1:0":   flatPrice(5_000, 25_000, 500),
		"anthropic.claude-opus-4-5-20251101-v1:0":      flatPrice(5_000, 25_000, 500),
	}
})

func flatPrice(input, output, cacheRead int64) budget.Prices {
	cw := input * 5 / 4
	cw1h := input * 2
	return budget.Prices{
		Rates: budget.Rates{
			Input:        input,
			Output:       output,
			CacheWrite:   cw,
			CacheWrite1h: cw1h,
			CacheRead:    cacheRead,
		},
		ReasoningInOutput: true,
		TierRates: budget.TierRates{
			Flex: budget.Rates{
				Input:        input * 3 / 4,
				Output:       output * 3 / 4,
				CacheWrite:   (cw*3 + 2) / 4,
				CacheWrite1h: cw1h * 3 / 4,
				CacheRead:    cacheRead * 3 / 4,
			},
			Batch: budget.Rates{
				Input:        input / 2,
				Output:       output / 2,
				CacheWrite:   cw / 2,
				CacheWrite1h: cw1h / 2,
				CacheRead:    cacheRead / 2,
			},
		},
	}
}

// Capability returns the descriptor for a catalogued Bedrock model.
func Capability(model string) (llm.Capability, bool) {
	return catalogue().Lookup(model)
}

// Models returns the sorted list of models served by the labs-vm adapter.
func Models() []string {
	return catalogue().Models()
}

// PriceOf returns the nano-USD pricing for a catalogued model.
func PriceOf(model string) (budget.Prices, bool) {
	p, ok := prices()[model]
	return p, ok
}
