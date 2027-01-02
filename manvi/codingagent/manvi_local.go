package codingagent

import (
	"context"
	"encoding/json"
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
	"github.com/bharathvbcr/Manvi/manvi/internal/childgroup"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const (
	defaultManviMaxSteps    = 32
	defaultManviScanTimeout = 2 * time.Second
)

type manviRPCReply struct {
	result json.RawMessage
	err    error
}

// ManviSession runs Manvi's native agent.Loop against a locally discovered LLM
// server (via local.Scan and capability probing) while conforming to the
// serve.ManagedSession contract. When started via StartManvi, the loop runs in
// an isolated child worker process with its own OS process group; when started
// via StartManviWithProvider, it runs in-process for deterministic unit tests.
type ManviSession struct {
	mu        sync.Mutex
	options   Options
	ctx       context.Context
	cancel    context.CancelFunc
	wire      *connection // non-nil for isolated worker subprocess mode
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
	closeExit Exit
	closeErr  error
	turnWG    sync.WaitGroup

	rpcMu      sync.Mutex
	pendingRPC map[string]chan manviRPCReply
	readErr    error
	readerDone chan struct{}
}

// StartManvi spawns an isolated local-LLM worker subprocess backed by Manvi's
// native agent.Loop in its own process group. Discovery and capability probing
// happen inside the worker during Initialize so Prepare can validate options
// and record the worker's real PGID before network I/O.
func StartManvi(ctx context.Context, options Options) (*ManviSession, error) {
	opts, model, err := validateManviOptions(ctx, options, "")
	if err != nil {
		return nil, beforeStart(err)
	}
	// The worker is this harness binary re-executed, and the host resolves
	// which binary that is (serve passes the path of its own running binary). Nothing here
	// guesses: a PATH lookup could start a different manvi than the one that
	// validated the run, so an empty or relative Program is refused.
	program := strings.TrimSpace(opts.Program)
	if program == "" || !filepath.IsAbs(program) {
		return nil, beforeStart(fmt.Errorf("manvi managed session requires the absolute path of the manvi executable as Options.Program, got %q", program))
	}
	wire, err := startConnectionWithExtraEnvHooksAndContainment(ctx, program, []string{manviWorkerSubcommand}, opts.Cwd, opts.ExtraEnv, opts.GitHooksPath, opts.BindParentDeath, validateManviWorkerFrame)
	if err != nil {
		return nil, err
	}
	sctx, cancel := context.WithCancel(ctx)
	m := &ManviSession{
		options:    opts,
		ctx:        sctx,
		cancel:     cancel,
		wire:       wire,
		model:      model,
		baseURL:    strings.TrimSpace(opts.BaseURL),
		events:     make(chan Event, 128),
		done:       wire.done,
		pendingRPC: make(map[string]chan manviRPCReply),
		readerDone: make(chan struct{}),
	}
	go m.readWorker()
	return m, nil
}

// StartManviWithProvider creates an in-process ManviSession pinned to an
// explicit llm.Provider and model (primarily for deterministic testing or
// host-injected local providers without requiring a compiled worker binary).
func StartManviWithProvider(ctx context.Context, options Options, provider llm.Provider, model string) (*ManviSession, error) {
	if provider == nil {
		return nil, beforeStart(errors.New("manvi managed session requires a provider"))
	}
	return newManviSession(ctx, options, provider, model)
}

func validateManviOptions(parent context.Context, options Options, model string) (Options, string, error) {
	if err := parent.Err(); err != nil {
		return Options{}, "", err
	}
	cwd := strings.TrimSpace(options.Cwd)
	if cwd == "" {
		return Options{}, "", errors.New("manvi managed session requires cwd")
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return Options{}, "", fmt.Errorf("resolve cwd: %w", err)
	}
	if options.Mode == "bypass" && !options.AcknowledgeBypass {
		return Options{}, "", errors.New("bypass mode requires explicit acknowledgement")
	}
	if options.Mode != "" && options.Mode != "bypass" && options.AcknowledgeBypass {
		return Options{}, "", errors.New("only bypass mode takes an acknowledgement")
	}
	mode := options.Mode
	if mode == "" {
		mode = "ask"
	}
	switch mode {
	case "inspect", "ask", "edit", "auto_review", "preapproved", "bypass":
	default:
		return Options{}, "", fmt.Errorf("unsupported permission mode %q for manvi", mode)
	}
	options.Cwd = absCwd
	options.Mode = mode
	if model == "" {
		model = strings.TrimSpace(options.Model)
	}
	return options, model, nil
}

func newManviSession(parent context.Context, options Options, provider llm.Provider, model string) (*ManviSession, error) {
	opts, resolvedModel, err := validateManviOptions(parent, options, model)
	if err != nil {
		return nil, beforeStart(err)
	}
	ctx, cancel := context.WithCancel(parent)
	return &ManviSession{
		options:  opts,
		ctx:      ctx,
		cancel:   cancel,
		provider: provider,
		model:    resolvedModel,
		baseURL:  strings.TrimSpace(opts.BaseURL),
		events:   make(chan Event, 128),
		done:     make(chan struct{}),
	}, nil
}

func (m *ManviSession) PID() int {
	if m.wire != nil {
		return m.wire.pid
	}
	return os.Getpid()
}

func (m *ManviSession) Done() <-chan struct{} {
	if m.wire != nil {
		return m.wire.done
	}
	return m.done
}

func (m *ManviSession) Effective() Effective {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.effective.clone()
}

// SetModel updates the active local model on an initialized ManviSession so the
// next turn runs against the newly selected model without restarting the thread.
func (m *ManviSession) SetModel(ctx context.Context, model string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", errors.New("manvi session model must be non-empty")
	}

	m.mu.Lock()
	if m.closed.Load() || m.ctx.Err() != nil {
		m.mu.Unlock()
		return "", ErrSessionClosed
	}
	if !m.ready || (m.wire == nil && m.loop == nil) {
		m.mu.Unlock()
		return "", errors.New("manvi session is not initialized")
	}
	if m.started && !m.finished {
		m.mu.Unlock()
		return "", ErrTurnInFlight
	}
	wire := m.wire
	if wire == nil {
		m.model = model
		m.effective.Model = model
		m.loop.SetModel(model)
		m.mu.Unlock()
		return model, nil
	}
	m.mu.Unlock()

	raw, err := m.callWorker(ctx, manviMethodSetModel, manviWorkerSetModelParams{Model: model})
	if err != nil {
		return "", err
	}
	var res manviWorkerSetModelResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode manvi worker set_model result: %w", err)
	}
	applied := strings.TrimSpace(res.Model)
	if applied == "" {
		applied = model
	}
	m.mu.Lock()
	m.model = applied
	if res.Effective.Model != "" {
		m.effective = res.Effective
	} else {
		m.effective.Model = applied
	}
	m.mu.Unlock()
	return applied, nil
}

func (m *ManviSession) callWorker(ctx context.Context, method string, params any) (json.RawMessage, error) {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := m.wire.nextID()
	idKey := string(id)
	replyCh := make(chan manviRPCReply, 1)

	m.rpcMu.Lock()
	if m.readErr != nil {
		err := m.readErr
		m.rpcMu.Unlock()
		return nil, err
	}
	m.pendingRPC[idKey] = replyCh
	m.rpcMu.Unlock()

	cleanup := func() {
		m.rpcMu.Lock()
		delete(m.pendingRPC, idKey)
		m.rpcMu.Unlock()
	}

	if err := m.wire.send(ctx, packet{
		ID:     id,
		Method: method,
		Params: rawParams,
	}); err != nil {
		cleanup()
		return nil, err
	}

	select {
	case reply := <-replyCh:
		return reply.result, reply.err
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-m.readerDone:
		cleanup()
		select {
		case reply := <-replyCh:
			return reply.result, reply.err
		default:
		}
		if err := m.readerErr(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
}

func (m *ManviSession) readWorker() {
	defer close(m.readerDone)
	defer close(m.events)

	var finalErr error
	for {
		p, err := m.wire.receive(m.ctx)
		if err != nil {
			finalErr = err
			break
		}
		if len(p.ID) > 0 && p.Method == "" {
			idKey := string(p.ID)
			m.rpcMu.Lock()
			ch := m.pendingRPC[idKey]
			delete(m.pendingRPC, idKey)
			m.rpcMu.Unlock()
			if ch != nil {
				if len(p.Error) > 0 {
					var rpcErr manviWorkerError
					if uErr := json.Unmarshal(p.Error, &rpcErr); uErr == nil && rpcErr.Message != "" {
						ch <- manviRPCReply{err: errors.New(rpcErr.Message)}
					} else {
						ch <- manviRPCReply{err: fmt.Errorf("manvi worker error: %s", string(p.Error))}
					}
				} else {
					ch <- manviRPCReply{result: p.Result}
				}
			}
			continue
		}
		switch p.Method {
		case manviMethodEvent:
			var evParams manviWorkerEventParams
			if uErr := json.Unmarshal(p.Params, &evParams); uErr != nil {
				continue
			}
			if evParams.Status != "" {
				m.mu.Lock()
				m.finished = true
				m.last = evParams.Status
				m.mu.Unlock()
			}
			m.emitEvent(Event{
				TurnID:           evParams.TurnID,
				Text:             evParams.Text,
				Status:           evParams.Status,
				Tools:            evParams.Tools,
				CostUSD:          evParams.CostUSD,
				TruncatedBySteps: evParams.TruncatedBySteps,
			})
		case manviMethodRegisterPGID:
			var pg manviWorkerPGIDParams
			if json.Unmarshal(p.Params, &pg) == nil && pg.PGID > 0 && m.options.OnChildPGID != nil {
				m.options.OnChildPGID(pg.PGID, true)
			}
		case manviMethodUnregisterPGID:
			var pg manviWorkerPGIDParams
			if json.Unmarshal(p.Params, &pg) == nil && pg.PGID > 0 && m.options.OnChildPGID != nil {
				m.options.OnChildPGID(pg.PGID, false)
			}
		}
	}

	if finalErr == nil {
		finalErr = io.EOF
	}
	m.rpcMu.Lock()
	m.readErr = finalErr
	for k, ch := range m.pendingRPC {
		ch <- manviRPCReply{err: finalErr}
		delete(m.pendingRPC, k)
	}
	m.rpcMu.Unlock()
}

func (m *ManviSession) readerErr() error {
	m.rpcMu.Lock()
	defer m.rpcMu.Unlock()
	if m.readErr != nil {
		return m.readErr
	}
	return io.EOF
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
	wire := m.wire
	provider := m.provider
	model := m.model
	baseURL := m.baseURL
	opts := m.options
	m.mu.Unlock()

	if wire != nil {
		raw, err := m.callWorker(ctx, manviMethodInitialize, manviWorkerInitParamsFor(opts, model, baseURL))
		if err != nil {
			return err
		}
		var res manviWorkerInitResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return fmt.Errorf("decode manvi worker initialize result: %w", err)
		}
		m.mu.Lock()
		m.effective = res.Effective
		m.ready = true
		m.mu.Unlock()
		return nil
	}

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

	loop, err := agent.NewLoopContext(ctx, manviLoopConfig(opts, obs, model), b, log, nil)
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

// manviLoopConfig is the one place a managed native session's agent loop is
// configured. The in-process session and the isolated worker both reach it
// through Initialize, so the worker cannot drift from the in-process loop: the
// only inputs are the options the worker receives in its initialize request
// (manviWorkerInitParamsFor) and the provider.
func manviLoopConfig(opts Options, provider llm.Provider, model string) agent.Config {
	maxSteps := opts.MaxTurns
	if maxSteps <= 0 {
		maxSteps = defaultManviMaxSteps
	}
	return agent.Config{
		Provider:       provider,
		Model:          model,
		MaxSteps:       maxSteps,
		ReadOnly:       opts.Mode == "inspect",
		EndOfTurnCheck: false,
		RepoPath:       opts.Cwd,
		SystemPrompt:   "You are Manvi running a managed local coding session inside Waylode.",
	}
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
	if !m.ready || (m.wire == nil && m.loop == nil) {
		m.mu.Unlock()
		return errors.New("manvi session is not initialized")
	}
	if m.started {
		m.mu.Unlock()
		return errors.New("manvi session already started its first turn")
	}
	wire := m.wire
	m.started = true
	m.finished = false
	m.turns = 1
	m.turnSeq++
	turnID := fmt.Sprintf("turn-%d", m.turnSeq)
	loop := m.loop
	m.mu.Unlock()

	if wire != nil {
		_, err := m.callWorker(ctx, manviMethodTurnStart, manviWorkerStartTurnParams{Prompt: prompt})
		return err
	}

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
	wire := m.wire
	m.finished = false
	m.turns++
	m.turnSeq++
	turnID := fmt.Sprintf("turn-%d", m.turnSeq)
	loop := m.loop
	m.mu.Unlock()

	if wire != nil {
		_, err := m.callWorker(ctx, manviMethodTurnContinue, manviWorkerContinueTurnParams{Message: message})
		return err
	}

	m.launchTurn(loop, turnID, message)
	return nil
}

func (m *ManviSession) launchTurn(loop *agent.Loop, turnID, prompt string) {
	m.turnWG.Add(1)
	go func() {
		defer m.turnWG.Done()
		m.emitEvent(Event{TurnID: turnID})

		turnCtx := m.ctx
		if m.options.OnChildPGID != nil {
			cb := m.options.OnChildPGID
			turnCtx = childgroup.With(turnCtx,
				func(pgid int) { cb(pgid, true) },
				func(pgid int) { cb(pgid, false) },
			)
		}

		msg := llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: prompt}},
		}
		out, err := loop.Run(turnCtx, msg)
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
	if m.wire != nil {
		select {
		case ev, ok := <-m.events:
			if !ok {
				if m.closed.Load() {
					return neutraliseEvent(Event{}), io.EOF
				}
				return neutraliseEvent(Event{}), m.readerErr()
			}
			return neutraliseEvent(ev), nil
		case <-ctx.Done():
			return neutraliseEvent(Event{}), ctx.Err()
		}
	}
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
		if m.wire != nil {
			m.closeExit, m.closeErr = m.wire.close()
			<-m.readerDone
			return
		}
		m.turnWG.Wait()
		close(m.done)
		m.closeExit = Exit{Reaped: true, Code: 0}
	})
	return m.closeExit, m.closeErr
}

type manviObservingProvider struct {
	inner llm.Provider
	emit  func(Event)
}

func (p *manviObservingProvider) Name() string { return p.inner.Name() }

var (
	_ llm.ContextCapabilityProvider  = (*manviObservingProvider)(nil)
	_ llm.TextOnlyToolHistory        = (*manviObservingProvider)(nil)
	_ llm.RequestTextOnlyToolHistory = (*manviObservingProvider)(nil)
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
func (p *manviObservingProvider) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	return llm.RequiresTextOnlyToolHistory(ctx, p.inner, model)
}

// RequiresTextOnlyToolHistoryForRequest forwards llm.RequestTextOnlyToolHistory
// to the wrapped provider so request-scoped history lowering matches the inner
// adapter's wire tool mode.
func (p *manviObservingProvider) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	if p == nil {
		return false
	}
	return llm.RequiresTextOnlyToolHistoryForRequest(ctx, p.inner, req)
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
