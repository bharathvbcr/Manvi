package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestCancelDuringTurnWithQueuedPromptsDoesNotAutoSubmit(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})

	// Queue two follow-up prompts while the turn is busy.
	typeText(a, "follow-up one")
	if eff := key(a, "enter"); len(eff) != 0 {
		t.Fatalf("queued prompt unexpectedly submitted: %#v", eff)
	}
	typeText(a, "follow-up two")
	if eff := key(a, "enter"); len(eff) != 0 {
		t.Fatalf("second queued prompt unexpectedly submitted: %#v", eff)
	}
	v := currentView(t, a)
	if len(v.Queued()) != 2 {
		t.Fatalf("queued count = %d, want 2", len(v.Queued()))
	}

	// Press Ctrl+C: emits EffectCancel and sets persistent BusyLabel="cancelling".
	eff := key(a, "ctrl+c")
	if len(eff) != 1 {
		t.Fatalf("ctrl+c effects = %#v, want 1 EffectCancel", eff)
	}
	if c, ok := eff[0].(EffectCancel); !ok || c.SessionID != "S1" {
		t.Fatalf("got %#v, want EffectCancel{SessionID: S1}", eff[0])
	}
	if v.Status.BusyLabel != "cancelling" {
		t.Fatalf("BusyLabel = %q, want %q", v.Status.BusyLabel, "cancelling")
	}
	if got := v.activity(); got != "cancelling" {
		t.Fatalf("activity() = %q, want %q", got, "cancelling")
	}

	// Turn exits with Canceled: true -> becomes idle and does NOT dequeue.
	endEffects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
	if len(endEffects) != 0 {
		t.Fatalf("cancelled turn auto-submitted queued prompt: %#v", endEffects)
	}
	if v.Status.Busy {
		t.Fatal("session remained busy after cancelled turn ended")
	}
	if v.outcome != outcomeCanceled {
		t.Fatalf("outcome = %v, want outcomeCanceled", v.outcome)
	}
	if len(v.Queued()) != 2 {
		t.Fatalf("queued prompts were consumed on cancel: got %v", v.Queued())
	}
}

func TestFailedTurnDoesNotAutoSubmitQueuedPrompts(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	v := currentView(t, a)
	v.Queue("queued after failure")

	effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Err: errors.New("provider error")})
	if len(effects) != 0 {
		t.Fatalf("failed turn auto-submitted queued prompt: %#v", effects)
	}
	if v.Status.Busy {
		t.Fatal("session remained busy after failed turn ended")
	}
	if v.outcome != outcomeFailed {
		t.Fatalf("outcome = %v, want outcomeFailed", v.outcome)
	}
	if len(v.Queued()) != 1 {
		t.Fatalf("queued prompt was consumed on failure: %v", v.Queued())
	}
}

func TestStartTurnSetsCanceledFlagOnContextCanceled(t *testing.T) {
	for _, tc := range []struct {
		name      string
		returnErr func(context.Context) error
	}{
		{
			name: "direct context.Canceled",
			returnErr: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
		},
		{
			name: "wrapped context.Canceled",
			returnErr: func(ctx context.Context) error {
				<-ctx.Done()
				return fmt.Errorf("aborted: %w", ctx.Err())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := lifecycleRunner(t, 16, &stubHost{})
			r.startTurn(context.Background(), "S1", tc.returnErr)
			r.runEffect(context.Background(), EffectCancel{SessionID: "S1"})

			var ended *ActionTurnEnded
			deadline := time.After(2 * time.Second)
			for ended == nil {
				select {
				case act := <-r.actions:
					if e, ok := act.(ActionTurnEnded); ok {
						ended = &e
					}
				case <-deadline:
					t.Fatal("timed out waiting for ActionTurnEnded")
				}
			}
			if !ended.Canceled {
				t.Fatalf("ActionTurnEnded.Canceled = false, want true")
			}
			if ended.Err != nil {
				t.Fatalf("ActionTurnEnded.Err = %v, want nil", ended.Err)
			}
		})
	}
}

func TestClearQueueMethodAndKeyBinding(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.Queue("one")
	v.Queue("two")
	if n := v.ClearQueue(); n != 2 {
		t.Fatalf("ClearQueue() = %d, want 2", n)
	}
	if len(v.Queued()) != 0 {
		t.Fatalf("Queued() = %v, want empty", v.Queued())
	}
	if n := v.ClearQueue(); n != 0 {
		t.Fatalf("second ClearQueue() = %d, want 0", n)
	}

	// Test key binding (alt+k -> CmdClearQueue).
	if got := resolve("alt+k", CtxPrompt); got != CmdClearQueue {
		t.Fatalf("resolve(alt+k, CtxPrompt) = %v, want CmdClearQueue", got)
	}
	v.Queue("alpha")
	v.Queue("beta")
	key(a, "alt+k")
	if len(v.Queued()) != 0 {
		t.Fatalf("alt+k did not clear queue: %v", v.Queued())
	}
	notice, _ := a.Notice()
	if !strings.Contains(notice, "cleared 2 queued prompts") {
		t.Fatalf("notice = %q, want cleared count", notice)
	}

	// In dashboard mode, alt+k targets the highlighted session.
	s2 := a.AddSession("S2", "second")
	v.Queue("stay")
	s2.Queue("drop")
	key(a, "ctrl+g")
	a.dashboard.Select(1)
	key(a, "alt+k")
	if len(s2.Queued()) != 0 {
		t.Fatalf("dashboard alt+k did not clear highlighted session queue: %v", s2.Queued())
	}
	if len(v.Queued()) != 1 {
		t.Fatalf("dashboard alt+k cleared non-selected session queue: %v", v.Queued())
	}
}

func TestCtrlCDismissesOverlayWithoutClearingDraft(t *testing.T) {
	if got := resolve("ctrl+c", CtxOverlay); got != CmdDismiss {
		t.Fatalf("resolve(ctrl+c, CtxOverlay) = %v, want CmdDismiss", got)
	}
	a, _ := newTestApp()
	typeText(a, "keep this draft")
	a.overlay = HelpOverlay()

	effects := key(a, "ctrl+c")
	if len(effects) != 0 {
		t.Fatalf("ctrl+c in overlay emitted effects: %#v", effects)
	}
	if a.overlay != nil {
		t.Fatal("ctrl+c did not dismiss overlay")
	}
	if got := currentView(t, a).Prompt.Value(); got != "keep this draft" {
		t.Fatalf("draft = %q, want %q", got, "keep this draft")
	}
}

func TestCtrlCInDashboardTargetsHighlightedSession(t *testing.T) {
	a, _ := newTestApp()
	s1 := a.Current()
	s2 := a.AddSession("S2", "session two")
	a.showSession(0) // S1 is active
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	a.Dispatch(ActionTurnStarted{SessionID: "S2"})

	key(a, "ctrl+g")
	a.dashboard.Select(1) // highlight S2 while S1 was active

	effects := key(a, "ctrl+c")
	if len(effects) != 1 {
		t.Fatalf("dashboard ctrl+c effects = %#v, want 1 EffectCancel", effects)
	}
	c, ok := effects[0].(EffectCancel)
	if !ok || c.SessionID != "S2" {
		t.Fatalf("got %#v, want EffectCancel{SessionID: S2}", effects[0])
	}
	if s2.Status.BusyLabel != "cancelling" {
		t.Fatalf("S2 BusyLabel = %q, want cancelling", s2.Status.BusyLabel)
	}
	if s1.Status.BusyLabel == "cancelling" {
		t.Fatal("S1 was unexpectedly marked cancelling when S2 was highlighted")
	}

	// Dashboard renders the cancelling state visibly.
	buf := drawAt(a, 120, 30)
	if out := bufferString(buf); !strings.Contains(out, "cancelling") {
		t.Fatalf("dashboard frame did not show cancelling state:\n%s", out)
	}
}

func TestSecondCtrlCEscalatesToForceStop(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})

	// First Ctrl+C enters cancelling.
	eff1 := key(a, "ctrl+c")
	if len(eff1) != 1 {
		t.Fatalf("first ctrl+c effects = %#v", eff1)
	}
	if _, ok := eff1[0].(EffectCancel); !ok {
		t.Fatalf("first ctrl+c = %#v, want EffectCancel", eff1[0])
	}
	if v.Status.BusyLabel != "cancelling" {
		t.Fatalf("BusyLabel = %q, want cancelling", v.Status.BusyLabel)
	}

	// Second Ctrl+C escalates to EffectForceStop, frees UI, logs transcript notice.
	eff2 := key(a, "ctrl+c")
	if len(eff2) != 1 {
		t.Fatalf("second ctrl+c effects = %#v", eff2)
	}
	fs, ok := eff2[0].(EffectForceStop)
	if !ok || fs.SessionID != "S1" {
		t.Fatalf("second ctrl+c = %#v, want EffectForceStop{SessionID: S1}", eff2[0])
	}
	if v.Status.Busy {
		t.Fatal("session remained busy after force-stop escalation")
	}
	foundNotice := false
	for _, entry := range v.Scroll.Entries() {
		if entry.Event.Kind == ui.KindNotice && strings.Contains(entry.Event.Text, "force-stopped") {
			foundNotice = true
			break
		}
	}
	if !foundNotice {
		t.Fatal("force-stop escalation did not record a transcript notice")
	}

	// Runner-level: EffectForceStop detaches the stalled turn so a new turn can
	// start and the late exit of the stalled turn does not clobber the new turn.
	r := lifecycleRunner(t, 16, &stubHost{})
	stalledRelease := make(chan struct{})
	r.startTurn(context.Background(), "S1", func(context.Context) error {
		<-stalledRelease
		return nil
	})
	if len(r.Busy("")) != 1 {
		t.Fatal("stalled turn did not register")
	}
	r.runEffect(context.Background(), EffectForceStop{SessionID: "S1"})
	if len(r.Busy("")) != 0 {
		t.Fatalf("Busy after EffectForceStop = %v, want empty", r.Busy(""))
	}

	// Start a second turn on S1 while the first goroutine is still blocked.
	secondRelease := make(chan struct{})
	r.startTurn(context.Background(), "S1", func(context.Context) error {
		<-secondRelease
		return nil
	})
	if len(r.Busy("")) != 1 {
		t.Fatal("new turn after force-stop did not register")
	}

	// Release the old stalled goroutine; it must NOT remove the new turn.
	close(stalledRelease)
	time.Sleep(30 * time.Millisecond)
	if len(r.Busy("")) != 1 {
		t.Fatal("exiting force-stopped turn clobbered the active replacement turn")
	}
	close(secondRelease)
	if !r.waitTurns(2 * time.Second) {
		t.Fatal("turns did not finish")
	}
}

type closeSyncHost struct {
	stubHost
	mu                 sync.Mutex
	turnPersisted      atomic.Bool
	closeCalled        atomic.Bool
	persistedAtClose   atomic.Bool
	closeSessionCalled chan string
	ignoreCtx          chan struct{}
}

func (h *closeSyncHost) Submit(ctx context.Context, _, _ string, _ ...llm.ImageBlock) error {
	if h.ignoreCtx != nil {
		<-h.ignoreCtx
		return nil
	}
	<-ctx.Done()
	time.Sleep(40 * time.Millisecond)
	h.turnPersisted.Store(true)
	return ctx.Err()
}

func (h *closeSyncHost) CloseSession(_ context.Context, id string) error {
	h.persistedAtClose.Store(h.turnPersisted.Load())
	h.closeCalled.Store(true)
	if h.closeSessionCalled != nil {
		h.closeSessionCalled <- id
	}
	return nil
}

func TestCloseSessionCancelsTurnDrainsBeforeReleasingLease(t *testing.T) {
	t.Run("drains turn before CloseSession", func(t *testing.T) {
		h := &closeSyncHost{closeSessionCalled: make(chan string, 1)}
		r := lifecycleRunner(t, 16, h)
		r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "work"})

		// EffectCloseSession must not block the caller (UI loop).
		within(t, 100*time.Millisecond, "runEffect(EffectCloseSession)", func() {
			r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})
		})

		// Wait for actionRemoveSession on r.actions.
		removed := false
		deadline := time.After(2 * time.Second)
		for !removed {
			select {
			case act := <-r.actions:
				if rm, ok := act.(actionRemoveSession); ok && rm.ID == "S1" {
					removed = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for actionRemoveSession")
			}
		}
		if !h.closeCalled.Load() {
			t.Fatal("Host.CloseSession was not called")
		}
		if !h.persistedAtClose.Load() {
			t.Fatal("Host.CloseSession ran before the cancelled turn finished draining")
		}
	})

	t.Run("bounded drain timeout on stuck turn", func(t *testing.T) {
		ignore := make(chan struct{})
		h := &closeSyncHost{
			closeSessionCalled: make(chan string, 1),
			ignoreCtx:          ignore,
		}
		a := NewApp(Dark(), h)
		a.AddSession("S1", "session one")
		a.Dispatch(ActionResize{W: 100, H: 30})
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})

		r := lifecycleRunner(t, 16, h)
		r.app = a
		r.closeDrainTimeout = 80 * time.Millisecond
		r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "stuck"})
		r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})

		var closeFailed *actionSessionCloseFailed
		deadline := time.After(2 * time.Second)
		for closeFailed == nil {
			select {
			case act := <-r.actions:
				switch act := act.(type) {
				case actionSessionCloseFailed:
					cp := act
					closeFailed = &cp
				case actionRemoveSession:
					if act.ID == "S1" {
						t.Fatal("actionRemoveSession must not fire when turn outlives drain timeout")
					}
				}
			case <-deadline:
				t.Fatal("timed out waiting for actionSessionCloseFailed")
			}
		}
		if closeFailed.SessionID != "S1" {
			t.Fatalf("actionSessionCloseFailed.SessionID = %q, want S1", closeFailed.SessionID)
		}
		if closeFailed.Err == nil || !strings.Contains(closeFailed.Err.Error(), "lease remains held") {
			t.Fatalf("actionSessionCloseFailed.Err = %v, want clear lease-held message", closeFailed.Err)
		}
		if h.closeCalled.Load() {
			t.Fatal("Host.CloseSession must not be called while stuck turn is still running")
		}
		if busy := r.Busy(""); len(busy) != 1 || busy[0] != "S1" {
			t.Fatalf("Runner.Busy = %v, want [S1] while stuck turn is still running", busy)
		}

		// Dispatching actionSessionCloseFailed keeps the view visible in error state.
		a.Dispatch(*closeFailed)
		v := a.viewByID("S1")
		if v == nil {
			t.Fatal("session S1 was unexpectedly removed on close failure")
		}
		if v.Lifecycle() != SessionActive {
			t.Fatalf("lifecycle after close failure = %v, want SessionActive", v.Lifecycle())
		}
		if v.Error() == "" {
			t.Fatal("expected view error to be populated after close failure")
		}
		notice, kind := a.Notice()
		if kind != StatusBlock || !strings.Contains(notice, "lease remains held") {
			t.Fatalf("notice = (%q, %v), want StatusBlock mentioning lease remains held", notice, kind)
		}

		// Once the stuck turn finally exits, Busy clears and a retry closes cleanly.
		close(ignore)
		r.turns.Wait()
		if busy := r.Busy(""); len(busy) != 0 {
			t.Fatalf("Runner.Busy after stuck turn exit = %v, want empty", busy)
		}
		r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})
		removed := false
		deadline = time.After(2 * time.Second)
		for !removed {
			select {
			case act := <-r.actions:
				if rm, ok := act.(actionRemoveSession); ok && rm.ID == "S1" {
					removed = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for actionRemoveSession on retry")
			}
		}
		if !h.closeCalled.Load() {
			t.Fatal("Host.CloseSession was not called on retry after turn exited")
		}
	})
}

func TestCloseSessionUnblocksPendingApprovalWithRefusal(t *testing.T) {
	var (
		approveDone     = make(chan ui.Decision, 1)
		approveReturned atomic.Bool
		returnedAtClose atomic.Bool
		closeCalledCh   = make(chan struct{}, 1)
	)
	h := &closeSyncHost{}
	r := lifecycleRunner(t, 16, h)
	approver := r.Approver("S1")

	// Start a turn that blocks inside Approver.Approve.
	r.startTurn(context.Background(), "S1", func(ctx context.Context) error {
		d, err := approver.Approve(ctx, ui.Request{
			ID:      "req-1",
			Rule:    "shell",
			Subject: "rm -rf /tmp/test",
		})
		approveReturned.Store(true)
		approveDone <- d
		if err != nil {
			return err
		}
		return ctx.Err()
	})

	// Wait until ActionApprovalRequest is delivered so we know Approve is blocked.
	gotReq := false
	deadline := time.After(2 * time.Second)
	for !gotReq {
		select {
		case act := <-r.actions:
			if _, ok := act.(ActionApprovalRequest); ok {
				gotReq = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for ActionApprovalRequest")
		}
	}

	// Swap in a host wrapper that records whether Approve already unblocked before CloseSession.
	r.cfg.Host = &approvalCloseHost{
		onClose: func() {
			returnedAtClose.Store(approveReturned.Load())
			closeCalledCh <- struct{}{}
		},
	}

	r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})

	// Approve must unblock with Allow: false (never granted, never leaked).
	select {
	case d := <-approveDone:
		if d.Allow {
			t.Fatal("unblocked approval on close granted permission; must refuse")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Approver.Approve leaked and did not unblock on session close")
	}

	select {
	case <-closeCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Host.CloseSession was not called")
	}
	if !returnedAtClose.Load() {
		t.Fatal("Host.CloseSession ran before blocked Approver.Approve returned")
	}

	// actionRemoveSession arrives after CloseSession.
	removed := false
	deadline = time.After(2 * time.Second)
	for !removed {
		select {
		case act := <-r.actions:
			if rm, ok := act.(actionRemoveSession); ok && rm.ID == "S1" {
				removed = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for actionRemoveSession")
		}
	}
}

type approvalCloseHost struct {
	stubHost
	onClose func()
}

func (h *approvalCloseHost) CloseSession(context.Context, string) error {
	if h.onClose != nil {
		h.onClose()
	}
	return nil
}

func TestBoundedActionDrainDoesNotStarveCtrlCDuring512EventBurst(t *testing.T) {
	t.Run("caps drain batch at maxActionDrain", func(t *testing.T) {
		a, h := newTestApp()
		r := lifecycleRunner(t, 512, h)
		r.app = a
		for i := range 512 {
			r.actions <- ActionEvent{
				SessionID: "S1",
				Event:     ui.Event{Kind: ui.KindText, Text: fmt.Sprintf("chunk-%d", i)},
			}
		}

		_, _, hasInput := r.drainActions(context.Background(), nil)
		if hasInput {
			t.Fatal("unexpected input reported when readerEvents is nil")
		}
		remaining := len(r.actions)
		wantRemaining := 512 - maxActionDrain
		if remaining != wantRemaining {
			t.Fatalf("remaining actions = %d, want %d (drained %d, cap %d)",
				remaining, wantRemaining, 512-remaining, maxActionDrain)
		}
	})

	t.Run("yields immediately to Ctrl+C during 512-event burst", func(t *testing.T) {
		a, h := newTestApp()
		r := lifecycleRunner(t, 512, h)
		r.app = a
		r.app.Dispatch(ActionTurnStarted{SessionID: "S1"})

		for i := range 512 {
			r.actions <- ActionEvent{
				SessionID: "S1",
				Event:     ui.Event{Kind: ui.KindText, Text: fmt.Sprintf("chunk-%d", i)},
			}
		}

		readerEvents := make(chan input.Event, 1)
		readerEvents <- input.Key{Type: input.KeyRunes, Runes: []rune{'c'}, Mod: input.ModCtrl}

		ev, ok, hasInput := r.drainActions(context.Background(), readerEvents)
		if !hasInput || !ok {
			t.Fatalf("drainActions did not yield to pending Ctrl+C (hasInput=%v, ok=%v)", hasInput, ok)
		}
		acts := actionsFor(ev)
		if len(acts) != 1 {
			t.Fatalf("actionsFor(ctrl+c) = %#v", acts)
		}
		r.apply(context.Background(), acts[0])
		if got := r.app.Current().Status.BusyLabel; got != "cancelling" {
			t.Fatalf("BusyLabel after Ctrl+C = %q, want cancelling", got)
		}
		if len(r.actions) < 512-maxActionDrain {
			t.Fatalf("drained more than one bounded batch before handling Ctrl+C: remaining=%d", len(r.actions))
		}
	})
}

func TestClosingLifecycleStateDashboardChipAndGuards(t *testing.T) {
	a, _ := newTestApp()
	a.AddSession("S2", "session two")
	a.Dispatch(ActionResize{W: 120, H: 30})
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})

	s1 := viewNamed(t, a, "S1")
	s1.Queue("queued follow-up")

	// Block S1 on two approval cards (one active, one queued behind it).
	reply1 := make(chan ui.Decision, 1)
	reply2 := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   ui.Request{ID: "req-1", Rule: "shell", Subject: "cmd1"},
		Reply:     reply1,
	})
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   ui.Request{ID: "req-2", Rule: "shell", Subject: "cmd2"},
		Reply:     reply2,
	})
	if s1.Approval() == nil || s1.PendingApprovals() != 1 {
		t.Fatalf("expected 1 active and 1 pending approval before close; got active=%v pending=%d",
			s1.Approval() != nil, s1.PendingApprovals())
	}

	// Switch to dashboard, select S1 (index 0), and press CmdCloseSession (ctrl+x).
	key(a, "ctrl+g")
	a.dashboard.Select(0)
	effects := key(a, "ctrl+x")

	if s1.Lifecycle() != SessionClosing || !s1.Closing() {
		t.Fatalf("S1 lifecycle = %v, want SessionClosing", s1.Lifecycle())
	}
	if len(s1.Queued()) != 0 {
		t.Fatalf("S1 queued prompts not cleared on close: %v", s1.Queued())
	}
	if s1.Approval() != nil || s1.PendingApprovals() != 0 {
		t.Fatalf("S1 approvals not drained on close: active=%v pending=%d", s1.Approval() != nil, s1.PendingApprovals())
	}

	var deniedReplies []chan ui.Decision
	var closeEffCount int
	for _, eff := range effects {
		switch e := eff.(type) {
		case EffectDecide:
			if e.Decision.Allow {
				t.Fatal("closing session granted an approval instead of denying it")
			}
			deniedReplies = append(deniedReplies, e.Reply)
		case EffectCloseSession:
			if e.SessionID != "S1" {
				t.Fatalf("EffectCloseSession targeted %q, want S1", e.SessionID)
			}
			closeEffCount++
		}
	}
	if len(deniedReplies) != 2 || deniedReplies[0] != reply1 || deniedReplies[1] != reply2 {
		t.Fatalf("expected both active and queued approvals to be denied, got %d decisions", len(deniedReplies))
	}
	if closeEffCount != 1 {
		t.Fatalf("EffectCloseSession count = %d, want 1", closeEffCount)
	}

	// Render dashboard and verify the closing chip appears on S1's row.
	buf := render.NewBuffer(120, 30)
	a.dashboard.Draw(buf, buf.Bounds(), Dark(), a.Views(), "S2", 1, false)
	var rendered strings.Builder
	for y := range buf.H {
		for x := range buf.W {
			if r := buf.Cell(x, y).R; r != 0 {
				rendered.WriteRune(r)
			}
		}
		rendered.WriteByte('\n')
	}
	if !strings.Contains(rendered.String(), "closing") {
		t.Fatalf("dashboard did not render closing chip:\n%s", rendered.String())
	}

	// Duplicate close is a safe no-op.
	if dup := key(a, "ctrl+x"); len(dup) != 0 {
		t.Fatalf("duplicate close emitted effects: %#v", dup)
	}

	// Opening a closing row from dashboard is a safe no-op.
	if eff := key(a, "enter"); len(eff) != 0 || a.mode != ModeDashboard {
		t.Fatalf("Enter on closing row switched mode=%v effects=%#v, want ModeDashboard no-op", a.mode, eff)
	}

	// Renaming a closing row is a safe no-op (no rename overlay).
	if eff := a.Dispatch(ActionRune{Runes: []rune{'r'}}); len(eff) != 0 || a.overlay != nil {
		t.Fatalf("rename on closing row opened overlay=%v effects=%#v, want no-op", a.overlay, eff)
	}

	// Incoming approval request while SessionClosing is denied immediately.
	reply3 := make(chan ui.Decision, 1)
	lateEffects := a.Dispatch(ActionApprovalRequest{
		SessionID: "S1",
		Request:   ui.Request{ID: "req-3", Rule: "shell", Subject: "cmd3"},
		Reply:     reply3,
	})
	if len(lateEffects) != 1 {
		t.Fatalf("late approval effects = %#v, want 1 denyEffect", lateEffects)
	}
	if dec, ok := lateEffects[0].(EffectDecide); !ok || dec.Reply != reply3 || dec.Decision.Allow {
		t.Fatalf("late approval effect = %#v, want denyEffect for reply3", lateEffects[0])
	}
	if s1.Approval() != nil {
		t.Fatal("late approval was pushed onto closing session view")
	}

	// Direct submit on a closing view is rejected.
	a.active = 0
	a.mode = ModeSession
	s1.Prompt.SetValue("should not submit")
	if eff := a.forceSubmit(); len(eff) != 0 {
		t.Fatalf("forceSubmit on closing view emitted %#v, want nil", eff)
	}
}

func TestCloseSessionClearsRunnerBusyBeforeRemoveAndDropsLateEvents(t *testing.T) {
	h := &closeSyncHost{closeSessionCalled: make(chan string, 1)}
	r := lifecycleRunner(t, 32, h)
	a := NewApp(Dark(), h)
	a.AddSession("S1", "session one")
	a.AddSession("S2", "session two")
	r.app = a

	// Seed pending/dropped entries for S1 so we verify RemoveSession cleans them.
	a.hold("S1", ui.Event{Kind: ui.KindNotice, Text: "pre-existing"})
	a.dropped["S1"] = 2

	r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "work"})
	if busy := r.Busy("S2"); len(busy) != 1 || busy[0] != "S1" {
		t.Fatalf("Runner.Busy(S2) while S1 running = %v, want [S1]", busy)
	}

	r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})

	// A new turn submitted to S1 while closing is in flight must be rejected by Runner.
	r.startTurn(context.Background(), "S1", func(context.Context) error {
		t.Error("startTurn executed work on a closing session")
		return nil
	})

	// Wait for actionRemoveSession and assert Runner.Busy("S2") is already empty.
	removed := false
	deadline := time.After(2 * time.Second)
	for !removed {
		select {
		case act := <-r.actions:
			if rm, ok := act.(actionRemoveSession); ok && rm.ID == "S1" {
				if busy := r.Busy("S2"); len(busy) != 0 {
					t.Fatalf("Runner.Busy(S2) at actionRemoveSession = %v, want empty", busy)
				}
				a.Dispatch(rm)
				removed = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for actionRemoveSession")
		}
	}

	if _, ok := a.pending["S1"]; ok {
		t.Fatal("App.pending still holds closed session S1")
	}
	if _, ok := a.dropped["S1"]; ok {
		t.Fatal("App.dropped still holds closed session S1")
	}

	// Late ActionEvent for closed S1 must be dropped immediately without leaking into pending/dropped.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "late event"}})
	if _, ok := a.pending["S1"]; ok {
		t.Fatal("late ActionEvent repopulated App.pending for closed session S1")
	}
	if _, ok := a.dropped["S1"]; ok {
		t.Fatal("late ActionEvent repopulated App.dropped for closed session S1")
	}
}
