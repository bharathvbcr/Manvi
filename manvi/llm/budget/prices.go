package budget

import (
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Rates are one price tier, in nano-USD per token. $1 per million tokens is
// 1000 nano-USD per token, so every published rate is a whole number here.
type Rates struct {
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheWrite   int64 `json:"cache_write"`
	CacheWrite1h int64 `json:"cache_write_1h,omitempty"`
	CacheRead    int64 `json:"cache_read"`
}

// TierRates holds optional per-service-tier token rates (flex and batch).
// A zero-valued Rates entry means that service tier is not priced for the model.
type TierRates struct {
	Flex  Rates `json:"flex,omitempty"`
	Batch Rates `json:"batch,omitempty"`
}

func (t TierRates) validate() error {
	if t.Flex != (Rates{}) {
		if err := t.Flex.validate(); err != nil {
			return fmt.Errorf("budget: flex tier: %w", err)
		}
	}
	if t.Batch != (Rates{}) {
		if err := t.Batch.validate(); err != nil {
			return fmt.Errorf("budget: batch tier: %w", err)
		}
	}
	return nil
}

// Prices is what one model costs. The provider owns the figures; this package
// owns the arithmetic, so a charge is computed one way whichever provider
// supplied the table.
type Prices struct {
	Rates
	// LongPromptAbove, when positive, switches every rate to LongRates for a
	// request whose prompt exceeds it. A model priced flat leaves it zero.
	LongPromptAbove int   `json:"long_prompt_above,omitempty"`
	LongRates       Rates `json:"long_rates,omitempty"`
	// ReasoningInOutput says the provider's output count already includes
	// reasoning tokens. Providers disagree on this, and adding reasoning on top
	// of an output count that contains it bills thinking twice.
	ReasoningInOutput bool `json:"reasoning_in_output,omitempty"`
	// SearchRequest is what one provider-hosted web search costs, in nano-USD,
	// charged on top of tokens. Zero for a model with no such tool.
	SearchRequest int64 `json:"search_request,omitempty"`
	// TierRates holds optional per-service-tier token rates ("flex" and "batch").
	// Standard/default requests use Rates (or LongRates).
	TierRates TierRates `json:"tier_rates,omitempty"`
}

// Pricer is implemented by a provider that publishes per-model prices. A
// budgeted provider without prices is refused: a cap that cannot price a
// request cannot enforce anything.
type Pricer interface {
	PriceOf(model string) (Prices, bool)
}

// PricePolicy supplies explicit per-model prices that take precedence over an
// inner provider's published PriceOf table when configured on a Ledger or
// Provider. It asks the same question as Pricer, of the host rather than of
// the provider.
type PricePolicy = Pricer

// PricePolicyFunc adapts a per-model lookup function to PricePolicy.
type PricePolicyFunc func(model string) (Prices, bool)

// PriceOf calls f(model) when f is non-nil.
func (f PricePolicyFunc) PriceOf(model string) (Prices, bool) {
	if f == nil {
		return Prices{}, false
	}
	return f(model)
}

type fixedPricePolicy struct {
	prices Prices
}

func (f fixedPricePolicy) PriceOf(string) (Prices, bool) {
	return f.prices, true
}

// FixedPricePolicy returns a PricePolicy that applies prices to every model.
func FixedPricePolicy(prices Prices) PricePolicy {
	return fixedPricePolicy{prices: prices}
}

const (
	maxRate   = 1_000_000  // $1000 per million tokens
	maxTokens = 10_000_000 // above any context window or output cap served

	maxSearchRequest = 1_000_000_000 // $1 per search, far above any published price
	maxSearches      = 1_000         // above any max_uses a request can carry
)

func (r Rates) validate() error {
	for _, v := range []int64{r.Input, r.Output, r.CacheWrite, r.CacheRead} {
		if v <= 0 || v > maxRate {
			return fmt.Errorf("budget: rate %d nano-USD/token outside (0, %d]", v, maxRate)
		}
	}
	if r.CacheWrite1h < 0 || r.CacheWrite1h > maxRate {
		return fmt.Errorf("budget: 1h cache write rate %d nano-USD/token outside [0, %d]", r.CacheWrite1h, maxRate)
	}
	return nil
}

// Validate refuses a table that could not bound a charge.
func (p Prices) Validate() error {
	if err := p.validate(); err != nil {
		return err
	}
	if p.SearchRequest < 0 || p.SearchRequest > maxSearchRequest {
		return fmt.Errorf("budget: search price %d nano-USD outside [0, %d]", p.SearchRequest, maxSearchRequest)
	}
	if p.LongPromptAbove < 0 {
		return errors.New("budget: negative long-prompt threshold")
	}
	if p.LongPromptAbove > 0 {
		if err := p.LongRates.validate(); err != nil {
			return err
		}
	}
	return p.TierRates.validate()
}

func (p Prices) tier(promptTokens int) Rates {
	if p.LongPromptAbove > 0 && promptTokens > p.LongPromptAbove {
		return p.LongRates
	}
	return p.Rates
}

// RatesForTier resolves the token rates for serviceTier and promptTokens.
// Empty or "default" selects the standard/long-prompt rates; "flex" and
// "batch" require non-zero entries in TierRates so unpriced tiers fail closed.
func (p Prices) RatesForTier(serviceTier string, promptTokens int) (Rates, error) {
	tier := strings.ToLower(strings.TrimSpace(serviceTier))
	switch tier {
	case "", llm.ServiceTierDefault:
		return p.tier(promptTokens), nil
	case llm.ServiceTierFlex:
		if p.TierRates.Flex == (Rates{}) {
			return Rates{}, fmt.Errorf("budget: unsupported service tier %q", serviceTier)
		}
		return p.TierRates.Flex, nil
	case llm.ServiceTierBatch:
		if p.TierRates.Batch == (Rates{}) {
			return Rates{}, fmt.Errorf("budget: unsupported service tier %q", serviceTier)
		}
		return p.TierRates.Batch, nil
	default:
		return Rates{}, fmt.Errorf("budget: unsupported service tier %q", serviceTier)
	}
}

// UnbilledRejector is implemented by a provider that can say an HTTP status
// proves its request was refused before any billable work — rate limited,
// overloaded, malformed, unauthorised. A rejection it does not vouch for keeps
// its reservation.
type UnbilledRejector interface {
	RejectionUnbilled(status int) bool
}

// UsageReporter is implemented by a stream that can report the usage it has
// seen so far. For a stream cut short, the prompt side of that usage is
// final, which bounds the charge far more tightly than the reservation did.
type UsageReporter = llm.UsageReporter

// Bound is an upper bound on what an attempt can have cost when its prompt
// usage is known and its output is not: the known prompt, plus every output
// token the request allowed.
func (p Prices) Bound(prompt llm.Usage, outputBound int) (int64, error) {
	if outputBound <= 0 || outputBound > maxTokens {
		return 0, fmt.Errorf("budget: output bound %d outside (0, %d]", outputBound, maxTokens)
	}
	prompt.OutputTokens, prompt.ReasoningTokens = outputBound, 0
	return p.Charge(prompt)
}

// Reserve bounds what one attempt can cost before it is sent: every prompt
// token priced at the dearer of a fresh read and a cache write, and every
// output token the request allows.
func (p Prices) Reserve(promptBound, outputBound int) (int64, error) {
	return p.ReserveForTier("", promptBound, outputBound)
}

// ReserveForTier bounds what one attempt on serviceTier can cost before it is
// sent. Empty or "default" uses standard rates; "flex" or "batch" uses the
// matching entry in TierRates.
func (p Prices) ReserveForTier(serviceTier string, promptBound, outputBound int) (int64, error) {
	if err := p.Validate(); err != nil {
		return 0, err
	}
	if promptBound <= 0 || promptBound > maxTokens || outputBound <= 0 || outputBound > maxTokens {
		return 0, fmt.Errorf("budget: token bounds %d/%d outside (0, %d]", promptBound, outputBound, maxTokens)
	}
	r, err := p.RatesForTier(serviceTier, promptBound)
	if err != nil {
		return 0, err
	}
	in := max(r.Input, r.CacheWrite)
	return int64(promptBound)*in + int64(outputBound)*r.Output, nil
}

// Charge prices authoritative usage. llm.Usage.InputTokens is the whole
// prompt, cached parts included, so the uncached remainder is what is left
// after the cache reads and writes are taken out.
func (p Prices) Charge(u llm.Usage) (int64, error) {
	if err := p.Validate(); err != nil {
		return 0, err
	}
	if u.InputTokens <= 0 || u.InputTokens > maxTokens || u.OutputTokens < 0 || u.OutputTokens > maxTokens ||
		u.ReasoningTokens < 0 || u.ReasoningTokens > maxTokens || u.CacheReadTokens < 0 || u.CacheWriteTokens < 0 ||
		u.CacheWrite1hTokens < 0 || u.CacheWrite1hTokens > u.CacheWriteTokens ||
		u.WebSearchRequests < 0 || u.WebSearchRequests > maxSearches {
		return 0, fmt.Errorf("budget: provider usage missing or out of range: %+v", u)
	}
	uncached := u.InputTokens - u.CacheReadTokens - u.CacheWriteTokens
	if uncached < 0 {
		return 0, fmt.Errorf("budget: cached tokens (%d read, %d written) exceed the %d-token prompt",
			u.CacheReadTokens, u.CacheWriteTokens, u.InputTokens)
	}
	r, err := p.RatesForTier(u.ServiceTier, u.InputTokens)
	if err != nil {
		return 0, err
	}
	write5m := u.CacheWriteTokens - u.CacheWrite1hTokens
	write1hRate := r.CacheWrite1h
	if write1hRate <= 0 {
		write1hRate = r.CacheWrite
	}
	output := int64(u.OutputTokens)
	if !p.ReasoningInOutput {
		output += int64(u.ReasoningTokens)
	}
	return int64(uncached)*r.Input + int64(write5m)*r.CacheWrite +
		int64(u.CacheWrite1hTokens)*write1hRate +
		int64(u.CacheReadTokens)*r.CacheRead + output*r.Output +
		int64(u.WebSearchRequests)*p.SearchRequest, nil
}

// SearchSurcharge bounds what up to uses provider-hosted web searches can cost,
// for a reservation made before the request is sent.
func (p Prices) SearchSurcharge(uses int) (int64, error) {
	if uses < 0 || uses > maxSearches {
		return 0, fmt.Errorf("budget: %d web searches outside [0, %d]", uses, maxSearches)
	}
	return int64(uses) * p.SearchRequest, nil
}
