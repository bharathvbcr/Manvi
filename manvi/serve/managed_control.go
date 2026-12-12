package serve

import (
	"context"
	"sort"
	"time"
)

// What a server that outlives its host needs to know about its managed jobs.
// All of it reads the runner's own table: a job is live from the moment Prepare
// registers it until its drive loop (or its abandoned preparation) closes done.

// liveJobs snapshots the jobs that have not ended, in id order. A nil runner has
// none.
func (r *ManagedRunner) liveJobs() []*managedJob {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	jobs := make([]*managedJob, 0, len(r.jobs))
	for _, j := range r.jobs {
		select {
		case <-j.done:
		default:
			jobs = append(jobs, j)
		}
	}
	r.mu.Unlock()
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].id < jobs[b].id })
	return jobs
}

// LiveJobCount is how many managed jobs have not ended.
func (r *ManagedRunner) LiveJobCount() int { return len(r.liveJobs()) }

// ActiveCount is the count of live managed jobs, active background process-group
// reapers, and armed follow-up queues that have not yet been launched.
// Finished receipts in r.history are never counted so they do not delay idle exit.
func (r *ManagedRunner) ActiveCount() int {
	if r == nil {
		return 0
	}
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneFollowsLocked(now)
	n := 0
	for _, j := range r.jobs {
		select {
		case <-j.done:
		default:
			n++
		}
	}
	for _, b := range r.blocked {
		if b != nil && b.session != nil && !b.gaveUp {
			n++
		}
	}
	for _, f := range r.follows {
		if f != nil && !f.taken {
			n++
		}
	}
	for _, m := range r.maviSessions {
		if m != nil {
			select {
			case <-m.done:
			default:
				n++
			}
		}
	}
	return n
}

// StateCounts returns the current counts of armed follow-ups and blocked or
// held checkouts in memory without blocking on provider I/O.
func (r *ManagedRunner) StateCounts() (armedFollows, blockedCheckouts int) {
	if r == nil {
		return 0, 0
	}
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneFollowsLocked(now)
	for _, f := range r.follows {
		if f != nil {
			armedFollows++
		}
	}
	for _, b := range r.blocked {
		if b != nil {
			blockedCheckouts++
		}
	}
	return armedFollows, blockedCheckouts
}

// armedFollowsLocked snapshots armed follow-ups without message bodies.
// Caller holds r.mu.
func (r *ManagedRunner) armedFollowsLocked(now time.Time) []ServeArmedFollow {
	r.pruneFollowsLocked(now)
	if len(r.follows) == 0 {
		return nil
	}
	out := make([]ServeArmedFollow, 0, len(r.follows))
	for runID, f := range r.follows {
		if f == nil {
			continue
		}
		state := "ready"
		if f.taken {
			state = "launching"
		}
		item := ServeArmedFollow{
			RunID:        runID,
			ThreadID:     f.threadID,
			Provider:     f.provider,
			Cwd:          f.cwd,
			Mode:         f.mode,
			State:        state,
			Taken:        f.taken,
			MessageBytes: len(f.message),
		}
		if !f.armedAt.IsZero() {
			item.ArmedAt = f.armedAt.Unix()
			if !f.taken && followTTL > 0 {
				item.ExpiresAt = f.armedAt.Add(followTTL).Unix()
			}
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(a, b int) bool { return out[a].RunID < out[b].RunID })
	return out
}

// blockedCheckoutsLocked snapshots held and restore-failed checkouts.
// Caller holds r.mu.
func (r *ManagedRunner) blockedCheckoutsLocked() []ServeBlockedCheckout {
	if len(r.blocked) == 0 {
		return nil
	}
	out := make([]ServeBlockedCheckout, 0, len(r.blocked))
	for _, b := range r.blocked {
		if b == nil {
			continue
		}
		entry := ServeBlockedCheckout{
			Root:  b.root,
			RunID: b.runID,
		}
		if !b.since.IsZero() {
			entry.Since = b.since.Unix()
		}
		if b.session != nil {
			entry.Kind = "hold"
			entry.GaveUp = b.gaveUp
			entry.Reason = b.holdMessage()
			entry.HasBlock = b.block
			entry.File = b.file
			entry.Nonce = b.nonce
			entry.Attempts = b.attempts
			entry.Rechecks = b.rechecks
			entry.LastClose = b.lastClose
		} else {
			entry.Kind = "restore_failed"
			entry.Reason = b.reason
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Root != out[b].Root {
			return out[a].Root < out[b].Root
		}
		if out[a].RunID != out[b].RunID {
			return out[a].RunID < out[b].RunID
		}
		if out[a].Kind != out[b].Kind {
			return out[a].Kind < out[b].Kind
		}
		return out[a].Reason < out[b].Reason
	})
	return out
}

// ArmedFollows returns compact summaries of armed follow-ups currently held by
// the runner, omitting message bodies. It acquires only r.mu and never blocks
// on provider I/O or checkoutMu.
func (r *ManagedRunner) ArmedFollows() []ServeArmedFollow {
	if r == nil {
		return nil
	}
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.armedFollowsLocked(now)
}

// BlockedCheckouts returns snapshots of checkouts currently held for an
// unconfirmed exit or blocked by a failed harness restore. It acquires only
// r.mu and never blocks on provider I/O or checkoutMu.
func (r *ManagedRunner) BlockedCheckouts() []ServeBlockedCheckout {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blockedCheckoutsLocked()
}

// State snapshots the runner's armed follow-ups (without message bodies) and
// blocked or held checkouts without blocking on provider I/O.
func (r *ManagedRunner) State() ServeStateResult {
	out := ServeStateResult{
		ArmedFollows:     []ServeArmedFollow{},
		BlockedCheckouts: []ServeBlockedCheckout{},
	}
	if r == nil {
		return out
	}
	now := r.nowTime()
	r.mu.Lock()
	follows := r.armedFollowsLocked(now)
	blocked := r.blockedCheckoutsLocked()
	r.mu.Unlock()
	if follows != nil {
		out.ArmedFollows = follows
	}
	if blocked != nil {
		out.BlockedCheckouts = blocked
	}
	return out
}

// Jobs describes the managed jobs that have not ended. It reads and changes
// nothing, so a host may ask at any time, including before it has decided
// whether it owns what it finds.
func (r *ManagedRunner) Jobs() []ServeJob {
	live := r.liveJobs()
	mavi := r.liveMaviSessions()
	out := make([]ServeJob, 0, len(live)+len(mavi))
	for _, j := range live {
		out = append(out, j.describe())
	}
	for _, m := range mavi {
		pid := 0
		if m.provider != nil {
			pid = m.provider.PID()
		}
		out = append(out, ServeJob{
			ID:        m.id,
			SessionID: m.id,
			ProcessID: pid,
			Phase:     "running",
			Provider:  m.providerName,
			Activated: true,
		})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// describe is the job's entry in serve.status.
func (j *managedJob) describe() ServeJob {
	job := ServeJob{ID: j.id, OwnerID: j.owner, SessionID: j.session}
	j.mu.Lock()
	job.Phase, job.Activated = j.phase, j.activated
	if j.provider != nil {
		job.ProcessID = j.provider.PID()
	}
	j.mu.Unlock()
	// providerName is written by the preparing goroutine without the job's lock
	// and is read only once that goroutine has said it is done with it.
	select {
	case <-j.ready:
		job.Provider = j.providerName
	default:
	}
	if status, err := j.continueStatus(); err == nil {
		job.Continue = &status
	}
	return job
}

// StopAll cancels every managed job that has not ended, the way work.runs.managed.stop
// cancels one, and waits up to wait for them to end. It returns the ids that had
// ended by then and the ids still ending. It does not close the runner: a job
// prepared afterwards runs as usual.
func (r *ManagedRunner) StopAll(ctx context.Context, wait time.Duration) (stopped, pending []string) {
	stopped, pending = []string{}, []string{}
	live := r.liveJobs()
	mavi := r.liveMaviSessions()
	for _, j := range live {
		j.cancel()
	}
	for _, m := range mavi {
		m.cancel()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	expired := false
	for _, j := range live {
		if !expired {
			select {
			case <-j.done:
			case <-timer.C:
				expired = true
			case <-ctx.Done():
				expired = true
			}
		}
		// After the wait, a job is judged by whether it has already ended.
		select {
		case <-j.done:
			stopped = append(stopped, j.id)
		default:
			pending = append(pending, j.id)
		}
	}
	for _, m := range mavi {
		if !expired {
			select {
			case <-m.done:
			case <-timer.C:
				expired = true
			case <-ctx.Done():
				expired = true
			}
		}
		select {
		case <-m.done:
			stopped = append(stopped, m.id)
		default:
			pending = append(pending, m.id)
		}
	}
	return stopped, pending
}

// liveMaviSessions snapshots live Mavi interactive sessions, in id order.
func (r *ManagedRunner) liveMaviSessions() []*maviSessionEntry {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	sessions := make([]*maviSessionEntry, 0, len(r.maviSessions))
	for _, m := range r.maviSessions {
		if m == nil {
			continue
		}
		select {
		case <-m.done:
		default:
			sessions = append(sessions, m)
		}
	}
	r.mu.Unlock()
	sort.Slice(sessions, func(a, b int) bool { return sessions[a].id < sessions[b].id })
	return sessions
}
