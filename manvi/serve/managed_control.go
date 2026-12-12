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
func (r *ManagedRunner) ActiveCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneExpiredFollowsLocked(r.currentTime())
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
	return n
}

// StateCounts returns the current counts of armed follow-ups and blocked or
// held checkouts in memory without blocking on provider I/O.
func (r *ManagedRunner) StateCounts() (armedFollows, blockedCheckouts int) {
	if r == nil {
		return 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneExpiredFollowsLocked(r.currentTime())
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
	r.mu.Lock()
	now := r.currentTime()
	r.pruneExpiredFollowsLocked(now)
	for runID, f := range r.follows {
		if f == nil {
			continue
		}
		item := ServeArmedFollow{
			RunID:        runID,
			ThreadID:     f.threadID,
			Provider:     f.provider,
			Cwd:          f.cwd,
			Mode:         f.mode,
			Taken:        f.taken,
			MessageBytes: len(f.message),
		}
		if !f.armedAt.IsZero() {
			item.ArmedAt = f.armedAt.Unix()
			if !f.taken && armedFollowTTL > 0 {
				item.ExpiresAt = f.armedAt.Add(armedFollowTTL).Unix()
			}
		}
		out.ArmedFollows = append(out.ArmedFollows, item)
	}
	for _, b := range r.blocked {
		if b == nil {
			continue
		}
		if b.session != nil {
			item := ServeBlockedCheckout{
				Kind:      "hold",
				RunID:     b.runID,
				Root:      b.root,
				Reason:    b.holdMessage(),
				HasBlock:  b.block,
				File:      b.file,
				Nonce:     b.nonce,
				GaveUp:    b.gaveUp,
				Attempts:  b.attempts,
				Rechecks:  b.rechecks,
				LastClose: b.lastClose,
			}
			if !b.since.IsZero() {
				item.Since = b.since.Unix()
			}
			out.BlockedCheckouts = append(out.BlockedCheckouts, item)
			continue
		}
		out.BlockedCheckouts = append(out.BlockedCheckouts, ServeBlockedCheckout{
			Kind:   "restore_failed",
			Root:   b.root,
			Reason: b.reason,
		})
	}
	r.mu.Unlock()
	sort.Slice(out.ArmedFollows, func(i, j int) bool {
		return out.ArmedFollows[i].RunID < out.ArmedFollows[j].RunID
	})
	sort.Slice(out.BlockedCheckouts, func(i, j int) bool {
		a, b := out.BlockedCheckouts[i], out.BlockedCheckouts[j]
		if a.Root != b.Root {
			return a.Root < b.Root
		}
		if a.RunID != b.RunID {
			return a.RunID < b.RunID
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Reason < b.Reason
	})
	return out
}

// Jobs describes the managed jobs that have not ended. It reads and changes
// nothing, so a host may ask at any time, including before it has decided
// whether it owns what it finds.
func (r *ManagedRunner) Jobs() []ServeJob {
	live := r.liveJobs()
	out := make([]ServeJob, 0, len(live))
	for _, j := range live {
		out = append(out, j.describe())
	}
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
	for _, j := range live {
		j.cancel()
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
	return stopped, pending
}
