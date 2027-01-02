package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	sessstore "github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// SessionSchedule is the wire representation of a scheduled session wake-up.
type SessionSchedule struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
	RunAt     string `json:"run_at"`
	Status    string `json:"status"`
	WorkDir   string `json:"work_dir,omitempty"`
	// PermissionMode is plan, ask, auto or full-access, as the session had it
	// when scheduled. A wake-up without it does not run.
	PermissionMode string `json:"permission_mode,omitempty"`
	// WeakenedSettings lists the safety settings then off their safest value,
	// as key=value. The daemon refuses to run with any other one weakened.
	WeakenedSettings []string `json:"weakened_settings,omitempty"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
	StartedAt        string   `json:"started_at,omitempty"`
	FinishedAt       string   `json:"finished_at,omitempty"`
	LastError        string   `json:"last_error,omitempty"`
	ApprovalID       string   `json:"approval_id,omitempty"`
}

// SessionScheduleCreateParams is session.schedule.create's request.
type SessionScheduleCreateParams struct {
	// SessionID is the durable session store ID to resume.
	SessionID string `json:"session_id"`
	// Prompt is the follow-up prompt submitted when the schedule fires.
	Prompt string `json:"prompt,omitempty"`
	// RunAt is an RFC3339 timestamp when the turn should fire. Either RunAt or
	// DelayMS must be supplied.
	RunAt string `json:"run_at,omitempty"`
	// DelayMS is a positive relative delay in milliseconds from now.
	DelayMS int64 `json:"delay_ms,omitempty"`
	// WorkDir is the workspace root for the scheduled session.
	WorkDir string `json:"work_dir,omitempty"`
	// PermissionMode is plan, ask, auto or full-access, as the session had it
	// when scheduled. A wake-up without it does not run.
	PermissionMode string `json:"permission_mode,omitempty"`
	// WeakenedSettings lists the safety settings then off their safest value,
	// as key=value. The daemon refuses to run with any other one weakened.
	WeakenedSettings []string `json:"weakened_settings,omitempty"`
}

// SessionScheduleResult is session.schedule.create's answer.
type SessionScheduleResult struct {
	Schedule SessionSchedule `json:"schedule"`
}

// SessionScheduleListParams is session.schedule.list's request.
type SessionScheduleListParams struct {
	SessionID string `json:"session_id,omitempty"`
	Status    string `json:"status,omitempty"`
}

// SessionScheduleListResult is session.schedule.list's answer.
type SessionScheduleListResult struct {
	Schedules []SessionSchedule `json:"schedules"`
}

// SessionScheduleCancelParams is session.schedule.cancel's request.
type SessionScheduleCancelParams struct {
	ID string `json:"id"`
}

// SessionScheduleCancelResult is session.schedule.cancel's answer.
type SessionScheduleCancelResult struct {
	Cancelled bool            `json:"cancelled"`
	Schedule  SessionSchedule `json:"schedule"`
}

// SessionApproval describes a gated approval request parked by an unattended
// daemon-resumed turn until an operator attaches via TUI and decides it.
type SessionApproval struct {
	ApprovalID string `json:"approval_id"`
	ScheduleID string `json:"schedule_id"`
	SessionID  string `json:"session_id"`
	Rule       string `json:"rule"`
	Severity   string `json:"severity,omitempty"`
	Reason     string `json:"reason"`
	Path       string `json:"path,omitempty"`
	Subject    string `json:"subject,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	Grantable  bool   `json:"grantable,omitempty"`
	Diff       string `json:"diff,omitempty"`
	ParkedAt   string `json:"parked_at"`
}

// SessionApprovalsListParams is session.approvals.list's request.
type SessionApprovalsListParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// SessionApprovalsListResult is session.approvals.list's answer.
type SessionApprovalsListResult struct {
	Approvals []SessionApproval `json:"approvals"`
}

// SessionApprovalsDecideParams is session.approvals.decide's request.
type SessionApprovalsDecideParams struct {
	ApprovalID string   `json:"approval_id"`
	Allow      bool     `json:"allow"`
	Reason     string   `json:"reason,omitempty"`
	By         string   `json:"by,omitempty"`
	Chosen     []string `json:"chosen,omitempty"`
	WriteIn    string   `json:"write_in,omitempty"`
}

// SessionApprovalsDecideResult is session.approvals.decide's answer.
type SessionApprovalsDecideResult struct {
	ApprovalID string `json:"approval_id"`
	Decided    bool   `json:"decided"`
	Allow      bool   `json:"allow"`
}

// SessionTurnExecutor executes one scheduled turn against a saved session in
// Store using the provided fail-closed approver.
type SessionTurnExecutor func(ctx context.Context, sched sessstore.Schedule, approver ui.Approver) error

type activeScheduleRun struct {
	sched  sessstore.Schedule
	cancel context.CancelFunc
	done   chan struct{}
}

type parkedApproval struct {
	info  SessionApproval
	reply chan ui.Decision
	done  chan struct{}
}

type pendingStatusUpdate struct {
	status     sessstore.ScheduleStatus
	lastErr    string
	approvalID string
}

// defaultTerminalStatusRetryDelays bounds the immediate retry backoff for
// failed terminal schedule status updates before deferring to reconciliation.
var defaultTerminalStatusRetryDelays = []time.Duration{
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
}

// ScheduleRunner wakes due session.Store schedules inside `manvi serve --listen`
// even when no TUI client is connected, and parks gated tool approvals
// fail-closed until an operator attaches and decides them.
type ScheduleRunner struct {
	store    *sessstore.Store
	exec     SessionTurnExecutor
	log      io.Writer
	logMu    sync.Mutex
	now      func() time.Time
	wakeCh   chan struct{}
	stopOnce sync.Once
	cancel   context.CancelFunc

	// Test seams (unexported; nil/zero uses production defaults).
	updateStatusFn    func(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr, approvalID string) (sessstore.Schedule, error)
	statusRetryDelays []time.Duration
	reconcileInterval time.Duration

	mu            sync.Mutex
	started       bool
	closed        bool
	active        map[string]*activeScheduleRun
	approvals     map[string]*parkedApproval
	pendingStatus map[string]pendingStatusUpdate
	runWG         sync.WaitGroup
	loopDone      chan struct{}
}

// ScheduleRunnerConfig configures NewScheduleRunner.
type ScheduleRunnerConfig struct {
	Store *sessstore.Store
	Exec  SessionTurnExecutor
	Log   io.Writer
	Now   func() time.Time
}

// NewScheduleRunner constructs a ScheduleRunner backed by cfg.Store.
func NewScheduleRunner(cfg ScheduleRunnerConfig) (*ScheduleRunner, error) {
	if cfg.Store == nil {
		return nil, errors.New("serve: ScheduleRunner requires a session.Store")
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &ScheduleRunner{
		store:         cfg.Store,
		exec:          cfg.Exec,
		log:           cfg.Log,
		now:           cfg.Now,
		wakeCh:        make(chan struct{}, 1),
		active:        map[string]*activeScheduleRun{},
		approvals:     map[string]*parkedApproval{},
		pendingStatus: map[string]pendingStatusUpdate{},
		loopDone:      make(chan struct{}),
	}, nil
}

// Start begins the background timer loop. Safe to call once.
func (r *ScheduleRunner) Start(parent context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.started || r.closed {
		r.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.started = true
	r.mu.Unlock()

	if n, err := r.store.RecoverInterruptedSchedules(ctx); err != nil {
		r.logf("recover interrupted schedules: %v", err)
	} else if n > 0 {
		r.logf("recovered %d interrupted scheduled session(s) from previous run", n)
	}

	go r.dispatchLoop(ctx)
	r.poke()
	return nil
}

// Close stops the dispatcher, cancels active scheduled turns and parked
// approvals (failing closed), and waits for goroutines to finish.
func (r *ScheduleRunner) Close() error {
	if r == nil {
		return nil
	}
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		started := r.started
		cancel := r.cancel
		runs := make([]*activeScheduleRun, 0, len(r.active))
		for _, run := range r.active {
			runs = append(runs, run)
		}
		parked := make([]*parkedApproval, 0, len(r.approvals))
		for _, p := range r.approvals {
			parked = append(parked, p)
		}
		r.approvals = map[string]*parkedApproval{}
		r.mu.Unlock()

		for _, run := range runs {
			run.cancel()
		}
		if cancel != nil {
			cancel()
		}
		for _, p := range parked {
			select {
			case p.reply <- ui.Decision{Allow: false, Reason: "daemon shutting down before operator approval"}:
			default:
			}
			close(p.done)
		}
		if started {
			<-r.loopDone
		}
		r.runWG.Wait()
	})
	return nil
}

// ActiveCount returns the number of pending, running, or approval-waiting
// schedules so SocketServer's --idle-exit keeps the daemon alive while
// scheduled work remains.
func (r *ScheduleRunner) ActiveCount(ctx context.Context) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	live := len(r.active) + len(r.approvals)
	closed := r.closed
	var reconciled map[string]struct{}
	if len(r.pendingStatus) > 0 {
		reconciled = make(map[string]struct{}, len(r.pendingStatus))
		for id := range r.pendingStatus {
			reconciled[id] = struct{}{}
		}
	}
	r.mu.Unlock()
	if closed {
		return 0
	}
	pending, err := r.store.ListSchedules(ctx, sessstore.ScheduleFilter{
		Statuses: []sessstore.ScheduleStatus{
			sessstore.SchedulePending,
			sessstore.ScheduleRunning,
			sessstore.ScheduleApprovalWaiting,
		},
	})
	if err != nil {
		return live
	}
	storeActive := 0
	for _, item := range pending {
		if _, finished := reconciled[item.ID]; finished {
			continue
		}
		storeActive++
	}
	if storeActive > live {
		return storeActive
	}
	return live
}

// StatusSnapshot returns active scheduled sessions and parked approvals for
// serve.status.
func (r *ScheduleRunner) StatusSnapshot(ctx context.Context) ([]SessionSchedule, []SessionApproval) {
	if r == nil {
		return nil, nil
	}
	var scheds []SessionSchedule
	if r.store != nil {
		items, err := r.store.ListSchedules(ctx, sessstore.ScheduleFilter{
			Statuses: []sessstore.ScheduleStatus{
				sessstore.SchedulePending,
				sessstore.ScheduleRunning,
				sessstore.ScheduleApprovalWaiting,
			},
		})
		if err == nil && len(items) > 0 {
			scheds = make([]SessionSchedule, len(items))
			for i, it := range items {
				scheds[i] = wireSchedule(it)
			}
		}
	}
	approvals := r.ListApprovals("")
	return scheds, approvals
}

// StopAll cancels every active scheduled run and parked approval, waiting up
// to wait for them to finish.
func (r *ScheduleRunner) StopAll(ctx context.Context, wait time.Duration) (stopped, pending []string) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	runs := make([]*activeScheduleRun, 0, len(r.active))
	for _, run := range r.active {
		runs = append(runs, run)
	}
	parked := make([]*parkedApproval, 0, len(r.approvals))
	for _, p := range r.approvals {
		parked = append(parked, p)
	}
	r.approvals = map[string]*parkedApproval{}
	r.mu.Unlock()

	for _, run := range runs {
		run.cancel()
	}
	for _, p := range parked {
		select {
		case p.reply <- ui.Decision{Allow: false, Reason: "stopped by serve.stop_all"}:
		default:
		}
		close(p.done)
	}
	cancelCtx := context.WithoutCancel(ctx)
	for _, run := range runs {
		if _, _, err := r.store.CancelSchedule(cancelCtx, run.sched.ID); err != nil && !errors.Is(err, sessstore.ErrScheduleNotFound) {
			r.logf("cancel schedule %s during stop_all: %v", run.sched.ID, err)
		}
	}

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for _, run := range runs {
		select {
		case <-run.done:
			stopped = append(stopped, run.sched.ID)
		case <-deadline.C:
			pending = append(pending, run.sched.ID)
		case <-ctx.Done():
			pending = append(pending, run.sched.ID)
		}
	}
	sort.Strings(stopped)
	sort.Strings(pending)
	return stopped, pending
}

// Create persists a new schedule in sessions.sqlite and wakes the timer loop.
func (r *ScheduleRunner) Create(ctx context.Context, p SessionScheduleCreateParams) (SessionSchedule, *Error) {
	if r == nil {
		return SessionSchedule{}, &Error{Code: ErrUnavailable, Message: "session scheduler is not configured"}
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" {
		return SessionSchedule{}, badRequest("session_id is required")
	}
	var runAt time.Time
	switch {
	case strings.TrimSpace(p.RunAt) != "" && p.DelayMS != 0:
		return SessionSchedule{}, badRequest("specify either run_at or delay_ms, not both")
	case strings.TrimSpace(p.RunAt) != "":
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(p.RunAt))
		if err != nil {
			return SessionSchedule{}, badRequest("run_at must be RFC3339: %v", err)
		}
		runAt = parsed.UTC()
	case p.DelayMS > 0:
		runAt = r.now().UTC().Add(time.Duration(p.DelayMS) * time.Millisecond)
	default:
		return SessionSchedule{}, badRequest("run_at or positive delay_ms is required")
	}
	prompt := strings.TrimSpace(p.Prompt)
	if prompt == "" {
		prompt = "continue"
	}
	created, err := r.store.CreateSchedule(ctx, sessstore.Schedule{
		SessionID: sid,
		Prompt:    prompt,
		RunAt:     runAt,
		Status:    sessstore.SchedulePending,
		WorkDir:   strings.TrimSpace(p.WorkDir),

		PermissionMode:   strings.TrimSpace(p.PermissionMode),
		WeakenedSettings: p.WeakenedSettings,
	})
	if err != nil {
		return SessionSchedule{}, &Error{Code: ErrStoreError, Message: err.Error()}
	}
	r.poke()
	return wireSchedule(created), nil
}

// List returns schedules matching the optional filter.
func (r *ScheduleRunner) List(ctx context.Context, p SessionScheduleListParams) ([]SessionSchedule, *Error) {
	if r == nil || r.store == nil {
		return []SessionSchedule{}, nil
	}
	filter := sessstore.ScheduleFilter{SessionID: strings.TrimSpace(p.SessionID)}
	if st := strings.TrimSpace(p.Status); st != "" {
		filter.Statuses = []sessstore.ScheduleStatus{sessstore.ScheduleStatus(st)}
	}
	items, err := r.store.ListSchedules(ctx, filter)
	if err != nil {
		return nil, &Error{Code: ErrStoreError, Message: err.Error()}
	}
	out := make([]SessionSchedule, len(items))
	for i, it := range items {
		out[i] = wireSchedule(it)
	}
	return out, nil
}

// Cancel atomically cancels a schedule in sessions.sqlite and stops any live
// daemon run or parked approval for it.
func (r *ScheduleRunner) Cancel(ctx context.Context, id string) (SessionScheduleCancelResult, *Error) {
	if r == nil || r.store == nil {
		return SessionScheduleCancelResult{}, &Error{Code: ErrUnavailable, Message: "session scheduler is not configured"}
	}
	if strings.TrimSpace(id) == "" {
		return SessionScheduleCancelResult{}, badRequest("id is required")
	}
	updated, cancelled, err := r.store.CancelSchedule(ctx, id)
	if err != nil {
		if errors.Is(err, sessstore.ErrScheduleNotFound) {
			return SessionScheduleCancelResult{}, &Error{Code: ErrNotFound, Message: err.Error()}
		}
		return SessionScheduleCancelResult{}, &Error{Code: ErrStoreError, Message: err.Error()}
	}
	// Cancel live run & parked approval if currently executing.
	r.mu.Lock()
	run := r.active[updated.ID]
	delete(r.pendingStatus, updated.ID)
	var toDeny []*parkedApproval
	for aid, p := range r.approvals {
		if p.info.ScheduleID == updated.ID {
			toDeny = append(toDeny, p)
			delete(r.approvals, aid)
		}
	}
	r.mu.Unlock()
	if run != nil {
		run.cancel()
	}
	for _, p := range toDeny {
		select {
		case p.reply <- ui.Decision{Allow: false, Reason: "scheduled session was cancelled"}:
		default:
		}
		close(p.done)
	}
	r.poke()
	return SessionScheduleCancelResult{
		Cancelled: cancelled,
		Schedule:  wireSchedule(updated),
	}, nil
}

// ListApprovals returns currently parked approvals, optionally filtered by session_id.
func (r *ScheduleRunner) ListApprovals(sessionID string) []SessionApproval {
	if r == nil {
		return []SessionApproval{}
	}
	sid := strings.TrimSpace(sessionID)
	r.mu.Lock()
	out := make([]SessionApproval, 0, len(r.approvals))
	for _, p := range r.approvals {
		if sid != "" && p.info.SessionID != sid {
			continue
		}
		out = append(out, p.info)
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].ParkedAt != out[j].ParkedAt {
			return out[i].ParkedAt < out[j].ParkedAt
		}
		return out[i].ApprovalID < out[j].ApprovalID
	})
	return out
}

// DecideApproval resolves a parked approval request with an explicit operator
// decision delivered from an attached TUI client.
func (r *ScheduleRunner) DecideApproval(p SessionApprovalsDecideParams) (SessionApprovalsDecideResult, *Error) {
	if r == nil {
		return SessionApprovalsDecideResult{}, &Error{Code: ErrUnavailable, Message: "session scheduler is not configured"}
	}
	aid := strings.TrimSpace(p.ApprovalID)
	if aid == "" {
		return SessionApprovalsDecideResult{}, badRequest("approval_id is required")
	}
	r.mu.Lock()
	parked, ok := r.approvals[aid]
	if ok {
		delete(r.approvals, aid)
	}
	r.mu.Unlock()
	if !ok {
		return SessionApprovalsDecideResult{}, &Error{Code: ErrNotFound, Message: fmt.Sprintf("approval %q is not pending", aid)}
	}
	dec := ui.Decision{
		Allow:   p.Allow,
		Reason:  p.Reason,
		By:      p.By,
		Chosen:  p.Chosen,
		WriteIn: p.WriteIn,
	}
	if !dec.Allow && strings.TrimSpace(dec.Reason) == "" {
		dec.Reason = "denied by operator"
	}
	select {
	case parked.reply <- dec:
	default:
	}
	close(parked.done)
	return SessionApprovalsDecideResult{
		ApprovalID: aid,
		Decided:    true,
		Allow:      dec.Allow,
	}, nil
}

// daemonApprover implements ui.Approver for unattended scheduled turns. It
// never auto-approves; every gated request is parked fail-closed until an
// attached operator decides it or the run is cancelled.
type daemonApprover struct {
	runner *ScheduleRunner
	sched  sessstore.Schedule
}

func (a daemonApprover) Approve(ctx context.Context, req ui.Request) (ui.Decision, error) {
	return a.runner.parkApproval(ctx, a.sched, req)
}

func (r *ScheduleRunner) parkApproval(ctx context.Context, sched sessstore.Schedule, req ui.Request) (ui.Decision, error) {
	if err := ctx.Err(); err != nil {
		return ui.Decision{Allow: false, Reason: "unattended scheduled turn cancelled while awaiting operator approval"}, err
	}
	aid := strings.TrimSpace(req.ID)
	if aid == "" {
		var raw [6]byte
		_, _ = rand.Read(raw[:])
		aid = "appr-" + hex.EncodeToString(raw[:])
	}
	info := SessionApproval{
		ApprovalID: aid,
		ScheduleID: sched.ID,
		SessionID:  sched.SessionID,
		Rule:       req.Rule,
		Severity:   req.Severity,
		Reason:     req.Reason,
		Path:       req.Path,
		Subject:    req.Subject,
		TaskID:     req.TaskID,
		Grantable:  req.Grantable,
		Diff:       req.Diff,
		ParkedAt:   r.now().UTC().Format(time.RFC3339Nano),
	}
	entry := &parkedApproval{
		info:  info,
		reply: make(chan ui.Decision, 1),
		done:  make(chan struct{}),
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		err := ctx.Err()
		if err == nil {
			err = context.Canceled
		}
		return ui.Decision{Allow: false, Reason: "daemon is shutting down; failing closed"}, err
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return ui.Decision{Allow: false, Reason: "unattended scheduled turn cancelled while awaiting operator approval"}, err
	}
	r.approvals[aid] = entry
	r.mu.Unlock()

	statusCtx := context.WithoutCancel(ctx)
	if _, err := r.updateScheduleStatus(statusCtx, sched.ID, sessstore.ScheduleApprovalWaiting, "", aid); err != nil {
		r.logf("update schedule %s status to %s: %v", sched.ID, sessstore.ScheduleApprovalWaiting, err)
	}

	select {
	case dec := <-entry.reply:
		if err := ctx.Err(); err != nil {
			return ui.Decision{Allow: false, Reason: "unattended scheduled turn cancelled while awaiting operator approval"}, err
		}
		// Restore status to running while the turn continues.
		if _, err := r.updateScheduleStatus(statusCtx, sched.ID, sessstore.ScheduleRunning, "", ""); err != nil {
			r.logf("update schedule %s status to %s: %v", sched.ID, sessstore.ScheduleRunning, err)
		}
		return dec, nil
	case <-ctx.Done():
		r.mu.Lock()
		if cur, ok := r.approvals[aid]; ok && cur == entry {
			delete(r.approvals, aid)
		}
		r.mu.Unlock()
		return ui.Decision{Allow: false, Reason: "unattended scheduled turn cancelled while awaiting operator approval"}, ctx.Err()
	}
}

func (r *ScheduleRunner) updateScheduleStatus(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr, approvalID string) (sessstore.Schedule, error) {
	if r.updateStatusFn != nil {
		return r.updateStatusFn(ctx, id, status, lastErr, approvalID)
	}
	return r.store.UpdateScheduleStatus(ctx, id, status, lastErr, approvalID)
}

func (r *ScheduleRunner) recordTerminalStatus(ctx context.Context, id string, status sessstore.ScheduleStatus, lastErr string) {
	delays := r.statusRetryDelays
	if delays == nil {
		delays = defaultTerminalStatusRetryDelays
	}
	for attempt := 0; ; attempt++ {
		_, err := r.updateScheduleStatus(ctx, id, status, lastErr, "")
		if err == nil {
			return
		}
		r.logf("update schedule %s status to %s (attempt %d/%d): %v", id, status, attempt+1, len(delays)+1, err)
		if errors.Is(err, sessstore.ErrScheduleNotFound) {
			return
		}
		if attempt >= len(delays) {
			break
		}
		if delays[attempt] > 0 {
			timer := time.NewTimer(delays[attempt])
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				r.enqueuePendingStatus(id, status, lastErr)
				return
			}
		}
	}
	r.enqueuePendingStatus(id, status, lastErr)
}

func (r *ScheduleRunner) enqueuePendingStatus(id string, status sessstore.ScheduleStatus, lastErr string) {
	r.mu.Lock()
	if r.pendingStatus == nil {
		r.pendingStatus = map[string]pendingStatusUpdate{}
	}
	r.pendingStatus[id] = pendingStatusUpdate{
		status:  status,
		lastErr: lastErr,
	}
	r.mu.Unlock()
	r.poke()
}

func (r *ScheduleRunner) hasPendingStatusUpdates() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pendingStatus) > 0
}

func (r *ScheduleRunner) reconcileDelay() time.Duration {
	if r.reconcileInterval > 0 {
		return r.reconcileInterval
	}
	return scheduleRetryDelay
}

func (r *ScheduleRunner) flushPendingStatusUpdates(ctx context.Context) {
	r.mu.Lock()
	if len(r.pendingStatus) == 0 {
		r.mu.Unlock()
		return
	}
	snapshot := make(map[string]pendingStatusUpdate, len(r.pendingStatus))
	for id, upd := range r.pendingStatus {
		snapshot[id] = upd
	}
	r.mu.Unlock()

	for id, upd := range snapshot {
		if ctx.Err() != nil {
			return
		}
		_, err := r.updateScheduleStatus(ctx, id, upd.status, upd.lastErr, upd.approvalID)
		if err != nil {
			r.logf("reconcile schedule %s status to %s: %v", id, upd.status, err)
			if !errors.Is(err, sessstore.ErrScheduleNotFound) {
				continue
			}
		}
		r.mu.Lock()
		if cur, ok := r.pendingStatus[id]; ok && cur == upd {
			delete(r.pendingStatus, id)
		}
		r.mu.Unlock()
	}
}

func (r *ScheduleRunner) poke() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

// scheduleRetryDelay is the wait after a due schedule could not be claimed.
const scheduleRetryDelay = time.Second

func (r *ScheduleRunner) dispatchLoop(ctx context.Context) {
	defer close(r.loopDone)
	var timer *time.Timer
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
		}
	}
	defer stopTimer()

	for {
		if ctx.Err() != nil {
			return
		}
		r.flushPendingStatusUpdates(ctx)

		now := r.now().UTC()
		claimed, err := r.store.ClaimDueSchedules(ctx, now, 4)
		if err != nil && ctx.Err() == nil {
			r.logf("claim due schedules: %v", err)
		}
		for _, sched := range claimed {
			r.launch(ctx, sched)
		}

		nextWait := r.nextWakeDelay(ctx, now)
		if r.hasPendingStatusUpdates() {
			retryDelay := r.reconcileDelay()
			if nextWait < 0 || nextWait > retryDelay {
				nextWait = retryDelay
			}
		}
		stopTimer()
		var timerCh <-chan time.Time
		if nextWait > 0 {
			timer = time.NewTimer(nextWait)
			timerCh = timer.C
		} else if nextWait == 0 {
			// More is due than one claim took: go again while claims make
			// progress.
			if len(claimed) > 0 {
				continue
			}
			// Due but not claimable (a failed or missed claim): wait, so the
			// loop cannot spin on it.
			timer = time.NewTimer(scheduleRetryDelay)
			timerCh = timer.C
		}

		select {
		case <-ctx.Done():
			return
		case <-r.wakeCh:
		case <-timerCh:
		}
	}
}

// nextWakeDelay returns the duration until the earliest pending schedule,
// 0 if one is already due, or -1 if no pending schedules exist.
func (r *ScheduleRunner) nextWakeDelay(ctx context.Context, now time.Time) time.Duration {
	pending, err := r.store.ListSchedules(ctx, sessstore.ScheduleFilter{
		Statuses: []sessstore.ScheduleStatus{sessstore.SchedulePending},
	})
	if err != nil || len(pending) == 0 {
		return -1
	}
	d := pending[0].RunAt.Sub(now)
	if d <= 0 {
		return 0
	}
	// Cap single timer sleep at 30s so clock jumps or external SQLite writes
	// from a TUI process are still picked up promptly.
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

func (r *ScheduleRunner) launch(ctx context.Context, sched sessstore.Schedule) {
	runCtx, cancel := context.WithCancel(ctx)
	run := &activeScheduleRun{
		sched:  sched,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		cancel()
		return
	}
	r.active[sched.ID] = run
	r.runWG.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.runWG.Done()
		defer close(run.done)
		defer cancel()
		defer func() {
			r.mu.Lock()
			delete(r.active, sched.ID)
			r.mu.Unlock()
		}()

		statusCtx := context.WithoutCancel(runCtx)
		if r.exec == nil {
			r.recordTerminalStatus(statusCtx, sched.ID, sessstore.ScheduleFailed, "no scheduled turn executor configured")
			return
		}
		err := r.exec(runCtx, sched, daemonApprover{runner: r, sched: sched})
		if err != nil {
			// Preserve cancelled status if explicitly cancelled.
			cur, getErr := r.store.GetSchedule(statusCtx, sched.ID)
			if getErr == nil && cur.Status == sessstore.ScheduleCancelled {
				return
			}
			r.recordTerminalStatus(statusCtx, sched.ID, sessstore.ScheduleFailed, err.Error())
			return
		}
		r.recordTerminalStatus(statusCtx, sched.ID, sessstore.ScheduleCompleted, "")
	}()
}

func (r *ScheduleRunner) logf(format string, args ...any) {
	if r == nil || r.log == nil {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	_, _ = fmt.Fprintf(r.log, "manvi serve: scheduler: "+format+"\n", args...)
}

func wireSchedule(s sessstore.Schedule) SessionSchedule {
	out := SessionSchedule{
		ID:        s.ID,
		SessionID: s.SessionID,
		Prompt:    s.Prompt,
		RunAt:     s.RunAt.UTC().Format(time.RFC3339Nano),
		Status:    string(s.Status),
		WorkDir:   s.WorkDir,

		PermissionMode:   s.PermissionMode,
		WeakenedSettings: s.WeakenedSettings,
		CreatedAt:        s.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:        s.UpdatedAt.UTC().Format(time.RFC3339Nano),
		LastError:        s.LastError,
		ApprovalID:       s.ApprovalID,
	}
	if s.StartedAt != nil && !s.StartedAt.IsZero() {
		out.StartedAt = s.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if s.FinishedAt != nil && !s.FinishedAt.IsZero() {
		out.FinishedAt = s.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return out
}

// ScheduleModule registers session.schedule.* and session.approvals.* on a Router.
type ScheduleModule struct {
	Runner *ScheduleRunner
}

// Configure implements Module.
func (m ScheduleModule) Configure(r *Router) error {
	if m.Runner == nil {
		return refuseSchedules(r)
	}
	if err := RegisterTyped[SessionScheduleCreateParams, SessionScheduleResult](r, OpSessionScheduleCreate, func(ctx context.Context, p SessionScheduleCreateParams) (SessionScheduleResult, *Error) {
		sched, e := m.Runner.Create(ctx, p)
		if e != nil {
			return SessionScheduleResult{}, e
		}
		return SessionScheduleResult{Schedule: sched}, nil
	}); err != nil {
		return err
	}
	if err := RegisterTyped[SessionScheduleListParams, SessionScheduleListResult](r, OpSessionScheduleList, func(ctx context.Context, p SessionScheduleListParams) (SessionScheduleListResult, *Error) {
		scheds, e := m.Runner.List(ctx, p)
		if e != nil {
			return SessionScheduleListResult{}, e
		}
		return SessionScheduleListResult{Schedules: scheds}, nil
	}, WithAllowEmptyParams()); err != nil {
		return err
	}
	if err := RegisterTyped[SessionScheduleCancelParams, SessionScheduleCancelResult](r, OpSessionScheduleCancel, func(ctx context.Context, p SessionScheduleCancelParams) (SessionScheduleCancelResult, *Error) {
		return m.Runner.Cancel(ctx, p.ID)
	}); err != nil {
		return err
	}
	if err := RegisterTyped[SessionApprovalsListParams, SessionApprovalsListResult](r, OpSessionApprovalsList, func(_ context.Context, p SessionApprovalsListParams) (SessionApprovalsListResult, *Error) {
		return SessionApprovalsListResult{Approvals: m.Runner.ListApprovals(p.SessionID)}, nil
	}, WithAllowEmptyParams()); err != nil {
		return err
	}
	return RegisterTyped[SessionApprovalsDecideParams, SessionApprovalsDecideResult](r, OpSessionApprovalsDecide, func(_ context.Context, p SessionApprovalsDecideParams) (SessionApprovalsDecideResult, *Error) {
		return m.Runner.DecideApproval(p)
	})
}

// schedulesNotOffered is the answer of a server that runs no scheduled sessions.
func schedulesNotOffered() *Error {
	return &Error{Code: ErrUnavailable, Message: "this manvi serve does not run scheduled sessions: a server started without --schedules " +
		"does not offer them. A schedule already saved is kept and runs once a server started with --schedules serves its project: " +
		"end this manvi serve process, then start `manvi serve --listen <socket> --schedules` in the project directory"}
}

// refuseSchedules registers the schedule and approval operations of such a
// server. Their parameters are not read: the answer does not depend on them.
func refuseSchedules(r *Router) error {
	for _, op := range []string{
		OpSessionScheduleCreate, OpSessionScheduleList, OpSessionScheduleCancel,
		OpSessionApprovalsList, OpSessionApprovalsDecide,
	} {
		if err := r.Register(op, func(context.Context, json.RawMessage) (any, *Error) {
			return nil, schedulesNotOffered()
		}); err != nil {
			return err
		}
	}
	return nil
}
