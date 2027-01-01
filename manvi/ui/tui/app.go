package tui

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/fx"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Mode is which top-level surface is showing.
type Mode int

// The modes.
const (
	ModeSession Mode = iota
	ModeDashboard
)

// App is the AppView: every session, the global overlays, and the dispatcher.
//
// Dispatch is the only thing that changes state, and it returns Effects rather
// than performing them. That split is what makes the whole UI testable without a
// terminal — a test constructs an App, feeds it Actions, and asserts on the
// state and the Effects it asked for. Nothing in this file opens a file,
// reaches the network, or writes to a tty.
type App struct {
	Theme Theme
	// Profile and Unicode are what the terminal can actually do, which is not
	// the same question as what the current theme uses. See NewApp.
	Profile render.Profile
	Unicode bool
	Host    Host

	views  []*AgentView
	active int
	mode   Mode

	overlay   *Overlay
	dashboard Dashboard

	// quitArmed supports the double-press confirmation. A single keystroke that
	// discards a running turn and its transcript is too cheap.
	quitArmed time.Time
	quit      bool

	// now is the one clock everything in the app reads, through clock: the
	// approval card's activation gate, confirmations, timestamps and the ages a
	// frame shows. The runner leaves it at the wall clock; a Stage and the tests
	// supply their own.
	now func() time.Time
	// zone is where transcript timestamps are shown, or nil for the machine's
	// own. A Stage pins it so a recording does not depend on where it was made.
	zone *time.Location
	// fixedPolarity makes the terminal theme dark instead of asking the
	// environment which way the terminal leans, for a Stage, which has none.
	fixedPolarity bool
	// openImage opens an image named by path, or is nil to read the file. Only a
	// Stage sets it.
	openImage func(path string) (ui.ImageAttachment, error)

	tick int
	// emptyAt is the tick at which the screen last had no session on it, which
	// is where the mark's unfold starts: zero for a launch into the empty
	// screen, and the tick the last session was closed after that. nudgeAt is
	// the tick of the last input on that screen, which the mark answers with a
	// glint. Both are read only while there are no sessions, where every tick
	// already repaints, so neither adds a repaint.
	emptyAt int
	nudgeAt int
	// launchSplashUntil holds the tick at which the startup Fold M unfold
	// finishes and deferredLaunch may take the screen; 0 means inactive.
	launchSplashUntil int
	deferredLaunch    *ActionSessionAdded
	// tickMoved is set by each ActionTick; see TickMoved.
	tickMoved bool
	width     int
	height    int

	// fx is the ambient-animation gate, checked through fxOn. Set from the
	// environment by the runner; left on in tests, where every effect is a
	// deterministic function of tick.
	fx bool
	// adaptiveWork enables stacked Turn Work Capsules and wide-screen
	// Inspector auto-open for live interactive sessions.
	adaptiveWork bool

	// tabs and tabRow are the session strip as the last frame drew it, for
	// pointer hit-testing; overlayRect is the same record for an open
	// overlay. Geometry is recorded at draw time rather than recomputed at
	// click time — the recomputed copy is the one that goes stale.
	tabs        []TabRef
	tabRow      render.Rect
	overlayRect render.Rect

	// lastClick* support multi-click (gutter fold toggle, word/line selection);
	// dragBar records that the press began on the scrollbar, so motion events
	// drag the viewport until the release.
	lastClick  time.Time
	lastClickX int
	lastClickY int
	clickCount int
	dragBar    bool

	// series is the recent output-tokens-per-tick history feeding the status
	// bar's sparkline; lastOut is the total the last sample was taken
	// against.
	series  *fx.Series
	lastOut int

	// notices are transient messages shown on the shortcut bar.
	notice     string
	noticeAt   time.Time
	noticeKind StatusKind

	// pending holds events that arrived for a session before it was
	// registered, and dropped counts what the bound below discarded.
	//
	// The race is structural rather than incidental: a host builds a session's
	// state and announces it in the same call, so its opening events — the
	// posture, the model, the weakened-settings notice — are in flight before
	// the view that would display them exists. Discarding those is not a
	// cosmetic loss; the weakened-settings notice is the one that decides
	// whether the run may be described as strict.
	pending map[string][]ui.Event
	dropped map[string]int
	closed  map[string]bool

	// daemonSessions and daemonParkedApprovals hold the latest snapshot polled
	// from the local manvi serve --listen daemon.
	daemonSessions        []DaemonSessionSummary
	daemonParkedApprovals int
	// activeSchedules are the schedules seen waiting or running, so that only an
	// end this process watched for is announced.
	activeSchedules map[string]bool

	// secrets is what every transcript draws through; see setSecrets.
	secrets *credentials.Scrubber
}

// Doublepress is the window for confirmations and the double-Escape binding.
const DoublePress = 800 * time.Millisecond

// NewApp builds the application state.
func NewApp(th Theme, host Host) *App {
	// Profile and Unicode default from the starting theme and are overridden by
	// the caller that actually asked the terminal. They are kept apart from
	// Theme.Profile because the plain theme overwrites that field with NoColor:
	// reading the capability back off the live theme would mean switching to
	// plain and back returned a dark theme with every colour stripped, and the
	// terminal would look broken with nothing to point at.
	return &App{
		Theme: th, Host: host, active: -1, Profile: th.Profile, Unicode: th.Unicode,
		fx: fx.Enabled(), series: fx.NewSeries(24),
	}
}

// clock is the current time as this app sees it.
func (a *App) clock() time.Time { return clockOr(a.now) }

// clockOr reads now, or the wall clock when there is none. It is the only read
// of the wall clock behind state and drawing, so whoever supplies now decides
// every time the UI shows or compares.
func clockOr(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

// setTheme switches palette by name and reports whether the name is known. It
// resolves against the terminal's capability, not the outgoing theme's, and
// what the terminal and workspace lend the theme outlives the choice of colours.
func (a *App) setTheme(name string) bool {
	th, ok := PickThemeByName(name, a.Profile, a.Unicode)
	if !ok {
		return false
	}
	if a.fixedPolarity && th.Name == "terminal" {
		th = terminalThemeForPolarity(false)
		th.Profile, th.Unicode = a.Profile, a.Unicode
	}
	th.Graphics, th.WorkspaceRoot = a.Theme.Graphics, a.Theme.WorkspaceRoot
	a.Theme = th
	return true
}

// setDraft replaces a session's composer text, the current session's when no
// session is named.
func (a *App) setDraft(t ActionSetDraft) {
	v := a.viewByID(t.SessionID)
	if v == nil && t.SessionID == "" {
		v = a.Current()
	}
	if v == nil {
		return
	}
	v.Focus = CtxPrompt
	v.Prompt.SetValue(t.Text)
	a.refreshCompletion()
}

// admit is how an action from outside reaches the app: the transcripts are
// given the scrubber they draw through, and untrusted text is cleaned before
// Dispatch sees it. The live loop and a Stage both enter here.
func (a *App) admit(secrets *credentials.Scrubber, act Action) []Effect {
	a.setSecrets(secrets)
	if draft, ok := act.(ActionSetDraft); ok {
		a.setDraft(draft)
		return nil
	}
	return a.Dispatch(cleanAction(act, func(text string) string {
		return ui.CleanText(secrets, text)
	}))
}

// launchSettleTicks holds the completed Fold M ribbon briefly on screen
// after UnfoldTicks so the final leg's frame renders before switching to the
// initial session.
const launchSettleTicks = 3

// fxOn reports whether ambient animation is on for the current frame. The
// plain theme reports NoColor and means it — an operator who chose it chose a
// UI without motion as well as without colour, so one gate covers both.
func (a *App) fxOn() bool {
	return a.fx && a.Theme.Profile != render.NoColor
}

func (a *App) launchSplashVisible() bool {
	if !a.fxOn() || !a.Theme.LogoBlocks() {
		return false
	}
	return a.width <= 0 || a.height <= 0 || logo.Fit(a.width, a.height, true) >= logo.SizeCompact
}

// HoldLaunchSplash arms the startup splash window so an auto-created first
// session waits until the Fold M unfold animation finishes before taking the
// screen.
func (a *App) HoldLaunchSplash() {
	if !a.launchSplashVisible() {
		return
	}
	a.emptyAt = a.tick
	a.launchSplashUntil = a.tick + logo.UnfoldTicks + launchSettleTicks
}

func (a *App) holdingLaunchSplash() bool {
	return a.launchSplashUntil > 0 && a.tick < a.launchSplashUntil && a.launchSplashVisible()
}

func (a *App) flushDeferredLaunch() bool {
	a.launchSplashUntil = 0
	if a.deferredLaunch == nil {
		return false
	}
	added := a.deferredLaunch
	a.deferredLaunch = nil
	v := a.AddSession(added.ID, added.Title)
	a.release(v)
	return true
}

// Quitting reports whether the loop should stop.
func (a *App) Quitting() bool { return a.quit }

// Views exposes the sessions, for the runner's teardown.
func (a *App) Views() []*AgentView { return a.views }

// Current is the active session, or nil.
func (a *App) Current() *AgentView {
	if a.active < 0 || a.active >= len(a.views) {
		return nil
	}
	return a.views[a.active]
}

// setActive is the one place the active session changes. Leaving a session
// closes its approval card's gate: the card is about to be off screen, and the
// time it spends there is not time the operator spent reading it.
func (a *App) setActive(idx int) {
	a.leaveCurrent()
	if a.overlay != nil && a.overlay.Kind == OverlayComplete {
		a.overlay = nil
	}
	a.active = idx
}

// showSession makes idx the session on screen.
func (a *App) showSession(idx int) {
	if idx < 0 || idx >= len(a.views) {
		return
	}
	if a.views[idx].Closing() {
		a.setNotice("session "+a.views[idx].Title+" is closing", StatusInfo)
		return
	}
	a.setActive(idx)
	a.mode = ModeSession
}

// leaveCurrent takes the current session's card off screen without changing
// which session is current, as the dashboard does.
func (a *App) leaveCurrent() {
	// Session-scoped command overlays belong to the session that supplied them.
	if a.overlay != nil && a.overlay.listsCommands() {
		a.overlay = nil
	}
	if card := a.Current().Approval(); card != nil {
		card.leave()
	}
}

// AddSession registers a session and makes it active.
func (a *App) AddSession(id, title string) *AgentView {
	delete(a.closed, id)
	v := NewAgentView(id, title)
	v.now = a.clock
	v.Scroll.zone = a.zone
	v.Scroll.setSecrets(a.secrets)
	if a.adaptiveWork {
		v.Scroll.StackWork = true
		if a.width >= 132 && v.Inspector != nil {
			v.Inspector.Open = true
		}
	}
	v.Status = Status{Sessions: len(a.views) + 1}
	a.views = append(a.views, v)
	a.setActive(len(a.views) - 1)
	a.dashboard.Invalidate()
	a.syncCounts()
	return v
}

// maxHeld bounds the per-session buffer. A session id that never registers
// would otherwise accumulate without limit.
const maxHeld = 512

// hold buffers an event for a session that does not exist yet.
func (a *App) hold(id string, e ui.Event) {
	if id == "" || a.closed[id] {
		return
	}
	if a.pending == nil {
		a.pending = map[string][]ui.Event{}
		a.dropped = map[string]int{}
	}
	if len(a.pending[id]) >= maxHeld {
		a.dropped[id]++
		return
	}
	a.pending[id] = append(a.pending[id], e)
}

// release replays whatever was held for a session that has now registered.
func (a *App) release(v *AgentView) {
	held := a.pending[v.ID]
	for _, e := range held {
		v.Apply(e)
	}
	delete(a.pending, v.ID)

	if n := a.dropped[v.ID]; n > 0 {
		// Reported, never silent. A transcript that begins mid-run while
		// looking complete is exactly the thing the rest of this harness
		// refuses to produce.
		v.Apply(ui.Event{
			Kind: ui.KindNotice, At: a.clock().UTC(),
			Text:     itoa(n) + " event(s) arrived before this session was ready and were discarded",
			Degraded: []string{"transcript is incomplete at its start"},
		})
		delete(a.dropped, v.ID)
	}
}

func (a *App) viewByID(id string) *AgentView {
	for _, v := range a.views {
		if v.ID == id {
			return v
		}
	}
	return nil
}

func (a *App) syncCounts() {
	for _, v := range a.views {
		v.Status.Sessions = len(a.views)
	}
}

// inspectorModalOpen reports whether the Inspector should render and handle
// input as a centered modal overlay (below inspectorMinWidth, down to
// inspectorModalMinWidth). Modal mode is only entered on explicit operator
// request (never on resize), and a blocking approval card or overlay outranks it.
func (a *App) inspectorModalOpen() bool {
	if a.mode != ModeSession || a.overlay != nil {
		return false
	}
	v := a.Current()
	if v == nil || v.Inspector == nil || !v.Inspector.Open || !v.Inspector.modal || v.activeCard() != nil {
		return false
	}
	return a.width >= inspectorModalMinWidth && a.width < inspectorMinWidth
}

// toggleInspector opens or closes the active session's Inspector, falling back
// to a modal overlay below inspectorMinWidth and refusing terminals narrower
// than inspectorModalMinWidth with a StatusWarn notice, so the notice never
// claims an Inspector that nothing draws.
func (a *App) toggleInspector() {
	v := a.Current()
	if v == nil || v.Inspector == nil {
		return
	}
	if a.width > 0 && a.width < inspectorMinWidth {
		a.setInspector(!(v.Inspector.Open && v.Inspector.modal))
		return
	}
	a.setInspector(!v.Inspector.Open)
}

// setInspector explicitly opens or closes the active session's Inspector
// idempotently while enforcing the same width and modal rules as toggleInspector.
func (a *App) setInspector(open bool) {
	v := a.Current()
	if v == nil || v.Inspector == nil {
		return
	}
	if !open {
		if v.Inspector.Open {
			v.Inspector.Open = false
			v.Inspector.modal = false
			v.Inspector.scroll = 0
			v.Inspector.followThink = true
		}
		if v.Focus == CtxInspector {
			v.Focus = CtxPrompt
		}
		a.emitNotice(TopicInspectorToggle, "inspector closed", StatusInfo)
		return
	}
	if a.width > 0 && a.width < inspectorMinWidth {
		if a.width < inspectorModalMinWidth {
			a.emitNotice(TopicDiagnostic, "terminal too narrow for inspector (need >= "+itoa(inspectorModalMinWidth)+" cols)", StatusWarn)
			return
		}
		if !v.Inspector.Open || !v.Inspector.modal {
			v.Inspector.Open = true
			v.Inspector.modal = true
			v.Inspector.scroll = 0
			v.Inspector.followThink = true
		}
		v.Focus = CtxInspector
		a.emitNotice(TopicInspectorToggle, "inspector modal open", StatusInfo)
		return
	}
	if !v.Inspector.Open {
		v.Inspector.Toggle()
	}
	v.Inspector.modal = false
	a.emitNotice(TopicInspectorToggle, "inspector open", StatusInfo)
}

// Context is where keys are currently being resolved.
func (a *App) Context() Context {
	if a.overlay != nil && a.overlay.Kind != OverlayComplete {
		return CtxOverlay
	}
	if v := a.Current(); v != nil && v.activeCard() != nil && a.mode == ModeSession {
		return CtxApproval
	}
	if a.overlay != nil {
		return CtxOverlay
	}
	if a.mode == ModeDashboard {
		return CtxDashboard
	}
	if a.inspectorModalOpen() {
		return CtxInspector
	}
	if v := a.Current(); v != nil {
		return v.Focus
	}
	return CtxGlobal
}

// textTarget is the editor that should receive printable characters, or nil.
func (a *App) textTarget() *Prompt {
	if a.overlay != nil {
		if q := a.overlay.Query(); q != nil {
			return q
		}
		// The inline completer has no editor of its own: it is anchored to the
		// composer and filters what is already being typed there, so keys keep
		// going to the composer underneath it. Every other overlay swallows
		// them.
		if a.overlay.Kind != OverlayComplete {
			return nil
		}
	}
	if a.inspectorModalOpen() {
		return nil
	}
	v := a.Current()
	if v == nil {
		return nil
	}
	if card := v.activeCard(); card != nil {
		return card.Prompt()
	}
	if a.mode == ModeSession && v.Focus == CtxPrompt {
		return v.Prompt
	}
	return nil
}

// Dispatch folds an action into state and returns the effects to run.
func (a *App) Dispatch(act Action) []Effect {
	switch act.(type) {
	case ActionKey, ActionRune, ActionPaste, ActionPasteImage, ActionClick, ActionScroll:
		if a.consumeAfterWithdrawal(act) {
			return nil
		}
		a.noteOverlayInput()
		// The operator is here, so how the last turn of the session in front
		// of them ended is no longer news for the tab to carry.
		if v := a.Current(); v != nil {
			v.outcome = outcomeNone
		}
		// Input on the empty screen nudges the mark. Not while an overlay is
		// open: the operator is then typing into the overlay, which is drawn
		// over the mark, and a glint behind it would be motion with no reader.
		if len(a.views) == 0 && a.overlay == nil && logo.NudgeDue(a.tick, a.nudgeAt) {
			a.nudgeAt = a.tick
		}
	}
	switch t := act.(type) {
	case ActionTick:
		// Decided before the tick mutates anything, so the tick that clears a
		// notice still counts: the frame has to lose it.
		a.tickMoved = a.animating()
		// A card whose caller has gone is retired here, on the update path, in
		// every session and not only the one on screen.
		now := a.clock()
		for _, v := range a.views {
			v.retireWithdrawn()
			if v.scheduledState == "pending" && !v.scheduledUntil.IsZero() {
				rem := int(v.scheduledUntil.Sub(now).Seconds())
				if rem < 0 {
					rem = 0
				}
				if v.Status.NextScheduleIn != rem {
					v.Status.NextScheduleIn = rem
					a.tickMoved = true
				}
			}
		}
		a.tick++
		if fv := a.overlay.FileView(); fv != nil {
			if fv.TickDrag() {
				a.tickMoved = true
			}
		} else if v := a.Current(); v != nil && a.inspectorModalOpen() {
			if v.Inspector.TickDrag() {
				a.tickMoved = true
			}
		} else if v != nil && a.overlay == nil && a.mode == ModeSession {
			if card := v.Approval(); card != nil {
				if card.TickDrag() {
					a.tickMoved = true
				}
			} else if v.Inspector != nil && v.Inspector.TickDrag() {
				a.tickMoved = true
			} else if v.Scroll.TickDrag() {
				a.tickMoved = true
			}
		}
		if a.launchSplashUntil > 0 && !a.holdingLaunchSplash() {
			if a.flushDeferredLaunch() {
				a.tickMoved = true
			}
		}
		if a.fxOn() {
			if tip := a.tick / 50; tip != (a.tick-1)/50 {
				// The composer's placeholder tip rotates every fifty ticks.
				if v := a.Current(); v != nil && v.Prompt.Empty() {
					a.tickMoved = true
				}
			}
		}
		if a.notice != "" && a.clock().Sub(a.noticeAt) > 6*time.Second {
			a.notice = ""
		}
		// Sample the throughput series the status row sparklines. The delta
		// over all sessions is deliberate: the question the strip answers is
		// "is anything producing", not which session is.
		total := 0
		for _, v := range a.views {
			total += v.Status.OutputTokens
		}
		delta := total - a.lastOut
		if delta < 0 {
			delta = 0
		}
		a.series.Push(float64(delta))
		a.lastOut = total
		return nil

	case ActionResize:
		a.width, a.height = t.W, t.H
		if a.launchSplashUntil > 0 && !a.holdingLaunchSplash() {
			a.flushDeferredLaunch()
		}
		// A card's subject is laid out at a width. At the new one the end of a
		// long command may be off screen, so nothing painted before counts.
		// Focus on the side-by-side drawer is released when the terminal
		// narrows below it, so a resize never strands keys on a pane that is no
		// longer drawn.
		for _, v := range a.views {
			if card := v.activeCard(); card != nil {
				card.subjectEndPainted = false
			}
			if v.Inspector != nil && t.W >= inspectorMinWidth && v.Inspector.modal {
				v.Inspector.modal = false
			}
			if t.W < inspectorMinWidth && v.Focus == CtxInspector {
				if v.Inspector == nil || !v.Inspector.modal || t.W < inspectorModalMinWidth {
					v.Focus = CtxPrompt
				}
			}
		}
		return nil

	case ActionEvent:
		if v := a.viewByID(t.SessionID); v != nil {
			v.Apply(t.Event)
			return nil
		}
		if a.closed[t.SessionID] {
			return nil
		}
		a.hold(t.SessionID, t.Event)
		return nil

	case ActionSessionAdded:
		if a.holdingLaunchSplash() && len(a.views) == 0 && a.deferredLaunch == nil {
			added := t
			a.deferredLaunch = &added
			return nil
		}
		if a.deferredLaunch != nil {
			a.flushDeferredLaunch()
		}
		v := a.AddSession(t.ID, t.Title)
		a.release(v)
		return nil

	case actionRemoveSession:
		if a.deferredLaunch != nil && a.deferredLaunch.ID == t.ID {
			a.deferredLaunch = nil
		}
		return a.removeSession(t.ID)

	case actionSessionCloseFailed:
		msg := "could not close session: turn is still running; lease remains held"
		if t.Err != nil && t.Err.Error() != "" {
			msg = t.Err.Error()
		}
		a.setNotice(msg, StatusBlock)
		if v := a.viewByID(t.SessionID); v != nil {
			v.SetLifecycle(SessionActive)
			if v.Status.Busy {
				v.Status.BusyLabel = "cancelling"
			}
			v.Apply(ui.Event{Kind: ui.KindError, At: a.clock().UTC(), Text: msg})
		}
		return nil

	case ActionTurnStarted:
		if v := a.viewByID(t.SessionID); v != nil && !v.Closing() {
			v.suggestedCount = 0
			v.BeginTurnUsage()
			v.SetBusy(true, "working")
			v.SetQueuePaused(false)
		}
		return nil

	case ActionLiveUsage:
		if v := a.viewByID(t.SessionID); v != nil {
			v.ApplyLiveUsage(t.InputTokens, t.OutputTokens)
		}
		return nil

	case ActionToolArguments:
		if v := a.viewByID(t.SessionID); v != nil {
			v.applyToolArguments(t.At, t.Tool)
		}
		return nil

	case ActionTurnEnded:
		return a.turnEnded(t)

	case ActionApprovalRequest:
		return a.approvalRequested(t)

	case ActionDaemonSync:
		a.applyDaemonSync(t)
		return nil

	case ActionNotice:
		a.setNotice(t.Text, t.Status)
		// A notice with no session — a captured stderr line, a failure to start
		// a session — still belongs in a transcript, or it survives only as a
		// message that fades off the shortcut bar.
		v := a.viewByID(t.SessionID)
		if v == nil {
			v = a.Current()
		}
		if v != nil {
			kind := ui.KindNotice
			if t.Status == StatusBlock {
				kind = ui.KindError
			}
			v.Apply(ui.Event{Kind: kind, At: a.clock().UTC(), Text: t.Text})
		} else if a.deferredLaunch != nil && (t.SessionID == "" || t.SessionID == a.deferredLaunch.ID) {
			kind := ui.KindNotice
			if t.Status == StatusBlock {
				kind = ui.KindError
			}
			a.hold(a.deferredLaunch.ID, ui.Event{Kind: kind, At: a.clock().UTC(), Text: t.Text})
		}
		return nil

	case ActionCopyResult:
		msg, status := formatCopyResultNotice(t)
		a.setNotice(msg, status)
		return nil

	case ActionPaste:
		if a.approvalInert() {
			return nil
		}
		if p := a.textTarget(); p != nil {
			if v := a.Current(); v != nil && p == v.Prompt {
				if chip := p.InsertPaste(t.Text); chip != "" {
					a.emitNotice(TopicPaste, "pasted "+itoa(len(t.Text))+" chars (Ctrl+O expands) "+chip, StatusInfo)
				}
			} else {
				clean, _ := sanitizePasteText(t.Text)
				p.InsertString(clean)
			}
			if a.overlay != nil && a.overlay.Kind == OverlayFileView {
				if fv := a.overlay.FileView(); fv != nil && fv.mode == fileViewSearch {
					fv.UpdateSearch(p.Value())
				}
			} else if a.overlay != nil && a.overlay.Searchable {
				a.overlay.Refilter()
			} else {
				a.refreshCompletion()
			}
		}
		return nil

	case ActionPasteImage:
		if a.approvalInert() {
			return nil
		}
		if v := a.Current(); v != nil && v.Focus == CtxPrompt && v.Approval() == nil {
			chip, err := v.Prompt.InsertImage(t.Image)
			if err != nil {
				a.setNotice("cannot attach image: "+err.Error(), StatusWarn)
				return nil
			}
			a.emitNotice(TopicPaste, "attached "+chip, StatusInfo)
			a.refreshCompletion()
		}
		return nil

	case ActionRune:
		if a.approvalInert() {
			if len(t.Runes) == 1 && t.Runes[0] >= '1' && t.Runes[0] <= '9' {
				if v := a.Current(); v != nil && v.Approval() != nil && v.Approval().ControlsClipped() {
					a.setNotice(approvalClippedNotice, StatusWarn)
				}
			}
			return nil
		}
		return a.rune(t)

	case ActionKey:
		if !a.keyIsLive(t.Binding) && a.approvalInert() {
			if t.Binding == "enter" {
				if v := a.Current(); v != nil && v.Approval() != nil && v.Approval().ControlsClipped() {
					a.setNotice(approvalClippedNotice, StatusWarn)
				}
			}
			return nil
		}
		return a.key(t.Binding)

	case ActionScroll:
		return a.scroll(t)

	case ActionClick:
		return a.click(t)

	case ActionMotion:
		return a.motion(t)

	case ActionRelease:
		// Whatever drag the press began ends here.
		a.dragBar = false
		if t.Button == 1 {
			if fv := a.overlay.FileView(); fv != nil && fv.Dragging() {
				return a.copySelectionEffect(fv.EndDrag())
			}
			if v := a.Current(); v != nil {
				if card := v.Approval(); card != nil && card.Dragging() {
					return a.copySelectionEffect(card.EndDrag())
				}
				if v.Inspector != nil && v.Inspector.Dragging() {
					return a.copySelectionEffect(v.Inspector.EndDrag())
				}
				return a.copySelectionEffect(v.Scroll.EndDrag())
			}
		}
		return nil
	}
	return nil
}

func (a *App) copySelectionEffect(text string) []Effect {
	if text == "" {
		return nil
	}
	lines := strings.Count(text, "\n") + 1
	unit := "line"
	if lines != 1 {
		unit = "lines"
	}
	return []Effect{EffectCopy{Text: text, Label: itoa(lines) + " " + unit}}
}

// noticeNothingToCopy says that the selected row has no text, so the clipboard
// is not taken for the row's. A command that printed nothing can still be copied
// itself, from the command list.
func (a *App) noticeNothingToCopy(v *AgentView) {
	if e := v.Scroll.Selected(); e != nil && e.call != nil && toolCommand(e.call.Event) != "" {
		a.setNotice("no output to copy · Alt+X lists the command", StatusWarn)
		return
	}
	a.setNotice("nothing to copy here · Y for the copy menu", StatusWarn)
}

// approvalInert reports whether an approval card owns the keyboard and has not
// yet earned input, consuming the input's place in the gate when it has not.
// The caller drops the input when it returns true.
func (a *App) approvalInert() bool {
	if a.Context() != CtxApproval {
		return false
	}
	card := a.Current().Approval()
	if card == nil {
		return false
	}
	return !card.admit()
}

// consumeAfterWithdrawal retires any card whose caller has gone and, when that
// happened since the last frame, swallows the input with a notice. The keystroke
// was aimed at the card that went; applied to the composer it would submit or
// type into a draft, and applied to the card behind it would answer a question
// nobody has read. Quitting and cancelling the turn are not answers and still go
// through.
func (a *App) consumeAfterWithdrawal(act Action) bool {
	v := a.Current()
	if v == nil || a.overlay != nil || a.mode != ModeSession {
		return false
	}
	v.retireWithdrawn()
	if !v.retiredSincePaint {
		return false
	}
	if k, ok := act.(ActionKey); ok {
		switch resolve(k.Binding, CtxApproval) {
		case CmdQuit, CmdCancel:
			return false
		}
	}
	a.setNotice("the approval was withdrawn; key ignored", StatusWarn)
	return true
}

// keyIsLive reports whether a key acts on a card before the card admits input.
// Esc is live only on a card the operator has been looking at: one promoted after
// another was retired may be answered by a stray keystroke aimed at its
// predecessor, so it is gated like every other answer.
func (a *App) keyIsLive(binding string) bool {
	if !approvalAlwaysLive(binding) {
		return false
	}
	if binding == "esc" {
		if v := a.Current(); v != nil {
			if card := v.activeCard(); card != nil && card.guarded && !card.fallbackShown && !card.controlsClipped {
				return false
			}
		}
	}
	return true
}

// approvalAlwaysLive names the keys that act on a card before it admits input.
// Quitting is not an answer, cancelling the turn only ever refuses (a turn
// stopped early costs the operator a retry), and escape only ever refuses: a
// refusal issued early costs a retry, while an allow issued early is the harm
// the gate exists to prevent. Everything else, Enter included, waits.
func approvalAlwaysLive(binding string) bool {
	if binding == "esc" {
		return true
	}
	switch resolve(binding, CtxApproval) {
	case CmdQuit, CmdCancel, CmdPageUp, CmdPageDown:
		// Paging only moves the window over a long subject; it answers nothing.
		return true
	}
	return false
}

// noteOverlayInput treats input an overlay consumes as the operator being away
// from the card behind it. The card is painted and the clock runs while a
// palette is open over it, but the operator is reading the palette, not the
// card: without this, Esc to close the palette followed by Enter would land on
// a card nobody has looked at, and an already armed card would take it.
func (a *App) noteOverlayInput() {
	if a.overlay == nil || a.overlay.Kind == OverlayComplete {
		return
	}
	if v := a.Current(); v != nil {
		if card := v.Approval(); card != nil {
			card.leave()
		}
	}
}

func (a *App) turnEnded(t ActionTurnEnded) []Effect {
	v := a.viewByID(t.SessionID)
	if v == nil {
		return nil
	}
	closing := v.Closing()
	v.EndTurnUsage()
	if !closing {
		v.SetBusy(false, "")
	} else if v.Scroll != nil {
		v.Scroll.settleLast()
	}
	v.applyHeld()
	switch {
	case t.Err != nil:
		v.outcome = outcomeFailed
		v.Apply(ui.Event{Kind: ui.KindError, At: a.clock().UTC(), Text: t.Err.Error()})
		var refused *InputRefusedError
		if errors.As(t.Err, &refused) {
			v.restoreInput(refused)
		}
		var te *transport.Error
		if errors.As(t.Err, &te) {
			if ra := te.RetryAfter(); ra > transport.DefaultMaxRetryAfter {
				dur := formatCountdownShort(ra)
				msg := "rate limit exceeds 60s inline retry ceiling (reset in " + dur + ") — run /schedule " + dur + " continue to resume automatically via daemon"
				v.Apply(ui.Event{Kind: ui.KindNotice, At: a.clock().UTC(), Text: msg})
				a.setNotice(msg, StatusWarn)
			}
		}
	case t.Canceled:
		v.outcome = outcomeCanceled
		v.Apply(ui.Event{Kind: ui.KindNotice, At: a.clock().UTC(), Text: "turn cancelled"})
	default:
		v.outcome = outcomeDone
		v.suggestedCount = len(suggestionItems(latestAnswer(v)))
		v.SetQueuePaused(false)
		// A follow-up typed during the turn goes now. It is sent rather than
		// silently dropped, and it is sent one at a time so a queue of three does
		// not start three concurrent turns on one session.
		if next, imgs, ok := v.DequeueContent(); ok && !closing {
			return []Effect{EffectSubmit{SessionID: v.ID, Text: next, Images: NewImageList(imgs)}}
		}
		return nil
	}
	if closing {
		return nil
	}
	if len(v.queued) > 0 {
		v.SetQueuePaused(true)
		a.emitNoticeFor(v, TopicQueuePaused, "queue paused ("+itoa(len(v.queued))+" waiting) — /queue send, /queue edit, or /queue clear", StatusWarn)
	}
	return nil
}

func (a *App) applyDaemonSync(t ActionDaemonSync) {
	a.daemonSessions = append([]DaemonSessionSummary(nil), t.Sessions...)
	a.daemonParkedApprovals = t.ParkedApprovals

	byView := make(map[string]DaemonSessionSummary, len(t.Sessions))
	activeCount := 0
	var earliest time.Time
	for _, s := range t.Sessions {
		a.announceScheduleEnd(s)
		if scheduleActive(s.Status) {
			activeCount++
		}
		if s.Status == "pending" && !s.RunAt.IsZero() && (earliest.IsZero() || s.RunAt.Before(earliest)) {
			earliest = s.RunAt
		}
		if s.ViewID != "" {
			if prev, ok := byView[s.ViewID]; !ok || daemonStatusPriority(s.Status) > daemonStatusPriority(prev.Status) {
				byView[s.ViewID] = s
			}
		}
	}

	now := a.clock()
	for _, v := range a.views {
		v.Status.ScheduledCount = activeCount
		v.Status.DaemonParkedApprovals = t.ParkedApprovals
		v.Status.DaemonDown = t.DaemonDown && activeCount > 0
		if v.Status.DaemonDown {
			// No countdown and no "running": nothing is there to do either.
			v.SetScheduled("", time.Time{})
			continue
		}
		if ds, ok := byView[v.ID]; ok && scheduleActive(ds.Status) {
			v.SetScheduled(ds.Status, ds.RunAt)
		} else {
			v.SetScheduled("", time.Time{})
			if !earliest.IsZero() {
				rem := int(earliest.Sub(now).Seconds())
				if rem < 0 {
					rem = 0
				}
				v.Status.NextScheduleIn = rem
			}
		}
	}
}

func scheduleActive(status string) bool {
	return status == "pending" || status == "running" || status == "approval_waiting"
}

// announceScheduleEnd says that a wake-up failed or finished, once, and only
// for one seen active first: a failure from an earlier day is not news at every
// start. A cancellation is the operator's own act and is not announced.
func (a *App) announceScheduleEnd(s DaemonSessionSummary) {
	if scheduleActive(s.Status) {
		if a.activeSchedules == nil {
			a.activeSchedules = map[string]bool{}
		}
		a.activeSchedules[s.ScheduleID] = true
		return
	}
	if !a.activeSchedules[s.ScheduleID] {
		return
	}
	delete(a.activeSchedules, s.ScheduleID)

	what := "scheduled wake-up"
	if p := flatLine(s.Prompt); p != "" {
		what += " \"" + render.TruncateWidth(p, 60, "…") + "\""
	}
	v := a.viewByID(s.ViewID)
	own := v != nil
	if !own {
		what += " of session " + render.TruncateWidth(s.SessionID, 12, "")
		v = a.Current()
	}
	var text string
	kind := StatusInfo
	switch s.Status {
	case "failed":
		text, kind = what+" failed", StatusBlock
		if why := flatLine(s.LastError); why != "" {
			text += ": " + why
		}
	case "completed":
		text = what + " finished; "
		if s.ViewID != "" {
			text += "its turn is loaded with your next prompt"
		} else {
			text += "/sessions opens it"
		}
	default:
		return
	}
	a.setNotice(text, kind)
	if v != nil {
		v.note(ui.Event{Kind: ui.KindNotice, At: a.clock().UTC(), Text: text}, own)
	}
}

// flatLine puts text that may span lines on one, for a notice or a list row.
func flatLine(text string) string { return strings.Join(strings.Fields(text), " ") }

func daemonStatusPriority(status string) int {
	switch status {
	case "approval_waiting":
		return 4
	case "running":
		return 3
	case "pending":
		return 2
	case "failed":
		return 1
	default:
		return 0
	}
}

func (a *App) approvalRequested(t ActionApprovalRequest) []Effect {
	v := a.viewByID(t.SessionID)
	if v == nil {
		// No view owns this request. Refusing is the only safe answer: an
		// approval nobody can see must not be granted by absence.
		// One the daemon holds is not refused either: it stays parked.
		if t.Unanswered != nil {
			return []Effect{EffectLeaveParked{Unanswered: t.Unanswered}}
		}
		return []Effect{denyEffect(t.Reply, "no session is attached to put this to an operator")}
	}
	if v.Closing() {
		if t.Unanswered != nil {
			return []Effect{EffectLeaveParked{Unanswered: t.Unanswered}}
		}
		return []Effect{denyEffect(t.Reply, "session is closing")}
	}
	card := NewApprovalCard(t.Request, t.Reply)
	card.done = t.Done
	card.unanswered = t.Unanswered
	card.clock = a.clock
	card.arrived = a.clock()
	v.PushApproval(card)
	if a.overlay != nil && a.overlay.Kind == OverlayComplete && a.Current() == v {
		a.overlay = nil
	}
	v.Apply(ui.Event{
		Kind: ui.KindApproval, At: a.clock().UTC(),
		Text: t.Request.Reason, Rule: t.Request.Rule, Severity: t.Request.Severity,
		Path: t.Request.Path, Subject: t.Request.Subject, TaskID: t.Request.TaskID,
		Grantable: t.Request.Grantable, ApprovalID: t.Request.ID,
	})
	// A blocked session pulls attention to itself, but never by hijacking the
	// screen: if the operator is reading another session, the dashboard's
	// blocked count and this session's chip say so, and they move when they
	// choose to.
	if a.mode == ModeSession && a.Current() != nil && a.Current().ID != t.SessionID {
		a.setNotice("session "+v.Title+" is blocked on an approval", StatusWarn)
	}
	return nil
}

// denyEffect builds a refusal.
//
// Every path that cannot put a request to a human ends here rather than
// defaulting to allow. An approval nobody could see must not be granted by
// absence — that is the one failure mode this seam is not allowed to have.
func denyEffect(reply chan ui.Decision, why string) Effect {
	return EffectDecide{Reply: reply, Decision: ui.Decision{Allow: false, Reason: why}}
}

// accept is Enter in whatever currently owns it.
func (a *App) accept() []Effect {
	if a.overlay != nil {
		if a.overlay.Kind == OverlayComplete {
			if v := a.Current(); v != nil && v.Approval() != nil {
				a.overlay = nil
				return nil
			}
			o := a.overlay
			item, ok := o.Selected()
			if o.Trigger.Kind == '/' {
				// Close the dropdown and send what was typed as typed: with no
				// command named, runCommand says so rather than running a row the
				// filter merely ranked first.
				if item, ok = o.EnterChoice(); !ok {
					if strings.TrimSpace(o.Trigger.Query) == "" {
						// Nothing typed and nothing picked: there is no command to
						// run and nothing to send, so the list stays to pick from.
						return nil
					}
					if m := o.PrefixMatches(); len(m) > 1 {
						names := make([]string, len(m))
						for i, it := range m {
							names[i] = "/" + it.Value
						}
						a.setNotice("/"+o.Trigger.Query+" could be "+strings.Join(names, ", ")+
							" — type more, or pick one with ↑/↓", StatusInfo)
						return nil
					}
					a.overlay = nil
					return a.forceSubmit()
				}
			}
			if ok {
				if v := a.Current(); v != nil {
					if o.Trigger.Kind == '@' && ui.HasImageExtension(item.Value) {
						path := item.Value
						if !filepath.IsAbs(path) && a.Theme.WorkspaceRoot != "" {
							path = filepath.Join(a.Theme.WorkspaceRoot, path)
						}
						if att, err := a.loadImage(path); err == nil {
							att.Source = item.Value
							v.Prompt.RemoveTrigger(o.Trigger)
							if chip, insErr := v.Prompt.InsertImage(att); insErr != nil {
								a.setNotice("cannot attach image: "+insErr.Error(), StatusWarn)
							} else {
								a.emitNotice(TopicPaste, "attached "+chip, StatusInfo)
							}
						} else {
							a.setNotice("cannot attach "+item.Value+": "+err.Error(), StatusWarn)
							v.Prompt.ApplyCompletion(o.Trigger, item.Value)
						}
					} else {
						v.Prompt.ApplyCompletion(o.Trigger, item.Value)
					}
				}
			}
			a.overlay = nil
			if o.Trigger.Kind == triggerFileArg && ok {
				return a.forceSubmit()
			}
			if o.Trigger.Kind != '/' || !ok {
				return nil
			}
			if a.requiresArgs(item.Value) {
				// Completed into the composer and left there: a command with a
				// required argument cannot run without one. A command whose
				// arguments are all optional runs, so Enter is not charged twice.
				// '/flags --all' stays reachable by Tab, which completes without
				// running, and by the palette, which arms every command that has
				// a usage.
				spec, _ := a.commandSpec(item.Value)
				a.setNotice("/"+item.Value+" "+spec.Args+" — enter sends it", StatusInfo)
				return nil
			}
			return a.forceSubmit()
		}
		return a.acceptOverlay()
	}
	if a.mode == ModeDashboard {
		if len(a.views) > 0 {
			a.showSession(a.dashboard.Selected())
		}
		return nil
	}
	if v := a.Current(); v != nil && v.Approval() != nil {
		return a.acceptApproval()
	}
	return a.submit()
}

// dismiss is Escape, resolved against whatever is on top.
func (a *App) dismiss() []Effect {
	if a.overlay != nil {
		if a.overlay.Kind == OverlayFileView {
			if fv := a.overlay.FileView(); fv != nil && fv.mode != fileViewNormal {
				fv.CancelPrompt()
				return nil
			}
		}
		a.overlay = nil
		return nil
	}
	v := a.Current()
	if v != nil && a.inspectorModalOpen() {
		v.Inspector.Open = false
		v.Inspector.modal = false
		if v.Focus == CtxInspector {
			v.Focus = CtxPrompt
		}
		return nil
	}
	if v != nil && v.Approval() != nil {
		card := v.Approval()
		decision, done := card.Back()
		if card.withdrawn() {
			v.retireWithdrawn()
			return nil
		}
		if !done {
			return nil
		}
		v.PopApproval()
		v.Apply(ui.Event{
			Kind: ui.KindApprovalDone, At: a.clock().UTC(),
			ApprovalID: card.Request.ID, Rule: card.Request.Rule,
			Path: card.Request.Path, Subject: card.Request.Subject, Text: decisionText(decision),
		})
		return []Effect{EffectDecide{Reply: card.Reply, Decision: decision}}
	}
	if a.mode == ModeDashboard {
		a.mode = ModeSession
		return nil
	}
	if v != nil && (v.Focus == CtxScrollback || v.Focus == CtxInspector) {
		v.Focus = CtxPrompt
		v.Scroll.SelectNone()
		v.Scroll.ClearSelection()
		return nil
	}
	return a.cancel()
}

// targetView returns the dashboard-highlighted session when in dashboard mode,
// or the currently active session otherwise.
func (a *App) targetView() *AgentView {
	if a.mode == ModeDashboard && len(a.views) > 0 {
		idx := a.dashboard.Selected()
		if idx >= 0 && idx < len(a.views) {
			return a.views[idx]
		}
		return nil
	}
	return a.Current()
}

// cancel stops a running turn, escalates a stalled cancellation to force-stop,
// or clears the draft when nothing runs in session mode.
func (a *App) cancel() []Effect {
	v := a.targetView()
	if v == nil {
		return nil
	}
	if v.Closing() {
		a.setNotice("session is already closing", StatusInfo)
		return nil
	}
	if v.Status.Busy {
		if v.Status.BusyLabel == "cancelling" {
			v.SetBusy(false, "")
			v.outcome = outcomeNone
			v.forceStopped = true
			v.applyHeld()
			v.Apply(ui.Event{
				Kind: ui.KindNotice,
				At:   a.clock().UTC(),
				Text: "turn force-stopped after cancellation stalled",
			})
			a.setNotice("turn force-stopped — session is now idle", StatusWarn)
			return []Effect{EffectForceStop{SessionID: v.ID}}
		}
		v.Status.BusyLabel = "cancelling"
		a.setNotice("cancelling — press ctrl+c again to force-stop (draft kept)", StatusWarn)
		return []Effect{EffectCancel{SessionID: v.ID}}
	}
	if a.mode == ModeDashboard {
		return nil
	}
	return a.clearDraft()
}

func (a *App) clearQueue() []Effect {
	v := a.targetView()
	if v == nil {
		return nil
	}
	n := v.ClearQueue()
	if n == 0 {
		a.setNotice("no queued prompts to clear", StatusInfo)
		return nil
	}
	unit := "prompt"
	if n != 1 {
		unit = "prompts"
	}
	a.setNotice("cleared "+itoa(n)+" queued "+unit, StatusInfo)
	return nil
}

func (a *App) clearDraft() []Effect {
	v := a.Current()
	if v == nil {
		return nil
	}
	if v.Prompt.Empty() {
		return nil
	}
	// Discarding typed text on one keystroke loses work. The second press
	// inside the window confirms it.
	if v.EscapePressed(DoublePress) {
		v.Prompt.Clear()
		a.overlay = nil
		return nil
	}
	a.setNotice("press again to clear the draft", StatusInfo)
	return nil
}

func (a *App) quitCommand() []Effect {
	for _, v := range a.views {
		if v.Status.Busy {
			return a.requestQuit()
		}
	}
	a.quit = true
	return []Effect{EffectQuit{}}
}

func (a *App) requestQuit() []Effect {
	busy := 0
	for _, v := range a.views {
		if v.Status.Busy {
			busy++
		}
	}
	if !a.quitArmed.IsZero() && a.clock().Sub(a.quitArmed) < 2*time.Second {
		a.quit = true
		return []Effect{EffectQuit{}}
	}
	a.quitArmed = a.clock()
	if busy > 0 {
		a.setNotice("press again to quit — "+itoa(busy)+" turn(s) still running", StatusWarn)
	} else {
		a.setNotice("press again to quit", StatusInfo)
	}
	return nil
}

func (a *App) closeSelected() []Effect {
	if a.mode != ModeDashboard || len(a.views) == 0 {
		return nil
	}
	v := a.views[a.dashboard.Selected()]
	if v.Closing() {
		a.setNotice("session is already closing", StatusInfo)
		return nil
	}
	v.SetLifecycle(SessionClosing)
	v.SetBusy(true, "closing")
	v.ClearQueue()
	effects := v.DenyAllApprovals("session is closing")
	a.setNotice("closing session "+v.Title+"…", StatusWarn)
	effects = append(effects, EffectCloseSession{SessionID: v.ID})
	return effects
}

// RemoveSession drops a session from the view after the host released it.
func (a *App) RemoveSession(id string) {
	for _, eff := range a.removeSession(id) {
		if d, ok := eff.(EffectDecide); ok && d.Reply != nil {
			select {
			case d.Reply <- d.Decision:
			default:
			}
		}
		if p, ok := eff.(EffectLeaveParked); ok && p.Unanswered != nil {
			select {
			case p.Unanswered <- struct{}{}:
			default:
			}
		}
	}
}

// removeSession drops the view and returns a refusal for every approval card
// it still held, so no caller blocked on one is left waiting — or granted
// permission by the view's absence. A daemon's request goes back to it unanswered.
func (a *App) removeSession(id string) []Effect {
	if id != "" {
		delete(a.pending, id)
		delete(a.dropped, id)
		if a.closed == nil {
			a.closed = map[string]bool{}
		}
		a.closed[id] = true
	}
	for i, v := range a.views {
		if v.ID != id {
			continue
		}
		effects := v.DenyAllApprovals("session closed")
		if i == a.active {
			a.leaveCurrent()
		}
		a.views = append(a.views[:i], a.views[i+1:]...)
		if len(a.views) == 0 {
			a.emptyAt = a.tick
		}
		switch {
		case i < a.active:
			// The index named the view that was on screen; the splice moved
			// it down one, and the screen must keep showing the same view.
			a.setActive(a.active - 1)
		case a.active >= len(a.views):
			a.setActive(len(a.views) - 1)
		}
		if next := a.Current(); next != nil {
			for _, n := range v.held {
				if !n.own {
					next.note(n.event, false)
				}
			}
		}
		a.dashboard.Clamp(len(a.views))
		a.dashboard.Invalidate()
		a.syncCounts()
		return effects
	}
	return nil
}

func (a *App) submit() []Effect {
	v := a.Current()
	if v == nil {
		return nil
	}
	if v.Prompt.Multiline {
		v.Prompt.Insert('\n')
		return nil
	}
	return a.forceSubmit()
}

func (a *App) forceSubmit() []Effect {
	v := a.Current()
	if v == nil {
		return nil
	}
	if v.Closing() {
		a.setNotice("session is closing", StatusWarn)
		return nil
	}
	if draft := strings.TrimSpace(v.Prompt.Value()); a.Host != nil && strings.HasPrefix(draft, "/") {
		// A name that runs nothing stays in the composer to be corrected: the
		// refusal is a hint that fades, and clearing the text with it left
		// nothing to say what was typed.
		if name, _, _ := strings.Cut(strings.TrimPrefix(draft, "/"), " "); !a.knownCommand(name) {
			a.setNotice("no command /"+name+" — ctrl+p to list", StatusWarn)
			return nil
		}
	}
	text, images := v.Prompt.SubmitContent()
	if text == "" && len(images) == 0 {
		return nil
	}
	if strings.HasPrefix(text, "/") && len(images) == 0 {
		name, args, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
		return a.runCommand(name, args)
	}
	if v.Status.Busy {
		// Queued rather than started. Two concurrent turns on one session would
		// interleave their writes into one session log, and the log is the only
		// thing the model's history is projected from.
		v.QueueContent(text, images)
		a.emitNotice(TopicQueueStatus, "queued — sends when this turn ends", StatusInfo)
		return nil
	}
	return []Effect{EffectSubmit{SessionID: v.ID, Text: text, Images: NewImageList(images)}}
}

// animating reports whether a frame drawn one tick later would differ from
// the one on screen for any reason but a tick: a running turn's spinner and
// sweep, an approval's pulse and waiting time, the dashboard's sweep and
// relative times, a notice counting down, the empty screen's rain.
func (a *App) animating() bool {
	if a.mode == ModeDashboard || a.notice != "" {
		return true
	}
	if fv := a.overlay.FileView(); fv != nil && fv.EdgeDragging() {
		return true
	}
	if len(a.views) == 0 {
		return a.fxOn() || a.deferredLaunch != nil
	}
	for _, v := range a.views {
		if v.Closing() || v.Status.Busy || v.Approval() != nil ||
			v.Scroll.EdgeDragging() ||
			(v.Inspector != nil && v.Inspector.EdgeDragging()) {
			return true
		}
	}
	return false
}

// TickMoved reports whether the last ActionTick changed what a frame shows.
// The runner repaints on a tick only then; an idle terminal otherwise
// repainted ten times a second to show the same cells.
func (a *App) TickMoved() bool { return a.tickMoved }

func (a *App) emitNotice(topic NoticeTopic, text string, kind StatusKind) {
	a.emitNoticeFor(a.Current(), topic, text, kind)
}

func (a *App) emitNoticeFor(target *AgentView, topic NoticeTopic, text string, kind StatusKind) {
	if a.shouldSuppressNotice(target, topic, kind) {
		return
	}
	a.setNotice(text, kind)
}

func (a *App) setNotice(text string, kind StatusKind) {
	a.notice, a.noticeAt, a.noticeKind = text, a.clock(), kind
}

// Notice is the transient message, for the runner's shortcut bar.
func (a *App) Notice() (string, StatusKind) { return a.notice, a.noticeKind }
