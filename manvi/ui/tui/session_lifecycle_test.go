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

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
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
	v := a.Current()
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
	if len(v.Queued()) != 0 {
		t.Fatalf("queued prompts were not cleared on cancel: got %v", v.Queued())
	}
	if got := v.Prompt.Value(); got != "follow-up one" {
		t.Fatalf("composer = %q, want %q", got, "follow-up one")
	}
}

func TestFailedTurnDoesNotAutoSubmitQueuedPrompts(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	v := a.Current()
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
	if len(v.Queued()) != 0 {
		t.Fatalf("queued prompt was not cleared on failure: %v", v.Queued())
	}
	if got := v.Prompt.Value(); got != "queued after failure" {
		t.Fatalf("composer = %q, want %q", got, "queued after failure")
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
	v := a.Current()
	v.Queue("one")
	v.Queue("two")
	if cleared := v.ClearQueue(); len(cleared) != 2 || cleared[0] != "one" || cleared[1] != "two" {
		t.Fatalf("ClearQueue() = %v, want [one two]", cleared)
	}
	if len(v.Queued()) != 0 {
		t.Fatalf("Queued() = %v, want empty", v.Queued())
	}
	if cleared := v.ClearQueue(); len(cleared) != 0 {
		t.Fatalf("second ClearQueue() = %v, want empty", cleared)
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
	if got := a.Current().Prompt.Value(); got != "keep this draft" {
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

func (h *closeSyncHost) Submit(ctx context.Context, _, _ string) error {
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
		defer close(ignore)
		h := &closeSyncHost{
			closeSessionCalled: make(chan string, 1),
			ignoreCtx:          ignore,
		}
		r := lifecycleRunner(t, 16, h)
		r.closeDrainTimeout = 80 * time.Millisecond
		r.runEffect(context.Background(), EffectSubmit{SessionID: "S1", Text: "stuck"})
		r.runEffect(context.Background(), EffectCloseSession{SessionID: "S1"})

		var sawTimeoutNotice, sawRemove bool
		deadline := time.After(2 * time.Second)
		for !sawRemove {
			select {
			case act := <-r.actions:
				switch a := act.(type) {
				case ActionNotice:
					if strings.Contains(a.Text, "timed out") {
						sawTimeoutNotice = true
					}
				case actionRemoveSession:
					if a.ID == "S1" {
						sawRemove = true
					}
				}
			case <-deadline:
				t.Fatal("timed out waiting for bounded close teardown")
			}
		}
		if !sawTimeoutNotice {
			t.Fatal("expected timeout notice when closing a stuck turn")
		}
		if !h.closeCalled.Load() {
			t.Fatal("Host.CloseSession was not called after drain timeout")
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
