package tui

import (
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/fx"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Status is the persistent state the bar reports.
//
// Posture, weakened flags, and degraded checks are fields here rather than
// events in the transcript because a transcript scrolls. "A disabled safety
// flag is reported on every run that used it" only holds if it is reported
// somewhere that cannot scroll away — an operator who has to remember a banner
// from four hundred lines ago is an operator who will read a green result as an
// enforced one.
type Status struct {
	Posture       string
	Model         string
	TaskID        string
	WorkspaceRoot string
	GitBranch     string

	InputTokens  int
	OutputTokens int

	// Weakened names safety flags moved off their defaults.
	Weakened []string
	// Degraded names checks that could not run in this session.
	Degraded []string
	// Grants counts overrides issued, so a run that leaned on them is legible
	// at a glance rather than only in the ledger.
	Grants int

	Busy      bool
	BusyLabel string
	// BusySecs is how long the running turn has run, and StallSecs how long
	// since it last produced anything. Both are for the working row.
	BusySecs  int
	StallSecs int
	Sessions  int
	// TabBarVisible reports whether the top session tab strip is rendered for
	// this frame, so DrawStatusBar omits its redundant "<N> sessions" segment.
	// Standalone DrawStatusBar callers leave this false.
	TabBarVisible bool
	// Multiline reports whether the composer is in multiline mode (Enter inserts a newline).
	Multiline bool
	// ApprovalHasDiff reports whether the active approval card carries a non-empty
	// diff preview, so the shortcut bar only advertises the diff toggle when usable.
	ApprovalHasDiff bool
	// WaitPhase, WaitSecs, WaitAttempt, and WaitMaxAttempts describe an
	// expected wait window (retry backoff or context compaction) so the
	// working row shows the wait phase/countdown and suppresses stall warnings.
	WaitPhase       string
	WaitSecs        int
	WaitAttempt     int
	WaitMaxAttempts int

	// IndexHealth summarizes standing healthy repository index state (e.g.
	// "idx g7 · 120 sym") for persistent chrome, and IndexDetail carries the
	// full summary for the session inspector.
	IndexHealth string
	IndexDetail string
	// StatelessReasoning names the provider/model when same-target provenance
	// drops indicate a stateless reasoning adapter.
	StatelessReasoning string

	// ScheduledCount, NextScheduleIn, ScheduledState, and DaemonParkedApprovals
	// reflect live daemon-managed scheduled session state.
	ScheduledCount        int
	NextScheduleIn        int
	ScheduledState        string
	DaemonParkedApprovals int
	// DaemonDown reports active schedules with no daemon that will fire them.
	DaemonDown bool
}

// compactIndexHealth extracts a short standing status label (e.g.
// "idx g7 · 120 sym") from a healthy repository index report headline.
func compactIndexHealth(text string) string {
	gen, syms := "", ""
	if idx := strings.Index(text, "generation "); idx >= 0 {
		rest := text[idx+len("generation "):]
		for i, r := range rest {
			if r < '0' || r > '9' {
				gen = rest[:i]
				break
			}
			if i == len(rest)-1 {
				gen = rest
			}
		}
	}
	if idx := strings.Index(text, " symbols"); idx > 0 {
		j := idx
		for j > 0 && text[j-1] >= '0' && text[j-1] <= '9' {
			j--
		}
		if j < idx {
			syms = text[j:idx]
		}
	}
	switch {
	case gen != "" && syms != "":
		return "idx g" + gen + " " + syms + "sym"
	case gen != "":
		return "idx g" + gen
	default:
		return "index ok"
	}
}

// StrictSummary reports whether this session's results can be described as
// strict, and why not when they cannot.
//
// It returns a reason rather than a boolean alone, so the bar never has to
// invent an explanation for a warning it is showing.
func (s Status) StrictSummary() (bool, string) {
	reasons := s.strictReasons()
	if len(reasons) == 0 {
		return true, ""
	}
	return false, joinReasons(reasons, false)
}

// strictReason is one thing that keeps a run from being strict: said in full,
// and in the few words a narrow row has room for. A lower news comes first
// where the row may be cut: what the operator has not been told before the
// standing posture, which the footer names as well.
type strictReason struct {
	full, short string
	news        int
	posture     bool
}

func joinReasons(reasons []strictReason, short bool) string {
	parts := make([]string, len(reasons))
	for i, r := range reasons {
		parts[i] = r.full
		if short {
			parts[i] = r.short
		}
	}
	return strings.Join(parts, "; ")
}

func (s Status) strictReasons() []strictReason {
	count := func(n int, noun string) string {
		if n != 1 {
			noun += "s"
		}
		return itoa(n) + " " + noun
	}
	var reasons []strictReason
	if effect := flags.DescribePosture(s.Posture); effect.Relaxed {
		r := strictReason{full: effect.Short, short: s.Posture + " posture", news: 5, posture: true}
		if s.Posture == flags.PostureYolo {
			// Second only to an unrun check: with every gate off, that is
			// news on every row.
			r.short, r.news = "all gates off", 1
		}
		reasons = append(reasons, r)
	}
	// The posture's own entry is not counted a second time while the posture
	// reason above already names it: "dev posture; 1 safety flag(s) off
	// default" described one setting as two problems.
	if weak := beyondPosture(s.Posture, s.Weakened); len(weak) > 0 {
		reasons = append(reasons, strictReason{full: count(len(weak), "safety flag") + " off default",
			short: count(len(weak), "flag") + " off", news: 4})
	}
	unrun, outcomes := ui.SplitDegraded(beyondPostureDegraded(s.Posture, s.Degraded))
	if n := len(unrun); n > 0 {
		reasons = append(reasons, strictReason{full: count(n, "check") + " could not run",
			short: count(n, "check") + " unrun", news: 0})
	}
	if n := len(outcomes); n > 0 {
		reasons = append(reasons, strictReason{full: count(n, "caveat"), short: count(n, "caveat"), news: 2})
	}
	if s.Grants > 0 {
		reasons = append(reasons, strictReason{full: count(s.Grants, "override") + " applied",
			short: count(s.Grants, "override"), news: 3})
	}
	return reasons
}

// strictStatement is the not-strict warning for one row width columns wide, as
// its lead and its reasons, the news first. A row too narrow for all of it
// gives up the posture sentence, then the long wording, and only then whatever
// Truncate cuts from the right. Yolo is never given up: "all gates off" stays
// where another posture is left to the footer.
func (s Status) strictStatement(width int) (lead, why string) {
	reasons := s.strictReasons()
	sort.SliceStable(reasons, func(i, j int) bool { return reasons[i].news < reasons[j].news })
	kept := reasons
	yolo := s.Posture == flags.PostureYolo
	if !yolo && len(reasons) > 1 {
		kept = slices.DeleteFunc(slices.Clone(reasons), func(r strictReason) bool { return r.posture })
	}
	full := joinReasons(reasons, false)
	if yolo {
		// The posture is already identified in the footer.
		full = strings.Replace(full, s.Posture+" posture: ", "", 1)
	}
	const said, terse = "not a strict run: ", "not strict: "
	short := joinReasons(kept, true)
	tries := [][2]string{{said, full}, {said, joinReasons(kept, false)}, {said, short}, {terse, short}}
	if yolo {
		tries = append(tries, [2]string{"", short})
	}
	for _, t := range tries {
		lead, why = t[0], t[1]
		if render.StringWidth(lead+why) <= width {
			break
		}
	}
	return lead, why
}

// AddDegraded adds a check to the session's list, once. The code graph states
// how many sites it did not record, so one check came with a new wording on
// every call and was counted as many. Only that leading number is folded, and
// the largest is kept: two texts that differ anywhere else may be two checks.
func AddDegraded(list []string, d string) []string {
	n, rest, counted := unrecordedSites(d)
	for i, have := range list {
		if have == d {
			return list
		}
		if m, r, ok := unrecordedSites(have); counted && ok && r == rest {
			if n > m {
				list[i] = d
			}
			return list
		}
	}
	return append(list, d)
}

// unrecordedSites reads "<n> unrecorded site(s) ...", the one degraded entry
// that carries a count; see completeness in devcouncil/graph_completeness.go.
func unrecordedSites(s string) (n int, rest string, ok bool) {
	num, rest, _ := strings.Cut(s, " ")
	if !strings.HasPrefix(rest, "unrecorded site(s)") {
		return 0, "", false
	}
	n, err := strconv.Atoi(num)
	return n, rest, err == nil
}

// beyondPostureDegraded drops the standing hard-rules-disabled marker when the
// session is in yolo posture, because the posture banner already states that
// hard rules are off. Any other check that did not run is always kept, and so
// is the marker itself under any other posture, where it is unexpected.
func beyondPostureDegraded(posture string, degraded []string) []string {
	if posture != flags.PostureYolo {
		return degraded
	}
	return withoutHardRulesMarker(degraded)
}

// withoutHardRulesMarker returns degraded without policy.hard_rules.disabled.
func withoutHardRulesMarker(degraded []string) []string {
	out := make([]string, 0, len(degraded))
	for _, d := range degraded {
		if !ui.IsOnlyHardRulesDisabled([]string{d}) {
			out = append(out, d)
		}
	}
	return out
}

const maxDegradedSummaryItemWidth = 72

// summarizeDegraded deduplicates, normalizes, and bounds a list of unrun checks
// to at most limit concise items plus a "+N more" indicator so secondary panels
// (Inspector Info, Dashboard preview) stay compact.
func summarizeDegraded(items []string, limit int) string {
	if limit <= 0 || len(items) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(items))
	unique := make([]string, 0, len(items))
	for _, raw := range items {
		s := strings.TrimSpace(ui.OneLine(raw))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		unique = append(unique, s)
	}
	if len(unique) == 0 {
		return ""
	}
	shown := unique
	extra := 0
	if len(unique) > limit {
		shown = unique[:limit]
		extra = len(unique) - limit
	}
	concise := make([]string, len(shown))
	for i, s := range shown {
		concise[i] = render.TruncateWidth(s, maxDegradedSummaryItemWidth, "…")
	}
	out := strings.Join(concise, ", ")
	if extra > 0 {
		out += ", +" + itoa(extra) + " more"
	}
	return out
}

// DrawStatusBar paints the identity row: what is enforcing, which model, which
// task, and what the session has spent.
//
// It says what the session is, not what it is doing. Whether a turn is running
// is on the working row above the composer (DrawActivity), next to where the
// operator is typing, so this row does not change shape as turns start and end.
//
// Everything on it is a segment with a rank, and a bar too narrow for all of
// them drops whole segments, least important first. It used to draw the right
// cluster in full and cut the left to whatever remained, which at sixty
// columns left the posture, an ellipsis, and a row of counters — the
// model and the task gone, and a branch name cut to its first letter at a
// hundred. The posture is never dropped, and the grant count goes last of
// the rest: both say how far this run's results can be trusted.
//
// spark is the recent tokens-per-tick series, drawn as a sparkline while a
// turn runs on a bar wide enough to spare the room.
func DrawStatusBar(b *render.Buffer, r render.Rect, th Theme, st Status, tick int, spark []float64, fxOn bool) {
	if r.Empty() {
		return
	}
	g := th.Glyphs()
	// On the screen's own ground, in the two quietest text colours. It was a
	// raised bar across the top row with the model in bold: the first thing in
	// the frame, saying what does not change from one turn to the next. What
	// does need seeing — a grant, a posture that is not strict —
	// is still drawn strong, and is the only thing on the row that is.
	bg := th.Bg
	base := render.Style{Fg: th.FgSubtle, Bg: bg}
	name := render.Style{Fg: th.FgMuted, Bg: bg}
	strong := render.Style{Fg: th.Fg, Bg: bg, Attrs: render.Bold}
	if th.reducedPalette() {
		// One dark grey is all a sixteen-colour terminal has for both.
		base = name
	}
	b.Fill(r, ' ', base)

	type segment struct {
		line render.Line
		// rank orders what goes first when the bar is too narrow: the highest
		// rank is dropped first, and rank 0 is never dropped.
		rank  int
		right bool
	}
	var segs []segment
	put := func(rank int, right bool, l render.Line) {
		segs = append(segs, segment{line: l, rank: rank, right: right})
	}

	// Posture is first, because it is the single fact that changes what
	// everything else on this bar means.
	// Three weights for three answers to "is this run enforcing?": quiet for
	// strict, which is the usual case; the text colour in bold for a posture
	// that still records what it demoted; the failure colour for one that has
	// stopped asking. yolo is not a louder dev — an operator glancing at the
	// bar has to be able to tell the two apart without reading.
	// It is a word, not a block of colour behind one: a filled chip was the
	// brightest thing on the screen and said one word.
	postureStyle := th.PostureStyle(st.Posture)
	put(0, false, render.Styled(g.OrDash(st.Posture), postureStyle))

	if st.TaskID != "" {
		put(2, false, render.Styled(st.TaskID, render.Style{Fg: th.Info, Bg: bg, Attrs: render.Bold}))
	}
	if st.Model != "" {
		put(3, false, render.Styled(st.Model, name))
	}
	if st.WorkspaceRoot != "" {
		ws := compactWorkspaceName(st.WorkspaceRoot)
		if ws != "" {
			put(6, false, render.Styled(ws, base))
		}
	}
	if st.GitBranch != "" {
		if br := compactStatusText(st.GitBranch); br != "" {
			put(7, false, render.Styled(br, base))
		}
	}
	if st.IndexHealth != "" {
		put(8, false, render.Styled(st.IndexHealth, base))
	}
	if st.StatelessReasoning != "" {
		put(11, false, render.Styled("stateless reasoning", base))
	}
	if label := formatScheduleStatus(st); label != "" {
		style := render.Style{Fg: th.Info, Bg: bg}
		rank := 4
		if isCriticalDaemonAlert(st) {
			style = strong
			rank = 1
		}
		put(rank, false, render.Styled(label, style))
	}

	// Right-hand cluster: what the session has spent and leaned on.
	if st.Busy && len(spark) > 2 {
		put(10, true, render.Sparkline(spark, render.Style{Fg: th.AccentDim, Bg: bg}))
	}
	if st.InputTokens > 0 || st.OutputTokens > 0 {
		put(5, true, render.Styled(compactCount(st.InputTokens)+g.ArrowDown+" "+compactCount(st.OutputTokens)+g.ArrowUp, base))
	}
	if st.Grants > 0 {
		put(1, true, render.Styled(g.Granted+" "+itoa(st.Grants)+" granted",
			strong))
	}
	if st.Sessions > 1 && !st.TabBarVisible {
		put(9, true, render.Styled(itoa(st.Sessions)+" sessions", base))
	}

	sep := render.Styled("  "+g.Dot+"  ", render.Style{Fg: th.FgSubtle, Bg: bg})
	join := func(right bool) render.Line {
		var out render.Line
		for i, s := range segs {
			if s.right != right {
				continue
			}
			switch {
			case len(out) == 0:
				if !right {
					out = out.Append(" ", base)
				}
			case right:
				out = out.Append("  ", base)
			case i > 0 && segs[i-1].rank == 0:
				out = out.Append("  ", base)
			default:
				out = out.Concat(sep)
			}
			out = out.Concat(s.line)
		}
		if right && len(out) > 0 {
			out = out.Append(" ", base)
		}
		return out
	}
	for {
		left, right := join(false), join(true)
		if left.Width()+right.Width()+1 <= r.W {
			left.Draw(b, r.X, r.Y)
			right.Draw(b, r.Right()-right.Width(), r.Y)
			return
		}
		drop := -1
		for i, s := range segs {
			if s.rank > 0 && (drop < 0 || s.rank > segs[drop].rank) {
				drop = i
			}
		}
		if drop < 0 {
			// Only the chip is left and the bar is narrower than it.
			left.Truncate(r.W).Draw(b, r.X, r.Y)
			return
		}
		segs = slices.Delete(segs, drop, drop+1)
	}
}

// DrawActivity paints the working row: what the turn is doing, for how long,
// and how to stop it.
//
// It sits directly above the composer. A turn in progress was a spinner on the
// status bar at the far edge of the screen from where the operator is typing
// and from where the reply is arriving, and the first thing a narrow bar
// dropped. fxOn gates the motion: the pulse on the label, the marquee on a
// label too long for the row, and the Fold M ribbon standing in for the
// spinner. The spinner itself is not gated. It is how a running turn is told
// from a hung one, so with motion off it is what is drawn.
func DrawActivity(b *render.Buffer, r render.Rect, th Theme, st Status, tick int, fxOn bool) {
	if r.Empty() || !st.Busy {
		return
	}
	g := th.Glyphs()
	b.Fill(r, ' ', th.Base())

	expectedWait := st.WaitPhase != "" && st.WaitSecs > 0
	label := st.BusyLabel
	switch {
	case st.WaitPhase == "retrying" && st.WaitSecs > 0:
		label = "retrying in " + itoa(st.WaitSecs) + "s"
		if st.WaitAttempt > 0 && st.WaitMaxAttempts > 0 {
			label += " (attempt " + itoa(st.WaitAttempt) + "/" + itoa(st.WaitMaxAttempts) + ")"
		}
	case st.WaitPhase == "compacting" && st.WaitSecs > 0:
		label = "compacting context"
	case label == "":
		label = "working"
	}
	if !expectedWait {
		switch {
		case st.StallSecs >= stallWarnSecs:
			label = label + " (no response " + itoa(st.StallSecs) + "s)"
		case st.StallSecs >= 15:
			label = label + " (waiting on provider " + itoa(st.StallSecs) + "s)"
		}
	}
	// A turn that has gone quiet for half a minute is said in bold, not in a
	// colour: it may be a slow step, and only the count beside it says how slow.
	fg := th.Accent
	labelFg := th.Fg
	var labelAttrs render.Attr
	if !expectedWait && st.StallSecs >= stallWarnSecs {
		labelAttrs = render.Bold
	}
	meta := "ctrl+c to interrupt"
	if st.BusySecs > 0 {
		meta = elapsed(st.BusySecs) + " " + g.Dot + " " + meta
	}
	meta = "  (" + meta + ")"
	// The lead is the spinner, or the Fold M ribbon where the ribbon can do the
	// spinner's job. The ribbon is wider than the gutter, so it takes the
	// spinner's place only where the row still fits whole with it, label and note
	// both: on a row already too short for those, the decoration is not worth the
	// room. This is decided on the label as it reads, before it is scrolled.
	lead := render.Styled(render.Spinner(g.Spinner, tick), render.Style{Fg: fg, Bg: th.Bg, Attrs: render.Bold})
	if pad := gutter - lead.Width(); pad > 0 {
		lead = lead.Append(strings.Repeat(" ", pad), th.Base())
	}
	if ribbon := busyRibbon(th, st, th.Bg, tick, fxOn); ribbon != nil &&
		ribbon.Width()+render.StringWidth(label)+render.StringWidth(meta) <= r.W {
		lead = ribbon
	}
	if fxOn {
		// The label breathes, and one that outgrows the row scrolls rather
		// than truncating — a phase like "waiting on the gate, retrying" is
		// the difference between a stall and a slow step. It has the row less
		// the lead and the note after it, and is not scrolled while it fits in that.
		labelFg = th.FgMuted.Blend(labelFg, 0.55+fx.Pulse(tick, 16)*0.45)
		label = fx.Marquee(label, max(r.W-lead.Width()-render.StringWidth(meta), 8), tick)
	}
	line := lead.Append(label, render.Style{Fg: labelFg, Bg: th.Bg, Attrs: labelAttrs})
	line = line.Append(meta, th.Subtle())
	line.Truncate(r.W).Draw(b, r.X, r.Y)
}

// elapsed writes a running time the way a person reads one off a clock: seconds
// alone under a minute, then minutes with the seconds padded so the row does
// not change width as it counts.
func elapsed(secs int) string {
	if secs < 60 {
		return itoa(secs) + "s"
	}
	s := itoa(secs % 60)
	if len(s) < 2 {
		s = "0" + s
	}
	if secs < 3600 {
		return itoa(secs/60) + "m " + s + "s"
	}
	m := itoa(secs / 60 % 60)
	if len(m) < 2 {
		m = "0" + m
	}
	return itoa(secs/3600) + "h " + m + "m"
}

// busyRibbon is the mark as the busy indicator: the one-line ribbon with light
// running round it, and the cell after it. It returns nil when the mark cannot
// do that job, and the caller keeps the spinner.
//
// A busy indicator has to move, and the ribbon's only motion is colour. So it
// is used only when it has a colour to move toward: animation on, a terminal
// that draws the blocks, and a theme that lends a glint, which the
// sixteen-colour one does not. That choice is made from the theme's own
// colours and not from a stall, so a stall cannot change it. The caller's width
// rule still can: a row that stops fitting whole part way through a turn,
// because the stall label appeared or a counter grew, goes back to the spinner.
//
// A turn that has gone quiet for half a minute is said in bold, not in a colour
// (see DrawActivity: the label goes bold), and the mark says the same thing the
// same way: it keeps its place and its colours and its cells go bold. The
// terminal UI has no warning colour left to turn it.
//
// bg is the background of the row the mark is set in.
func busyRibbon(th Theme, st Status, bg render.Color, tick int, fxOn bool) render.Line {
	faces := th.Logo()
	if !fxOn || !th.LogoBlocks() || faces.Glint.IsDefault() {
		return nil
	}
	// The ribbon's slanted blocks are half empty, so each face is drawn on the
	// background of the row it is set in, whatever the theme's own logo faces say.
	faces.Lit.Bg, faces.Shade.Bg = bg, bg
	mark := logo.Ribbon(faces, logo.Motion{Live: true, Tick: tick, Working: true})
	if st.StallSecs >= stallWarnSecs {
		for i := range mark {
			mark[i].Style.Attrs |= render.Bold
		}
	}
	return mark.Append(" ", render.Style{Bg: bg})
}

// DrawStrictBanner paints the persistent warning that this run's results are
// not strict, or nothing when they are.
//
// It occupies a row of its own rather than being folded into the status line.
// The distinction it carries — that a green result here was produced under
// relaxed settings — is exactly the one that gets lost when it is abbreviated.
func DrawStrictBanner(b *render.Buffer, r render.Rect, th Theme, st Status) {
	if r.Empty() {
		return
	}
	if strict, _ := st.StrictSummary(); strict {
		return
	}
	g := th.Glyphs()
	// In the warning colour on the screen's own background. It was a bar of
	// that colour from edge to edge, which a reader's eye went back to on every
	// frame of a session that had nothing new to say there; the row of its own
	// and the mark are what keep it from being missed.
	warn := th.Status(StatusWarn)
	b.Fill(r, ' ', th.Base())
	// Keep the consequences and check counts in view on a single line.
	mark := " " + g.Warn + " "
	lead, why := st.strictStatement(r.W - render.StringWidth(mark))
	render.Styled(mark+lead, warn.With(render.Bold)).
		Append(why, warn).
		Truncate(r.W).Draw(b, r.X, r.Y)
}

// DrawShortcutBar paints the contextual key hints.
func DrawShortcutBar(b *render.Buffer, r render.Rect, th Theme, ctx Context, extra ...string) {
	if r.Empty() {
		return
	}
	line, fill := shortcutLine(th, ctx, false, false, r.W, extra...)
	b.Fill(r, ' ', fill)
	line.Truncate(r.W).Draw(b, r.X, r.Y)
}

// DrawFooter paints the one row under the composer: what the session is on the
// left, and the keys of the moment on the right.
//
// The posture is never given up: it is the one fact that changes what the rest
// of the screen means, so the keys are cut to leave it room. After it the keys
// and the notices beside them come first. They say what the operator can do
// next and what just changed — more approvals waiting, a transcript scrolled
// back — and the rest of the status gives up segments to make room for them,
// as it does on any narrow row.
func DrawFooter(b *render.Buffer, r render.Rect, th Theme, st Status, ctx Context, tick int, spark []float64, fxOn bool, extra ...string) {
	if r.Empty() {
		return
	}
	posture := 1 + render.StringWidth(th.Glyphs().OrDash(st.Posture)) + 2
	// The keys leave room for the posture and the model. With the transcript
	// focused there are eight of them, and given the whole row they left the
	// status its posture alone, so the model came and went with the focus.
	// What does not fit is behind F1, as it always was. A notice outranks the
	// model: it says what just changed, and the model has not.
	keep := posture
	if isCriticalDaemonAlert(st) {
		if label := formatScheduleStatus(st); label != "" {
			keep += render.StringWidth(label) + 4
		}
	}
	if st.Model != "" {
		keep += render.StringWidth(st.Model) + 2
	}
	budget := r.W - keep
	notices := 0
	for _, s := range extra {
		notices += 1 + render.StringWidth(s)
	}
	budget = min(max(budget, notices), r.W-posture)
	hints, fill := shortcutLine(th, ctx, st.Multiline, st.ApprovalHasDiff, budget, extra...)
	b.Fill(r, ' ', fill)
	if hints.Width() > budget {
		hints = hints.Truncate(max(budget, 0))
	}
	if r.W < sparkFrom {
		// The throughput sparkline is for a row with room to spare, measured
		// on the whole row and not on the status's share of it.
		spark = nil
	}
	room := r.W - hints.Width() - 1
	DrawStatusBar(b, render.Rect{X: r.X, Y: r.Y, W: room, H: 1}, th, st, tick, spark, fxOn)
	hints.Draw(b, r.Right()-hints.Width()-1, r.Y)
}

// drawModalFooter paints the session status bar while a modal owns keyboard
// focus, keeping only urgent non-shortcut notices (such as pending approval
// counts) and omitting all shortcut hints including F1 more.
func drawModalFooter(b *render.Buffer, r render.Rect, th Theme, st Status, tick int, spark []float64, fxOn bool, notices ...string) {
	if r.Empty() {
		return
	}
	if len(notices) == 0 {
		DrawStatusBar(b, r, th, st, tick, spark, fxOn)
		return
	}
	posture := 1 + render.StringWidth(th.Glyphs().OrDash(st.Posture)) + 2
	budget := max(r.W-posture, 0)
	bg := th.Bg
	fill := render.Style{Fg: th.FgSubtle, Bg: bg}
	if th.monochrome() {
		fill.Attrs |= render.Dim
	}
	line := render.Line{}
	for _, s := range notices {
		line = line.Append(" "+s, render.Style{Fg: th.FgMuted, Bg: bg, Attrs: render.Italic})
	}
	if line.Width() > budget {
		line = line.Truncate(budget)
	}
	if line.Width() == 0 {
		DrawStatusBar(b, r, th, st, tick, spark, fxOn)
		return
	}
	b.Fill(r, ' ', fill)
	if r.W < sparkFrom {
		spark = nil
	}
	room := max(r.W-line.Width()-1, 0)
	DrawStatusBar(b, render.Rect{X: r.X, Y: r.Y, W: room, H: 1}, th, st, tick, spark, fxOn)
	line.Draw(b, r.Right()-line.Width()-1, r.Y)
}

// sparkFrom is the narrowest footer that draws the throughput sparkline.
const sparkFrom = 110

// shortcutLine is the key hints for a context, cut to width, and the style the
// rest of their row is filled with.
func shortcutLine(th Theme, ctx Context, multiline, approvalHasDiff bool, width int, extra ...string) (render.Line, render.Style) {
	r := render.Rect{W: width, H: 1}
	// The one row of key hints, and the quietest row on the screen: the key in
	// the secondary text colour, its label a step below, and space between
	// items instead of a rule. In the brand colour and bold, with a bar between
	// each, it was the loudest thing in the frame and said the least.
	bg := th.Bg
	keyStyle := render.Style{Fg: th.FgMuted, Bg: bg}
	labelStyle := render.Style{Fg: th.FgSubtle, Bg: bg}
	sep := render.Style{Fg: th.FgSubtle, Bg: bg}
	if th.monochrome() {
		// Nothing but weight tells a key from its label without colour.
		keyStyle.Attrs |= render.Bold
		labelStyle.Attrs |= render.Dim
	}
	line := render.Line{}
	for _, s := range extra {
		line = line.Append(" "+s, render.Style{Fg: th.FgMuted, Bg: bg, Attrs: render.Italic})
	}
	hints := hintsForStatus(ctx, multiline, approvalHasDiff)
	drawn := false
	for i, bd := range hints {
		if bd.Label == "" || len(bd.Keys) == 0 {
			continue
		}
		itemLine := render.Line{}
		if line.Width() > 0 {
			itemLine = itemLine.Append("   ", sep)
		} else {
			itemLine = itemLine.Append(" ", sep)
		}
		itemLine = itemLine.Append(bd.Keys[0], keyStyle).Append(" "+bd.Label, labelStyle)
		if line.Width()+itemLine.Width() > r.W-12 && i < len(hints)-1 {
			break
		}
		line = line.Concat(itemLine)
		drawn = true
		if line.Width() > r.W {
			break
		}
	}
	// Always, not only when the row ran out: the row names the keys of the
	// moment and never all of them, so the way to the rest is part of it.
	// During CtxApproval, ApprovalCard owns all keyboard hints and the footer
	// is reserved for session status and urgent notices. A row too narrow for
	// any other key still names this one if it fits.
	if ctx != CtxApproval && (r.W > 25 || !drawn) {
		more := render.Styled("   ", sep).Append("F1", keyStyle).Append(" more", labelStyle)
		if line.Width()+more.Width() <= r.W {
			line = line.Concat(more)
		}
	}
	return line, labelStyle
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func compactStatusText(s string) string {
	clean := ui.Sanitize(s)
	clean = strings.ReplaceAll(clean, "\n", " ")
	clean = strings.ReplaceAll(clean, "\r", " ")
	clean = strings.ReplaceAll(clean, "\t", " ")
	return strings.TrimSpace(clean)
}

func compactWorkspaceName(root string) string {
	clean := compactStatusText(root)
	if clean == "" {
		return ""
	}
	cleaned := filepath.Clean(clean)
	base := filepath.Base(cleaned)
	if base == "." || base == "/" || base == `\` {
		return cleaned
	}
	return base
}

// compactCount renders a token count in a fixed handful of characters, so the
// bar's layout does not shift as a turn runs.
func compactCount(n int) string {
	switch {
	case n < 1000:
		return itoa(n)
	case n < 1000000:
		return itoa(n/1000) + "." + itoa((n%1000)/100) + "k"
	}
	return itoa(n/1000000) + "." + itoa((n%1000000)/100000) + "M"
}

// TabRef records where a tab was drawn for mouse hit testing.
type TabRef struct {
	SessionIndex int
	IsNewButton  bool
	Rect         render.Rect
}

// DrawSessionTabBar paints the top session tab strip.
func DrawSessionTabBar(b *render.Buffer, r render.Rect, th Theme, views []*AgentView, active int, tick int) []TabRef {
	if r.Empty() || len(views) == 0 {
		return nil
	}
	g := th.Glyphs()
	bg := th.BgRaised
	b.Fill(r, ' ', render.Style{Fg: th.FgMuted, Bg: bg})

	if r.W <= 2 {
		return nil
	}
	if active < 0 {
		active = 0
	} else if active >= len(views) {
		active = len(views) - 1
	}

	usableW := r.W - 2 // 1 col left margin + 1 col right margin
	tabBudget := usableW

	type tabSpec struct {
		badge      string
		badgeStyle render.Style
		tabStyle   render.Style
		title      string
		chromeW    int // leading space + badge + trailing space
		fullW      int
	}
	specs := make([]tabSpec, len(views))
	totalFullW := 0
	for i, v := range views {
		selected := i == active
		styleFor := func(s render.Style) render.Style {
			if selected {
				return th.SelectionStyle(s)
			}
			return s
		}

		tabStyle := render.Style{Fg: th.FgMuted, Bg: bg}
		if selected {
			tabStyle = th.SelectionStyle(render.Style{Fg: th.Fg, Bg: bg, Attrs: render.Bold})
		}

		// Status glyph for session state
		badge := g.Bullet + " "
		badgeStyle := styleFor(render.Style{Fg: th.FgSubtle, Bg: bg})
		if v.Approval() != nil {
			badge = g.Warn + " "
			badgeStyle = styleFor(render.Style{Fg: th.Fg, Bg: bg, Attrs: render.Bold})
		} else if v.Error() != "" {
			badge = g.Block + " "
			badgeStyle = styleFor(render.Style{Fg: th.Danger, Bg: bg, Attrs: render.Bold})
		} else if v.Status.Busy {
			badge = render.Spinner(g.Spinner, tick) + " "
			badgeStyle = styleFor(render.Style{Fg: th.Accent, Bg: bg, Attrs: render.Bold})
		} else if selected {
			badge = g.Caret + " "
			badgeStyle = styleFor(render.Style{Fg: th.Accent, Bg: bg, Attrs: render.Bold})
		}

		title := itoa(i+1) + ":" + v.ID
		if v.Title != "" {
			title = itoa(i+1) + ":" + v.Title
		}
		chromeW := 2 + render.StringWidth(badge)
		fullW := chromeW + render.StringWidth(title)
		specs[i] = tabSpec{
			badge:      badge,
			badgeStyle: badgeStyle,
			tabStyle:   tabStyle,
			title:      title,
			chromeW:    chromeW,
			fullW:      fullW,
		}
		totalFullW += fullW
		if i > 0 {
			totalFullW++
		}
	}

	// overflowWidth computes the width of the "+N [⚠M]" overflow indicator (plus
	// its leading 1-column gap) when only [start, end] are rendered.
	overflowWidth := func(start, end int) (hidden, hiddenApprovals, width int) {
		hidden = len(views) - (end - start + 1)
		if hidden <= 0 {
			return 0, 0, 0
		}
		for j, v := range views {
			if j >= start && j <= end {
				continue
			}
			if v.Approval() != nil {
				hiddenApprovals++
			}
		}
		ov := "+" + itoa(hidden)
		if hiddenApprovals > 0 {
			ov += " " + g.Warn + itoa(hiddenApprovals)
		}
		return hidden, hiddenApprovals, 1 + render.StringWidth(ov)
	}

	start, end := 0, len(views)-1
	widths := make([]int, len(views))
	if totalFullW <= tabBudget {
		for i := range specs {
			widths[i] = specs[i].fullW
		}
	} else {
		// Window around active and truncate long titles before dropping tabs.
		const targetCap = 14
		cappedW := func(i int) int {
			if specs[i].fullW < targetCap {
				return specs[i].fullW
			}
			return targetCap
		}
		start, end = active, active
		// Expand alternating right and left around active while each additional
		// tab (at capped width) plus the remaining overflow badge fits.
		for step := 0; start > 0 || end < len(views)-1; step++ {
			grew := false
			tryExpand := func(ns, ne int) bool {
				_, _, ovW := overflowWidth(ns, ne)
				need := 0
				for k := ns; k <= ne; k++ {
					need += cappedW(k)
					if k > ns {
						need++
					}
				}
				if need+ovW <= tabBudget {
					start, end = ns, ne
					return true
				}
				return false
			}
			if step%2 == 0 {
				if end+1 < len(views) && tryExpand(start, end+1) {
					grew = true
				} else if start-1 >= 0 && tryExpand(start-1, end) {
					grew = true
				}
			} else {
				if start-1 >= 0 && tryExpand(start-1, end) {
					grew = true
				} else if end+1 < len(views) && tryExpand(start, end+1) {
					grew = true
				}
			}
			if !grew {
				break
			}
		}

		_, _, ovW := overflowWidth(start, end)
		availForTabs := tabBudget - ovW
		if availForTabs < 1 {
			availForTabs = tabBudget
		}
		used := 0
		for k := start; k <= end; k++ {
			widths[k] = cappedW(k)
			used += widths[k]
			if k > start {
				used++
			}
		}
		if used > availForTabs {
			// Single active tab exceeds remaining width: shrink to fit.
			widths[active] = max(1, availForTabs)
		} else if slack := availForTabs - used; slack > 0 {
			// Give leftover budget back toward untruncated titles, active first.
			grow := func(k int) {
				if slack <= 0 {
					return
				}
				want := specs[k].fullW - widths[k]
				if want <= 0 {
					return
				}
				if want > slack {
					want = slack
				}
				widths[k] += want
				slack -= want
			}
			grow(active)
			for d := 1; slack > 0 && (active-d >= start || active+d <= end); d++ {
				if active+d <= end {
					grow(active + d)
				}
				if active-d >= start {
					grow(active - d)
				}
			}
		}
	}

	ellipsis := "…"
	if !th.Unicode {
		ellipsis = "..."
	}

	var tabs []TabRef
	curX := r.X + 1
	for i := start; i <= end; i++ {
		sp := specs[i]
		title := sp.title
		maxTitleW := widths[i] - sp.chromeW
		if maxTitleW < 1 {
			title = ""
		} else if render.StringWidth(title) > maxTitleW {
			title = render.TruncateWidth(title, maxTitleW, ellipsis)
		}
		tabLine := render.Styled(" ", sp.tabStyle).
			Append(sp.badge, sp.badgeStyle).
			Append(title+" ", sp.tabStyle).
			Truncate(widths[i])

		w := tabLine.Width()
		if curX+w > r.Right() {
			break
		}
		tabRect := render.Rect{X: curX, Y: r.Y, W: w, H: 1}
		tabLine.Draw(b, curX, r.Y)
		tabs = append(tabs, TabRef{SessionIndex: i, Rect: tabRect})
		curX += w + 1
	}

	// Never drop overflow tabs silently: show +N overflow and surface any
	// off-screen session waiting on human approval.
	hidden, hiddenApprovals, _ := overflowWidth(start, end)
	if hidden > 0 && curX < r.Right()-1 {
		ov := render.Styled("+"+itoa(hidden), render.Style{Fg: th.FgMuted, Bg: bg})
		if hiddenApprovals > 0 {
			ov = ov.Append(" "+g.Warn+itoa(hiddenApprovals), render.Style{Fg: th.Danger, Bg: bg, Attrs: render.Bold})
		}
		ov = ov.Truncate(r.Right() - curX - 1)
		ov.Draw(b, curX, r.Y)
		curX += ov.Width() + 1
	}

	// "+ New" tab button
	newW := 7
	if curX+newW <= r.Right()-1 {
		newRect := render.Rect{X: curX, Y: r.Y, W: newW, H: 1}
		render.Styled(" + ", render.Style{Fg: th.Accent, Bg: bg, Attrs: render.Bold}).
			Append("New ", render.Style{Fg: th.FgSubtle, Bg: bg}).Draw(b, curX, r.Y)
		tabs = append(tabs, TabRef{IsNewButton: true, Rect: newRect})
		curX += newW + 1
	}

	// Right side hints are drawn only from leftover width after tabs and "+ New"
	// when no tabs are hidden, with at least a 2-column gap after curX.
	if hidden == 0 {
		dot := "  " + g.Dot + "  "
		hintStyle := render.Style{Fg: th.FgSubtle, Bg: bg}
		fullHint := render.Styled("ctrl+t next"+dot+"ctrl+s switch"+dot+"ctrl+g all", hintStyle)
		compactHint := render.Styled("ctrl+t next"+dot+"ctrl+s switch", hintStyle)
		leftover := r.Right() - 1 - curX
		switch {
		case leftover >= fullHint.Width()+2:
			fullHint.Draw(b, r.Right()-fullHint.Width()-1, r.Y)
		case leftover >= compactHint.Width()+2:
			compactHint.Draw(b, r.Right()-compactHint.Width()-1, r.Y)
		}
	}

	return tabs
}
