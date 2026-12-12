package budget

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// DefaultHostRPCTimeout bounds every pre-flight and settlement RPC to GitPulse.
// Failing closed on timeout prevents silent unmetered runs if the host stalls.
const DefaultHostRPCTimeout = 5 * time.Second

// HostRPCOp constants name the reverse RPC operations served by GitPulse on
// the sidecar channel.
const (
	OpBudgetReserve         = "budget.reserve"
	OpBudgetTransportResult = "budget.transport_result"
	OpBudgetSettle          = "budget.settle"
	OpBudgetRetain          = "budget.retain"
)

// ErrCodeBudgetExhausted is the wire error code GitPulse returns when a
// pre-flight reservation would exceed a daily or per-session spend cap.
const ErrCodeBudgetExhausted = "E_BUDGET_EXHAUSTED"

// HostRPCError is returned by HostRPCCaller when the host answers ok:false.
type HostRPCError struct {
	Code    string
	Message string
}

func (e *HostRPCError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// HostRPCCaller invokes a single host-side RPC operation over the local
// sidecar channel (stdio or Unix domain socket).
type HostRPCCaller func(ctx context.Context, op string, params any, result any) error

type wireTokenUsage struct {
	Input             int64 `json:"input"`
	Output            int64 `json:"output"`
	CacheRead         int64 `json:"cache_read"`
	CacheCreation     int64 `json:"cache_creation"`
	Reasoning         int64 `json:"reasoning,omitempty"`
	WebSearchRequests int64 `json:"web_search_requests,omitempty"`
}

type wireReserveParams struct {
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	PromptTokens  int    `json:"prompt_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	MaxSearches   int    `json:"max_searches,omitempty"`
	AmountNanoUSD int64  `json:"amount_nano_usd,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
}

type wireReserveResult struct {
	AttemptID       uint64 `json:"attempt_id"`
	ReservedNanoUSD int64  `json:"reserved_nano_usd"`
}

type wireTransportResultParams struct {
	AttemptID uint64 `json:"attempt_id"`
	State     string `json:"state"`
	Status    int    `json:"status,omitempty"`
	Refund    bool   `json:"refund,omitempty"`
}

type wireSettleParams struct {
	AttemptID     uint64         `json:"attempt_id"`
	Provider      string         `json:"provider"`
	Model         string         `json:"model"`
	Usage         wireTokenUsage `json:"usage"`
	ChargeNanoUSD int64          `json:"charge_nano_usd"`
	SessionID     string         `json:"session_id,omitempty"`
}

type wireSettleResult struct {
	CostNanoUSD int64 `json:"cost_nano_usd"`
}

type wireRetainParams struct {
	AttemptID    uint64          `json:"attempt_id"`
	Provider     string          `json:"provider"`
	Model        string          `json:"model"`
	BoundNanoUSD int64           `json:"bound_nano_usd"`
	PartialUsage *wireTokenUsage `json:"partial_usage,omitempty"`
	OutputTokens int             `json:"output_tokens,omitempty"`
	MaxSearches  int             `json:"max_searches,omitempty"`
	SessionID    string          `json:"session_id,omitempty"`
}

type wireRetainResult struct {
	RetainedNanoUSD int64 `json:"retained_nano_usd"`
}

type settledCostKey struct {
	model  string
	input  int
	output int
	cacheR int
	cacheW int
	reason int
	search int
}

// HostAuthorizer enforces budgets via GitPulse's local pre-flight RPC
// authority over the sidecar channel. It fails closed whenever GitPulse is
// unreachable, times out, or refuses a reservation.
type HostAuthorizer struct {
	call    HostRPCCaller
	timeout time.Duration

	mu      sync.Mutex
	settled map[settledCostKey]int64
}

// NewHostAuthorizer creates a host-RPC Authorizer backed by call.
// A non-positive timeout defaults to DefaultHostRPCTimeout.
func NewHostAuthorizer(call HostRPCCaller, timeout time.Duration) *HostAuthorizer {
	if timeout <= 0 {
		timeout = DefaultHostRPCTimeout
	}
	return &HostAuthorizer{
		call:    call,
		timeout: timeout,
		settled: make(map[settledCostKey]int64),
	}
}

func (h *HostAuthorizer) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, h.timeout)
}

func (h *HostAuthorizer) withResolveTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), h.timeout)
}

func wrapHostError(op string, err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *HostRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeBudgetExhausted {
		return fmt.Errorf("%w: %s", ErrExhausted, rpcErr.Message)
	}
	return fmt.Errorf("budget host rpc %s: %w", op, err)
}

// Reserve requests pre-flight admission from GitPulse before an HTTP attempt.
func (h *HostAuthorizer) Reserve(ctx context.Context, req ReserveRequest) (uint64, error) {
	if h == nil || h.call == nil {
		return 0, errors.New("budget host rpc: authority unavailable")
	}
	if req.Model == "" || (req.PromptTokens <= 0 && req.OutputTokens <= 0 && req.AmountNanoUSD <= 0) {
		return 0, errors.New("budget: a reservation needs a model and positive bounds")
	}
	callCtx, cancel := h.withTimeout(ctx)
	defer cancel()
	var res wireReserveResult
	err := h.call(callCtx, OpBudgetReserve, wireReserveParams{
		Provider:      req.Provider,
		Model:         req.Model,
		PromptTokens:  req.PromptTokens,
		OutputTokens:  req.OutputTokens,
		MaxSearches:   req.MaxSearches,
		AmountNanoUSD: req.AmountNanoUSD,
		SessionID:     req.SessionID,
	}, &res)
	if err != nil {
		return 0, wrapHostError(OpBudgetReserve, err)
	}
	if res.AttemptID == 0 {
		return 0, errors.New("budget host rpc budget.reserve: host returned invalid attempt_id 0")
	}
	return res.AttemptID, nil
}

// TransportResult reports the HTTP attempt outcome to GitPulse so unbilled
// rejections or unsent attempts release their reservation.
func (h *HostAuthorizer) TransportResult(ctx context.Context, id uint64, r transport.AttemptResult, refund bool) error {
	if h == nil || h.call == nil {
		return errors.New("budget host rpc: authority unavailable")
	}
	callCtx, cancel := h.withResolveTimeout(ctx)
	defer cancel()
	err := h.call(callCtx, OpBudgetTransportResult, wireTransportResultParams{
		AttemptID: id,
		State:     string(r.State),
		Status:    r.Status,
		Refund:    refund,
	}, nil)
	return wrapHostError(OpBudgetTransportResult, err)
}

// Settle reports authoritative stream usage to GitPulse and returns the
// settled nano-USD cost computed from GitPulse's models.dev pricing catalog.
func (h *HostAuthorizer) Settle(ctx context.Context, req SettleRequest) (int64, error) {
	if h == nil || h.call == nil {
		return 0, errors.New("budget host rpc: authority unavailable")
	}
	callCtx, cancel := h.withResolveTimeout(ctx)
	defer cancel()
	var res wireSettleResult
	err := h.call(callCtx, OpBudgetSettle, wireSettleParams{
		AttemptID:     req.AttemptID,
		Provider:      req.Provider,
		Model:         req.Model,
		Usage:         toWireTokenUsage(req.Provider, req.Usage),
		ChargeNanoUSD: req.ChargeNanoUSD,
		SessionID:     req.SessionID,
	}, &res)
	if err != nil {
		return 0, wrapHostError(OpBudgetSettle, err)
	}
	if res.CostNanoUSD < 0 {
		return 0, fmt.Errorf("budget host rpc budget.settle: negative cost %d", res.CostNanoUSD)
	}
	h.recordSettled(req.Model, req.Usage, res.CostNanoUSD)
	return res.CostNanoUSD, nil
}

// Retain instructs GitPulse to keep the reservation (or a tighter partial
// bound) as committed spend when an attempt ends without final usage.
func (h *HostAuthorizer) Retain(ctx context.Context, req RetainRequest) error {
	if h == nil || h.call == nil {
		return errors.New("budget host rpc: authority unavailable")
	}
	callCtx, cancel := h.withResolveTimeout(ctx)
	defer cancel()
	var partial *wireTokenUsage
	if req.PartialUsage != nil {
		u := toWireTokenUsage(req.Provider, *req.PartialUsage)
		partial = &u
	}
	var res wireRetainResult
	err := h.call(callCtx, OpBudgetRetain, wireRetainParams{
		AttemptID:    req.AttemptID,
		Provider:     req.Provider,
		Model:        req.Model,
		BoundNanoUSD: req.BoundNanoUSD,
		PartialUsage: partial,
		OutputTokens: req.OutputTokens,
		MaxSearches:  req.MaxSearches,
		SessionID:    req.SessionID,
	}, &res)
	return wrapHostError(OpBudgetRetain, err)
}

func (h *HostAuthorizer) recordSettled(model string, u llm.Usage, costNanoUSD int64) {
	key := makeSettledCostKey(model, u)
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.settled) >= 512 {
		clear(h.settled)
	}
	h.settled[key] = costNanoUSD
}

// SettledCost reports the host-settled nano-USD cost for (model, u) if recorded.
func (h *HostAuthorizer) SettledCost(model string, u llm.Usage) (int64, bool) {
	if h == nil {
		return 0, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cost, ok := h.settled[makeSettledCostKey(model, u)]
	return cost, ok
}

func makeSettledCostKey(model string, u llm.Usage) settledCostKey {
	return settledCostKey{
		model:  model,
		input:  u.InputTokens,
		output: u.OutputTokens,
		cacheR: u.CacheReadTokens,
		cacheW: u.CacheWriteTokens,
		reason: u.ReasoningTokens,
		search: u.WebSearchRequests,
	}
}

func toWireTokenUsage(provider string, u llm.Usage) wireTokenUsage {
	uncached := u.InputTokens - u.CacheReadTokens - u.CacheWriteTokens
	if uncached < 0 {
		uncached = 0
	}
	out := u.OutputTokens
	// Anthropic's output_tokens already includes reasoning tokens; other
	// providers report reasoning separately.
	if !strings.EqualFold(provider, "anthropic") && u.ReasoningTokens > 0 {
		out += u.ReasoningTokens
	}
	return wireTokenUsage{
		Input:             int64(uncached),
		Output:            int64(out),
		CacheRead:         int64(u.CacheReadTokens),
		CacheCreation:     int64(u.CacheWriteTokens),
		Reasoning:         int64(u.ReasoningTokens),
		WebSearchRequests: int64(u.WebSearchRequests),
	}
}

// FallbackPriceOf returns baseline per-model prices for hosted providers whose
// adapters do not embed a local Pricer (Bedrock, Gemini, and xAI). Used by
// stepPrice as a fallback when a turn was not settled through a host-RPC
// Authorizer.
func FallbackPriceOf(provider, model string) (Prices, bool) {
	lower := strings.ToLower(strings.TrimSpace(model))
	prov := strings.ToLower(strings.TrimSpace(provider))
	if prov == "bedrock" || strings.Contains(lower, "anthropic.claude-") {
		return bedrockClaudeFallbackPrice(lower)
	}
	switch {
	case strings.HasPrefix(lower, "gemini-3.5-flash-lite"), strings.HasPrefix(lower, "gemini-2.5-flash-lite"):
		return Prices{Rates: Rates{Input: 75, Output: 300, CacheWrite: 75, CacheRead: 19}}, true
	case strings.HasPrefix(lower, "gemini-3.5-flash"), strings.HasPrefix(lower, "gemini-2.5-flash"),
		(strings.Contains(lower, "gemini") && strings.Contains(lower, "flash")):
		return Prices{Rates: Rates{Input: 150, Output: 600, CacheWrite: 150, CacheRead: 38}}, true
	case strings.HasPrefix(lower, "gemini-3.5-pro"), strings.HasPrefix(lower, "gemini-2.5-pro"),
		strings.Contains(lower, "gemini"), prov == "gemini":
		return Prices{Rates: Rates{Input: 1_250, Output: 10_000, CacheWrite: 1_250, CacheRead: 310}}, true
	case strings.HasPrefix(lower, "grok-build"):
		return Prices{Rates: Rates{Input: 2_000, Output: 10_000, CacheWrite: 2_000, CacheRead: 500}}, true
	case strings.HasPrefix(lower, "grok-4"), strings.Contains(lower, "grok"), prov == "xai":
		return Prices{Rates: Rates{Input: 3_000, Output: 15_000, CacheWrite: 3_000, CacheRead: 750}}, true
	default:
		return Prices{}, false
	}
}

func bedrockClaudeFallbackPrice(lower string) (Prices, bool) {
	if idx := strings.Index(lower, "anthropic.claude-"); idx >= 0 {
		lower = lower[idx+len("anthropic."):]
	}
	if !strings.HasPrefix(lower, "claude-") {
		return Prices{}, false
	}
	switch {
	case strings.HasPrefix(lower, "claude-opus-5-5"):
		return Prices{
			Rates:             Rates{Input: 4_000, Output: 20_000, CacheWrite: 5_000, CacheWrite1h: 8_000, CacheRead: 200},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-opus-5"), strings.HasPrefix(lower, "claude-opus-4-8"):
		return Prices{
			Rates:             Rates{Input: 5_000, Output: 25_000, CacheWrite: 6_250, CacheWrite1h: 10_000, CacheRead: 500},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-opus-4"), strings.HasPrefix(lower, "claude-3-opus"), strings.Contains(lower, "opus"):
		return Prices{
			Rates:             Rates{Input: 15_000, Output: 75_000, CacheWrite: 18_750, CacheWrite1h: 30_000, CacheRead: 1_500},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-sonnet-5-5"):
		return Prices{
			Rates:             Rates{Input: 2_000, Output: 10_000, CacheWrite: 2_500, CacheWrite1h: 4_000, CacheRead: 100},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-sonnet-5"):
		return Prices{
			Rates:             Rates{Input: 2_000, Output: 10_000, CacheWrite: 2_500, CacheWrite1h: 4_000, CacheRead: 200},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-sonnet-4"), strings.HasPrefix(lower, "claude-3-7-sonnet"),
		strings.HasPrefix(lower, "claude-3-5-sonnet"), strings.Contains(lower, "sonnet"):
		return Prices{
			Rates:             Rates{Input: 3_000, Output: 15_000, CacheWrite: 3_750, CacheWrite1h: 6_000, CacheRead: 300},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-haiku-5-5"):
		return Prices{
			Rates:             Rates{Input: 100, Output: 500, CacheWrite: 125, CacheWrite1h: 200, CacheRead: 10},
			LongPromptAbove:   100_000,
			LongRates:         Rates{Input: 500, Output: 2_500, CacheWrite: 625, CacheWrite1h: 1_000, CacheRead: 50},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-haiku-4-5"):
		return Prices{
			Rates:             Rates{Input: 1_000, Output: 5_000, CacheWrite: 1_250, CacheWrite1h: 2_000, CacheRead: 100},
			ReasoningInOutput: true,
		}, true
	case strings.HasPrefix(lower, "claude-3-5-haiku"), strings.Contains(lower, "haiku"):
		return Prices{
			Rates:             Rates{Input: 800, Output: 4_000, CacheWrite: 1_000, CacheWrite1h: 1_600, CacheRead: 80},
			ReasoningInOutput: true,
		}, true
	default:
		return Prices{}, false
	}
}
