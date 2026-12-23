package tui

import (
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// A flag and a ZWJ family are each one two-column cell on screen. Carets and
// copies measure them as the screen does.
func TestCaretAndCopyColumnsCountGraphemeClusters(t *testing.T) {
	flag := string([]rune{0x1F1EF, 0x1F1F5})
	family := string([]rune{0x1F468, 0x200D, 0x1F469, 0x200D, 0x1F467})
	for _, g := range []string{flag, family} {
		if w := render.StringWidth(g); w != 2 {
			t.Fatalf("width of %q = %d, want 2", g, w)
		}
		n := utf8.RuneCountInString(g)

		p := NewPrompt()
		p.SetValue(g + "ab")
		p.SetCursor(n)
		if _, row, col := p.layout(20); row != 0 || col != 2 {
			t.Errorf("caret after %q at %d,%d, want 0,2", g, row, col)
		}
		if got := p.IndexAt(20, 0, 2); got != n {
			t.Errorf("click after %q gives index %d, want %d", g, got, n)
		}
		if lines, _, _ := p.layout(3); len(lines) == 0 || lines[0] != g+"a" {
			t.Errorf("wrapped %q as %q", g, lines)
		}

		if got := sliceColumns(g+"ab", 2, 2); got != "a" {
			t.Errorf("column 2 after %q = %q, want a", g, got)
		}
		if got := sliceColumns(g+"ab", 0, 1); got != g {
			t.Errorf("columns 0-1 = %q, want %q", got, g)
		}
		if got := expandTabs(g + "\tx"); got != g+"  x" {
			t.Errorf("tab after %q expanded to %q", g, got)
		}
		if c0, c1, ok := wordSpanAt(g+" word", 4, 0); !ok || c0 != 3 || c1 != 6 {
			t.Errorf("word after %q spans %d-%d (%v), want 3-6", g, c0, c1, ok)
		}
	}
}
