package tui

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// SessionLifecycle tracks whether a session is active or draining toward teardown.
type SessionLifecycle int

// Session lifecycle states.
const (
	SessionActive SessionLifecycle = iota
	SessionClosing
)

// AgentView is one session: a transcript, a composer, the approvals waiting on
// an operator, and the status that describes the run.
type AgentView struct {
	ID    string
	Title string

	lifecycle SessionLifecycle

	Scroll    *Scrollback
	Prompt    *Prompt
	Inspector *Inspector
	Status    Status

	// Focus is CtxPrompt, CtxScrollback, or CtxInspector.
	Focus          Context
	suggestedCount int
	modalOpen      bool

	// approval is the card currently blocking, and pending is the queue behind
	// it. Approvals are queued rather than stacked: two cards on screen at once
	// invites answering the wrong one, and each blocked call is waiting on its
	// own reply channel anyway.
	approval *ApprovalCard
	pending  []*ApprovalCard
	// retiredSincePaint is set when a card was retired after the last frame was
	// drawn. A key that arrives then was aimed at the card that went, and is
	// consumed with a notice rather than applied to whatever is now showing.
	retiredSincePaint bool

	// queued holds follow-up prompts typed while a turn was running.
	queued       []string
	queuedImages [][]llm.ImageBlock
	queuePaused  bool

	// phase is what the running turn was last seen doing, and outcome how the
	// last turn ended, until the operator has seen it. Both are for the
	// terminal's tab (termstatus.go), which is read by someone looking
	// elsewhere.
	phase   string
	outcome turnOutcome

	// promptRect is the composer's editable area as last drawn, so a click
	// lands on the caret position the operator aimed at rather than on a
	// recomputed guess at the layout.
	promptRect render.Rect
	// latestPill is the clickable "↓ latest" jump pill shown when scrolled up.
	latestPill render.Rect

	// lastEscape supports the double-Escape binding.
	lastEscape time.Time
	// firstActivity and lastActivity drive the dashboard's timing column.
	firstActivity time.Time
	lastActivity  time.Time
	// busySince is when the running turn started, for the working row's clock.
	busySince time.Time
	// waitPhase, waitUntil, waitAttempt, and waitMaxAttempts track an expected
	// wait (retry backoff or context compaction) so stall warnings stay quiet
	// until the wait window expires.
	waitPhase       string
	waitUntil       time.Time
	waitAttempt     int
	waitMaxAttempts int
	// scheduledState and scheduledUntil track a daemon-scheduled wake-up for
	// this session so the status bar, tab title, and session switcher reflect
	// live countdowns.
	scheduledState string
	scheduledUntil time.Time
	// now supplies the current time, the app's once the view is registered with
	// one; nil is the wall clock.
	now func() time.Time
	// err is the last turn error, shown until the next turn starts.
	err string

	// committedIn/committedOut hold authoritative token totals from completed
	// turns; liveIn/liveOut hold cumulative in-turn totals posted via
	// ActionLiveUsage. Status.InputTokens and Status.OutputTokens are always
	// committed + live so the status bar and sparkline update live mid-turn
	// without double-counting when KindUsage arrives.
	committedIn        int
	committedOut       int
	liveIn             int
	liveOut            int
	turnUsageCommitted bool

	// forceStopped is set once the operator force-stops a turn, until the next
	// one starts: what still arrives from it is not live.
	forceStopped bool

	// held are notices from outside the turn that came while it ran. An entry
	// put in then would end the reply being streamed and start a second one, so
	// they are added when the turn is over.
	held []heldNotice
}

// heldNotice is a notice waiting for the turn to end. own says it is about this
// view's session, and so is of no use to another.
type heldNotice struct {
	event ui.Event
	own   bool
}

// note adds a notice from outside the turn, once no turn is running.
func (v *AgentView) note(ev ui.Event, own bool) {
	if v.Status.Busy {
		v.held = append(v.held, heldNotice{event: ev, own: own})
		return
	}
	v.Apply(ev)
}

// applyHeld adds the notices that waited for the turn to end.
func (v *AgentView) applyHeld() {
	held := v.held
	v.held = nil
	for _, n := range held {
		v.Apply(n.event)
	}
}

// compactionWaitGrace suppresses stall warnings during local KV cache
// re-prefill after context compaction.
const compactionWaitGrace = 120 * time.Second

func (v *AgentView) clock() time.Time {
	if v == nil {
		return clockOr(nil)
	}
	return clockOr(v.now)
}

func (v *AgentView) clearWait() {
	v.waitPhase = ""
	v.waitUntil = time.Time{}
	v.waitAttempt = 0
	v.waitMaxAttempts = 0
}

// SetScheduled updates this view's daemon-scheduled state and target wake time.
func (v *AgentView) SetScheduled(state string, until time.Time) {
	v.scheduledState = state
	v.scheduledUntil = until
	v.Status.ScheduledState = state
	if state == "pending" && !until.IsZero() {
		rem := int(until.Sub(v.clock()).Seconds())
		if rem < 0 {
			rem = 0
		}
		v.Status.NextScheduleIn = rem
	} else {
		v.Status.NextScheduleIn = 0
	}
}

func formatCountdownShort(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	secs := int(d.Round(time.Second).Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	remS := secs % 60
	if mins < 60 {
		if remS == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm%ds", mins, remS)
	}
	hrs := mins / 60
	remM := mins % 60
	if remM == 0 {
		return fmt.Sprintf("%dh", hrs)
	}
	return fmt.Sprintf("%dh%dm", hrs, remM)
}

func formatScheduleStatus(st Status) string {
	switch {
	case st.DaemonParkedApprovals > 0:
		return fmt.Sprintf("daemon: %d approval", st.DaemonParkedApprovals)
	case st.DaemonDown:
		return "sched: daemon off"
	case st.ScheduledState == "approval_waiting":
		return "sched: approval"
	case st.ScheduledState == "running":
		return "sched: running"
	case st.NextScheduleIn > 0:
		return "sched " + formatCountdownShort(time.Duration(st.NextScheduleIn)*time.Second)
	case st.ScheduledCount > 0:
		return fmt.Sprintf("%d scheduled", st.ScheduledCount)
	default:
		return ""
	}
}

func (v *AgentView) expectedWaitActive(now time.Time) bool {
	return v.waitPhase != "" && !v.waitUntil.IsZero() && now.Before(v.waitUntil)
}

func (v *AgentView) waitTabPhase() string {
	switch v.waitPhase {
	case "compacting":
		return "compacting context"
	case "retrying":
		return "retrying"
	default:
		if v.phase != "" {
			return v.phase
		}
		return phaseWorking
	}
}

func (v *AgentView) syncTokenStatus() {
	v.Status.InputTokens = v.committedIn + v.liveIn
	v.Status.OutputTokens = v.committedOut + v.liveOut
}

// BeginTurnUsage resets per-turn live token counters at the start of a turn.
func (v *AgentView) BeginTurnUsage() {
	v.liveIn = 0
	v.liveOut = 0
	v.turnUsageCommitted = false
	v.syncTokenStatus()
}

// ApplyLiveUsage folds cumulative in-turn token spend into the view. Values
// are guarded monotonically so Status.OutputTokens never decreases mid-turn.
func (v *AgentView) ApplyLiveUsage(inputTokens, outputTokens int) {
	if inputTokens > v.liveIn {
		v.liveIn = inputTokens
	}
	if outputTokens > v.liveOut {
		v.liveOut = outputTokens
	}
	v.syncTokenStatus()
}

// EndTurnUsage folds any remaining in-turn live totals into committed totals
// only if no authoritative KindUsage arrived for the turn.
func (v *AgentView) EndTurnUsage() {
	if !v.turnUsageCommitted && (v.liveIn > 0 || v.liveOut > 0) {
		v.committedIn += v.liveIn
		v.committedOut += v.liveOut
	}
	v.liveIn = 0
	v.liveOut = 0
	v.turnUsageCommitted = false
	v.syncTokenStatus()
}

// NewAgentView builds an empty session view.
func NewAgentView(id, title string) *AgentView {
	return &AgentView{
		ID:        id,
		Title:     title,
		Scroll:    NewScrollback(),
		Prompt:    NewPrompt(),
		Inspector: NewInspector(),
		Focus:     CtxPrompt,
	}
}

// Apply folds a harness event into the view.
func (v *AgentView) Apply(ev ui.Event) {
	// Wire-only kinds touch nothing here: not the transcript, not the status
	// accumulation below, which would otherwise fold a verify.report's Degraded
	// into the "unrun" chip and flip the session non-strict for a check the
	// terminal never draws. Nor lastActivity: they trail visible activity, so
	// they add nothing the dashboard's timing column does not already have.
	if ev.Kind.WireOnly() {
		if ev.Kind == ui.KindDiagnostic && (ev.Type == "context/tool_result_compacted" || ev.Type == "context/overflow") {
			v.phase = phaseCompacting
			v.lastActivity = v.clock()
			if v.firstActivity.IsZero() {
				v.firstActivity = v.lastActivity
			}
		}
		return
	}
	now := v.clock()
	if ev.Kind == ui.KindStatus {
		v.lastActivity = now
		if v.firstActivity.IsZero() {
			v.firstActivity = now
		}
		switch ev.Phase {
		case "retrying":
			v.waitPhase = "retrying"
			v.waitAttempt = ev.Attempt
			v.waitMaxAttempts = ev.MaxAttempts
			if waitDur := time.Duration(ev.WaitMillis) * time.Millisecond; waitDur > 0 {
				v.waitUntil = now.Add(waitDur)
			} else {
				v.waitUntil = time.Time{}
			}
			v.phase = "retrying"
		case "compacting":
			v.waitPhase = "compacting"
			v.waitAttempt = 0
			v.waitMaxAttempts = 0
			waitDur := time.Duration(ev.WaitMillis) * time.Millisecond
			if waitDur <= 0 {
				waitDur = compactionWaitGrace
			}
			v.waitUntil = now.Add(waitDur)
			v.phase = "compacting context"
		default:
			v.clearWait()
		}
		return
	}
	if v.forceStopped && ev.Kind == ui.KindReasoning {
		v.Scroll.appendLateThought(ev)
	} else {
		v.Scroll.Append(ev)
	}
	v.lastActivity = now
	if v.firstActivity.IsZero() {
		v.firstActivity = v.lastActivity
	}

	// Posture is the one status field that answers "right now" rather than
	// "ever", so it is taken from whatever event carries it rather than from
	// the session banner alone. It became a live value the moment harness.posture
	// could be moved from the composer, and a chip still reading yolo after the
	// operator had gone back to strict would be describing a run that no longer
	// exists. The accumulating fields below keep the history honest: a posture
	// that was ever relaxed stays in Weakened, so StrictSummary does not stop
	// disqualifying the session just because the chip changed.
	if ev.Posture != "" {
		v.Status.Posture = ev.Posture
	}

	switch ev.Kind {
	case ui.KindSessionStart, ui.KindNotice:
		// A notice carries a model only when the provider moved under a running
		// session (/use, /flags set llm.*): the banner is never sent again, so
		// without this the chip went on naming the model switched away from.
		if ev.Model != "" {
			v.Status.Model = ev.Model
		}
		if ev.DiscardsPartial {
			v.phase = phaseWorking
		}
		if ev.WorkspaceRoot != "" {
			v.Status.WorkspaceRoot = ev.WorkspaceRoot
		}
		if ev.GitBranch != "" {
			v.Status.GitBranch = ev.GitBranch
		}
		if model, ok := sameTargetProvenanceModel(ev); ok {
			v.Status.StatelessReasoning = model
		}
	case ui.KindReport:
		if isRoutineIndexReport(ev) {
			v.Status.IndexDetail = ev.Text
			v.Status.IndexHealth = compactIndexHealth(ev.Text)
		}
	case ui.KindUsage:
		v.committedIn += ev.InputTokens
		v.committedOut += ev.OutputTokens
		v.liveIn = 0
		v.liveOut = 0
		v.turnUsageCommitted = true
		v.syncTokenStatus()
	case ui.KindLease:
		v.Status.TaskID = ev.TaskID
	case ui.KindError:
		v.clearWait()
		v.err = ev.Text
	case ui.KindTurnStart:
		// The prompt after a failed turn: a replayed one is not begun by SetBusy.
		v.err = ""
	case ui.KindTurnEnd:
		v.clearWait()
	case ui.KindReasoning:
		v.clearWait()
		v.phase = phaseThinking
	case ui.KindText:
		v.suggestedCount = 0
		v.clearWait()
		if strings.TrimSpace(ev.Text) != "" {
			v.phase = phaseWriting
		}
	case ui.KindToolStart:
		v.clearWait()
		// The tool's name and nothing else. Its arguments are where a path or
		// a command line would be, and this ends up on a tab.
		v.phase = phaseWorking
		if ev.Tool != "" {
			v.phase = "running " + ev.Tool
		}
	case ui.KindToolResult:
		if ev.Model != "" {
			v.Status.Model = ev.Model
		}
		v.clearWait()
		v.phase = phaseWorking
	}

	// Qualifications accumulate on the status regardless of which event carried
	// them. A grant applied during a tool call and one applied during a policy
	// check are the same fact about the run.
	if ev.GrantID != "" {
		v.Status.Grants++
	}
	v.Status.Grants += ev.EarlierGrants
	for _, d := range ev.Degraded {
		v.Status.Degraded = AddDegraded(v.Status.Degraded, d)
	}
	// Accumulated and never retracted, deliberately. StrictSummary answers
	// "can this session's results be described as strict", and a turn that ran
	// while a safety flag was off does not become strict retroactively because
	// the flag was put back. Tightening a setting is visible in the transcript
	// and on the posture; it does not erase what was produced before it.
	for _, w := range ev.Weakened {
		if !slices.Contains(v.Status.Weakened, w) {
			v.Status.Weakened = append(v.Status.Weakened, w)
		}
	}
}

// applyToolArguments notes that a call's arguments are arriving. Nothing is
// drawn in the transcript for them, but the model is neither thinking nor quiet.
func (v *AgentView) applyToolArguments(at time.Time, tool string) {
	if v == nil || v.Scroll == nil || !v.Status.Busy {
		return
	}
	v.lastActivity = v.clock()
	v.clearWait()
	v.Scroll.settleLastAt(at)
	v.phase = phasePreparing
	if tool != "" {
		v.phase += " " + tool
	}
}

// SetBusy marks the session running or idle.
func (v *AgentView) SetBusy(busy bool, label string) {
	if v == nil {
		return
	}
	now := v.clock()
	if busy && !v.Status.Busy {
		v.busySince = now
	}
	v.Status.Busy = busy
	v.Status.BusyLabel = label
	v.phase = phaseWorking
	v.clearWait()
	if busy {
		// A turn starting is activity. Without this a stall is measured from
		// the last event of the turn before, and a turn begun on a session that
		// had sat idle for a minute would open already "stalled", on the status
		// bar and on the tab, until its first event arrived.
		v.lastActivity = now
		v.err = ""
		v.forceStopped = false
	} else if v.Scroll != nil {
		// A turn transitioning to idle settles any live reasoning entry even
		// when no KindTurnEnd event arrived.
		v.Scroll.settleLast()
	}
}

// activity is what the running turn is doing, read off the transcript's newest
// entry: the model is thinking, or writing, or a tool is out. The host says
// only that a turn is running; a label it set to something else is its own and
// is shown as it is.
func (v *AgentView) activity() string {
	if l := v.Status.BusyLabel; l != "" && l != "working" {
		return l
	}
	if v.phase == phaseCompacting {
		return phaseCompacting
	}
	if rest, ok := strings.CutPrefix(v.phase, phasePreparing); ok {
		return "Preparing" + rest
	}
	entries := v.Scroll.Entries()
	if len(entries) == 0 {
		return "Working"
	}
	switch last := entries[len(entries)-1]; last.Event.Kind {
	case ui.KindReasoning:
		return "Thinking"
	case ui.KindText:
		return "Writing"
	case ui.KindToolStart:
		if last.Event.Tool != "" {
			return doingPhrase(last.Event)
		}
	}
	return "Working"
}

// Approval returns the card blocking this session, if any.
//
// A card whose caller has stopped waiting is retired here, before it is
// returned: every path that reads the card — the keys, the frame, the tick —
// comes through this accessor, so none of them can act on a withdrawn card.
func (v *AgentView) Approval() *ApprovalCard {
	if v == nil {
		return nil
	}
	v.retireWithdrawn()
	return v.approval
}

// activeCard is the card blocking this session as it stands, a withdrawn one
// included, and changes nothing. Deciding where a key goes reads this, so that
// asking never retires a card: the key is then handled against the card the
// operator was looking at, not the one behind it.
func (v *AgentView) activeCard() *ApprovalCard {
	if v == nil {
		return nil
	}
	return v.approval
}

// retireWithdrawn removes every card whose caller was cancelled or timed out,
// active or queued, and leaves a transcript entry saying so.
func (v *AgentView) retireWithdrawn() {
	for v.approval != nil && v.approval.withdrawn() {
		v.noteWithdrawn(v.approval)
		v.PopApproval()
		v.retiredSincePaint = true
	}
	if len(v.pending) == 0 {
		return
	}
	kept := make([]*ApprovalCard, 0, len(v.pending))
	for _, c := range v.pending {
		if c.withdrawn() {
			v.noteWithdrawn(c)
			continue
		}
		kept = append(kept, c)
	}
	v.pending = kept
}

// noteWithdrawn records in the transcript that a card was retired unanswered.
func (v *AgentView) noteWithdrawn(c *ApprovalCard) {
	v.Apply(ui.Event{
		Kind: ui.KindApprovalDone, At: v.clock().UTC(),
		ApprovalID: c.Request.ID, Rule: c.Request.Rule,
		Path: c.Request.Path, Subject: c.Request.Subject,
		Text: withdrawnText,
	})
}

// PushApproval queues a request, activating it if nothing is blocking.
func (v *AgentView) PushApproval(c *ApprovalCard) {
	if v.approval == nil {
		v.approval = c
		return
	}
	v.pending = append(v.pending, c)
}

// Lifecycle returns the session's current lifecycle state.
func (v *AgentView) Lifecycle() SessionLifecycle {
	if v == nil {
		return SessionActive
	}
	return v.lifecycle
}

// Closing reports whether the session is currently draining toward teardown.
func (v *AgentView) Closing() bool {
	return v != nil && v.lifecycle == SessionClosing
}

// SetLifecycle updates the session's lifecycle state.
func (v *AgentView) SetLifecycle(state SessionLifecycle) {
	if v == nil {
		return
	}
	v.lifecycle = state
}

// DenyAllApprovals denies and drains the active approval card and every queued
// approval card behind it, returning the refusal effects to dispatch. A card the
// daemon parked is dropped without an answer, for the host to raise elsewhere.
func (v *AgentView) DenyAllApprovals(reason string) []Effect {
	if v == nil {
		return nil
	}
	var effects []Effect
	denyCard := func(c *ApprovalCard) {
		if c == nil {
			return
		}
		if c.unanswered != nil {
			// The daemon holds this one. Closing a tab is not an answer to it.
			v.Apply(ui.Event{
				Kind: ui.KindApprovalDone, At: v.clock().UTC(),
				ApprovalID: c.Request.ID, Rule: c.Request.Rule,
				Path: c.Request.Path, Subject: c.Request.Subject,
				Text: leftParkedText,
			})
			effects = append(effects, EffectLeaveParked{Unanswered: c.unanswered})
			return
		}
		decision := ui.Decision{Allow: false, Reason: reason}
		v.Apply(ui.Event{
			Kind: ui.KindApprovalDone, At: v.clock().UTC(),
			ApprovalID: c.Request.ID, Rule: c.Request.Rule,
			Path: c.Request.Path, Subject: c.Request.Subject,
			Text: decisionText(decision),
		})
		effects = append(effects, denyEffect(c.Reply, reason))
	}
	if v.approval != nil {
		denyCard(v.approval)
		v.approval = nil
	}
	for _, c := range v.pending {
		denyCard(c)
	}
	v.pending = nil
	v.retiredSincePaint = false
	return effects
}

// PopApproval retires the active card and promotes the next.
func (v *AgentView) PopApproval() {
	v.approval = nil
	if len(v.pending) > 0 {
		v.approval, v.pending = v.pending[0], v.pending[1:]
		v.approval.guarded = true
	}
}

// PendingApprovals is how many are still waiting behind the active one.
func (v *AgentView) PendingApprovals() int {
	if v == nil {
		return 0
	}
	v.retireWithdrawn()
	return len(v.pending)
}

// Queue adds a follow-up to run when the current turn ends.
func (v *AgentView) Queue(text string) {
	v.QueueContent(text, nil)
}

// QueueContent adds a multimodal follow-up prompt (text and optional images)
// to run when the current turn ends.
func (v *AgentView) QueueContent(text string, images []llm.ImageBlock) {
	if v == nil {
		return
	}
	v.queued = append(v.queued, text)
	v.queuedImages = append(v.queuedImages, images)
}

// Dequeue takes the next queued follow-up text.
func (v *AgentView) Dequeue() (string, bool) {
	text, _, ok := v.DequeueContent()
	return text, ok
}

// DequeueContent takes the next queued follow-up prompt and its images.
func (v *AgentView) DequeueContent() (string, []llm.ImageBlock, bool) {
	if v == nil || len(v.queued) == 0 {
		return "", nil, false
	}
	next := v.queued[0]
	v.queued = v.queued[1:]
	var imgs []llm.ImageBlock
	if len(v.queuedImages) > 0 {
		imgs = v.queuedImages[0]
		v.queuedImages = v.queuedImages[1:]
	}
	if len(v.queued) == 0 {
		v.queuePaused = false
	}
	return next, imgs, true
}

// PopNextQueued removes and returns the next queued follow-up prompt.
func (v *AgentView) PopNextQueued() (string, bool) {
	return v.Dequeue()
}

// ClearQueue discards all queued follow-ups and clears the paused flag.
func (v *AgentView) ClearQueue() int {
	if v == nil {
		return 0
	}
	n := len(v.queued)
	v.queued = nil
	v.queuedImages = nil
	v.queuePaused = false
	return n
}

// QueuePaused reports whether queued follow-ups are paused awaiting operator action.
func (v *AgentView) QueuePaused() bool {
	if v == nil {
		return false
	}
	return v.queuePaused
}

// SetQueuePaused sets whether queued follow-ups are paused. An empty queue is never paused.
func (v *AgentView) SetQueuePaused(paused bool) {
	if v == nil {
		return
	}
	if len(v.queued) == 0 {
		v.queuePaused = false
		return
	}
	v.queuePaused = paused
}

// Queued exposes the pending follow-ups.
func (v *AgentView) Queued() []string {
	if v == nil {
		return nil
	}
	return v.queued
}

// EscapePressed implements the double-Escape rule and reports whether this
// press was the second of a pair.
func (v *AgentView) EscapePressed(window time.Duration) bool {
	now := v.clock()
	double := !v.lastEscape.IsZero() && now.Sub(v.lastEscape) < window
	v.lastEscape = now
	if double {
		v.lastEscape = time.Time{}
	}
	return double
}

// Activity reports when the session last did anything, for the dashboard.
func (v *AgentView) Activity() time.Time { return v.lastActivity }

// Error is the last turn failure, or empty.
func (v *AgentView) Error() string { return v.err }

// promptHeight is how tall the composer box should be.
func (v *AgentView) promptHeight(width int) int {
	const max = 10
	// The frame, a column of padding each side, and the prompt mark.
	inner := width - 4 - promptMark
	if inner < 8 {
		inner = 8
	}
	return v.Prompt.Height(inner, max)
}

// SetTitle updates the session title.
func (v *AgentView) SetTitle(title string) {
	if v == nil {
		return
	}
	v.Title = title
}

// Draw paints the whole session view and returns the caret position.
//
// fxOn gates the ambient motion: the working row's breathing label, the status
// bar's throughput sparkline, and the approval card's pulsing frame. It is one flag for all of them because
// they are one courtesy — an operator who turned animation off turned it off.
func (v *AgentView) Draw(b *render.Buffer, r render.Rect, th Theme, tick int, spark []float64, fxOn bool) render.Rect {
	if r.Empty() {
		v.promptRect = render.Rect{}
		v.Prompt.ResetViewport()
		return render.Rect{}
	}
	b.Fill(r, ' ', th.Base())

	// Rotate placeholder tip if empty
	if v.Prompt.Empty() {
		if v.modalOpen {
			v.Prompt.Placeholder = ""
		} else if fxOn {
			v.Prompt.Placeholder = Tip(tick / 50)
		} else {
			v.Prompt.Placeholder = Tip(0)
		}
	}

	// Calculate stall duration and active wait state during busy turns
	now := v.clock()
	if v.Status.Busy && v.expectedWaitActive(now) {
		rem := int(math.Ceil(v.waitUntil.Sub(now).Seconds()))
		if rem < 1 {
			rem = 1
		}
		v.Status.WaitPhase = v.waitPhase
		v.Status.WaitSecs = rem
		v.Status.WaitAttempt = v.waitAttempt
		v.Status.WaitMaxAttempts = v.waitMaxAttempts
		v.Status.StallSecs = 0
	} else {
		v.Status.WaitPhase = ""
		v.Status.WaitSecs = 0
		v.Status.WaitAttempt = 0
		v.Status.WaitMaxAttempts = 0
		if v.Status.Busy && !v.lastActivity.IsZero() {
			v.Status.StallSecs = int(now.Sub(v.lastActivity).Seconds())
		} else {
			v.Status.StallSecs = 0
		}
	}
	v.Status.BusySecs = 0
	if v.Status.Busy && !v.busySince.IsZero() {
		v.Status.BusySecs = int(now.Sub(v.busySince).Seconds())
	}

	// Nothing is pinned to the top: the transcript has the screen down to the
	// composer, and what the session is — posture, task, model, tokens — is
	// one quiet row under it, shared with the keys of the moment.
	area := r
	area, footer := area.SplitBottom(1)

	// Adaptive Workbench split: when the Inspector Drawer is open and the
	// terminal is wide enough (>= inspectorMinWidth), split 62% main / 38%
	// drawer. Otherwise the session takes the terminal's whole width: the
	// operator sized the window, and margins would only spend it.
	var drawerRect render.Rect
	if v.Inspector != nil && v.Inspector.Open && canRenderInspectorDrawer(area.W) {
		area, drawerRect = area.SplitRight(inspectorDrawerWidth(area.W))
	}
	// A fixed margin either side of the transcript and composer, so text does
	// not run against the terminal's edges. It is the same at every width:
	// what a wider window adds goes to the content, never to the margins.
	if m := sessionMargin(area.W); m > 0 {
		area = area.Pad(0, m, 0, m)
	}
	if drawerRect.Empty() && v.Focus == CtxInspector && (v.Inspector == nil || !v.Inspector.modal || area.W < inspectorModalMinWidth) {
		v.Focus = CtxPrompt
	}

	// A card whose caller has gone is retired before it can be drawn, and what
	// the operator sees from here on is the layout that follows.
	v.retireWithdrawn()
	v.retiredSincePaint = false

	// A run that is not strict says so on a row of its own, directly above
	// where the operator types: it is the one statement on screen that changes
	// what every result above it means, and it is never folded into the row of
	// status under the composer, which a narrow terminal abbreviates. Its row
	// is set aside before the composer is sized, so on a terminal too short
	// for both it is the composer that gives way.
	alerts := CollectSafetyAlerts(v.Status, v.err)
	hasAlerts := len(alerts) > 0
	room := area.H
	if hasAlerts {
		room--
	}
	railDrawn := false

	var promptRect render.Rect
	var caret render.Rect
	fallbackInFooter := false
	chrome := ChromeState{
		TabBarVisible:    v.Status.TabBarVisible,
		InspectorVisible: !drawerRect.Empty(),
	}

	if v.approval != nil {
		v.approval.Index = 1
		v.approval.Total = 1 + v.PendingApprovals()

		// When an approval is active and vertical space is tight, reclaim
		// composer, queued follow-ups, and spacer gap so the blocking card
		// remains visible and answerable.
		promptH := v.promptHeight(area.W) + 2 // frame
		if promptH > room/2 {
			promptH = room / 2
		}
		if promptH < 3 {
			promptH = 3
		}
		if promptH > room {
			promptH = max(room, 0)
		}

		switch {
		case area.H < 3:
			// Fewer than 3 rows above the status strip: disarm and clear hit
			// targets, and render a 1-row visible fallback notice with Esc live.
			v.promptRect = render.Rect{}
			v.Prompt.ResetViewport()
			v.approval.drawn = true
			v.approval.fallbackShown = true
			v.approval.cardRect = render.Rect{}
			v.approval.bodyRect = render.Rect{}
			v.approval.optionRows = v.approval.optionRows[:0]
			v.approval.reasonRect = render.Rect{}
			v.approval.reason.ResetViewport()
			v.approval.controlsClipped = true
			v.approval.subjectEndPainted = false
			v.approval.leave()
			if area.H >= 1 {
				var strip render.Rect
				area, strip = area.SplitBottom(1)
				v.drawCompactApprovalStrip(b, strip, th)
			} else if !footer.Empty() {
				v.drawCompactApprovalStrip(b, footer, th)
				fallbackInFooter = true
			}
		case area.H <= 6:
			// 3 to 6 rows above the status strip: reclaim composer, queue, and
			// spacer gap, keep any active safety alert rail pinned above the
			// approval card, then draw ApprovalCard in compact chrome.
			v.promptRect = render.Rect{}
			v.Prompt.ResetViewport()
			if hasAlerts {
				var banner render.Rect
				banner, area = area.SplitTop(1)
				DrawSafetyAlertRail(b, banner, th, v.Status, v.err)
				railDrawn = true
			}
			h := v.approval.Height(th, area.W)
			if h > area.H {
				h = area.H
			}
			var card render.Rect
			area, card = area.SplitBottom(h)
			caret = v.approval.Draw(b, card, th, tick, fxOn)
		default:
			// 7+ rows above the status strip: keep composer only when at least
			// 7 rows remain for the boxed approval card (and transcript).
			if promptH > 0 && room-promptH >= 7 {
				area, promptRect = area.SplitBottom(promptH)
			} else {
				v.promptRect = render.Rect{}
				v.Prompt.ResetViewport()
			}
			if hasAlerts && area.H > 3 {
				var banner render.Rect
				area, banner = area.SplitBottom(1)
				DrawSafetyAlertRail(b, banner, th, v.Status, v.err)
				railDrawn = true
			}
			if len(v.queued) > 0 {
				qh := min(len(v.queued), 3) + 1
				if area.H-qh >= 9 {
					var queue render.Rect
					area, queue = area.SplitBottom(qh)
					v.drawQueue(b, queue, th)
					chrome.QueueHeaderVisible = !queue.Empty() && queue.W > 2
				}
			}
			if area.H > composerGapMinRows {
				var gap render.Rect
				area, gap = area.SplitBottom(1)
				b.Fill(gap, ' ', th.Base())
			}
			h := v.approval.Height(th, area.W)
			if area.H >= 9 && h > area.H-2 {
				h = area.H - 2
			} else if area.H >= 7 && h > area.H-1 {
				h = area.H - 1
			} else if h > area.H {
				h = area.H
			}
			var card render.Rect
			area, card = area.SplitBottom(h)
			caret = v.approval.Draw(b, card, th, tick, fxOn)
		}
	} else {
		// The composer, sized to its content, from the bottom up.
		promptH := v.promptHeight(area.W) + 2 // frame
		if promptH > room/2 {
			promptH = room / 2
		}
		if promptH < 3 {
			promptH = 3
		}
		if promptH > room {
			promptH = max(room, 0)
		}
		area, promptRect = area.SplitBottom(promptH)

		if hasAlerts && area.H >= 1 {
			var banner render.Rect
			area, banner = area.SplitBottom(1)
			DrawSafetyAlertRail(b, banner, th, v.Status, v.err)
			railDrawn = true
		}

		// Compact image attachment preview strip directly above the composer
		// when the operator has pasted or attached images to the current draft.
		if chips := v.Prompt.InspectImages(); len(chips) > 0 && area.H > 3 {
			var strip render.Rect
			area, strip = area.SplitBottom(1)
			v.drawImageChipStrip(b, strip, th, chips)
		}

		// Queued follow-ups sit directly above the composer, where they explain why
		// typing while busy did not send.
		if len(v.queued) > 0 && area.H > 4 {
			var queue render.Rect
			h := len(v.queued)
			if h > 3 {
				h = 3
			}
			area, queue = area.SplitBottom(h + 1)
			v.drawQueue(b, queue, th)
			chrome.QueueHeaderVisible = !queue.Empty() && queue.W > 2
		}

		// spaced records that a blank row already separates the composer's stack
		// from the transcript above it.
		spaced := false

		// The working row, between the transcript and whatever is typed under it.
		// An approval card takes its place: the turn is then waiting on the
		// operator, and the card says so itself.
		if v.Status.Busy && area.H > 4 {
			var working render.Rect
			area, working = area.SplitBottom(1)
			st := v.Status
			st.BusyLabel = v.activity()
			DrawActivity(b, working, th, st, tick, fxOn)
			// Render the compact single-line live thinking strip only when the
			// live reasoning entry is hidden inside a collapsed work capsule and
			// the Inspector is not visibly showing TabThink for it.
			if strip, ok := v.liveThoughtStrip(th, !drawerRect.Empty(), area.W, area.H); ok {
				var thinkRow render.Rect
				area, thinkRow = area.SplitBottom(1)
				b.Fill(thinkRow, ' ', th.Base())
				strip.Truncate(thinkRow.W).Draw(b, thinkRow.X, thinkRow.Y)
			}
			if area.H > 8 {
				// A blank row above it, where there is the height: the row is the
				// state of the turn, not the last line of what the turn printed.
				var spacer render.Rect
				area, spacer = area.SplitBottom(1)
				b.Fill(spacer, ' ', th.Base())
				spaced = true
			}
		}
		// A blank row between what sits on the composer — its banner, queued
		// follow-ups, the working row — and everything above, where there is the
		// height: the last line of the transcript is not the first line of what
		// the operator is typing. The working row sets its own spacer, and two
		// blank rows would read as a section break.
		if !spaced && area.H > composerGapMinRows {
			var gap render.Rect
			area, gap = area.SplitBottom(1)
			b.Fill(gap, ' ', th.Base())
		}
	}

	v.Scroll.Draw(b, area, th, v.Focus == CtxScrollback)

	// Floating clickable "↓ latest" pill when the user has scrolled up.
	v.latestPill = render.Rect{}
	if canRenderLatestPill(v.Scroll.Following(), area, th.Unicode) {
		lbl := latestPillLabel(th.Unicode)
		pw := render.StringWidth(lbl)
		px := area.Right() - pw - 2
		py := area.Bottom() - 1
		pillStyle := render.Style{Fg: th.Fg, Bg: th.BgRaised, Attrs: render.Bold}
		if th.monochrome() {
			pillStyle = render.Style{Attrs: render.Reverse}
		}
		v.latestPill = render.Rect{X: px, Y: py, W: pw, H: 1}
		b.ClearImagesInRect(v.latestPill)
		render.Styled(lbl, pillStyle).Draw(b, px, py)
	}
	chrome.LatestPillVisible = !v.latestPill.Empty()

	if v.Inspector != nil {
		v.Inspector.Draw(b, drawerRect, th, v, v.Focus == CtxInspector)
	}

	if !promptRect.Empty() {
		chrome.PromptVisible = true
		promptCaret := v.drawPrompt(b, promptRect, th, tick, fxOn, !railDrawn)
		if v.approval == nil {
			caret = promptCaret
		}
	}

	ctx := v.Focus
	if v.approval != nil {
		ctx = CtxApproval
	}
	var urgent []string
	if n := v.PendingApprovals(); n > 0 {
		urgent = append(urgent, itoa(n)+" more approval(s) waiting")
	}
	// A modal owns the keyboard. Keep session status and urgent approval
	// notices, but omit composer, scrollback, and search shortcuts.
	if v.modalOpen && v.approval == nil {
		if !fallbackInFooter {
			drawModalFooter(b, footer, th, v.Status, tick, spark, fxOn, urgent...)
		}
		return caret
	}
	extra := urgent
	if !v.modalOpen {
		if !v.Scroll.Following() && !chrome.LatestPillVisible {
			extra = append(extra, "scrolled back — G for latest")
		}
		if v.Scroll.SearchQuery() != "" {
			chrome.SearchFooterVisible = !fallbackInFooter && !footer.Empty()
			extra = append(extra, v.Scroll.SearchStatus()+" (n/N)")
		}
	}
	if ctx == CtxPrompt && v.suggestedCount > 0 && v.Prompt.Empty() && len(extra) == 0 {
		if v.suggestedCount == 1 {
			extra = append(extra, "alt+c copy   alt+r review")
		} else {
			extra = append(extra, "alt+r suggestions ("+itoa(v.suggestedCount)+")")
		}
	}
	v.Status.Multiline = v.Prompt.Multiline
	v.Status.ApprovalHasDiff = v.approval != nil && v.approval.Request.Diff != ""
	if !fallbackInFooter {
		DrawFooter(b, footer, th, v.Status, ctx, tick, spark, fxOn, extra...)
	}
	return caret
}

// sessionMargin is the blank columns kept either side of the session's
// transcript and composer: two on a terminal with room for them, one on a
// narrow one, none on a very narrow one where every column is text.
func sessionMargin(w int) int {
	switch {
	case w >= 80:
		return 2
	case w >= 50:
		return 1
	}
	return 0
}

// composerGapMinRows is the height above the composer a session needs before
// a blank row is set aside between the transcript and the composer; below it
// the row goes to the transcript.
const composerGapMinRows = 10

// shouldShowLiveThoughtPreview reports whether the compact live thinking strip
// should be drawn above the working row. Both AgentView.Draw and
// App.visibleChrome call into this arbiter so transcript height and chrome
// visibility stay in exact agreement.
func (v *AgentView) shouldShowLiveThoughtPreview(th Theme, drawerVisible bool, areaW, areaH int) bool {
	_, ok := v.liveThoughtStrip(th, drawerVisible, areaW, areaH)
	return ok
}

// liveThoughtStrip returns the formatted single-line live thinking strip and
// true when it should be displayed above the working row:
//   - there is enough vertical room (areaH > 6),
//   - the newest entry is a live KindReasoning entry hidden inside a collapsed
//     work capsule (so step-1 live reasoning in scrollback is never duplicated),
//   - the Inspector is not visibly showing TabThink for that live thought, and
//   - there is non-empty formatted preview content.
func (v *AgentView) liveThoughtStrip(th Theme, drawerVisible bool, areaW, areaH int) (render.Line, bool) {
	if v == nil || v.Scroll == nil || areaH <= 6 {
		return nil, false
	}
	entries := v.Scroll.Entries()
	if len(entries) == 0 {
		return nil, false
	}
	lastIdx := len(entries) - 1
	last := entries[lastIdx]
	if !v.Scroll.reasoningHiddenInCollapsedCapsule(lastIdx, last) {
		return nil, false
	}
	if drawerVisible && v.Inspector != nil && v.Inspector.Tab == TabThink && v.Inspector.thoughtIdx < 0 {
		return nil, false
	}
	lead := render.Styled("  "+th.Glyphs().Thought+" ", th.Subtle())
	preview := v.liveThoughtPreviewLine(th, max(areaW-lead.Width(), 1))
	if len(preview) == 0 {
		return nil, false
	}
	return lead.Concat(preview), true
}

// liveThoughtPreviewLine returns the newest non-empty Markdown-formatted line
// of a live reasoning entry for the compact single-slot thinking strip above
// the working row. It is wrapped at the strip's own width, so that the last row
// of a long paragraph is its newest words.
func (v *AgentView) liveThoughtPreviewLine(th Theme, width int) render.Line {
	if v == nil || v.Scroll == nil {
		return nil
	}
	entries := v.Scroll.Entries()
	if len(entries) == 0 {
		return nil
	}
	last := entries[len(entries)-1]
	if last.Event.Kind != ui.KindReasoning || !last.live {
		return nil
	}
	drawn := th
	drawn.secrets = last.secrets
	rows, _ := last.tailReasoningRows(drawn, width, th.Subtle().With(render.Italic), thoughtTail)
	if len(rows) == 0 {
		return nil
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.TrimSpace(rows[i].Text()) != "" {
			return rows[i]
		}
	}
	return nil
}

// liveThoughtPreview returns the plain text of the compact single-slot
// thinking preview strip width columns wide, with Markdown markers stripped.
func (v *AgentView) liveThoughtPreview(width int) string {
	line := v.liveThoughtPreviewLine(Dark(), width)
	if len(line) == 0 {
		return ""
	}
	return ui.OneLine(strings.TrimSpace(line.Text()))
}

func (v *AgentView) drawCompactApprovalStrip(b *render.Buffer, r render.Rect, th Theme) {
	if r.Empty() || v.approval == nil {
		return
	}
	g := th.Glyphs()
	fg := th.Status(StatusWarn).Fg
	if v.approval.isQuestion() {
		fg = th.Info
	} else if !v.approval.Request.Grantable {
		fg = th.Danger
	}
	st := render.Style{Fg: fg, Bg: th.BgOverlay, Attrs: render.Bold}
	b.Fill(r, ' ', st)

	total := 1 + v.PendingApprovals()
	var text string
	if v.approval.isQuestion() {
		text = " ? question pending"
		if total > 1 {
			text += " (" + itoa(total) + " waiting)"
		}
		text += " " + g.Dash + " resize taller, or esc to dismiss "
	} else {
		text = " " + g.Warn + " approval pending"
		if total > 1 {
			text += " (" + itoa(total) + " waiting)"
		} else if v.approval.Request.Rule != "" {
			text += " (" + v.approval.Request.Rule + ")"
		}
		text += " " + g.Dash + " resize taller, or esc to deny "
	}
	// The strict banner has no row of its own at this height, and the strip
	// can sit where the status strip would be. Ported from PR #389's fallback
	// strip: the one statement that changes what an approval means is not
	// dropped because the terminal is short.
	if strict, _ := v.Status.StrictSummary(); !strict {
		text += "· " + g.Warn + " "
		lead, why := v.Status.strictStatement(r.W - render.StringWidth(text))
		text += lead + why + " "
	}
	render.Styled(text, st).Truncate(r.W).Draw(b, r.X, r.Y)
}

func (v *AgentView) drawImageChipStrip(b *render.Buffer, r render.Rect, th Theme, chips []ImageChip) {
	if r.Empty() || len(chips) == 0 {
		return
	}
	b.Fill(r, ' ', th.Base())
	badge := "img"
	if th.Unicode {
		badge = "▣"
	}
	line := render.Styled(fmt.Sprintf("%s %d/%d attached: ", badge, len(chips), ui.MaxImagesPerTurn), th.Status(StatusInfo))
	for i, c := range chips {
		if i > 0 {
			line = line.Append("  ", th.Subtle())
		}
		summary := ui.ShortMediaType(c.MediaType)
		if c.Width > 0 && c.Height > 0 {
			summary += fmt.Sprintf(" %dx%d", c.Width, c.Height)
		}
		summary += " " + ui.FormatByteSize(c.ByteSize)
		line = line.Append(summary, th.Muted())
	}
	line.Truncate(r.W).Draw(b, r.X, r.Y)
}

func (v *AgentView) drawQueue(b *render.Buffer, r render.Rect, th Theme) {
	if r.Empty() || r.W <= 2 {
		return
	}
	b.Fill(r, ' ', th.Base())
	g := th.Glyphs()
	header := "queued (sends after turn)"
	headerStyle := th.Subtle()
	if v.queuePaused {
		header = "queue paused: /queue send|edit|clear"
		headerStyle = th.Status(StatusWarn)
	}
	render.Styled(header, headerStyle).
		DrawIn(b, render.Rect{X: r.X + 1, Y: r.Y, W: r.W - 2, H: 1})
	itemRows := r.H - 1
	if itemRows <= 0 {
		return
	}
	shown := len(v.queued)
	overflow := 0
	if len(v.queued) > itemRows {
		shown = max(itemRows-1, 0)
		overflow = len(v.queued) - shown
	}
	for i := range shown {
		render.Styled("  "+g.Arrow+" ", th.Status(StatusInfo)).
			Append(strings.ReplaceAll(v.queued[i], "\n", " "), th.Muted()).
			Truncate(r.W-2).Draw(b, r.X+1, r.Y+1+i)
	}
	if overflow > 0 {
		render.Styled("  +"+itoa(overflow)+" more queued", th.Subtle()).
			Truncate(r.W-2).Draw(b, r.X+1, r.Y+1+shown)
	}
}

func (v *AgentView) drawPrompt(b *render.Buffer, r render.Rect, th Theme, tick int, fxOn, showErr bool) render.Rect {
	// The frame is a neutral rule, a step brighter while the composer has the
	// keys. In the brand colour it was the largest area of red on the screen,
	// in a red a glance could not tell from a failure's; the prompt mark inside
	// it carries the brand and the focus both.
	focused := v.Focus == CtxPrompt && v.approval == nil
	border := th.Border
	if focused {
		border = th.FgSubtle
	}

	// The frame carries a word only when the word changes what Enter does: a
	// turn is running, so a send is queued, or the composer is in multiline.
	// Idle, it is an empty frame around the prompt. The label "compose" told
	// nobody anything, and the hints that sat in the bottom edge are the
	// shortcut bar's, one row down.
	var title render.Line
	if v.Status.Busy {
		title = render.Styled(" queue follow-up ", render.Style{Fg: th.FgMuted, Bg: th.Bg})
	}
	if v.Prompt.Multiline {
		if len(title) == 0 {
			title = render.Styled(" ", th.Base())
		}
		title = title.Append("multiline ", render.Style{Fg: th.Accent, Bg: th.Bg})
	}

	var subtitle render.Line
	if showErr && v.err != "" {
		// One row: an error of several lines keeps them apart with a separator
		// rather than running "exit status 1" into the next line's first word.
		oneRow := strings.Join(strings.FieldsFunc(v.err, func(r rune) bool { return r == '\n' || r == '\r' }), " · ")
		subtitle = render.Styled(" "+render.TruncateWidth(oneRow, r.W-8, "…")+" ",
			render.Style{Fg: th.Danger, Bg: th.Bg})
	} else if chars := len(v.Prompt.Value()); chars >= draftCountFrom {
		// A count for a draft long enough to wonder about, not for every word.
		subtitle = render.Styled(fmt.Sprintf(" %d chars %s ~%d tokens ", chars, th.Glyphs().Dot, chars/4+1),
			render.Style{Fg: th.FgSubtle, Bg: th.Bg})
	}

	fill := th.Base()
	inner := render.Box{
		Border:   borderFor(th),
		Style:    render.Style{Fg: border, Bg: th.Bg},
		Title:    title,
		Subtitle: subtitle,
		Fill:     &fill,
	}.Draw(b, r)

	inner = inner.Pad(0, 1, 0, 1)
	if inner.W > promptMark {
		// The same mark the transcript puts on what was asked, so the composer
		// reads as the next of those.
		mark := render.Style{Fg: th.FgSubtle, Bg: th.Bg}
		if focused {
			mark = th.AccentStyle()
		}
		b.SetString(inner.X, inner.Y, th.Glyphs().Prompt, mark)
		inner.X += promptMark
		inner.W -= promptMark
	}
	v.promptRect = inner
	return v.Prompt.Draw(b, inner, th, focused)
}

const (
	// promptMark is the columns the composer's prompt mark and its space take.
	promptMark = 2
	// draftCountFrom is the draft length at which the composer starts counting.
	draftCountFrom = 200
)
