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

	// mu guards writer and activeLanes. It is never held across a write.
	mu sync.Mutex
	// writer is the attached session's response queue. The read loop and every
	// lane enqueue to it (see lanes.go), and one goroutine owns the stream, so
	// two goroutines can never interleave partial lines and a client that has
	// stopped reading stalls only that goroutine. Nil between sessions.
	writer *responseWriter
	// activeLanes is the live lane pool while Serve is running, used by
	// serve.cancel to cancel queued or in-flight lane requests.
	activeLanes *lanes
	// protocolMismatch latches true for the current connection after any failed
	// hello request, blocking non-hello ops until a valid hello succeeds or a
	// new connection attaches.
	protocolMismatch bool
	// host records the calling program name reported by hello for diagnostics.
	host string

	// chat holds per-conversation compaction ledgers and calibrators. It is
	// what makes compaction one-way rather than recomputed each step.
	chat sessionTable
	// probes keeps the local adapters capability.probe built, so a repeated
	// probe does not repeat its round trips. Unlike chat it is a cache: an
	// entry only ever repeats an answer the server gave, and never one older
	// than the discovery TTL. See probeAdapters.
	probes     probeAdapters
	subsystems func(root string) policy.SubsystemMap
	matcher    policy.Matcher
	graphCache subsystemCache
	router     *Router
	configErr  error
	hostRPC    *HostRPC

	hostCallMu       sync.Mutex
	hostCallSeq      atomic.Uint64
	pendingHostCalls map[string]chan Response
	hostClosed       bool

	// bundleMu guards the stateless in-memory org policy bundle applied via
	// policy.bundle.verify_and_apply for this serve session. Anti-rollback
	// persistence remains owned by the host (policy-bundle-state.json).
	bundleMu     sync.RWMutex
	activeBundle *appliedPolicyBundle

	// ticketVerifier verifies single-use Ed25519 human approval tickets for
	// remote pull-request writes. Nil means no approval keys are trusted.
	ticketVerifier *policy.TicketVerifier
	// ticketLedgerPath is the file behind its nonce ledger, or empty when the
	// ledger lives in memory.
	ticketLedgerPath string

	// resourceSteward serves cached host.resources.status and
	// host.resources.directives inline. ownedSteward is true when Server created
	// the default steward itself and therefore manages its polling lifecycle
	// across Attach calls.
	resourceSteward *HostResourceSteward
	ownedSteward    bool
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
	// HostRPC, when non-nil, binds each active Serve session so harness
	// components (such as the host budget authorizer) can issue reverse RPCs
	// back to the host over the same NDJSON channel.
	HostRPC *HostRPC
	// ResourceSteward optionally supplies the embedded host resource steward
	// shared between the server's inline host.resources.* ops and managed
	// runners. When nil, the server adopts a module's steward if present or
	// creates a default embedded steward.
	ResourceSteward *HostResourceSteward
	// ApprovalTicketVerifier optionally configures the Ed25519 single-use
	// approval ticket verifier used to admit human-confirmed PR writes.
	ApprovalTicketVerifier *policy.TicketVerifier
	// ApprovalNonceLedgerPath is the file behind the verifier's nonce ledger.
	// Set it whenever the ledger is a file: another process may use the same one,
	// and the server then locks it around each ticket, at this path with ".lock".
	ApprovalNonceLedgerPath string
}

// New builds a Server.
func New(w io.Writer, opts Options) *Server {
	posture := opts.Posture
	if posture == "" {
		posture = PostureHost
	}
	postureTier := ResolvePostureTier(posture, opts.PostureTier, opts.HardRules)
	weakened := make([]string, len(opts.WeakenedFlags))
	copy(weakened, opts.WeakenedFlags)
	degraded := make([]string, len(opts.DegradedChecks))
	copy(degraded, opts.DegradedChecks)
	if w == nil {
		w = io.Discard
	}
	s := &Server{
		hardRules:        opts.HardRules,
		hardRulesOrigin:  opts.HardRulesOrigin,
		allowNeighbors:   opts.AllowNeighbors,
		allowSameDir:     opts.AllowSameDir,
		posture:          posture,
		postureTier:      postureTier,
		weakenedFlags:    weakened,
		degradedChecks:   degraded,
		activeGrantCount: opts.ActiveGrantCount,
		activeGrants:     opts.ActiveGrants,
		subsystems:       opts.Subsystems,
		defaultOut:       w,
		diagnostics:      opts.Diagnostics,
		hostRPC:          opts.HostRPC,
		resourceSteward:  opts.ResourceSteward,
		ticketVerifier:   opts.ApprovalTicketVerifier,
		ticketLedgerPath: opts.ApprovalNonceLedgerPath,
	}
	router := &Router{handlers: map[string]Handler{}, meta: map[string]OpMeta{}}
	registerBuiltins := []func(*Router) error{
		func(r *Router) error {
			return RegisterTypedRaw[HelloParams, HelloResult](r, OpHello, func(_ context.Context, raw json.RawMessage) (any, *Error) { return s.hello(raw) })
		},
		func(r *Router) error {
			return RegisterTyped[FileCheckParams, policy.Decision](r, OpPolicyCheckFile, func(_ context.Context, p FileCheckParams) (policy.Decision, *Error) { return s.checkFile(p) }, WithResultName("PolicyDecision"))
		},
		func(r *Router) error {
			return RegisterTyped[CommandCheckParams, policy.Decision](r, OpPolicyCheckCommand, func(ctx context.Context, p CommandCheckParams) (policy.Decision, *Error) {
				return s.checkCommand(ctx, p)
			}, WithResultName("PolicyDecision"))
		},
		func(r *Router) error {
			return RegisterTyped[GovernanceStatusParams, GovernanceSummary](r, OpGovernanceStatus, func(_ context.Context, p GovernanceStatusParams) (GovernanceSummary, *Error) {
				return s.governanceStatus(p)
			}, WithAllowEmptyParams())
		},
		func(r *Router) error {
			return RegisterTyped[PolicyBundleVerifyAndApplyParams, PolicyBundleApplyResult](r, OpPolicyBundleVerifyAndApply, func(_ context.Context, p PolicyBundleVerifyAndApplyParams) (PolicyBundleApplyResult, *Error) {
				return s.verifyAndApplyBundle(p)
			})
		},
		func(r *Router) error {
			return RegisterTyped[ProbeParams, ProbeResult](r, OpCapabilityProbe, s.probe)
		},
		func(r *Router) error {
			return RegisterTyped[ScanParams, ScanResult](r, OpLocalScan, s.localScan, WithAllowEmptyParams())
		},
		func(r *Router) error {
			return RegisterTyped[PrepareParams, PrepareResult](r, OpChatPrepare, func(_ context.Context, p PrepareParams) (PrepareResult, *Error) { return s.prepare(p) })
		},
		func(r *Router) error {
			return RegisterTyped[SettleParams, SettleResult](r, OpChatSettle, func(_ context.Context, p SettleParams) (SettleResult, *Error) { return s.settle(p) })
		},
		func(r *Router) error {
			return RegisterTyped[ForgetParams, ForgetResult](r, OpChatForget, func(_ context.Context, p ForgetParams) (ForgetResult, *Error) {
				return s.forget(p)
			})
		},
		func(r *Router) error {
			return RegisterTyped[ServeCancelParams, ServeCancelResult](r, OpServeCancel, func(_ context.Context, p ServeCancelParams) (ServeCancelResult, *Error) {
				return s.serveCancel(p)
			}, WithAllowEmptyParams())
		},
		func(r *Router) error {
			return RegisterTyped[HostResourceStatusParams, HostResourceStatusResult](r, OpHostResourcesStatus, func(_ context.Context, _ HostResourceStatusParams) (HostResourceStatusResult, *Error) {
				return s.resourceSteward.Status(), nil
			}, WithAllowEmptyParams())
		},
		func(r *Router) error {
			return RegisterTyped[HostResourceDirectivesParams, HostResourceDirectivesResult](r, OpHostResourcesDirectives, func(_ context.Context, _ HostResourceDirectivesParams) (HostResourceDirectivesResult, *Error) {
				return s.resourceSteward.Directives(), nil
			}, WithAllowEmptyParams())
		},
	}
	for _, reg := range registerBuiltins {
		if err := reg(router); err != nil {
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
	if s.resourceSteward == nil {
		if router.resourceSteward != nil {
			s.resourceSteward = router.resourceSteward
		} else {
			s.resourceSteward = NewHostResourceSteward(HostResourceConfig{})
			s.ownedSteward = true
		}
	}
	return s
}

// ops is the served set, reported by hello so a host can degrade rather than
// discover an unimplemented op mid-turn.
var ops = []string{
	OpHello,
	OpPolicyCheckFile,
	OpPolicyCheckCommand,
	OpGovernanceStatus,
	OpPolicyBundleVerifyAndApply,
	OpCapabilityProbe,
	OpLocalScan,
	OpChatPrepare,
	OpChatSettle,
	OpChatForget,
	OpServeCancel,
	OpHostResourcesStatus,
	OpHostResourcesDirectives,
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
func (s *Server) Attach(ctx context.Context, r io.Reader, w io.Writer) error {
	return s.attach(ctx, r, w, nil)
}

// attach is Attach with a hook for the transport. onAbort runs once if the
// response stream fails (a write error, or a client that stopped reading): the
// session context is cancelled so in-flight and queued requests stop, and
// onAbort lets the transport release what it holds, such as closing the
// connection.
func (s *Server) attach(ctx context.Context, r io.Reader, w io.Writer, onAbort func()) (err error) {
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
	// A failed stream cancels everything this attachment started: a request that
	// can no longer be answered must not go on to change state.
	attachCtx, cancelAttach := context.WithCancel(ctx)
	defer cancelAttach()
	rw := newResponseWriter(w, func() {
		cancelAttach()
		if onAbort != nil {
			onAbort()
		}
	})
	s.mu.Lock()
	s.writer = rw
	s.protocolMismatch = false
	s.host = ""
	s.mu.Unlock()
	s.clearActiveBundle()

	s.openHostCalls()
	if s.hostRPC != nil {
		s.hostRPC.Bind(s)
	}
	if s.ownedSteward && s.resourceSteward != nil {
		s.resourceSteward.Start(attachCtx)
		defer s.resourceSteward.Stop()
	}

	pool := newLanes(s)
	s.mu.Lock()
	s.activeLanes = pool
	s.mu.Unlock()
	// Once the read loop exits, no further host RPC responses can arrive.
	// Unbind hostRPC and close pending host calls before draining lanes so
	// in-flight reverse RPC callers fail fast with ErrHostUnavailable while
	// non-RPC lanes still finish and flush their owed responses.
	defer func() {
		if s.hostRPC != nil {
			s.hostRPC.Unbind(s)
		}
		s.closePendingHostCalls()
		pool.drain()
		s.mu.Lock()
		if s.activeLanes == pool {
			s.activeLanes = nil
		}
		s.mu.Unlock()
		// Close the queue and let the writer flush every response the lanes
		// owed, then detach it so nothing from this session can reach the next.
		rw.close()
		rw.wait()
		s.mu.Lock()
		s.writer = nil
		s.protocolMismatch = false
		s.host = ""
		s.mu.Unlock()
		s.clearActiveBundle()
		if streamErr := rw.streamErr(); streamErr != nil {
			err = streamErr
		}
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
			case <-attachCtx.Done():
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
		case <-attachCtx.Done():
			return nil
		case rr, ok := <-lines:
			if !ok {
				return nil
			}
			line, readErr = rr.line, rr.err
		}
		// The stream failed while this line was read: its error is returned by
		// the deferred drain, and nothing more can be answered.
		if rw.hasFailed() {
			return nil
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
				continue
			}
			return readErr
		}
		if len(line) == 0 {
			continue
		}
		frame, jsonErr := decodeWireFrame(line)
		if jsonErr != nil {
			// No id to correlate against — the line did not parse — so the
			// error goes out with an empty id. A host cannot route it to a
			// waiting call, but it can log it, which beats silence.
			s.writeResponse(Response{
				OK:    false,
				Error: badRequest("malformed request line: %v", jsonErr),
			})
			continue
		}
		if frame.Op == "" && frame.OK != nil && frame.ID != "" {
			s.deliverHostResponse(Response{
				ID:     frame.ID,
				OK:     *frame.OK,
				Result: frame.Result,
				Error:  frame.Error,
			})
			continue
		}
		req := Request{ID: frame.ID, Op: frame.Op, Params: frame.Params}
		if req.ID == "" {
			s.writeResponse(Response{
				OK:    false,
				Error: badRequest("request is missing an id; a response the host cannot route is indistinguishable from a hang"),
			})
			continue
		}
		s.mu.Lock()
		mismatched := s.protocolMismatch
		s.mu.Unlock()
		if mismatched && req.Op != OpHello {
			s.writeResponse(Response{
				ID:    req.ID,
				OK:    false,
				Error: badRequest("protocol mismatch latched from failed hello; refusing %q", req.Op),
			})
			continue
		}

		// Cheap operations are answered here; anything that can block goes to
		// its lane (lanes.go), so a slow call never holds the read loop.
		// An op this build does not serve is a cheap refusal, answered here: on
		// a lane it could be overtaken by a later request and wait behind a
		// slow one, for an answer that needs no work at all.
		if lane := s.laneOf(req.Op); lane != "" {
			if !pool.submit(attachCtx, lane, req) {
				s.writeResponse(busy(req, lane))
			}
		} else {
			s.dispatch(attachCtx, req)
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
	reserveFaultStack()
	return fn()
}

// dispatch runs one request and writes exactly one response.
func (s *Server) dispatch(ctx context.Context, req Request) {
	s.dispatchLane(ctx, req, nil)
}

func (s *Server) diagnosticsWriter() io.Writer {
	if s.diagnostics != nil {
		return s.diagnostics
	}
	return os.Stderr
}

// dispatchLane runs one request and writes exactly one response, normalizing
// errors from a serve.cancel-cancelled request to E_CANCELLED.
func (s *Server) dispatchLane(ctx context.Context, req Request, cancelEntry *laneCancelEntry) {
	diagnostics := s.diagnosticsWriter()
	result, opErr := recoveredTo(diagnostics, func() (any, *Error) { return s.handle(ctx, req) })
	if opErr != nil {
		if cancelEntry != nil && cancelEntry.cancelled.Load() {
			opErr = cancelledError()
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

func (s *Server) serveCancel(p ServeCancelParams) (ServeCancelResult, *Error) {
	if strings.TrimSpace(p.ID) == "" {
		return ServeCancelResult{}, badRequest("serve.cancel requires a non-empty id")
	}
	s.mu.Lock()
	pool := s.activeLanes
	s.mu.Unlock()
	cancelled := pool != nil && pool.cancel(p.ID)
	return ServeCancelResult{ID: p.ID, Cancelled: cancelled}, nil
}

func (s *Server) handle(ctx context.Context, req Request) (any, *Error) {
	res, opErr := s.router.dispatch(ctx, req)
	if req.Op == OpHello && opErr != nil {
		s.mu.Lock()
		s.protocolMismatch = true
		s.mu.Unlock()
	}
	return res, opErr
}

func (s *Server) hello(raw json.RawMessage) (res any, opErr *Error) {
	defer func() {
		if opErr != nil {
			s.mu.Lock()
			s.protocolMismatch = true
			s.mu.Unlock()
		}
	}()
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, badRequest("hello params are required")
	}
	var p HelloParams
	if e := decodeParams(raw, OpHello, &p); e != nil {
		return nil, e
	}
	if p.Protocol <= 0 {
		return nil, badRequest("hello requires a positive protocol version, got %d", p.Protocol)
	}
	if p.MinProtocol < 0 || p.MaxProtocol < 0 {
		return nil, badRequest("hello min_protocol (%d) and max_protocol (%d) must not be negative", p.MinProtocol, p.MaxProtocol)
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
	low := max(hostMin, MinProtocolVersion)
	high := min(hostMax, MaxProtocolVersion)
	if low > high {
		return nil, &Error{
			Code: ErrBadRequest,
			Message: fmt.Sprintf(
				"protocol mismatch: host speaks %d (range [%d, %d]), this harness speaks %d (range [%d, %d]) — "+
					"a field that changed meaning would be mis-decoded rather than rejected, "+
					"so the mismatch is refused here instead of surfacing as a wrong policy decision",
				p.Protocol, hostMin, hostMax, ProtocolVersion, MinProtocolVersion, MaxProtocolVersion),
		}
	}
	s.mu.Lock()
	s.protocolMismatch = false
	s.host = strings.TrimSpace(p.Host)
	host := s.host
	s.mu.Unlock()
	if host != "" {
		_, _ = fmt.Fprintf(s.diagnosticsWriter(), "manvi serve: hello host=%q protocol=%d\n", host, high)
	}
	budgetEnforced := false
	if s.hostRPC != nil {
		s.hostRPC.SetSessionBudgetAuthority(p.BudgetAuthority)
		budgetEnforced = s.hostRPC.BudgetAuthorityEnabled()
		if budgetEnforced && !p.BudgetAuthority {
			_, _ = fmt.Fprintf(s.diagnosticsWriter(), "manvi serve: hello host=%q did not claim budget_authority, but host budget authority was already negotiated for this process and cannot be lowered; budget.* spend stays host-brokered and is refused unless this host answers it\n", host)
		}
	}
	capability := childenv.Advertised()
	governance := s.governanceSummary("")
	var assistCallerClasses []string
	if _, ok := s.router.handlers[OpWorkAssistComplete]; ok {
		assistCallerClasses = []string{AssistCallerInteractive, AssistCallerBackground}
	}
	hardRules := s.hardRules
	allowNeighbors := s.allowNeighbors
	allowSameDir := s.allowSameDir
	return HelloResult{
		Protocol:                     high,
		MinProtocol:                  MinProtocolVersion,
		MaxProtocol:                  MaxProtocolVersion,
		Ops:                          s.router.operations(),
		Posture:                      string(s.posture),
		HardRules:                    &hardRules,
		HardRulesOrigin:              s.hardRulesOrigin,
		AllowNeighbors:               &allowNeighbors,
		AllowSameDir:                 &allowSameDir,
		CommandAllowlistDefault:      s.posture.commandAllowlistDefault(),
		ContractPackageVersion:       ContractPackageVersion,
		ContractManifestDigest:       ContractManifestDigest,
		BudgetRPC:                    s.hostRPC != nil,
		BudgetAuthorityEnforced:      budgetEnforced,
		Governance:                   &governance,
		ActivePolicyBundle:           governance.ActivePolicyBundle,
		ManagedProviders:             s.router.managed(),
		ManagedCapabilities:          s.router.managedCaps(),
		OpLimits:                     s.opLimits(),
		WithholdsProviderCredentials: capability.WithholdsProviderCredentials,
		WithheldProviderEnv:          capability.WithheldProviderEnv,
		AssistCallerClasses:          assistCallerClasses,
		StrictOps:                    s.router.strictOps(),
		ContractDigest:               ContractDigest(),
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

// writeResponse queues one terminal line for a request. A stream that has
// failed or ended drops it: the session reports the failure when it ends, and
// there is no one left to tell.
func (s *Server) writeResponse(resp Response) {
	encoded, err := json.Marshal(resp)
	if err != nil {
		return
	}
	s.writeFrame(encoded)
}

// writeFrame queues one marshalled line on the attached session's stream and
// reports whether it was accepted. It never holds s.mu while it waits.
func (s *Server) writeFrame(frame []byte) bool {
	s.mu.Lock()
	rw := s.writer
	s.mu.Unlock()
	if rw == nil {
		return false
	}
	return rw.enqueue(frame)
}

// streamFailed reports whether the attached session's response stream has
// failed, so that its answers can no longer be delivered.
func (s *Server) streamFailed() bool {
	s.mu.Lock()
	rw := s.writer
	s.mu.Unlock()
	return rw != nil && rw.hasFailed()
}

// AbortStream marks the attached session's response stream as failed with err
// (defaulting to errStreamClosed when err is nil), dropping queued frames and
// unblocking Attach/Serve even if the underlying writer is stalled in Write.
// It is a no-op when no session is attached and idempotent on repeated calls.
func (s *Server) AbortStream(err error) {
	s.mu.Lock()
	rw := s.writer
	s.mu.Unlock()
	if rw == nil {
		return
	}
	if err == nil {
		err = errStreamClosed
	}
	rw.fail(err)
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
