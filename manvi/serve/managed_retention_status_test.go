package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

func TestArmedFollowTTLSweptOnFollowAndPrepare(t *testing.T) {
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

	// 1. Untaken entry is visible before TTL and swept during Follow after TTL.
	runner.mu.Lock()
	runner.follows["run-follow-sweep"] = &armedFollow{
		threadID: "t1",
		message:  "continue",
		provider: "codex",
		cwd:      "/tmp/wt",
		mode:     "ask",
		armedAt:  now,
	}
	runner.mu.Unlock()

	res, err := runner.Follow(json.RawMessage(`{"id":"run-follow-sweep"}`))
	if err != nil || res.State != "ready" {
		t.Fatalf("Follow before TTL = %+v, %v; want state=ready", res, err)
	}

	advance(armedFollowTTL + time.Second)
	if res, err := runner.Follow(json.RawMessage(`{"id":"run-follow-sweep"}`)); err == nil {
		t.Fatalf("Follow after TTL = %+v, want error", res)
	}
	runner.mu.Lock()
	_, stillThere := runner.follows["run-follow-sweep"]
	runner.mu.Unlock()
	if stillThere {
		t.Fatal("expired untaken follow-up was not swept during Follow")
	}

	// 2. Untaken entry is swept during an unrelated Prepare after TTL, while a
	// taken entry (actively launching) is preserved.
	clockMu.Lock()
	armedTime := now
	clockMu.Unlock()
	runner.mu.Lock()
	runner.follows["run-prep-sweep"] = &armedFollow{
		threadID: "t2",
		message:  "stale",
		provider: "codex",
		cwd:      "/tmp/wt",
		mode:     "ask",
		armedAt:  armedTime,
	}
	runner.follows["run-taken"] = &armedFollow{
		threadID: "t3",
		message:  "launching",
		provider: "codex",
		cwd:      "/tmp/wt",
		mode:     "ask",
		taken:    true,
		armedAt:  armedTime,
	}
	runner.mu.Unlock()

	advance(armedFollowTTL + time.Second)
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
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	runner := capacityRunner(t)
	runner.now = func() time.Time { return now }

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
	if !job.endedAt.Equal(now) {
		t.Fatalf("endedAt = %v, want %v", job.endedAt, now)
	}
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

func TestEndedJobRetentionPreservesContinueReceiptAndStopSemantics(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	runner, err := NewManagedRunner(client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("no provider needed")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	runner.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(func() { _ = runner.Close() })

	// Install an ended job carrying an E_CONTINUE_UNRESOLVED receipt.
	cont := newContinuation(2)
	msg := "retry me"
	sum := sha256.Sum256([]byte(msg))
	rc := &continueReceipt{
		digest: hex.EncodeToString(sum[:]),
		turn:   2,
		done:   make(chan struct{}),
	}
	rc.finish(&Error{Code: ErrContinueUnresolved, Message: "turn outcome unresolved"})
	cont.unresolved = true
	cont.ended = true
	cont.receipts["req-1"] = rc

	endedJob := &managedJob{
		id:          "ended-continue",
		done:        make(chan struct{}),
		ready:       make(chan struct{}),
		maxContinue: 2,
		cont:        cont,
	}
	runner.markJobEnded(endedJob)
	runner.mu.Lock()
	runner.jobs[endedJob.id] = endedJob
	runner.mu.Unlock()

	// Unrelated Prepare within TTL must NOT evict the ended job.
	_, _ = runner.Prepare(t.Context(), managedPrepareInput("unrelated-1"))

	if runner.LiveJobCount() != 0 {
		t.Fatalf("LiveJobCount = %d, want 0", runner.LiveJobCount())
	}
	if jobs := runner.Jobs(); len(jobs) != 0 {
		t.Fatalf("Jobs() = %+v, want empty", jobs)
	}

	// Continue status and idempotent receipt retry within TTL.
	status, err := runner.Continue(t.Context(), json.RawMessage(`{"id":"ended-continue"}`))
	if err != nil || status.State != "unresolved" {
		t.Fatalf("Continue status within TTL = %+v, %v; want state=unresolved", status, err)
	}
	_, retryErr := runner.Continue(t.Context(), json.RawMessage(`{"id":"ended-continue","request_id":"req-1","message":"retry me"}`))
	var retryTyped *Error
	if !errors.As(retryErr, &retryTyped) || retryTyped.Code != ErrContinueUnresolved {
		t.Fatalf("Continue retry within TTL = %v, want %s", retryErr, ErrContinueUnresolved)
	}

	// Verify wire work.runs.managed.stop returns E_RUN_ENDED before TTL eviction.
	stopWire := func() *Error {
		resps := roundTrip(t, Options{Modules: []Module{WorkbenchModule{Client: client, Managed: runner}}},
			Request{ID: "stop", Op: opManagedStop, Params: json.RawMessage(`{"id":"ended-continue"}`)})
		if resps[0].OK {
			t.Fatal("work.runs.managed.stop unexpectedly succeeded for ended run")
		}
		return resps[0].Error
	}
	if e := stopWire(); e == nil || e.Code != ErrRunEnded {
		t.Fatalf("stop before TTL eviction = %+v, want %s", e, ErrRunEnded)
	}

	// Advance past endedJobRetentionTTL and run an unrelated Prepare: job is evicted.
	advance(endedJobRetentionTTL + time.Second)
	_, _ = runner.Prepare(t.Context(), managedPrepareInput("unrelated-2"))

	runner.mu.Lock()
	_, stillPresent := runner.jobs[endedJob.id]
	runner.mu.Unlock()
	if stillPresent {
		t.Fatal("ended job was not evicted after endedJobRetentionTTL expired")
	}

	// Wire work.runs.managed.stop still returns E_RUN_ENDED after TTL eviction.
	if e := stopWire(); e == nil || e.Code != ErrRunEnded {
		t.Fatalf("stop after TTL eviction = %+v, want %s", e, ErrRunEnded)
	}
}

func TestEndedJobRetentionEvictsOldestAtMapCapAndAllowsSameIDRePrepare(t *testing.T) {
	prevCap := maxRetainedJobs
	maxRetainedJobs = 4
	t.Cleanup(func() { maxRetainedJobs = prevCap })

	base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	runner := capacityRunner(t)
	runner.now = func() time.Time { return base.Add(10 * time.Second) }

	runner.mu.Lock()
	for i := range 5 {
		j := &managedJob{
			id:      fmt.Sprintf("ended-%d", i),
			done:    make(chan struct{}),
			ready:   make(chan struct{}),
			endedAt: base.Add(time.Duration(i) * time.Second),
		}
		close(j.done)
		runner.jobs[j.id] = j
	}
	runner.mu.Unlock()

	// Prepare triggers cap eviction of oldest finished entries before inserting.
	_, _ = runner.Prepare(t.Context(), managedPrepareInput("fresh"))

	runner.mu.Lock()
	_, oldest0 := runner.jobs["ended-0"]
	_, oldest1 := runner.jobs["ended-1"]
	_, newest4 := runner.jobs["ended-4"]
	total := len(runner.jobs)
	runner.mu.Unlock()

	if oldest0 || oldest1 {
		t.Fatalf("oldest finished entries should be evicted at cap: ended-0=%v ended-1=%v", oldest0, oldest1)
	}
	if !newest4 {
		t.Fatal("newest finished entry should be retained within cap")
	}
	if total > maxRetainedJobs {
		t.Fatalf("len(r.jobs) = %d, exceeds maxRetainedJobs=%d", total, maxRetainedJobs)
	}

	// Re-preparing the same ID as a finished job within TTL is admitted immediately.
	_, err := runner.Prepare(t.Context(), managedPrepareInput("ended-4"))
	if err == nil || refusedForCapacity(err) {
		t.Fatalf("re-preparing ended-4 should reach store lookup, got %v", err)
	}
}

func TestServeStatusReportsArmedFollowsAndBlockedCheckouts(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex

	runner := capacityRunner(t)
	runner.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	srv := &SocketServer{
		cfg: SocketConfig{
			Managed:  runner,
			IdleExit: 30 * time.Second,
		},
		owner: "manvi-1-1-tok",
		pid:   1,
	}

	// Empty state: fields are omitted in JSON.
	rawEmpty, err := json.Marshal(srv.Status())
	if err != nil {
		t.Fatal(err)
	}
	var emptyMap map[string]any
	if err := json.Unmarshal(rawEmpty, &emptyMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := emptyMap["armed_follow_ids"]; ok {
		t.Fatalf("expected armed_follow_ids omitted when empty: %s", rawEmpty)
	}
	if _, ok := emptyMap["blocked_checkout_roots"]; ok {
		t.Fatalf("expected blocked_checkout_roots omitted when empty: %s", rawEmpty)
	}

	// Populate armed follows and both held and failed-restore blocked checkouts.
	dirA := t.TempDir()
	dirB := t.TempDir()
	infoA, err := os.Stat(dirA)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(dirB)
	if err != nil {
		t.Fatal(err)
	}

	runner.mu.Lock()
	runner.follows["run-b"] = &armedFollow{threadID: "tb", message: "m", armedAt: now}
	runner.follows["run-a"] = &armedFollow{threadID: "ta", message: "m", armedAt: now}
	runner.blocked = append(runner.blocked, &blockedCheckout{info: infoB, root: dirB, runID: "held-1"})
	runner.mu.Unlock()
	runner.setBlocked(infoA, dirA, "restore failed")

	status := srv.Status()
	wantFollows := []string{"run-a", "run-b"}
	if !slices.Equal(status.ArmedFollowIDs, wantFollows) {
		t.Fatalf("ArmedFollowIDs = %v, want %v", status.ArmedFollowIDs, wantFollows)
	}
	wantRoots := []string{dirA, dirB}
	slices.Sort(wantRoots)
	if !slices.Equal(status.BlockedCheckoutRoots, wantRoots) {
		t.Fatalf("BlockedCheckoutRoots = %v, want %v", status.BlockedCheckoutRoots, wantRoots)
	}
	if len(status.Jobs) != 0 {
		t.Fatalf("Jobs = %+v, want empty", status.Jobs)
	}

	// After follow TTL expires and blocked checkouts clear, fields are omitted again.
	clockMu.Lock()
	now = now.Add(armedFollowTTL + time.Second)
	clockMu.Unlock()
	runner.clearBlocked(infoA)
	runner.clearBlocked(infoB)

	rawCleared, err := json.Marshal(srv.Status())
	if err != nil {
		t.Fatal(err)
	}
	var clearedMap map[string]any
	if err := json.Unmarshal(rawCleared, &clearedMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := clearedMap["armed_follow_ids"]; ok {
		t.Fatalf("expected armed_follow_ids omitted after expiry: %s", rawCleared)
	}
	if _, ok := clearedMap["blocked_checkout_roots"]; ok {
		t.Fatalf("expected blocked_checkout_roots omitted after clear: %s", rawCleared)
	}
}
