package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestYoloSessionStartUsesCompactSingleLineNotice(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.Append(ui.Event{
		Kind:    ui.KindSessionStart,
		Posture: flags.PostureYolo,
		Model:   "claude-opus",
	})
	e := s.Entries()[0]
	got := lineText(e.Lines(th, 100))
	if !strings.Contains(got, "yolo posture: all gates off, nothing contained") {
		t.Fatalf("yolo banner missing compact posture warning:\n%s", got)
	}
	if strings.Contains(got, "Writes can land anywhere") {
		t.Fatalf("yolo banner still prints multi-line posture essay:\n%s", got)
	}
}

func TestNoticeWithMultipleIndexCaveatsOpensFoldedToOneSummaryRow(t *testing.T) {
	th := unicodeDark()
	caveats := []string{
		"1 file(s) were refused by the indexer and are absent from the graph: crates/Cargo.toml",
		`devmap said something this build does not understand: "resolver delta: global surface mutated"`,
		`the analysis that wrote this graph reported status "partial: call extraction did not cover the whole corpus"`,
		"5507 edge(s) in the graph name an endpoint that is not a node in it",
		"the producer dropped 37 node(s) whose ids duplicated another's",
		"the producer dropped 2887 duplicate edge(s) before writing",
	}
	s := NewScrollback()
	s.Append(ui.Event{
		Kind:     ui.KindNotice,
		Text:     "indexed 2734 files, 43439 symbols, 217651 edges, refused 1; code graph rewritten — open a new session to navigate and gate against it",
		Degraded: caveats,
	})
	e := s.Entries()[0]
	if !e.Foldable || !e.Folded {
		t.Fatalf("notice with %d caveats opened foldable=%v folded=%v, want folded", len(caveats), e.Foldable, e.Folded)
	}
	folded := rowsOf(e, th, 100)
	if len(folded) > 4 {
		t.Fatalf("folded notice with 6 caveats drew %d rows, want <= 4:\n%s", len(folded), strings.Join(folded, "\n"))
	}
	joined := strings.Join(folded, "\n")
	if !strings.Contains(joined, "checks that did not run: 6 caveats") {
		t.Fatalf("folded notice did not summarize caveat count:\n%s", joined)
	}
	if strings.Contains(joined, "5507 edge(s)") {
		t.Fatalf("folded notice dumped verbose caveat bullets:\n%s", joined)
	}

	// Unfolding reveals every caveat bullet in full.
	s.selected = 0
	if !s.ToggleFold() {
		t.Fatal("failed to unfold degraded notice")
	}
	unfolded := strings.Join(rowsOf(e, th, 100), "\n")
	for _, item := range caveats {
		if !strings.Contains(unfolded, item[:30]) {
			t.Fatalf("unfolded notice omitted caveat %q:\n%s", item, unfolded)
		}
	}
}
