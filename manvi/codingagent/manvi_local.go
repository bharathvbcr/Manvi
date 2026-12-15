package codingagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const (
	defaultManviMaxSteps    = 32
	defaultManviScanTimeout = 2 * time.Second
)

// ManviSession runs Manvi's native agent.Loop against a locally discovered LLM
// server (via local.Scan and capability probing) while conforming to the
// serve.ManagedSession contract.
type ManviSession struct {
	mu        sync.Mutex
	options   Options
	ctx       context.Context
	cancel    context.CancelFunc
	provider  llm.Provider
	model     string
	baseURL   string
	bus       *bus.Bus
	log       *session.Log
	loop      *agent.Loop
	effective Effective
	ready     bool
	started   bool
	finished  bool
	turnSeq   int
	turns     int
	last      string
	halted    bool
	closed    atomic.Bool
	events    chan Event
	done      chan struct{}
	closeOnce sync.Once
	turnWG    sync.WaitGroup
}

// StartManvi creates an uninitialized local-LLM managed session backed by
// Manvi's native agent.Loop. Discovery and capability probing happen during
// Initialize so Prepare can validate options before network I/O.
func StartManvi(ctx context.Context, options Options) (*ManviSession, error) {
	return newManviSession(ctx, options, nil, "")
}

// StartManviWithProvider creates a ManviSession pinned to an explicit
// llm.Provider and model (primarily for deterministic testing or host-injected
// local providers).
func StartManviWithProvider(ctx context.Context, options Options, provider llm.Provider, model string) (*ManviSession, error) {
	if provider == nil {
		return nil, beforeStart(errors.New("manvi managed session requires a provider"))
	}
	return newManviSession(ctx, options, provider, model)
}

func newManviSession(parent context.Context, options Options, provider llm.Provider, model string) (*ManviSession, error) {
	if err := parent.Err(); err != nil {
		return nil, beforeStart(err)
	}
	cwd := strings.TrimSpace(options.Cwd)
	if cwd == "" {
		return nil, beforeStart(errors.New("manvi managed session requires cwd"))
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve cwd: %w", err))
	}
	if options.Mode == "bypass" && !options.AcknowledgeBypass {
		return nil, beforeStart(errors.New("bypass mode requires explicit acknowledgement"))
	}
	if options.Mode != "" && options.Mode != "bypass" && options.AcknowledgeBypass {
		return nil, beforeStart(errors.New("only bypass mode takes an acknowledgement"))
	}
	mode := options.Mode
	if mode == "" {
		mode = "ask"
	}
	switch mode {
	case "inspect", "ask", "edit", "auto_review", "preapproved", "bypass":
	default:
		return nil, beforeStart(fmt.Errorf("unsupported permission mode %q for manvi", mode))
	}
	options.Cwd = absCwd
	options.Mode = mode
	if model == "" {
		model = strings.TrimSpace(options.Model)
	}

	ctx, cancel := context.WithCancel(parent)
	return &ManviSession{
		options:  options,
		ctx:      ctx,
		cancel:   cancel,
		provider: provider,
		model:    model,
		baseURL:  strings.TrimSpace(options.BaseURL),
		events:   make(chan Event, 128),
		done:     make(chan struct{}),
	}, nil
}

func (m *ManviSession) PID() int { return os.Getpid() }

func (m *ManviSession) Done() <-chan struct{} { return m.done }

func (m *ManviSession) Effective() Effective {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.effective.clone()
}

func (m *ManviSession) Initialize(ctx context.Context) error {
	m.mu.Lock()
	if m.ready {
		m.mu.Unlock()
		return nil
	}
	if m.closed.Load() {
		m.mu.Unlock()
		return ErrSessionClosed
	}
	provider := m.provider
	model := m.model
	baseURL := m.baseURL
	opts := m.options
	m.mu.Unlock()

	if provider == nil {
		discovered, resolvedModel, resolvedURL, err := discoverLocalProvider(ctx, baseURL, model)
		if err != nil {
			return err
		}
		provider = discovered
		model = resolvedModel
		baseURL = resolvedURL
	}
	if model == "" {
		model = "local-default"
	}

	b := bus.New()
	log := session.NewLog()

	obs := &manviObservingProvider{
		inner: provider,
		emit:  m.emitEvent,
	}

	maxSteps := opts.MaxTurns
	if maxSteps <= 0 {
		maxSteps = defaultManviMaxSteps
	}
	loop, err := agent.NewLoopContext(ctx, agent.Config{
		Provider:       obs,
		Model:          model,
		MaxSteps:       maxSteps,
		ReadOnly:       opts.Mode == "inspect",
		EndOfTurnCheck: false,
		RepoPath:       opts.Cwd,
		SystemPrompt:   "You are Manvi running a managed local coding session inside Waylode.",
	}, b, log, nil)
	if err != nil {
		return fmt.Errorf("manvi agent loop: %w", err)
	}

	threadID := fmt.Sprintf("manvi-local-%d", time.Now().UnixNano())
	eff := Effective{
		ProviderUserAgent: "manvi-local",
		Cwd:               opts.Cwd,
		ApprovalPolicy:    opts.Mode,
		ApprovalsReviewer: "manvi",
		Sandbox: Sandbox{
			Type:          "host-policy",
			NetworkAccess: false,
			WritableRoots: []string{opts.Cwd},
		},
		Model:         model,
		ModelProvider: provider.Name(),
	}
	eff.Thread.ID = threadID
	eff.Thread.Cwd = opts.Cwd
	eff.Thread.Ephemeral = false

	m.mu.Lock()
	m.provider = provider
	m.model = model
	m.baseURL = baseURL
	m.bus = b
	m.log = log
	m.loop = loop
	m.effective = eff
	m.ready = true
	m.mu.Unlock()
	return nil
}

func discoverLocalProvider(ctx context.Context, baseURL, wantedModel string) (llm.Provider, string, string, error) {
	scanOpts := local.ScanOptions{
		Timeout:      defaultManviScanTimeout,
		Capabilities: true,
	}
	if baseURL != "" {
		scanOpts.Endpoints = []local.Endpoint{{BaseURL: baseURL, Named: true}}
	}
	servers := local.Scan(ctx, scanOpts)
	var chosenURL, chosenModel string
	for _, srv := range servers {
		for _, mdl := range srv.Models {
			if wantedModel != "" && mdl.ID != wantedModel {
				continue
			}
			if !mdl.Usable() {
				continue
			}
			chosenURL = srv.BaseURL
			chosenModel = mdl.ID
			break
		}
		if chosenModel != "" {
			break
		}
	}
	if chosenURL == "" && baseURL != "" && wantedModel != "" {
		chosenURL = baseURL
		chosenModel = wantedModel
	}
	if chosenURL == "" || chosenModel == "" {
		return nil, "", "", errors.New("no runnable local LLM server or usable model found via local.scan; start Ollama, vLLM, LM Studio, or llama.cpp and retry")
	}

	adapter := local.New(local.Config{
		BaseURL:       chosenURL,
		SupportsTools: true,
	}, func() (credentials.Secret, error) {
		return credentials.Secret{}, nil
	})
	// Run capability probe (Dimensions) so context window and tool capabilities
	// are populated before the first turn.
	_ = adapter.Dimensions(ctx, chosenModel)
	return adapter, chosenModel, chosenURL, nil
}

func (m *ManviSession) StartTurn(ctx context.Context, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed.Load() {
		m.mu.Unlock()
		return ErrSessionClosed
	}
	if !m.ready || m.loop == nil {
		m.mu.Unlock()
		return errors.New("manvi session is not initialized")
	}
	if m.started {
		m.mu.Unlock()
		return errors.New("manvi session already started its first turn")
	}
	m.started = true
	m.finished = false
	m.turns = 1
	m.turnSeq++
	turnID := fmt.Sprintf("turn-%d", m.turnSeq)
	loop := m.loop
	m.mu.Unlock()

	m.launchTurn(loop, turnID, prompt)
	return nil
}

func (m *ManviSession) ContinueTurn(ctx context.Context, message string) error {
	m.mu.Lock()
	if m.closed.Load() || m.ctx.Err() != nil {
		m.mu.Unlock()
		return RefuseContinue(ErrSessionClosed)
	}
	switch {
	case m.halted:
		m.mu.Unlock()
		return RefuseContinue(ErrContinuationHalted)
	case ctx.Err() != nil:
		m.mu.Unlock()
		return RefuseContinue(ctx.Err())
	case strings.TrimSpace(message) == "" || len(message) > MaxContinueMessageBytes || !utf8.ValidString(message) || strings.ContainsRune(message, 0):
		m.mu.Unlock()
		return RefuseContinue(ErrContinueMessage)
	case !m.ready || !m.started:
		m.mu.Unlock()
		return RefuseContinue(ErrNoCompletedTurn)
	case !m.finished:
		m.mu.Unlock()
		return RefuseContinue(ErrTurnInFlight)
	case m.last != "completed":
		m.mu.Unlock()
		return RefuseContinue(ErrNoCompletedTurn)
	case m.turns >= 1+MaxContinuations:
		m.mu.Unlock()
		return RefuseContinue(ErrContinueLimit)
	}
	m.finished = false
	m.turns++
	m.turnSeq++
	turnID := fmt.Sprintf("turn-%d", m.turnSeq)
	loop := m.loop
	m.mu.Unlock()

	m.launchTurn(loop, turnID, message)
	return nil
}

func (m *ManviSession) launchTurn(loop *agent.Loop, turnID, prompt string) {
	m.turnWG.Add(1)
	go func() {
		defer m.turnWG.Done()
		m.emitEvent(Event{TurnID: turnID})

		msg := llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: prompt}},
		}
		out, err := loop.Run(m.ctx, msg)
		status := "completed"
		truncated := false
		if err != nil {
			if errors.Is(err, context.Canceled) {
				status = "interrupted"
			} else {
				status = "failed"
			}
		} else if out.StopReason == llm.StopMaxTokens || (out.Steps >= defaultManviMaxSteps && out.StopReason != llm.StopEndTurn) {
			truncated = true
		}

		m.mu.Lock()
		m.finished = true
		m.last = status
		m.mu.Unlock()

		m.emitEvent(Event{
			TurnID:           turnID,
			Status:           status,
			TruncatedBySteps: truncated,
		})
	}()
}

func (m *ManviSession) emitEvent(ev Event) {
	if m.closed.Load() {
		return
	}
	select {
	case m.events <- ev:
	case <-m.done:
	case <-m.ctx.Done():
	}
}

func (m *ManviSession) Next(ctx context.Context) (Event, error) {
	select {
	case ev, ok := <-m.events:
		if !ok {
			return neutraliseEvent(Event{}), io.EOF
		}
		return neutraliseEvent(ev), nil
	case <-ctx.Done():
		return neutraliseEvent(Event{}), ctx.Err()
	case <-m.done:
		select {
		case ev, ok := <-m.events:
			if ok {
				return neutraliseEvent(ev), nil
			}
		default:
		}
		return neutraliseEvent(Event{}), io.EOF
	}
}

func (m *ManviSession) ValidateResponse(_ Request, _ Response) error {
	return errors.New("manvi local session has no pending callback")
}

func (m *ManviSession) Respond(_ context.Context, _ Request, _ Response) error {
	return errors.New("manvi local session has no pending callback")
}

func (m *ManviSession) Close() (Exit, error) {
	m.closeOnce.Do(func() {
		m.closed.Store(true)
		m.cancel()
		m.turnWG.Wait()
		close(m.done)
	})
	return Exit{Reaped: true, Code: 0}, nil
}

type manviObservingProvider struct {
	inner llm.Provider
	emit  func(Event)
}

func (p *manviObservingProvider) Name() string { return p.inner.Name() }

var (
	_ llm.ContextCapabilityProvider  = (*manviObservingProvider)(nil)
	_ llm.ContextTextOnlyToolHistory = (*manviObservingProvider)(nil)
)

func (p *manviObservingProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}

func (p *manviObservingProvider) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	return llm.CapabilityFor(ctx, p.inner, model)
}

// RequiresTextOnlyToolHistory forwards llm.TextOnlyToolHistory to the wrapped
// provider: a completion-only local model needs its tool history lowered to
// text, and the openaicompat text-fallback wire refuses native tool blocks.
func (p *manviObservingProvider) RequiresTextOnlyToolHistory(model string) bool {
	return llm.RequiresTextOnlyToolHistory(p.inner, model)
}

// RequiresTextOnlyToolHistoryContext forwards llm.ContextTextOnlyToolHistory
// to the wrapped provider.
func (p *manviObservingProvider) RequiresTextOnlyToolHistoryContext(ctx context.Context, model string) bool {
	return llm.RequiresTextOnlyToolHistoryContext(ctx, p.inner, model)
}

// ProbeRuntimeContext forwards llm.RuntimeContextProber to the wrapped
// provider, so the loop sees the local server's active context window.
func (p *manviObservingProvider) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if prober, ok := p.inner.(llm.RuntimeContextProber); ok {
		return prober.ProbeRuntimeContext(ctx, model)
	}
	return 0, false
}

func (p *manviObservingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s, err := p.inner.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return &manviObservingStream{inner: s, emit: p.emit}, nil
}

type manviObservingStream struct {
	inner llm.Stream
	emit  func(Event)
}

func (s *manviObservingStream) Next() (llm.Chunk, error) {
	chunk, err := s.inner.Next()
	if err != nil {
		return chunk, err
	}
	if chunk.Text != "" {
		s.emit(Event{Text: chunk.Text})
	}
	return chunk, nil
}

func (s *manviObservingStream) Response() (llm.Response, error) { return s.inner.Response() }
func (s *manviObservingStream) Close() error                    { return s.inner.Close() }
