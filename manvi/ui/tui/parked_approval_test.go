package tui

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// leftParked reports whether effects hand the request back undecided, and fails
// on any decision among them.
func leftParked(t *testing.T, effects []Effect, unanswered chan struct{}) bool {
	t.Helper()
	left := false
	for _, eff := range effects {
		switch e := eff.(type) {
		case EffectDecide:
			t.Errorf("a missing view decided the approval: %+v", e.Decision)
		case EffectLeaveParked:
			left = left || e.Unanswered == unanswered
		}
	}
	return left
}

// A daemon holds its approvals until an operator decides. No view, a closing
// view, or a view closed over the card must neither allow nor deny one.
func TestAMissingViewNeverDecidesAParkedApproval(t *testing.T) {
	ask := func(a *App, unanswered chan struct{}) []Effect {
		return a.Dispatch(ActionApprovalRequest{
			SessionID: "S1", Request: blockedRequest(true),
			Reply: make(chan ui.Decision, 1), Unanswered: unanswered,
		})
	}
	app := func(open bool) *App {
		a := NewApp(Dark(), nil)
		a.Dispatch(ActionResize{W: 120, H: 40})
		if open {
			a.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})
		}
		return a
	}

	t.Run("not registered yet", func(t *testing.T) {
		ch := make(chan struct{}, 1)
		if !leftParked(t, ask(app(false), ch), ch) {
			t.Error("the request was not handed back")
		}
	})
	t.Run("closing", func(t *testing.T) {
		a, ch := app(true), make(chan struct{}, 1)
		if v := a.Current(); v != nil {
			v.SetLifecycle(SessionClosing)
		}
		if !leftParked(t, ask(a, ch), ch) {
			t.Error("the request was not handed back")
		}
	})
	t.Run("closed over the card", func(t *testing.T) {
		a, ch := app(true), make(chan struct{}, 1)
		if effects := ask(a, ch); len(effects) != 0 {
			t.Fatalf("raising the card produced %v", effects)
		}
		if v := a.Current(); v == nil || v.Approval() == nil {
			t.Fatal("no card was raised")
		}
		if !leftParked(t, a.Dispatch(actionRemoveSession{ID: "S1"}), ch) {
			t.Error("the request was not handed back")
		}
	})
}
