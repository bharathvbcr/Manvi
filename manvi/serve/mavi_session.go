package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

const (
	OpMaviStart       = "work.mavi.start"
	OpMaviSend        = "work.mavi.send"
	OpMaviPoll        = "work.mavi.poll"
	OpMaviAnswer      = "work.mavi.answer"
	OpMaviInterrupt   = "work.mavi.interrupt"
	OpMaviStop        = "work.mavi.stop"
	OpMaviFingerprint = "work.mavi.fingerprint"
)

const (
	maxMaviSessions         = 32
	maxMaviPollWaitMS       = 100
	defaultMaviWaitMS       = 25
	maxMaviFingerprintBytes = 4 * 1024 * 1024
	maxMaviFingerprintItems = 5000
)

// MaviStartParams starts a local Mavi interactive session behind Manvi's
// progress-aware supervisor and shared budget pool.
type MaviStartParams struct {
	SessionID         string            `json:"session_id"`
	Provider          string            `json:"provider"`
	Cwd               string            `json:"cwd"`
	Mode              string            `json:"mode"`
	AcknowledgeBypass bool              `json:"acknowledge_bypass,omitempty"`
	Resume            string            `json:"resume,omitempty"`
	MaxTurns          int               `json:"max_turns,omitempty"`
	MaxBudgetUSD      float64           `json:"max_budget_usd,omitempty"`
	StallLimit        int               `json:"stall_limit,omitempty"`
	BudgetGroup       string            `json:"budget_group,omitempty"`
	Program           string            `json:"program,omitempty"`
	Args              []string          `json:"args,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Model             string            `json:"model,omitempty"`
}

// MaviStartResult is work.mavi.start's answer.
type MaviStartResult struct {
	SessionID string `json:"session_id"`
	PID       int    `json:"process_id"`
	ThreadID  string `json:"provider_thread_id,omitempty"`
	Model     string `json:"model,omitempty"`
}

// MaviSendParams sends a user turn into a supervised Mavi session.
type MaviSendParams struct {
	SessionID string `json:"session_id"`
	Message   string `json:"message"`
}

// MaviPollParams polls buffered events from a supervised Mavi session with a
// bounded sub-100ms long-poll wait.
type MaviPollParams struct {
	SessionID string `json:"session_id"`
	WaitMS    int    `json:"wait_ms,omitempty"`
}

// MaviEvent is a wire-safe projection of codingagent.Event for Mavi streaming.
type MaviEvent struct {
	TurnID           string               `json:"turn_id,omitempty"`
	Text             string               `json:"text,omitempty"`
	Status           string               `json:"status,omitempty"`
	ResolvedID       string               `json:"resolved_id,omitempty"`
	CancelledID      string               `json:"cancelled_id,omitempty"`
	Tools            []codingagent.Tool   `json:"tools,omitempty"`
	Request          *MaviApprovalRequest `json:"request,omitempty"`
	CostUSD          float64              `json:"cost_usd,omitempty"`
	TruncatedBySteps bool                 `json:"truncated_by_steps,omitempty"`
}

// MaviApprovalRequest is a wire-safe projection of codingagent.Request.
type MaviApprovalRequest struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id,omitempty"`
	TurnID   string `json:"turn_id,omitempty"`
	Kind     string `json:"kind"`
	Payload  string `json:"payload"`
	Digest   string `json:"digest,omitempty"`
}

// MaviPollResult returns buffered events, liveness, and supervisor telemetry.
type MaviPollResult struct {
	Events           []MaviEvent           `json:"events"`
	Pending          []MaviApprovalRequest `json:"pending,omitempty"`
	Ended            bool                  `json:"ended"`
	ExitError        string                `json:"exit_error,omitempty"`
	Stalled          bool                  `json:"stalled,omitempty"`
	NoProgressSteps  int                   `json:"no_progress_steps,omitempty"`
	Repeated         bool                  `json:"repeated,omitempty"`
	TruncatedBySteps bool                  `json:"truncated_by_steps,omitempty"`
	CostUSD          float64               `json:"cost_usd,omitempty"`
	BudgetExceeded   bool                  `json:"budget_exceeded,omitempty"`
}

// MaviFingerprintParams requests a read-only worktree fingerprint for dir.
type MaviFingerprintParams struct {
	Dir string `json:"dir"`
}

// MaviFingerprintEntry is one changed path's porcelain code and lstat metadata.
type MaviFingerprintEntry struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Len     *int64 `json:"len,omitempty"`
	MtimeNS *int64 `json:"mtime_ns,omitempty"`
}

// MaviFingerprintResult is work.mavi.fingerprint's answer.
type MaviFingerprintResult struct {
	InRepo  bool                   `json:"in_repo"`
	Root    string                 `json:"root,omitempty"`
	Partial bool                   `json:"partial,omitempty"`
	Entries []MaviFingerprintEntry `json:"entries,omitempty"`
}

// MaviAnswerParams answers an inline permission prompt on a supervised Mavi session.
type MaviAnswerParams struct {
	SessionID string              `json:"session_id"`
	RequestID string              `json:"request_id"`
	Decision  string              `json:"decision"`
	Answers   map[string][]string `json:"answers,omitempty"`
}

// MaviControlParams addresses a supervised Mavi session for interrupt or stop.
type MaviControlParams struct {
	SessionID string `json:"session_id"`
}

type maviSessionEntry struct {
	id           string
	providerName string
	budgetGroup  string
	ctx          context.Context
	cancel       context.CancelFunc
	provider     *supervisedSession

	mu       sync.Mutex
	started  bool
	ended    bool
	exitErr  string
	pending  map[string]codingagent.Request
	queue    []MaviEvent
	notifyCh chan struct{}
	done     chan struct{}
}

func (e *maviSessionEntry) pushEvent(ev MaviEvent) {
	e.mu.Lock()
	e.queue = append(e.queue, ev)
	ch := e.notifyCh
	e.notifyCh = make(chan struct{})
	e.mu.Unlock()
	close(ch)
}

func (e *maviSessionEntry) markEnded(reason string) {
	e.mu.Lock()
	if !e.ended {
		e.ended = true
		e.exitErr = reason
		ch := e.notifyCh
		e.notifyCh = make(chan struct{})
		e.mu.Unlock()
		close(ch)
		return
	}
	e.mu.Unlock()
}

func (r *ManagedRunner) maviSessionsMap() map[string]*maviSessionEntry {
	if r.maviSessions == nil {
		r.maviSessions = make(map[string]*maviSessionEntry)
	}
	return r.maviSessions
}

// MaviStart opens a local Mavi session behind Manvi's progress-aware supervisor.
func (r *ManagedRunner) MaviStart(ctx context.Context, raw json.RawMessage) (MaviStartResult, *Error) {
	var in MaviStartParams
	if e := decodeParams(raw, OpMaviStart, &in); e != nil {
		return MaviStartResult{}, e
	}
	if !managedID(in.SessionID) {
		return MaviStartResult{}, badRequest("work.mavi.start requires a valid session_id")
	}
	if !codingagent.IsManagedProvider(in.Provider) {
		return MaviStartResult{}, badRequest("provider %q has no managed adapter", in.Provider)
	}
	if strings.TrimSpace(in.Cwd) == "" {
		return MaviStartResult{}, badRequest("work.mavi.start requires cwd")
	}
	if in.MaxTurns < 0 || in.MaxTurns > maxSupervisorTurns {
		return MaviStartResult{}, badRequest("max_turns must be between 0 and %d", maxSupervisorTurns)
	}
	if in.StallLimit < 0 || in.StallLimit > maxSupervisorStallLimit {
		return MaviStartResult{}, badRequest("stall_limit must be between 0 and %d", maxSupervisorStallLimit)
	}
	if err := validateBudgetAmount("max_budget_usd", in.MaxBudgetUSD, true); err != nil {
		return MaviStartResult{}, err
	}
	if in.Provider == "acp" {
		if strings.TrimSpace(in.Program) == "" || strings.ContainsAny(in.Program, "\x00\r\n") {
			return MaviStartResult{}, badRequest("work.mavi.start with provider %q requires a valid program", in.Provider)
		}
	} else if strings.TrimSpace(in.Program) != "" || len(in.Args) > 0 {
		return MaviStartResult{}, badRequest("program and args are only supported for provider \"acp\"")
	}
	var extraEnv []string
	if len(in.Env) > 0 {
		if len(in.Env) > 64 {
			return MaviStartResult{}, badRequest("work.mavi.start accepts at most 64 env entries")
		}
		extraEnv = make([]string, 0, len(in.Env))
		for k, v := range in.Env {
			if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "=\x00\r\n") || strings.ContainsRune(v, 0) {
				return MaviStartResult{}, badRequest("work.mavi.start contains an invalid env entry %q", k)
			}
			extraEnv = append(extraEnv, k+"="+v)
		}
	}
	if in.BudgetGroup != "" {
		if err := r.budgetPool().CheckAdmission(in.BudgetGroup); err != nil {
			return MaviStartResult{}, err
		}
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return MaviStartResult{}, runEnded("the managed runner is closed")
	}
	sessions := r.maviSessionsMap()
	if existing := sessions[in.SessionID]; existing != nil {
		select {
		case <-existing.done:
			delete(sessions, in.SessionID)
		default:
			r.mu.Unlock()
			return MaviStartResult{}, badRequest("mavi session %q already exists", in.SessionID)
		}
	}
	if len(sessions) >= maxMaviSessions {
		r.mu.Unlock()
		return MaviStartResult{}, badRequest("at most %d supervised mavi sessions may be active", maxMaviSessions)
	}
	r.mu.Unlock()

	sessCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	rawProvider, err := r.factory(sessCtx, codingagent.Options{
		Provider:          in.Provider,
		Program:           in.Program,
		Args:              in.Args,
		Cwd:               in.Cwd,
		Mode:              in.Mode,
		AcknowledgeBypass: in.AcknowledgeBypass,
		Resume:            in.Resume,
		MaxTurns:          in.MaxTurns,
		MaxBudgetUSD:      in.MaxBudgetUSD,
		ExtraEnv:          extraEnv,
		Model:             in.Model,
	})
	if err != nil {
		cancel()
		return MaviStartResult{}, workbenchHostError("mavi start", err)
	}
	if rawProvider == nil {
		cancel()
		return MaviStartResult{}, workbenchHostError("mavi start", errors.New("managed factory returned no process"))
	}

	sup := newSupervisedSession(rawProvider, SupervisorConfig{
		RunID:        in.SessionID,
		MaxTurns:     in.MaxTurns,
		MaxBudgetUSD: in.MaxBudgetUSD,
		StallLimit:   in.StallLimit,
		BudgetGroup:  in.BudgetGroup,
		Pool:         r.budgetPool(),
		Cancel:       cancel,
	})
	if in.BudgetGroup != "" {
		if attachErr := r.budgetPool().AttachRun(in.BudgetGroup, in.SessionID, cancel); attachErr != nil {
			_, _ = sup.Close()
			cancel()
			return MaviStartResult{}, attachErr
		}
	}

	if initErr := sup.Initialize(ctx); initErr != nil {
		r.budgetPool().DetachRun(in.BudgetGroup, in.SessionID)
		_, _ = sup.Close()
		cancel()
		return MaviStartResult{}, workbenchHostError("mavi initialize", initErr)
	}

	entry := &maviSessionEntry{
		id:           in.SessionID,
		providerName: in.Provider,
		budgetGroup:  in.BudgetGroup,
		ctx:          sessCtx,
		cancel:       cancel,
		provider:     sup,
		pending:      make(map[string]codingagent.Request),
		notifyCh:     make(chan struct{}),
		done:         make(chan struct{}),
	}

	r.mu.Lock()
	r.maviSessionsMap()[in.SessionID] = entry
	r.mu.Unlock()

	go r.pumpMaviSession(entry)

	eff := sup.Effective()
	return MaviStartResult{
		SessionID: in.SessionID,
		PID:       sup.PID(),
		ThreadID:  eff.Thread.ID,
		Model:     eff.Model,
	}, nil
}

func (r *ManagedRunner) pumpMaviSession(entry *maviSessionEntry) {
	defer close(entry.done)
	defer r.budgetPool().DetachRun(entry.budgetGroup, entry.id)
	defer entry.cancel()

	var exitReason string
	for {
		ev, err := entry.provider.Next(entry.ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				exitReason = err.Error()
			} else if snap := entry.provider.Snapshot(); snap.Stalled || snap.Repeated || snap.BudgetExceeded || snap.TruncatedBySteps {
				exitReason = supervisorExitReason(snap)
			}
			break
		}
		me := MaviEvent{
			TurnID:           ev.TurnID,
			Text:             ev.Text,
			Status:           ev.Status,
			ResolvedID:       ev.ResolvedID,
			CancelledID:      ev.CancelledID,
			Tools:            ev.Tools,
			CostUSD:          ev.CostUSD,
			TruncatedBySteps: ev.TruncatedBySteps,
		}
		if ev.Request != nil {
			reqCopy := *ev.Request
			entry.mu.Lock()
			entry.pending[reqCopy.ID] = reqCopy
			entry.mu.Unlock()
			me.Request = &MaviApprovalRequest{
				ID:       reqCopy.ID,
				ThreadID: reqCopy.ThreadID,
				TurnID:   reqCopy.TurnID,
				Kind:     reqCopy.Kind,
				Payload:  reqCopy.Payload,
				Digest:   reqCopy.Digest,
			}
		}
		if ev.ResolvedID != "" {
			entry.mu.Lock()
			delete(entry.pending, ev.ResolvedID)
			entry.mu.Unlock()
		}
		if ev.CancelledID != "" {
			entry.mu.Lock()
			delete(entry.pending, ev.CancelledID)
			entry.mu.Unlock()
		}
		entry.pushEvent(me)
	}
	_, _ = entry.provider.Close()
	entry.markEnded(exitReason)
}

func supervisorExitReason(snap SupervisorTelemetry) string {
	switch {
	case snap.BudgetExceeded:
		return ErrSupervisorBudget.Error()
	case snap.Repeated:
		return ErrSupervisorRepeated.Error()
	case snap.Stalled:
		return ErrSupervisorStalled.Error()
	case snap.TruncatedBySteps:
		return ErrSupervisorSteps.Error()
	default:
		return ""
	}
}

func (r *ManagedRunner) getMaviSession(id string) (*maviSessionEntry, *Error) {
	if !managedID(id) {
		return nil, badRequest("invalid mavi session_id")
	}
	r.mu.Lock()
	entry := r.maviSessions[id]
	r.mu.Unlock()
	if entry == nil {
		return nil, runEnded("mavi session %q is not owned by this host", id)
	}
	return entry, nil
}

// MaviSend dispatches the first or a follow-up turn to a supervised Mavi session.
func (r *ManagedRunner) MaviSend(ctx context.Context, raw json.RawMessage) (struct {
	OK bool `json:"ok"`
}, *Error) {
	var in MaviSendParams
	if e := decodeParams(raw, OpMaviSend, &in); e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	if strings.TrimSpace(in.Message) == "" {
		return struct {
			OK bool `json:"ok"`
		}{}, badRequest("message must be nonblank")
	}
	entry, e := r.getMaviSession(in.SessionID)
	if e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	if entry.budgetGroup != "" {
		if berr := r.budgetPool().CheckAdmission(entry.budgetGroup); berr != nil {
			return struct {
				OK bool `json:"ok"`
			}{}, berr
		}
	}
	if snap := entry.provider.Snapshot(); snap.BudgetExceeded {
		return struct {
			OK bool `json:"ok"`
		}{}, budgetExceeded("session %q exceeded its dollar budget ($%.4f)", entry.id, snap.CostUSD)
	}
	entry.mu.Lock()
	if entry.ended {
		entry.mu.Unlock()
		return struct {
			OK bool `json:"ok"`
		}{}, runEnded("mavi session %q has ended", entry.id)
	}
	first := !entry.started
	entry.started = true
	entry.mu.Unlock()

	var err error
	if first {
		err = entry.provider.StartTurn(ctx, in.Message)
	} else {
		err = entry.provider.ContinueTurn(ctx, in.Message)
	}
	if err != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, workbenchHostError("mavi send", err)
	}
	return struct {
		OK bool `json:"ok"`
	}{OK: true}, nil
}

// MaviPoll drains buffered events from a supervised Mavi session, waiting up to
// wait_ms (capped at 100ms) for new events when the queue is empty.
func (r *ManagedRunner) MaviPoll(ctx context.Context, raw json.RawMessage) (MaviPollResult, *Error) {
	var in MaviPollParams
	if e := decodeParams(raw, OpMaviPoll, &in); e != nil {
		return MaviPollResult{}, e
	}
	entry, e := r.getMaviSession(in.SessionID)
	if e != nil {
		return MaviPollResult{}, e
	}
	waitMS := in.WaitMS
	if waitMS <= 0 {
		waitMS = defaultMaviWaitMS
	}
	if waitMS > maxMaviPollWaitMS {
		waitMS = maxMaviPollWaitMS
	}

	entry.mu.Lock()
	if len(entry.queue) == 0 && !entry.ended {
		ch := entry.notifyCh
		entry.mu.Unlock()
		timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
		select {
		case <-ch:
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		entry.mu.Lock()
	}
	events := entry.queue
	entry.queue = nil
	ended := entry.ended
	exitErr := entry.exitErr
	var pending []MaviApprovalRequest
	if len(entry.pending) > 0 {
		pending = make([]MaviApprovalRequest, 0, len(entry.pending))
		for _, req := range entry.pending {
			pending = append(pending, MaviApprovalRequest{
				ID:       req.ID,
				ThreadID: req.ThreadID,
				TurnID:   req.TurnID,
				Kind:     req.Kind,
				Payload:  req.Payload,
				Digest:   req.Digest,
			})
		}
	}
	entry.mu.Unlock()

	if events == nil {
		events = []MaviEvent{}
	}
	snap := entry.provider.Snapshot()
	return MaviPollResult{
		Events:           events,
		Pending:          pending,
		Ended:            ended,
		ExitError:        exitErr,
		Stalled:          snap.Stalled,
		NoProgressSteps:  snap.NoProgressSteps,
		Repeated:         snap.Repeated,
		TruncatedBySteps: snap.TruncatedBySteps,
		CostUSD:          snap.CostUSD,
		BudgetExceeded:   snap.BudgetExceeded,
	}, nil
}

// MaviAnswer answers an inline approval request for a supervised Mavi session.
func (r *ManagedRunner) MaviAnswer(ctx context.Context, raw json.RawMessage) (struct {
	OK bool `json:"ok"`
}, *Error) {
	var in MaviAnswerParams
	if e := decodeParams(raw, OpMaviAnswer, &in); e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	entry, e := r.getMaviSession(in.SessionID)
	if e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	entry.mu.Lock()
	req, ok := entry.pending[in.RequestID]
	entry.mu.Unlock()
	if !ok {
		return struct {
			OK bool `json:"ok"`
		}{}, badRequest("unknown or already resolved approval request %q", in.RequestID)
	}
	resp := codingagent.Response{Decision: in.Decision, Answers: in.Answers}
	if err := entry.provider.ValidateResponse(req, resp); err != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, badRequest("%s", err.Error())
	}
	if err := entry.provider.Respond(ctx, req, resp); err != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, workbenchHostError("mavi answer", err)
	}
	entry.mu.Lock()
	delete(entry.pending, in.RequestID)
	entry.mu.Unlock()
	return struct {
		OK bool `json:"ok"`
	}{OK: true}, nil
}

// MaviStop cancels and removes a supervised Mavi session.
func (r *ManagedRunner) MaviStop(raw json.RawMessage) (struct {
	OK bool `json:"ok"`
}, *Error) {
	var in MaviControlParams
	if e := decodeParams(raw, OpMaviStop, &in); e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	r.mu.Lock()
	entry := r.maviSessions[in.SessionID]
	delete(r.maviSessions, in.SessionID)
	r.mu.Unlock()
	if entry != nil {
		entry.cancel()
		r.budgetPool().DetachRun(entry.budgetGroup, entry.id)
	}
	return struct {
		OK bool `json:"ok"`
	}{OK: true}, nil
}

// MaviInterrupt cancels the active session context (interrupting an in-flight turn).
func (r *ManagedRunner) MaviInterrupt(raw json.RawMessage) (struct {
	OK bool `json:"ok"`
}, *Error) {
	var in MaviControlParams
	if e := decodeParams(raw, OpMaviInterrupt, &in); e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	entry, e := r.getMaviSession(in.SessionID)
	if e != nil {
		return struct {
			OK bool `json:"ok"`
		}{}, e
	}
	entry.cancel()
	return struct {
		OK bool `json:"ok"`
	}{OK: true}, nil
}

func (r *ManagedRunner) closeMaviSessions() {
	r.mu.Lock()
	entries := make([]*maviSessionEntry, 0, len(r.maviSessions))
	for id, entry := range r.maviSessions {
		entries = append(entries, entry)
		delete(r.maviSessions, id)
	}
	r.mu.Unlock()
	for _, entry := range entries {
		entry.cancel()
		r.budgetPool().DetachRun(entry.budgetGroup, entry.id)
	}
}

// NewMaviManagedRunner builds a standalone ManagedRunner for interactive Mavi
// sessions (work.mavi.*) without requiring a workbench store.
func NewMaviManagedRunner(factory ManagedFactory, failureText func(error) string) (*ManagedRunner, error) {
	if factory == nil || failureText == nil {
		return nil, errors.New("mavi managed runner requires a provider factory and error scrubber")
	}
	return &ManagedRunner{
		factory:      factory,
		failureText:  failureText,
		jobs:         make(map[string]*managedJob),
		follows:      make(map[string]*armedFollow),
		pool:         NewBudgetPool(),
		maviSessions: make(map[string]*maviSessionEntry),
	}, nil
}

// MaviModule registers the interactive Mavi session and worktree fingerprint
// operations for a socket-served daemon running without --workbench-db.
type MaviModule struct {
	Managed *ManagedRunner
}

// Configure implements Module.
func (m MaviModule) Configure(r *Router) error {
	if m.Managed == nil {
		return errors.New("mavi module has no managed runner")
	}
	r.managedProviders = append([]string(nil), codingagent.ManagedProviders...)
	r.managedCapabilities = []string{
		"progress_supervisor",
		"budget_pool",
		"stall_telemetry",
		"turn_and_budget_caps",
		"mavi_session",
		"mavi_fingerprint",
	}
	if err := r.Register(OpBudgetRegister, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return m.Managed.BudgetRegister(raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpBudgetStatus, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return m.Managed.BudgetStatus(raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpBudgetRecord, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return m.Managed.BudgetRecord(raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpBudgetRelease, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		if err := m.Managed.BudgetRelease(raw); err != nil {
			return nil, err
		}
		return struct {
			OK bool `json:"ok"`
		}{true}, nil
	}); err != nil {
		return err
	}
	return registerMaviOps(r, m.Managed)
}

func registerMaviOps(r *Router, managed *ManagedRunner) error {
	if err := r.Register(OpMaviStart, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return managed.MaviStart(ctx, raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpMaviSend, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return managed.MaviSend(ctx, raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpMaviPoll, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return managed.MaviPoll(ctx, raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpMaviAnswer, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return managed.MaviAnswer(ctx, raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpMaviInterrupt, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return managed.MaviInterrupt(raw)
	}); err != nil {
		return err
	}
	if err := r.Register(OpMaviStop, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return managed.MaviStop(raw)
	}); err != nil {
		return err
	}
	return r.Register(OpMaviFingerprint, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return MaviFingerprint(ctx, raw)
	})
}

// MaviFingerprint reads the Git worktree porcelain status and lstat metadata
// for dir without mutating the repository or spawning a new SSH session.
func MaviFingerprint(ctx context.Context, raw json.RawMessage) (MaviFingerprintResult, *Error) {
	var in MaviFingerprintParams
	if e := decodeParams(raw, OpMaviFingerprint, &in); e != nil {
		return MaviFingerprintResult{}, e
	}
	dir := strings.TrimSpace(in.Dir)
	if dir == "" || strings.ContainsAny(dir, "\x00\n\r") {
		return MaviFingerprintResult{}, badRequest("work.mavi.fingerprint requires a valid dir")
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return MaviFingerprintResult{}, badRequest("cannot resolve home directory")
		}
		if dir == "~" {
			dir = home
		} else {
			dir = filepath.Join(home, strings.TrimPrefix(dir, "~/"))
		}
	}
	if !filepath.IsAbs(dir) {
		return MaviFingerprintResult{}, badRequest("work.mavi.fingerprint requires an absolute or ~/ dir")
	}
	dir = filepath.Clean(dir)
	info, statErr := os.Stat(dir)
	if statErr != nil || !info.IsDir() {
		return MaviFingerprintResult{}, badRequest("directory %q does not exist", dir)
	}

	topRaw, _, err := runGit(ctx, dir, 64*1024, "rev-parse", "--show-toplevel")
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "not a git repository") {
			return MaviFingerprintResult{InRepo: false}, nil
		}
		return MaviFingerprintResult{}, workbenchHostError("worktree fingerprint", err)
	}
	top := strings.TrimSpace(string(topRaw))
	if top == "" || !filepath.IsAbs(top) {
		return MaviFingerprintResult{}, workbenchHostError("worktree fingerprint", errors.New("git rev-parse returned empty root"))
	}

	porcelain, truncated, err := runGit(
		ctx,
		top,
		maxMaviFingerprintBytes,
		"--no-optional-locks",
		"status",
		"--porcelain=v1",
		"-z",
		"--untracked-files=all",
		"--ignore-submodules=dirty",
	)
	if err != nil {
		return MaviFingerprintResult{}, workbenchHostError("worktree fingerprint", err)
	}

	res := MaviFingerprintResult{
		InRepo:  true,
		Root:    top,
		Partial: truncated,
		Entries: []MaviFingerprintEntry{},
	}
	fields := bytes.Split(porcelain, []byte{0})
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if len(field) < 4 {
			continue
		}
		code := string(field[:2])
		relPath := string(field[3:])
		if len(code) > 0 && (code[0] == 'R' || code[0] == 'C') {
			i++
		}
		if len(res.Entries) >= maxMaviFingerprintItems {
			res.Partial = true
			break
		}
		entry := MaviFingerprintEntry{
			Path: relPath,
			Code: code,
		}
		if st, lerr := os.Lstat(filepath.Join(top, filepath.FromSlash(relPath))); lerr == nil {
			sz := st.Size()
			mt := st.ModTime().UnixNano()
			entry.Len = &sz
			entry.MtimeNS = &mt
		}
		res.Entries = append(res.Entries, entry)
	}
	return res, nil
}

const (
	maxSupervisorTurns      = 1000
	maxSupervisorStallLimit = 100
)

func parseSupervisorOptions(fields map[string]json.RawMessage) (maxTurns int, maxBudget float64, stallLimit int, budgetGroup string, err *Error) {
	if raw, ok := fields["max_turns"]; ok && len(raw) > 0 && string(raw) != "null" {
		if uerr := json.Unmarshal(raw, &maxTurns); uerr != nil || maxTurns < 0 || maxTurns > maxSupervisorTurns {
			return 0, 0, 0, "", badRequest("max_turns must be a whole number between 0 and %d", maxSupervisorTurns)
		}
	}
	if raw, ok := fields["max_budget_usd"]; ok && len(raw) > 0 && string(raw) != "null" {
		if uerr := json.Unmarshal(raw, &maxBudget); uerr != nil {
			return 0, 0, 0, "", badRequest("max_budget_usd must be a number")
		}
		if berr := validateBudgetAmount("max_budget_usd", maxBudget, true); berr != nil {
			return 0, 0, 0, "", berr
		}
	}
	if raw, ok := fields["stall_limit"]; ok && len(raw) > 0 && string(raw) != "null" {
		if uerr := json.Unmarshal(raw, &stallLimit); uerr != nil || stallLimit < 0 || stallLimit > maxSupervisorStallLimit {
			return 0, 0, 0, "", badRequest("stall_limit must be a whole number between 0 and %d", maxSupervisorStallLimit)
		}
	}
	if raw, ok := fields["budget_group"]; ok && len(raw) > 0 && string(raw) != "null" {
		if uerr := json.Unmarshal(raw, &budgetGroup); uerr != nil {
			return 0, 0, 0, "", badRequest("budget_group must be a string")
		}
		if budgetGroup != "" && !managedID(budgetGroup) {
			return 0, 0, 0, "", badRequest("budget_group %q is not a valid identifier", budgetGroup)
		}
	}
	return maxTurns, maxBudget, stallLimit, budgetGroup, nil
}
