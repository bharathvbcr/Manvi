package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// maxLineBytes bounds one request line.
//
// bufio.Scanner would cap this anyway, at 64 KiB, and would then report the
// overflow as end-of-input — which a host reads as "the sidecar exited". The
// reader below is explicit instead: an oversized line is refused with an
// error that carries the request's id where one can be recovered, and the
// session continues — matching the rule that errors are values, not stream
// terminations.
const maxLineBytes = 8 << 20

// idHeadBytes is how much of an oversized line is kept for best-effort id
// recovery. The id of a well-formed request is in its first object fields, so
// a few kilobytes covers every host that marshals id first — and a hostile
// line costs at most this much memory rather than the whole 8 MiB.
const idHeadBytes = 4 << 10

// responseQueueSize bounds how many encoded response lines can be buffered
// waiting for the async writer goroutine before producers experience
// backpressure and eventually trigger a write-stall shutdown.
const responseQueueSize = 128

// defaultWriteStallTimeout bounds how long a stalled response consumer may
// block writing or draining before Serve cancels its context and exits cleanly.
var defaultWriteStallTimeout = 30 * time.Second

// errWriteStall is returned by Serve when the response writer cannot deliver
// output within the write-stall timeout.
var errWriteStall = errors.New("response write stalled past timeout")

// Server serves the harness's planes over one stdio pair.
type Server struct {
	// hardRules and allowNeighbors mirror the policy flags. They are fixed for
	// the process lifetime, because they are operator posture rather than
	// per-request arguments — a host that could weaken hard rules per call
	// would make the gate advisory.
	hardRules        bool
	hardRulesOrigin  string
	allowNeighbors   bool
	allowSameDir     bool
	posture          Posture
	postureTier      string
	weakenedFlags    []string
	degradedMu       sync.Mutex
	degradedChecks   []string
	activeGrantCount int
	activeGrants     func(root string) int
	// diagnostics is Options.Diagnostics; nil means os.Stderr.
	diagnostics io.Writer

	// attachMu enforces single-session attachment: two connections may never
	// attach to the same Server concurrently.
	attachMu sync.Mutex
	// defaultOut is the writer passed to New, used by Serve for stdio mode.
	defaultOut io.Writer

	// mu and out are used directly only when dispatch/writeResponse is called
	// outside Serve/Attach (unit tests). During a session, all responses flow
	// through writer's bounded channel and single writer goroutine.
	mu                sync.Mutex
	out               *bufio.Writer
	writeStallTimeout time.Duration
	writer            atomic.Pointer[respWriter]
	pool              atomic.Pointer[lanes]

	// chat holds per-conversation compaction ledgers and calibrators. It is
	// what makes compaction one-way rather than recomputed each step.
	chat sessionTable
	// probes keeps the local adapters capability.probe built, so a repeated
	// probe does not repeat its round trips. Unlike chat it is a cache: an
	// entry only ever repeats an answer the server gave, and never one older
	// than the discovery TTL. See probeAdapters.
	probes      probeAdapters
	subsystems  func(root string) policy.SubsystemMap
	graphCache  subsystemCache
	bundleState policyBundleState
	router      *Router
	configErr   error
}

// Options configures a Server.
type Options struct {
	// HardRules enforces the rungs that protect the repository and its
	// credentials. The command configures this from EffectiveHardRules; direct
	// embedders must set it explicitly. False is honoured but reported, because a
	// gate that was turned off must never look like a gate that passed.
	HardRules bool
	// HardRulesOrigin records where HardRules came from, typically the origin
	// returned by flags.EffectiveHardRules, so hello can report why hard rules
	// are on or off to detached clients.
	HardRulesOrigin string
	// AllowNeighbors mirrors policy.scope.allow_neighbors.
	AllowNeighbors bool
	// AllowSameDir mirrors policy.scope.allow_same_dir.
	//
	// Carried for the same reason AllowNeighbors is: it is operator posture,
	// not a per-request argument. It only ever matters when a host declares a
	// scope, because the same-directory rung is the neighbour rung's fallback
	// and neither runs without a task to measure against.
	AllowSameDir bool
	// Posture decides what a taskless denial means. Empty means PostureHost,
	// since a process being driven over stdio by another program is by
	// definition embedded.
	Posture Posture
	// PostureTier optionally supplies the operator's canonical harness posture
	// ("strict", "dev", or "yolo") from flags.HarnessPosture. When empty, it is
	// derived from Posture and HardRules via ResolvePostureTier.
	PostureTier string
	// WeakenedFlags names safety flags off their safest defaults (formatted as
	// KEY=VALUE (ORIGIN) matching the TUI status bar).
	WeakenedFlags []string
	// DegradedChecks seeds checks known to be unable to run at server startup.
	DegradedChecks []string
	// ActiveGrantCount seeds the active override grant count for governance
	// summaries when ActiveGrants is nil or no root is supplied.
	ActiveGrantCount int
	// ActiveGrants optionally resolves the active grant count for a repository
	// root when governance.status is queried with a root parameter.
	ActiveGrants func(root string) int
	// Subsystems resolves the repository's subsystem map (code_graph.json) for
	// policy.check.file's neighbor-scope rung. When nil, the server lazily reads
	// and caches the root's code_graph.json when present.
	Subsystems func(root string) policy.SubsystemMap
	// Modules extend or explicitly replace the operations on this server.
	// Their order is configuration order and a failed configuration prevents
	// Serve from reading or writing the protocol stream.
	Modules []Module
	// Diagnostics receives what the server reports about itself and never
	// answers on the wire: today the stack of a recovered panic. Nil means
	// os.Stderr. It must not be the protocol stream.
	Diagnostics io.Writer
	// WriteStallTimeout bounds how long a stalled response consumer may block
	// output before Serve cancels its context and exits. Zero uses
	// defaultWriteStallTimeout.
	WriteStallTimeout time.Duration
	// PinnedOrgPolicyKeys optionally pins 32-byte Ed25519 verifying keys per
	// space_id at server construction time. When a space_id is present here,
	// policy.bundle.load requires the bundle signature to verify against this
	// key (and refuses any mismatched pinned_public_key_b64).
	PinnedOrgPolicyKeys map[string][]byte
}

// New builds a Server.
func New(w io.Writer, opts Options) *Server {
	posture := opts.Posture
	if posture == "" {
		posture = PostureHost
	}
	stallTimeout := opts.WriteStallTimeout
	if stallTimeout <= 0 {
		stallTimeout = defaultWriteStallTimeout
	}
	if w == nil {
		w = io.Discard
	}
	postureTier := ResolvePostureTier(posture, opts.PostureTier, opts.HardRules)
	weakened := make([]string, len(opts.WeakenedFlags))
	copy(weakened, opts.WeakenedFlags)
	degraded := make([]string, len(opts.DegradedChecks))
	copy(degraded, opts.DegradedChecks)
	s := &Server{
		hardRules:         opts.HardRules,
		hardRulesOrigin:   opts.HardRulesOrigin,
		allowNeighbors:    opts.AllowNeighbors,
		allowSameDir:      opts.AllowSameDir,
		posture:           posture,
		postureTier:       postureTier,
		weakenedFlags:     weakened,
		degradedChecks:    degraded,
		activeGrantCount:  opts.ActiveGrantCount,
		activeGrants:      opts.ActiveGrants,
		subsystems:        opts.Subsystems,
		defaultOut:        w,
		out:               bufio.NewWriter(w),
		writeStallTimeout: stallTimeout,
		diagnostics:       opts.Diagnostics,
		bundleState:       newPolicyBundleState(opts.PinnedOrgPolicyKeys),
	}
	router := &Router{handlers: map[string]Handler{}}
	builtins := map[string]Handler{
		OpHello:              func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.hello(raw) },
		OpPolicyCheckFile:    func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.checkFile(raw) },
		OpPolicyCheckCommand: func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.checkCommand(raw) },
		OpGovernanceStatus:   func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.governanceStatus(raw) },
		OpPolicyBundleLoad:   func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.loadPolicyBundle(raw) },
		OpPolicyBundleStatus: func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.policyBundleStatus(raw) },
		OpCapabilityProbe:    s.probe,
		OpLocalScan:          s.localScan,
		OpChatPrepare:        func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.prepare(raw) },
		OpChatSettle:         func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.settle(raw) },
		OpChatForget:         func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.forget(raw) },
		OpServeCancel:        func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.cancelRequest(raw) },
	}
	for _, name := range ops {
		if err := router.Register(name, builtins[name]); err != nil {
			s.configErr = err
			break
		}
	}
	for _, module := range opts.Modules {
		if s.configErr != nil {
			break
		}
		if nilInterface(module) {
			s.configErr = fmt.Errorf("nil host-plane module")
			break
		}
		s.configErr = configureModule(module, router)
	}
	router.freeze()
	s.router = router
	return s
}

// ops is the served set, reported by hello so a host can degrade rather than
// discover an unimplemented op mid-turn.
var ops = []string{
	OpHello,
	OpPolicyCheckFile,
	OpPolicyCheckCommand,
	OpGovernanceStatus,
	OpPolicyBundleLoad,
	OpPolicyBundleStatus,
	OpCapabilityProbe,
	OpLocalScan,
	OpChatPrepare,
	OpChatSettle,
	OpChatForget,
	OpServeCancel,
}

// Serve reads requests until r is exhausted or ctx is cancelled.
//
// It returns nil on clean end-of-input: the host closing stdin is how a
// sidecar is asked to exit, so that is a successful shutdown rather than a
// read error. Cancellation (SIGINT/SIGTERM via NotifyContext) ends the loop
// the same way. It returns non-nil only when the stream itself failed.
//
// The blocking read cannot observe the context, so a producer goroutine feeds
// lines through a channel and the loop selects between them and Done(). The
// producer may end up parked on a read of a stdin nobody will ever close; it
// exits when cancellation fires, which is exactly the case where it matters,
// and dies with the process otherwise.
func (s *Server) Serve(ctx context.Context, r io.Reader) error {
	return s.Attach(ctx, r, s.defaultOut)
}

// Attach serves one connection's transport pair (r, w) on this Server until r
// is exhausted, ctx is cancelled, or the stream fails. Long-lived state (chat
// sessions, capability probe cache, subsystem graph cache, router) persists
// across sequential Attach calls. Two connections may never attach
// concurrently.
//
// Before returning, Attach drains every in-flight lane response, flushes w,
// and resets connection-scoped write state so no response or error from this
// session can leak onto the next connection.
func (s *Server) Attach(ctx context.Context, r io.Reader, w io.Writer) (err error) {
	if s.configErr != nil {
		return fmt.Errorf("configure host plane: %w", s.configErr)
	}
	if !s.attachMu.TryLock() {
		return errors.New("server already has an attached session")
	}
	defer s.attachMu.Unlock()

	if w == nil {
		w = io.Discard
	}
	s.mu.Lock()
	s.out = bufio.NewWriter(w)
	s.mu.Unlock()

	serveCtx, cancelServe := context.WithCancelCause(ctx)
	defer cancelServe(nil)

	writer := newRespWriter(s.out, s.writeStallTimeout, cancelServe)
	s.writer.Store(writer)
	pool := newLanes(s)
	s.pool.Store(pool)
	// Every way out of the loop waits for the lanes (so every accepted request
	// enqueues its one response) and then closes the async writer to flush.
	// If the writer stalled or failed, serveCtx is already cancelled and
	// writer.close returns without hanging on a blocked stdout syscall.
	defer func() {
		pool.drain()
		s.pool.Store(nil)
		writer.close()
		s.writer.Store(nil)
		if err == nil {
			err = writer.err()
		}
		// Reset connection-scoped write state so nothing from this session
		// can leak onto the next connection's stream.
		s.mu.Lock()
		s.out = bufio.NewWriter(io.Discard)
		s.mu.Unlock()
	}()
	reader := bufio.NewReaderSize(r, 64<<10)

	type readResult struct {
		line []byte
		err  error
	}
	lines := make(chan readResult)
	go func() {
		defer close(lines)
		for {
			line, _, err := readLine(reader, maxLineBytes)
			select {
			case lines <- readResult{line, err}:
			case <-serveCtx.Done():
				return
			}
			if err != nil {
				// An oversized line is refused downstream and the session
				// lives on, so the producer keeps reading past it. Anything
				// else — EOF, a failed stream — ends the feed.
				if errors.As(err, new(errLineTooLarge)) {
					continue
				}
				return
			}
		}
	}()

	for {
		var line []byte
		var readErr error
		select {
		case <-serveCtx.Done():
			return nil
		case rr, ok := <-lines:
			if !ok {
				return nil
			}
			line, readErr = rr.line, rr.err
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			if oversized := (errLineTooLarge{}); errors.As(readErr, &oversized) {
				// An oversized request is refused like any other: one
				// response, correlated by id where the head preserved one,
				// and the session lives on. Killing the connection here would
				// take every other in-flight call down with it — the exact
				// outcome the protocol refuses to accept for a bad request —
				// and the host would read it as "the sidecar exited".
				s.writeResponse(Response{
					ID: recoverID(oversized.head),
					OK: false,
					Error: &Error{
						Code:    ErrTooLarge,
						Message: fmt.Sprintf("request line exceeds %d bytes; send fewer messages or compact first", maxLineBytes),
					},
				})
				if serveCtx.Err() != nil {
					return nil
				}
				continue
			}
			return readErr
		}
		if len(line) == 0 {
			continue
		}
		var req Request
		if jsonErr := json.Unmarshal(line, &req); jsonErr != nil {
			// No id to correlate against — the line did not parse — so the
			// error goes out with an empty id. A host cannot route it to a
			// waiting call, but it can log it, which beats silence.
			s.writeResponse(Response{
				OK:    false,
				Error: badRequest("malformed request line: %v", jsonErr),
			})
			if flushErr := s.flush(); flushErr != nil {
				return flushErr
			}
			continue
		}
		if req.ID == "" {
			s.writeResponse(Response{
				OK:    false,
				Error: badRequest("request is missing an id; a response the host cannot route is indistinguishable from a hang"),
			})
			if flushErr := s.flush(); flushErr != nil {
				return flushErr
			}
			continue
		}

		// Cheap operations are answered here; anything that can block goes to
		// its lane (lanes.go), so a slow call never holds the read loop.
		// An op this build does not serve is a cheap refusal, answered here: on
		// a lane it could be overtaken by a later request and wait behind a
		// slow one, for an answer that needs no work at all.
		if lane := s.laneOf(req.Op); lane != "" {
			if !pool.submit(serveCtx, lane, req) {
				s.writeResponse(busy(req, lane))
			} else {
				continue
			}
		} else {
			s.dispatch(serveCtx, req)
		}
		if serveCtx.Err() != nil {
			return nil
		}
	}
}

// recovered runs one operation, converting a panic into an E_INTERNAL error.
//
// A sidecar is not a CLI. A CLI that panics has failed one command in front of
// the person who ran it; this process is spawned by another program — Waylode
// drives it over stdio — and a panic here takes the whole integration down
// mid-session, with the host left waiting on an id whose answer will never come.
// The two failures are already treated as the same thing a few lines below,
// where an unserialisable result is reported rather than dropped precisely
// because "a host waiting on this id would otherwise hang forever". A panic is
// that same hang plus a dead process.
//
// The panic is reported, never swallowed: E_INTERNAL says the defect is in the
// harness rather than in the request, and Retryable is false because the same
// bytes panic the same way. The stack goes to stderr, where a host that
// captures it keeps something to file a bug from — returning it over the wire
// would instead hand a peer program the harness's internals.
//
// No handler served today panics; the read loop, the params decoding and the
// session table are all careful about it. This is the bound that keeps a future
// one from being an outage.
func recovered(fn func() (any, *Error)) (result any, opErr *Error) {
	return recoveredTo(os.Stderr, fn)
}

// recoveredTo is recovered with the destination of the stack named.
func recoveredTo(diagnostics io.Writer, fn func() (any, *Error)) (result any, opErr *Error) {
	defer func() {
		panicked := recover()
		if panicked == nil {
			return
		}
		_, _ = fmt.Fprintf(diagnostics, "manvi serve: internal defect: %v\n%s\n", panicked, debug.Stack())
		result = nil
		opErr = &Error{
			Code:      ErrInternal,
			Message:   "the harness failed while serving this request; this is a defect in manvi, not in the request",
			Retryable: false,
		}
	}()
	return fn()
}

// dispatch runs one request and writes exactly one response.
func (s *Server) dispatch(ctx context.Context, req Request) {
	s.dispatchLane(ctx, req, nil)
}

// dispatchLane runs one request and writes exactly one response. When entry is
// non-nil and was cancelled via serve.cancel, any handler error is reported as
// E_CANCELLED.
func (s *Server) dispatchLane(ctx context.Context, req Request, entry *laneEntry) {
	diagnostics := s.diagnostics
	if diagnostics == nil {
		diagnostics = os.Stderr
	}
	result, opErr := recoveredTo(diagnostics, func() (any, *Error) { return s.handle(ctx, req) })
	if opErr != nil {
		if entry != nil && entry.cancelled.Load() {
			opErr = &Error{
				Code:    ErrCancelled,
				Message: "request was cancelled",
			}
		}
		s.writeResponse(Response{ID: req.ID, OK: false, Error: opErr})
		return
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		// The handler produced something unserialisable. That is a defect
		// here, not in the request, and it is reported as one rather than
		// dropped — a host waiting on this id would otherwise hang forever.
		_, _ = fmt.Fprintf(diagnostics, "manvi serve: encoding %s result: %v\n", req.Op, err)
		s.writeResponse(Response{
			ID: req.ID, OK: false,
			Error: &Error{
				Code:      ErrInternal,
				Message:   "the harness failed to encode the response; this is a defect in manvi, not in the request",
				Retryable: false,
			},
		})
		return
	}
	s.writeResponse(Response{ID: req.ID, OK: true, Result: encoded})
}

func (s *Server) cancelRequest(raw json.RawMessage) (any, *Error) {
	var p ServeCancelParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("serve.cancel params: %v", err)
	}
	if strings.TrimSpace(p.RequestID) == "" {
		return nil, badRequest("serve.cancel requires a request_id")
	}
	cancelled := false
	if pool := s.pool.Load(); pool != nil {
		cancelled = pool.cancel(p.RequestID)
	}
	return ServeCancelResult{
		RequestID: p.RequestID,
		Cancelled: cancelled,
	}, nil
}

func (s *Server) handle(ctx context.Context, req Request) (any, *Error) {
	handler, ok := s.router.handlers[req.Op]
	if !ok {
		return nil, badRequest("unknown op %q (this build serves: %v)", req.Op, s.router.operations())
	}
	return handler(ctx, req.Params)
}

func (s *Server) hello(raw json.RawMessage) (any, *Error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, badRequest("hello params are required with a positive protocol version")
	}
	var p HelloParams
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return nil, badRequest("hello params: %v", err)
	}
	if p.Protocol <= 0 {
		return nil, badRequest("hello requires a positive protocol version, got %d", p.Protocol)
	}
	if p.MinProtocol < 0 || p.MaxProtocol < 0 {
		return nil, badRequest("hello min_protocol (%d) and max_protocol (%d) must be non-negative", p.MinProtocol, p.MaxProtocol)
	}
	hostMin, hostMax := p.Protocol, p.Protocol
	if p.MinProtocol > 0 {
		hostMin = p.MinProtocol
	}
	if p.MaxProtocol > 0 {
		hostMax = p.MaxProtocol
	}
	if hostMin > hostMax {
		return nil, badRequest("hello protocol range is invalid: min_protocol %d exceeds max_protocol %d", hostMin, hostMax)
	}
	if p.Protocol < hostMin || p.Protocol > hostMax {
		return nil, badRequest("hello protocol %d is outside declared range [%d, %d]", p.Protocol, hostMin, hostMax)
	}
	negotiatedMin := max(hostMin, MinProtocolVersion)
	negotiatedMax := min(hostMax, MaxProtocolVersion)
	if negotiatedMin > negotiatedMax {
		return nil, &Error{
			Code: ErrBadRequest,
			Message: fmt.Sprintf(
				"protocol mismatch: host speaks %d (range %d..%d), this harness speaks %d (range %d..%d) — "+
					"a field that changed meaning would be mis-decoded rather than rejected, "+
					"so the mismatch is refused here instead of surfacing as a wrong policy decision",
				p.Protocol, hostMin, hostMax, ProtocolVersion, MinProtocolVersion, MaxProtocolVersion),
		}
	}
	capability := childenv.Advertised()
	governance := s.governanceSummary("")
	return HelloResult{
		Protocol:                     negotiatedMax,
		MinProtocol:                  MinProtocolVersion,
		MaxProtocol:                  MaxProtocolVersion,
		Ops:                          s.router.operations(),
		Posture:                      string(s.posture),
		HardRules:                    s.hardRules,
		HardRulesOrigin:              s.hardRulesOrigin,
		AllowNeighbors:               s.allowNeighbors,
		AllowSameDir:                 s.allowSameDir,
		CommandAllowlistDefault:      s.posture.commandAllowlistDefault(),
		Governance:                   &governance,
		ManagedProviders:             s.router.managed(),
		OpLimits:                     s.opLimits(),
		WithholdsProviderCredentials: capability.WithholdsProviderCredentials,
		WithheldProviderEnv:          capability.WithheldProviderEnv,
	}, nil
}

// opLimits reports the lane and deadline each served op runs under, read from
// the same functions that enforce them so the advertisement cannot drift.
func (s *Server) opLimits() map[string]OpLimit {
	limits := make(map[string]OpLimit, len(s.router.handlers))
	for op := range s.router.handlers {
		lane := s.laneOf(op)
		if lane == "" {
			limits[op] = OpLimit{Lane: "inline"}
			continue
		}
		limits[op] = OpLimit{Lane: lane, DeadlineMS: deadlineFor(op).Milliseconds()}
	}
	return limits
}

// respWriter decouples response generation from output I/O via a bounded queue
// and a single writer goroutine. A stalled consumer triggers cancelServe after
// stallTimeout instead of deadlocking Server.mu across lanes and the read loop.
type respWriter struct {
	out          *bufio.Writer
	stallTimeout time.Duration
	cancelServe  context.CancelCauseFunc

	queue  chan []byte
	done   chan struct{}
	failed chan struct{}

	failOnce sync.Once
	errMu    sync.Mutex
	writeErr error
}

func newRespWriter(out *bufio.Writer, stallTimeout time.Duration, cancelServe context.CancelCauseFunc) *respWriter {
	if stallTimeout <= 0 {
		stallTimeout = defaultWriteStallTimeout
	}
	w := &respWriter{
		out:          out,
		stallTimeout: stallTimeout,
		cancelServe:  cancelServe,
		queue:        make(chan []byte, responseQueueSize),
		done:         make(chan struct{}),
		failed:       make(chan struct{}),
	}
	go w.loop()
	return w
}

func (w *respWriter) fail(err error) {
	w.failOnce.Do(func() {
		w.errMu.Lock()
		w.writeErr = err
		w.errMu.Unlock()
		close(w.failed)
		if w.cancelServe != nil {
			w.cancelServe(err)
		}
	})
}

func (w *respWriter) err() error {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	return w.writeErr
}

func (w *respWriter) enqueue(line []byte) {
	select {
	case <-w.failed:
		return
	default:
	}
	select {
	case w.queue <- line:
		return
	case <-w.failed:
		return
	default:
	}
	timer := time.NewTimer(w.stallTimeout)
	defer timer.Stop()
	select {
	case w.queue <- line:
	case <-w.failed:
	case <-timer.C:
		w.fail(errWriteStall)
	}
}

func (w *respWriter) loop() {
	defer close(w.done)
	for line := range w.queue {
		if !w.writeBounded(line, len(w.queue) == 0) {
			return
		}
	}
	_ = w.flushBounded()
}

func (w *respWriter) writeBounded(line []byte, flush bool) bool {
	timer := time.AfterFunc(w.stallTimeout, func() {
		w.fail(errWriteStall)
	})
	defer timer.Stop()
	if _, err := w.out.Write(line); err != nil {
		w.fail(err)
		return false
	}
	if flush {
		if err := w.out.Flush(); err != nil {
			w.fail(err)
			return false
		}
	}
	return true
}

func (w *respWriter) flushBounded() bool {
	timer := time.AfterFunc(w.stallTimeout, func() {
		w.fail(errWriteStall)
	})
	defer timer.Stop()
	if err := w.out.Flush(); err != nil {
		w.fail(err)
		return false
	}
	return true
}

// close finishes draining queued responses. Must only be called after all
// producers (the read loop and drained lane workers) have stopped calling
// enqueue. If the writer has already failed or stalled, close returns without
// blocking on a stuck underlying write.
func (w *respWriter) close() {
	close(w.queue)
	select {
	case <-w.done:
	case <-w.failed:
	}
}

// writeResponse writes one terminal line for a request.
func (s *Server) writeResponse(resp Response) {
	encoded, err := json.Marshal(resp)
	if err != nil {
		return
	}
	line := append(encoded, '\n')
	if w := s.writer.Load(); w != nil {
		w.enqueue(line)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(line)
}

func (s *Server) flush() error {
	if s.writer.Load() != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.Flush()
}

// errLineTooLarge reports a request line past the cap.
//
// head holds the first idHeadBytes of the offending line so the caller can
// still correlate a refusal with the request that caused it. The rest was
// never retained: keeping 8 MiB per hostile line would let a host turn one
// refused write into unbounded memory here.
type errLineTooLarge struct {
	max  int
	head []byte
}

func (e errLineTooLarge) Error() string {
	return fmt.Sprintf("request line exceeds %d bytes", e.max)
}

// recoverID pulls the correlation id out of an oversized line's head.
//
// It walks the head as the request *envelope* it is, and accepts an id only
// where the decoder would have found one: a top-level member of the outermost
// object, whose value is a string that ends inside the retained head. The
// token itself is decoded by encoding/json, so an escaped id correlates as the
// host spelled it rather than as its raw bytes. Anything else — an id past the
// head, a non-string id, a fragment that stops before the value closes —
// degrades to an empty id, i.e. a visible but unroutable refusal, which is
// still strictly better than the session death it replaces.
//
// The earlier version scanned for the first `"id"` anywhere in the head,
// params included, and that is the case this anchoring exists to remove. A
// request carrying a nested "id" in its params had its E_TOO_LARGE stamped
// with that nested value: the host failed an unrelated in-flight call while
// the request that was actually refused went unanswered forever — the exact
// hang the whole refusal path exists to prevent. A wrong id is worse than no
// id, because it answers a question nobody asked.
//
// Taking the *last* top-level id rather than the first is the same reason:
// encoding/json resolves a duplicate key to the last one, so a line that is
// merely one byte too long is now read the same way on both paths.
func recoverID(head []byte) string {
	i := skipJSONSpace(head, 0)
	if i >= len(head) || head[i] != '{' {
		// A request is an object. A fragment that does not start as one has no
		// top-level member to anchor to, and guessing inside it is what this
		// function no longer does.
		return ""
	}
	i++

	found := ""
	for {
		i = skipJSONSpace(head, i)
		if i >= len(head) || head[i] != '"' {
			return found
		}
		rawKey, next, ok := scanJSONString(head, i)
		if !ok {
			return found
		}
		i = skipJSONSpace(head, next)
		if i >= len(head) || head[i] != ':' {
			return found
		}
		i = skipJSONSpace(head, i+1)
		if i >= len(head) {
			return found
		}

		key, ok := decodeJSONString(rawKey)
		if !ok {
			return found
		}
		// Matched the way encoding/json matches it, not the way it is spelled.
		// The decoder prefers an exact hit and otherwise folds case, and when
		// several keys land on one field the last assignment is the one that
		// survives — so `{"id":"0","iD":""}` decodes to an empty id while an
		// exact-match recovery reported "0". A refusal then went out under an
		// id the host never sent, which fails a call nobody made and leaves the
		// real one waiting forever: the hang this whole protocol is written to
		// prevent. Taking the last fold-equal key is what makes the two paths
		// agree. Found by FuzzRecoverIDNeverAnswersUnderSomeoneElsesID.
		if strings.EqualFold(key, "id") {
			if head[i] != '"' {
				// A non-string id fails the decoder on the ordinary path too.
				// Refusing to guess keeps the two paths agreeing.
				return ""
			}
			rawID, next, ok := scanJSONString(head, i)
			if !ok {
				// The value ran past the retained head.
				return ""
			}
			id, ok := decodeJSONString(rawID)
			if !ok {
				return ""
			}
			found, i = id, next
		} else {
			i, ok = skipJSONValue(head, i)
			if !ok {
				return found
			}
		}

		i = skipJSONSpace(head, i)
		if i >= len(head) || head[i] != ',' {
			return found
		}
		i++
	}
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanJSONString returns the raw string token starting at i, quotes included,
// and the index just past it. ok is false when the token does not close inside
// b, which on a retained head means the value was truncated away.
func scanJSONString(b []byte, i int) ([]byte, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	for j := i + 1; j < len(b); {
		switch b[j] {
		case '\\':
			j += 2
		case '"':
			return b[i : j+1], j + 1, true
		default:
			j++
		}
	}
	return nil, len(b), false
}

// decodeJSONString turns a raw string token into its value, using the same
// decoder the ordinary path uses so that escapes mean the same thing on both.
func decodeJSONString(raw []byte) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// skipJSONValue advances past one value beginning at i.
//
// It does not validate the value: the head is a fragment by construction, and
// all this needs is where the next top-level member begins. ok is false once
// the fragment ends mid-value, which ends the walk.
func skipJSONValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		_, next, ok := scanJSONString(b, i)
		return next, ok
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				// Skipped as a unit: a brace inside a string is text, and
				// counting it would misplace every member after it.
				_, next, ok := scanJSONString(b, i)
				if !ok {
					return len(b), false
				}
				i = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		// A number, true, false or null: it ends at the next structural byte.
		for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' {
			i++
		}
		return i, i < len(b)
	}
}

// readLine reads one newline-terminated line, refusing one longer than max.
//
// It returns the line without its terminator, and io.EOF only when no bytes
// were read — a final line without a trailing newline is returned as a line,
// because a host that writes one and waits for the answer would otherwise wait
// forever. A line longer than max returns an errLineTooLarge whose head
// carries the first idHeadBytes of the line; the remainder is drained so the
// next read starts at a real line boundary rather than parsing the tail as
// requests the host never sent.
func readLine(r *bufio.Reader, max int) ([]byte, []byte, error) {
	var buf []byte
	var head []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			// Drain to the terminator so the *next* read starts at a real line
			// boundary. Without this the oversized line's tail is parsed as
			// requests, and a host gets a burst of malformed-line errors it
			// never sent anything to cause.
			if errors.Is(err, bufio.ErrBufferFull) {
				_ = discardTo(r, '\n')
			}
			// Every earlier chunk is already mirrored into head; only this one
			// can still contribute bytes toward the retained prefix.
			if len(head) < idHeadBytes {
				take := len(chunk)
				if take > idHeadBytes-len(head) {
					take = idHeadBytes - len(head)
				}
				head = append(head, chunk[:take]...)
			}
			return nil, head, errLineTooLarge{max: max, head: head}
		}
		buf = append(buf, chunk...)
		if len(head) < idHeadBytes {
			take := len(chunk)
			if take > idHeadBytes-len(head) {
				take = idHeadBytes - len(head)
			}
			head = append(head, chunk[:take]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if err == io.EOF && len(buf) > 0 {
				return trimNewline(buf), head, nil
			}
			return nil, head, err
		}
		return trimNewline(buf), head, nil
	}
}

func discardTo(r *bufio.Reader, delim byte) error {
	for {
		_, err := r.ReadSlice(delim)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return err
	}
}

func trimNewline(b []byte) []byte {
	b = trimSuffixByte(b, '\n')
	return trimSuffixByte(b, '\r')
}

func trimSuffixByte(b []byte, c byte) []byte {
	if len(b) > 0 && b[len(b)-1] == c {
		return b[:len(b)-1]
	}
	return b
}

func badRequest(format string, args ...any) *Error {
	return &Error{Code: ErrBadRequest, Message: fmt.Sprintf(format, args...)}
}
