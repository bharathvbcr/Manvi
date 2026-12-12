package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestContinueReceiptSurvivesSweepAndDaemonRestart(t *testing.T) {
	var session *managedTestSession
	m := continuable(t, func(s *managedTestSession) {
		session = s
		s.continueErr = func(n int) error {
			if n == 2 {
				return errors.New("broken pipe after frame write")
			}
			return nil
		}
	})
	m.startContinuable(3)
	m.awaitState("parked")

	// First follow-up succeeds and is persisted as delivered.
	delivered, err := m.send("req-ok", "first follow-up")
	if err != nil {
		t.Fatalf("first continue failed: %v", err)
	}
	if delivered.State != "delivered" || delivered.Turn != 2 || delivered.MaxTurns != 4 {
		t.Fatalf("unexpected delivered result: %+v", delivered)
	}
	m.awaitState("parked")

	// Second follow-up fails ambiguously -> E_CONTINUE_UNRESOLVED persisted.
	_, err = m.send("req-ambig", "ambiguous follow-up")
	wantContinueCode(t, err, ErrContinueUnresolved)
	m.finished()
	firstSession := session
	beforeRetries := len(firstSession.continued)

	// Trigger an unrelated Prepare to sweep finished r.jobs["run"].
	next := strings.ReplaceAll(strings.ReplaceAll(m.prepare, `"id":"run"`, `"id":"run2"`), `"request_id":"prep"`, `"request_id":"prep2"`)
	enhancementCall(t, m.client, "runs.prepare", next)
	if _, err := m.runner.Prepare(t.Context(), json.RawMessage(`{"id":"run2","request_id":"launch2","expected_revision":1}`)); err != nil {
		t.Fatalf("unrelated prepare: %v", err)
	}
	m.runner.mu.Lock()
	_, stillInJobs := m.runner.jobs["run"]
	m.runner.mu.Unlock()
	if stillInJobs {
		t.Fatal("expected finished run to be swept from r.jobs by unrelated Prepare")
	}

	// After sweep, retries still return the exact persisted receipts without resending.
	gotDelivered, err := m.send("req-ok", "first follow-up")
	if err != nil {
		t.Fatalf("retry delivered after sweep: %v", err)
	}
	if gotDelivered.State != "delivered" || gotDelivered.Turn != 2 || gotDelivered.MaxTurns != 4 || gotDelivered.RequestID != "req-ok" {
		t.Fatalf("retry delivered after sweep = %+v", gotDelivered)
	}
	_, err = m.send("req-ambig", "ambiguous follow-up")
	wantContinueCode(t, err, ErrContinueUnresolved)
	_, err = m.send("req-ambig", "different body")
	wantContinueCode(t, err, ErrBadRequest)
	if len(firstSession.continued) != beforeRetries {
		t.Fatalf("provider received resent follow-ups after sweep: got %d, want %d", len(firstSession.continued), beforeRetries)
	}

	// Stop run2 so the runner closes cleanly.
	_ = m.runner.Stop(json.RawMessage(`{"id":"run2"}`))
	_ = m.runner.Close()

	// Simulate a full daemon restart: fresh store.Client + fresh ManagedRunner on the same DB.
	restartedClient := store.New(m.client.Binary, m.client.DB)
	t.Cleanup(restartedClient.Close)
	restartedRunner, err := NewManagedRunner(restartedClient, func(context.Context, codingagent.Options) (ManagedSession, error) {
		t.Fatal("factory must never be called on receipt replay")
		return nil, nil
	}, func(e error) string { return e.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restartedRunner.Close() })

	resAfterRestart, err := restartedRunner.Continue(t.Context(), json.RawMessage(`{"id":"run","request_id":"req-ok","message":"first follow-up"}`))
	if err != nil {
		t.Fatalf("retry delivered after restart: %v", err)
	}
	if resAfterRestart.State != "delivered" || resAfterRestart.Turn != 2 || resAfterRestart.MaxTurns != 4 || resAfterRestart.RequestID != "req-ok" {
		t.Fatalf("retry delivered after restart = %+v", resAfterRestart)
	}

	_, err = restartedRunner.Continue(t.Context(), json.RawMessage(`{"id":"run","request_id":"req-ambig","message":"ambiguous follow-up"}`))
	wantContinueCode(t, err, ErrContinueUnresolved)

	_, err = restartedRunner.Continue(t.Context(), json.RawMessage(`{"id":"run","request_id":"req-never","message":"brand new"}`))
	wantContinueCode(t, err, ErrRunEnded)
}

func TestArmedFollowTTLExpiration(t *testing.T) {
	prevTTL := armedFollowTTL
	armedFollowTTL = 5 * time.Minute
	t.Cleanup(func() { armedFollowTTL = prevTTL })

	now := time.Unix(1_700_000_000, 0)
	runner := &ManagedRunner{
		jobs:    make(map[string]*managedJob),
		follows: make(map[string]*armedFollow),
		now:     func() time.Time { return now },
	}
	job := &managedJob{
		id:            "run-ttl",
		providerName:  "codex",
		cwd:           "/tmp/repo",
		mode:          "ask",
		followSet:     true,
		followMessage: "abandoned follow-up body",
	}
	runner.armFollow(job, "thread-ttl")

	if got := runner.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount before TTL = %d, want 1", got)
	}
	armedCount, _ := runner.StateCounts()
	if armedCount != 1 {
		t.Fatalf("StateCounts armed before TTL = %d, want 1", armedCount)
	}
	status, err := runner.Follow(json.RawMessage(`{"id":"run-ttl"}`))
	if err != nil || status.State != "ready" {
		t.Fatalf("Follow before TTL = %+v, %v", status, err)
	}

	// Advance past TTL: untaken follow-up expires cleanly.
	now = now.Add(armedFollowTTL + time.Second)
	if got := runner.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after TTL = %d, want 0", got)
	}
	armedCount, _ = runner.StateCounts()
	if armedCount != 0 {
		t.Fatalf("StateCounts armed after TTL = %d, want 0", armedCount)
	}
	if _, err := runner.Follow(json.RawMessage(`{"id":"run-ttl"}`)); err == nil {
		t.Fatal("expected Follow after TTL expiration to return error")
	}
	runner.mu.Lock()
	remaining := len(runner.follows)
	runner.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("r.follows still has %d entries after TTL expiration", remaining)
	}
}

func TestUnkeptFollowStatusDeterministicAfterJobSweep(t *testing.T) {
	runner := &ManagedRunner{
		jobs:    make(map[string]*managedJob),
		follows: make(map[string]*armedFollow),
	}
	done := make(chan struct{})
	close(done)
	job := &managedJob{
		id:            "run-unkept",
		done:          done,
		followSet:     true,
		followMessage: "never armed",
	}
	runner.jobs[job.id] = job
	// Empty thread id makes armFollow decline arming and record unkept outcome.
	runner.armFollow(job, "")

	_, errBefore := runner.Follow(json.RawMessage(`{"id":"run-unkept"}`))
	if errBefore == nil || !strings.Contains(errBefore.Error(), "the follow-up was not kept") {
		t.Fatalf("Follow before sweep = %v, want unkept error", errBefore)
	}

	// Simulate sweep removing the finished job from r.jobs.
	runner.mu.Lock()
	delete(runner.jobs, job.id)
	runner.mu.Unlock()

	_, errAfter := runner.Follow(json.RawMessage(`{"id":"run-unkept"}`))
	if errAfter == nil || errAfter.Error() != errBefore.Error() {
		t.Fatalf("Follow after sweep = %v, want %v", errAfter, errBefore)
	}
}

func TestStopReturnsRunEndedConsistentlyBeforeAndAfterSweep(t *testing.T) {
	m := continuable(t, nil)
	m.startContinuable(1)
	m.awaitState("parked")

	if err := m.runner.Stop(json.RawMessage(`{"id":"run"}`)); err != nil {
		t.Fatalf("initial Stop: %v", err)
	}
	m.finished()

	// Before sweep: r.jobs["run"] is still present with closed done channel.
	wantContinueCode(t, m.runner.Stop(json.RawMessage(`{"id":"run"}`)), ErrRunEnded)

	// Sweep finished r.jobs via an unrelated Prepare.
	next := strings.ReplaceAll(strings.ReplaceAll(m.prepare, `"id":"run"`, `"id":"run2"`), `"request_id":"prep"`, `"request_id":"prep2"`)
	enhancementCall(t, m.client, "runs.prepare", next)
	if _, err := m.runner.Prepare(t.Context(), json.RawMessage(`{"id":"run2","request_id":"launch2","expected_revision":1}`)); err != nil {
		t.Fatalf("unrelated prepare: %v", err)
	}
	// After sweep: r.jobs["run"] is absent, and Stop still returns E_RUN_ENDED.
	wantContinueCode(t, m.runner.Stop(json.RawMessage(`{"id":"run"}`)), ErrRunEnded)
	_ = m.runner.Stop(json.RawMessage(`{"id":"run2"}`))
}

func TestServeStatusCountsAndServeStateOverSocket(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	dirInfo, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secretBody := "SUPER_SECRET_FOLLOWUP_PAYLOAD_DO_NOT_LEAK_IN_SERVE_STATE"
	mr := &ManagedRunner{
		jobs: make(map[string]*managedJob),
		follows: map[string]*armedFollow{
			"run-armed": {
				threadID: "thread-1",
				message:  secretBody,
				provider: "codex",
				cwd:      "/tmp/worktree-a",
				mode:     "ask",
				taken:    false,
				armedAt:  now,
			},
		},
		blocked: []*blockedCheckout{
			{
				info:      dirInfo,
				session:   &managedTestSession{},
				block:     true,
				runID:     "run-held",
				since:     now.Add(-2 * time.Minute),
				root:      "/tmp/worktree-b",
				file:      "AGENTS.md",
				nonce:     "nonce-123",
				attempts:  60,
				rechecks:  1,
				lastClose: "process group still alive",
			},
			{
				info:   dirInfo,
				root:   "/tmp/worktree-c",
				reason: "restore failed: permission denied",
			},
		},
		now: func() time.Time { return now },
	}

	h := startSocketServer(t, SocketConfig{
		Options:  hostOpts(),
		Managed:  mr,
		IdleExit: time.Minute,
	})
	ctrl := h.dial()
	waiter := h.dial()

	// Controlling client sees compact counts in serve.status.
	status := socketResult[ServeStatusResult](t, ctrl.call(OpServeStatus, nil))
	if status.ArmedFollowCount != 1 {
		t.Fatalf("ArmedFollowCount = %d, want 1", status.ArmedFollowCount)
	}
	if status.BlockedCheckoutCount != 2 {
		t.Fatalf("BlockedCheckoutCount = %d, want 2", status.BlockedCheckoutCount)
	}

	// Both controlling and waiting clients can inspect full details via serve.state.
	for name, client := range map[string]*socketClient{"controller": ctrl, "waiter": waiter} {
		t.Run(name, func(t *testing.T) {
			resp := client.call(OpServeState, nil)
			if !resp.OK {
				t.Fatalf("serve.state error: %+v", resp.Error)
			}
			if strings.Contains(string(resp.Result), secretBody) {
				t.Fatal("serve.state leaked the follow-up message body")
			}
			var state ServeStateResult
			if err := json.Unmarshal(resp.Result, &state); err != nil {
				t.Fatalf("decode serve.state: %v", err)
			}
			if len(state.ArmedFollows) != 1 {
				t.Fatalf("armed_follows len = %d, want 1", len(state.ArmedFollows))
			}
			af := state.ArmedFollows[0]
			if af.RunID != "run-armed" || af.ThreadID != "thread-1" || af.MessageBytes != len(secretBody) || af.Taken {
				t.Fatalf("unexpected armed_follow: %+v", af)
			}
			if af.ArmedAt != now.Unix() || af.ExpiresAt != now.Add(armedFollowTTL).Unix() {
				t.Fatalf("unexpected armed_follow timestamps: %+v", af)
			}
			if len(state.BlockedCheckouts) != 2 {
				t.Fatalf("blocked_checkouts len = %d, want 2", len(state.BlockedCheckouts))
			}
			hold := state.BlockedCheckouts[0]
			restore := state.BlockedCheckouts[1]
			if hold.Kind != "hold" || hold.RunID != "run-held" || !hold.HasBlock || hold.Nonce != "nonce-123" || hold.Attempts != 60 || hold.Rechecks != 1 {
				t.Fatalf("unexpected hold record: %+v", hold)
			}
			if restore.Kind != "restore_failed" || restore.Root != "/tmp/worktree-c" || !strings.Contains(restore.Reason, "permission denied") {
				t.Fatalf("unexpected restore_failed record: %+v", restore)
			}
		})
	}
}

func TestUnkeptFollowRingBufferIsBounded(t *testing.T) {
	runner := &ManagedRunner{}
	for i := range maxUnkeptFollows + 20 {
		runner.recordUnkeptFollow(fmt.Sprintf("run-%03d", i))
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.unkeptFollows) != maxUnkeptFollows {
		t.Fatalf("unkeptFollows len = %d, want %d", len(runner.unkeptFollows), maxUnkeptFollows)
	}
	if runner.isUnkeptFollowLocked("run-000") {
		t.Fatal("oldest unkept follow-up was not evicted by ring buffer")
	}
	if !runner.isUnkeptFollowLocked(fmt.Sprintf("run-%03d", maxUnkeptFollows+19)) {
		t.Fatal("newest unkept follow-up missing from ring buffer")
	}
}
