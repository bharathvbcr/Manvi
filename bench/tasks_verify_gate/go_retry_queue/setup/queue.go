package retryqueue

import (
	"fmt"
	"time"
)

type Job struct {
	ID       string
	Payload  string
	Attempts int
	NextRun  time.Time
}

type Queue struct {
	baseDelay   time.Duration
	maxDelay    time.Duration
	maxAttempts int
	pending     []Job
	dead        []Job
}

func New(baseDelay, maxDelay time.Duration, maxAttempts int) *Queue {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	return &Queue{
		baseDelay:   baseDelay,
		maxDelay:    maxDelay,
		maxAttempts: maxAttempts,
	}
}

func (q *Queue) Enqueue(id, payload string, now time.Time) {
	q.pending = append(q.pending, Job{
		ID:      id,
		Payload: payload,
		NextRun: now,
	})
}

func (q *Queue) Fail(id string, now time.Time) (bool, error) {
	for i := range q.pending {
		if q.pending[i].ID == id {
			q.pending[i].Attempts++
			// Bug: uses > instead of >= and forgets to remove dead-lettered job from pending.
			if q.pending[i].Attempts > q.maxAttempts {
				q.dead = append(q.dead, q.pending[i])
				return true, nil
			}
			q.pending[i].NextRun = now.Add(NextDelay(q.baseDelay, q.maxDelay, q.pending[i].Attempts))
			return false, nil
		}
	}
	return false, fmt.Errorf("unknown job %q", id)
}

func (q *Queue) Due(now time.Time) []Job {
	var out []Job
	for _, j := range q.pending {
		if j.NextRun.Before(now) {
			out = append(out, j)
		}
	}
	return out
}

func (q *Queue) DeadLetters() []Job {
	out := make([]Job, len(q.dead))
	copy(out, q.dead)
	return out
}
