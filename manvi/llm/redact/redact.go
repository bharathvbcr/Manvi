// Package redact provides a fail-closed llm.Provider decorator that scrubs
// outbound prompts before they reach budget reservation or provider wire
// serialization.
//
// Security invariants:
//   - Every outbound llm.Request is deep-cloned before redaction so caller
//     slices and messages are never mutated.
//   - Both Manvi's credentials.Scrubber (known process credentials) and
//     DevCouncil's dc/redact.Scrubber (dcredact binary when configured +
//     pure-Go fallback) run on req.System, every llm.TextBlock, and every
//     llm.ToolResultBlock (recursively).
//   - Fail closed: if credentials.Scrubber returns credentials.Withheld or
//     DevCouncil's scrubber returns an error, Stream aborts before calling
//     Inner.Stream.
//   - Error strings returned by this package never echo prompt text, diff
//     fragments, subprocess stderr, or raw secret values.
package redact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

var (
	// ErrCredentialScrubberUnarmed is returned when Manvi's credentials.Scrubber
	// reports credentials.Withheld and refuses egress.
	ErrCredentialScrubberUnarmed = errors.New("redact: credential scrubber is unarmed; refusing egress")

	// ErrRedactionFailed is returned when DevCouncil egress redaction fails.
	// It intentionally omits prompt text, diff fragments, and subprocess output.
	ErrRedactionFailed = errors.New("redact: egress redaction failed")
)

// CredentialCleaner removes known credential values from text and returns a
// string prefixed with credentials.Withheld when unarmed. *credentials.Scrubber
// implements this interface.
type CredentialCleaner interface {
	Clean(text string) string
}

// Provider wraps an inner llm.Provider and enforces fail-closed egress
// redaction on every Stream call.
//
// Place Provider outside budget.Provider so any redaction failure aborts before
// a budget reservation is created or retained.
type Provider struct {
	// Inner is the wrapped provider (typically *budget.Provider).
	Inner llm.Provider

	// DCRedact runs DevCouncil's egress scrubber (optional dcredact subprocess +
	// pure-Go fallback). When nil, a default &dcredact.Scrubber{} is used so
	// pattern-based fail-closed scrubbing still runs.
	DCRedact *dcredact.Scrubber

	// Credentials optionally scrubs known process credentials from outbound text
	// (typically *credentials.Scrubber). If non-nil and unarmed (returns
	// credentials.Withheld), Stream fails closed.
	Credentials CredentialCleaner

	// RearmCredentials is an optional callback invoked once per Stream call
	// before scrubbing so callers can re-arm Credentials with newly discovered
	// process secrets.
	RearmCredentials func()
}

var (
	_ llm.Provider                   = (*Provider)(nil)
	_ llm.ReasoningReplayer          = (*Provider)(nil)
	_ llm.TextOnlyToolHistory        = (*Provider)(nil)
	_ llm.RuntimeContextProber       = (*Provider)(nil)
	_ llm.ContextCapabilityProvider  = (*Provider)(nil)
	_ llm.ContextTextOnlyToolHistory = (*Provider)(nil)
	_ budget.MaxTokensReporter       = (*Provider)(nil)
	_ budget.SearchBounder           = (*Provider)(nil)
	_ budget.UnbilledRejector        = (*Provider)(nil)
	_ budget.Pricer                  = (*Provider)(nil)
	_ budget.CostReporter            = (*Provider)(nil)
	_ transport.AttemptGatedProvider = (*Provider)(nil)
)

// Name delegates to the inner provider.
func (p *Provider) Name() string {
	if p == nil || p.Inner == nil {
		return ""
	}
	return p.Inner.Name()
}

// Capability delegates to the inner provider.
func (p *Provider) Capability(model string) (llm.Capability, bool) {
	if p == nil || p.Inner == nil {
		return llm.Capability{}, false
	}
	return p.Inner.Capability(model)
}

// CapabilityContext delegates to the inner provider, honouring ctx when supported.
func (p *Provider) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	if p == nil || p.Inner == nil {
		return llm.Capability{}, false
	}
	return llm.CapabilityFor(ctx, p.Inner, model)
}

// ReplayableOn forwards llm.ReasoningReplayer to the inner provider.
func (p *Provider) ReplayableOn(fromModel, toModel string) bool {
	if p != nil {
		if r, ok := p.Inner.(llm.ReasoningReplayer); ok {
			return r.ReplayableOn(fromModel, toModel)
		}
	}
	return fromModel == toModel
}

// RequiresTextOnlyToolHistory forwards llm.TextOnlyToolHistory to the inner
// provider, so wrapping a completion-only local adapter for egress scrubbing
// never changes how PrepareHistoryFor lowers tool calls and results.
func (p *Provider) RequiresTextOnlyToolHistory(model string) bool {
	if p == nil {
		return false
	}
	return llm.RequiresTextOnlyToolHistory(p.Inner, model)
}

// RequiresTextOnlyToolHistoryContext forwards llm.ContextTextOnlyToolHistory
// to the inner provider.
func (p *Provider) RequiresTextOnlyToolHistoryContext(ctx context.Context, model string) bool {
	if p == nil {
		return false
	}
	return llm.RequiresTextOnlyToolHistoryContext(ctx, p.Inner, model)
}

// ProbeRuntimeContext forwards llm.RuntimeContextProber to the inner provider.
func (p *Provider) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if p == nil || p.Inner == nil {
		return 0, false
	}
	if prober, ok := p.Inner.(llm.RuntimeContextProber); ok {
		return prober.ProbeRuntimeContext(ctx, model)
	}
	return 0, false
}

// AppliedMaxTokens forwards budget.MaxTokensReporter to the inner provider.
func (p *Provider) AppliedMaxTokens(req llm.Request) int {
	if p == nil || p.Inner == nil {
		return 0
	}
	if r, ok := p.Inner.(budget.MaxTokensReporter); ok {
		return r.AppliedMaxTokens(req)
	}
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if cap, ok := p.Inner.Capability(req.Model); ok {
		return cap.MaxOutputTokens
	}
	return 0
}

// MaxSearches forwards budget.SearchBounder to the inner provider.
func (p *Provider) MaxSearches(req llm.Request) int {
	if p != nil {
		if b, ok := p.Inner.(budget.SearchBounder); ok {
			return b.MaxSearches(req)
		}
	}
	return 0
}

// RejectionUnbilled forwards budget.UnbilledRejector to the inner provider.
func (p *Provider) RejectionUnbilled(status int) bool {
	if p != nil {
		if r, ok := p.Inner.(budget.UnbilledRejector); ok {
			return r.RejectionUnbilled(status)
		}
	}
	return false
}

// PriceOf forwards budget.Pricer to the inner provider.
func (p *Provider) PriceOf(model string) (budget.Prices, bool) {
	if p != nil {
		if pr, ok := p.Inner.(budget.Pricer); ok {
			return pr.PriceOf(model)
		}
	}
	return budget.Prices{}, false
}

// SettledCost forwards budget.CostReporter to the inner provider.
func (p *Provider) SettledCost(model string, u llm.Usage) (int64, bool) {
	if p != nil {
		if cr, ok := p.Inner.(budget.CostReporter); ok {
			return cr.SettledCost(model, u)
		}
	}
	return 0, false
}

// AttemptGateSupported forwards transport.AttemptGatedProvider to the inner provider.
func (p *Provider) AttemptGateSupported() bool {
	if p != nil {
		if g, ok := p.Inner.(transport.AttemptGatedProvider); ok {
			return g.AttemptGateSupported()
		}
	}
	return false
}

// Stream deep-clones req, scrubs req.System, every llm.TextBlock, and every
// llm.ToolResultBlock fail-closed, and only then delegates to Inner.Stream.
func (p *Provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if ctx == nil {
		return nil, errors.New("redact: context required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == nil || p.Inner == nil {
		return nil, errors.New("redact: inner provider required")
	}

	if p.RearmCredentials != nil {
		p.RearmCredentials()
	}

	cloned, err := cloneRequest(req)
	if err != nil {
		return nil, errors.New("redact: unable to clone request")
	}

	dcScrubber := p.DCRedact
	if dcScrubber == nil {
		dcScrubber = &dcredact.Scrubber{}
	}

	scrubbedAny := false
	scrub := func(text string) (string, error) {
		scrubbedAny = true
		return p.scrubText(ctx, dcScrubber, text)
	}

	if cloned.System != "" {
		cleaned, err := scrub(cloned.System)
		if err != nil {
			return nil, err
		}
		cloned.System = cleaned
	}

	for i := range cloned.Messages {
		if err := scrubBlocks(cloned.Messages[i].Content, scrub); err != nil {
			return nil, err
		}
	}

	// Even if the request carried no text payloads, probe the scrubbers once so
	// an unarmed credential scrubber or misconfigured dcredact binary still fails
	// closed before any network call or budget reservation.
	if !scrubbedAny {
		if _, err := p.scrubText(ctx, dcScrubber, ""); err != nil {
			return nil, err
		}
	}

	return p.Inner.Stream(ctx, cloned)
}

// ScrubText returns text as Stream would send it: through the same
// credential cleaner and DevCouncil scrubber, failing closed the same way. A
// caller that must match what the model quotes back against what it was sent
// uses this, rather than a second redaction that could disagree.
func (p *Provider) ScrubText(ctx context.Context, text string) (string, error) {
	if ctx == nil {
		return "", errors.New("redact: context required")
	}
	if p == nil {
		return "", errors.New("redact: provider required")
	}
	dcScrubber := p.DCRedact
	if dcScrubber == nil {
		dcScrubber = &dcredact.Scrubber{}
	}
	return p.scrubText(ctx, dcScrubber, text)
}

func (p *Provider) scrubText(ctx context.Context, dcScrubber *dcredact.Scrubber, text string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	current := text
	if p.Credentials != nil {
		cleaned := p.Credentials.Clean(current)
		if strings.HasPrefix(cleaned, credentials.Withheld) {
			return "", ErrCredentialScrubberUnarmed
		}
		current = cleaned
	}
	scrubbed, err := dcScrubber.Scrub(ctx, current)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("%w: %w", ErrRedactionFailed, ctx.Err())
		}
		if errors.Is(err, dcredact.ErrNoBinary) {
			return "", fmt.Errorf("%w: %w", ErrRedactionFailed, dcredact.ErrNoBinary)
		}
		// Never wrap raw subprocess stderr or echo prompt text in returned errors.
		return "", ErrRedactionFailed
	}
	return scrubbed, nil
}

func scrubBlocks(blocks []llm.ContentBlock, scrub func(string) (string, error)) error {
	for i, block := range blocks {
		switch b := block.(type) {
		case llm.TextBlock:
			cleaned, err := scrub(b.Text)
			if err != nil {
				return err
			}
			b.Text = cleaned
			blocks[i] = b
		case llm.ToolResultBlock:
			if err := scrubBlocks(b.Content, scrub); err != nil {
				return err
			}
			blocks[i] = b
		}
	}
	return nil
}

func cloneRequest(req llm.Request) (llm.Request, error) {
	cloned := req
	msgs, err := llm.CloneMessages(req.Messages)
	if err != nil {
		return llm.Request{}, err
	}
	cloned.Messages = msgs
	if req.Stop != nil {
		cloned.Stop = slices.Clone(req.Stop)
	}
	if req.Tools != nil {
		tools := make([]llm.ToolSchema, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = llm.ToolSchema{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: cloneRawJSON(t.InputSchema),
			}
		}
		cloned.Tools = tools
	}
	cloned.Temperature = cloneFloatPtr(req.Temperature)
	cloned.TopP = cloneFloatPtr(req.TopP)
	cloned.TopK = cloneIntPtr(req.TopK)
	cloned.MinP = cloneFloatPtr(req.MinP)
	cloned.RepetitionPenalty = cloneFloatPtr(req.RepetitionPenalty)
	cloned.PresencePenalty = cloneFloatPtr(req.PresencePenalty)
	cloned.FrequencyPenalty = cloneFloatPtr(req.FrequencyPenalty)
	cloned.Seed = cloneIntPtr(req.Seed)
	return cloned, nil
}

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
