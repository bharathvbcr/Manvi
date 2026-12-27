package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

const (
	// OpBudgetRegister registers or updates a shared spend budget group.
	OpBudgetRegister = "work.budget.register"
	// OpBudgetStatus reads the current spend and exhaustion status of a budget group.
	OpBudgetStatus = "work.budget.status"
	// OpBudgetRecord records spend against a budget group and cancels all active
	// lanes in that group when aggregate spend reaches max_budget_usd.
	OpBudgetRecord = "work.budget.record"
	// OpBudgetRelease removes a budget group once its orchestrator has finished.
	OpBudgetRelease = "work.budget.release"

	// ErrBudgetExceeded is returned when a run or budget group has reached its
	// configured dollar ceiling. Not retryable without raising the cap.
	ErrBudgetExceeded = "E_BUDGET_EXCEEDED"

	// BudgetPoolEvidenceType is the dc-store evidence row type for durable
	// BudgetPool group registrations, spend increments, and releases.
	BudgetPoolEvidenceType = "waylode.budget.pool"
	// BudgetPoolEvidenceTaskID is the synthetic task_id used to store and query
	// durable BudgetPool evidence records in dc-store.
	BudgetPoolEvidenceTaskID = "__waylode_budget_pool__"
)

const budgetPoolEvidenceVersion = 1

// budgetPoolStoreTimeout bounds one budget pool write to dc-store, which is made
// under the pool's lock. It is a variable so the tests can allow for a slow
// first start of the store.
var budgetPoolStoreTimeout = 5 * time.Second

// budgetPoolStartupTimeout bounds the read that restores the pool when serve
// starts. It is often the first call to the store, so it pays for starting
// dcstore and creating or migrating its database: 11 s was seen on a loaded
// Windows runner. Giving up ends serve, and no lock is held while it waits.
const budgetPoolStartupTimeout = 30 * time.Second

type budgetPoolRecord struct {
	V            uint32  `json:"v"`
	Action       string  `json:"action"` // "register" | "spend" | "release"
	GroupID      string  `json:"group_id"`
	MaxBudgetUSD float64 `json:"max_budget_usd,omitempty"`
	SpentUSD     float64 `json:"spent_usd,omitempty"`
	DeltaUSD     float64 `json:"delta_usd,omitempty"`
	Exhausted    bool    `json:"exhausted,omitempty"`
	RecordedAtMs uint64  `json:"recorded_at_ms"`
}

const maxBudgetUSD = 1_000_000.0

// BudgetRegisterParams is work.budget.register's request.
type BudgetRegisterParams struct {
	GroupID      string  `json:"group_id"`
	MaxBudgetUSD float64 `json:"max_budget_usd"`
}

// BudgetStatusParams is work.budget.status's request.
type BudgetStatusParams struct {
	GroupID string `json:"group_id"`
}

// BudgetRecordParams is work.budget.record's request.
type BudgetRecordParams struct {
	GroupID string  `json:"group_id"`
	RunID   string  `json:"run_id,omitempty"`
	CostUSD float64 `json:"cost_usd"`
}

// BudgetReleaseParams is work.budget.release's request.
type BudgetReleaseParams struct {
	GroupID string `json:"group_id"`
}

// BudgetGroupStatus is the answer to work.budget.register, .status, and .record.
type BudgetGroupStatus struct {
	GroupID      string  `json:"group_id"`
	MaxBudgetUSD float64 `json:"max_budget_usd"`
	SpentUSD     float64 `json:"spent_usd"`
	RemainingUSD float64 `json:"remaining_usd"`
	ActiveRuns   int     `json:"active_runs"`
	Exhausted    bool    `json:"exhausted"`
}

func budgetExceeded(format string, args ...any) *Error {
	return &Error{Code: ErrBudgetExceeded, Message: fmt.Sprintf(format, args...)}
}

func validateBudgetAmount(field string, v float64, allowZero bool) *Error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return badRequest("%s must be a finite dollar amount", field)
	}
	if allowZero {
		if v < 0 {
			return badRequest("%s must be non-negative", field)
		}
	} else if v <= 0 {
		return badRequest("%s must be greater than zero", field)
	}
	if v > maxBudgetUSD {
		return badRequest("%s exceeds the %.2f USD ceiling", field, maxBudgetUSD)
	}
	return nil
}

type budgetGroup struct {
	id           string
	maxBudgetUSD float64
	spentUSD     float64
	exhausted    bool
	lanes        map[string]context.CancelFunc
}

func (g *budgetGroup) status() BudgetGroupStatus {
	rem := g.maxBudgetUSD - g.spentUSD
	if rem < 0 {
		rem = 0
	}
	return BudgetGroupStatus{
		GroupID:      g.id,
		MaxBudgetUSD: g.maxBudgetUSD,
		SpentUSD:     g.spentUSD,
		RemainingUSD: rem,
		ActiveRuns:   len(g.lanes),
		Exhausted:    g.exhausted,
	}
}

// BudgetPool tracks aggregate USD spend across grouped managed and Mavi runs
// (waves, campaigns, Best-of-N races). When combined spend across child runs
// reaches max_budget_usd, the pool marks the group exhausted, cancels every
// active lane in the group, and refuses further launches or continuations.
type BudgetPool struct {
	mu     sync.Mutex
	groups map[string]*budgetGroup
	store  budgetEvidenceStore
}

// NewBudgetPool constructs an empty in-memory BudgetPool.
func NewBudgetPool() *BudgetPool {
	return &BudgetPool{groups: make(map[string]*budgetGroup)}
}

// NewBudgetPoolWithStore constructs a BudgetPool backed by dc-store evidence
// records and hydrates any active groups persisted prior to restart.
func NewBudgetPoolWithStore(ctx context.Context, evStore budgetEvidenceStore) (*BudgetPool, error) {
	p := &BudgetPool{
		groups: make(map[string]*budgetGroup),
		store:  evStore,
	}
	if evStore != nil {
		if err := p.hydrate(ctx); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// restoreBudgetPool restores the pool through a client of its own. The shared
// client's Timeout (10 s by default) applies under any longer context, so it
// would end the read early, and raising it would loosen every other store call.
// The pool then writes through the shared client.
func restoreBudgetPool(ctx context.Context, client *store.Client) (*BudgetPool, error) {
	reader := store.New(client.Binary, client.DB)
	reader.Timeout = budgetPoolStartupTimeout
	defer reader.Close()
	pool, err := NewBudgetPoolWithStore(ctx, reader)
	if err != nil {
		return nil, err
	}
	pool.store = client
	return pool, nil
}

func (p *BudgetPool) hydrate(ctx context.Context) error {
	if p.store == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, budgetPoolStartupTimeout)
	defer cancel()
	rows, truncated, err := p.store.EvidenceList(callCtx, BudgetPoolEvidenceTaskID)
	if err != nil {
		return fmt.Errorf("hydrate budget pool from dc-store: %w", err)
	}
	if truncated {
		// The list drops the oldest rows first, which are the registrations and
		// early spend: replaying the rest would lose exhausted groups and spend.
		return fmt.Errorf("hydrate budget pool from dc-store: %s evidence exceeds one list; refusing to restore groups from a partial history", BudgetPoolEvidenceType)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, row := range rows {
		if row.Type != BudgetPoolEvidenceType {
			continue
		}
		var rec budgetPoolRecord
		if err := json.Unmarshal(row.DataJSON, &rec); err != nil {
			return fmt.Errorf("decode persisted budget pool record: %w", err)
		}
		if rec.GroupID == "" {
			continue
		}
		switch rec.Action {
		case "register":
			g := p.groups[rec.GroupID]
			if g == nil {
				g = &budgetGroup{
					id:           rec.GroupID,
					maxBudgetUSD: rec.MaxBudgetUSD,
					spentUSD:     rec.SpentUSD,
					exhausted:    rec.Exhausted || rec.SpentUSD >= rec.MaxBudgetUSD,
					lanes:        make(map[string]context.CancelFunc),
				}
				p.groups[rec.GroupID] = g
			} else {
				g.maxBudgetUSD = rec.MaxBudgetUSD
				g.exhausted = rec.Exhausted || g.spentUSD >= g.maxBudgetUSD
			}
		case "spend":
			g := p.groups[rec.GroupID]
			if g == nil {
				g = &budgetGroup{
					id:           rec.GroupID,
					maxBudgetUSD: rec.MaxBudgetUSD,
					lanes:        make(map[string]context.CancelFunc),
				}
				p.groups[rec.GroupID] = g
			}
			if rec.SpentUSD > g.spentUSD {
				g.spentUSD = rec.SpentUSD
			} else if rec.DeltaUSD > 0 {
				g.spentUSD += rec.DeltaUSD
			}
			if rec.Exhausted || (g.maxBudgetUSD > 0 && g.spentUSD >= g.maxBudgetUSD) {
				g.exhausted = true
			}
		case "release":
			delete(p.groups, rec.GroupID)
		}
	}
	return nil
}

// persistRecordLocked keeps its caller's values but not its cancellation: spend
// that happened is recorded even when the run that spent it is ending.
func (p *BudgetPool) persistRecordLocked(ctx context.Context, rec budgetPoolRecord) *Error {
	if p.store == nil {
		return nil
	}
	rec.V = budgetPoolEvidenceVersion
	rec.RecordedAtMs = uint64(max(0, time.Now().UnixMilli()))
	raw, err := json.Marshal(rec)
	if err != nil {
		return &Error{Code: ErrInternal, Message: fmt.Sprintf("encode budget pool record: %v", err)}
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budgetPoolStoreTimeout)
	defer cancel()
	if _, err := p.store.EvidenceAppend(callCtx, BudgetPoolEvidenceType, BudgetPoolEvidenceTaskID, "", "", raw); err != nil {
		return &Error{Code: ErrInternal, Message: fmt.Sprintf("persist budget pool record in dc-store: %v", err)}
	}
	return nil
}

// Register creates or updates a budget group with the given dollar cap.
func (p *BudgetPool) Register(ctx context.Context, groupID string, maxUSD float64) (BudgetGroupStatus, *Error) {
	if !managedID(groupID) {
		return BudgetGroupStatus{}, badRequest("budget group_id must be a valid identifier")
	}
	if err := validateBudgetAmount("max_budget_usd", maxUSD, false); err != nil {
		return BudgetGroupStatus{}, err
	}
	p.mu.Lock()
	g := p.groups[groupID]
	var prevMax float64
	var prevExhausted bool
	existed := g != nil
	if g == nil {
		g = &budgetGroup{
			id:           groupID,
			maxBudgetUSD: maxUSD,
			lanes:        make(map[string]context.CancelFunc),
		}
		p.groups[groupID] = g
	} else {
		prevMax = g.maxBudgetUSD
		prevExhausted = g.exhausted
		g.maxBudgetUSD = maxUSD
		g.exhausted = g.spentUSD >= g.maxBudgetUSD
	}
	if perr := p.persistRecordLocked(ctx, budgetPoolRecord{
		Action:       "register",
		GroupID:      groupID,
		MaxBudgetUSD: g.maxBudgetUSD,
		SpentUSD:     g.spentUSD,
		Exhausted:    g.exhausted,
	}); perr != nil {
		if !existed {
			delete(p.groups, groupID)
		} else {
			g.maxBudgetUSD = prevMax
			g.exhausted = prevExhausted
		}
		p.mu.Unlock()
		return BudgetGroupStatus{}, perr
	}
	var toCancel []context.CancelFunc
	if g.exhausted {
		toCancel = drainCancels(g)
	}
	st := g.status()
	p.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	return st, nil
}

// Status returns the current status of groupID.
func (p *BudgetPool) Status(groupID string) (BudgetGroupStatus, *Error) {
	if !managedID(groupID) {
		return BudgetGroupStatus{}, badRequest("budget group_id must be a valid identifier")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.groups[groupID]
	if g == nil {
		return BudgetGroupStatus{}, badRequest("unknown budget group %q", groupID)
	}
	return g.status(), nil
}

// Release removes a budget group and cancels any lanes still registered on it.
func (p *BudgetPool) Release(ctx context.Context, groupID string) *Error {
	if !managedID(groupID) {
		return badRequest("budget group_id must be a valid identifier")
	}
	p.mu.Lock()
	g := p.groups[groupID]
	var toCancel []context.CancelFunc
	if g != nil {
		if perr := p.persistRecordLocked(ctx, budgetPoolRecord{
			Action:  "release",
			GroupID: groupID,
		}); perr != nil {
			p.mu.Unlock()
			return perr
		}
		toCancel = drainCancels(g)
		delete(p.groups, groupID)
	}
	p.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	return nil
}

// CheckAdmission refuses a launch or continuation when groupID is exhausted.
// An unregistered groupID is also refused so callers never silently run
// unbounded under a misspelled group name.
func (p *BudgetPool) CheckAdmission(groupID string) *Error {
	if p == nil || groupID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.groups[groupID]
	if g == nil {
		return badRequest("budget group %q is not registered; call %s first", groupID, OpBudgetRegister)
	}
	if g.exhausted || g.spentUSD >= g.maxBudgetUSD {
		g.exhausted = true
		return budgetExceeded("budget group %q reached its $%.4f ceiling (spent $%.4f)", groupID, g.maxBudgetUSD, g.spentUSD)
	}
	return nil
}

// AttachRun registers a live lane's cancel func under groupID. If the group is
// already exhausted, it returns ErrBudgetExceeded without attaching.
func (p *BudgetPool) AttachRun(groupID, runID string, cancel context.CancelFunc) *Error {
	if p == nil || groupID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.groups[groupID]
	if g == nil {
		return badRequest("budget group %q is not registered; call %s first", groupID, OpBudgetRegister)
	}
	if g.exhausted || g.spentUSD >= g.maxBudgetUSD {
		g.exhausted = true
		return budgetExceeded("budget group %q reached its $%.4f ceiling (spent $%.4f)", groupID, g.maxBudgetUSD, g.spentUSD)
	}
	if cancel != nil {
		g.lanes[runID] = cancel
	}
	return nil
}

// DetachRun removes a finished lane from groupID.
func (p *BudgetPool) DetachRun(groupID, runID string) {
	if p == nil || groupID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.groups[groupID]; g != nil {
		delete(g.lanes, runID)
	}
}

// RecordSpend adds deltaUSD to groupID. If aggregate spend reaches or exceeds
// max_budget_usd, the group is marked exhausted and every attached lane's
// cancel func is invoked outside the pool lock.
func (p *BudgetPool) RecordSpend(ctx context.Context, groupID, _ string, deltaUSD float64) (BudgetGroupStatus, bool, *Error) {
	if p == nil || groupID == "" {
		return BudgetGroupStatus{}, false, nil
	}
	if err := validateBudgetAmount("cost_usd", deltaUSD, true); err != nil {
		return BudgetGroupStatus{}, false, err
	}
	p.mu.Lock()
	g := p.groups[groupID]
	if g == nil {
		p.mu.Unlock()
		return BudgetGroupStatus{}, false, badRequest("unknown budget group %q", groupID)
	}
	prevSpent := g.spentUSD
	prevExhausted := g.exhausted
	g.spentUSD += deltaUSD
	tripped := false
	if g.spentUSD >= g.maxBudgetUSD {
		g.exhausted = true
		tripped = true
	}
	if perr := p.persistRecordLocked(ctx, budgetPoolRecord{
		Action:       "spend",
		GroupID:      groupID,
		MaxBudgetUSD: g.maxBudgetUSD,
		SpentUSD:     g.spentUSD,
		DeltaUSD:     deltaUSD,
		Exhausted:    g.exhausted,
	}); perr != nil {
		g.spentUSD = prevSpent
		g.exhausted = prevExhausted
		p.mu.Unlock()
		return BudgetGroupStatus{}, false, perr
	}
	var toCancel []context.CancelFunc
	if tripped {
		toCancel = drainCancels(g)
	}
	st := g.status()
	p.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	return st, tripped, nil
}

func drainCancels(g *budgetGroup) []context.CancelFunc {
	if len(g.lanes) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(g.lanes))
	for id, fn := range g.lanes {
		if fn != nil {
			cancels = append(cancels, fn)
		}
		delete(g.lanes, id)
	}
	return cancels
}

// Wire handlers on ManagedRunner so WorkbenchModule can register them cleanly.

func (r *ManagedRunner) BudgetRegister(ctx context.Context, raw json.RawMessage) (BudgetGroupStatus, *Error) {
	var in BudgetRegisterParams
	if e := decodeParams(raw, OpBudgetRegister, &in); e != nil {
		return BudgetGroupStatus{}, e
	}
	return r.budgetPool().Register(ctx, in.GroupID, in.MaxBudgetUSD)
}

func (r *ManagedRunner) BudgetStatus(raw json.RawMessage) (BudgetGroupStatus, *Error) {
	var in BudgetStatusParams
	if e := decodeParams(raw, OpBudgetStatus, &in); e != nil {
		return BudgetGroupStatus{}, e
	}
	return r.budgetPool().Status(in.GroupID)
}

func (r *ManagedRunner) BudgetRecord(ctx context.Context, raw json.RawMessage) (BudgetGroupStatus, *Error) {
	var in BudgetRecordParams
	if e := decodeParams(raw, OpBudgetRecord, &in); e != nil {
		return BudgetGroupStatus{}, e
	}
	st, _, err := r.budgetPool().RecordSpend(ctx, in.GroupID, in.RunID, in.CostUSD)
	return st, err
}

func (r *ManagedRunner) BudgetRelease(ctx context.Context, raw json.RawMessage) *Error {
	var in BudgetReleaseParams
	if e := decodeParams(raw, OpBudgetRelease, &in); e != nil {
		return e
	}
	return r.budgetPool().Release(ctx, in.GroupID)
}
