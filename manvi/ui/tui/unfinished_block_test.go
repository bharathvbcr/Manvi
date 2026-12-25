package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestCopyMenuOffersAnUnclosedLastBlock(t *testing.T) {
	text := "First:\n\n```bash\nmake a\n```\n\nthen:\n\n```bash\nmake b"
	for _, end := range []string{"", "\n"} {
		a, _ := newTestApp()
		v := a.Current()
		if v == nil {
			t.Fatal("the test app has no current session")
		}
		v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: text + end})
		menu := CopyOverlay(v)
		if menu == nil {
			t.Fatal("no copy menu")
		}
		found := false
		for _, it := range menu.items {
			if it.Label == "Code block #2 (bash)" {
				found = it.Value == "make b" && strings.Contains(it.Detail, "unfinished")
			}
		}
		if !found {
			t.Errorf("menu = %+v", menu.items)
		}
		// It may be half a command, so it is never offered as one to run.
		var got []string
		for _, it := range commandsFromBlocks(extractCodeBlocks(text + end)) {
			got = append(got, it.Value)
		}
		if len(got) != 1 || got[0] != "make a" {
			t.Errorf("commands = %q", got)
		}
		// One closed block beside an open one is not the whole of the code.
		v.Scroll.selected = 0
		if got := v.Scroll.SelectedText(); got != text+end {
			t.Errorf("y copies %q", got)
		}
	}
}
