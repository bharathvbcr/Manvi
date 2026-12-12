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

// PricingSourceManviBudget identifies a usage charge settled authoritatively
// by Manvi's budget ledger via Prices.Charge.
const PricingSourceManviBudget = "manvi_budget"

type taskIDContextKey struct{}

// WithTaskID attaches an optional task identifier to ctx so budget.Provider
// can stamp it on settled usage events without altering llm.Request.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	if ctx == nil || taskID == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIDContextKey{}, taskID)
}

// TaskIDFromContext returns the task identifier attached by WithTaskID, if any.
func TaskIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(taskIDContextKey{}).(string)
	return id
}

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

// ReserveRequest carries the sizing inputs for one HTTP attempt reservation.
type ReserveRequest struct {
	Provider      string
	Model         string
	ServiceTier   llm.ServiceTier
	AmountNanoUSD int64
	PromptTokens  int
	OutputTokens  int
	MaxSearches   int
	SessionID     string
}

// SettleRequest carries the authoritative usage and optional locally computed
// charge for a completed attempt. ChargeNanoUSD < 0 indicates the authorizer
// computes the charge from Usage.
type SettleRequest struct {
	AttemptID     uint64
	Provider      string
	Model         string
	ServiceTier   llm.ServiceTier
	Usage         llm.Usage
	ChargeNanoUSD int64
	SessionID     string
}

// RetainRequest carries the partial usage or tighter upper bound for an
// unsettled attempt. BoundNanoUSD < 0 retains the full reservation (or
// computes a partial bound from PartialUsage when provided).
type RetainRequest struct {
	AttemptID    uint64
	Provider     string
	Model        string
	ServiceTier  llm.ServiceTier
	BoundNanoUSD int64
	PartialUsage *llm.Usage
	OutputTokens int
	MaxSearches  int
	SessionID    string
}

// Authorizer admits and settles metered LLM HTTP attempts.
// The file-backed Ledger implements this interface for standalone CLI runs,
// and HostAuthorizer implements it when manvi serve runs under GitPulse.
type Authorizer interface {
	Reserve(ctx context.Context, req ReserveRequest) (uint64, error)
	TransportResult(ctx context.Context, id uint64, r transport.AttemptResult, refund bool) error
	Settle(ctx context.Context, req SettleRequest) (int64, error)
	Retain(ctx context.Context, req RetainRequest) error
}

// CostReporter is optionally implemented by an Authorizer or Provider that can
// report the exact settled nano-USD cost of a completed response.
type CostReporter interface {
	SettledCost(model string, u llm.Usage) (int64, bool)
}

// Provider meters an inner provider against an Authorizer (or a file-backed Ledger).
type Provider struct {
	Inner      llm.Provider
	Ledger     *Ledger
	Authorizer Authorizer
	// TaskID optionally attributes settled turns to a task identifier when the
	// request context does not supply one via WithTaskID.
	TaskID string

	batchMu   sync.Mutex
	batchJobs map[string]batchReservation
}

type batchReservation struct {
	model     string
	prices    Prices
	hasPrices bool
	records   map[string]uint64
	order     []uint64
}

func (p *Provider) authorizer() Authorizer {
	if p.Authorizer != nil {
		return p.Authorizer
	}
	if p.Ledger != nil {
		return p.Ledger
	}
	return nil
}

// SettledCost reports the settled nano-USD cost from the backing Authorizer
// when it implements CostReporter.
func (p *Provider) SettledCost(model string, u llm.Usage) (int64, bool) {
	if reporter, ok := p.authorizer().(CostReporter); ok {
		return reporter.SettledCost(model, u)
	}
	return 0, false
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
	auth := p.authorizer()
	if auth == nil {
		return nil, errors.New("budget ledger required")
	}
	limits, err := p.limits(req)
	if err != nil {
		return nil, err
	}

	rejector, _ := p.Inner.(UnbilledRejector)
	var mu sync.Mutex
	var admitted []uint64
	gate := func(ctx context.Context, info transport.AttemptInfo) (func(transport.AttemptResult) error, error) {
		promptBound := min(info.RequestBytes+PromptOverheadTokens, limits.window)
		var amount int64
		if limits.hasPrices {
			amount, err = limits.reserve(info.RequestBytes)
			if err != nil {
				return nil, err
			}
		}
		id, err := auth.Reserve(ctx, ReserveRequest{
			Provider:      p.Inner.Name(),
			Model:         req.Model,
			ServiceTier:   req.ServiceTier,
			AmountNanoUSD: amount,
			PromptTokens:  promptBound,
			OutputTokens:  limits.output,
			MaxSearches:   limits.searches,
		})
		if err != nil {
			return nil, err
		}
		mu.Lock()
		admitted = append(admitted, id)
		mu.Unlock()
		// The authorizer keeps ctx's values but not its cancellation when it
		// records the result: see resolveContext.
		return func(r transport.AttemptResult) error {
			return auth.TransportResult(ctx, id, r, r.State == transport.AttemptRejected && rejector != nil && rejector.RejectionUnbilled(r.Status))
		}, nil
	}
	ids := func() []uint64 { mu.Lock(); defer mu.Unlock(); return slices.Clone(admitted) }

	stream, err := p.Inner.Stream(transport.WithAttemptGate(ctx, gate), req)
	if err != nil || stream == nil {
		if err == nil {
			err = fmt.Errorf("budget: provider %s returned neither a stream nor an error", p.Inner.Name())
		}
		// Every attempt the server accepted before the adapter gave up was
		// still sent; each keeps its reservation. One that was already
		// resolved is left alone.
		return nil, errors.Join(err, p.retainAll(ctx, auth, req.Model, req.ServiceTier, ids()))
	}
	// The attempt that answered is the last one admitted; it settles from the
	// stream's usage. An earlier attempt the inner provider made before it
	// (a retry that was accepted, a second request of one call) has no usage
	// this wrapper can see, so it keeps its reservation now rather than staying
	// in flight until a process exit reclaims it.
	all := ids()
	var id uint64
	if n := len(all); n > 0 {
		id = all[n-1]
		if err := p.retainAll(ctx, auth, req.Model, req.ServiceTier, all[:n-1]); err != nil {
			return nil, errors.Join(err, stream.Close(), auth.Retain(ctx, RetainRequest{
				AttemptID:    id,
				Provider:     p.Inner.Name(),
				Model:        req.Model,
				ServiceTier:  req.ServiceTier,
				BoundNanoUSD: -1,
			}))
		}
	}
	taskID := TaskIDFromContext(ctx)
	if taskID == "" {
		taskID = p.TaskID
	}
	return &budgetStream{
		ctx:         ctx,
		inner:       stream,
		provider:    p.Inner.Name(),
		model:       req.Model,
		serviceTier: req.ServiceTier,
		prices:      limits.prices,
		hasPrices:   limits.hasPrices,
		outputBound: limits.output,
		searches:    limits.searches,
		auth:        auth,
		id:          id,
		taskID:      taskID,
	}, nil
}

// retainAll keeps the reservation of every attempt in ids, and reports every
// failure to do so.
func (p *Provider) retainAll(ctx context.Context, auth Authorizer, model string, tier llm.ServiceTier, ids []uint64) error {
	var err error
	for _, id := range ids {
		err = errors.Join(err, auth.Retain(ctx, RetainRequest{
			AttemptID:    id,
			Provider:     p.Inner.Name(),
			Model:        model,
			ServiceTier:  tier,
			BoundNanoUSD: -1,
		}))
	}
	return err
}

// requestLimits is what a request to one model is priced at and bounded by.
type requestLimits struct {
	prices      Prices
	hasPrices   bool
	serviceTier llm.ServiceTier
	window      int
	output      int
	searches    int
}

// limits resolves the price and bounds of req, refusing a request that could
// not be metered.
func (p *Provider) limits(req llm.Request) (requestLimits, error) {
	gated, ok := p.Inner.(transport.AttemptGatedProvider)
	if !ok || !gated.AttemptGateSupported() {
		return requestLimits{}, fmt.Errorf("budget: provider %s does not route every attempt through the admission gate", p.Inner.Name())
	}
	capability, capOK := p.Inner.Capability(req.Model)
	outputBound := capability.MaxOutputTokens
	if reporter, ok := p.Inner.(MaxTokensReporter); ok {
		outputBound = reporter.AppliedMaxTokens(req)
	} else if req.MaxTokens > 0 {
		outputBound = req.MaxTokens
	}
	if outputBound <= 0 {
		return requestLimits{}, fmt.Errorf("budget: %s model %q has no known limits to bound a reservation", p.Inner.Name(), req.Model)
	}
	searches := 0
	if bounder, ok := p.Inner.(SearchBounder); ok {
		searches = bounder.MaxSearches(req)
	}

	var prices Prices
	var hasPrices bool
	if pricer, ok := p.Inner.(Pricer); ok {
		if pr, found := pricer.PriceOf(req.Model); found {
			prices = pr
			hasPrices = true
		} else if p.Authorizer == nil {
			return requestLimits{}, fmt.Errorf("budget: no price for %s model %q; it cannot be metered", p.Inner.Name(), req.Model)
		}
	} else if p.Authorizer == nil {
		return requestLimits{}, fmt.Errorf("budget: provider %s publishes no prices", p.Inner.Name())
	}

	if !capOK || capability.ContextWindow <= 0 || outputBound <= 0 {
		return requestLimits{}, fmt.Errorf("budget: %s model %q has no known limits to bound a reservation", p.Inner.Name(), req.Model)
	}
	if hasPrices && req.ServiceTier != llm.ServiceTierDefault {
		if _, ok := prices.TierRates[req.ServiceTier]; !ok {
			return requestLimits{}, fmt.Errorf("budget: no price for %s model %q service tier %q; it cannot be metered", p.Inner.Name(), req.Model, req.ServiceTier)
		}
	}
	if hasPrices && searches > 0 && prices.SearchRequest <= 0 {
		return requestLimits{}, fmt.Errorf("budget: %s model %q is sent a web search tool but has no search price; it cannot be metered", p.Inner.Name(), req.Model)
	}
	return requestLimits{
		prices:      prices,
		hasPrices:   hasPrices,
		serviceTier: req.ServiceTier,
		window:      capability.ContextWindow,
		output:      outputBound,
		searches:    searches,
	}, nil
}

// reserve is what one attempt whose body is requestBytes long reserves.
func (r requestLimits) reserve(requestBytes int) (int64, error) {
	amount, err := r.prices.Reserve(min(requestBytes+PromptOverheadTokens, r.window), r.output, r.serviceTier)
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
	if !limits.hasPrices {
		return 0, fmt.Errorf("budget: provider %s has no local price table for offline estimate", p.Inner.Name())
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

// SubmitBatch reserves batch-tier spend for every item before delegating to an
// inner llm.BatchProvider. Fails closed if the model or batch tier is unpriced.
func (p *Provider) SubmitBatch(ctx context.Context, items []llm.BatchItem) (llm.BatchJobInfo, error) {
	if ctx == nil {
		return llm.BatchJobInfo{}, errors.New("provider context required")
	}
	if err := ctx.Err(); err != nil {
		return llm.BatchJobInfo{}, err
	}
	if p.Inner == nil {
		return llm.BatchJobInfo{}, errors.New("inner provider required")
	}
	bp, ok := p.Inner.(llm.BatchProvider)
	if !ok {
		return llm.BatchJobInfo{}, fmt.Errorf("budget: provider %s does not support batch execution", p.Inner.Name())
	}
	auth := p.authorizer()
	if auth == nil {
		return llm.BatchJobInfo{}, errors.New("budget ledger required")
	}
	if len(items) == 0 {
		return llm.BatchJobInfo{}, errors.New("budget: batch requires at least one item")
	}

	normalized := make([]llm.BatchItem, len(items))
	recordIDs := make(map[string]uint64, len(items))
	reservedIDs := make([]uint64, 0, len(items))
	var batchModel string
	var batchPrices Prices
	var hasPrices bool

	releaseAll := func(err error) error {
		for _, id := range reservedIDs {
			err = errors.Join(err, auth.TransportResult(ctx, id, transport.AttemptResult{State: transport.AttemptNotSent}, true))
		}
		return err
	}

	for i, item := range items {
		req := item.Request
		req.ServiceTier = llm.ServiceTierBatch
		limits, err := p.limits(req)
		if err != nil {
			return llm.BatchJobInfo{}, releaseAll(err)
		}
		if batchModel == "" {
			batchModel = req.Model
			batchPrices = limits.prices
			hasPrices = limits.hasPrices
		}
		body, err := json.Marshal(req)
		if err != nil {
			return llm.BatchJobInfo{}, releaseAll(fmt.Errorf("budget: sizing batch item %d: %w", i, err))
		}
		promptBound := min(len(body)+PromptOverheadTokens, limits.window)
		var amount int64
		if limits.hasPrices {
			amount, err = limits.reserve(len(body))
			if err != nil {
				return llm.BatchJobInfo{}, releaseAll(err)
			}
		}
		id, err := auth.Reserve(ctx, ReserveRequest{
			Provider:      p.Inner.Name(),
			Model:         req.Model,
			ServiceTier:   llm.ServiceTierBatch,
			AmountNanoUSD: amount,
			PromptTokens:  promptBound,
			OutputTokens:  limits.output,
			MaxSearches:   limits.searches,
		})
		if err != nil {
			return llm.BatchJobInfo{}, releaseAll(err)
		}
		recID := item.RecordID
		if recID == "" {
			recID = fmt.Sprintf("record-%06d", i)
		}
		item.RecordID = recID
		item.Request = req
		normalized[i] = item
		recordIDs[recID] = id
		reservedIDs = append(reservedIDs, id)
	}

	job, err := bp.SubmitBatch(ctx, normalized)
	if err != nil {
		return llm.BatchJobInfo{}, errors.Join(err, p.retainAll(ctx, auth, batchModel, llm.ServiceTierBatch, reservedIDs))
	}
	for _, id := range reservedIDs {
		if terr := auth.TransportResult(ctx, id, transport.AttemptResult{State: transport.AttemptAccepted}, false); terr != nil {
			return llm.BatchJobInfo{}, errors.Join(terr, p.retainAll(ctx, auth, batchModel, llm.ServiceTierBatch, reservedIDs))
		}
	}

	p.batchMu.Lock()
	if p.batchJobs == nil {
		p.batchJobs = make(map[string]batchReservation)
	}
	p.batchJobs[job.JobID] = batchReservation{
		model:     batchModel,
		prices:    batchPrices,
		hasPrices: hasPrices,
		records:   recordIDs,
		order:     reservedIDs,
	}
	p.batchMu.Unlock()
	return job, nil
}

// GetBatchJob forwards batch job polling to the inner llm.BatchProvider.
func (p *Provider) GetBatchJob(ctx context.Context, jobID string) (llm.BatchJobInfo, error) {
	if p.Inner == nil {
		return llm.BatchJobInfo{}, errors.New("inner provider required")
	}
	bp, ok := p.Inner.(llm.BatchProvider)
	if !ok {
		return llm.BatchJobInfo{}, fmt.Errorf("budget: provider %s does not support batch execution", p.Inner.Name())
	}
	return bp.GetBatchJob(ctx, jobID)
}

// ReadBatchResults fetches completed batch outputs from the inner
// llm.BatchProvider and settles each record's batch-tier usage against the
// Authorizer/Ledger.
func (p *Provider) ReadBatchResults(ctx context.Context, job llm.BatchJobInfo) ([]llm.BatchResult, error) {
	if p.Inner == nil {
		return nil, errors.New("inner provider required")
	}
	bp, ok := p.Inner.(llm.BatchProvider)
	if !ok {
		return nil, fmt.Errorf("budget: provider %s does not support batch execution", p.Inner.Name())
	}
	auth := p.authorizer()
	if auth == nil {
		return nil, errors.New("budget ledger required")
	}
	results, err := bp.ReadBatchResults(ctx, job)
	if err != nil {
		return nil, err
	}

	p.batchMu.Lock()
	res, hasRes := p.batchJobs[job.JobID]
	if hasRes {
		delete(p.batchJobs, job.JobID)
	}
	p.batchMu.Unlock()

	if !hasRes {
		return results, nil
	}

	taskID := TaskIDFromContext(ctx)
	if taskID == "" {
		taskID = p.TaskID
	}

	settledIDs := make(map[uint64]bool, len(results))
	var settleErr error
	for i := range results {
		r := &results[i]
		attemptID, found := res.records[r.RecordID]
		if !found {
			continue
		}
		if r.Error != "" {
			settleErr = errors.Join(settleErr, auth.Retain(ctx, RetainRequest{
				AttemptID:    attemptID,
				Provider:     p.Inner.Name(),
				Model:        res.model,
				ServiceTier:  llm.ServiceTierBatch,
				BoundNanoUSD: -1,
			}))
			settledIDs[attemptID] = true
			continue
		}
		if r.Response.Usage.ServiceTier == llm.ServiceTierDefault {
			r.Response.Usage.ServiceTier = llm.ServiceTierBatch
		}
		charge := int64(-1)
		if res.hasPrices {
			var cerr error
			charge, cerr = res.prices.Charge(r.Response.Usage)
			if cerr != nil {
				settleErr = errors.Join(settleErr, fmt.Errorf("budget: batch record %q: %w", r.RecordID, cerr),
					auth.Retain(ctx, RetainRequest{
						AttemptID:    attemptID,
						Provider:     p.Inner.Name(),
						Model:        res.model,
						ServiceTier:  llm.ServiceTierBatch,
						BoundNanoUSD: -1,
					}))
				settledIDs[attemptID] = true
				continue
			}
		}
		settled, serr := auth.Settle(ctx, SettleRequest{
			AttemptID:     attemptID,
			Provider:      p.Inner.Name(),
			Model:         res.model,
			ServiceTier:   r.Response.Usage.ServiceTier,
			Usage:         r.Response.Usage,
			ChargeNanoUSD: charge,
		})
		if serr != nil {
			settleErr = errors.Join(settleErr, serr)
		} else {
			r.Response.Usage.SettledCostNanoUSD = settled
			r.Response.Usage.PricingSource = PricingSourceManviBudget
			if taskID != "" && r.Response.Usage.TaskID == "" {
				r.Response.Usage.TaskID = taskID
			}
		}
		settledIDs[attemptID] = true
	}

	for _, id := range res.order {
		if !settledIDs[id] {
			settleErr = errors.Join(settleErr, auth.Retain(ctx, RetainRequest{
				AttemptID:    id,
				Provider:     p.Inner.Name(),
				Model:        res.model,
				ServiceTier:  llm.ServiceTierBatch,
				BoundNanoUSD: -1,
			}))
		}
	}
	return results, settleErr
}

type budgetStream struct {
	ctx         context.Context
	inner       llm.Stream
	provider    string
	model       string
	serviceTier llm.ServiceTier
	prices      Prices
	hasPrices   bool
	outputBound int
	searches    int
	ledger      *Ledger
	auth        Authorizer
	id          uint64
	taskID      string

	once sync.Once
	err  error
}

func (s *budgetStream) authorizer() Authorizer {
	if s.auth != nil {
		return s.auth
	}
	if s.ledger != nil {
		return s.ledger
	}
	return nil
}

func (s *budgetStream) hasLocalPrices() bool {
	return s.hasPrices || s.prices.Input > 0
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
		auth := s.authorizer()
		if auth == nil {
			s.err = errors.New("budget ledger required")
			return
		}
		if usage == nil {
			bound, partial := s.partialBound()
			s.err = auth.Retain(s.ctx, RetainRequest{
				AttemptID:    s.id,
				Provider:     s.provider,
				Model:        s.model,
				ServiceTier:  s.serviceTier,
				BoundNanoUSD: bound,
				PartialUsage: partial,
				OutputTokens: s.outputBound,
				MaxSearches:  s.searches,
			})
			return
		}
		if s.serviceTier != llm.ServiceTierDefault && usage.ServiceTier == llm.ServiceTierDefault {
			usage.ServiceTier = s.serviceTier
		}
		charge := int64(-1)
		if s.hasLocalPrices() {
			var err error
			charge, err = s.prices.Charge(*usage)
			if err != nil {
				s.err = errors.Join(
					fmt.Errorf("%w; its reservation is kept", err),
					auth.Retain(s.ctx, RetainRequest{
						AttemptID:    s.id,
						Provider:     s.provider,
						Model:        s.model,
						ServiceTier:  s.serviceTier,
						BoundNanoUSD: -1,
					}),
				)
				return
			}
		}
		settled, err := auth.Settle(s.ctx, SettleRequest{
			AttemptID:     s.id,
			Provider:      s.provider,
			Model:         s.model,
			ServiceTier:   usage.ServiceTier,
			Usage:         *usage,
			ChargeNanoUSD: charge,
		})
		s.err = err
		if err == nil {
			usage.SettledCostNanoUSD = settled
			usage.PricingSource = PricingSourceManviBudget
			if s.taskID != "" && usage.TaskID == "" {
				usage.TaskID = s.taskID
			}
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
// reported before it ended, or returns (-1, nil) to keep the full reservation
// when the stream reported none.
func (s *budgetStream) partialBound() (int64, *llm.Usage) {
	u, ok := s.UsageSoFar()
	if !ok {
		return -1, nil
	}
	if s.serviceTier != llm.ServiceTierDefault && u.ServiceTier == llm.ServiceTierDefault {
		u.ServiceTier = s.serviceTier
	}
	if !s.hasLocalPrices() {
		return -1, &u
	}
	bound, err := s.prices.Bound(u, s.outputBound)
	if err != nil {
		return -1, &u
	}
	// Searches billed before the stream ended are not in the usage seen so far.
	extra, err := s.prices.SearchSurcharge(s.searches)
	if err != nil {
		return -1, &u
	}
	return bound + extra, &u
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
