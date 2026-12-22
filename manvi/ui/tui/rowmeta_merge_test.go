package tui

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Selection indexes rows and metadata by the same number, so every renderer
// has to give exactly one rowMeta for each row it draws: fenced code with its
// language header, image rows, reasoning Markdown with a table, and diffs.
func TestEveryRenderedRowHasOneRowMeta(t *testing.T) {
	th := unicodeDark()
	img := []ui.ImageAttachment{{MediaType: "image/png", Width: 4, Height: 4, ByteSize: 10, Alt: "shot"}}
	md := "# h\n```go\nx := 1\n```\n| a | b |\n|---|---|\n| 1 | 2 |\n> quoted text that is long enough to wrap around\n- item"
	events := []ui.Event{
		{Kind: ui.KindText, Text: md},
		{Kind: ui.KindReasoning, Text: md},
		{Kind: ui.KindToolResult, Tool: "read_file", Text: "one\ntwo", Images: img},
		{Kind: ui.KindToolResult, Tool: "read_file", Text: "boom\nagain", IsError: true, Images: img},
		{Kind: ui.KindTurnStart, Text: "look", Images: img},
		{Kind: ui.KindToolStart, Tool: "write_file", Detail: "a.go", Arguments: []byte(`{"path":"a.go","content":"x := 1\ny := 2\n"}`)},
	}
	for _, ev := range events {
		for _, live := range []bool{false, true} {
			for _, folded := range []bool{false, true} {
				for _, width := range []int{24, 60, 140} {
					s := NewScrollback()
					s.Append(ev)
					e := s.Entries()[0]
					if !live {
						e.settle()
					}
					e.Folded = folded && e.Foldable
					e.Invalidate()
					lines, meta := e.linesAndMeta(th, width)
					if len(lines) != len(meta) {
						t.Errorf("%s live=%v folded=%v width=%d: %d rows, %d metadata", ev.Kind, live, folded, width, len(lines), len(meta))
					}
				}
			}
		}
	}
}
