package tui

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

// lifecycleRunner is a Runner with a small queue, a done channel and a
// terminal writing to a scratch file: enough for the effects that send to the
// loop's own queue.
func lifecycleRunner(t *testing.T, queue int, host Host) *Runner {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	tm := term.New(os.Stdin, out)
	return &Runner{
		cfg:     Config{Host: host},
		term:    tm,
		painter: render.NewPainter(10, 5, tm.Profile()),
		actions: make(chan Action, queue),
		cancels: map[string]context.CancelFunc{},
		done:    make(chan struct{}),
	}
}

func fill(r *Runner) {
	sink := r.Sink("S2")
	for len(r.actions) < cap(r.actions) {
		sink.Emit(ui.Event{Text: "stream"})
	}
}

// within runs f and fails if it does not return in time, naming what blocked.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	finished := make(chan struct{})
	go func() { f(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(d):
		t.Fatalf("%s blocked", what)
	}
}

// The loop goroutine is the only consumer of r.actions, so anything it sends
// to that queue with a blocking send deadlocks the moment other sessions'
// streams have filled it. Every send the loop makes to itself must complete.
func TestLoopSelfSendsNeverBlockOnAFullQueue(t *testing.T) {
	t.Run("submit", func(t *testing.T) {
		r := lifecycleRunner(t, 8, &stubHost{})
		fill(r)
		within(t, 2*time.Second, "runEffect(EffectSubmit) on a full queue", func() {
			r.runEffect(context.Background(), EffectSubmit{SessionID: "S1"})
		})
		// The bookkeeping the send carried is not lost: the loop gets it next.
		if got := r.localQueued(); got != 1 {
			t.Fatalf("%d loop-local actions pending, want the turn-started notification", got)
		}
	})
	t.Run("second turn refusal", func(t *testing.T) {
		r := lifecycleRunner(t, 8, &stubHost{})
		release := make(chan struct{})
		r.startTurn(context.Background(), "S1", func(context.Context) error { <-release; return nil })
		fill(r)
		within(t, 2*time.Second, "the refusal notice on a full queue", func() {
			r.startTurn(context.Background(), "S1", func(context.Context) error { return nil })
		})
		close(release)
	})
	t.Run("copy over the clipboard limit", func(t *testing.T) {
		r := lifecycleRunner(t, 8, &stubHost{})
		fill(r)
		within(t, 2*time.Second, "the truncation notice on a full queue", func() {
			r.runEffect(context.Background(), EffectCopy{Text: strings.Repeat("x", osc52Limit+1)})
		})
		if got := r.localQueued(); got != 1 {
			t.Fatalf("%d loop-local actions pending, want the truncation notice", got)
		}
	})
}

// A producer outside the loop must give up when the runner stops; after quit
// nothing drains the queue, and a goroutine parked on it lives forever.
func TestProducersReturnOnceTheRunnerHasStopped(t *testing.T) {
	r := lifecycleRunner(t, 4, &stubHost{})
	close(r.done)
	fill(r)
	within(t, 2*time.Second, "Sink.Emit after stop", func() {
		r.Sink("S1").Emit(ui.Event{Text: "late"})
	})
	within(t, 2*time.Second, "Send after stop", func() { r.Send(ActionTick{}) })
	within(t, 2*time.Second, "the turn goroutine's final send after stop", func() {
		var wg sync.WaitGroup
		wg.Add(1)
		r.startTurn(context.Background(), "S1", func(context.Context) error { wg.Done(); return nil })
		wg.Wait()
		r.waitTurns(2 * time.Second)
	})
}

// While the runner is live nothing is dropped: the blocking send stays, so a
// slow loop slows its producers instead of losing their events.
func TestNoHarnessEventIsDroppedWhileTheRunnerIsLive(t *testing.T) {
	const n = 5000
	r := lifecycleRunner(t, 8, &stubHost{})
	var applied atomic.Int64
	consumed := make(chan struct{})
	go func() {
		for range r.actions {
			if applied.Add(1) == n {
				close(consumed)
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for p := 0; p < 4; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sink := r.Sink("S1")
			for i := 0; i < n/4; i++ {
				sink.Emit(ui.Event{Text: "x"})
			}
		}()
	}
	wg.Wait()
	select {
	case <-consumed:
	case <-time.After(5 * time.Second):
		t.Fatalf("%d of %d events applied", applied.Load(), n)
	}
}

// ctxHost's turns end when their context does, and then do the work a real
// turn does after cancellation: the log is saved by Host.Submit's own tail.
type ctxHost struct {
	stubHost
	mu        sync.Mutex
	cancelled atomic.Bool
	persisted atomic.Bool
	ignoreCtx chan struct{}
}

func (h *ctxHost) Submit(ctx context.Context, _, _ string) error {
	if h.ignoreCtx != nil {
		<-h.ignoreCtx
		return nil
	}
	<-ctx.Done()
	h.cancelled.Store(true)
	time.Sleep(50 * time.Millisecond)
	h.persisted.Store(true)
	return ctx.Err()
}

// Quitting with a turn running cancels it and waits for it, so what the turn
// does on its way out (persisting its log) finishes before Run returns and
// before the caller releases the session's lease.
func TestShutdownCancelsRunningTurnsAndWaitsForThem(t *testing.T) {
	h := &ctxHost{}
	r := lifecycleRunner(t, 8, h)
	r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "work"})
	if len(r.Busy("")) != 1 {
		t.Fatal("the turn did not start")
	}
	if err := r.shutdownTurns(2 * time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if !h.cancelled.Load() {
		t.Fatal("the turn's context was never cancelled")
	}
	if !h.persisted.Load() {
		t.Fatal("shutdown returned before the cancelled turn finished persisting")
	}
}

// The wait is bounded, and a turn that ignores cancellation is reported, not
// waited on forever.
func TestShutdownWaitIsBounded(t *testing.T) {
	h := &ctxHost{ignoreCtx: make(chan struct{})}
	defer close(h.ignoreCtx)
	r := lifecycleRunner(t, 8, h)
	r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "work"})
	start := time.Now()
	err := r.shutdownTurns(150 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "1 turn") {
		t.Fatalf("a turn that outlived the bound was not reported: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("shutdown took %s with a 150ms bound", took)
	}
}

type closeLifecycleHost struct {
	stubHost
	cancelCalls  atomic.Int32
	closeCalls   atomic.Int32
	persisted    atomic.Bool
	busyAtClose  atomic.Int32
	persistedAt  atomic.Bool
	ignoreCtx    chan struct{}
	releaseAfter chan struct{}
	onClose      func(id string)
	runner       *Runner
}

func (h *closeLifecycleHost) Submit(ctx context.Context, _, _ string) error {
	if h.ignoreCtx != nil {
		<-h.ignoreCtx
		return nil
	}
	<-ctx.Done()
	if h.releaseAfter != nil {
		<-h.releaseAfter
	}
	time.Sleep(25 * time.Millisecond)
	h.persisted.Store(true)
	return ctx.Err()
}

func (h *closeLifecycleHost) Cancel(string) {
	h.cancelCalls.Add(1)
}

func (h *closeLifecycleHost) CloseSession(_ context.Context, id string) error {
	h.closeCalls.Add(1)
	h.persistedAt.Store(h.persisted.Load())
	if h.runner != nil {
		h.busyAtClose.Store(int32(len(h.runner.Busy(""))))
	}
	if h.onClose != nil {
		h.onClose(id)
	}
	return nil
}

func TestCloseBusySessionCancelsDrainsAndReleasesLease(t *testing.T) {
	h := &closeLifecycleHost{}
	a := NewApp(Dark(), h)
	v := a.AddSession("S1", "session one")
	r := lifecycleRunner(t, 32, h)
	r.app = a
	h.runner = r

	r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "work"})
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	v.Queue("queued follow-up")

	// Close from the dashboard: clears queued prompts and emits EffectCloseSession.
	key(a, "ctrl+g")
	effects := a.closeSelected()
	if len(v.Queued()) != 0 {
		t.Fatalf("queued prompts were not cleared on close: %v", v.Queued())
	}
	if len(effects) != 1 {
		t.Fatalf("closeSelected effects = %#v, want 1 EffectCloseSession", effects)
	}
	if _, ok := effects[0].(EffectCloseSession); !ok {
		t.Fatalf("closeSelected effect = %#v, want EffectCloseSession", effects[0])
	}

	// Running EffectCloseSession must not block the loop, and must block new turns
	// for the closing session while teardown is in flight.
	within(t, 100*time.Millisecond, "runEffect(EffectCloseSession)", func() {
		r.runEffect(context.Background(), effects[0])
	})
	r.startTurn(context.Background(), "S1", func(context.Context) error {
		t.Error("startTurn must not execute work while session is closing")
		return nil
	})

	deadline := time.After(2 * time.Second)
	for len(a.Views()) > 0 {
		select {
		case act := <-r.actions:
			r.apply(context.Background(), act)
		case <-deadline:
			t.Fatal("timed out waiting for S1 to be removed after close")
		}
	}

	if h.cancelCalls.Load() < 1 {
		t.Fatal("Host.Cancel was not called on close")
	}
	if h.closeCalls.Load() != 1 {
		t.Fatalf("Host.CloseSession called %d times, want 1", h.closeCalls.Load())
	}
	if !h.persistedAt.Load() {
		t.Fatal("Host.CloseSession ran before the cancelled turn exited and persisted")
	}
	if got := h.busyAtClose.Load(); got != 0 {
		t.Fatalf("Runner.Busy had %d entries when Host.CloseSession ran, want 0", got)
	}
	if got := r.Busy(""); len(got) != 0 {
		t.Fatalf("Runner.Busy after close = %v, want empty", got)
	}
}

func TestCloseApprovalBlockedSessionDeniesActiveAndQueuedCards(t *testing.T) {
	h := &closeLifecycleHost{}
	a := NewApp(Dark(), h)
	a.AddSession("S1", "session one")
	r := lifecycleRunner(t, 32, h)
	r.app = a
	h.runner = r

	// Operator is on the dashboard (never entered S1 to answer the approval).
	key(a, "ctrl+g")

	approver := r.Approver("S1")
	firstDecision := make(chan ui.Decision, 1)
	r.startTurn(context.Background(), "S1", func(ctx context.Context) error {
		d, err := approver.Approve(ctx, ui.Request{
			ID:      "req-active",
			Rule:    "shell",
			Subject: "echo hi",
		})
		firstDecision <- d
		if err != nil {
			return err
		}
		h.persisted.Store(true)
		return ctx.Err()
	})

	// Wait for the active approval request and feed it into App.
	gotReq := false
	deadline := time.After(2 * time.Second)
	for !gotReq {
		select {
		case act := <-r.actions:
			r.apply(context.Background(), act)
			if _, ok := act.(ActionApprovalRequest); ok {
				gotReq = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for ActionApprovalRequest")
		}
	}

	// Queue a second approval card behind the active one.
	queuedReply := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   ui.Request{ID: "req-queued", Rule: "shell", Subject: "echo queued"},
		Reply:     queuedReply,
	})
	if a.Current().PendingApprovals() != 1 {
		t.Fatalf("pending approvals = %d, want 1", a.Current().PendingApprovals())
	}

	// Close S1 from the dashboard and run all emitted effects.
	effects := a.closeSelected()
	if len(effects) != 3 {
		t.Fatalf("closeSelected effects = %#v, want 2 EffectDecide + 1 EffectCloseSession", effects)
	}
	for _, eff := range effects {
		r.runEffect(context.Background(), eff)
	}

	// Both active and queued approval requests must receive Allow: false.
	select {
	case d := <-firstDecision:
		if d.Allow {
			t.Fatal("active approval card was granted on close; must deny")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active Approver.Approve did not unblock on close")
	}
	select {
	case d := <-queuedReply:
		if d.Allow {
			t.Fatal("queued approval card was granted on close; must deny")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued approval card did not receive denial on close")
	}

	// Drain until S1 is removed.
	deadline = time.After(2 * time.Second)
	for len(a.Views()) > 0 {
		select {
		case act := <-r.actions:
			r.apply(context.Background(), act)
		case <-deadline:
			t.Fatal("timed out waiting for approval-blocked session removal")
		}
	}
	if h.closeCalls.Load() != 1 {
		t.Fatalf("Host.CloseSession called %d times, want 1", h.closeCalls.Load())
	}
	if got := h.busyAtClose.Load(); got != 0 {
		t.Fatalf("Runner.Busy had %d entries at CloseSession, want 0", got)
	}
	if got := r.Busy(""); len(got) != 0 {
		t.Fatalf("Runner.Busy after close = %v, want empty", got)
	}
}

func TestDuplicateCloseSessionRejectedWhileInFlight(t *testing.T) {
	release := make(chan struct{})
	h := &closeLifecycleHost{releaseAfter: release}
	a := NewApp(Dark(), h)
	a.AddSession("S1", "session one")
	r := lifecycleRunner(t, 32, h)
	r.app = a
	h.runner = r

	r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "work"})
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})

	key(a, "ctrl+g")
	eff1 := a.closeSelected()
	if len(eff1) != 1 {
		t.Fatalf("first closeSelected effects = %#v, want 1", eff1)
	}
	if eff2 := a.closeSelected(); len(eff2) != 0 {
		t.Fatalf("duplicate App.closeSelected emitted %#v, want nil", eff2)
	}

	// Even if EffectCloseSession is sent twice to Runner, only one teardown runs.
	r.runEffect(context.Background(), eff1[0])
	r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})

	close(release)

	removed := 0
	deadline := time.After(2 * time.Second)
	for removed == 0 {
		select {
		case act := <-r.actions:
			if rm, ok := act.(actionRemoveSession); ok && rm.ID == "S1" {
				removed++
			}
			r.apply(context.Background(), act)
		case <-deadline:
			t.Fatal("timed out waiting for actionRemoveSession")
		}
	}
	if !r.waitTurns(2 * time.Second) {
		t.Fatal("turn goroutine did not exit")
	}
	if h.closeCalls.Load() != 1 {
		t.Fatalf("Host.CloseSession called %d times on duplicate close, want 1", h.closeCalls.Load())
	}
}

func TestCloseSessionTimeoutSkipsLeaseReleaseAndKeepsSessionVisible(t *testing.T) {
	t.Run("timeout keeps session visible and posts StatusBlock notice", func(t *testing.T) {
		ignore := make(chan struct{})
		h := &closeLifecycleHost{ignoreCtx: ignore}
		a := NewApp(Dark(), h)
		v := a.AddSession("S1", "session one")
		r := lifecycleRunner(t, 32, h)
		r.app = a
		h.runner = r
		r.closeDrainTimeout = 60 * time.Millisecond

		r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "stuck"})
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})

		key(a, "ctrl+g")
		for _, eff := range a.closeSelected() {
			r.runEffect(context.Background(), eff)
		}

		sawBlock := false
		deadline := time.After(2 * time.Second)
		for !sawBlock {
			select {
			case act := <-r.actions:
				if n, ok := act.(ActionNotice); ok && n.Status == StatusBlock {
					sawBlock = true
				}
				r.apply(context.Background(), act)
			case <-deadline:
				t.Fatal("timed out waiting for StatusBlock notice")
			}
		}

		if h.closeCalls.Load() != 0 {
			t.Fatalf("Host.CloseSession called %d times after timeout, want 0", h.closeCalls.Load())
		}
		if len(a.Views()) != 1 || a.Views()[0].ID != "S1" {
			t.Fatalf("views = %d, want S1 still visible after drain timeout", len(a.Views()))
		}
		if v.Status.BusyLabel == "closing" {
			t.Fatal("BusyLabel stayed 'closing' after drain timeout; retry would be blocked")
		}

		// Once the stuck turn eventually exits, closing succeeds cleanly.
		close(ignore)
		if !r.waitTurns(2 * time.Second) {
			t.Fatal("stuck turn did not exit after release")
		}
		retryEffects := a.closeSelected()
		if len(retryEffects) != 1 {
			t.Fatalf("retry closeSelected effects = %#v, want 1 EffectCloseSession", retryEffects)
		}
		r.runEffect(context.Background(), retryEffects[0])

		deadline = time.After(2 * time.Second)
		for len(a.Views()) > 0 {
			select {
			case act := <-r.actions:
				r.apply(context.Background(), act)
			case <-deadline:
				t.Fatal("timed out waiting for retry close to remove S1")
			}
		}
		if h.closeCalls.Load() != 1 {
			t.Fatalf("Host.CloseSession called %d times after retry, want 1", h.closeCalls.Load())
		}
	})

	t.Run("runner done unblocks drain immediately", func(t *testing.T) {
		ignore := make(chan struct{})
		defer close(ignore)
		h := &closeLifecycleHost{ignoreCtx: ignore}
		r := lifecycleRunner(t, 16, h)
		r.closeDrainTimeout = 10 * time.Second

		r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "stuck"})
		r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})

		close(r.done)
		// Wait briefly for the drain goroutine to observe r.done and clear closing.
		deadline := time.Now().Add(2 * time.Second)
		for {
			r.mu.Lock()
			stillClosing := r.closing["S1"]
			r.mu.Unlock()
			if !stillClosing {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("drain goroutine did not exit promptly when r.done closed")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if h.closeCalls.Load() != 0 {
			t.Fatalf("Host.CloseSession called %d times after r.done closed, want 0", h.closeCalls.Load())
		}
	})
}

func TestRemoveSessionDeniesRemainingCardsAndDiscardsLateEvents(t *testing.T) {
	a := NewApp(Dark(), &stubHost{})
	a.AddSession("S1", "one")
	a.AddSession("S2", "two")

	// Seed pending/dropped entries and active + queued approval cards on S2.
	a.pending = map[string][]ui.Event{"S2": {{Kind: ui.KindText, Text: "early"}}}
	a.dropped = map[string]int{"S2": 3}
	replyActive := make(chan ui.Decision, 1)
	replyQueued := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S2",
		Request:   ui.Request{ID: "r1", Rule: "shell", Subject: "cmd1"},
		Reply:     replyActive,
	})
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S2",
		Request:   ui.Request{ID: "r2", Rule: "shell", Subject: "cmd2"},
		Reply:     replyQueued,
	})

	a.RemoveSession("S2")

	for name, ch := range map[string]chan ui.Decision{"active": replyActive, "queued": replyQueued} {
		select {
		case d := <-ch:
			if d.Allow {
				t.Fatalf("%s approval was granted on RemoveSession; must deny", name)
			}
		default:
			t.Fatalf("%s approval was not denied on RemoveSession", name)
		}
	}
	if _, ok := a.pending["S2"]; ok {
		t.Fatal("a.pending[S2] was not deleted on RemoveSession")
	}
	if _, ok := a.dropped["S2"]; ok {
		t.Fatal("a.dropped[S2] was not deleted on RemoveSession")
	}

	// Late events after RemoveSession must be discarded without creating
	// pending or dropped entries.
	for i := 0; i < maxHeld+5; i++ {
		a.Dispatch(ActionEvent{
			SessionID: "S2",
			Event:     ui.Event{Kind: ui.KindText, Text: "late"},
		})
	}
	if len(a.pending["S2"]) != 0 {
		t.Fatalf("late events buffered in a.pending[S2]: %d", len(a.pending["S2"]))
	}
	if a.dropped["S2"] != 0 {
		t.Fatalf("late events incremented a.dropped[S2]: %d", a.dropped["S2"])
	}
}
