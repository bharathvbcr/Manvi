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

// TierRates holds optional per-service-tier rate tables. Using a value struct
// keeps Prices comparable with ==/!= while matching the JSON shape
// {"flex": {...}, "batch": {...}, "priority": {...}}.
type TierRates struct {
	Flex     Rates `json:"flex,omitzero"`
	Batch    Rates `json:"batch,omitzero"`
	Priority Rates `json:"priority,omitzero"`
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
	// TierRates holds optional per-service-tier rate tables (such as "flex" or
	// "batch"). Requests for a non-standard service tier fail closed unless a
	// matching entry is published here.
	TierRates TierRates `json:"tier_rates,omitzero"`
}

// Pricer is implemented by a provider that publishes per-model prices. A
// budgeted provider without prices is refused: a cap that cannot price a
// request cannot enforce anything.
type Pricer interface {
	PriceOf(model string) (Prices, bool)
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
	for _, entry := range []struct {
		name  string
		rates Rates
	}{
		{llm.ServiceTierFlex, p.TierRates.Flex},
		{llm.ServiceTierBatch, p.TierRates.Batch},
		{llm.ServiceTierPriority, p.TierRates.Priority},
	} {
		if entry.rates != (Rates{}) {
			if err := entry.rates.validate(); err != nil {
				return fmt.Errorf("budget: tier %q: %w", entry.name, err)
			}
		}
	}
	return nil
}

func (p Prices) tier(promptTokens int) Rates {
	if p.LongPromptAbove > 0 && promptTokens > p.LongPromptAbove {
		return p.LongRates
	}
	return p.Rates
}

// normalizeServiceTier canonicalizes a service tier name. Empty, "standard",
// and "default" all denote the baseline rate table.
func normalizeServiceTier(tier string) string {
	t := strings.ToLower(strings.TrimSpace(tier))
	if t == "" || t == llm.ServiceTierStandard || t == "default" {
		return ""
	}
	return t
}

// RatesForTier returns the rate table for tier at promptTokens. Standard/empty
// tiers use the baseline (or long-prompt) rates; non-standard tiers (such as
// "flex" or "batch") fail closed when not published in TierRates.
func (p Prices) RatesForTier(tier string, promptTokens int) (Rates, error) {
	norm := normalizeServiceTier(tier)
	if norm == "" {
		return p.tier(promptTokens), nil
	}
	var r Rates
	switch norm {
	case llm.ServiceTierFlex:
		r = p.TierRates.Flex
	case llm.ServiceTierBatch:
		r = p.TierRates.Batch
	case llm.ServiceTierPriority:
		r = p.TierRates.Priority
	}
	if r != (Rates{}) {
		return r, nil
	}
	return Rates{}, fmt.Errorf("budget: unpriced service tier %q", norm)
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
// sent. Unpriced non-standard tiers fail closed.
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
