package tui

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func itoa(n int) string { return strconv.Itoa(n) }

// Verbosity controls how much routine diagnostic chatter the transcript shows.
// VerbosityQuiet (the default) hides routine healthy index reports and repeated
// same-target stateless-reasoning notices while retaining every entry in
// Scrollback.entries. VerbosityVerbose reveals all retained routine entries.
type Verbosity int

const (
	VerbosityQuiet Verbosity = iota
	VerbosityVerbose
)

// String returns the human-readable name of the verbosity tier.
func (v Verbosity) String() string {
	if v == VerbosityVerbose {
		return "verbose"
	}
	return "quiet"
}

// isNonSuppressible enforces the hard safety/degradation visibility invariant:
// any entry carrying degradation, weakened posture/flags, a grant, a demotion,
// an error, a policy verdict, or an approval resolution is never suppressed in
// any verbosity tier.
func isNonSuppressible(ev ui.Event) bool {
	if len(ev.Degraded) > 0 || len(ev.Weakened) > 0 ||
		ev.GrantID != "" || ev.EarlierGrants > 0 || ev.Demoted != "" || ev.IsError {
		return true
	}
	switch ev.Kind {
	case ui.KindError, ui.KindPolicy, ui.KindApprovalDone:
		return true
	}
	return false
}

// isRoutineIndexReport reports whether ev is a routine healthy repository index
// report (no degradation or error) that can be suppressed in Quiet mode while
// its summary lives in persistent chrome.
func isRoutineIndexReport(ev ui.Event) bool {
	if isNonSuppressible(ev) || ev.Kind != ui.KindReport {
		return false
	}
	return strings.HasPrefix(ev.Text, "repository index current")
}

// isRoutineQualificationReport reports whether ev is a posture-only end-of-turn
// qualification report that can be suppressed in Quiet mode: every call in it was
// allowed by a mode the user chose. Verbose mode shows it.
func isRoutineQualificationReport(ev ui.Event) bool {
	return !isNonSuppressible(ev) && ev.Kind == ui.KindReport && ev.QualificationKind == ui.QualificationPosture
}

const (
	provenanceReplayMid    = " replayed without their reasoning: "
	provenanceReplaySuffix = " has no way to carry its own back"
)

// sameTargetProvenanceModel extracts the provider/model name from a non-degraded
// same-target ProvenanceDropped notice emitted by ui.Project. Cross-model and
// unnamed drops carry Degraded and are always non-suppressible.
func sameTargetProvenanceModel(ev ui.Event) (string, bool) {
	if isNonSuppressible(ev) || ev.Kind != ui.KindNotice {
		return "", false
	}
	mid := strings.Index(ev.Text, provenanceReplayMid)
	if mid < 0 || !strings.HasSuffix(ev.Text, provenanceReplaySuffix) {
		return "", false
	}
	model := strings.TrimSpace(ev.Text[mid+len(provenanceReplayMid) : len(ev.Text)-len(provenanceReplaySuffix)])
	if model == "" {
		return "", false
	}
	return model, true
}

// Scrollback is the transcript: a list of entries, a viewport over their
// rendered rows, and a selection.
//
// Two coordinate systems meet here and confusing them is the classic scrollback
// bug. Rows are what the viewport scrolls through, and there are many per
// entry once wrapping is applied. Entries are what selection and folding move
// between. Every public method says which one it works in.
type Scrollback struct {
	entries []*Entry

	// secrets is given to every entry; see scrub.go.
	secrets *credentials.Scrubber

	// scroll is the first visible row, counted from the top of the rendered
	// transcript.
	scroll int
	// follow keeps the viewport pinned to the newest row as events arrive. Any
	// manual scroll clears it; scrolling back to the bottom restores it. Without
	// this an operator who scrolls up to read something is dragged away from it
	// by the next event.
	follow bool
	// selected indexes entries, or -1 for no selection.
	selected int
	// selectedHeader distinguishes a work capsule header row (whose rowRef has
	// entry == start and capsuleStart == start) from the underlying entry at
	// index start when both are rendered.
	selectedHeader bool

	// MaxEntries bounds retention. Zero means unbounded.
	MaxEntries int
	// MaxBytes bounds retention by the text the entries hold. A count of
	// entries does not bound memory: one tool result can be megabytes, and the
	// entry bound alone let five thousand of them stand. Zero means unbounded.
	// The newest entry is never retired by it, so a single reply larger than
	// the bound is kept whole rather than cut out from under the reader.
	MaxBytes int
	// bytes is what the retained entries hold, kept current as entries arrive,
	// grow and retire so the bound does not rescan the transcript per event.
	bytes int
	// dropped counts entries retired by that bound. It is surfaced in the
	// viewport rather than kept private: a transcript that silently loses its
	// beginning is a transcript that cannot be used as evidence.
	dropped int

	// layout is the row index the last layout pass produced — the one the
	// last frame drew, unless a key handler has laid out since.
	layout []rowRef
	// slots keep the flattened row index at the two widths most recently laid
	// out at. Two, because a frame lays out at two widths whenever the
	// transcript is shorter than the pane: once without the scrollbar column
	// to learn that none is needed, and again at the full width it then draws
	// at. A single cache keyed on width was evicted twice every frame by that,
	// idle ticks included, and every entry was re-rendered with it.
	slots [2]layoutSlot
	// slotUse orders the slots by recency; the older one is the one a third
	// width replaces.
	slotUse [2]uint64
	useTick uint64

	// view is the rect the last frame drew into, and viewW the width that frame
	// laid the content out at.
	//
	// Kept here so callers stop passing their own guesses. A click handler and
	// a key handler each recomputing the transcript's geometry is two chances
	// to disagree with the frame the operator is actually looking at, and the
	// symptom — a click selecting the wrong row, a page-down overshooting — is
	// one nobody reports as a geometry bug.
	view  render.Rect
	viewW int
	// pad is the blank rows the last frame put above the content to bottom-align
	// it. Stored rather than recomputed in the hit test, because two copies of
	// the same offset is two chances for a click to land a row out.
	pad int
	// barCol is the screen column the last frame's scrollbar occupied, or -1
	// when nothing was scrollable enough to draw one. The click handler grabs
	// the thumb on that column rather than treating it as transcript text.
	barCol int

	// Search state.
	searchQuery string
	matches     []int
	matchIdx    int

	// StackWork groups runs of intermediate work entries (thoughts, tool calls,
	// tool results, sub-agent activity) within a turn into one collapsible
	// workCapsule row, while keeping policy/failure/grant rows pinned visibly.
	StackWork bool
	// Verbosity controls whether routine non-degraded entries (healthy index
	// reports and repeated same-target provenance notices) are hidden (Quiet,
	// the default) or shown (Verbose).
	Verbosity Verbosity
	// seenProvenance tracks stateless-reasoning models whose initial
	// same-target provenance notice has already been shown in Quiet mode.
	seenProvenance map[string]bool
	// expandedCapsules records capsule start indices opened by the operator.
	expandedCapsules map[int]bool
	// sel holds an active cell-level mouse drag selection in layout-row space.
	sel        TextSelection
	selShifted bool
	dragX      int
	dragY      int
	// hoverEntry is the entry currently under the mouse pointer, or -1.
	hoverEntry int

	// openByID maps (Agent, CallID) to the index in entries of an open
	// KindToolStart carrying a non-empty CallID.
	openByID map[callKey]int
	// openByAgent tracks the indices in entries of open KindToolStart entries
	// per Agent in append order, for O(1) ambiguity checks and bounds maintenance.
	openByAgent map[string][]int
}

type callKey struct {
	agent string
	id    string
}

// rowRef points a rendered row back at the entry that produced it.
type rowRef struct {
	entry int
	line  render.Line
	// first marks the entry's opening row, which is where selection highlights
	// and fold markers anchor.
	first bool
	// gap marks the blank row that separates this entry from the one above. It
	// belongs to the layout and not to the entry's own rows, so an entry renders
	// the same wherever it sits and the row caches never hold a spacer.
	gap bool
	// capsuleStart is the start entry index of a workCapsule header row, or -1
	// for normal rows.
	capsuleStart int
	// softWrapped marks a continuation row produced by soft-wrapping the
	// preceding logical source line (no hard newline between rows[r-1] and rows[r]).
	softWrapped bool
	// softWrapSpace records that wrapping consumed a whitespace separator
	// between rows[r-1] and rows[r], so rejoining them should restore a space.
	softWrapSpace bool
	// wrapSpaces is the length of that separator; see rowMeta.
	wrapSpaces int
	// chromeCols is the leading display-column width of visual chrome on this
	// row (gutter, vertical rules, blockquote bars, diff line numbers/signs).
	chromeCols int
	// chrome and split are the row's label flag and side-by-side columns; see
	// rowMeta.
	chrome bool
	split  *splitMeta
}

// layoutSlot is the flattened row index at one width and theme.
//
// It is kept current a tail at a time. A streamed delta changes only the last
// entry, and rebuilding every row of a long transcript for it — once per frame
// for the length of a turn — was the bulk of what a frame cost.
type layoutSlot struct {
	rows        []rowRef
	width       int
	theme       string
	stackWork   bool
	verbosity   Verbosity
	selHeader   int
	hoverHeader int
	// valid is how many leading entries rows still describes correctly. Every
	// change to an entry's rendering lowers it to that entry's index; a layout
	// pass re-renders from there to the end and leaves the prefix alone.
	valid int
	used  bool
}

// NewScrollback builds an empty transcript.
func NewScrollback() *Scrollback {
	return &Scrollback{follow: true, selected: -1, hoverEntry: -1, MaxEntries: 5000, MaxBytes: DefaultMaxScrollbackBytes, barCol: -1}
}

// DefaultMaxScrollbackBytes is the text a transcript retains by default.
const DefaultMaxScrollbackBytes = 32 << 20

// entryBytes is what an entry retains, each byte of text once. A streamed
// entry keeps its text in Body, and its event's Text is the first piece of
// that same text, so only the body is counted for it. No fixed per-entry
// overhead is counted: the figure is the text held and nothing else.
func entryBytes(e *Entry) int {
	n := eventBytes(e.Event)
	if e.Body.Len() > 0 {
		n -= len(e.Event.Text)
	}
	return n + e.Body.Len()
}

// eventBytes is what an event holds that can be large: its text, tool
// arguments, diagnostic payload and the lists of strings it carries.
func eventBytes(ev ui.Event) int {
	n := len(ev.Text) + len(ev.Detail) + len(ev.Tool) + len(ev.Path) + len(ev.Arguments) + len(ev.Data)
	for _, list := range [][]string{ev.Choices, ev.Paths, ev.Findings, ev.SelectedTests} {
		for _, item := range list {
			n += len(item)
		}
	}
	for _, img := range ev.Images {
		n += len(img.Data) + len(img.MediaType) + len(img.Alt) + len(img.Source)
	}
	return n
}

// ScrollbarCol is the screen column of the last frame's scrollbar, or -1 when
// no scrollbar was drawn.
func (s *Scrollback) ScrollbarCol() int { return s.barCol }

// Len is the entry count.
func (s *Scrollback) Len() int { return len(s.entries) }

// Dropped reports how many entries the retention bound retired.
func (s *Scrollback) Dropped() int { return s.dropped }

// Following reports whether the viewport is pinned to the newest row.
func (s *Scrollback) Following() bool { return s.follow }

// Entries exposes the transcript, for the report and copy paths.
func (s *Scrollback) Entries() []*Entry { return s.entries }

// Selected returns the selected entry, or nil.
func (s *Scrollback) Selected() *Entry {
	if s.selected < 0 || s.selected >= len(s.entries) {
		return nil
	}
	return s.entries[s.selected]
}

// Append adds an event.
//
// Streamed assistant text is merged into the entry it continues rather than
// becoming one entry per delta — a turn produces hundreds of those, and each as
// its own entry would make the transcript unnavigable and the fold state
// meaningless.
func (s *Scrollback) Append(ev ui.Event) {
	// Not drawn. These kinds exist for the NDJSON face, and without this each
	// would become an entry with nothing to render; see ui.Kind.WireOnly.
	if ev.Kind.WireOnly() {
		return
	}
	if ev.Kind == ui.KindTurnEnd {
		// A turn's end has nothing to draw: it was an entry with an empty body,
		// which is a bullet on a row of its own after every turn. It still ends
		// whatever was arriving, so a thought the turn stopped on is collapsed.
		s.settleLastAt(ev.At)
		return
	}
	// A model's thinking streams as a reply does, and for the same reason is
	// one entry. Kept apart, each chunk was a row of its own and a sentence
	// broke wherever the provider happened to cut it. A sub-agent's stream is
	// never merged into this session's: the entry says whose it is.
	if (ev.Kind == ui.KindText || ev.Kind == ui.KindReasoning) && len(s.entries) > 0 {
		lastIdx := len(s.entries) - 1
		last := s.entries[lastIdx]
		if canCoalesceStream(last, ev) {
			if ev.Kind == ui.KindReasoning && ev.ReasoningState == ui.ReasoningOmitted && last.Body.Len() == 0 {
				last.Event.ReasoningState = ui.ReasoningOmitted
			}
			held := last.Body.Len()
			last.join(ev.Text)
			s.bytes += last.Body.Len() - held
			if !ev.At.IsZero() {
				last.until = ev.At
			}
			// The same rule foldable applies to a whole body, decided from the
			// delta alone. A body that held a line break or ran past the bound
			// still does once more text is added to it, so the answer only ever
			// flips one way, and testing the new text is all a flip can need.
			// Scanning the accumulated body instead made each delta cost the
			// length of the reply so far.
			if !last.Foldable {
				last.Foldable = strings.Contains(ev.Text, "\n") || last.Body.Len() > 200
			}
			last.Invalidate()
			if !s.reasoningHiddenInCollapsedCapsule(lastIdx, last) {
				s.changed(lastIdx)
			}
			s.enforceBounds()
			return
		}
	}

	// Blank text ahead of a reply shows nothing, and models that close their
	// thinking with a blank line put it between a thought and its call, where an
	// entry of its own would split one run of work in two.
	if ev.Kind == ui.KindText && !ev.Qualified() && !ev.IsError && strings.TrimSpace(ev.Text) == "" {
		s.settleLastAt(ev.At)
		return
	}

	if ev.Kind == ui.KindReasoning && ev.ReasoningState != ui.ReasoningStarted && ev.ReasoningState != ui.ReasoningRedacted {
		s.resolveStartedThought(ev)
		if ev.ReasoningState == ui.ReasoningOmitted {
			return
		}
	}

	// Only the last entry grows, so whatever was last has stopped.
	s.settleLastAt(ev.At)
	if ev.DiscardsPartial {
		s.discardPartialReasoning(ev.Agent)
	}
	// Only a following model operation establishes that a paragraph was
	// progress. Never shorten a streaming or final reply, code or a table.
	if n := len(s.entries); n > 0 && ev.Kind == ui.KindToolStart && !strings.HasPrefix(ev.Tool, "/") {
		prev := s.entries[n-1]
		if prev.Event.Kind == ui.KindText && prev.Event.Agent == ev.Agent && !prev.Event.Qualified() && !prev.Event.IsError && len(prev.text()) > 200 && !strings.ContainsAny(strings.TrimSpace(prev.text()), "\n|`│") {
			prev.progress = true
			s.changed(n - 1)
		}
	}
	e := &Entry{Event: ev, until: ev.At, secrets: s.secrets}
	if ev.Kind == ui.KindText || ev.Kind == ui.KindReasoning {
		e.Body.WriteString(ev.Text)
	}
	e.Foldable = foldable(ev)
	e.operator = ev.Kind == ui.KindToolStart && strings.HasPrefix(ev.Tool, "/")
	switch ev.Kind {
	case ui.KindSessionStart, ui.KindNotice, ui.KindReport, ui.KindPolicy:
		// A notice opens with its evidence folded: four rows of generation
		// numbers and node counts under every startup headline was the wall
		// an operator scrolled past to reach the prompt.
		e.Folded = e.Foldable
	case ui.KindReasoning:
		// Shown as it arrives, and collapsed by settle once it has stopped.
		e.live = true
	case ui.KindToolResult:
		// A result with a non-empty CallID pairs deterministically with the open
		// KindToolStart sharing (Agent, CallID). Without a CallID (e.g. slash
		// commands or legacy streams), pairing falls back to scanning backward
		// across other agents' entries and same-agent decisions while refusing
		// to guess when more than one call for ev.Agent is open.
		//
		// When the paired call is immediately adjacent (at == n-1), the result
		// absorbs the call's row so a call and its outcome stay one row. When
		// non-adjacent (at < n-1), the call keeps its own row in past tense,
		// while the result retains e.call for diff synthesis and call context.
		n := len(s.entries)
		at := s.matchCall(ev)
		if at >= 0 {
			call := s.entries[at]
			call.result = e
			e.call = call
			s.closeOpenCall(at, call.Event)
			if call.operator {
				// The output of a command the operator typed is the answer they are
				// waiting for; folded it read "Ran /doctor · 33 lines" until they
				// found the fold key. It stays Foldable so e/R/E still work.
				e.operator, e.Folded = true, false
			}
			if at == n-1 {
				call.absorbed = true
				call.Invalidate()
				s.changed(at)
				if s.selected == at && !s.selectedHeader {
					// The row the operator had selected is now this entry's.
					s.selected = n
				}
			} else {
				// The call keeps its row, which now says how it came out.
				e.under = s.onlySameAgentDecisions(at, n, ev.Agent)
				e.absorbed = s.restates(at, n, ev, e.under)
				if e.absorbed && !ev.IsError {
					if _, ok := extractFileEdit(call.Event, 0); ok {
						call.Foldable = true
						call.Folded = true
					}
				}
				call.Invalidate()
				s.changed(at)
			}
		}
		// Model tool results open folded so a large file read does not push the
		// reply off screen. Operator slash-command results (/doctor, /providers,
		// etc.) open unfolded because their output IS what the operator asked
		// to see; they remain Foldable so the operator can collapse them later.
		if !e.Foldable && commandText(e) != "" {
			e.Foldable = true
		}
		// Tool results carrying images open unfolded by default so screenshots
		// are immediately visible while remaining foldable with Enter/Space.
		e.Folded = e.Foldable && !isSlashCommand(e) && len(ev.Images) == 0
	}
	idx := len(s.entries)
	if !isNonSuppressible(ev) {
		if isRoutineIndexReport(ev) || isRoutineQualificationReport(ev) {
			e.quietHidden = true
		} else if model, ok := sameTargetProvenanceModel(ev); ok {
			if s.seenProvenance == nil {
				s.seenProvenance = map[string]bool{}
			}
			if s.seenProvenance[model] {
				e.quietHidden = true
			} else {
				s.seenProvenance[model] = true
			}
		}
	}
	s.entries = append(s.entries, e)
	if ev.Kind == ui.KindToolStart {
		s.trackOpenCall(idx, ev)
	}
	s.bytes += entryBytes(e)
	s.enforceBounds()
}

// enforceBounds retires the oldest entries until the transcript is within
// both bounds: the entry count, and the bytes it holds. The newest entry
// stays whatever its size, because retiring it would drop what is on screen.
func (s *Scrollback) enforceBounds() {
	drop := 0
	if s.MaxEntries > 0 && len(s.entries) > s.MaxEntries {
		drop = len(s.entries) - s.MaxEntries
	}
	held := s.bytes
	for _, e := range s.entries[:drop] {
		held -= entryBytes(e)
	}
	for s.MaxBytes > 0 && held > s.MaxBytes && drop < len(s.entries)-1 {
		e := s.entries[drop]
		held -= entryBytes(e)
		drop++
	}
	if drop == 0 {
		return
	}
	prevDropped := s.dropped
	if len(s.layout) > 0 {
		droppedRows := len(s.layout)
		for i, row := range s.layout {
			if row.entry >= drop && !row.gap {
				droppedRows = i
				break
			}
		}
		if droppedRows < len(s.layout) {
			trimmed := make([]rowRef, len(s.layout)-droppedRows)
			copy(trimmed, s.layout[droppedRows:])
			for i := range trimmed {
				trimmed[i].entry -= drop
				if trimmed[i].capsuleStart >= drop {
					trimmed[i].capsuleStart -= drop
				} else {
					trimmed[i].capsuleStart = -1
				}
			}
			s.layout = trimmed
		} else {
			s.layout = nil
		}
		if s.sel.Active || s.sel.Dragging {
			if droppedRows > 0 {
				if s.sel.AnchorRow < droppedRows || s.sel.EndRow < droppedRows || len(s.layout) == 0 {
					s.sel.Clear()
					s.selShifted = false
				} else {
					s.sel.AnchorRow -= droppedRows
					s.sel.EndRow -= droppedRows
					if s.sel.AnchorRow >= len(s.layout) || s.sel.EndRow >= len(s.layout) {
						s.sel.Clear()
						s.selShifted = false
					} else {
						s.selShifted = true
					}
				}
			}
		}
		if !s.follow {
			s.scroll -= droppedRows
			if prevDropped == 0 {
				s.scroll++
			}
			if s.scroll < 0 {
				s.scroll = 0
			}
		}
	} else if s.sel.Active || s.sel.Dragging {
		s.sel.Clear()
		s.selShifted = false
	}
	s.entries = append([]*Entry(nil), s.entries[drop:]...)
	s.bytes = held
	s.dropped += drop
	// Every row's entry index just shifted. Rewriting them in place would
	// work, but this happens once per new entry at the bound and rows are
	// cheap to re-gather from the entries' own caches; a second, subtler
	// path is not worth it.
	s.touch()
	if s.selected >= 0 {
		s.selected -= drop
		if s.selected < 0 {
			s.selected = -1
			s.selectedHeader = false
		}
	}
	// The hovered entry shifts with the rest, and is forgotten once it is gone.
	if s.hoverEntry >= 0 {
		s.hoverEntry -= drop
		if s.hoverEntry < 0 {
			s.hoverEntry = -1
		}
	}
	// These two run on every drop, whether or not an entry is selected: the
	// operator can expand a capsule and then move focus so selected is -1, and
	// the capsule's index still shifts.
	if len(s.expandedCapsules) > 0 {
		shifted := make(map[int]bool, len(s.expandedCapsules))
		for idx, open := range s.expandedCapsules {
			if open && idx >= drop {
				shifted[idx-drop] = true
			}
		}
		s.expandedCapsules = shifted
	}
	if len(s.matches) > 0 {
		kept := s.matches[:0]
		pruned := 0
		for _, idx := range s.matches {
			if idx < drop {
				pruned++
				continue
			}
			kept = append(kept, idx-drop)
		}
		if len(kept) == 0 {
			s.matches = nil
			s.matchIdx = 0
		} else {
			s.matches = kept
			s.matchIdx -= pruned
			if s.matchIdx < 0 {
				s.matchIdx = 0
			}
			if s.matchIdx >= len(s.matches) {
				s.matchIdx = len(s.matches) - 1
			}
		}
	}
	if len(s.openByID) > 0 {
		shifted := make(map[callKey]int, len(s.openByID))
		for k, idx := range s.openByID {
			if idx >= drop {
				shifted[k] = idx - drop
			}
		}
		s.openByID = shifted
	}
	if len(s.openByAgent) > 0 {
		shifted := make(map[string][]int, len(s.openByAgent))
		for agent, list := range s.openByAgent {
			var kept []int
			for _, idx := range list {
				if idx >= drop {
					kept = append(kept, idx-drop)
				}
			}
			if len(kept) > 0 {
				shifted[agent] = kept
			}
		}
		s.openByAgent = shifted
	}
}

// appendLateThought adds reasoning that arrives after its turn was
// force-stopped. Nothing may follow that would settle it, so it is settled here;
// further pieces still join it rather than becoming a row each.
func (s *Scrollback) appendLateThought(ev ui.Event) {
	if n := len(s.entries); n > 0 && s.entries[n-1].late {
		s.entries[n-1].live = true
	}
	s.Append(ev)
	if n := len(s.entries); n > 0 && s.entries[n-1].live {
		s.entries[n-1].late = true
	}
	s.settleLastAt(ev.At)
}

// canCoalesceStream reports whether a streamed text or reasoning event should
// append into last rather than open a new entry.
func canCoalesceStream(last *Entry, ev ui.Event) bool {
	if last.Event.Kind != ev.Kind || last.Event.Agent != ev.Agent {
		return false
	}
	if ev.Kind != ui.KindReasoning {
		return true
	}
	if !last.live {
		return false
	}
	switch ev.ReasoningState {
	case ui.ReasoningOmitted, "":
		// Omitted describes the block that is arriving and is no step of its own.
		return last.Event.ReasoningState != ui.ReasoningRedacted
	default:
		// A new started or redacted block opens a distinct reasoning step.
		return false
	}
}

// resolveStartedThought says what became of a thought that opened without text
// and was then followed by rows of other work: ev belongs to it, but can no
// longer join it. Either it held nothing, or its text is about to get an entry
// of its own and the empty one is no step.
func (s *Scrollback) resolveStartedThought(ev ui.Event) {
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := s.entries[i]
		if e.Event.Kind == ui.KindTurnStart {
			return
		}
		if e.Event.Kind != ui.KindReasoning || e.Event.Agent != ev.Agent {
			continue
		}
		if !e.discarded && e.Body.Len() == 0 && e.Event.ReasoningState == ui.ReasoningStarted {
			e.Event.ReasoningState = ev.ReasoningState
			if ev.At.After(e.until) {
				e.until = ev.At
			}
			e.Invalidate()
			s.changed(i)
		}
		return
	}
}

// settleLast ends the newest entry's stream, and lays it out again when that
// changed how it is drawn.
func (s *Scrollback) settleLast() {
	s.settleLastAt(time.Time{})
}

func (s *Scrollback) settleLastAt(at time.Time) {
	if n := len(s.entries); n > 0 {
		last := s.entries[n-1]
		if last.Event.Kind == ui.KindReasoning && last.live && last.Body.Len() == 0 && last.Event.ReasoningState != "" && !at.IsZero() && at.After(last.until) {
			last.until = at
		}
		if last.settle() {
			s.changed(n - 1)
		}
	}
}

// discardPartialReasoning marks the immediately preceding partial reasoning
// entry for agent as discarded after a mid-stream retry. Scanning stops at any
// completed step or turn boundary for that agent so earlier steps are never
// affected, while skipping other agents' interleaved entries and partial text
// from the same failed attempt.
func (s *Scrollback) discardPartialReasoning(agent string) {
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := s.entries[i]
		if e.Event.Agent != agent {
			continue
		}
		switch e.Event.Kind {
		case ui.KindReasoning:
			if !e.discarded {
				e.discarded = true
				e.settle()
				e.Invalidate()
				s.changed(i)
			}
			return
		case ui.KindText:
			// Partial text from the same failed stream attempt may follow its
			// partial reasoning; keep scanning backward to find that reasoning.
			continue
		default:
			return
		}
	}
}

func (s *Scrollback) trackOpenCall(idx int, ev ui.Event) {
	if s.openByAgent == nil {
		s.openByAgent = make(map[string][]int)
	}
	s.openByAgent[ev.Agent] = append(s.openByAgent[ev.Agent], idx)
	if ev.CallID != "" {
		if s.openByID == nil {
			s.openByID = make(map[callKey]int)
		}
		s.openByID[callKey{agent: ev.Agent, id: ev.CallID}] = idx
	}
}

func (s *Scrollback) closeOpenCall(at int, ev ui.Event) {
	if ev.CallID != "" {
		key := callKey{agent: ev.Agent, id: ev.CallID}
		if cur, ok := s.openByID[key]; ok && cur == at {
			delete(s.openByID, key)
		}
	}
	if list := s.openByAgent[ev.Agent]; len(list) > 0 {
		for i := len(list) - 1; i >= 0; i-- {
			if list[i] == at {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(s.openByAgent, ev.Agent)
		} else {
			s.openByAgent[ev.Agent] = list
		}
	}
}

// matchCall finds the index of the open KindToolStart that ev answers, or -1.
// When ev.CallID is non-empty, matching is an O(1) lookup scoped by (Agent, CallID).
// When ev.CallID is empty, it falls back to scanning backward across other
// agents' entries and same-agent decisions while refusing ambiguous matches.
func (s *Scrollback) matchCall(ev ui.Event) int {
	if ev.CallID != "" {
		at, ok := s.openByID[callKey{agent: ev.Agent, id: ev.CallID}]
		if !ok || at < 0 || at >= len(s.entries) {
			return -1
		}
		call := s.entries[at]
		if call.Event.Kind != ui.KindToolStart || call.result != nil || call.Event.Agent != ev.Agent {
			return -1
		}
		if ev.Tool != "" && ev.Tool != call.Event.Tool {
			return -1
		}
		return at
	}
	if len(s.openByAgent[ev.Agent]) == 0 {
		return -1
	}
	at := len(s.entries) - 1
	for at >= 0 {
		prev := s.entries[at].Event
		if prev.Agent != ev.Agent || decision(prev.Kind) {
			at--
			continue
		}
		break
	}
	if at >= 0 && s.answers(at, ev) {
		return at
	}
	return -1
}

// onlySameAgentDecisions reports whether every entry strictly between call and
// end is a decision event belonging to agent.
func (s *Scrollback) onlySameAgentDecisions(call, end int, agent string) bool {
	for i := call + 1; i < end; i++ {
		ev := s.entries[i].Event
		if ev.Agent != agent || !decision(ev.Kind) {
			return false
		}
	}
	return true
}

// answers reports whether a result is the answer to the call at an index: the
// call is this agent's, is not answered yet, is the tool the result names when
// it names one, and is the only call of this agent's still open just there.
func (s *Scrollback) answers(at int, result ui.Event) bool {
	call := s.entries[at]
	if call.Event.Kind != ui.KindToolStart || call.result != nil || call.Event.Agent != result.Agent {
		return false
	}
	if result.Tool != "" && result.Tool != call.Event.Tool {
		return false
	}
	if open := s.openByAgent[result.Agent]; len(open) == 1 && open[0] == at {
		return true
	}
	for i := at - 1; i >= 0; i-- {
		prev := s.entries[i]
		if prev.Event.Agent != result.Agent {
			continue
		}
		switch {
		case prev.Event.Kind == ui.KindToolStart && prev.result == nil:
			return false
		case prev.Event.Kind == ui.KindToolStart, decision(prev.Event.Kind):
			continue
		}
		break
	}
	return true
}

// decision reports whether a kind is a ruling on a tool call: what sits between
// a call and its result when the call was questioned.
// restates reports whether a result under its call, with the decisions at
// (call, end) between them, would only say again what is already on screen.
//
// The loop writes a gate's verdict twice: as the decision, and as the text of
// the result it then returns to the model (agent recordCall logs both from
// one Result.Text). Drawn as logged, a refusal was the same sentence on two
// rows. The same holds for a file tool's "patched a.go (9 bytes)" under a call
// already drawn as "Edited a.go".
//
// A result that carries a qualification of its own is never dropped: the grant
// or the unrun check it names is drawn under it and nowhere else.
func (s *Scrollback) restates(call, end int, result ui.Event, under bool) bool {
	text := strings.TrimSpace(result.Text)
	if text == "" || result.Qualified() {
		return false
	}
	if under && !result.IsError && confirms(s.entries[call].Event, text) {
		return true
	}
	// A refusal reaches the model as a JSON record; its decision is drawn as the
	// reason alone.
	refusal := ""
	if result.IsError {
		refusal = strings.TrimSpace(ui.PolicyDenialReason(text))
	}
	for _, d := range s.entries[call+1 : end] {
		if d.Event.Kind == ui.KindPolicy &&
			d.Event.Agent == result.Agent &&
			(result.CallID == "" || d.Event.CallID == "" || d.Event.CallID == result.CallID) &&
			(strings.TrimSpace(d.Event.Text) == text || refusal != "" && strings.TrimSpace(d.Event.Text) == refusal) {
			return true
		}
	}
	return false
}

func decision(k ui.Kind) bool {
	switch k {
	case ui.KindPolicy, ui.KindApproval, ui.KindApprovalDone:
		return true
	}
	return false
}

func foldable(ev ui.Event) bool {
	switch ev.Kind {
	case ui.KindPolicy:
		return true
	case ui.KindSessionStart:
		return ev.Posture == flags.PostureYolo || render.StringWidth(compactStatusText(ev.WorkspaceRoot)) > compactRootWidth
	case ui.KindReasoning:
		// Always: a finished thought collapses to its heading whatever its
		// length, so the transcript reads as what was done and not as what was
		// considered on the way.
		return true
	case ui.KindToolResult:
		// Whatever it printed: a result is drawn as one row, so even a single
		// line of output can be more than the row shows. A result with verbose
		// degraded caveats is also foldable so those caveats collapse to a count.
		return strings.TrimSpace(ev.Text) != "" || len(ev.Images) > 0 || verboseDegraded(visibleDegraded(ev))
	case ui.KindText, ui.KindTurnStart:
		return strings.Contains(ev.Text, "\n") || len(ev.Text) > 200 || len(ev.Images) > 0
	case ui.KindNotice, ui.KindReport:
		// What folds is the detail and a long list of checks that did not run;
		// the headline, and that checks did not run, stay drawn either way.
		// See Entry.build and Entry.qualify.
		return strings.TrimSpace(ev.Detail) != "" || verboseDegraded(visibleDegraded(ev))
	}
	return false
}

// visibleDegraded is what a row lists as not having run. The standing
// hard-rules-disabled marker is left out when real caveats accompany it, so a
// mixed list counts only the checks that are news.
func visibleDegraded(ev ui.Event) []string {
	if deg := withoutHardRulesMarker(ev.Degraded); len(deg) > 0 {
		return deg
	}
	return ev.Degraded
}

// verboseDegraded reports whether a list of checks that did not run is long
// enough to fold to a count.
func verboseDegraded(items []string) bool {
	return len(items) > 1 || len(items) == 1 && (strings.Contains(strings.TrimSpace(items[0]), "\n") || len(items[0]) > 120)
}

// gapBefore reports whether a blank row separates an entry from the one above.
//
// Every entry is a segment of its own and gets a blank row above it — what
// was said, by the operator or the model, each notice, report and usage line —
// so a run of startup warnings reads as separate statements rather than one
// wall of text. The one exception is the work of a turn — thoughts, calls,
// their results and the decisions on them — which stays one run of rows, a row
// to a step, with what was asked above it and the reply below: a blank row
// between every call would double a long turn's height without separating
// anything the reader needs separated.
func gapBefore(prev, cur *Entry) bool {
	if isSlashCommand(prev) || isSlashCommand(cur) {
		return true
	}
	work := func(k ui.Kind) bool {
		switch k {
		case ui.KindReasoning, ui.KindToolStart, ui.KindToolResult,
			ui.KindPolicy, ui.KindApproval, ui.KindApprovalDone:
			return true
		}
		return false
	}
	return !work(prev.Event.Kind) || !work(cur.Event.Kind)
}

// entryHidden reports whether entries[i] draws no rows in the current
// verbosity tier. Hard non-suppressible entries are never hidden by verbosity.
func (s *Scrollback) entryHidden(i int) bool {
	if i < 0 || i >= len(s.entries) {
		return true
	}
	e := s.entries[i]
	if e.absorbed {
		return true
	}
	if s.Verbosity == VerbosityQuiet && e.quietHidden && !isNonSuppressible(e.Event) {
		return true
	}
	return false
}

// rows brings the flat row index at a width up to date and returns it.
//
// Only entries at or after the first one that changed are laid out again; the
// rows before them are kept as they are. The theme is part of the key: an
// entry's own cache already knows a theme switch from a width change, and a
// layout that did not would go on drawing the old theme's rows.
func (s *Scrollback) rows(th Theme, width int) []rowRef {
	slot := s.slotFor(th.Name, width)
	if s.StackWork {
		selHdr := -1
		if s.selectedHeader && s.selected >= 0 {
			selHdr = s.selected
		}
		hovHdr := s.hoverEntry
		if slot.selHeader != selHdr {
			if slot.selHeader >= 0 && slot.selHeader < slot.valid {
				slot.valid = slot.selHeader
			}
			if selHdr >= 0 && selHdr < slot.valid {
				slot.valid = selHdr
			}
			slot.selHeader = selHdr
		}
		if slot.hoverHeader != hovHdr {
			if slot.hoverHeader >= 0 && slot.hoverHeader < slot.valid {
				slot.valid = slot.hoverHeader
			}
			if hovHdr >= 0 && hovHdr < slot.valid {
				slot.valid = hovHdr
			}
			slot.hoverHeader = hovHdr
		}
	}
	if slot.valid < len(s.entries) {
		// When StackWork is active, a new work entry can change the header
		// summary of an open work run that started earlier, so step valid back
		// to the start of that contiguous work run.
		if s.StackWork && slot.valid > 0 {
			back := slot.valid
			for back > 0 && workEntry(s.entries[back-1]) {
				back--
			}
			if back < slot.valid {
				slot.valid = back
			}
		}
		// Rows are grouped by entry in order, so the stale ones are a suffix.
		keep := len(slot.rows)
		for keep > 0 && slot.rows[keep-1].entry >= slot.valid {
			keep--
		}
		if (s.sel.Active || s.sel.Dragging) && (s.viewW == 0 || width == s.viewW) && !s.selShifted {
			_, _, r1, _ := s.sel.Bounds()
			if keep <= r1 {
				s.sel.Clear()
			}
		}
		out := slot.rows[:keep]
		// The entry above, for the spacing: the nearest one that is drawn. A
		// call absorbed by its result or hidden by Quiet verbosity has no rows,
		// and is not what an entry sits under.
		above := slot.valid - 1
		for above >= 0 && s.entryHidden(above) {
			above--
		}
		verbose := s.Verbosity == VerbosityVerbose
		appendEntryRows := func(entryIdx int, lines []render.Line, meta []rowMeta) {
			for j, l := range lines {
				var m rowMeta
				if j < len(meta) {
					m = meta[j]
				} else {
					m.chromeCols = gutter
				}
				out = append(out, rowRef{
					entry:         entryIdx,
					line:          l,
					first:         j == 0,
					capsuleStart:  -1,
					softWrapped:   m.softWrapped,
					softWrapSpace: m.softWrapSpace,
					wrapSpaces:    m.wrapSpaces,
					chromeCols:    m.chromeCols,
					chrome:        m.chrome,
					split:         m.split,
				})
			}
		}
		for i := slot.valid; i < len(s.entries); i++ {
			if s.StackWork && workEntry(s.entries[i]) {
				end := i + 1
				for end < len(s.entries) && workEntry(s.entries[end]) {
					end++
				}
				cap := buildWorkCapsule(s.entries, i, end)
				if cap.visibleCount(s.entries) >= 2 {
					if above >= 0 && gapBefore(s.entries[above], s.entries[i]) && !blankTail(out) {
						out = append(out, rowRef{entry: i, gap: true, capsuleStart: -1})
					}
					expanded := s.expandedCapsules[i]
					hdrSelected := s.selected == i && s.selectedHeader
					hdrHovered := s.hoverEntry == i
					for j, line := range cap.headerRows(th, width, expanded, hdrSelected, hdrHovered, verbose) {
						out = append(out, rowRef{entry: i, line: line, first: j == 0, capsuleStart: i, chromeCols: gutter})
					}
					for k := i; k < end; k++ {
						e := s.entries[k]
						count := cap.groups[e.group()]
						if !s.visibleWork(k, expanded, count) {
							continue
						}
						if k != count.first || verbose && expanded {
							// The count belongs to the row that stands for the
							// others, and to none when each is drawn.
							count = workCount{}
						}
						var lines []render.Line
						var meta []rowMeta
						if verbose && (count.total < 2 || e.group().degraded == "") {
							lines, meta = e.linesAndMeta(th, width)
						} else {
							lines, meta = e.workLinesWithMeta(th, width, expanded, count)
						}
						appendEntryRows(k, lines, meta)
					}
					above = end - 1
					for above >= i && s.entries[above].absorbed {
						above--
					}
					if above < i {
						above = i
					}
					i = end - 1
					continue
				}
			}

			if s.entryHidden(i) {
				continue
			}
			// No spacer under a row that is already blank: a reply that ends in
			// a line break leaves one, and two blank rows read as a section
			// break the transcript does not have.
			if above >= 0 && gapBefore(s.entries[above], s.entries[i]) && !blankTail(out) {
				out = append(out, rowRef{entry: i, gap: true, capsuleStart: -1})
			}
			e := s.entries[i]
			var lines []render.Line
			var meta []rowMeta
			if s.compactProgress(e) {
				lead, _, found := strings.Cut(strings.TrimSpace(e.text()), ". ")
				if found {
					lead += "."
				}
				drawn := th
				drawn.secrets = e.secrets
				head := render.Styled(th.Glyphs().Collapsed+" ", th.Subtle()).Concat(parseInlineSpans(lead, drawn, th.Muted()))
				lines = []render.Line{e.finishRow(th, th.Glyphs(), width, 0, head.Truncate(max(1, width-gutter)))}
				meta = []rowMeta{{chromeCols: gutter}}
			} else if s.StackWork && !verbose && workEntry(e) {
				lines, meta = e.workLinesWithMeta(th, width, true, workCount{})
			} else {
				lines, meta = e.linesAndMeta(th, width)
			}
			appendEntryRows(i, lines, meta)
			above = i
		}
		slot.rows, slot.valid = out, len(s.entries)
		if s.selShifted && (s.viewW == 0 || width == s.viewW) {
			s.selShifted = false
			if s.sel.Active || s.sel.Dragging {
				r0, _, r1, _ := s.sel.Bounds()
				if r0 < 0 || r1 >= len(out) {
					s.sel.Clear()
				}
			}
		}
	}
	s.layout = slot.rows
	return slot.rows
}

// blankTail reports whether the last row laid out so far shows nothing.
func blankTail(rows []rowRef) bool {
	if len(rows) == 0 {
		return true
	}
	last := rows[len(rows)-1]
	if last.gap {
		return true
	}
	for _, span := range last.line {
		if strings.TrimSpace(span.Text) != "" {
			return false
		}
	}
	return true
}

// slotFor finds the layout slot for a width, theme, stackWork, and verbosity,
// claiming the less recently used one when neither matches.
func (s *Scrollback) slotFor(theme string, width int) *layoutSlot {
	s.useTick++
	pick := -1
	for i := range s.slots {
		if s.slots[i].used && s.slots[i].width == width && s.slots[i].theme == theme && s.slots[i].stackWork == s.StackWork && s.slots[i].verbosity == s.Verbosity {
			pick = i
			break
		}
	}
	if pick < 0 {
		pick = 0
		if s.slotUse[1] < s.slotUse[0] {
			pick = 1
		}
		// The row slice is reused rather than reallocated; a slot changes
		// width on a resize, and the rows it held are all replaced.
		s.slots[pick] = layoutSlot{
			rows:        s.slots[pick].rows[:0],
			width:       width,
			theme:       theme,
			stackWork:   s.StackWork,
			verbosity:   s.Verbosity,
			selHeader:   -1,
			hoverHeader: -1,
			used:        true,
		}
	}
	s.slotUse[pick] = s.useTick
	return &s.slots[pick]
}

// retain releases any slot this frame cannot use. A slot left at a width the
// pane no longer has would otherwise hold a second copy of every rendered row
// alive until some later width happened to claim it.
func (s *Scrollback) retain(theme string, w1, w2 int) {
	for i := range s.slots {
		sl := &s.slots[i]
		if sl.used && (sl.theme != theme || sl.stackWork != s.StackWork || sl.verbosity != s.Verbosity || (sl.width != w1 && sl.width != w2)) {
			s.slots[i] = layoutSlot{}
		}
	}
}

// changed marks entry i, and every entry after it, as needing to be laid out
// again in every slot.
func (s *Scrollback) changed(i int) {
	for k := range s.slots {
		if s.slots[k].valid > i {
			s.slots[k].valid = i
		}
	}
}

// layoutTotal is the row count from the last draw.
//
// Scrolling needs a total, and the total depends on the width the transcript
// was last laid out at. Recomputing it here from a width the caller guessed
// would let a key press and the next frame disagree about how far the content
// extends, which shows up as a viewport that will not reach its own bottom.
func (s *Scrollback) layoutTotal() int {
	n := len(s.layout)
	if s.dropped > 0 {
		n++
	}
	return n
}

// touch marks the whole layout stale, for a change that can alter any entry's
// rendering — folding everything, or retiring entries off the front.
func (s *Scrollback) touch() { s.changed(0) }

// Viewport is the row count of the last drawn frame, or a usable minimum
// before anything has been drawn.
func (s *Scrollback) Viewport() int {
	if s.view.H > 0 {
		return s.view.H
	}
	return 1
}

// ScrollBy moves the viewport by n rows, clearing follow when it moves up.
func (s *Scrollback) ScrollBy(n int) {
	viewport, total := s.Viewport(), s.layoutTotal()
	s.scroll += n
	s.clamp(viewport, total)
	s.follow = s.scroll >= maxScroll(viewport, total)
}

// ScrollToBottom pins the viewport to the newest row.
func (s *Scrollback) ScrollToBottom() {
	s.scroll = maxScroll(s.Viewport(), s.layoutTotal())
	s.follow = true
}

// ScrollToTop moves to the oldest row.
func (s *Scrollback) ScrollToTop() {
	s.scroll = 0
	s.follow = false
}

// ScrollToFraction moves the viewport to a fraction of its travel — what a
// dragged scrollbar thumb asks for. The geometry is the last drawn frame's,
// as with a click: two copies of the layout arithmetic are two chances for
// the thumb and the viewport to disagree.
func (s *Scrollback) ScrollToFraction(frac float64) {
	viewport, total := s.Viewport(), s.layoutTotal()
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	ms := maxScroll(viewport, total)
	s.scroll = int(float64(ms)*frac + 0.5)
	s.follow = s.scroll >= ms
	s.clamp(viewport, total)
}

func (s *Scrollback) clamp(viewport, total int) {
	if s.scroll > maxScroll(viewport, total) {
		s.scroll = maxScroll(viewport, total)
	}
	if s.scroll < 0 {
		s.scroll = 0
	}
}

func maxScroll(viewport, total int) int {
	if total <= viewport {
		return 0
	}
	return total - viewport
}

// selectStop identifies a single keyboard-navigable stop: either a work capsule
// header row (header == true, at capsule start) or an entry row (header == false).
type selectStop struct {
	entry  int
	header bool
}

// rowSelected reports whether r belongs to the currently selected stop.
func (s *Scrollback) rowSelected(r rowRef) bool {
	return !r.gap && s.selected >= 0 && r.entry == s.selected && (r.capsuleStart >= 0) == s.selectedHeader
}

// capsuleRange returns the [start, end) entry range of the work capsule that
// encloses idx when StackWork is active and the run has at least 2 visible
// entries.
func (s *Scrollback) capsuleRange(idx int) (start, end int, ok bool) {
	if !s.StackWork || idx < 0 || idx >= len(s.entries) || !workEntry(s.entries[idx]) {
		return -1, -1, false
	}
	start = idx
	for start > 0 && workEntry(s.entries[start-1]) {
		start--
	}
	end = idx + 1
	for end < len(s.entries) && workEntry(s.entries[end]) {
		end++
	}
	visible := 0
	for k := start; k < end; k++ {
		if !s.entries[k].absorbed {
			visible++
			if visible >= 2 {
				return start, end, true
			}
		}
	}
	return -1, -1, false
}

// capsuleOf returns the start entry index of the work capsule enclosing idx,
// or -1 if idx is not inside a stacked work capsule.
func (s *Scrollback) capsuleOf(idx int) int {
	start, _, ok := s.capsuleRange(idx)
	if !ok {
		return -1
	}
	return start
}

// reasoningHiddenInCollapsedCapsule reports whether a live reasoning entry at
// the tail of entries is folded inside a collapsed work capsule and is not
// safety-pinned, so appending text to it cannot change the capsule header or
// any pinned rows.
func (s *Scrollback) reasoningHiddenInCollapsedCapsule(idx int, e *Entry) bool {
	if !s.StackWork || e.Event.Kind != ui.KindReasoning || !e.live || isEntryPinned(e) {
		return false
	}
	start, end, ok := s.capsuleRange(idx)
	if !ok || end != len(s.entries) || s.expandedCapsules[start] {
		return false
	}
	return true
}

// stopSelectable reports whether the (entry, header) stop currently has a
// visible row that keyboard navigation can land on. Collapsed capsules expose
// their header row (at capsule start) and any safety-pinned rows inside them.
func (s *Scrollback) stopSelectable(idx int, header bool) bool {
	if idx < 0 || idx >= len(s.entries) {
		return false
	}
	if start, end, ok := s.capsuleRange(idx); ok {
		if header {
			return idx == start
		}
		var count workCount
		if group := s.entries[idx].group(); group != (workGroup{}) {
			cap := buildWorkCapsule(s.entries, start, end)
			count = cap.groups[group]
		}
		return s.visibleWork(idx, s.expandedCapsules[start], count)
	}
	if header {
		return false
	}
	return !s.entryHidden(idx)
}

// stepStop advances from cur by one selectable stop in dir (+1 down, -1 up).
// Within the same entry index, the capsule header (header=true) sits above the
// entry's own row (header=false).
func (s *Scrollback) stepStop(cur selectStop, dir int) (selectStop, bool) {
	if dir > 0 {
		if cur.header && s.stopSelectable(cur.entry, false) {
			return selectStop{entry: cur.entry, header: false}, true
		}
		for i := cur.entry + 1; i < len(s.entries); i++ {
			if s.stopSelectable(i, true) {
				return selectStop{entry: i, header: true}, true
			}
			if s.stopSelectable(i, false) {
				return selectStop{entry: i, header: false}, true
			}
		}
		return selectStop{}, false
	}
	if !cur.header && s.stopSelectable(cur.entry, true) {
		return selectStop{entry: cur.entry, header: true}, true
	}
	for i := cur.entry - 1; i >= 0; i-- {
		if s.stopSelectable(i, false) {
			return selectStop{entry: i, header: false}, true
		}
		if s.stopSelectable(i, true) {
			return selectStop{entry: i, header: true}, true
		}
	}
	return selectStop{}, false
}

func (s *Scrollback) snapSelected(primaryDir int) {
	if s.selected >= 0 && s.selected < len(s.entries) {
		if s.stopSelectable(s.selected, s.selectedHeader) {
			return
		}
		if s.stopSelectable(s.selected, !s.selectedHeader) {
			s.selectedHeader = !s.selectedHeader
			return
		}
	}
	cur := selectStop{entry: s.selected, header: s.selectedHeader}
	if cur.entry < 0 {
		cur.entry = 0
		cur.header = true
	} else if cur.entry >= len(s.entries) {
		cur.entry = len(s.entries) - 1
		cur.header = false
	}
	for _, dir := range []int{primaryDir, -primaryDir} {
		if next, ok := s.stepStop(cur, dir); ok {
			s.selected = next.entry
			s.selectedHeader = next.header
			return
		}
	}
	s.selected = -1
	s.selectedHeader = false
}

// SelectDelta moves the selection by n visible stops and scrolls it into view.
// Collapsed work capsules are traversed as header + pinned stops without
// auto-expanding them; only search and explicit Enter expand capsules.
func (s *Scrollback) SelectDelta(n int, th Theme) {
	if len(s.entries) == 0 {
		return
	}
	if s.selected < 0 {
		// Entering selection from the bottom selects the newest selectable
		// stop, which is what the operator was already looking at.
		for i := len(s.entries) - 1; i >= 0; i-- {
			if s.stopSelectable(i, false) {
				s.selected = i
				s.selectedHeader = false
				s.revealSelected(th)
				return
			}
			if s.stopSelectable(i, true) {
				s.selected = i
				s.selectedHeader = true
				s.revealSelected(th)
				return
			}
		}
		return
	}
	if s.selected >= len(s.entries) {
		s.selected = len(s.entries) - 1
		s.selectedHeader = false
	}
	if n == 0 {
		if !s.stopSelectable(s.selected, s.selectedHeader) {
			s.snapSelected(-1)
		}
		if s.selected >= 0 {
			s.revealSelected(th)
		}
		return
	}
	dir := 1
	steps := n
	if n < 0 {
		dir = -1
		steps = -n
	}
	cur := selectStop{entry: s.selected, header: s.selectedHeader}
	if !s.stopSelectable(cur.entry, cur.header) && s.stopSelectable(cur.entry, !cur.header) {
		cur.header = !cur.header
	}
	for step := 0; step < steps; step++ {
		next, ok := s.stepStop(cur, dir)
		if !ok {
			break
		}
		cur = next
	}
	s.selected = cur.entry
	s.selectedHeader = cur.header
	if !s.stopSelectable(s.selected, s.selectedHeader) {
		s.snapSelected(dir)
	}
	if s.selected >= 0 {
		s.revealSelected(th)
	}
}

// SelectNone clears the selection and returns to following.
func (s *Scrollback) SelectNone() {
	s.selected = -1
	s.selectedHeader = false
}

// RowAt maps a screen Y coordinate to a layout row index, returning false if
// outside the rendered transcript rows.
func (s *Scrollback) RowAt(y int) (int, bool) {
	if s.view.H == 0 || y < s.view.Y || y >= s.view.Bottom() {
		return -1, false
	}
	idx := s.scroll + (y - s.view.Y - s.pad)
	if s.dropped > 0 {
		idx--
	}
	if idx < 0 || idx >= len(s.layout) {
		return -1, false
	}
	return idx, true
}

// ColAt maps a screen X coordinate to a viewport-relative column clamped to
// the transcript body width.
func (s *Scrollback) ColAt(x int) int {
	col := x - s.view.X
	if col < 0 {
		return 0
	}
	if s.viewW > 0 && col >= s.viewW {
		return s.viewW - 1
	}
	return col
}

// SelectAt selects whichever entry owns a screen row, for a mouse click.
//
// It reads the layout the last frame was built from rather than rebuilding one,
// so the row the operator clicked is the row that was on screen.
func (s *Scrollback) SelectAt(y int) bool {
	idx, ok := s.RowAt(y)
	if !ok {
		return false
	}
	s.selected = s.layout[idx].entry
	s.selectedHeader = s.layout[idx].capsuleStart >= 0
	return true
}

// CapsuleAt reports the capsule start index if screen row y is a capsule header,
// or -1 otherwise.
func (s *Scrollback) CapsuleAt(y int) int {
	idx, ok := s.RowAt(y)
	if !ok {
		return -1
	}
	return s.layout[idx].capsuleStart
}

// ToggleCapsule opens or closes the work capsule starting at startIdx.
func (s *Scrollback) ToggleCapsule(startIdx int) bool {
	start, end, ok := s.capsuleRange(startIdx)
	if !ok || start != startIdx {
		return false
	}
	if s.expandedCapsules == nil {
		s.expandedCapsules = map[int]bool{}
	}
	open := !s.expandedCapsules[startIdx]
	s.expandedCapsules[startIdx] = open
	// A closed work section must not leak the last opened command output
	// through a pinned warning, even when the detail came from search.
	if !open && s.Verbosity == VerbosityQuiet {
		for _, e := range s.entries[start:end] {
			if e.Foldable && !e.live {
				e.Folded = true
			}
		}
	}
	if !open && s.selected >= start && s.selected < end && !s.stopSelectable(s.selected, s.selectedHeader) {
		s.selected = start
		s.selectedHeader = true
	}
	s.sel.Clear()
	s.changed(startIdx)
	return true
}

// SetVerbosity sets the transcript verbosity tier, returning the resulting
// Verbosity value. Calling it with the current tier is a no-op.
func (s *Scrollback) SetVerbosity(v Verbosity) Verbosity {
	if s.Verbosity == v {
		return s.Verbosity
	}
	return s.ToggleVerbosity()
}

// ToggleVerbosity switches between Quiet (hiding routine healthy index reports
// and repeated same-target provenance notices) and Verbose (showing all
// retained entries), returning the new Verbosity tier.
func (s *Scrollback) ToggleVerbosity() Verbosity {
	if s.Verbosity == VerbosityQuiet {
		s.Verbosity = VerbosityVerbose
	} else {
		s.Verbosity = VerbosityQuiet
	}
	if s.selected >= 0 && !s.stopSelectable(s.selected, s.selectedHeader) {
		s.snapSelected(1)
	}
	s.sel.Clear()
	s.touch()
	return s.Verbosity
}

// SetStackWork sets compact stacked work capsules on or off, returning the
// resulting StackWork value. Calling it with the current value is a no-op.
func (s *Scrollback) SetStackWork(on bool) bool {
	if s.StackWork == on {
		return s.StackWork
	}
	return s.ToggleStackWork()
}

// ToggleStackWork switches between compact stacked work capsules and the full
// verbose work stream (Ctrl+O), returning the new StackWork value.
func (s *Scrollback) ToggleStackWork() bool {
	s.StackWork = !s.StackWork
	if !s.StackWork {
		s.selectedHeader = false
		if s.selected >= 0 && !s.stopSelectable(s.selected, s.selectedHeader) {
			s.snapSelected(1)
		}
	} else if s.selected >= 0 && !s.stopSelectable(s.selected, s.selectedHeader) {
		if capStart := s.capsuleOf(s.selected); capStart >= 0 {
			s.selected = capStart
			s.selectedHeader = true
		}
	}
	s.sel.Clear()
	s.touch()
	return s.StackWork
}

// HoverAt updates the hovered entry under screen point (x, y) and reports
// whether it changed.
func (s *Scrollback) HoverAt(x, y int) bool {
	next := -1
	if s.Contains(x, y) {
		if idx, ok := s.RowAt(y); ok {
			next = s.layout[idx].entry
		}
	}
	if next == s.hoverEntry {
		return false
	}
	s.hoverEntry = next
	return true
}

// BeginDrag starts a cell-level text selection at screen point (x, y).
func (s *Scrollback) BeginDrag(x, y int) bool {
	row, ok := s.RowAt(y)
	if !ok {
		s.sel.Clear()
		s.selShifted = false
		return false
	}
	s.dragX, s.dragY = x, y
	s.selShifted = false
	s.sel.Begin(row, s.ColAt(x))
	return true
}

// UpdateDrag extends a cell-level selection as the pointer moves, autoscrolling
// when dragged past the top or bottom edge of the viewport.
func (s *Scrollback) UpdateDrag(x, y int) bool {
	if !s.sel.Dragging {
		return false
	}
	s.dragX, s.dragY = x, y
	row, ok := s.RowAt(y)
	if !ok {
		if len(s.layout) == 0 {
			return false
		}
		switch {
		case y < s.view.Y:
			s.ScrollBy(-1)
			row = s.scroll
			if s.dropped > 0 {
				row--
			}
		case y >= s.view.Bottom():
			s.ScrollBy(1)
			row = s.scroll + s.view.H - 1
			if s.dropped > 0 {
				row--
			}
		default:
			row = 0
		}
		if row < 0 {
			row = 0
		}
		if row >= len(s.layout) {
			row = len(s.layout) - 1
		}
	}
	return s.sel.Update(row, s.ColAt(x))
}

// EdgeDragging reports whether a drag selection is currently held past the top
// or bottom edge of the viewport and needs tick-driven autoscroll.
func (s *Scrollback) EdgeDragging() bool {
	return s.sel.Dragging && !s.view.Empty() && (s.dragY < s.view.Y || s.dragY >= s.view.Bottom())
}

// TickDrag advances edge autoscroll by one row per tick while the pointer is
// held past the top or bottom edge of the viewport.
func (s *Scrollback) TickDrag() bool {
	if !s.EdgeDragging() || len(s.layout) == 0 {
		return false
	}
	prevScroll := s.scroll
	prevEndRow, prevEndCol := s.sel.EndRow, s.sel.EndCol
	s.UpdateDrag(s.dragX, s.dragY)
	return s.scroll != prevScroll || s.sel.EndRow != prevEndRow || s.sel.EndCol != prevEndCol
}

// SelectWordAt selects the word, file path or web address under screen point
// (x, y), across the rows it wraps onto.
func (s *Scrollback) SelectWordAt(x, y int) bool {
	row, ok := s.RowAt(y)
	if !ok || s.layout[row].gap {
		s.sel.Clear()
		return false
	}
	r0, c0, r1, c1, found := wordSpanInRows(s.layout, row, s.ColAt(x))
	if !found {
		s.sel.Clear()
		return false
	}
	s.selShifted = false
	s.sel = TextSelection{
		Active:    true,
		Dragging:  false,
		AnchorRow: r0,
		AnchorCol: c0,
		EndRow:    r1,
		EndCol:    c1,

		copyPending: true,
	}
	return true
}

// SelectLogicalLineAt selects the full unwrapped logical line containing screen
// point (x, y), spanning across any soft-wrapped continuation rows.
func (s *Scrollback) SelectLogicalLineAt(x, y int) bool {
	row, ok := s.RowAt(y)
	if !ok || s.layout[row].gap {
		s.sel.Clear()
		return false
	}
	col := s.ColAt(x)
	if !s.layout[row].textAt(col).present {
		s.sel.Clear()
		return false
	}
	startRow := row
	for startRow > 0 && s.layout[startRow].textAt(col).wrapped && !s.layout[startRow-1].gap {
		startRow--
	}
	endRow := row
	for endRow+1 < len(s.layout) && s.layout[endRow+1].textAt(col).wrapped && !s.layout[endRow+1].gap {
		endRow++
	}
	startCol := s.layout[startRow].textAt(col).c0
	endText := sliceColumns(s.layout[endRow].line.Text(), 0, s.layout[endRow].textAt(col).c1)
	endCol := render.StringWidth(strings.TrimRight(endText, " ")) - 1
	if endCol < startCol {
		endCol = startCol
	}
	s.selShifted = false
	s.sel = TextSelection{
		Active:    true,
		Dragging:  false,
		AnchorRow: startRow,
		AnchorCol: startCol,
		EndRow:    endRow,
		EndCol:    endCol,

		copyPending: true,
	}
	return true
}

// EndDrag completes a drag and returns the extracted plain text if the press it
// ends made a non-empty selection.
func (s *Scrollback) EndDrag() string {
	if !s.sel.End() {
		return ""
	}
	return s.sel.Extract(s.layout)
}

// ClearSelection clears any active drag selection.
func (s *Scrollback) ClearSelection() { s.sel.Clear() }

// DragSelectedText returns the current drag-selected text, or empty if none.
func (s *Scrollback) DragSelectedText() string {
	if !s.sel.Active {
		return ""
	}
	return s.sel.Extract(s.layout)
}

// Contains reports whether a screen point falls inside the last drawn viewport.
func (s *Scrollback) Contains(x, y int) bool { return s.view.Contains(x, y) }

// revealSelected scrolls until the selected entry's first row is visible.
func (s *Scrollback) revealSelected(th Theme) {
	viewport := s.Viewport()
	width := s.viewW
	if width <= 0 {
		width = 80
	}
	rows := s.rows(th, width)
	first, last := -1, -1
	for i, r := range rows {
		// The spacer above an entry is not part of it: revealing an entry means
		// showing its first row, not the blank one before it.
		if !s.rowSelected(r) {
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
	}
	if first < 0 {
		return
	}
	if first < s.scroll {
		s.scroll = first
	}
	// Scrolling a tall entry to show its end would hide its beginning, which is
	// where the marker and the summary are. Its head wins.
	if last >= s.scroll+viewport {
		s.scroll = last - viewport + 1
		if s.scroll > first {
			s.scroll = first
		}
	}
	s.clamp(viewport, len(rows))
	s.follow = s.scroll >= maxScroll(viewport, len(rows))
}

func (s *Scrollback) compactProgress(e *Entry) bool {
	return e.progress && !e.foldSet && s.StackWork && s.Verbosity == VerbosityQuiet
}

// ToggleFold folds or unfolds the selected entry (or its work capsule header).
func (s *Scrollback) ToggleFold() bool {
	if s.StackWork && s.selected >= 0 && s.capsuleOf(s.selected) == s.selected {
		if s.selectedHeader || (!s.expandedCapsules[s.selected] && !isEntryPinned(s.entries[s.selected])) {
			s.selectedHeader = true
			return s.ToggleCapsule(s.selected)
		}
	}
	e := s.Selected()
	if e == nil || !e.Foldable {
		return false
	}
	if start, end, ok := s.capsuleRange(s.selected); ok && s.Verbosity == VerbosityQuiet {
		group := e.group()
		if group.failure && !s.expandedCapsules[start] {
			cap := buildWorkCapsule(s.entries, start, end)
			if cap.groups[group].total > 1 {
				return s.ToggleCapsule(start)
			}
		}
		if e.routinePolicy() || group.degraded != "" && s.expandedCapsules[start] {
			first := s.selected
			for offset, other := range s.entries[start:end] {
				if other != e && !other.absorbed && other.group() == group {
					first = min(first, start+offset)
					other.Folded = !e.Folded
					other.foldSet = true
				}
			}
			if !e.Folded {
				s.selected = first
			}
			s.changed(start)
		}
	}
	e.Folded = !e.Folded && !s.compactProgress(e)
	e.foldSet = true
	s.sel.Clear()
	s.changed(s.selected)
	return true
}

// SetFoldAll folds or unfolds everything foldable (and collapses/expands work capsules).
func (s *Scrollback) SetFoldAll(folded bool) {
	if s.StackWork {
		if folded {
			s.expandedCapsules = nil
		} else {
			if s.expandedCapsules == nil {
				s.expandedCapsules = map[int]bool{}
			}
			for i := 0; i < len(s.entries); i++ {
				if start, end, ok := s.capsuleRange(i); ok && start == i {
					s.expandedCapsules[start] = true
					i = end - 1
				}
			}
		}
	}
	for _, e := range s.entries {
		if e.Foldable {
			e.Folded = folded
			e.foldSet = true
		}
	}
	if folded && s.selected >= 0 && !s.stopSelectable(s.selected, s.selectedHeader) {
		if capStart := s.capsuleOf(s.selected); capStart >= 0 {
			s.selected = capStart
			s.selectedHeader = true
		}
	}
	s.sel.Clear()
	s.touch()
}

// SelectedText is the selected entry's body, for copying.
// If the entry contains exactly one fenced code block, it extracts only the inner code.
func (s *Scrollback) SelectedText() string {
	e := s.Selected()
	if e == nil {
		return ""
	}
	raw := e.text()
	var fenced []codeBlock
	for _, b := range extractCodeBlocks(raw) {
		if b.Open {
			return raw
		}
		if b.Index > 0 {
			fenced = append(fenced, b)
		}
	}
	if len(fenced) == 1 {
		return strings.TrimRight(fenced[0].Code, "\r\n")
	}
	return raw
}

// SearchQuery returns the active search query.
func (s *Scrollback) SearchQuery() string { return s.searchQuery }

// MatchCount returns the number of matches for the active search.
func (s *Scrollback) MatchCount() int { return len(s.matches) }

// SearchStatus returns a label describing match position.
func (s *Scrollback) SearchStatus() string {
	if s.searchQuery == "" {
		return ""
	}
	if len(s.matches) == 0 {
		return "no matches: " + s.searchQuery
	}
	return "match " + itoa(s.matchIdx+1) + " of " + itoa(len(s.matches)) + ": " + s.searchQuery
}

// SetSearch filters entries matching the query and jumps to the nearest match.
func (s *Scrollback) SetSearch(query string, th Theme) bool {
	s.searchQuery = strings.TrimSpace(query)
	s.matches = nil
	s.matchIdx = 0
	if s.searchQuery == "" {
		return false
	}
	qLower := strings.ToLower(s.searchQuery)
	// Each entry's lowered text is kept between searches. Typing a query runs
	// this once per keystroke, and lowering every entry's whole text each time
	// copied the transcript per key — a large tool result alone is megabytes.
	for i, e := range s.entries {
		// A call drawn on its result's row or an entry hidden by Quiet
		// verbosity has no visible row to jump to.
		if s.entryHidden(i) {
			continue
		}
		if strings.Contains(e.lowerText(), qLower) || (s.StackWork && s.Verbosity == VerbosityQuiet && e.call != nil && strings.Contains(e.searchCommand(), qLower)) {
			s.matches = append(s.matches, i)
		}
	}
	if len(s.matches) == 0 {
		return false
	}
	// Select the first match at or after current selection, or match 0
	s.matchIdx = 0
	if s.selected >= 0 {
		for mIdx, eIdx := range s.matches {
			if eIdx >= s.selected {
				s.matchIdx = mIdx
				break
			}
		}
	}
	s.revealMatch(s.matches[s.matchIdx], th)
	return true
}

// revealMatch selects idx, expanding any enclosing collapsed work capsule and
// unfolding the entry if folded so the matched text is visible on screen.
func (s *Scrollback) revealMatch(idx int, th Theme) {
	if idx < 0 || idx >= len(s.entries) {
		return
	}
	s.selected = idx
	s.selectedHeader = false
	if capStart := s.capsuleOf(idx); capStart >= 0 && !s.expandedCapsules[capStart] {
		if s.expandedCapsules == nil {
			s.expandedCapsules = map[int]bool{}
		}
		s.expandedCapsules[capStart] = true
		s.sel.Clear()
		s.changed(capStart)
	}
	if s.entries[idx].Foldable && (s.entries[idx].Folded || s.compactProgress(s.entries[idx])) {
		s.entries[idx].foldSet = true
		s.entries[idx].Folded = false
		s.sel.Clear()
		s.changed(idx)
	}
	s.revealSelected(th)
}

// NextMatch jumps to the next search match.
func (s *Scrollback) NextMatch(th Theme) bool {
	if len(s.matches) == 0 {
		return false
	}
	s.matchIdx = (s.matchIdx + 1) % len(s.matches)
	s.revealMatch(s.matches[s.matchIdx], th)
	return true
}

// PrevMatch jumps to the previous search match.
func (s *Scrollback) PrevMatch(th Theme) bool {
	if len(s.matches) == 0 {
		return false
	}
	s.matchIdx = (s.matchIdx - 1 + len(s.matches)) % len(s.matches)
	s.revealMatch(s.matches[s.matchIdx], th)
	return true
}

// ClearSearch clears the active search query.
func (s *Scrollback) ClearSearch() {
	s.searchQuery = ""
	s.matches = nil
	s.matchIdx = 0
}

func (s *Scrollback) isMatch(entryIdx int) bool {
	for _, m := range s.matches {
		if m == entryIdx {
			return true
		}
	}
	return false
}

// Draw paints the viewport.
//
// Returns the total row count, which the caller needs for the scrollbar and for
// the next scroll clamp.
func (s *Scrollback) Draw(b *render.Buffer, r render.Rect, th Theme, focused bool) int {
	if r.Empty() {
		s.barCol = -1
		return 0
	}
	// Capture the top visible entry and intra-entry row offset before reflowing
	// so manual scroll stays anchored across width changes.
	anchorEntry := -1
	anchorOffset := 0
	if s.viewW > 0 && !s.follow && len(s.entries) > 0 {
		prevLayout := s.layout
		if len(prevLayout) == 0 {
			prevLayout = s.rows(th, s.viewW)
		}
		idx := s.scroll
		if s.dropped > 0 {
			idx--
		}
		if idx >= 0 && idx < len(prevLayout) {
			anchorEntry = prevLayout[idx].entry
			if !prevLayout[idx].gap {
				for j := idx - 1; j >= 0 && prevLayout[j].entry == anchorEntry && !prevLayout[j].gap; j-- {
					anchorOffset++
				}
			}
		}
	}

	body := r
	s.retain(th.Name, r.W-1, r.W)
	// A scrollbar column is reserved only when there is something to scroll,
	// so a short transcript uses the full width.
	rows := s.rows(th, r.W-1)
	total := len(rows)
	if s.dropped > 0 {
		total++
	}
	scrollable := total > r.H
	if !scrollable {
		rows = s.rows(th, r.W)
		s.barCol = -1
	} else {
		body = render.Rect{X: r.X, Y: r.Y, W: r.W - 1, H: r.H}
		s.barCol = r.Right() - 1
	}

	if s.viewW > 0 && body.W != s.viewW {
		s.sel.Clear()
		if !s.follow && anchorEntry >= 0 {
			if mapped, ok := anchorScrollRow(rows, anchorEntry, anchorOffset, s.dropped > 0); ok {
				s.scroll = mapped
			}
		}
	}
	s.view, s.viewW = body, body.W
	if s.follow {
		s.scroll = maxScroll(r.H, total)
	}
	s.clamp(r.H, total)

	b.Fill(r, ' ', th.Base())

	// Content shorter than the pane sits against the bottom, next to the
	// composer, rather than stranded at the top under a band of empty rows. A
	// transcript grows downward toward the thing you type into; top-aligning a
	// short one puts the newest line furthest from where the eye already is.
	s.pad = 0
	if total < r.H {
		s.pad = r.H - total
	}
	row := s.pad
	if s.dropped > 0 && s.scroll == 0 {
		// Never silent. A transcript missing its beginning must say so where
		// the beginning was.
		render.Styled(
			th.Glyphs().Ellipsis+" "+itoa(s.dropped)+" earlier entries retired by the retention bound",
			th.Status(StatusDegraded),
		).DrawIn(b, render.Rect{X: body.X, Y: body.Y + row, W: body.W, H: 1})
		row++
	}

	start := s.scroll
	if s.dropped > 0 {
		start = s.scroll - 1
		if start < 0 {
			start = 0
		}
	}
	// Track the first screen row of each visible entry so native graphics
	// placements (Kitty/iTerm2) can be anchored strictly inside body.
	entryStartScreenY := map[int]int{}
	entryStartRowOffset := map[int]int{}
	for i := start; i < len(rows) && row < r.H; i++ {
		if rows[i].gap {
			// Blank, and left out of the selection and search tints: a
			// highlight that ran up into the spacer would read as one more row
			// of the entry.
			row++
			continue
		}
		line := rows[i].line
		y := body.Y + row
		if rows[i].capsuleStart < 0 {
			if _, seen := entryStartScreenY[rows[i].entry]; !seen {
				offset := 0
				for j := i - 1; j >= 0 && rows[j].entry == rows[i].entry && !rows[j].gap && rows[j].capsuleStart < 0; j-- {
					offset++
				}
				entryStartScreenY[rows[i].entry] = y
				entryStartRowOffset[rows[i].entry] = offset
			}
		}
		line.Truncate(body.W).Draw(b, body.X, y)
		if s.searchQuery != "" && s.isMatch(rows[i].entry) && rows[i].capsuleStart < 0 && !s.rowSelected(rows[i]) {
			// A lighter wash of the selection's own colour for the other
			// matches, so the selected one is the stronger of the same thing.
			band := render.Rect{X: r.X, Y: y, W: r.W, H: 1}
			th.HighlightSearchMatch(b, band)
		}
		if s.rowSelected(rows[i]) {
			// A tint rather than a fill, so the severity colouring underneath —
			// which is the thing the operator is selecting in order to read —
			// survives the highlight.
			band := render.Rect{X: r.X, Y: y, W: r.W, H: 1}
			th.HighlightSelectedBand(b, band)
			if focused && rows[i].first {
				b.SetString(r.X, y, th.Glyphs().Caret, th.SelectionStyle(render.Style{Fg: th.Accent, Bg: th.Bg}))
			}
		} else if s.hoverEntry >= 0 && rows[i].entry == s.hoverEntry && rows[i].capsuleStart >= 0 {
			// Gentle hover wash on interactive capsule headers so they read as clickable.
			band := render.Rect{X: body.X, Y: y, W: body.W, H: 1}
			th.HighlightHoverBand(b, band)
		}
		if c0, c1, ok := s.sel.RowSpan(rows, i, body.W); ok {
			band := render.Rect{X: body.X + c0, Y: y, W: c1 - c0 + 1, H: 1}
			th.HighlightDragSpan(b, band)
		}
		row++
	}

	if th.Graphics != render.GraphicsNone && th.Profile != render.NoColor {
		// In entry order, so the same frame always emits the same bytes.
		for _, eIdx := range slices.Sorted(maps.Keys(entryStartScreenY)) {
			firstY := entryStartScreenY[eIdx]
			if eIdx < 0 || eIdx >= len(s.entries) {
				continue
			}
			ent := s.entries[eIdx]
			if ent.Folded || len(ent.imageSpans) == 0 {
				continue
			}
			entryOriginY := firstY - entryStartRowOffset[eIdx]
			for _, sp := range ent.imageSpans {
				imgY := entryOriginY + sp.StartRow
				imgX := body.X + gutter + sp.Col
				// Only emit native graphics when the entire placement fits
				// strictly inside the transcript viewport; partially scrolled
				// images fall back seamlessly to the half-block rows already
				// drawn in the buffer.
				if imgY >= body.Y && imgY+sp.Rows <= body.Bottom() &&
					imgX >= body.X && imgX+sp.Cols <= body.Right() {
					b.AddImage(render.ImagePlacement{
						ID:        sp.ID,
						X:         imgX,
						Y:         imgY,
						Cols:      sp.Cols,
						Rows:      sp.Rows,
						MediaType: sp.Attachment.MediaType,
						Data:      sp.Attachment.Data,
					})
				}
			}
		}
	}

	if scrollable {
		drawScrollbar(b, render.Rect{X: r.Right() - 1, Y: r.Y, W: 1, H: r.H}, s.scroll, r.H, total, th)
	}
	return total
}

// anchorScrollRow maps an entry index and intra-entry non-gap row offset into
// rows after a width change, clamping offset to the entry's last row so a
// wider reflow does not spill into the following entry.
func anchorScrollRow(rows []rowRef, entry, offset int, hasDropped bool) (int, bool) {
	first, last := -1, -1
	for i := range rows {
		if rows[i].gap {
			continue
		}
		if rows[i].entry == entry {
			if first < 0 {
				first = i
			}
			last = i
		} else if first >= 0 {
			break
		}
	}
	if first < 0 {
		return 0, false
	}
	target := first + offset
	if target > last {
		target = last
	}
	if hasDropped {
		target++
	}
	return target, true
}

// drawScrollbar paints a proportional thumb on the default surface background.
func drawScrollbar(b *render.Buffer, r render.Rect, offset, viewport, total int, th Theme) {
	drawScrollbarOn(b, r, offset, viewport, total, th, th.Bg)
}

// drawScrollbarOn paints a proportional thumb on bg.
func drawScrollbarOn(b *render.Buffer, r render.Rect, offset, viewport, total int, th Theme, bg render.Color) {
	if r.Empty() || total <= 0 {
		return
	}
	// The track is empty and only the thumb is drawn. A rule down every row of
	// the pane was a second border beside the transcript, and the brightest
	// thing in the column least worth looking at. Position reads from the thumb
	// alone, and the column still takes a click anywhere along it.
	track := render.Style{Fg: th.Border, Bg: bg}
	thumb := render.Style{Fg: th.FgSubtle, Bg: bg}
	glyph := " "
	block := "┃"
	if !th.Unicode {
		block = "#"
	}

	size := r.H * viewport / total
	if size < 1 {
		size = 1
	}
	maxOff := maxScroll(viewport, total)
	pos := 0
	if maxOff > 0 {
		pos = (r.H - size) * offset / maxOff
	}
	for i := 0; i < r.H; i++ {
		if i >= pos && i < pos+size {
			b.SetString(r.X, r.Y+i, block, thumb)
		} else {
			b.SetString(r.X, r.Y+i, glyph, track)
		}
	}
}
