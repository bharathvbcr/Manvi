package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

func (h *harnessHost) daemonClient() *daemonClient {
	h.daemonMu.Lock()
	defer h.daemonMu.Unlock()
	if h.daemon == nil {
		h.daemon = newDaemonClient("")
	}
	return h.daemon
}

// ResumeSession implements tui.SessionResumer so selecting a daemon-tracked or
// saved session in SessionsOverlay opens it in a new TUI tab with replayed
// transcript and cleared stale process leases.
func (h *harnessHost) ResumeSession(ctx context.Context, storeID string) (string, string, error) {
	ref := strings.TrimSpace(storeID)
	if ref == "" {
		return "", "", errors.New("session id is empty")
	}
	// If already open in a tab, return its existing view ID.
	h.mu.Lock()
	for _, existing := range h.sessions {
		if existing.storeID == ref {
			h.mu.Unlock()
			return existing.id, existing.title, nil
		}
	}
	h.seq++
	id := fmt.Sprintf("S%d", h.seq)
	h.mu.Unlock()

	st := h.sessionStore()
	resolvedID, err := st.Resolve(ref)
	if err != nil {
		return "", "", fmt.Errorf("resume %q: %w", ref, err)
	}
	loaded, _, err := st.Load(resolvedID)
	if err != nil {
		return "", "", fmt.Errorf("resume %q: %w", ref, err)
	}
	var approver ui.Approver
	if h.runner != nil {
		approver = h.runner.Approver(id)
	}
	restoreStderr := suppressMCPRefusalsOnStderr()
	s, err := newSessionStateWithLog(h.reg, id, resolvedID, loaded, approver) //nolint:contextcheck // matches NewSession
	restoreStderr()
	if err != nil {
		return "", "", err
	}
	sink := h.sinkFor(id)
	s.log.Observe(ui.ProjectSink(sink))
	attachLiveUsageObserver(s, func(a tui.Action) {
		if h.runner != nil {
			h.runner.Send(a)
		}
	})
	h.mu.Lock()
	h.sessions[id] = s
	h.mu.Unlock()

	replayResumedLeases(sink, loaded.Events(), "")
	h.syncDaemonOnce(ctx)
	return s.id, s.title, nil
}

// startDaemonPoller periodically polls the local manvi serve --listen daemon
// (when running) for live schedule countdowns and parked approvals.
func (h *harnessHost) startDaemonPoller(ctx context.Context) {
	go func() {
		h.syncDaemonOnce(ctx)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.syncDaemonOnce(ctx)
			}
		}
	}()
}

func (h *harnessHost) syncDaemonOnce(ctx context.Context) {
	if h.runner == nil {
		return
	}
	dc := h.daemonClient()
	var (
		wireScheds []serve.SessionSchedule
		approvals  []serve.SessionApproval
	)
	if st, err := dc.Status(ctx); err == nil {
		wireScheds = st.ScheduledSessions
		approvals = st.PendingApprovals
		if all, listErr := dc.ListSchedules(ctx, serve.SessionScheduleListParams{}); listErr == nil && len(all) > 0 {
			wireScheds = all
		}
	} else {
		// Daemon not currently running; still surface persisted schedules from sessions.sqlite.
		stored, listErr := h.sessionStore().ListSchedules(ctx, session.ScheduleFilter{})
		if listErr != nil || len(stored) == 0 {
			return
		}
		wireScheds = make([]serve.SessionSchedule, len(stored))
		for i, it := range stored {
			wireScheds[i] = serve.SessionSchedule{
				ID:         it.ID,
				SessionID:  it.SessionID,
				Prompt:     it.Prompt,
				RunAt:      it.RunAt.UTC().Format(time.RFC3339Nano),
				Status:     string(it.Status),
				ApprovalID: it.ApprovalID,
				LastError:  it.LastError,
			}
		}
	}

	viewByStore := map[string]string{}
	firstView := ""
	h.mu.Lock()
	for vid, s := range h.sessions {
		if firstView == "" {
			firstView = vid
		}
		if s.storeID != "" {
			viewByStore[s.storeID] = vid
		}
	}
	h.mu.Unlock()

	summaries := make([]tui.DaemonSessionSummary, 0, len(wireScheds))
	for _, ws := range wireScheds {
		runAt, _ := time.Parse(time.RFC3339Nano, ws.RunAt)
		summaries = append(summaries, tui.DaemonSessionSummary{
			ScheduleID: ws.ID,
			SessionID:  ws.SessionID,
			ViewID:     viewByStore[ws.SessionID],
			Prompt:     ws.Prompt,
			Status:     ws.Status,
			RunAt:      runAt,
			ApprovalID: ws.ApprovalID,
			LastError:  ws.LastError,
		})
	}
	h.runner.Send(tui.ActionDaemonSync{
		Sessions:        summaries,
		ParkedApprovals: len(approvals),
	})

	// Surface any newly parked daemon approvals as modal ApprovalCards in the TUI.
	for _, appr := range approvals {
		h.daemonMu.Lock()
		if h.seenApprovals == nil {
			h.seenApprovals = map[string]bool{}
		}
		if h.seenApprovals[appr.ApprovalID] {
			h.daemonMu.Unlock()
			continue
		}
		h.seenApprovals[appr.ApprovalID] = true
		h.daemonMu.Unlock()

		targetView := viewByStore[appr.SessionID]
		if targetView == "" {
			targetView = firstView
		}
		if targetView == "" {
			continue
		}
		reply := make(chan ui.Decision, 1)
		done := make(chan struct{})
		req := ui.Request{
			ID:        appr.ApprovalID,
			Rule:      appr.Rule,
			Severity:  appr.Severity,
			Reason:    appr.Reason,
			Path:      appr.Path,
			Subject:   appr.Subject,
			TaskID:    appr.TaskID,
			Grantable: appr.Grantable,
			Diff:      appr.Diff,
		}
		h.runner.Send(tui.ActionApprovalRequest{
			SessionID: targetView,
			Request:   req,
			Reply:     reply,
			Done:      done,
		})
		go func(approvalID string) {
			defer close(done)
			select {
			case dec := <-reply:
				decCtx, decCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer decCancel()
				_, _ = dc.DecideApproval(decCtx, serve.SessionApprovalsDecideParams{
					ApprovalID: approvalID,
					Allow:      dec.Allow,
					Reason:     dec.Reason,
					By:         dec.By,
					Chosen:     dec.Chosen,
					WriteIn:    dec.WriteIn,
				})
				h.daemonMu.Lock()
				delete(h.seenApprovals, approvalID)
				h.daemonMu.Unlock()
				h.syncDaemonOnce(decCtx)
			case <-ctx.Done():
				// TUI exited without deciding: leave parked fail-closed in the daemon.
			}
		}(appr.ApprovalID)
	}
}

func handleScheduleSlashCommand(ctx context.Context, env commandEnv, args []string) (string, error) {
	if len(args) == 0 || strings.EqualFold(args[0], "list") {
		return "", env.host.scheduleListCommand(ctx, env.out)
	}
	if strings.EqualFold(args[0], "cancel") {
		id := ""
		if len(args) > 1 {
			id = strings.TrimSpace(args[1])
		}
		return "", env.host.scheduleCancelCommand(ctx, env.sessionID, env.out, id)
	}
	whenRaw := args[0]
	prompt := strings.TrimSpace(strings.Join(args[1:], " "))
	if prompt == "" {
		prompt = "continue"
	}
	return "", env.host.scheduleCreateCommand(ctx, env.sessionID, env.out, whenRaw, prompt)
}

func (h *harnessHost) scheduleCreateCommand(ctx context.Context, sessionID string, out fmt.Stringer, whenRaw, prompt string) error {
	runAt, err := parseScheduleWhen(whenRaw, time.Now())
	if err != nil {
		return err
	}
	s, err := h.session(sessionID)
	if err != nil {
		return err
	}
	// Persist & flush current session log so sessions.sqlite has the latest state
	// before the detached daemon resumes it.
	if err := h.persist(s); err != nil { //nolint:contextcheck // the queued save outlives this command and must not be canceled with it
		return fmt.Errorf("persist session before scheduling: %w", err)
	}
	h.flushSession(s)

	dc := h.daemonClient()
	var created serve.SessionSchedule
	daemonRegistered := false
	var daemonErr error
	if !h.noDaemonSpawn {
		if ensureErr := dc.EnsureDaemon(ctx); ensureErr == nil {
			if res, createErr := dc.CreateSchedule(ctx, serve.SessionScheduleCreateParams{
				SessionID: s.storeID,
				Prompt:    prompt,
				RunAt:     runAt.UTC().Format(time.RFC3339),
				WorkDir:   projectRoot(),

				PermissionMode:   h.scheduledMode(),
				WeakenedSettings: weakenedSettings(h.reg),
			}); createErr == nil {
				created = res
				daemonRegistered = true
			} else {
				daemonErr = createErr
			}
		} else {
			daemonErr = ensureErr
		}
	} else if res, createErr := dc.CreateSchedule(ctx, serve.SessionScheduleCreateParams{
		SessionID: s.storeID,
		Prompt:    prompt,
		RunAt:     runAt.UTC().Format(time.RFC3339),
		WorkDir:   projectRoot(),

		PermissionMode:   h.scheduledMode(),
		WeakenedSettings: weakenedSettings(h.reg),
	}); createErr == nil {
		created = res
		daemonRegistered = true
	} else {
		daemonErr = createErr
	}

	if !daemonRegistered {
		stored, storeErr := h.sessionStore().CreateSchedule(ctx, session.Schedule{
			SessionID: s.storeID,
			Prompt:    prompt,
			RunAt:     runAt.UTC(),
			Status:    session.SchedulePending,
			WorkDir:   projectRoot(),

			PermissionMode:   h.scheduledMode(),
			WeakenedSettings: weakenedSettings(h.reg),
		})
		if storeErr != nil {
			return storeErr
		}
		created = serve.SessionSchedule{
			ID:        stored.ID,
			SessionID: stored.SessionID,
			Prompt:    stored.Prompt,
			RunAt:     stored.RunAt.UTC().Format(time.RFC3339),
			Status:    string(stored.Status),
		}
	}

	warning := h.unattendedCapWarning(ctx, s)
	if w, ok := out.(interface{ Write([]byte) (int, error) }); ok {
		mode := "persisted to sessions.sqlite"
		if daemonRegistered {
			mode = "registered with manvi serve daemon"
		} else if daemonErr != nil {
			mode = fmt.Sprintf("persisted to sessions.sqlite; daemon unavailable: %v", daemonErr)
		}
		_, _ = fmt.Fprintf(w, "scheduled %s for %s (%s)\n  session: %s\n  prompt:  %s\n",
			created.ID, runAt.Local().Format("2006-01-02 15:04:05 MST"), mode, s.storeID, prompt)
		if warning != "" {
			_, _ = fmt.Fprintf(w, "  %s\n", warning)
		}
	}
	h.syncDaemonOnce(ctx)
	return nil
}

func (h *harnessHost) scheduleListCommand(ctx context.Context, out interface{ Write([]byte) (int, error) }) error {
	dc := h.daemonClient()
	scheds, err := dc.ListSchedules(ctx, serve.SessionScheduleListParams{})
	if err != nil {
		stored, storeErr := h.sessionStore().ListSchedules(ctx, session.ScheduleFilter{})
		if storeErr != nil {
			return storeErr
		}
		scheds = make([]serve.SessionSchedule, len(stored))
		for i, it := range stored {
			scheds[i] = serve.SessionSchedule{
				ID:        it.ID,
				SessionID: it.SessionID,
				Prompt:    it.Prompt,
				RunAt:     it.RunAt.UTC().Format(time.RFC3339),
				Status:    string(it.Status),
				LastError: it.LastError,
			}
		}
	}
	if len(scheds) == 0 {
		_, _ = fmt.Fprintln(out, "no scheduled sessions — use /schedule <delay|at> [prompt]")
		return nil
	}
	now := time.Now()
	for _, sc := range scheds {
		when := sc.RunAt
		if t, parseErr := time.Parse(time.RFC3339Nano, sc.RunAt); parseErr == nil {
			if sc.Status == "pending" && t.After(now) {
				when = fmt.Sprintf("in %s (%s)", t.Sub(now).Round(time.Second), t.Local().Format("15:04:05"))
			} else {
				when = t.Local().Format("2006-01-02 15:04:05")
			}
		}
		sid := sc.SessionID
		if len(sid) > 12 {
			sid = sid[:12]
		}
		_, _ = fmt.Fprintf(out, "%s  %-16s  %-12s  %-26s  %s\n", sc.ID, sc.Status, sid, when, sc.Prompt)
	}
	return nil
}

func (h *harnessHost) scheduleCancelCommand(ctx context.Context, sessionID string, out interface{ Write([]byte) (int, error) }, id string) error {
	if id == "" {
		// Default to the current session's pending schedule if unique.
		s, err := h.session(sessionID)
		if err != nil {
			return errors.New("usage: /schedule cancel <id>")
		}
		pending, err := h.sessionStore().ListSchedules(ctx, session.ScheduleFilter{
			SessionID: s.storeID,
			Statuses: []session.ScheduleStatus{
				session.SchedulePending,
				session.ScheduleRunning,
				session.ScheduleApprovalWaiting,
			},
		})
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			return errors.New("no active schedule for this session — specify /schedule cancel <id>")
		}
		if len(pending) > 1 {
			return fmt.Errorf("multiple active schedules for this session; specify /schedule cancel <id>")
		}
		id = pending[0].ID
	}

	dc := h.daemonClient()
	res, err := dc.CancelSchedule(ctx, id)
	if err != nil {
		// Fall back to direct SQLite cancel when daemon is not running.
		updated, cancelled, storeErr := h.sessionStore().CancelSchedule(ctx, id)
		if storeErr != nil {
			return storeErr
		}
		res = serve.SessionScheduleCancelResult{
			Cancelled: cancelled,
			Schedule: serve.SessionSchedule{
				ID:     updated.ID,
				Status: string(updated.Status),
			},
		}
	}
	if res.Cancelled {
		_, _ = fmt.Fprintf(out, "cancelled schedule %s\n", res.Schedule.ID)
	} else {
		_, _ = fmt.Fprintf(out, "schedule %s is already %s\n", res.Schedule.ID, res.Schedule.Status)
	}
	h.syncDaemonOnce(ctx)
	return nil
}

// parseScheduleWhen parses a relative duration (e.g. "30m", "2m", "1h30m") or
// an absolute timestamp (RFC3339, "YYYY-MM-DDTHH:MM", or "HH:MM" local time).
func parseScheduleWhen(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("usage: /schedule <delay|at> [prompt] (e.g. /schedule 30m continue)")
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("schedule delay must be positive, got %q", s)
		}
		return now.Add(d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		if !t.After(now) {
			return time.Time{}, fmt.Errorf("scheduled time %s is in the past", s)
		}
		return t, nil
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			if !t.After(now) {
				return time.Time{}, fmt.Errorf("scheduled time %s is in the past", s)
			}
			return t, nil
		}
	}
	if hm, err := time.ParseInLocation("15:04", s, now.Location()); err == nil {
		candidate := time.Date(now.Year(), now.Month(), now.Day(), hm.Hour(), hm.Minute(), 0, 0, now.Location())
		if !candidate.After(now) {
			candidate = candidate.AddDate(0, 0, 1)
		}
		return candidate, nil
	}
	return time.Time{}, fmt.Errorf("invalid schedule time %q: use a duration like 30m, 2h or a time like 14:30 or RFC3339", s)
}
