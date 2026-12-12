package serve

import (
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestArmedFollowTTLSweptOnPrepare(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	runner := capacityRunner(t)
	runner.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	// Untaken entry is swept during an unrelated Prepare after followTTL, while a
	// taken entry (actively launching) is preserved.
	runner.mu.Lock()
	runner.follows["run-prep-sweep"] = &armedFollow{
		threadID: "t2",
		message:  "stale",
		provider: "codex",
		cwd:      "/tmp/wt",
		mode:     "ask",
		armedAt:  now,
	}
	runner.follows["run-taken"] = &armedFollow{
		threadID: "t3",
		message:  "launching",
		provider: "codex",
		cwd:      "/tmp/wt",
		mode:     "ask",
		taken:    true,
		armedAt:  now,
	}
	runner.mu.Unlock()

	advance(followTTL + time.Second)
	_, _ = runner.Prepare(t.Context(), managedPrepareInput("unrelated"))

	runner.mu.Lock()
	_, stalePresent := runner.follows["run-prep-sweep"]
	_, takenPresent := runner.follows["run-taken"]
	runner.mu.Unlock()
	if stalePresent {
		t.Fatal("expired untaken follow-up was not swept during Prepare")
	}
	if !takenPresent {
		t.Fatal("taken follow-up was unexpectedly swept by untaken TTL")
	}
}

func TestManagedJobClearsHeavyBuffersOnEnd(t *testing.T) {
	runner := capacityRunner(t)

	job := &managedJob{
		id:            "run-buf",
		done:          make(chan struct{}),
		ready:         make(chan struct{}),
		callbacks:     map[string]*managedCallback{"cb-1": {}},
		tools:         []codingagent.Tool{{ID: "tool-1", Name: "bash"}},
		followMessage: "queued follow-up text",
	}
	job.output.WriteString("some large turn output payload")

	runner.markJobEnded(job)

	select {
	case <-job.done:
	default:
		t.Fatal("markJobEnded did not close job.done")
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.output.Len() != 0 {
		t.Fatalf("job.output not cleared: len=%d", job.output.Len())
	}
	if job.tools != nil {
		t.Fatalf("job.tools not cleared: %+v", job.tools)
	}
	if job.callbacks != nil {
		t.Fatalf("job.callbacks not cleared: %+v", job.callbacks)
	}
	if job.followMessage != "" {
		t.Fatalf("job.followMessage not cleared: %q", job.followMessage)
	}
}
