package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// An expanded work capsule must stay the expanded one when older entries are
// dropped, whether or not an entry is selected: the operator can expand a
// capsule and then move focus so the selection is -1, and the bound still
// retires entries from the front.
func TestExpandedCapsuleSurvivesADropWithNothingSelected(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	for i := 0; i < 3; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: strings.Repeat("p", 300)})
	}
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "fix the bug"})
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "needle-in-thought: checking parser"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`)})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "needle-in-read\nline2\n"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "final answer"})

	header := func() int {
		for i, e := range s.Entries() {
			if strings.HasPrefix(e.Event.Text, "needle-in-thought") {
				return i
			}
		}
		t.Fatal("capsule header entry is gone")
		return -1
	}
	before := header()
	s.expandedCapsules = map[int]bool{before: true}
	s.selected = -1
	s.hoverEntry = before

	s.MaxBytes = 600
	s.Append(ui.Event{Kind: ui.KindNotice, Text: strings.Repeat("n", 100)})
	if s.Dropped() == 0 {
		t.Fatal("the byte bound dropped nothing, so the test exercises nothing")
	}

	after := header()
	if len(s.expandedCapsules) != 1 || !s.expandedCapsules[after] {
		t.Errorf("expanded capsules = %v after a drop of %d; want exactly the header at %d", s.expandedCapsules, s.Dropped(), after)
	}
	if s.hoverEntry != after {
		t.Errorf("hoverEntry = %d after the drop, want it to follow its entry to %d", s.hoverEntry, after)
	}
}

// A hovered entry that is itself dropped is forgotten, not left pointing at a
// different entry.
func TestHoverIsResetWhenItsEntryIsDropped(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 3
	for i := 0; i < 3; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "n"})
	}
	s.hoverEntry = 0
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "n"})
	if s.hoverEntry != -1 {
		t.Fatalf("hoverEntry = %d after its entry was dropped, want -1", s.hoverEntry)
	}
}

func rowTextAt(b *render.Buffer, w, y int) string {
	var sb strings.Builder
	for x := 0; x < w; x++ {
		sb.WriteRune(b.Cell(x, y).R)
	}
	return sb.String()
}

func TestManualScrollStaysAnchoredAcrossMaxEntriesEvictions(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 10
	for i := 0; i < 10; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-" + itoa(i)})
	}
	const w, h = 60, 6
	b := render.NewBuffer(w, h)
	rect := render.Rect{X: 0, Y: 0, W: w, H: h}
	th := Dark()

	s.Draw(b, rect, th, false)
	// Scroll to the row showing entry-5 (each notice is 1 row + 1 gap row -> row 10).
	s.ScrollToTop()
	s.ScrollBy(10)
	s.Draw(b, rect, th, false)
	if s.Following() {
		t.Fatal("expected manual scroll to disable follow")
	}
	if got := rowTextAt(b, w, 0); !strings.Contains(got, "entry-5") {
		t.Fatalf("top row before eviction = %q, want entry-5", got)
	}

	// First eviction introduces the retention banner row.
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-10"})
	s.Draw(b, rect, th, false)
	if got := rowTextAt(b, w, 0); !strings.Contains(got, "entry-5") {
		t.Fatalf("top row after first eviction = %q, want entry-5", got)
	}

	// Multiple evictions between two Draw frames must not double-count retired rows.
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-11"})
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-12"})
	s.Draw(b, rect, th, false)
	if got := rowTextAt(b, w, 0); !strings.Contains(got, "entry-5") {
		t.Fatalf("top row after repeated evictions = %q, want entry-5", got)
	}
}

func TestManualScrollStaysAnchoredAcrossMaxBytesEviction(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 100
	s.MaxBytes = 1050
	pad := strings.Repeat("a", 80)
	for i := 0; i < 10; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "bytes-entry-" + itoa(i) + " " + pad})
	}
	const w, h = 120, 6
	b := render.NewBuffer(w, h)
	rect := render.Rect{X: 0, Y: 0, W: w, H: h}
	th := Dark()

	s.Draw(b, rect, th, false)
	// Anchor on bytes-entry-6.
	targetRow := -1
	for i, r := range s.layout {
		if r.entry == 6 && !r.gap {
			targetRow = i
			break
		}
	}
	if targetRow < 0 {
		t.Fatal("could not find layout row for entry 6")
	}
	s.ScrollToTop()
	s.ScrollBy(targetRow)
	s.Draw(b, rect, th, false)
	if got := rowTextAt(b, w, 0); !strings.Contains(got, "bytes-entry-6") {
		t.Fatalf("top row before byte eviction = %q, want bytes-entry-6", got)
	}

	// Append a large entry to trigger MaxBytes eviction of multiple oldest entries.
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "big " + strings.Repeat("b", 350)})
	if s.Dropped() < 3 {
		t.Fatalf("dropped = %d, expected at least 3 entries retired by MaxBytes", s.Dropped())
	}
	s.Draw(b, rect, th, false)
	if got := rowTextAt(b, w, 0); !strings.Contains(got, "bytes-entry-6") {
		t.Fatalf("top row after byte eviction = %q, want bytes-entry-6", got)
	}
}

func TestManualScrollClampsToZeroWhenTopRowEvicted(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 10
	for i := 0; i < 10; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-" + itoa(i)})
	}
	const w, h = 60, 6
	b := render.NewBuffer(w, h)
	rect := render.Rect{X: 0, Y: 0, W: w, H: h}
	th := Dark()

	s.Draw(b, rect, th, false)
	s.ScrollToTop()
	s.ScrollBy(2) // entry-1
	s.Draw(b, rect, th, false)

	// Evict entries 0..4, retiring the top visible entry-1.
	for i := 10; i < 15; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "entry-" + itoa(i)})
	}
	if s.Following() {
		t.Fatal("clamping scroll to 0 on eviction must keep follow=false")
	}
	if s.scroll != 0 {
		t.Fatalf("scroll = %d after top visible row evicted, want 0", s.scroll)
	}
	s.Draw(b, rect, th, false)
	if got := rowTextAt(b, w, 0); !strings.Contains(got, "5 earlier entries") {
		t.Fatalf("row 0 = %q, want retention banner", got)
	}
	if got := rowTextAt(b, w, 1); !strings.Contains(got, "entry-5") {
		t.Fatalf("row 1 = %q, want oldest surviving entry-5", got)
	}
}

func TestSearchMatchesShiftAndPruneAcrossEviction(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 8
	th := Dark()

	texts := []string{
		"other-0",
		"needle-1",
		"other-2",
		"other-3",
		"needle-4",
		"other-5",
		"needle-6",
		"other-7",
	}
	for _, txt := range texts {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: txt})
	}
	if !s.SetSearch("needle", th) {
		t.Fatal("SetSearch found no matches")
	}
	if got := s.SearchStatus(); got != "match 1 of 3: needle" {
		t.Fatalf("SearchStatus = %q, want %q", got, "match 1 of 3: needle")
	}
	// Advance to needle-6 (match 3 of 3).
	s.NextMatch(th)
	s.NextMatch(th)
	if got := s.SearchStatus(); got != "match 3 of 3: needle" {
		t.Fatalf("SearchStatus = %q, want %q", got, "match 3 of 3: needle")
	}
	if sel := s.Selected(); sel == nil || sel.Event.Text != "needle-6" {
		t.Fatalf("selected = %v, want needle-6", sel)
	}

	// Evict entries 0 and 1 (pruning needle-1).
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "other-8"})
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "other-9"})

	if s.MatchCount() != 2 {
		t.Fatalf("MatchCount = %d, want 2", s.MatchCount())
	}
	if got := s.SearchStatus(); got != "match 2 of 2: needle" {
		t.Fatalf("SearchStatus after partial prune = %q, want %q", got, "match 2 of 2: needle")
	}
	if sel := s.Selected(); sel == nil || sel.Event.Text != "needle-6" {
		t.Fatalf("selected after partial prune = %v, want needle-6", sel)
	}
	// Verify surviving match indices point at needle-4 and needle-6.
	if !s.isMatch(2) || !s.isMatch(4) || s.isMatch(1) || s.isMatch(6) {
		t.Fatalf("matches = %v, want [2 4]", s.matches)
	}

	if !s.PrevMatch(th) {
		t.Fatal("PrevMatch returned false")
	}
	if sel := s.Selected(); sel == nil || sel.Event.Text != "needle-4" {
		t.Fatalf("selected after PrevMatch = %v, want needle-4", sel)
	}
	if got := s.SearchStatus(); got != "match 1 of 2: needle" {
		t.Fatalf("SearchStatus after PrevMatch = %q, want %q", got, "match 1 of 2: needle")
	}
	if !s.NextMatch(th) {
		t.Fatal("NextMatch returned false")
	}
	if sel := s.Selected(); sel == nil || sel.Event.Text != "needle-6" {
		t.Fatalf("selected after NextMatch = %v, want needle-6", sel)
	}

	// Evict remaining matches.
	for i := 10; i < 15; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "other-" + itoa(i)})
	}
	if s.MatchCount() != 0 {
		t.Fatalf("MatchCount after full prune = %d, want 0", s.MatchCount())
	}
	if got := s.SearchStatus(); got != "no matches: needle" {
		t.Fatalf("SearchStatus after full prune = %q, want %q", got, "no matches: needle")
	}
	if s.NextMatch(th) || s.PrevMatch(th) {
		t.Fatal("NextMatch/PrevMatch should return false when no matches survive")
	}
}

func TestSearchMatchesShiftBeforeFirstDraw(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 5
	th := Dark()

	for i := 0; i < 5; i++ {
		text := "plain-" + itoa(i)
		if i == 3 {
			text = "target-3"
		}
		s.Append(ui.Event{Kind: ui.KindNotice, Text: text})
	}
	if !s.SetSearch("target", th) {
		t.Fatal("SetSearch found no match")
	}
	// Reset layout to simulate eviction before any Draw call.
	s.layout = nil

	s.Append(ui.Event{Kind: ui.KindNotice, Text: "plain-5"})
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "plain-6"})

	if s.MatchCount() != 1 || s.matches[0] != 1 {
		t.Fatalf("matches = %v, want [1]", s.matches)
	}
	if got := s.Entries()[s.matches[0]].Event.Text; got != "target-3" {
		t.Fatalf("matched entry text = %q, want target-3", got)
	}
}

func TestRevealMatchGuardsOutOfBoundsIndex(t *testing.T) {
	s := NewScrollback()
	th := Dark()
	for i := 0; i < 3; i++ {
		s.Append(ui.Event{Kind: ui.KindNotice, Text: "n" + itoa(i)})
	}
	s.selected = 1
	s.revealMatch(-1, th)
	if s.selected != 1 {
		t.Fatalf("selected = %d after revealMatch(-1), want 1", s.selected)
	}
	s.revealMatch(99, th)
	if s.selected != 1 {
		t.Fatalf("selected = %d after revealMatch(99), want 1", s.selected)
	}
}
