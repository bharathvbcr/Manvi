package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestArmedFollowTTLAndCapEviction(t *testing.T) {
	setForTest(t, &followTTL, 5*time.Minute)
	setForTest(t, &maxArmedFollows, 3)

	now := time.Unix(1_700_000_000, 0)
	runner := &ManagedRunner{
		jobs:    make(map[string]*managedJob),
		follows: make(map[string]*armedFollow),
		now:     func() time.Time { return now },
	}

	arm := func(id string) {
		job := &managedJob{
			id:            id,
			followSet:     true,
			followMessage: "msg-" + id,
			providerName:  "codex",
			cwd:           "/tmp/repo",
			mode:          "ask",
		}
		runner.armFollow(job, "thread-"+id)
	}

	// Arm 3 entries at t=0, t=1m, t=2m.
	arm("run-1")
	now = now.Add(time.Minute)
	arm("run-2")
	now = now.Add(time.Minute)
	arm("run-3")

	// Mark run-1 as taken (launching) so it must not be evicted at cap or expired by TTL.
	if _, ok := runner.takeFollow("run-1"); !ok {
		t.Fatal("takeFollow(run-1) failed")
	}

	// Arming run-4 at cap=3 must evict the oldest untaken entry (run-2), keeping run-1 (taken) and run-3.
	now = now.Add(time.Minute)
	arm("run-4")

	runner.mu.Lock()
	_, has1 := runner.follows["run-1"]
	_, has2 := runner.follows["run-2"]
	_, has3 := runner.follows["run-3"]
	_, has4 := runner.follows["run-4"]
	runner.mu.Unlock()
	if !has1 || has2 || !has3 || !has4 {
		t.Fatalf("after cap eviction: has1=%v has2=%v has3=%v has4=%v, want true false true true", has1, has2, has3, has4)
	}

	// Advance clock to t=7m: run-3 (armed at t=2m) hits followTTL=5m and expires; run-4 (t=3m) stays; run-1 (taken) stays.
	now = now.Add(4 * time.Minute)
	if _, err := runner.Follow(json.RawMessage(`{"id":"run-3"}`)); err == nil {
		t.Fatal("expired follow-up run-3 should not remain readable")
	}
	res4, err := runner.Follow(json.RawMessage(`{"id":"run-4"}`))
	if err != nil || res4.State != "ready" {
		t.Fatalf("run-4 should still be ready, got %+v %v", res4, err)
	}
	res1, err := runner.Follow(json.RawMessage(`{"id":"run-1"}`))
	if err != nil || res1.State != "launching" {
		t.Fatalf("taken follow-up run-1 should remain launching, got %+v %v", res1, err)
	}

	// Advance clock past run-4's TTL: ActiveCount drops to 0 (taken entries don't count, expired untaken entries are pruned).
	now = now.Add(2 * time.Minute)
	if got := runner.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after TTL expiry = %d, want 0", got)
	}
}

func TestHistoryBoundedLRUAndTTL(t *testing.T) {
	setForTest(t, &maxHistoryEntries, 3)
	setForTest(t, &historyTTL, 10*time.Minute)

	now := time.Unix(1_700_000_000, 0)
	runner := &ManagedRunner{
		jobs:    make(map[string]*managedJob),
		follows: make(map[string]*armedFollow),
		now:     func() time.Time { return now },
	}

	record := func(id string, unresolved bool) {
		c := newContinuation(2)
		c.turns = 2
		c.unresolved = unresolved
		c.ended = true
		job := &managedJob{id: id, cont: c}
		runner.recordHistory(job)
	}

	record("run-1", false)
	now = now.Add(time.Minute)
	record("run-2", true)
	now = now.Add(time.Minute)
	record("run-3", false)

	// Touch run-1 via Continue status read so run-2 becomes least-recently-used.
	st, err := runner.Continue(t.Context(), json.RawMessage(`{"id":"run-1"}`))
	if err != nil || st.State != "ended" || st.MaxTurns != 3 {
		t.Fatalf("Continue status for run-1 = %+v %v", st, err)
	}

	// Recording run-4 at cap=3 evicts run-2 (LRU), keeping run-1, run-3, run-4.
	now = now.Add(time.Minute)
	record("run-4", false)

	runner.mu.Lock()
	_, has1 := runner.history["run-1"]
	_, has2 := runner.history["run-2"]
	_, has3 := runner.history["run-3"]
	_, has4 := runner.history["run-4"]
	runner.mu.Unlock()
	if !has1 || has2 || !has3 || !has4 {
		t.Fatalf("LRU eviction: has1=%v has2=%v has3=%v has4=%v, want true false true true", has1, has2, has3, has4)
	}

	// Advance past historyTTL: run-1 expires and returns E_RUN_ENDED ("does not own").
	now = now.Add(11 * time.Minute)
	_, err = runner.Continue(t.Context(), json.RawMessage(`{"id":"run-1"}`))
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != ErrRunEnded {
		t.Fatalf("expired history lookup = %v, want %s", err, ErrRunEnded)
	}

	// Hundreds of sequential runs stay bounded at maxHistoryEntries.
	setForTest(t, &maxHistoryEntries, 16)
	for i := range 200 {
		record(fmt.Sprintf("seq-%d", i), false)
	}
	runner.mu.Lock()
	count := len(runner.history)
	runner.mu.Unlock()
	if count != 16 {
		t.Fatalf("history size after 200 runs = %d, want 16", count)
	}
}

func TestContinueRetryPreservedAfterUnrelatedPrepareSweep(t *testing.T) {
	m := continuable(t, func(s *managedTestSession) {
		s.continueErr = func(n int) error {
			if n == 2 {
				return errors.New("broken pipe mid-write")
			}
			return nil
		}
	})
	m.startContinuable(2)
	m.awaitState("parked")

	// Turn 2 succeeds cleanly.
	delivered, err := m.send("req-ok", "second turn")
	if err != nil || delivered.State != "delivered" {
		t.Fatalf("turn 2 send = %+v %v", delivered, err)
	}
	m.awaitState("parked")

	// Turn 3 fails ambiguously -> E_CONTINUE_UNRESOLVED and run ends.
	_, err = m.send("req-ambig", "third turn")
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != ErrContinueUnresolved {
		t.Fatalf("ambiguous send = %v, want %s", err, ErrContinueUnresolved)
	}
	m.finished()

	// Trigger an unrelated Prepare so r.jobs["run"] is swept.
	_, _ = m.runner.Prepare(t.Context(), json.RawMessage(`{"id":"unrelated-run","request_id":"launch-other","expected_revision":1}`))
	m.runner.mu.Lock()
	_, stillInJobs := m.runner.jobs["run"]
	m.runner.mu.Unlock()
	if stillInJobs {
		t.Fatal("r.jobs[\"run\"] was not swept by unrelated Prepare")
	}

	// Retrying req-ambig with the same message still returns E_CONTINUE_UNRESOLVED (not E_RUN_ENDED).
	_, err = m.send("req-ambig", "third turn")
	typed = nil
	if !errors.As(err, &typed) || typed.Code != ErrContinueUnresolved {
		t.Fatalf("retry req-ambig after sweep = %v, want %s", err, ErrContinueUnresolved)
	}

	// Retrying req-ok with the same message still returns delivered.
	retryOK, err := m.send("req-ok", "second turn")
	if err != nil || retryOK.State != "delivered" || retryOK.MaxTurns != 3 {
		t.Fatalf("retry req-ok after sweep = %+v %v", retryOK, err)
	}

	// Retrying req-ambig with a different message returns E_BAD_REQUEST.
	_, err = m.send("req-ambig", "different body")
	typed = nil
	if !errors.As(err, &typed) || typed.Code != ErrBadRequest {
		t.Fatalf("retry req-ambig mismatched digest = %v, want %s", err, ErrBadRequest)
	}

	// Status read after sweep reports state=unresolved and max_turns=3.
	st := m.state()
	if st.State != "unresolved" || st.MaxTurns != 3 {
		t.Fatalf("status after sweep = %+v, want unresolved max_turns=3", st)
	}
}

func TestStopConsistentERunEndedBeforeAndAfterPrepareSweep(t *testing.T) {
	var m *managedLifecycle
	m = newManagedLifecycle(t, func(ctx context.Context, o codingagent.Options) *managedTestSession {
		s := m.fixtureSession(ctx, o)
		s.withRequest = false
		return s
	})
	m.start("launch")
	m.finished()

	// Before unrelated Prepare sweep: job is still in r.jobs with done closed.
	m.runner.mu.Lock()
	_, inJobsBefore := m.runner.jobs["run"]
	m.runner.mu.Unlock()
	if !inJobsBefore {
		t.Fatal("expected finished job in r.jobs before Prepare sweep")
	}

	// Wire-level check via WorkbenchModule to prove E_RUN_ENDED (not ok or E_DEPENDENCY).
	s := startSession(t, context.Background(), Options{Modules: []Module{WorkbenchModule{Client: m.client, Managed: m.runner}}})
	t.Cleanup(func() { _ = s.in.Close() })

	callStop := func(id string) Response {
		s.send(id, opManagedStop, `{"id":"run"}`)
		select {
		case resp := <-s.got:
			return resp
		case <-time.After(5 * time.Second):
			t.Fatalf("stop %s timed out", id)
			return Response{}
		}
	}

	before := callStop("stop-before")
	if before.OK || before.Error == nil || before.Error.Code != ErrRunEnded {
		t.Fatalf("stop before sweep = %+v, want %s", before, ErrRunEnded)
	}

	// Unrelated Prepare sweeps r.jobs["run"].
	_, _ = m.runner.Prepare(t.Context(), json.RawMessage(`{"id":"unrelated-run","request_id":"launch-other","expected_revision":1}`))
	m.runner.mu.Lock()
	_, inJobsAfter := m.runner.jobs["run"]
	m.runner.mu.Unlock()
	if inJobsAfter {
		t.Fatal("r.jobs[\"run\"] was not swept by unrelated Prepare")
	}

	after := callStop("stop-after")
	if after.OK || after.Error == nil || after.Error.Code != ErrRunEnded {
		t.Fatalf("stop after sweep = %+v, want %s", after, ErrRunEnded)
	}
}

func TestFollowUnkeptDiagnosticPreservedAfterUnrelatedPrepareSweep(t *testing.T) {
	var parent *managedTestSession
	var m *managedLifecycle
	m = newManagedLifecycle(t, func(ctx context.Context, o codingagent.Options) *managedTestSession {
		s := m.fixtureSession(ctx, o)
		s.withRequest = false
		s.leaveOpen = true
		s.closeErr = errors.New("close failed")
		parent = s
		return s
	})
	m.start("launch")
	if _, err := m.runner.Follow(json.RawMessage(`{"id":"run","message":"queued follow-up"}`)); err != nil {
		t.Fatal(err)
	}
	parent.events <- codingagent.Event{Text: "done", Status: "completed"}
	m.finished()

	beforeStatus, beforeErr := m.runner.Follow(json.RawMessage(`{"id":"run"}`))
	if beforeErr == nil || !strings.Contains(beforeErr.Error(), "follow-up was not kept") {
		t.Fatalf("Follow before sweep = (%+v, %v), want not-kept diagnostic", beforeStatus, beforeErr)
	}

	// Unrelated Prepare sweeps r.jobs["run"].
	_, _ = m.runner.Prepare(t.Context(), json.RawMessage(`{"id":"unrelated-run","request_id":"launch-other","expected_revision":1}`))
	m.runner.mu.Lock()
	_, inJobsAfter := m.runner.jobs["run"]
	m.runner.mu.Unlock()
	if inJobsAfter {
		t.Fatal("r.jobs[\"run\"] was not swept by unrelated Prepare")
	}

	afterStatus, afterErr := m.runner.Follow(json.RawMessage(`{"id":"run"}`))
	if afterErr == nil || afterErr.Error() != beforeErr.Error() {
		t.Fatalf("Follow after sweep = (%+v, %v), want %q", afterStatus, afterErr, beforeErr.Error())
	}
}

func TestServeStatusReportsArmedFollowsAndBlockedCheckoutsAndIdleIgnoresHistory(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mr := &ManagedRunner{
		jobs:    map[string]*managedJob{},
		follows: map[string]*armedFollow{},
		now:     func() time.Time { return now },
	}
	h := startSocketServer(t, SocketConfig{
		Options:            hostOpts(),
		Managed:            mr,
		IdleExit:           120 * time.Millisecond,
		BackgroundActivity: CombineBackgroundActivity(mr, nil, nil, nil),
	})

	// 1. When follows and blocked are empty, serve.status omits armed_follows and blocked_checkouts.
	c := h.dial()
	emptyResp := c.call(OpServeStatus, nil)
	if !emptyResp.OK {
		t.Fatalf("serve.status failed: %+v", emptyResp.Error)
	}
	if strings.Contains(string(emptyResp.Result), `"armed_follows"`) || strings.Contains(string(emptyResp.Result), `"blocked_checkouts"`) {
		t.Fatalf("empty serve.status must omit armed_follows and blocked_checkouts: %s", emptyResp.Result)
	}

	// 2. Populate armed follow (with a large secret body) and both hold + restore_failed blocked checkouts.
	largeBody := "SECRET-FOLLOW-BODY-" + strings.Repeat("x", 64*1024)
	mr.mu.Lock()
	mr.follows["run-parent"] = &armedFollow{
		threadID: "thread-1",
		message:  largeBody,
		provider: "codex",
		cwd:      "/tmp/worktree-a",
		mode:     "ask",
		taken:    false,
		armedAt:  now,
	}
	mr.blocked = []*blockedCheckout{
		{
			session:  stubHoldSession{},
			runID:    "run-held",
			root:     "/tmp/worktree-a",
			since:    now.Add(-2 * time.Minute),
			attempts: 60,
			gaveUp:   true,
		},
		{
			runID:  "run-restore",
			root:   "/tmp/worktree-b",
			since:  now.Add(-time.Minute),
			reason: "run run-restore: instruction file modified",
		},
	}
	mr.mu.Unlock()

	fullResp := c.call(OpServeStatus, nil)
	if !fullResp.OK {
		t.Fatalf("serve.status failed: %+v", fullResp.Error)
	}
	if strings.Contains(string(fullResp.Result), "SECRET-FOLLOW-BODY") {
		t.Fatal("serve.status leaked armed follow-up message body")
	}
	status := socketResult[ServeStatusResult](t, fullResp)
	if len(status.ArmedFollows) != 1 {
		t.Fatalf("armed_follows len = %d, want 1: %+v", len(status.ArmedFollows), status.ArmedFollows)
	}
	af := status.ArmedFollows[0]
	if af.RunID != "run-parent" || af.ThreadID != "thread-1" || af.Provider != "codex" || af.Cwd != "/tmp/worktree-a" || af.Mode != "ask" || af.State != "ready" || af.ArmedAt != now.Unix() {
		t.Fatalf("unexpected armed_follow summary: %+v", af)
	}
	if len(status.BlockedCheckouts) != 2 {
		t.Fatalf("blocked_checkouts len = %d, want 2: %+v", len(status.BlockedCheckouts), status.BlockedCheckouts)
	}
	bc0, bc1 := status.BlockedCheckouts[0], status.BlockedCheckouts[1]
	if bc0.Root != "/tmp/worktree-a" || bc0.Kind != "hold" || bc0.RunID != "run-held" || bc0.Since != now.Add(-2*time.Minute).Unix() || !bc0.GaveUp || bc0.Reason == "" {
		t.Fatalf("unexpected hold blocked_checkout: %+v", bc0)
	}
	if bc1.Root != "/tmp/worktree-b" || bc1.Kind != "restore_failed" || bc1.RunID != "run-restore" || bc1.Since != now.Add(-time.Minute).Unix() || bc1.GaveUp || bc1.Reason != "run run-restore: instruction file modified" {
		t.Fatalf("unexpected restore_failed blocked_checkout: %+v", bc1)
	}

	// 3. Clear follows and add entries to r.history; closing the client must allow watchIdle to exit.
	mr.mu.Lock()
	delete(mr.follows, "run-parent")
	mr.putHistoryLocked(&runHistoryEntry{id: "finished-1", hasCont: true, maxTurns: 3}, now)
	mr.mu.Unlock()
	_ = c.conn.Close()

	h.await()
	if h.err != nil {
		t.Fatalf("idle exit returned error: %v", h.err)
	}
}
