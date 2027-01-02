package tui

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// SafetyAlertKind classifies a safety or run-state alert rendered in the
// dedicated safety alert rail.
type SafetyAlertKind int

const (
	// SafetyAlertError reports an active session or composer error (v.err).
	SafetyAlertError SafetyAlertKind = iota
	// SafetyAlertDaemonApprovals reports daemon-parked approvals awaiting a human.
	SafetyAlertDaemonApprovals
	// SafetyAlertScheduledApproval reports a scheduled session waiting on approval.
	SafetyAlertScheduledApproval
	// SafetyAlertDaemonDown reports active schedules with no running daemon.
	SafetyAlertDaemonDown
	// SafetyAlertUnrunChecks reports safety checks that could not run.
	SafetyAlertUnrunChecks
	// SafetyAlertNotClean reports checks that ran and produced non-clean outcomes.
	SafetyAlertNotClean
	// SafetyAlertNonStrict reports a relaxed posture, weakened flags, or overrides.
	SafetyAlertNonStrict
)

// SafetyAlert is one priority-ordered safety signal collected for the rail.
// Lower Priority values represent higher urgency and appear first on narrow rows.
type SafetyAlert struct {
	Kind     SafetyAlertKind
	Priority int
	Severity StatusKind
	Full     string
	Short    string
}

// isCriticalDaemonAlert reports whether st carries a daemon or scheduled
// safety alert that must stay visible on narrow status bars and footers.
func isCriticalDaemonAlert(st Status) bool {
	return st.DaemonParkedApprovals > 0 || st.ScheduledState == "approval_waiting" || st.DaemonDown
}

// CollectSafetyAlerts aggregates active safety signals for a single session in
// deterministic priority order. It returns nil when the session is strict,
// clean, error-free, and has no active daemon alerts.
func CollectSafetyAlerts(st Status, sessionErr string) []SafetyAlert {
	var alerts []SafetyAlert

	if msg := oneLineAlert(sessionErr); msg != "" {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertError,
			Priority: 0,
			Severity: StatusBlock,
			Full:     "error: " + msg,
			Short:    "err: " + msg,
		})
	}
	if st.DaemonParkedApprovals > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertDaemonApprovals,
			Priority: 1,
			Severity: StatusWarn,
			Full:     fmt.Sprintf("daemon: %d approval", st.DaemonParkedApprovals),
			Short:    fmt.Sprintf("daemon: %d appr", st.DaemonParkedApprovals),
		})
	}
	if st.ScheduledState == "approval_waiting" {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertScheduledApproval,
			Priority: 2,
			Severity: StatusWarn,
			Full:     "sched: approval waiting",
			Short:    "sched: approval",
		})
	}
	if st.DaemonDown {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertDaemonDown,
			Priority: 3,
			Severity: StatusWarn,
			Full:     "sched: daemon off",
			Short:    "daemon off",
		})
	}

	unrun, outcomes := ui.SplitDegraded(beyondPostureDegraded(st.Posture, st.Degraded))
	if n := len(unrun); n > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertUnrunChecks,
			Priority: 4,
			Severity: StatusDegraded,
			Full:     pluralCount(n, "check") + " unrun",
			Short:    itoa(n) + " unrun",
		})
	}
	if n := len(outcomes); n > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertNotClean,
			Priority: 5,
			Severity: StatusDegraded,
			Full:     pluralCount(n, "check") + " not clean",
			Short:    itoa(n) + " not clean",
		})
	}

	if full, short, ok := nonStrictPostureAlert(st); ok {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertNonStrict,
			Priority: 6,
			Severity: StatusWarn,
			Full:     full,
			Short:    short,
		})
	}

	return alerts
}

// CollectDashboardSafetyAlerts aggregates active safety signals across all
// dashboard sessions into a single priority-ordered summary. It returns nil
// when no session has an active safety alert.
func CollectDashboardSafetyAlerts(views []*AgentView) []SafetyAlert {
	var (
		errCount           int
		firstErr           string
		maxDaemonParked    int
		schedApprovalCount int
		daemonDown         bool
		totalUnrun         int
		totalOutcomes      int
		nonStrictCount     int
		singleNonStrict    string
	)

	for _, v := range views {
		if v == nil {
			continue
		}
		if msg := oneLineAlert(v.Error()); msg != "" {
			errCount++
			if firstErr == "" {
				firstErr = msg
			}
		}
		if v.Status.DaemonParkedApprovals > maxDaemonParked {
			maxDaemonParked = v.Status.DaemonParkedApprovals
		}
		if v.Status.ScheduledState == "approval_waiting" {
			schedApprovalCount++
		}
		if v.Status.DaemonDown {
			daemonDown = true
		}
		unrun, outcomes := ui.SplitDegraded(beyondPostureDegraded(v.Status.Posture, v.Status.Degraded))
		totalUnrun += len(unrun)
		totalOutcomes += len(outcomes)
		if _, short, ok := nonStrictPostureAlert(v.Status); ok {
			nonStrictCount++
			if singleNonStrict == "" {
				singleNonStrict = short
			}
		}
	}

	var alerts []SafetyAlert
	if errCount == 1 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertError,
			Priority: 0,
			Severity: StatusBlock,
			Full:     "error: " + firstErr,
			Short:    "err: " + firstErr,
		})
	} else if errCount > 1 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertError,
			Priority: 0,
			Severity: StatusBlock,
			Full:     pluralCount(errCount, "session error"),
			Short:    itoa(errCount) + " err",
		})
	}
	if maxDaemonParked > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertDaemonApprovals,
			Priority: 1,
			Severity: StatusWarn,
			Full:     fmt.Sprintf("daemon: %d approval", maxDaemonParked),
			Short:    fmt.Sprintf("daemon: %d appr", maxDaemonParked),
		})
	}
	if schedApprovalCount > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertScheduledApproval,
			Priority: 2,
			Severity: StatusWarn,
			Full:     fmt.Sprintf("sched: %d approval", schedApprovalCount),
			Short:    fmt.Sprintf("sched:%d appr", schedApprovalCount),
		})
	}
	if daemonDown {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertDaemonDown,
			Priority: 3,
			Severity: StatusWarn,
			Full:     "sched: daemon off",
			Short:    "daemon off",
		})
	}
	if totalUnrun > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertUnrunChecks,
			Priority: 4,
			Severity: StatusDegraded,
			Full:     itoa(totalUnrun) + " unrun",
			Short:    itoa(totalUnrun) + " unrun",
		})
	}
	if totalOutcomes > 0 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertNotClean,
			Priority: 5,
			Severity: StatusDegraded,
			Full:     itoa(totalOutcomes) + " not clean",
			Short:    itoa(totalOutcomes) + " not clean",
		})
	}
	if nonStrictCount == 1 && singleNonStrict != "" {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertNonStrict,
			Priority: 6,
			Severity: StatusWarn,
			Full:     singleNonStrict,
			Short:    singleNonStrict,
		})
	} else if nonStrictCount > 1 {
		alerts = append(alerts, SafetyAlert{
			Kind:     SafetyAlertNonStrict,
			Priority: 6,
			Severity: StatusWarn,
			Full:     itoa(nonStrictCount) + " non-strict",
			Short:    itoa(nonStrictCount) + " non-strict",
		})
	}

	return alerts
}

// DrawSafetyAlertRail paints the pinned one-row safety alert rail for a session.
// It renders nothing when no safety alert is active. When only non-strict run
// reasons are active (no session error or daemon alerts), it delegates to
// DrawStrictBanner to preserve existing strict-banner wording.
func DrawSafetyAlertRail(b *render.Buffer, r render.Rect, th Theme, st Status, sessionErr string) {
	if r.Empty() {
		return
	}
	alerts := CollectSafetyAlerts(st, sessionErr)
	if len(alerts) == 0 {
		return
	}
	if oneLineAlert(sessionErr) == "" && !isCriticalDaemonAlert(st) {
		DrawStrictBanner(b, r, th, st)
		return
	}
	drawAlertRail(b, r, th, alerts)
}

// DrawDashboardSafetyRail paints the pinned one-row safety summary rail for the
// dashboard, or nothing when no session has an active safety alert.
func DrawDashboardSafetyRail(b *render.Buffer, r render.Rect, th Theme, views []*AgentView) {
	if r.Empty() {
		return
	}
	alerts := CollectDashboardSafetyAlerts(views)
	if len(alerts) == 0 {
		return
	}
	drawAlertRail(b, r, th, alerts)
}

func drawAlertRail(b *render.Buffer, r render.Rect, th Theme, alerts []SafetyAlert) {
	if r.Empty() || len(alerts) == 0 {
		return
	}
	g := th.Glyphs()
	b.Fill(r, ' ', th.Base())

	mark := " " + g.Warn + " "
	sepText := " " + g.Dot + " "
	sepW := render.StringWidth(sepText)
	avail := r.W - render.StringWidth(mark)
	if avail <= 0 {
		render.Styled(mark, th.Status(alerts[0].Severity).With(render.Bold)).
			Truncate(r.W).Draw(b, r.X, r.Y)
		return
	}

	texts := fitAlertTexts(alerts, avail, sepW, g.Ellipsis)

	line := render.Styled(mark, th.Status(alerts[0].Severity).With(render.Bold))
	usedW := 0
	drawn := 0
	for i, text := range texts {
		segW := render.StringWidth(text)
		need := segW
		if drawn > 0 {
			need += sepW
		}
		if drawn > 0 && usedW+need > avail {
			remaining := len(texts) - i
			more := "+" + itoa(remaining)
			if usedW+sepW+render.StringWidth(more) <= avail {
				line = line.Append(sepText, th.Subtle()).Append(more, th.Subtle())
			}
			break
		}
		if drawn > 0 {
			line = line.Append(sepText, th.Subtle())
			usedW += sepW
		}
		st := th.Status(alerts[i].Severity)
		if i == 0 {
			st = st.With(render.Bold)
		}
		line = line.Append(text, st)
		usedW += segW
		drawn++
	}

	line.Truncate(r.W).Draw(b, r.X, r.Y)
}

// fitAlertTexts chooses Full vs Short text for alerts so that narrow 60-column
// rails retain co-occurring safety alerts instead of letting a single long
// error message crowd out non-strict or daemon alerts.
func fitAlertTexts(alerts []SafetyAlert, avail, sepW int, ellipsis string) []string {
	totalW := func(xs []string) int {
		sum := 0
		for i, s := range xs {
			if i > 0 {
				sum += sepW
			}
			sum += render.StringWidth(s)
		}
		return sum
	}

	full := make([]string, len(alerts))
	for i, a := range alerts {
		full[i] = a.Full
	}
	if totalW(full) <= avail {
		return full
	}

	short := make([]string, len(alerts))
	for i, a := range alerts {
		short[i] = a.Short
	}
	if totalW(short) <= avail {
		return short
	}

	// If a long session error is pushing subsequent alerts off a narrow row,
	// cap the error text to leave room for the remaining concise alerts while
	// preserving at least 14 columns for the error itself.
	if len(alerts) > 1 && alerts[0].Kind == SafetyAlertError {
		othersW := totalW(short[1:]) + sepW
		maxErrW := avail - othersW
		if maxErrW < 14 {
			maxErrW = min(14, avail)
		}
		if render.StringWidth(short[0]) > maxErrW {
			short[0] = render.TruncateWidth(short[0], maxErrW, ellipsis)
		}
	}
	return short
}

func nonStrictPostureAlert(st Status) (full, short string, ok bool) {
	var fullParts, shortParts []string
	if effect := flags.DescribePosture(st.Posture); effect.Relaxed {
		if st.Posture == flags.PostureYolo {
			fullParts = append(fullParts, "all gates off")
			shortParts = append(shortParts, "all gates off")
		} else {
			fullParts = append(fullParts, st.Posture+" posture")
			shortParts = append(shortParts, st.Posture+" posture")
		}
	}
	if weak := beyondPosture(st.Posture, st.Weakened); len(weak) > 0 {
		fullParts = append(fullParts, pluralCount(len(weak), "flag")+" off")
		shortParts = append(shortParts, itoa(len(weak))+" flag off")
	}
	if st.Grants > 0 {
		fullParts = append(fullParts, pluralCount(st.Grants, "override"))
		shortParts = append(shortParts, itoa(st.Grants)+" ovr")
	}
	if len(fullParts) == 0 {
		return "", "", false
	}
	return "not a strict run: " + strings.Join(fullParts, "; "),
		"not strict: " + strings.Join(shortParts, "; "),
		true
}

func oneLineAlert(s string) string {
	clean := ui.Sanitize(s)
	parts := strings.FieldsFunc(clean, func(r rune) bool { return r == '\n' || r == '\r' })
	trimmed := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			trimmed = append(trimmed, t)
		}
	}
	return strings.Join(trimmed, "; ")
}

func pluralCount(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return itoa(n) + " " + noun
}
