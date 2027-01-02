package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestDashboard60ColsShowsSafetyRailApprovalWaitingChipAndDegradedCounts(t *testing.T) {
	a, _ := newTestApp()
	v1 := a.Current()
	v1.Title = "primary-session"
	v1.Status.Posture = "strict"
	v1.Status.Model = "anthropic/claude-sonnet-4-5"
	v1.Status.InputTokens = 12400
	v1.Status.OutputTokens = 3800
	v1.Status.Degraded = []string{"stale code graph", "end-of-turn check failed"}
	v1.Apply(ui.Event{Kind: ui.KindError, Text: "provider timeout"})

	v2 := a.AddSession("S2", "scheduled-worker")
	v2.Status.Posture = flags.PostureDev
	v2.Status.Model = "openai/gpt-5"
	v2.Status.ScheduledState = "approval_waiting"
	v2.Status.DaemonParkedApprovals = 2

	a.mode = ModeDashboard
	frame := renderFullFrame(a, 60, 20)

	if !strings.Contains(frame, "approval_waiting") {
		t.Fatalf("60-col dashboard missing approval_waiting chip:\n%s", frame)
	}
	if !strings.Contains(frame, "provider timeout") {
		t.Fatalf("60-col dashboard clipped session error:\n%s", frame)
	}
	if !strings.Contains(frame, "1 unrun") {
		t.Fatalf("60-col dashboard clipped unrun check count:\n%s", frame)
	}
	if !strings.Contains(frame, "1 not clean") {
		t.Fatalf("60-col dashboard clipped not-clean outcome count:\n%s", frame)
	}
	if !strings.Contains(frame, "daemon: 2") {
		t.Fatalf("60-col dashboard missing daemon parked approval alert:\n%s", frame)
	}
}

func TestDashboardShowsApprovalWaitingChipForParkedDaemonApprovalsAlone(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	v.Title = "daemon-session"
	v.Status.DaemonParkedApprovals = 1

	a.mode = ModeDashboard
	frame := renderFullFrame(a, 60, 16)
	if !strings.Contains(frame, "approval_waiting") {
		t.Fatalf("dashboard missing approval_waiting chip when DaemonParkedApprovals > 0:\n%s", frame)
	}
}

func TestStatusBar60ColsRetainsCriticalDaemonAlertsAheadOfTaskIDAndModel(t *testing.T) {
	cases := []struct {
		name string
		st   Status
		want string
	}{
		{
			name: "daemon_parked_approvals",
			st: Status{
				Posture:               "strict",
				TaskID:                "TASK-1234567890",
				Model:                 "anthropic/claude-sonnet-4-5-20250929",
				WorkspaceRoot:         "/workspace/manvi",
				GitBranch:             "feature/safety-rail",
				DaemonParkedApprovals: 2,
			},
			want: "daemon: 2 approval",
		},
		{
			name: "daemon_down",
			st: Status{
				Posture:       "strict",
				TaskID:        "TASK-1234567890",
				Model:         "anthropic/claude-sonnet-4-5-20250929",
				WorkspaceRoot: "/workspace/manvi",
				DaemonDown:    true,
			},
			want: "sched: daemon off",
		},
		{
			name: "scheduled_approval_waiting",
			st: Status{
				Posture:        "strict",
				TaskID:         "TASK-1234567890",
				Model:          "anthropic/claude-sonnet-4-5-20250929",
				WorkspaceRoot:  "/workspace/manvi",
				ScheduledState: "approval_waiting",
			},
			want: "sched: approval",
		},
	}

	th := Dark()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Standalone 60-col status bar.
			barRect := render.Rect{X: 0, Y: 0, W: 60, H: 1}
			buf := render.NewBuffer(60, 1)
			DrawStatusBar(buf, barRect, th, tc.st, 0, nil, false)
			row := rectString(buf, barRect)
			if !strings.Contains(row, tc.want) {
				t.Fatalf("60-col DrawStatusBar dropped critical daemon alert %q: %q", tc.want, row)
			}

			// 60-col footer with key hints.
			footerBuf := render.NewBuffer(60, 1)
			DrawFooter(footerBuf, barRect, th, tc.st, CtxPrompt, 0, nil, false)
			footerRow := rectString(footerBuf, barRect)
			if !strings.Contains(footerRow, tc.want) {
				t.Fatalf("60-col DrawFooter dropped critical daemon alert %q: %q", tc.want, footerRow)
			}
		})
	}
}

func TestAgentView4RowNonStrictPaneWithApprovalShowsErrorAndPostureAboveCard(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	v := a.Current()
	v.Status.Posture = flags.PostureDev
	v.Apply(ui.Event{Kind: ui.KindError, Text: "composer send failed"})
	reply := raiseApprovalCold(a, true)

	// Total height 5 = 4 rows above footer + 1 footer row.
	frame := renderFullFrame(a, 60, 5)
	rows := strings.Split(frame, "\n")

	// Row 0 (above the approval card) must show both the error and non-strict warning.
	if !strings.Contains(rows[0], "composer send failed") {
		t.Fatalf("4-row pane safety rail missing session error on row 0:\n%s", frame)
	}
	if !strings.Contains(rows[0], "dev") && !strings.Contains(rows[0], "not strict") {
		t.Fatalf("4-row pane safety rail missing non-strict warning on row 0:\n%s", frame)
	}

	// Approval card below the rail must remain interactive with deny-first default,
	// 400ms quiet period, and Esc-to-deny intact.
	card := v.Approval()
	if card == nil {
		t.Fatal("expected active approval card")
	}
	if !card.painted || card.ControlsClipped() {
		t.Fatalf("4-row pane approval card should stay painted and interactive: painted=%v clipped=%v\n%s",
			card.painted, card.ControlsClipped(), frame)
	}
	if card.option != 0 {
		t.Fatalf("deny-first default broken: option = %d, want 0", card.option)
	}
	if !strings.Contains(frame, "1. deny") || !strings.Contains(frame, "2. allow once") {
		t.Fatalf("4-row pane approval card missing options:\n%s", frame)
	}

	// Quiet period must still block immediate confirm.
	if eff := a.Dispatch(ActionRune{Runes: []rune{'1'}}); advDecided(eff, reply) {
		t.Fatalf("4-row pane answered before 400ms quiet period: %#v", eff)
	}

	// Esc-to-deny works after quiet period.
	clk.advance(approvalQuiet + time.Millisecond)
	eff := key(a, "esc")
	if len(eff) != 1 {
		t.Fatalf("expected Esc to deny after quiet period, got %#v", eff)
	}
	if dec, ok := eff[0].(EffectDecide); !ok || dec.Decision.Allow {
		t.Fatalf("expected deny decision on Esc, got %#v", eff[0])
	}
}

func TestAgentView3RowPaneKeepsSafetyAlertRailVisibleAndFailsClosed(t *testing.T) {
	a, _ := newTestApp()
	clk := newFakeClock(a)
	v := a.Current()
	v.Status.Posture = flags.PostureYolo
	v.Apply(ui.Event{Kind: ui.KindError, Text: "rate limited"})
	reply := raiseApprovalCold(a, true)

	// Total height 4 = 3 rows above footer + 1 footer row.
	frame := renderFullFrame(a, 60, 4)
	rows := strings.Split(frame, "\n")

	if !strings.Contains(rows[0], "rate limited") {
		t.Fatalf("3-row pane safety rail missing error on row 0:\n%s", frame)
	}
	if !strings.Contains(rows[0], "all gates off") && !strings.Contains(rows[0], "not strict") {
		t.Fatalf("3-row pane safety rail missing non-strict warning on row 0:\n%s", frame)
	}

	// With 2 rows remaining for the approval card, it must fail closed on 1/2/Enter
	// while keeping Esc-to-deny live.
	card := v.Approval()
	if !card.ControlsClipped() || card.painted {
		t.Fatalf("3-row pane with safety rail should fail-closed on clipped card: clipped=%v painted=%v\n%s",
			card.ControlsClipped(), card.painted, frame)
	}
	clk.advance(2 * approvalQuiet)
	if eff := a.Dispatch(ActionRune{Runes: []rune{'2'}}); advDecided(eff, reply) {
		t.Fatalf("3-row clipped card accepted digit 2: %#v", eff)
	}
	eff := key(a, "esc")
	if len(eff) != 1 {
		t.Fatalf("expected Esc to deny on 3-row pane, got %#v", eff)
	}
	if dec, ok := eff[0].(EffectDecide); !ok || dec.Decision.Allow {
		t.Fatalf("expected deny decision on Esc, got %#v", eff[0])
	}
}

func TestCollectSafetyAlertsPriorityOrderAndCleanEmpty(t *testing.T) {
	// Clean strict session yields zero alerts.
	if got := CollectSafetyAlerts(Status{Posture: "strict"}, ""); len(got) != 0 {
		t.Fatalf("clean strict session returned alerts: %+v", got)
	}

	// All 7 safety signals active simultaneously must be emitted in deterministic priority order.
	st := Status{
		Posture:               flags.PostureYolo,
		Degraded:              []string{"stale code graph", "end-of-turn check failed"},
		DaemonParkedApprovals: 3,
		ScheduledState:        "approval_waiting",
		DaemonDown:            true,
	}
	alerts := CollectSafetyAlerts(st, "line1\nline2")
	wantKinds := []SafetyAlertKind{
		SafetyAlertError,
		SafetyAlertDaemonApprovals,
		SafetyAlertScheduledApproval,
		SafetyAlertDaemonDown,
		SafetyAlertUnrunChecks,
		SafetyAlertNotClean,
		SafetyAlertNonStrict,
	}
	if len(alerts) != len(wantKinds) {
		t.Fatalf("len(alerts) = %d, want %d: %+v", len(alerts), len(wantKinds), alerts)
	}
	for i, want := range wantKinds {
		if alerts[i].Kind != want {
			t.Fatalf("alerts[%d].Kind = %v, want %v (all=%+v)", i, alerts[i].Kind, want, alerts)
		}
		if i > 0 && alerts[i].Priority <= alerts[i-1].Priority {
			t.Fatalf("priorities not strictly increasing at %d: %d <= %d", i, alerts[i].Priority, alerts[i-1].Priority)
		}
	}
	if !strings.Contains(alerts[0].Full, "line1; line2") {
		t.Fatalf("multiline error not flattened cleanly: %q", alerts[0].Full)
	}
}

func TestCollectDashboardSafetyAlertsDeduplicatesDaemonParkedApprovals(t *testing.T) {
	v1 := NewAgentView("S1", "one")
	v1.Status.Posture = "strict"
	v1.Status.DaemonParkedApprovals = 2
	v1.Status.Degraded = []string{"stale graph"}

	v2 := NewAgentView("S2", "two")
	v2.Status.Posture = "strict"
	v2.Status.DaemonParkedApprovals = 2 // mirrored by ActionDaemonSync across all tabs
	v2.Status.Degraded = []string{"end-of-turn check failed"}

	alerts := CollectDashboardSafetyAlerts([]*AgentView{v1, v2})
	if len(alerts) != 3 {
		t.Fatalf("expected 3 aggregated alerts (daemon, unrun, not clean), got %+v", alerts)
	}
	if alerts[0].Kind != SafetyAlertDaemonApprovals || !strings.Contains(alerts[0].Full, "daemon: 2 approval") {
		t.Fatalf("expected daemon parked approvals deduped to 2, got %+v", alerts[0])
	}
	if alerts[1].Kind != SafetyAlertUnrunChecks || alerts[1].Short != "1 unrun" {
		t.Fatalf("expected 1 unrun check, got %+v", alerts[1])
	}
	if alerts[2].Kind != SafetyAlertNotClean || alerts[2].Short != "1 not clean" {
		t.Fatalf("expected 1 not clean outcome, got %+v", alerts[2])
	}

	// Clean strict views yield zero dashboard alerts.
	clean := NewAgentView("S3", "clean")
	clean.Status.Posture = "strict"
	if got := CollectDashboardSafetyAlerts([]*AgentView{clean}); len(got) != 0 {
		t.Fatalf("clean dashboard returned alerts: %+v", got)
	}
}

func TestCleanStrictSessionUsesZeroExtraRows(t *testing.T) {
	// Clean strict AgentView at 4 rows above footer with approval card gets all 4 rows for the card.
	a, _ := newTestApp()
	v := a.Current()
	v.Status.Posture = "strict"
	raiseApprovalCold(a, true)

	_ = renderFullFrame(a, 80, 5)
	card := v.Approval()
	if card == nil || card.cardRect.Y != 0 || card.cardRect.H != 4 {
		t.Fatalf("clean strict 4-row pane should give all 4 rows to approval card, got rect=%+v", card.cardRect)
	}

	// Clean strict Dashboard preserves row 0 at Y=2 (1-row header + 1-row top pad).
	a2, _ := newTestApp()
	a2.Current().Status.Posture = "strict"
	a2.mode = ModeDashboard
	_ = renderFullFrame(a2, 80, 20)
	row0, ok := a2.dashboard.view.RowRect(0)
	if !ok || row0.Y != 2 {
		t.Fatalf("clean strict dashboard row 0 rect = (%+v, %v), want Y=2", row0, ok)
	}
}
