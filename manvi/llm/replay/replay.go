// Package replay is a deterministic provider that plays back recorded
// fixtures.
//
// It is built before the real adapters on purpose. Everything above the
// provider seam — the turn driver, the tool pipeline, the policy gate, fan-out
// — is then testable offline, for free, and with byte-identical results run to
// run. A harness whose loop can only be exercised by spending tokens is a
// harness whose loop is under-tested.
//
// The fixture format is deliberately plain JSON so a real session can be
// recorded into one and replayed as a regression test.
package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Turn is one recorded model response.
type Turn struct {
	// Request is optional for legacy fixtures. Strict fixtures require it and
	// compare the complete serialized request before consuming this turn.
	Request *llm.Request `json:"request,omitempty"`
	// Chunks are streamed in order before the response settles.
	Chunks []llm.Chunk `json:"chunks"`
	// Message is the settled assistant message.
	Message llm.Message `json:"message"`
	// StopReason and Usage complete the response.
	StopReason llm.StopReason `json:"stop_reason"`
	Usage      llm.Usage      `json:"usage"`
	// MaxTokensApplied replays the output bound the recorded request carried,
	// so a captured truncation replays as one. Without it every replayed turn
	// looks unbounded and the loop's cap check cannot be exercised.
	MaxTokensApplied int `json:"max_tokens_applied,omitempty"`
	// Malformed replays tool calls an adapter could not reconstruct, so the
	// loop's recovery path is exercised by the same mechanism as success.
	Malformed []llm.MalformedCall `json:"malformed,omitempty"`
	// Decoding replays adapter compensations.
	Decoding llm.DecodingReport `json:"decoding,omitempty"`
	// Err, when set, makes this turn fail instead of returning — so error
	// handling in the loop is exercised by the same mechanism as success.
	Err string `json:"error,omitempty"`
}

// Fixture is a recorded session.
type Fixture struct {
	StrictRequests bool             `json:"strict_requests,omitempty"`
	Provider       string           `json:"provider"`
	Capabilities   []llm.Capability `json:"capabilities"`
	Turns          []Turn           `json:"turns"`
}

// Provider replays a fixture.
type Provider struct {
	mu      sync.Mutex
	fixture Fixture
	cursor  int
	// Requests records what the loop actually asked for, which is usually the
	// thing under test.
	requests []llm.Request
	initErr  error
}

// New returns a replay provider over a fixture.
func New(fixture Fixture) *Provider {
	if fixture.Provider == "" {
		fixture.Provider = "replay"
	}
	copied, err := clone(fixture)
	return &Provider{fixture: copied, initErr: err}
}

// Decode builds a provider from fixture bytes. Callers that embed a fixture in
// their binary use this so a shipped executable does not depend on a source
// tree still being present at the path it was compiled from.
func Decode(raw []byte, source string) (*Provider, error) {
	if source == "" {
		source = "fixture"
	}
	var fixture Fixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		return nil, fmt.Errorf("replay: %s: %w", source, err)
	}
	return New(fixture), nil
}

// Load reads a fixture from disk.
func Load(path string) (*Provider, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("replay: %w", err)
	}
	return Decode(raw, path)
}

// Name identifies the adapter.
func (p *Provider) Name() string { return p.fixture.Provider }

// Capability reports what the fixture declares. A model the fixture does not
// describe is unknown rather than permissively accepted — the same rule real
// adapters follow.
func (p *Provider) Capability(model string) (llm.Capability, bool) {
	for _, c := range p.fixture.Capabilities {
		if c.Model == model {
			if c.Provider == "" {
				c.Provider = p.Name()
			}
			return cloneStored(c), true
		}
	}
	return llm.Capability{}, false
}

// Requests returns every request the provider was asked to serve.
func (p *Provider) Requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneStored(p.requests)
}

// Remaining reports how many recorded turns are unplayed. A test that ends with
// turns left over usually means the loop stopped earlier than intended.
func (p *Provider) Remaining() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.fixture.Turns) - p.cursor
}

// Stream plays the next recorded turn.
func (p *Provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.initErr != nil {
		return nil, fmt.Errorf("replay: invalid fixture: %w", p.initErr)
	}
	owned, err := clone(req)
	if err != nil {
		return nil, fmt.Errorf("replay: invalid request: %w", err)
	}
	if p.cursor >= len(p.fixture.Turns) {
		// Running off the end of a fixture is an error, never an empty
		// response: a silent empty turn would look like a model that chose to
		// stop, and the test would pass for the wrong reason.
		return nil, fmt.Errorf("replay: fixture exhausted after %d turn(s); the loop asked for one more",
			len(p.fixture.Turns))
	}
	turn := p.fixture.Turns[p.cursor]
	if p.fixture.StrictRequests {
		if turn.Request == nil {
			return nil, fmt.Errorf("replay: strict turn %d has no expected request", p.cursor)
		}
		want, err := json.Marshal(turn.Request)
		if err != nil {
			return nil, fmt.Errorf("replay: expected request: %w", err)
		}
		got, err := json.Marshal(owned)
		if err != nil {
			return nil, fmt.Errorf("replay: request: %w", err)
		}
		if !bytes.Equal(want, got) {
			return nil, fmt.Errorf("replay: request does not match strict turn %d", p.cursor)
		}
	}
	p.requests = append(p.requests, owned)
	p.cursor++

	if turn.Err != "" {
		return nil, fmt.Errorf("replay: %s", turn.Err)
	}

	message := turn.Message
	if message.Role == "" {
		message.Role = llm.RoleAssistant
	}
	if message.Provenance == nil {
		message.Provenance = &llm.AssistantProvenance{Provider: p.Name(), Model: req.Model}
	}

	return &stream{
		ctx:    ctx,
		chunks: turn.Chunks,
		response: llm.Response{
			Message:          message,
			StopReason:       turn.StopReason,
			Usage:            turn.Usage,
			MaxTokensApplied: turn.MaxTokensApplied,
			Malformed:        turn.Malformed,
			Decoding:         turn.Decoding,
		},
	}, nil
}

type stream struct {
	ctx      context.Context
	chunks   []llm.Chunk
	cursor   int
	response llm.Response
	done     bool
	closed   bool
}

func (s *stream) Next() (llm.Chunk, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return llm.Chunk{}, err
		}
	}
	if s.closed {
		return llm.Chunk{}, fmt.Errorf("replay: stream is closed")
	}
	if s.cursor >= len(s.chunks) {
		s.done = true
		return llm.Chunk{}, io.EOF
	}
	chunk := s.chunks[s.cursor]
	s.cursor++
	return chunk, nil
}

func (s *stream) Response() (llm.Response, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return llm.Response{}, err
		}
	}
	if !s.done {
		return llm.Response{}, fmt.Errorf("replay: Response called before the stream was drained")
	}
	return clone(s.response)
}

func (s *stream) Close() error {
	s.closed = true
	return nil
}

// Record captures a live provider's output into a fixture, so a real session
// becomes an offline regression test. The wrapped provider is used exactly
// once per Stream call; nothing is retried or reordered.
type Record struct {
	inner   llm.Provider
	mu      sync.Mutex
	fixture Fixture
}

var (
	_ transport.AttemptGatedProvider = (*Record)(nil)
	_ budget.Pricer                  = (*Record)(nil)
	_ budget.UnbilledRejector        = (*Record)(nil)
	_ budget.MaxTokensReporter       = (*Record)(nil)
	_ budget.SearchBounder           = (*Record)(nil)
	_ llm.ReasoningReplayer          = (*Record)(nil)
	_ llm.HostedFramer               = (*Record)(nil)
	_ llm.TextOnlyToolHistory        = (*Record)(nil)
	_ llm.RequestTextOnlyToolHistory = (*Record)(nil)
	_ llm.ContextCapabilityProvider  = (*Record)(nil)
	_ llm.RuntimeContextProber       = (*Record)(nil)
	_ budget.UsageReporter           = (*recordingStream)(nil)
)

// NewRecord wraps a provider.
func NewRecord(inner llm.Provider) *Record {
	return &Record{inner: inner, fixture: Fixture{Provider: inner.Name()}}
}

func (r *Record) Name() string { return r.inner.Name() }

func (r *Record) Capability(model string) (llm.Capability, bool) {
	capability, ok := r.inner.Capability(model)
	if !ok {
		return llm.Capability{}, false
	}
	return r.recordCapability(capability), true
}

// CapabilityContext forwards llm.ContextCapabilityProvider to the inner
// provider while recording discovered capabilities identically to Capability.
func (r *Record) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	capability, ok := llm.CapabilityFor(ctx, r.inner, model)
	if !ok {
		return llm.Capability{}, false
	}
	return r.recordCapability(capability), true
}

func (r *Record) recordCapability(capability llm.Capability) llm.Capability {
	stored := cloneStored(capability)
	r.mu.Lock()
	r.fixture.Capabilities = appendUnique(r.fixture.Capabilities, stored)
	r.mu.Unlock()
	return cloneStored(stored)
}

// AttemptGateSupported forwards the inner provider's transport admission contract.
func (r *Record) AttemptGateSupported() bool {
	gated, ok := r.inner.(transport.AttemptGatedProvider)
	return ok && gated.AttemptGateSupported()
}

// PriceOf forwards the inner provider's price table.
func (r *Record) PriceOf(model string) (budget.Prices, bool) {
	pricer, ok := r.inner.(budget.Pricer)
	if !ok {
		return budget.Prices{}, false
	}
	return pricer.PriceOf(model)
}

// RejectionUnbilled forwards the inner provider's unbilled HTTP status rule.
func (r *Record) RejectionUnbilled(status int) bool {
	rejector, ok := r.inner.(budget.UnbilledRejector)
	return ok && rejector.RejectionUnbilled(status)
}

// AppliedMaxTokens forwards the inner provider's output token bound, falling
// back to req.MaxTokens or the inner capability's MaxOutputTokens without
// mutating recorded capabilities.
func (r *Record) AppliedMaxTokens(req llm.Request) int {
	if reporter, ok := r.inner.(budget.MaxTokensReporter); ok {
		return reporter.AppliedMaxTokens(req)
	}
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if capability, ok := r.inner.Capability(req.Model); ok {
		return capability.MaxOutputTokens
	}
	return 0
}

// MaxSearches forwards the inner provider's web search bound.
func (r *Record) MaxSearches(req llm.Request) int {
	if bounder, ok := r.inner.(budget.SearchBounder); ok {
		return bounder.MaxSearches(req)
	}
	return 0
}

// ReplayableOn forwards the inner provider's reasoning replay rule.
func (r *Record) ReplayableOn(fromModel, toModel string) bool {
	if replayer, ok := r.inner.(llm.ReasoningReplayer); ok {
		return replayer.ReplayableOn(fromModel, toModel)
	}
	return fromModel == toModel
}

// HostedFrame forwards what the inner provider adds to a request's system prompt
// and tools.
func (r *Record) HostedFrame(req llm.Request) string { return llm.HostedFrameOf(r.inner, req) }

// RequiresTextOnlyToolHistory forwards the inner provider's text-only tool
// history rule.
func (r *Record) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	return llm.RequiresTextOnlyToolHistory(ctx, r.inner, model)
}

// RequiresTextOnlyToolHistoryForRequest forwards the inner provider's
// request-scoped text-only tool history rule.
func (r *Record) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	if r == nil {
		return false
	}
	return llm.RequiresTextOnlyToolHistoryForRequest(ctx, r.inner, req)
}

// ProbeRuntimeContext forwards llm.RuntimeContextProber to the inner provider,
// so recording a local session never hides the server's active context window
// from the loop. An inner provider with no probe answers (0, false).
func (r *Record) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if prober, ok := r.inner.(llm.RuntimeContextProber); ok {
		return prober.ProbeRuntimeContext(ctx, model)
	}
	return 0, false
}

func (r *Record) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	owned, err := clone(req)
	if err != nil {
		return nil, err
	}
	inner, err := r.inner.Stream(ctx, req)
	if err != nil {
		if !isCanceled(ctx, err) {
			r.mu.Lock()
			r.fixture.Turns = append(r.fixture.Turns, Turn{Request: &owned, Err: err.Error()})
			r.mu.Unlock()
		}
		return nil, err
	}
	return &recordingStream{ctx: ctx, parent: r, inner: inner, turn: Turn{Request: &owned}}, nil
}

// Fixture returns what has been recorded so far.
func (r *Record) Fixture() Fixture {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneStored(r.fixture)
}

// Save writes the fixture to disk.
func (r *Record) Save(path string) error {
	encoded, err := json.MarshalIndent(r.Fixture(), "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(encoded, '\n'), 0o600)
}

type recordingStream struct {
	ctx      context.Context
	parent   *Record
	inner    llm.Stream
	turn     Turn
	recorded bool
}

func (s *recordingStream) Next() (llm.Chunk, error) {
	chunk, err := s.inner.Next()
	if err == nil {
		s.turn.Chunks = append(s.turn.Chunks, chunk)
	}
	return chunk, err
}

func (s *recordingStream) UsageSoFar() (llm.Usage, bool) {
	reporter, ok := s.inner.(budget.UsageReporter)
	if !ok {
		return llm.Usage{}, false
	}
	return reporter.UsageSoFar()
}

func (s *recordingStream) Response() (llm.Response, error) {
	resp, err := s.inner.Response()
	if err != nil {
		return resp, err
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return llm.Response{}, err
		}
	}
	s.turn.Message = resp.Message
	s.turn.StopReason = resp.StopReason
	s.turn.Usage = resp.Usage
	s.turn.MaxTokensApplied = resp.MaxTokensApplied
	s.turn.Malformed = resp.Malformed
	s.turn.Decoding = resp.Decoding
	if s.recorded {
		return resp, nil
	}
	owned, err := clone(s.turn)
	if err != nil {
		return llm.Response{}, err
	}
	s.parent.mu.Lock()
	s.parent.fixture.Turns = append(s.parent.fixture.Turns, owned)
	s.parent.mu.Unlock()
	s.recorded = true
	return resp, nil
}

func (s *recordingStream) Close() error { return s.inner.Close() }

func isCanceled(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func clone[T any](value T) (T, error) {
	var copied T
	raw, err := json.Marshal(value)
	if err != nil {
		return copied, err
	}
	err = json.Unmarshal(raw, &copied)
	return copied, err
}

// Stored values crossed clone's validation boundary before retention.
func cloneStored[T any](value T) T {
	copied, err := clone(value)
	if err != nil {
		panic(fmt.Sprintf("replay: retained value lost serialization integrity: %v", err))
	}
	return copied
}

func appendUnique(list []llm.Capability, item llm.Capability) []llm.Capability {
	for _, existing := range list {
		if existing.Model == item.Model && existing.Provider == item.Provider {
			return list
		}
	}
	return append(list, item)
}
