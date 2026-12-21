package serve

import (
	"container/list"
	"time"
)

// Tunable bounds for untaken armed follow-ups and post-run receipt history.
// Package variables so tests can shorten them.
var (
	followTTL         = 30 * time.Minute
	maxArmedFollows   = 64
	historyTTL        = time.Hour
	maxHistoryEntries = 256
)

// continueReceiptSnapshot is the immutable post-run outcome of one continuation
// request_id kept in ManagedRunner.history after the heavy *managedJob is swept.
type continueReceiptSnapshot struct {
	digest string
	turn   int
	err    *Error
}

// runHistoryEntry is the compact post-run receipt retained in ManagedRunner.history
// once a job ends or is swept from r.jobs. It deliberately drops job.output,
// callbacks, provider references, and other heavy state.
type runHistoryEntry struct {
	id                       string
	recordedAt               time.Time
	elem                     *list.Element
	hasCont                  bool
	turns                    int
	maxTurns                 int
	unresolved               bool
	lastRefusal              *ContinueRefusal
	receipts                 map[string]continueReceiptSnapshot
	stalled                  bool
	noProgressSteps          int
	repeated                 bool
	truncatedBySteps         bool
	costUSD                  float64
	budgetExceeded           bool
	resourceTier             ResourceTier
	resourceDirectives       []string
	resourceHint             string
	resourceReasons          []string
	resourceRecommendedFlags []string
	forgeOffloadStatus       string
	followUnkept             bool
}

func (r *ManagedRunner) nowTime() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

// pruneFollowsLocked removes expired untaken entries from r.follows.
// Entries with a zero armedAt are left untouched (e.g. synthetic test fixtures).
// r.mu must be held.
func (r *ManagedRunner) pruneFollowsLocked(now time.Time) {
	if followTTL <= 0 || len(r.follows) == 0 {
		return
	}
	for id, f := range r.follows {
		if f == nil {
			delete(r.follows, id)
			continue
		}
		if !f.taken && !f.armedAt.IsZero() && now.Sub(f.armedAt) >= followTTL {
			delete(r.follows, id)
		}
	}
}

// evictOldestUntakenFollowLocked evicts the oldest untaken follow-up entry
// (smallest armedAt, tie-breaking by run ID) when r.follows is at or above
// maxArmedFollows. Returns false if no untaken entry exists to evict.
// r.mu must be held.
func (r *ManagedRunner) evictOldestUntakenFollowLocked() bool {
	if maxArmedFollows <= 0 || len(r.follows) < maxArmedFollows {
		return false
	}
	oldestID := ""
	var oldestAt time.Time
	for id, f := range r.follows {
		if f == nil || f.taken {
			continue
		}
		if oldestID == "" || f.armedAt.Before(oldestAt) || (f.armedAt.Equal(oldestAt) && id < oldestID) {
			oldestID = id
			oldestAt = f.armedAt
		}
	}
	if oldestID == "" {
		return false
	}
	delete(r.follows, oldestID)
	return true
}

// snapshotJobHistory builds an immutable compact receipt from a finished job.
// Must NOT be called while holding r.mu (acquires job.mu).
func snapshotJobHistory(job *managedJob) *runHistoryEntry {
	if job == nil || job.id == "" {
		return nil
	}
	job.mu.Lock()
	entry := &runHistoryEntry{
		id:           job.id,
		followUnkept: job.followUnkept,
	}
	if c := job.cont; c != nil {
		entry.hasCont = true
		entry.turns = c.turns
		entry.maxTurns = 1 + c.max
		entry.unresolved = c.unresolved
		if c.lastRefusal != nil {
			entry.lastRefusal = &ContinueRefusal{
				RequestID: c.lastRefusalRequestID,
				Code:      c.lastRefusal.Code,
				Message:   c.lastRefusal.Message,
				Retryable: c.lastRefusal.Retryable,
			}
		}
		if len(c.receipts) > 0 {
			entry.receipts = make(map[string]continueReceiptSnapshot, len(c.receipts))
			for reqID, rc := range c.receipts {
				if rc == nil {
					continue
				}
				var rcErr *Error
				select {
				case <-rc.done:
					if rc.err != nil {
						copied := *rc.err
						rcErr = &copied
					}
				default:
					rcErr = runEnded("the managed run ended before the follow-up completed")
				}
				entry.receipts[reqID] = continueReceiptSnapshot{
					digest: rc.digest,
					turn:   rc.turn,
					err:    rcErr,
				}
			}
		}
	}
	sup := job.supervisor
	job.mu.Unlock()
	if sup != nil {
		snap := sup.Snapshot()
		entry.stalled = snap.Stalled
		entry.noProgressSteps = snap.NoProgressSteps
		entry.repeated = snap.Repeated
		entry.truncatedBySteps = snap.TruncatedBySteps
		entry.costUSD = snap.CostUSD
		entry.budgetExceeded = snap.BudgetExceeded
		entry.resourceTier = snap.ResourceTier
		entry.resourceDirectives = snap.ResourceDirectives
		entry.resourceHint = snap.ResourceHint
		entry.resourceReasons = snap.ResourceReasons
		entry.resourceRecommendedFlags = snap.ResourceRecommendedFlags
		entry.forgeOffloadStatus = snap.ForgeOffloadStatus
	}
	return entry
}

// recordHistory snapshots job into r.history under r.mu.
func (r *ManagedRunner) recordHistory(job *managedJob) {
	entry := snapshotJobHistory(job)
	if entry == nil {
		return
	}
	now := r.nowTime()
	r.mu.Lock()
	r.putHistoryLocked(entry, now)
	r.mu.Unlock()
}

// recordHistoryIfAbsent archives job into r.history only if no entry for job.id
// already exists. Used when Prepare sweeps an ended job that was not archived
// by drive/prepare (for example, a synthetic test job).
func (r *ManagedRunner) recordHistoryIfAbsent(job *managedJob) {
	if job == nil || job.id == "" {
		return
	}
	r.mu.Lock()
	_, exists := r.history[job.id]
	r.mu.Unlock()
	if exists {
		return
	}
	entry := snapshotJobHistory(job)
	if entry == nil {
		return
	}
	now := r.nowTime()
	r.mu.Lock()
	if _, exists := r.history[job.id]; !exists {
		r.putHistoryLocked(entry, now)
	}
	r.mu.Unlock()
}

// pruneHistoryLocked drops entries older than historyTTL. r.mu must be held.
func (r *ManagedRunner) pruneHistoryLocked(now time.Time) {
	if historyTTL <= 0 || r.historyOrder == nil {
		return
	}
	for elem := r.historyOrder.Front(); elem != nil; {
		next := elem.Next()
		entry, ok := elem.Value.(*runHistoryEntry)
		if !ok || entry == nil || now.Sub(entry.recordedAt) >= historyTTL {
			r.historyOrder.Remove(elem)
			if ok && entry != nil {
				delete(r.history, entry.id)
			}
		}
		elem = next
	}
}

// putHistoryLocked inserts or replaces entry in the bounded LRU+TTL history.
// r.mu must be held.
func (r *ManagedRunner) putHistoryLocked(entry *runHistoryEntry, now time.Time) {
	if r.history == nil {
		r.history = make(map[string]*runHistoryEntry)
	}
	if r.historyOrder == nil {
		r.historyOrder = list.New()
	}
	r.pruneHistoryLocked(now)
	if old := r.history[entry.id]; old != nil && old.elem != nil {
		r.historyOrder.Remove(old.elem)
	}
	entry.recordedAt = now
	entry.elem = r.historyOrder.PushBack(entry)
	r.history[entry.id] = entry
	for maxHistoryEntries > 0 && len(r.history) > maxHistoryEntries {
		front := r.historyOrder.Front()
		if front == nil {
			break
		}
		r.historyOrder.Remove(front)
		if evicted, ok := front.Value.(*runHistoryEntry); ok && evicted != nil {
			delete(r.history, evicted.id)
		}
	}
}

// lookupHistoryLocked returns the non-expired history entry for id and marks it
// most-recently-used. r.mu must be held.
func (r *ManagedRunner) lookupHistoryLocked(id string, now time.Time) *runHistoryEntry {
	if r.history == nil {
		return nil
	}
	entry := r.history[id]
	if entry == nil {
		return nil
	}
	if historyTTL > 0 && now.Sub(entry.recordedAt) >= historyTTL {
		if entry.elem != nil && r.historyOrder != nil {
			r.historyOrder.Remove(entry.elem)
		}
		delete(r.history, id)
		return nil
	}
	if entry.elem != nil && r.historyOrder != nil {
		r.historyOrder.MoveToBack(entry.elem)
	}
	return entry
}

func (h *runHistoryEntry) applyTelemetry(res *ManagedContinueResult) {
	if h == nil || res == nil {
		return
	}
	res.Stalled = h.stalled
	res.NoProgressSteps = h.noProgressSteps
	res.Repeated = h.repeated
	res.TruncatedBySteps = h.truncatedBySteps
	res.CostUSD = h.costUSD
	res.BudgetExceeded = h.budgetExceeded
	res.ResourceTier = h.resourceTier
	res.ResourceDirectives = h.resourceDirectives
	res.ResourceHint = h.resourceHint
	res.ResourceReasons = h.resourceReasons
	res.ResourceRecommendedFlags = h.resourceRecommendedFlags
	res.ForgeOffloadStatus = h.forgeOffloadStatus
}

func (h *runHistoryEntry) continueStatus() (ManagedContinueResult, error) {
	if !h.hasCont {
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	state := "ended"
	if h.unresolved {
		state = "unresolved"
	}
	res := ManagedContinueResult{
		State:    state,
		Turn:     h.turns,
		MaxTurns: h.maxTurns,
	}
	if h.lastRefusal != nil {
		copied := *h.lastRefusal
		res.LastRefusal = &copied
	}
	h.applyTelemetry(&res)
	return res, nil
}

func (h *runHistoryEntry) continueSend(requestID, digest string) (ManagedContinueResult, error) {
	if !h.hasCont {
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	if rc, ok := h.receipts[requestID]; ok {
		if rc.digest != digest {
			return ManagedContinueResult{}, badRequest("request_id %q already carried a different follow-up", requestID)
		}
		if rc.err != nil {
			return ManagedContinueResult{}, rc.err
		}
		res := ManagedContinueResult{
			State:     "delivered",
			RequestID: requestID,
			Turn:      rc.turn,
			MaxTurns:  h.maxTurns,
		}
		h.applyTelemetry(&res)
		return res, nil
	}
	if h.unresolved {
		return ManagedContinueResult{}, &Error{
			Code:    ErrContinueUnresolved,
			Message: "an earlier follow-up's delivery is unresolved, so no further follow-up is sent",
		}
	}
	return ManagedContinueResult{}, runEnded("the managed run no longer takes follow-ups")
}

func (h *runHistoryEntry) applyQueueAction() (ManagedContinueResult, error) {
	if !h.hasCont {
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	if h.unresolved {
		return ManagedContinueResult{}, &Error{
			Code:    ErrContinueUnresolved,
			Message: "an earlier follow-up's delivery is unresolved, so no further follow-up is sent",
		}
	}
	return ManagedContinueResult{}, runEnded("the managed run no longer takes follow-ups")
}
