package budget

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// PromptOverheadTokens is added to a request's byte length to bound its prompt
// in tokens. A token covers at least one byte of the JSON the request is sent
// as, so the byte length bounds what the caller wrote; the overhead covers what
// the provider adds on its side, such as the instructions it wraps tool
// definitions in.
const PromptOverheadTokens = 4096

// MaxTokensReporter is implemented by a provider that fills in an output bound
// a request left unset. Without it the model's full output ceiling is reserved.
type MaxTokensReporter interface {
	AppliedMaxTokens(req llm.Request) int
}

// SearchBounder is implemented by a provider that attaches a provider-hosted
// web search tool to a request, and says how many searches that request can be
// billed for. They are charged on top of tokens, so a reservation that left them
// out could be exceeded by the answer it was reserved for.
type SearchBounder interface {
	MaxSearches(req llm.Request) int
}

// Provider meters an inner provider against a Ledger, a per-lease LeaseCap, or
// both.
type Provider struct {
	Inner    llm.Provider
	Ledger   *Ledger
	LeaseCap *LeaseCap
}

func (p *Provider) Name() string                                   { return p.Inner.Name() }
func (p *Provider) Capability(model string) (llm.Capability, bool) { return p.Inner.Capability(model) }

// ReplayableOn forwards the inner provider's rule, so metering a provider never
// changes which reasoning it is handed back.
func (p *Provider) ReplayableOn(fromModel, toModel string) bool {
	if r, ok := p.Inner.(llm.ReasoningReplayer); ok {
		return r.ReplayableOn(fromModel, toModel)
	}
	return fromModel == toModel
}

// Stream reserves before every HTTP attempt the inner provider makes, retries
// included, and settles the attempt that answered from its reported usage.
func (p *Provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if ctx == nil {
		return nil, errors.New("provider context required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.Inner == nil {
		return nil, errors.New("inner provider required")
	}
	if p.Ledger == nil && p.LeaseCap == nil {
		return nil, errors.New("budget ledger or lease cap required")
	}
	limits, err := p.limits(req)
	if err != nil {
		return nil, err
	}

	rejector, _ := p.Inner.(UnbilledRejector)
	type admittedAttempt struct {
		ledgerID uint64
		leaseID  uint64
	}
	var mu sync.Mutex
	var admitted []admittedAttempt
	gate := func(ctx context.Context, info transport.AttemptInfo) (func(transport.AttemptResult) error, error) {
		amount, err := limits.reserve(info.RequestBytes)
		if err != nil {
			return nil, err
		}
		var leaseID uint64
		if p.LeaseCap != nil {
			leaseID, err = p.LeaseCap.reserve(amount)
			if err != nil {
				return nil, err
			}
		}
		var ledgerID uint64
		if p.Ledger != nil {
			ledgerID, err = p.Ledger.reserveFor(ctx, p.Inner.Name(), req.Model, amount)
			if err != nil {
				if p.LeaseCap != nil {
					p.LeaseCap.release(leaseID)
				}
				return nil, err
			}
		}
		mu.Lock()
		admitted = append(admitted, admittedAttempt{ledgerID: ledgerID, leaseID: leaseID})
		mu.Unlock()
		// The ledger keeps ctx's values but not its cancellation when it records
		// the result: see resolveContext.
		return func(r transport.AttemptResult) error {
			unbilled := r.State == transport.AttemptRejected && rejector != nil && rejector.RejectionUnbilled(r.Status)
			if p.LeaseCap != nil {
				p.LeaseCap.transportResult(leaseID, r, unbilled)
			}
			if p.Ledger != nil {
				return p.Ledger.transportResult(ctx, ledgerID, r, unbilled)
			}
			return nil
		}, nil
	}
	ids := func() []admittedAttempt { mu.Lock(); defer mu.Unlock(); return slices.Clone(admitted) }

	stream, err := p.Inner.Stream(transport.WithAttemptGate(ctx, gate), req)
	if err != nil || stream == nil {
		if err == nil {
			err = fmt.Errorf("budget: provider %s returned neither a stream nor an error", p.Inner.Name())
		}
		// Every attempt the server accepted before the adapter gave up was
		// still sent; each keeps its reservation. One that was already
		// resolved is left alone.
		all := ids()
		for _, a := range all {
			if p.LeaseCap != nil {
				p.LeaseCap.retain(a.leaseID)
			}
		}
		var ledgerIDs []uint64
		for _, a := range all {
			if a.ledgerID != 0 {
				ledgerIDs = append(ledgerIDs, a.ledgerID)
			}
		}
		return nil, errors.Join(err, p.retainAll(ctx, ledgerIDs))
	}
	// The attempt that answered is the last one admitted; it settles from the
	// stream's usage. An earlier attempt the inner provider made before it
	// (a retry that was accepted, a second request of one call) has no usage
	// this wrapper can see, so it keeps its reservation now rather than staying
	// in flight until a process exit reclaims it.
	all := ids()
	var ledgerID, leaseID uint64
	if n := len(all); n > 0 {
		ledgerID = all[n-1].ledgerID
		leaseID = all[n-1].leaseID
		var prevLedgerIDs []uint64
		for _, a := range all[:n-1] {
			if p.LeaseCap != nil {
				p.LeaseCap.retain(a.leaseID)
			}
			if a.ledgerID != 0 {
				prevLedgerIDs = append(prevLedgerIDs, a.ledgerID)
			}
		}
		if err := p.retainAll(ctx, prevLedgerIDs); err != nil {
			if p.LeaseCap != nil {
				p.LeaseCap.retain(leaseID)
			}
			var rerr error
			if p.Ledger != nil && ledgerID != 0 {
				rerr = p.Ledger.retain(ctx, ledgerID)
			}
			return nil, errors.Join(err, stream.Close(), rerr)
		}
	}
	return &budgetStream{
		ctx:         ctx,
		inner:       stream,
		prices:      limits.prices,
		outputBound: limits.output,
		searches:    limits.searches,
		ledger:      p.Ledger,
		id:          ledgerID,
		leaseCap:    p.LeaseCap,
		leaseID:     leaseID,
	}, nil
}

// retainAll keeps the reservation of every attempt in ids, and reports every
// failure to do so.
func (p *Provider) retainAll(ctx context.Context, ids []uint64) error {
	if p.Ledger == nil {
		return nil
	}
	var err error
	for _, id := range ids {
		err = errors.Join(err, p.Ledger.retain(ctx, id))
	}
	return err
}

// requestLimits is what a request to one model is priced at and bounded by.
type requestLimits struct {
	prices   Prices
	window   int
	output   int
	searches int
}

// limits resolves the price and bounds of req, refusing a request that could
// not be metered.
func (p *Provider) limits(req llm.Request) (requestLimits, error) {
	gated, ok := p.Inner.(transport.AttemptGatedProvider)
	if !ok || !gated.AttemptGateSupported() {
		return requestLimits{}, fmt.Errorf("budget: provider %s does not route every attempt through the admission gate", p.Inner.Name())
	}
	pricer, ok := p.Inner.(Pricer)
	if !ok {
		return requestLimits{}, fmt.Errorf("budget: provider %s publishes no prices", p.Inner.Name())
	}
	prices, ok := pricer.PriceOf(req.Model)
	if !ok {
		return requestLimits{}, fmt.Errorf("budget: no price for %s model %q; it cannot be metered", p.Inner.Name(), req.Model)
	}
	capability, ok := p.Inner.Capability(req.Model)
	if !ok || capability.ContextWindow <= 0 {
		return requestLimits{}, fmt.Errorf("budget: %s model %q has no known limits to bound a reservation", p.Inner.Name(), req.Model)
	}
	outputBound := capability.MaxOutputTokens
	if reporter, ok := p.Inner.(MaxTokensReporter); ok {
		outputBound = reporter.AppliedMaxTokens(req)
	} else if outputBound > 0 && req.MaxTokens > 0 {
		outputBound = req.MaxTokens
	}
	if outputBound <= 0 {
		return requestLimits{}, fmt.Errorf("budget: %s model %q has no known limits to bound a reservation", p.Inner.Name(), req.Model)
	}
	searches := 0
	if bounder, ok := p.Inner.(SearchBounder); ok {
		searches = bounder.MaxSearches(req)
	}
	if searches > 0 && prices.SearchRequest <= 0 {
		return requestLimits{}, fmt.Errorf("budget: %s model %q is sent a web search tool but has no search price; it cannot be metered", p.Inner.Name(), req.Model)
	}
	return requestLimits{prices: prices, window: capability.ContextWindow, output: outputBound, searches: searches}, nil
}

// reserve is what one attempt whose body is requestBytes long reserves.
func (r requestLimits) reserve(requestBytes int) (int64, error) {
	amount, err := r.prices.Reserve(min(requestBytes+PromptOverheadTokens, r.window), r.output)
	if err != nil {
		return 0, err
	}
	extra, err := r.prices.SearchSurcharge(r.searches)
	if err != nil {
		return 0, err
	}
	return amount + extra, nil
}

// Estimate is what the first attempt of req would reserve, computed as the
// gate computes it, with the body's length taken from the request's own JSON
// encoding rather than the adapter's wire body. The two differ by the wire
// envelope, which PromptOverheadTokens already exceeds, so the estimate is
// close but is not the reservation itself.
//
// It exists so a fan-out can be admitted before any child is started: summing
// what the children's first requests will reserve is the only way to know
// whether the cap can cover them all, and that question is worth asking only
// while the answer can still be "start none".
func (p *Provider) Estimate(req llm.Request) (int64, error) {
	if p.Inner == nil {
		return 0, errors.New("inner provider required")
	}
	limits, err := p.limits(req)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return 0, fmt.Errorf("budget: sizing the request: %w", err)
	}
	return limits.reserve(len(body))
}

// PriceOf forwards the inner provider's price table, so metering a provider
// never hides what its usage costs from anything pricing it afterwards.
func (p *Provider) PriceOf(model string) (Prices, bool) {
	pricer, ok := p.Inner.(Pricer)
	if !ok {
		return Prices{}, false
	}
	return pricer.PriceOf(model)
}

type budgetStream struct {
	ctx         context.Context
	inner       llm.Stream
	prices      Prices
	outputBound int
	searches    int
	ledger      *Ledger
	id          uint64
	leaseCap    *LeaseCap
	leaseID     uint64

	once sync.Once
	err  error
}

func (s *budgetStream) Next() (llm.Chunk, error) {
	if err := s.ctx.Err(); err != nil {
		return llm.Chunk{}, err
	}
	chunk, err := s.inner.Next()
	if cancelled := s.ctx.Err(); cancelled != nil {
		return llm.Chunk{}, cancelled
	}
	return chunk, err
}

// resolve settles the attempt from usage, or retains its reservation when no
// trustworthy usage exists. It runs once, whichever of Response and Close
// reaches it first.
func (s *budgetStream) resolve(usage *llm.Usage) error {
	s.once.Do(func() {
		if usage == nil {
			bound := s.partialBound()
			if s.leaseCap != nil {
				s.leaseCap.retainAt(s.leaseID, bound)
			}
			if s.ledger != nil {
				s.err = s.ledger.retainAt(s.ctx, s.id, bound)
			}
			return
		}
		charge, err := s.prices.Charge(*usage)
		if err != nil {
			if s.leaseCap != nil {
				s.leaseCap.retain(s.leaseID)
			}
			var rerr error
			if s.ledger != nil {
				rerr = s.ledger.retain(s.ctx, s.id)
			}
			s.err = errors.Join(fmt.Errorf("%w; its reservation is kept", err), rerr)
			return
		}
		if s.leaseCap != nil {
			s.leaseCap.settle(s.leaseID, charge)
		}
		if s.ledger != nil {
			s.err = s.ledger.settle(s.ctx, s.id, charge)
		}
	})
	return s.err
}

// UsageSoFar forwards the inner stream's observed usage when it implements
// UsageReporter, so metering a provider never hides partial usage from callers
// inspecting a cut-short stream.
func (s *budgetStream) UsageSoFar() (llm.Usage, bool) {
	reporter, ok := s.inner.(UsageReporter)
	if !ok {
		return llm.Usage{}, false
	}
	return reporter.UsageSoFar()
}

// partialBound bounds an unsettled attempt by the prompt usage its stream
// reported before it ended, or returns -1 to keep the full reservation when
// the stream reported none.
func (s *budgetStream) partialBound() int64 {
	u, ok := s.UsageSoFar()
	if !ok {
		return -1
	}
	bound, err := s.prices.Bound(u, s.outputBound)
	if err != nil {
		return -1
	}
	// Searches billed before the stream ended are not in the usage seen so far.
	extra, err := s.prices.SearchSurcharge(s.searches)
	if err != nil {
		return -1
	}
	return bound + extra
}

func (s *budgetStream) Response() (llm.Response, error) {
	if err := s.ctx.Err(); err != nil {
		return llm.Response{}, errors.Join(err, s.resolve(nil))
	}
	r, err := s.inner.Response()
	if err != nil {
		if cancelled := s.ctx.Err(); cancelled != nil {
			return llm.Response{}, errors.Join(cancelled, err, s.resolve(nil))
		}
		return r, errors.Join(err, s.resolve(nil))
	}
	// The inner stream finished, so its usage is the provider's final account
	// of what this attempt cost. A cancellation that landed while it was being
	// read does not make that usage less true: settle from it, and still report
	// the cancellation. Retaining the full reservation here charged a fan-out
	// cancelled a moment after a child answered the worst case instead of what
	// the child spent.
	if cancelled := s.ctx.Err(); cancelled != nil {
		return llm.Response{}, errors.Join(cancelled, s.resolve(&r.Usage))
	}
	if err := s.resolve(&r.Usage); err != nil {
		return r, err
	}
	return r, nil
}

// Close releases the stream. One closed before its response settled keeps its
// reservation: the server may have generated, and billed, all of it.
func (s *budgetStream) Close() error {
	return errors.Join(s.inner.Close(), s.resolve(nil))
}
