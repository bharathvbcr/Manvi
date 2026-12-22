package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/fx"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// padLabel renders a field label at this card's fixed label column, so the rows
// stay aligned when the subject row is "command" rather than "path".
func padLabel(label string) string {
	for len(label) < ui.SubjectLabelWidth {
		label += " "
	}
	return label
}

// subjectRowBudget is how many rows of a decision's subject the card shows
// before requiring the operator to scroll to the end before allowing.
const subjectRowBudget = 8

// maxCardBodyRows is the default maximum number of scrollable body rows
// ApprovalCard.Height requests before scrolling, keeping the transcript
// visible above the card. Expanded diffs may request up to maxExpandedBodyRows
// when terminal height allows (still clamped by AgentView.Draw).
const (
	maxCardBodyRows     = 10
	maxExpandedBodyRows = 16
)

// approvalClippedNotice is shown when an operator tries to confirm or pick an
// option while the card's active controls were not painted on the last frame.
const approvalClippedNotice = "controls clipped — resize terminal or press esc to deny"

// decisionLines lays a decision's subject out as styled rows: the label on the
// first row and the rest indented under it. It is the one painter of a subject
// for the approval card and the transcript, over the layout in ui.DecisionRows
// that the line renderer shares, so what an operator is shown does not depend
// on which face shows it.
func decisionLines(subject, text string, width int, label, body render.Style) []render.Line {
	return subjectLines(ui.DecisionRows(subject, text, width), label, body)
}

// subjectLines styles rows already laid out by ui.DecisionRows.
func subjectLines(rows []ui.SubjectRow, label, body render.Style) []render.Line {
	out := make([]render.Line, 0, len(rows))
	for _, row := range rows {
		out = append(out, render.Line{
			{Text: padLabel(row.Label), Style: label},
			{Text: row.Text, Style: body},
		})
	}
	return out
}

// defaultCardInner is the width a card's subject is first laid out at, before
// any frame has fixed the real one.
const defaultCardInner = 94

// ApprovalCard is the blocking permission prompt.
//
// It is modal, and it is the one place in this UI where that is not a matter of
// taste. This is the human-in-the-loop control: if the keys behind it stayed
// live, a queued keystroke could answer it, and an approval answered by
// accident is indistinguishable in the ledger from one answered on purpose.
//
// The card also refuses to offer an allow it cannot honour. A hard rule is
// shown with a single acknowledge option, because no authority clears it — an
// "allow" that is going to be refused downstream teaches an operator that the
// control is advisory.
type ApprovalCard struct {
	Request ui.Request
	Reply   chan ui.Decision

	// option indexes the choices.
	option int
	// stage is which half of the card is active.
	stage approvalStage
	// reason is the justification, required for an allow.
	reason *Prompt
	// arrived is when the request was raised, so the card can show how long a
	// turn has been blocked on a human.
	arrived time.Time
	// picked holds the ticked rows of a multi-select question. Nothing else
	// uses it: an allow/deny card and a single-select question both answer from
	// option alone.
	picked map[int]bool
	// diffExpanded reveals up to 40 diff preview lines instead of the default 8.
	diffExpanded bool

	// Index and Total track position in the pending approval queue.
	Index int
	Total int

	// clock reads the time for the activation gate; the app supplies its own
	// so a test can move it.
	clock func() time.Time
	// painted is whether the card has been drawn where the operator could see
	// it, and quietFrom is when the activation gate's quiet period began: the
	// first paint, pushed forward by every input the gate refuses. armed
	// latches once the gate lets an input through.
	painted   bool
	quietFrom time.Time
	armed     bool
	// returned is set when the operator left the session this card blocks after
	// having seen it. The quiet period cannot be trusted across that absence, so
	// leave closes the gate and the first input that reaches the card once it is
	// painted again is dropped, restarting the period. A card nobody has seen
	// takes the first-paint path instead.
	returned bool
	// wheelLive latches when the wheel's own quiet period has passed, so a run of
	// notches scrolls the highlight after the first. It is the wheel's alone: it
	// never lets a key through.
	wheelLive bool

	// cardRect is the whole card as last drawn, bodyRect is the scrollable body
	// viewport, and optionRows and reasonRect are its active controls, recorded
	// against screen coordinates so clicks and wheel events are tested against
	// what the operator is looking at rather than a recomputed layout.
	cardRect        render.Rect
	bodyRect        render.Rect
	optionRows      []render.Rect
	reasonRect      render.Rect
	controlsClipped bool
	// drawn records that Draw (or AgentView's short-terminal fallback) has laid
	// out this card at least once, so Accept/key shortcuts enforce painted
	// control rects without breaking unit tests that call Accept on an undrawn
	// card. fallbackShown records that the 1-row short-terminal fallback notice
	// was painted, so Esc remains live even on a guarded card.
	drawn         bool
	drawnStage    approvalStage
	fallbackShown bool

	// done is closed when the caller blocked on this card stops waiting, so the
	// card is withdrawn rather than left to take an answer nobody will read.
	done <-chan struct{}

	// Unified vertical body scroll state. bodyTop is the first visible row of
	// the card body; bodyViewH and bodyTotal record the last drawn viewport and
	// total body length for paging and wheel scrolling. subjectOverflow,
	// subjectHidden, and subjectEndPainted gate allowing a long subject:
	// subjectEndPainted is true only if the frame most recently painted showed
	// the subject's last row inside the visible body viewport.
	bodyTop           int
	bodyViewH         int
	bodyTotal         int
	bodyWidth         int
	bodyRows          []rowRef
	sel               TextSelection
	dragX             int
	dragY             int
	subjectOverflow   bool
	subjectHidden     bool
	subjectEndPainted bool

	// guarded marks a card promoted after another was retired. The operator's
	// keystroke was aimed at the card that went, so this one takes no answer,
	// Esc included, until it has been painted and the quiet period has passed.
	guarded bool
}

// withdrawn reports that the caller this card was raised for has stopped
// waiting.
func (c *ApprovalCard) withdrawn() bool {
	if c.done == nil {
		return false
	}
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// withdrawnText is what the transcript records for a card whose caller left.
const withdrawnText = "withdrawn: cancelled before an answer"

// SubjectUnread reports that the subject is longer than the card shows and its
// end has not yet been on screen. The allow option is not armed until it has.
func (c *ApprovalCard) SubjectUnread() bool {
	return c.subjectOverflow && !c.subjectEndPainted
}

// ScrollBody moves the card's scrollable body viewport by delta rows.
func (c *ApprovalCard) ScrollBody(delta int) {
	c.bodyTop += delta
	if c.bodyTotal > 0 {
		if maxTop := max(0, c.bodyTotal-c.bodyViewH); c.bodyTop > maxTop {
			c.bodyTop = maxTop
		}
	}
	if c.bodyTop < 0 {
		c.bodyTop = 0
	}
}

// BodyPageSize returns the page step for PgUp/PgDn scrolling of the card body.
func (c *ApprovalCard) BodyPageSize() int {
	if c.bodyViewH > 0 {
		return c.bodyViewH
	}
	return subjectRowBudget
}

// ControlsClipped reports whether the card's active controls were unable to
// paint on the last frame (for example, in a terminal too short to fit the
// pinned footer).
func (c *ApprovalCard) ControlsClipped() bool {
	return c.controlsClipped
}

// optionPainted reports whether option index idx has a non-empty painted hit
// rect from the last frame.
func (c *ApprovalCard) optionPainted(idx int) bool {
	return idx >= 0 && idx < len(c.optionRows) && !c.optionRows[idx].Empty()
}

// reasonPainted reports whether the stageReason editor has a non-empty painted
// rect from the last frame.
func (c *ApprovalCard) reasonPainted() bool {
	return !c.reasonRect.Empty()
}

// activeControlMissing reports whether the control needed to confirm the
// current stage was not painted on the last frame.
func (c *ApprovalCard) activeControlMissing() bool {
	if c.controlsClipped {
		return true
	}
	if !c.drawn {
		return false
	}
	if !c.Request.Grantable {
		return !c.optionPainted(0)
	}
	if c.stage == stageReason {
		return c.drawnStage == stageReason && !c.reasonPainted()
	}
	return !c.optionPainted(c.option)
}

// writeInOption is the last row of a question.
//
// It is appended to the model's own options rather than being a separate
// control because the tool this card serves advertises a free-text answer. A
// card that offered only the listed options would quietly narrow every question
// to the choices the model happened to think of, and the operator would have no
// way to say the thing none of them says.
const writeInOption = "write in answer"

type approvalStage int

const (
	stageChoose approvalStage = iota
	stageReason
)

// NewApprovalCard builds the card for a request.
func NewApprovalCard(req ui.Request, reply chan ui.Decision) *ApprovalCard {
	p := NewPrompt()
	p.Placeholder = "reason for allowing"
	c := &ApprovalCard{Request: req, Reply: reply, reason: p, arrived: time.Now(), Index: 1, Total: 1}
	if !req.IsQuestion() {
		// Unread until a frame has shown the end: a card that was never laid out
		// must not be allowable.
		rows := ui.DecisionRows(req.Subject, req.Path, defaultCardInner)
		c.subjectHidden = ui.SubjectTruncated(rows)
		c.subjectOverflow = len(rows) > subjectRowBudget
	}
	return c
}

// approvalQuiet is how long the card must have been on screen with no input
// arriving before it takes any.
//
// The card is modal, but modal is not enough on its own: an operator typing
// into the composer when the request arrives has keystrokes already in flight,
// and a digit among them answers it while the words after it become the grant's
// reason. So the card takes no input until it has been painted, and then none
// until a quiet period has passed since the later of that paint and the last
// input it refused. The period restarts on every refused input, which is what
// separates a burst of type-ahead, however long it runs, from one deliberate
// keypress by someone who has read the card. 400 ms is longer than the gap
// between keys in ordinary typing and shorter than a reader's reaction.
//
// What the gate does not do is tell a held key's auto-repeat from a press: a
// digit held down since before the card appeared repeats once the quiet period
// has passed and is admitted as one deliberate press. That is accepted, because
// an allow still needs a reason typed and a second key to confirm it, and the
// gate's job is the keystroke already in flight, not the one a person chooses
// to keep pressing.
const approvalQuiet = 400 * time.Millisecond

// markPainted records that the card was drawn visibly. Only the first paint
// counts: later frames must not restart the quiet period.
func (c *ApprovalCard) markPainted() {
	if c.painted {
		return
	}
	c.painted = true
	c.quietFrom = c.now()
}

// leave closes the gate when the card goes off screen. The operator who clicks
// to another session and back has not been reading the card in between, yet the
// clock kept running, so a key on return would find the gate open. Every way off
// the card (a tab, a new session, cycling, the dashboard) calls this; it is
// idempotent, so a second call while away does not lose the returned mark.
func (c *ApprovalCard) leave() {
	if c.painted {
		c.returned = true
	}
	c.painted = false
	c.armed = false
	c.wheelLive = false
	c.quietFrom = time.Time{}
}

func (c *ApprovalCard) now() time.Time {
	if c.clock != nil {
		return c.clock()
	}
	return time.Now()
}

// wheel decides whether a wheel notch may move the highlight. A notch is input
// the operator can produce by brushing a trackpad, so it is never evidence of a
// deliberate answer: it does not latch armed and it does not use up the drop
// owed to a card the operator has just returned to. It does restart the quiet
// period, so a key arriving right behind a notch is still type-ahead; it moves
// the highlight only once a notch has found the period already passed, and then
// the rest of the run moves it too.
func (c *ApprovalCard) wheel() bool {
	if c.armed {
		return true
	}
	if !c.painted || c.returned {
		return false
	}
	now := c.now()
	if now.Sub(c.quietFrom) >= approvalQuiet {
		c.wheelLive = true
	}
	c.quietFrom = now
	return c.wheelLive
}

// admit reports whether an input arriving now may act on the card. An input
// that may not is dropped, never deferred: replaying type-ahead after the quiet
// period would be the same defect later.
func (c *ApprovalCard) admit() bool {
	if c.armed {
		return true
	}
	now := c.now()
	if c.painted && c.returned {
		c.returned = false
		c.quietFrom = now
		return false
	}
	if !c.painted || now.Sub(c.quietFrom) < approvalQuiet {
		if c.painted {
			c.quietFrom = now
		}
		return false
	}
	c.armed = true
	return true
}

// isQuestion reports whether this card asks the operator to choose rather than
// to permit.
func (c *ApprovalCard) isQuestion() bool { return c.Request.IsQuestion() }

// options are the choices, in the order they are shown. Deny is first so that
// the default landing position is the safe one.
func (c *ApprovalCard) options() []string {
	if c.isQuestion() {
		out := make([]string, 0, len(c.Request.Choices)+1)
		out = append(out, c.Request.Choices...)
		return append(out, writeInOption)
	}
	if !c.Request.Grantable {
		return []string{"acknowledge"}
	}
	return []string{
		"deny",
		"allow once",
	}
}

// ToggleDiff expands or collapses the approval card's diff preview beyond the
// default 8-line cap so operators can inspect full patches before deciding.
func (c *ApprovalCard) ToggleDiff() bool {
	if c == nil || c.Request.Diff == "" {
		return false
	}
	c.diffExpanded = !c.diffExpanded
	return true
}

// Toggle ticks or unticks the highlighted row of a multi-select question, and
// reports whether it did anything. Everywhere else the key it is bound to means
// nothing, and saying so lets the caller leave the frame alone.
func (c *ApprovalCard) Toggle() bool {
	if c.stage != stageChoose || !c.isQuestion() || !c.Request.MultiSelect {
		return false
	}
	// The write-in row is not a checkbox: it is a door to the editor.
	if c.option >= len(c.Request.Choices) {
		return false
	}
	if c.picked == nil {
		c.picked = map[int]bool{}
	}
	c.picked[c.option] = !c.picked[c.option]
	return true
}

// NeedsSelection reports that a multi-select question is sitting on the choose
// stage with nothing ticked. The loop uses it to say why Enter did nothing —
// silence there reads as a broken key rather than as an unanswered question.
func (c *ApprovalCard) NeedsSelection() bool {
	if c.stage != stageChoose || !c.isQuestion() || !c.Request.MultiSelect {
		return false
	}
	if c.option >= len(c.Request.Choices) {
		return false
	}
	return len(c.chosen()) == 0
}

// chosen collects the ticked options of a multi-select question.
func (c *ApprovalCard) chosen() []string {
	var out []string
	for i, opt := range c.Request.Choices {
		if c.picked[i] {
			out = append(out, opt)
		}
	}
	return out
}

// Prompt exposes the reason editor when it is active.
func (c *ApprovalCard) Prompt() *Prompt {
	if c.stage == stageReason {
		return c.reason
	}
	return nil
}

// Next moves the highlighted option.
func (c *ApprovalCard) Next(delta int) {
	if c.stage != stageChoose {
		return
	}
	n := len(c.options())
	c.option = (c.option + delta + n) % n
}

// Accept advances the card, returning a decision when it has one.
func (c *ApprovalCard) Accept() (ui.Decision, bool) {
	if c.withdrawn() {
		return ui.Decision{Allow: false, Reason: withdrawnText}, true
	}
	if c.activeControlMissing() {
		// Active controls were not painted on the last frame; never accept a
		// blind confirmation or option choice.
		return ui.Decision{}, false
	}
	if !c.Request.Grantable {
		return ui.Decision{
			Allow:  false,
			Reason: "this rule is never grantable by any authority",
		}, true
	}
	switch c.stage {
	case stageChoose:
		if c.isQuestion() {
			return c.answer()
		}
		if c.option == 0 {
			return ui.Decision{Allow: false, Reason: "declined by the operator"}, true
		}
		if c.subjectHidden || c.SubjectUnread() {
			// Not armed: the operator has not seen, or cannot see, all of what
			// an allow would cover.
			return ui.Decision{}, false
		}
		c.stage = stageReason
		return ui.Decision{}, false
	case stageReason:
		if c.isQuestion() {
			written := trimSpace(c.reason.Value())
			if written == "" {
				// An empty write-in is not an answer. Returning one would put a
				// blank where a human's words belong, and the caller would read
				// it as a question that had been answered.
				return ui.Decision{}, false
			}
			return ui.Decision{
				Allow: true, By: "human",
				Reason: "written in by the operator", WriteIn: written,
			}, true
		}
		reason := c.reason.Value()
		if trimSpace(reason) == "" {
			// Not defaulted to something like "approved by operator". A grant
			// carrying a manufactured reason reads, in a later review, exactly
			// like one carrying a real reason, and there is no way afterwards to
			// tell them apart.
			return ui.Decision{}, false
		}
		return ui.Decision{Allow: true, Reason: reason, By: "human"}, true
	}
	return ui.Decision{}, false
}

// answer resolves a question from the highlighted row.
func (c *ApprovalCard) answer() (ui.Decision, bool) {
	if c.option >= len(c.Request.Choices) {
		c.stage = stageReason
		return ui.Decision{}, false
	}
	if !c.Request.MultiSelect {
		return ui.Decision{
			Allow: true, By: "human",
			Reason: "chosen by the operator",
			Chosen: []string{c.Request.Choices[c.option]},
		}, true
	}
	chosen := c.chosen()
	if len(chosen) == 0 {
		// Enter with nothing ticked does not fall back to the highlighted row.
		// The highlight is where the cursor happens to rest, and turning that
		// into an answer is the same defect this card exists to fix, one level
		// down: a selection nobody made, reported as one they did.
		return ui.Decision{}, false
	}
	return ui.Decision{
		Allow: true, By: "human",
		Reason: "chosen by the operator", Chosen: chosen,
	}, true
}

// Back steps out of the reason editor, or denies from the choice stage.
func (c *ApprovalCard) Back() (ui.Decision, bool) {
	if c.stage == stageReason {
		c.stage = stageChoose
		return ui.Decision{}, false
	}
	if c.isQuestion() {
		// Escape on a question is not an answer and must not read as one. The
		// caller turns this into "nobody answered", which is the honest report.
		return ui.Decision{Allow: false, Reason: "dismissed by the operator without answering"}, true
	}
	return ui.Decision{Allow: false, Reason: "dismissed by the operator"}, true
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n') {
		end--
	}
	return s[start:end]
}

// accent is the card's colour. A question is not a warning: painting it in the
// approval palette teaches an operator that the model asking something is the
// same event as a blocked write, and the two want different reactions. A block
// the operator may grant is the text colour, and only one that cannot be
// granted takes the failure colour.
func (c *ApprovalCard) accent(th Theme) render.Color {
	switch {
	case c.isQuestion():
		return th.Info
	case c.Request.Grantable:
		return th.Fg
	}
	return th.Danger
}

// approvalLayout holds the split scrollable body and pinned action footer for
// an ApprovalCard at a given inner width.
type approvalLayout struct {
	body            []render.Line
	bodyMeta        []rowMeta
	footer          []render.Line
	reasonRow       int // index within footer of the stageReason editor, or -1
	subjectLast     int // index within body of the final subject row, or -1
	subjectRowCount int
	hasHintRow      bool // true when the final footer row is the inline modal hint bar
}

// layout builds the card's scrollable body and pinned action footer sections.
//
// Body contains rule metadata, subject rows, task metadata, reason text, and
// the diff preview. Footer contains decision options, multi-select
// instructions, the stageReason editor, and non-grantable notices.
func (c *ApprovalCard) layout(th Theme, width int) approvalLayout {
	g := th.Glyphs()
	accent := c.accent(th)
	muted := render.Style{Fg: th.FgMuted, Bg: th.BgOverlay}
	strong := render.Style{Fg: th.Fg, Bg: th.BgOverlay, Attrs: render.Bold}
	bodyStyle := render.Style{Fg: th.Fg, Bg: th.BgOverlay}

	res := approvalLayout{reasonRow: -1, subjectLast: -1}
	addBody := func(l render.Line) {
		res.body = append(res.body, l)
		res.bodyMeta = append(res.bodyMeta, rowMeta{})
	}
	addBodyMeta := func(l render.Line, m rowMeta) {
		res.body = append(res.body, l)
		res.bodyMeta = append(res.bodyMeta, m)
	}
	blankBody := func() {
		res.body = append(res.body, nil)
		res.bodyMeta = append(res.bodyMeta, rowMeta{})
	}
	addFooter := func(l render.Line) { res.footer = append(res.footer, l) }
	blankFooter := func() { res.footer = append(res.footer, nil) }

	// A question carries no rule and no blocked subject — it is the model
	// asking, not the gate refusing — so the header those rows describe is not
	// drawn over it. Labelling an answer with a rule and a severity would file
	// it, in the operator's eye, as a grant they issued.
	if !c.isQuestion() {
		addBody(render.Styled(padLabel("rule"), muted).Append(c.Request.Rule, strong).
			Append("   severity ", muted).
			Append(c.Request.Severity, render.Style{Fg: accent, Bg: th.BgOverlay, Attrs: render.Bold}))
		// The label follows the subject: a blocked shell command shown under the
		// word "path" is a question about a different act than the one being
		// asked. The subject is shown whole, wrapped, so a command's tail cannot
		// sit past the card's edge while the grant covers it.
		subjectRows := ui.DecisionRows(c.Request.Subject, c.Request.Path, width)
		hidden := ui.SubjectTruncated(subjectRows)
		rows := subjectLines(subjectRows, muted, strong)
		c.subjectHidden = hidden
		res.subjectRowCount = len(rows)
		for i, l := range rows {
			m := rowMeta{}
			if i > 0 && !subjectRows[i].Footer {
				m.softWrapped = true
				m.chromeCols = ui.SubjectLabelWidth
			}
			addBodyMeta(l, m)
		}
		if len(rows) > 0 {
			res.subjectLast = len(res.body) - 1
		}
		if hidden {
			addBody(render.Styled("too long to show or approve here "+g.Dash+" deny it and ask for a smaller step",
				render.Style{Fg: th.Danger, Bg: th.BgOverlay, Attrs: render.Bold}))
		}
	}
	if c.Request.TaskID != "" {
		addBody(render.Styled(padLabel("task"), muted).Append(c.Request.TaskID, strong))
	}
	if len(res.body) > 0 {
		blankBody()
	}
	rl, rm := wrapTextMeta(c.Request.Reason, width, bodyStyle)
	for i, l := range rl {
		addBodyMeta(l, rm[i])
	}

	// Syntax-colored diff preview for file writes and edits.
	if c.Request.Diff != "" {
		blankBody()
		diffLines := strings.Split(c.Request.Diff, "\n")
		maxDiff := 8
		if c.diffExpanded {
			maxDiff = 40
		}
		ruleChrome := render.StringWidth(g.VBar + " ")
		addBody(render.Styled(g.BoxTopLeft+g.HBar+" diff preview", render.Style{Fg: th.Info, Bg: th.BgOverlay, Attrs: render.Bold}))
		for idx, dl := range diffLines {
			if idx >= maxDiff {
				addBodyMeta(render.Styled(fmt.Sprintf("%s %s %d more diff lines", g.VBar, g.Ellipsis, len(diffLines)-maxDiff), muted), rowMeta{chromeCols: ruleChrome})
				break
			}
			st := muted
			switch {
			case strings.HasPrefix(dl, "+") && len(dl) > 1 && dl[1] != '+':
				st = render.Style{Fg: th.Success, Bg: th.BgOverlay}
			case strings.HasPrefix(dl, "-") && len(dl) > 1 && dl[1] != '-':
				st = render.Style{Fg: th.Danger, Bg: th.BgOverlay}
			case strings.HasPrefix(dl, "@@"):
				st = render.Style{Fg: th.Info, Bg: th.BgOverlay, Attrs: render.Bold}
			}
			addBodyMeta(render.Styled(g.VBar+" ", muted).Append(render.TruncateWidth(dl, width-3, g.Ellipsis), st), rowMeta{chromeCols: ruleChrome})
		}
		addBody(render.Styled(g.BoxBottomLeft+g.HBar, muted))
	}

	// Pinned action footer: clickable choices, multi-select hint, reason
	// editor, and non-grantable notice.
	for i, opt := range c.options() {
		st := muted
		marker := "  "
		if i == c.option && c.stage == stageChoose {
			st = render.Style{Fg: th.Fg, Bg: th.Selection, Attrs: render.Bold}
			marker = g.Arrow + " "
		}
		// A ticked box is the only thing that distinguishes a multi-select row
		// the operator chose from the one the cursor is merely resting on.
		box := ""
		if c.Request.MultiSelect && i < len(c.Request.Choices) {
			box = "[ ] "
			if c.picked[i] {
				box = "[" + g.Pass + "] "
			}
		}
		row := render.Styled(marker, st).Append(itoa(i+1)+". "+box+opt, st)
		if i == c.option && c.stage == stageChoose {
			row = row.Pad(width, st)
		}
		addFooter(row)
	}

	if c.stage == stageReason {
		blankFooter()
		if c.isQuestion() {
			addFooter(render.Styled("your answer", muted))
		} else {
			addFooter(render.Styled("reason (required)", muted))
		}
		res.reasonRow = len(res.footer)
		blankFooter()
	}
	if !c.Request.Grantable && !c.isQuestion() {
		addFooter(render.Styled("never grantable "+g.Dash+" no grant clears this rule",
			render.Style{Fg: th.Danger, Bg: th.BgOverlay}))
	}
	addFooter(c.inlineHintLine(th))
	res.hasHintRow = true
	return res
}

// inlineHintLine builds the single quiet inline modal hint row shown at the
// bottom of the approval card footer.
func (c *ApprovalCard) inlineHintLine(th Theme) render.Line {
	g := th.Glyphs()
	keyStyle := render.Style{Fg: th.FgMuted, Bg: th.BgOverlay}
	labelStyle := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
	if th.monochrome() {
		keyStyle.Attrs |= render.Bold
		labelStyle.Attrs |= render.Dim
	}
	sep := " " + g.Dot + " "

	type hintPair struct {
		key   string
		label string
	}
	var pairs []hintPair
	if c.stage == stageReason {
		if c.isQuestion() {
			pairs = append(pairs, hintPair{"enter", "send"}, hintPair{"esc", "back"})
		} else {
			pairs = append(pairs, hintPair{"enter", "allow"}, hintPair{"esc", "back"})
		}
	} else {
		if c.isQuestion() && c.Request.MultiSelect {
			pairs = append(pairs, hintPair{"space", "tick"})
		}
		pairs = append(pairs, hintPair{"enter", "confirm"}, hintPair{"esc", "deny"})
		if c.Request.Diff != "" {
			if c.diffExpanded {
				pairs = append(pairs, hintPair{"v", "collapse"})
			} else {
				pairs = append(pairs, hintPair{"v", "expand"})
			}
		}
	}

	var line render.Line
	for i, p := range pairs {
		if i > 0 {
			line = line.Append(sep, labelStyle)
		}
		line = line.Append(p.key, keyStyle).Append(" "+p.label, labelStyle)
	}
	return line
}

// content builds the card's combined body and footer lines and reports which
// rows the reason editor and decision options occupy.
func (c *ApprovalCard) content(th Theme, width int) (lines []render.Line, reasonRow, optStart int) {
	lay := c.layout(th, width)
	lines = make([]render.Line, 0, len(lay.body)+1+len(lay.footer))
	lines = append(lines, lay.body...)
	if len(lay.body) > 0 {
		lines = append(lines, nil)
	}
	optStart = len(lines)
	lines = append(lines, lay.footer...)
	reasonRow = -1
	if lay.reasonRow >= 0 {
		reasonRow = optStart + lay.reasonRow
	}
	return lines, reasonRow, optStart
}

// Height is how many rows the card needs at a width.
func (c *ApprovalCard) Height(th Theme, width int) int {
	inner := width - 2
	if inner < 12 {
		inner = 12
	}
	lay := c.layout(th, inner)
	bodyH := len(lay.body)
	capRows := maxCardBodyRows
	if c.diffExpanded {
		capRows = maxExpandedBodyRows
	}
	if bodyH > capRows {
		bodyH = capRows
	}
	sep := 0
	if bodyH > 0 {
		// One blank separator row (or scroll indicator row when overflowing).
		sep = 1
	}
	// One row for the top accent header rule; no bottom border or vertical padding.
	return bodyH + sep + len(lay.footer) + 1
}

// Draw paints the card and returns the caret position, if the reason editor is
// active.
//
// tick and fxOn drive the top header rule's breathing pulse: a blocked turn is
// the one thing on screen that needs a human, so the rule inhales slowly rather
// than sitting still. When fxOn is false — plain theme, no colour, MANVI_FX=off
// — the rule is a flat accent as before.
func (c *ApprovalCard) Draw(b *render.Buffer, r render.Rect, th Theme, tick int, fxOn bool) render.Rect {
	g := th.Glyphs()
	accent := c.accent(th)
	border := accent
	if fxOn {
		// The crest blends a third of the way toward the card's foreground:
		// enough to catch the eye, not enough to strobe it. A card already in
		// the foreground colour breathes toward the quiet text colour instead.
		toward := th.Fg
		if accent == th.Fg {
			toward = th.FgSubtle
		}
		border = accent.Blend(toward, fx.Pulse(tick, 24)*0.4)
	}

	title := " " + g.Warn + " approval required "
	if c.Total > 1 {
		title = " " + g.Warn + " approval " + itoa(c.Index) + " of " + itoa(c.Total) + " "
	}
	waiting := " blocked " + shortDuration(time.Since(c.arrived)) + " "
	if c.isQuestion() {
		title = " ? the model is asking "
		if c.Total > 1 {
			title = " ? question " + itoa(c.Index) + " of " + itoa(c.Total) + " "
		}
		waiting = " waiting " + shortDuration(time.Since(c.arrived)) + " "
	}

	fill := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	c.drawn = true
	c.drawnStage = c.stage
	c.fallbackShown = false
	c.cardRect = r
	c.bodyRect = render.Rect{}
	c.optionRows = c.optionRows[:0]
	c.reasonRect = render.Rect{}
	c.reason.ResetViewport()
	c.subjectEndPainted = false

	var inner render.Rect
	if r.H < 3 || r.W < 4 {
		c.controlsClipped = true
		c.leave()
		if r.H >= 1 && r.W >= 4 {
			b.Fill(render.Rect{X: r.X, Y: r.Y, W: r.W, H: 1}, ' ', fill)
			render.Styled("… card truncated; resize terminal to answer or press esc to deny",
				render.Style{Fg: th.Danger, Bg: th.BgOverlay, Attrs: render.Bold}).
				DrawIn(b, render.Rect{X: r.X, Y: r.Y, W: r.W, H: 1})
		}
		return render.Rect{}
	}

	// Unified borderless ruled band for all heights r.H >= 3: a 1-row top
	// accent rule with title left and waiting duration right, over a filled
	// BgOverlay body with 1-column side inset and no bottom border or padding.
	b.Fill(r, ' ', fill)
	header := render.Rect{X: r.X, Y: r.Y, W: r.W, H: 1}
	hbar := g.HBar
	if !th.Unicode || th.monochrome() {
		hbar = "-"
	}
	ruleStyle := render.Style{Fg: border, Bg: th.BgOverlay}
	render.Styled(strings.Repeat(hbar, header.W), ruleStyle).Draw(b, header.X, header.Y)

	titleLine := render.Styled(title, render.Style{Fg: accent, Bg: th.BgOverlay, Attrs: render.Bold})
	waitLine := render.Styled(waiting, render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay})
	titleX := header.X
	if header.W > titleLine.Width()+2 {
		titleX = header.X + 1
	}
	titleLine.Truncate(header.Right()-titleX).Draw(b, titleX, header.Y)
	if waitW := waitLine.Width(); titleX+titleLine.Width()+1+waitW <= header.Right() {
		waitX := header.Right() - waitW
		if titleX+titleLine.Width()+2+waitW <= header.Right() {
			waitX = header.Right() - waitW - 1
		}
		waitLine.Draw(b, waitX, header.Y)
	}
	padX := 1
	if r.W <= 4 {
		padX = 0
	}
	inner = render.Rect{X: r.X + padX, Y: r.Y + 1, W: r.W - 2*padX, H: r.H - 1}

	lay := c.layout(th, inner.W)
	reasonOnlyFooter := false
	if c.stage == stageReason && inner.H < len(lay.footer) && inner.H >= 2 {
		// In short panes, show a 2-row reason prompt (label + editor) so the
		// operator can still complete an allow or write-in without clipping.
		label := "reason (enter allow, esc back)"
		if c.isQuestion() {
			label = "your answer (enter send, esc back)"
		}
		lay.footer = []render.Line{
			render.Styled(label, render.Style{Fg: th.FgMuted, Bg: th.BgOverlay}),
			nil,
		}
		lay.reasonRow = 1
		lay.hasHintRow = false
		reasonOnlyFooter = true
	}
	if lay.hasHintRow && inner.H < len(lay.footer) && inner.H >= len(lay.footer)-1 {
		// In a 3-row pane (inner.H == 2), drop the inline hint row so decision
		// options remain visible and interactive without clipping.
		lay.footer = lay.footer[:len(lay.footer)-1]
		lay.hasHintRow = false
	}
	footerH := len(lay.footer)
	if inner.H < footerH {
		// Cannot fit the pinned footer: disarm, clear hit targets, and show a
		// clear resize warning instead of clipping decision controls.
		c.controlsClipped = true
		c.bodyViewH = 0
		c.bodyTotal = len(lay.body)
		c.leave()
		render.Styled("… card truncated; resize terminal to answer or press esc to deny",
			render.Style{Fg: th.Danger, Bg: th.BgOverlay, Attrs: render.Bold}).
			DrawIn(b, render.Rect{X: inner.X, Y: inner.Y, W: inner.W, H: 1})
		return render.Rect{}
	}

	// Reserve exact footer rows at the bottom of inner before allocating
	// remaining rows to the scrollable body.
	availBody := inner.H - footerH
	totalBody := len(lay.body)
	overflow := totalBody > availBody
	bodyViewH := availBody
	showIndicator := false
	if overflow {
		if availBody >= 2 {
			bodyViewH = availBody - 1
			showIndicator = true
		}
	} else {
		bodyViewH = totalBody
		c.bodyTop = 0
	}
	if maxTop := max(0, totalBody-bodyViewH); c.bodyTop > maxTop {
		c.bodyTop = maxTop
	}
	if c.bodyTop < 0 {
		c.bodyTop = 0
	}
	c.bodyViewH = bodyViewH
	c.bodyTotal = totalBody
	if c.bodyWidth > 0 && inner.W != c.bodyWidth {
		c.sel.Clear()
	}
	c.bodyWidth = inner.W
	c.bodyRows = make([]rowRef, len(lay.body))
	for i, l := range lay.body {
		var m rowMeta
		if i < len(lay.bodyMeta) {
			m = lay.bodyMeta[i]
		}
		c.bodyRows[i] = rowRef{
			line:          l,
			capsuleStart:  -1,
			softWrapped:   m.softWrapped,
			softWrapSpace: m.softWrapSpace,
			chromeCols:    m.chromeCols,
		}
	}
	if availBody > 0 {
		c.bodyRect = render.Rect{X: inner.X, Y: inner.Y, W: inner.W, H: availBody}
	}

	for row := 0; row < bodyViewH && c.bodyTop+row < totalBody; row++ {
		idx := c.bodyTop + row
		y := inner.Y + row
		lay.body[idx].Truncate(inner.W).Draw(b, inner.X, y)
		if c0, c1, ok := c.sel.RowSpan(idx, inner.W); ok {
			th.HighlightDragSpan(b, render.Rect{X: inner.X + c0, Y: y, W: c1 - c0 + 1, H: 1})
		}
		if !c.isQuestion() && idx == lay.subjectLast {
			// The last row of the subject actually painted inside the visible
			// body viewport: nothing an allow would cover is still hidden.
			c.subjectEndPainted = true
		}
	}
	c.subjectOverflow = !c.isQuestion() && (lay.subjectRowCount > subjectRowBudget || lay.subjectLast >= bodyViewH)

	if showIndicator {
		end := min(c.bodyTop+bodyViewH, totalBody)
		sep := " · "
		if !th.Unicode {
			sep = " - "
		}
		hint := "pgup/pgdn or wheel"
		if c.SubjectUnread() {
			hint = "pgdn to end before allowing"
		}
		ind := fmt.Sprintf("lines %d-%d of %d%s%s", c.bodyTop+1, end, totalBody, sep, hint)
		render.Styled(ind, render.Style{Fg: th.FgMuted, Bg: th.BgOverlay}).
			Truncate(inner.W).Draw(b, inner.X, inner.Y+bodyViewH)
	}

	// Paint the pinned action footer.
	footerY := inner.Bottom() - footerH
	nOpts := len(c.options())
	var caret render.Rect
	for i, l := range lay.footer {
		y := footerY + i
		if !reasonOnlyFooter && i < nOpts {
			c.optionRows = append(c.optionRows, render.Rect{X: inner.X, Y: y, W: inner.W, H: 1})
		}
		if i == lay.reasonRow {
			field := render.Rect{X: inner.X, Y: y, W: inner.W, H: 1}
			c.reasonRect = field
			b.Fill(field, ' ', render.Style{Fg: th.Fg, Bg: th.BgInset})
			origPlaceholder := c.reason.Placeholder
			if !th.Unicode {
				c.reason.Placeholder = strings.ReplaceAll(origPlaceholder, "—", g.Dash)
			}
			caret = c.reason.Draw(b, field, th, true)
			c.reason.Placeholder = origPlaceholder
			continue
		}
		l.Truncate(inner.W).Draw(b, inner.X, y)
	}

	// Gate markPainted() on full visibility of active controls.
	controlsReady := len(c.optionRows) == nOpts
	if c.stage == stageReason {
		controlsReady = !c.reasonRect.Empty() && (reasonOnlyFooter || len(c.optionRows) == nOpts)
	}
	if controlsReady {
		c.controlsClipped = false
		c.markPainted()
	} else {
		c.controlsClipped = true
		c.optionRows = c.optionRows[:0]
		c.reasonRect = render.Rect{}
		c.reason.ResetViewport()
		c.leave()
		return render.Rect{}
	}
	return caret
}

// InBody reports whether screen point (x, y) lies inside the painted body
// content rows of the approval card (excluding the footer options and overflow
// indicator).
func (c *ApprovalCard) InBody(x, y int) bool {
	if c == nil || c.bodyViewH <= 0 || c.bodyRect.Empty() {
		return false
	}
	return x >= c.bodyRect.X && x < c.bodyRect.Right() &&
		y >= c.bodyRect.Y && y < c.bodyRect.Y+c.bodyViewH
}

// ClearSelection drops any active body drag selection on the card.
func (c *ApprovalCard) ClearSelection() { c.sel.Clear() }

// Dragging reports whether a body drag selection is currently in progress.
func (c *ApprovalCard) Dragging() bool { return c.sel.Dragging }

// DragSelectedText returns the currently selected text in the card body.
func (c *ApprovalCard) DragSelectedText() string {
	if !c.sel.Active {
		return ""
	}
	return c.sel.Extract(c.bodyRows)
}

// BeginDrag starts a cell-level selection inside the approval card body.
func (c *ApprovalCard) BeginDrag(x, y int) bool {
	if !c.InBody(x, y) {
		c.sel.Clear()
		return false
	}
	row := c.bodyTop + (y - c.bodyRect.Y)
	if row < 0 || row >= len(c.bodyRows) {
		c.sel.Clear()
		return false
	}
	col := x - c.bodyRect.X
	if col < 0 {
		col = 0
	}
	if c.bodyWidth > 0 && col >= c.bodyWidth {
		col = c.bodyWidth - 1
	}
	c.dragX, c.dragY = x, y
	c.sel.Begin(row, col)
	return true
}

// UpdateDrag extends an in-progress body drag selection, autoscrolling when
// dragged past the top or bottom edge of the body viewport.
func (c *ApprovalCard) UpdateDrag(x, y int) bool {
	if !c.sel.Dragging || c.bodyViewH <= 0 || len(c.bodyRows) == 0 {
		return false
	}
	c.dragX, c.dragY = x, y
	var row int
	switch {
	case y < c.bodyRect.Y:
		c.ScrollBody(-1)
		row = c.bodyTop
	case y >= c.bodyRect.Y+c.bodyViewH:
		c.ScrollBody(1)
		row = c.bodyTop + c.bodyViewH - 1
	default:
		row = c.bodyTop + (y - c.bodyRect.Y)
	}
	if row < 0 {
		row = 0
	}
	if row >= len(c.bodyRows) {
		row = len(c.bodyRows) - 1
	}
	col := x - c.bodyRect.X
	if col < 0 {
		col = 0
	}
	if c.bodyWidth > 0 && col >= c.bodyWidth {
		col = c.bodyWidth - 1
	}
	return c.sel.Update(row, col)
}

// EdgeDragging reports whether a body drag selection is held past the top or
// bottom edge of the approval card body viewport.
func (c *ApprovalCard) EdgeDragging() bool {
	return c.sel.Dragging && c.bodyViewH > 0 && !c.bodyRect.Empty() &&
		(c.dragY < c.bodyRect.Y || c.dragY >= c.bodyRect.Y+c.bodyViewH)
}

// TickDrag advances body edge autoscroll by one row per tick while dragging.
func (c *ApprovalCard) TickDrag() bool {
	if !c.EdgeDragging() || len(c.bodyRows) == 0 {
		return false
	}
	prevTop := c.bodyTop
	prevEndRow, prevEndCol := c.sel.EndRow, c.sel.EndCol
	c.UpdateDrag(c.dragX, c.dragY)
	return c.bodyTop != prevTop || c.sel.EndRow != prevEndRow || c.sel.EndCol != prevEndCol
}

// EndDrag finishes an approval card body drag and returns the extracted text.
func (c *ApprovalCard) EndDrag() string {
	if !c.sel.End() {
		return ""
	}
	return c.sel.Extract(c.bodyRows)
}

// Click routes a pointer press on the card, reporting (accept, handled).
//
// The grammar is the overlay's, which is also the keys': a click on a row
// moves the highlight there, and a click on the highlighted row confirms it.
// Two steps rather than one is deliberate — this card is the
// human-in-the-loop control, and a permission answered by a stray trackpad
// brush is indistinguishable in the ledger from one answered on purpose.
//
// handled is true for every point inside the card, controls or not: the card
// is modal, and a click that falls through it would select transcript text
// behind the decision being asked.
func (c *ApprovalCard) Click(x, y int) (accept, handled bool) {
	if c.cardRect.Empty() || !c.cardRect.Contains(x, y) {
		return false, false
	}
	if c.stage == stageReason && c.reasonRect.Contains(x, y) {
		// The editor is live; put its caret where the click landed, the same
		// courtesy the composer extends.
		if idx, ok := c.reason.IndexAtPoint(x, y); ok {
			c.reason.SetCursor(idx)
		}
		return false, true
	}
	for i, row := range c.optionRows {
		if !row.Contains(x, y) {
			continue
		}
		switch {
		case c.stage == stageReason && i == c.option:
			// From the reason stage, the chosen row is the card's own
			// confirm button — otherwise an allow-with-reason could only
			// ever be completed from the keyboard.
			return true, true
		case c.stage != stageChoose || c.option != i:
			// First click: move the highlight. On another row from the
			// reason stage this also steps back to the choices, as Esc does
			// on the keyboard.
			c.stage = stageChoose
			c.option = i
			return false, true
		default:
			// Second click on the highlighted row: what Enter does.
			if c.isQuestion() && c.Request.MultiSelect && i < len(c.Request.Choices) {
				c.Toggle()
				return false, true
			}
			return true, true
		}
	}
	return false, true
}

func borderFor(th Theme) render.Border {
	if th.Unicode {
		return render.Rounded
	}
	return render.ASCII
}

func shortDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return "just now"
	case d < time.Minute:
		return itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return itoa(int(d.Minutes())) + "m"
	}
	return itoa(int(d.Hours())) + "h"
}

// Approver bridges the harness's approval seam into the UI loop.
//
// It implements ui.Approver, so the agent loop asks for permission exactly as
// it does headlessly. The request is handed to the loop as an Action and this
// call blocks on the reply, which is what keeps the decision on the operator's
// side of the seam rather than in a callback that renders its own prompt.
type Approver struct {
	SessionID string
	// Actions is the loop's inbox.
	Actions chan<- Action
	// Done, when set, is closed when the loop stops; a request then returns a
	// refusal instead of waiting on an inbox nobody drains.
	Done <-chan struct{}
}

// Approve puts the request to the operator and waits.
func (a *Approver) Approve(ctx context.Context, req ui.Request) (ui.Decision, error) {
	// Buffered so the loop can answer and move on without waiting for this
	// goroutine to be scheduled.
	reply := make(chan ui.Decision, 1)
	select {
	case a.Actions <- ActionApprovalRequest{SessionID: a.SessionID, Request: req, Reply: reply, Done: ctx.Done()}:
	case <-ctx.Done():
		return ui.Decision{Allow: false, Reason: "cancelled before it could be put to an operator"}, nil
	case <-a.Done:
		return ui.Decision{Allow: false, Reason: "the interface closed before it could be put to an operator"}, nil
	}

	select {
	case d := <-reply:
		return d, nil
	case <-a.Done:
		return ui.Decision{Allow: false, Reason: "the interface closed while awaiting an operator"}, nil
	case <-ctx.Done():
		// A question that could not be answered is a refusal, never an allow.
		// Treating an unanswerable prompt as consent is the one failure mode an
		// approval seam must not have.
		return ui.Decision{Allow: false, Reason: "cancelled while awaiting an operator"}, nil
	}
}

func (a *App) acceptApproval() []Effect {
	v := a.Current()
	if v == nil || v.Approval() == nil {
		return nil
	}
	card := v.Approval()
	// The stage before the keypress, so the warning below fires for an empty
	// submission and not merely for arriving at the field. Warning on arrival
	// reads as a complaint about something the operator has not done yet.
	was := card.stage
	needed := card.NeedsSelection()
	decision, done := card.Accept()
	if card.withdrawn() {
		// The caller left between the card being shown and this answer. There is
		// nobody to receive it, so it is refused rather than recorded as given.
		v.retireWithdrawn()
		return nil
	}
	if !done {
		switch {
		case card.activeControlMissing():
			a.setNotice(approvalClippedNotice, StatusWarn)
		case was == stageChoose && card.SubjectUnread() && !card.isQuestion() && card.option != 0:
			a.setNotice("pgdn to end of command before allowing", StatusWarn)
		case was == stageReason && card.isQuestion() && trimSpace(card.reason.Value()) == "":
			a.setNotice("enter an answer, or press esc to dismiss", StatusWarn)
		case was == stageReason && trimSpace(card.reason.Value()) == "":
			a.setNotice("a reason is required to allow", StatusWarn)
		case needed:
			// Enter did nothing, and silence would read as a broken key rather
			// than as a question still waiting on an answer.
			a.setNotice("tick at least one option with space", StatusWarn)
		}
		return nil
	}
	v.PopApproval()
	v.Apply(ui.Event{
		Kind: ui.KindApprovalDone, At: time.Now().UTC(),
		ApprovalID: card.Request.ID, Rule: card.Request.Rule, Path: card.Request.Path,
		Subject: card.Request.Subject, Text: decisionText(decision),
	})
	if card.Reply != nil {
		select {
		case card.Reply <- decision:
		default:
		}
	}
	return []Effect{EffectDecide{Reply: card.Reply, Decision: decision}}
}

func decisionText(d ui.Decision) string {
	// An answered question is not a grant, and the transcript must not read as
	// though the operator permitted something. Answered rather than Allow,
	// because a decision carrying no choice is not an answer whatever Allow says.
	if d.Answered() {
		if d.WriteIn != "" {
			return "answered: " + d.WriteIn
		}
		return "answered: " + strings.Join(d.Chosen, ", ")
	}
	if d.Allow {
		return "allowed: " + d.Reason
	}
	return "denied: " + d.Reason
}
