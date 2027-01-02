package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"slices"
	"strconv"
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
	s, err := newSessionStateWithLog(ctx, h.reg, id, resolvedID, loaded, approver)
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

	h.announceSession(s, sink, loaded) //nolint:contextcheck // describeModel is config-only and takes no context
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

// approvalCard is one parked daemon approval this terminal raised a card for.
type approvalCard struct {
	// done withdraws the card. Closed only by the poll that removes the entry
	// from approvalCards, under syncMu.
	done chan struct{}
}

func (h *harnessHost) syncDaemonOnce(ctx context.Context) {
	post := h.daemonPost
	if post == nil {
		if h.runner == nil {
			return
		}
		post = h.runner.Send
	}
	if ctx.Err() != nil {
		return
	}
	h.syncMu.Lock()
	defer h.syncMu.Unlock()
	dc := h.daemonClient()
	var (
		wireScheds []serve.SessionSchedule
		approvals  []serve.SessionApproval
		daemonDown bool
	)
	refused := false
	st, statusErr := dc.Status(ctx)
	if statusErr == nil {
		wireScheds = st.ScheduledSessions
		approvals = st.PendingApprovals
		all, listErr := dc.ListSchedules(ctx, serve.SessionScheduleListParams{})
		if listErr == nil && len(all) > 0 {
			wireScheds = all
		}
		_, refused = schedulesRefused(listErr)
		daemonDown = refused // it runs, but fires nothing
		h.withdrawSettledCards(approvals)
	} else {
		daemonDown = daemonNotRunning(statusErr)
	}
	if statusErr != nil || refused {
		// No daemon, or one that runs no schedules; still surface persisted ones from sessions.sqlite.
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
		// The oldest tab, not whichever the map yields: S2 before S10.
		if firstView == "" || len(vid) < len(firstView) || (len(vid) == len(firstView) && vid < firstView) {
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
	post(tui.ActionDaemonSync{
		Sessions:        summaries,
		ParkedApprovals: len(approvals),
		DaemonDown:      daemonDown,
	})

	// Surface any newly parked daemon approvals as modal ApprovalCards in the TUI.
	for _, appr := range approvals {
		if h.approvalCards[appr.ApprovalID] != nil {
			continue
		}
		targetView := viewByStore[appr.SessionID]
		if targetView == "" {
			targetView = firstView
		}
		if targetView == "" {
			continue
		}
		if h.approvalCards == nil {
			h.approvalCards = map[string]*approvalCard{}
		}
		card := &approvalCard{done: make(chan struct{})}
		h.approvalCards[appr.ApprovalID] = card
		reply := make(chan ui.Decision, 1)
		unanswered := make(chan struct{}, 1)
		post(tui.ActionApprovalRequest{
			SessionID: targetView,
			Request: ui.Request{
				ID:          appr.ApprovalID,
				Rule:        appr.Rule,
				Severity:    appr.Severity,
				Reason:      "scheduled session " + shortStoreID(appr.SessionID) + ": " + appr.Reason,
				Path:        appr.Path,
				Subject:     appr.Subject,
				TaskID:      appr.TaskID,
				Grantable:   appr.Grantable,
				Diff:        appr.Diff,
				Choices:     slices.Clone(appr.Choices),
				MultiSelect: appr.MultiSelect,
			},
			Reply:      reply,
			Done:       card.done,
			Unanswered: unanswered,
		})
		// The card outlives the poll that raised it, which may be a command's.
		go h.awaitApproval(context.WithoutCancel(ctx), card, targetView, appr, reply, unanswered)
	}
}

// withdrawSettledCards retires the cards of approvals the daemon no longer
// holds: cancelled, or answered from another terminal. Called only with what a
// daemon answered, never when it could not be asked. The caller holds syncMu.
func (h *harnessHost) withdrawSettledCards(parked []serve.SessionApproval) {
	held := make(map[string]bool, len(parked))
	for _, a := range parked {
		held[a.ApprovalID] = true
	}
	for id, card := range h.approvalCards {
		if !held[id] {
			delete(h.approvalCards, id)
			close(card.done)
		}
	}
}

// awaitApproval carries the operator's answer to one card to the daemon. Only an
// answer is sent: a card that no tab could show, that was closed with its tab, or
// that was withdrawn decides nothing, and the approval stays parked.
func (h *harnessHost) awaitApproval(ctx context.Context, card *approvalCard, viewID string,
	appr serve.SessionApproval, reply <-chan ui.Decision, unanswered <-chan struct{}) {
	// Under syncMu, so a poll already running cannot raise the card again from
	// what it read before the answer.
	forget := func() {
		h.syncMu.Lock()
		defer h.syncMu.Unlock()
		if h.approvalCards[appr.ApprovalID] == card {
			delete(h.approvalCards, appr.ApprovalID)
		}
	}

	var stopped <-chan struct{}
	if h.runner != nil {
		stopped = h.runner.Stopped()
	}

	var dec ui.Decision
	select {
	case dec = <-reply:
	case <-unanswered:
		// The next poll raises it again, in a tab that can show it.
		forget()
		return
	case <-card.done:
		// An answer given just before the withdrawal is still sent, so the
		// operator hears that it was not taken.
		select {
		case dec = <-reply:
		default:
			return
		}
	case <-stopped:
		// TUI exited without deciding: leave parked fail-closed in the daemon.
		return
	}

	decCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := h.daemonClient().DecideApproval(decCtx, serve.SessionApprovalsDecideParams{
		ApprovalID: appr.ApprovalID,
		Allow:      dec.Allow,
		Reason:     dec.Reason,
		By:         dec.By,
		Chosen:     dec.Chosen,
		WriteIn:    dec.WriteIn,
	})
	if err != nil {
		post := h.daemonPost
		if post == nil && h.runner != nil {
			post = h.runner.Send
		}
		if post != nil {
			post(tui.ActionNotice{
				SessionID: viewID,
				Text: fmt.Sprintf("the daemon did not take your answer to %s: %v. If it is still waiting, you will be asked again.",
					appr.Rule, err),
				Status: tui.StatusWarn,
			})
		}
	}
	forget()
	h.syncDaemonOnce(ctx)
}

// daemonNotRunning reports whether err means that nothing listens on the
// daemon's socket, as opposed to a daemon that is busy or answered badly.
func daemonNotRunning(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && !op.Timeout() &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, fs.ErrPermission)
}

func shortStoreID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

const scheduleHelp = `usage: /schedule <delay|at> [prompt] | list | cancel [id]
  delay  30m, 1h30m or 2d (a leading "in" is allowed)
  at     14:30 or 5pm (the next one), 2026-12-26 09:00, or RFC3339
`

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
	if strings.EqualFold(args[0], "help") {
		_, err := fmt.Fprint(env.out, scheduleHelp)
		return "", err
	}
	if strings.EqualFold(args[0], "in") || strings.EqualFold(args[0], "at") {
		args = args[1:]
	}
	if len(args) == 0 {
		return "", errScheduleUsage
	}
	whenRaw, rest := args[0], args[1:]
	// A date and its time arrive as two words.
	if _, err := time.Parse(time.DateOnly, whenRaw); err == nil && len(rest) > 0 {
		if _, err := time.Parse("15:04", rest[0]); err == nil {
			whenRaw, rest = whenRaw+" "+rest[0], rest[1:]
		}
	}
	prompt := strings.TrimSpace(strings.Join(rest, " "))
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
	if err := h.saveForSchedule(ctx, s); err != nil {
		return err
	}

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

	warnings := h.unattendedWarnings(ctx, s)
	if w, ok := out.(interface{ Write([]byte) (int, error) }); ok {
		mode := "persisted to sessions.sqlite"
		if daemonRegistered {
			mode = "registered with manvi serve daemon"
		} else if why, refused := schedulesRefused(daemonErr); refused {
			mode = "saved to sessions.sqlite, do not schedule it again; " + why
		} else if daemonErr != nil {
			mode = fmt.Sprintf("persisted to sessions.sqlite; daemon unavailable: %v", daemonErr)
		}
		_, _ = fmt.Fprintf(w, "scheduled %s for %s (%s)\n  session: %s\n  prompt:  %s\n",
			created.ID, runAt.Local().Format("2006-01-02 15:04:05 MST"), mode, s.storeID, prompt)
		// A refusing daemon is running, and the refusal above says what to do.
		if _, refused := schedulesRefused(daemonErr); !daemonRegistered && !refused {
			_, _ = fmt.Fprintln(w, "  it will not fire until the manvi serve daemon runs")
		}
		for _, warning := range warnings {
			_, _ = fmt.Fprintf(w, "  %s\n", warning)
		}
	}
	h.syncDaemonOnce(ctx)
	return nil
}

// saveForSchedule writes the session to the store now, because the wake-up loads
// it from there: a session that is not saved is a wake-up that can only fail.
func (h *harnessHost) saveForSchedule(ctx context.Context, s *tuiSession) error {
	if s.storeID == "" {
		return errors.New("this session has no durable identifier, so a wake-up could not load it")
	}
	if s.log == nil || s.log.Len() == 0 {
		return errors.New("there is nothing to resume yet: send a first prompt, then schedule")
	}
	sink := h.sinkFor(s.id)
	unlock, err := h.lockSessionTurn(ctx, s, sink)
	if err != nil {
		return fmt.Errorf("not scheduled: %w", err)
	}
	defer unlock()
	// An earlier wake-up may have advanced the stored session, and a save over
	// that is refused.
	if err := h.reloadIfAdvanced(ctx, s, sink); err != nil {
		return fmt.Errorf("not scheduled: %w", err)
	}
	if err := h.execSave(saveRequest{ //nolint:contextcheck // Store.Save takes no context
		sessionID: s.id,
		storeID:   s.storeID,
		log:       s.log,
		store:     h.sessionStore(),
	}); err != nil {
		return fmt.Errorf("not scheduled, because this session could not be saved: %w", err)
	}
	return nil
}

func (h *harnessHost) scheduleListCommand(ctx context.Context, out interface{ Write([]byte) (int, error) }) error {
	dc := h.daemonClient()
	scheds, err := dc.ListSchedules(ctx, serve.SessionScheduleListParams{})
	down := daemonNotRunning(err)
	if err != nil {
		if why, ok := schedulesRefused(err); ok {
			_, _ = fmt.Fprintf(out, "note: %s\n", why)
		}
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
	if down && slices.ContainsFunc(scheds, func(sc serve.SessionSchedule) bool { return sc.Status == "pending" }) {
		_, _ = fmt.Fprintln(out, "daemon not running: pending wake-ups will not fire until it starts")
	}
	now := time.Now()
	for _, sc := range scheds {
		when := sc.RunAt
		if t, parseErr := time.Parse(time.RFC3339Nano, sc.RunAt); parseErr == nil {
			switch {
			case sc.Status == "pending" && t.After(now):
				when = fmt.Sprintf("in %s (%s)", t.Sub(now).Round(time.Second), t.Local().Format("15:04:05"))
			case sc.Status == "pending":
				when = fmt.Sprintf("overdue %s (%s)", now.Sub(t).Round(time.Second), t.Local().Format("2006-01-02 15:04:05"))
			default:
				when = t.Local().Format("2006-01-02 15:04:05")
			}
		}
		_, _ = fmt.Fprintf(out, "%s  %-16s  %-12s  %-26s  %s\n", sc.ID, sc.Status, shortStoreID(sc.SessionID), when, sc.Prompt)
		if why := strings.Join(strings.Fields(sc.LastError), " "); why != "" {
			_, _ = fmt.Fprintf(out, "    %s\n", why)
		}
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

var errScheduleUsage = errors.New("usage: /schedule <delay|at> [prompt] (e.g. /schedule 30m continue)")

// maxScheduleDays bounds a delay given in days, so it stays a date that every
// format on the way to the daemon can carry.
const maxScheduleDays = 3650

// parseScheduleWhen parses a relative duration (e.g. "30m", "1h30m", "2d") or an
// absolute timestamp (RFC3339, "YYYY-MM-DDTHH:MM", "YYYY-MM-DD HH:MM", or "HH:MM"
// or "5pm" local time).
func parseScheduleWhen(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errScheduleUsage
	}
	if raw, ok := strings.CutSuffix(s, "d"); ok {
		if days, err := strconv.Atoi(raw); err == nil {
			if days <= 0 || days > maxScheduleDays {
				return time.Time{}, fmt.Errorf("schedule delay must be from 1d to %dd, got %q", maxScheduleDays, s)
			}
			return now.AddDate(0, 0, days), nil
		}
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
		if d, err := time.Parse(layout, s); err == nil {
			t := wallTime(d.Year(), d.Month(), d.Day(), d.Hour(), d.Minute(), now.Location())
			if !t.After(now) {
				return time.Time{}, fmt.Errorf("scheduled time %s is in the past", s)
			}
			return t, nil
		}
	}
	for _, layout := range []string{"15:04", "3pm", "3:04pm"} {
		hm, err := time.Parse(layout, strings.ToLower(s))
		if err != nil {
			continue
		}
		candidate := wallTime(now.Year(), now.Month(), now.Day(), hm.Hour(), hm.Minute(), now.Location())
		if !candidate.After(now) {
			candidate = wallTime(now.Year(), now.Month(), now.Day()+1, hm.Hour(), hm.Minute(), now.Location())
		}
		return candidate, nil
	}
	return time.Time{}, fmt.Errorf("invalid schedule time %q: use a delay like 30m, 2h or 1d, a time like 14:30 or 5pm, or a date and time like 2026-12-26 09:00 (or RFC3339)", s)
}

// wallTime is the moment a clock in loc reads the given time on the given day.
// A reading the clocks skip when they go forward is as far past the jump as it
// was meant to be past the hour that is missing: time.Date may answer with one
// before the jump, which is earlier than what was asked for.
func wallTime(year int, month time.Month, day, hour, minute int, loc *time.Location) time.Time {
	t := time.Date(year, month, day, hour, minute, 0, 0, loc)
	reads := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	if short := time.Date(year, month, day, hour, minute, 0, 0, time.UTC).Sub(reads); short > 0 {
		return t.Add(short)
	}
	return t
}
