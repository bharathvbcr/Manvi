package tui

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestDaemonSyncUpdatesStatusBarTabStateAndSessionsOverlay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	app := NewApp(Dark(), nil)
	app.now = func() time.Time { return now }
	app.Dispatch(ActionResize{W: 120, H: 40})
	app.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})

	v := app.Current()
	if v == nil {
		t.Fatal("expected active view")
	}
	v.now = func() time.Time { return now }

	app.Dispatch(ActionDaemonSync{
		Sessions: []DaemonSessionSummary{
			{
				ScheduleID: "sched-1",
				SessionID:  "store-1",
				ViewID:     "S1",
				Prompt:     "summarize tests",
				Status:     "pending",
				RunAt:      now.Add(2 * time.Minute),
			},
			{
				ScheduleID: "sched-2",
				SessionID:  "store-2",
				Prompt:     "apply refactor",
				Status:     "approval_waiting",
				ApprovalID: "appr-1",
			},
		},
		ParkedApprovals: 1,
	})

	if v.Status.ScheduledCount != 2 {
		t.Fatalf("ScheduledCount = %d, want 2", v.Status.ScheduledCount)
	}
	if v.Status.NextScheduleIn != 120 {
		t.Fatalf("NextScheduleIn = %d, want 120", v.Status.NextScheduleIn)
	}
	if v.Status.DaemonParkedApprovals != 1 {
		t.Fatalf("DaemonParkedApprovals = %d, want 1", v.Status.DaemonParkedApprovals)
	}

	// Tab state reflects pending schedule.
	st, label := v.tabState(now)
	if st != tabScheduled || !strings.Contains(label, "scheduled 2m") {
		t.Fatalf("tabState = (%v, %q), want (tabScheduled, scheduled 2m)", st, label)
	}

	// Status bar renders daemon approval/schedule status.
	barRect := render.Rect{X: 0, Y: 0, W: 120, H: 1}
	buf := render.NewBuffer(120, 1)
	DrawStatusBar(buf, barRect, Dark(), v.Status, 0, nil, false)
	row := rectString(buf, barRect)
	if !strings.Contains(row, "daemon: 1 approval") {
		t.Fatalf("status bar missing daemon approval indicator: %q", row)
	}

	// SessionsOverlayWithDaemon includes both open tab S1 and daemon-only store-2.
	ov := SessionsOverlayWithDaemon(app.views, app.active, app.daemonSessions)
	if len(ov.items) != 2 {
		t.Fatalf("overlay items = %d, want 2", len(ov.items))
	}
	if ov.items[1].Value != "resume:store-2" || !strings.Contains(ov.items[1].Detail, "approval parked") {
		t.Fatalf("unexpected daemon overlay item: %+v", ov.items[1])
	}

	// Selecting the daemon session emits EffectResumeSession.
	app.overlay = ov
	app.overlay.Move(1)
	effs := app.acceptOverlay()
	if len(effs) != 1 {
		t.Fatalf("expected 1 effect, got %d", len(effs))
	}
	res, ok := effs[0].(EffectResumeSession)
	if !ok || res.StoreID != "store-2" {
		t.Fatalf("expected EffectResumeSession{StoreID: store-2}, got %#v", effs[0])
	}
}

func TestRateLimitExceedingCeilingOffersSchedule(t *testing.T) {
	t.Parallel()
	app := NewApp(Dark(), nil)
	app.Dispatch(ActionResize{W: 120, H: 40})
	app.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})

	rateErr := (&transport.Error{
		Provider: "anthropic",
		Status:   http.StatusTooManyRequests,
		Body:     "rate_limit_error",
	}).WithRetryHint("180")
	app.Dispatch(ActionTurnEnded{
		SessionID: "S1",
		Err:       fmt.Errorf("turn failed: %w", rateErr),
	})

	if !strings.Contains(app.notice, "/schedule 3m") {
		t.Fatalf("expected rate-limit schedule offer in notice, got %q", app.notice)
	}
}
