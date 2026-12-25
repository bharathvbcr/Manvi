package tui

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// drawnRows is src laid out as a reply, one string a row, without the blanks
// that end it.
func drawnRows(src string, width int) string {
	var out []string
	for _, l := range renderMarkdown(src, unicodeDark(), width, false) {
		out = append(out, strings.TrimRight(l.Text(), " "))
	}
	return strings.Join(out, "\n")
}

type drawnCase struct {
	name, src string
	width     int
	want      string
}

func checkDrawn(t *testing.T, cases []drawnCase) {
	t.Helper()
	for _, c := range cases {
		if got := drawnRows(c.src, c.width); got != c.want {
			t.Errorf("%s: got:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// A fence written beside a list marker opens a block like any other. It was
// read as an item, so its close opened a block and the rest of the reply was
// drawn as code.
func TestFenceOnListMarkerLineOpensABlock(t *testing.T) {
	checkDrawn(t, []drawnCase{
		{"ordered", "1. ```bash\n   npm install\n   ```\n2. Then **run** it.\n\n## Next", 60,
			"1. ┌ bash\n   │ npm install\n2. Then run it.\n\nNext"},
		{"bullet", "- ```bash\n  npm install\n  ```\n- after", 60,
			"• ┌ bash\n  │ npm install\n• after"},
		{"no label", "1. ```\n   x\n   ```\nafter", 60, "1. ┌\n   │ x\nafter"},
		{"nested", "- a\n  - ~~~go\n    x\n    ~~~\n- b", 60, "• a\n  • ┌ go\n    │ x\n• b"},
		{"narrow", "1. ```\n   x\n   ```", 12, "1. ┌\n│ x"},
		{"in a quote", "> 1. ```\n>    x\n>    ```\n> **y**", 60, "│ 1. ┌\n│    │ x\n│ y"},
		{"code at the margin", "1. ```python\ndef f():\n    return\n```\nafter", 60,
			"1. ┌ python\n   │ def f():\n   │     return\nafter"},
		{"code span", "1. ```x``` text", 60, "1. x text"},
		{"marker inside a block", "```\n1. ```x\n```\n**y**", 60, "│ 1. ```x\ny"},
	})
	for src, want := range map[string]string{
		"1. ```bash\n   npm install\n   ```\n2. Then **run** it.\n": "npm install",
		"- ```bash\n  npm install\n  ```\n":                         "npm install",
		"\t- ```\n\t  a\n\t    b\n\t  ```\n":                        "a\n  b",
		"1. ```python\ndef f():\n    return\n```\n":                 "def f():\n    return",
		"1. ```diff\n@@ -1 +1 @@\n a\n-b\n```\n":                    "@@ -1 +1 @@\n a\n-b",
		"1. ```diff\n one\n-old\n+new\n two\n```\n":                 " one\n-old\n+new\n two",
		"- ```patch\n one\n-old\n```\n":                             " one\n-old",
		"1. ```diff\n    one\n   -old\n   ```\n":                    " one\n-old",
		"\t- ```diff\n\t   one\n\t  -old\n\t  ```\n":                " one\n-old",
		// A body set in by one indent for every item, short of the marker's text.
		"1. ```diff\n  @@ -1,2 +1,2 @@\n   ctx\n  -old\n  +new\n  ```\n": "@@ -1,2 +1,2 @@\n ctx\n-old\n+new",
		"10. ```diff\n   -old\n   +new\n    ctx\n   ```\n":               "-old\n+new\n ctx",
		"1. ```patch\n diff --git a/x b/x\n --- a/x\n -old\n ```\n":      "diff --git a/x b/x\n--- a/x\n-old",
		// One blank is the sign column's, and the line may hold a dash of its own.
		"1. ```diff\n - item\n-old\n```\n":  " - item\n-old",
		"1. ```diff\n  ctx\n-old\n```\n":    "  ctx\n-old",
		"1. ```diff\n @@n = 1\n-old\n```\n": " @@n = 1\n-old",
	} {
		if b := extractCodeBlocks(src); len(b) != 1 || b[0].Code != want {
			t.Errorf("%q: code blocks = %+v, want one holding %q", src, b, want)
		}
	}
	if got, want := drawnRows("1. ```diff\n@@ -1 +1 @@\n a\n```", 60), "1. ┌ diff\n   │ @@ -1 +1 @@\n   │  a"; got != want {
		t.Errorf("diff at the margin: got:\n%s\nwant:\n%s", got, want)
	}
	th := unicodeDark()
	for sign, fg := range map[string]render.Color{"-old": th.Danger, "+new": th.Success} {
		found := false
		for _, row := range renderMarkdown("1. ```diff\n  -old\n  +new\n  ```", th, 60, false) {
			for _, sp := range row {
				found = found || sp.Text == sign && sp.Style.Fg == fg
			}
		}
		if !found {
			t.Errorf("%q is not drawn in its colour", sign)
		}
	}
}

// Every row of an indented line stands under its first, not at the margin.
func TestIndentedContinuationWrapsUnderItsItem(t *testing.T) {
	checkDrawn(t, []drawnCase{
		{"item", "1. First step\n   continuation that wraps past the pane", 24,
			"1. First step\n   continuation that\n   wraps past the pane"},
		{"break", "- a\n  one<br>two", 24, "• a\n  one\n  two"},
		{"deep", "- a\n            one two three", 20, "• a\n            one two\n        three"},
		{"narrow", "- a\n    one two three", 10, "• a\n    one\ntwo three"},
	})
	_, meta := renderMarkdownWithMeta("- a\n  one two three four", unicodeDark(), 14, false)
	if len(meta) != 3 || meta[1].chromeCols != 0 || meta[2].chromeCols != 2 || !meta[2].softWrapped {
		t.Errorf("a copy would take the hanging blanks: %+v", meta)
	}
}

func TestTableAndQuoteInListItemKeepItemIndent(t *testing.T) {
	checkDrawn(t, []drawnCase{
		{"both", "- item\n\n  | k | v |\n  |---|---|\n  | a | b |\n\n  > note", 40,
			"• item\n\n  k │ v\n  ─────\n  a │ b\n\n  │ note"},
		{"row alone", "- item\n  | a | b |", 40, "• item\n  a │ b"},
		{"narrow", "- item\n  > note", 12, "• item\n│ note"},
	})
	_, meta := renderMarkdownWithMeta("  | k | v |\n  |---|---|\n  > note", unicodeDark(), 40, false)
	if len(meta) != 3 || meta[0].chromeCols != 2 || meta[1].chromeCols != 2 || meta[2].chromeCols != 4 {
		t.Errorf("a copy would take the indent: %+v", meta)
	}
}

// A row with more or fewer cells than the head is still a row of the table.
func TestRowWithOtherCellCountStaysInTable(t *testing.T) {
	checkDrawn(t, []drawnCase{
		{"both", "| Operator | Meaning |\n|---|---|\n| or | a || b |\n| short |\n| and | both |", 60,
			"Operator │ Meaning\n──────────────────\nor       │ a || b\nshort    │\nand      │ both"},
		{"escaped after", "| a | b |\n|---|---|\n| x | y | z |\n| `p \\| q` | r |", 60,
			"a     │ b\n─────────────\nx     │ y | z\np | q │ r"},
		{"another block", "| a | b |\n|---|---|\n| x | y |\n- `p | q` | r | s", 60,
			"a │ b\n─────\nx │ y\n• p | q | r | s"},
		{"escaped alone", "| `p \\| q` | r |", 60, "p | q │ r"},
	})
}

func TestIndentedCodeIsNotReadAsMarkup(t *testing.T) {
	checkDrawn(t, []drawnCase{
		{"code", "Compute it:\n\n    x = a*b*c\n    y = __foo bar__\n\n      <b>z</b>\n    |a|*b*|", 60,
			"Compute it:\n\n    x = a*b*c\n    y = __foo bar__\n\n      <b>z</b>\n    |a|*b*|"},
		{"table shaped", "It:\n\n    a | b\n    --|--\n    1 | 2", 60, "It:\n\n    a | b\n    --|--\n    1 | 2"},
		{"tab", "It:\n\n\ta*b*c", 60, "It:\n\n    a*b*c"},
		{"wrapped", "It:\n\n    a*b*c d*e*f g*h*i", 16, "It:\n\n    a*b*c d*e*f\n    g*h*i"},
		{"list item", "1. a\n\n    *b*\n\nlazy\n\n    *c*", 60, "1. a\n\n    b\n\nlazy\n\n    *c*"},
		{"lazy line", "- a\nlazy\n\n    *b*", 60, "• a\nlazy\n\n    b"},
		{"nested bullet", "It:\n\n    - *b*\n\n      *c*", 60, "It:\n\n    • b\n\n      c"},
		{"bullet in code", "It:\n\n    a:\n    - b\n    *c*", 60, "It:\n\n    a:\n    • b\n    *c*"},
		{"plus item", "+ a\n\n    more **b** and `c`", 60, "+ a\n\n    more b and c"},
		{"plus in code", "It:\n\n    + *a*\n\n    *b*", 60, "It:\n\n    + *a*\n\n    *b*"},
		{"no blank", "It:\n    *b*", 60, "It:\n    b"},
	})
}

// The backslash is dropped once its line has ended, and only where it is a
// break: a shell continuation and a path keep theirs.
func TestBackslashHardBreakIsNotDrawn(t *testing.T) {
	checkDrawn(t, []drawnCase{
		{"paragraph", "first\\\nsecond", 40, "first\nsecond"},
		{"item", "- first\\\n  second", 40, "• first\n  second"},
		{"arriving", "first\\", 40, "first\\"},
		{"shell", "cmd \\\n  --flag", 40, "cmd \\\n  --flag"},
		{"two", "first\\\\\nsecond", 40, "first\\\\\nsecond"},
		{"path", "C:\\dir\\\nC:\\\nsecond", 40, "C:\\dir\\\nC:\\\nsecond"},
		{"fence", "```\na\\\n```", 40, "│ a\\"},
		{"heading", "# a\\\nb", 40, "a\\\nb"},
		{"code", "It:\n\n    a\\\n    b", 40, "It:\n\n    a\\\n    b"},
	})
}

// The state these constructs carry from line to line is the stream cache's
// too: a reply drawn after every byte ends each time as one drawn whole.
func TestStreamedMarkdownBlocksMatchAWholeRender(t *testing.T) {
	src := "It:\n\n    x = a*b*c\n\n    y = d*e*f \\\n    - a\n    *z*\n\n" +
		"1. ```bash\n   npm install --save-dev something\n   ```\n2. Then **run** it.\\\n" +
		"   and a continuation *that is* long enough to be wrapped more than once\n\n" +
		"    *still the item*\n\n  | k | v |\n  |---|---|\n  | a || b |\n  | short |\n  | `p \\| q` | r |\n\n  > a note\n" +
		"  > 1. ```\n  >    code\n  >    ```\n\nout of the list\n\n    *code*\n" +
		"- ```\ncode\n    more\n```\n*italic with **bold** in* and **bold *italic***\\\n" +
		"plain words long enough to be kept --no-verify and well-known a/path/of/names " + strings.Repeat("--flag a-b/c ", 30) + "\n"
	for _, width := range []int{12, 24, 40, 90} {
		for _, th := range []Theme{unicodeDark(), NoColorTheme()} {
			e := &Entry{Event: ui.Event{Kind: ui.KindText}}
			for i := range len(src) {
				e.Body.WriteString(src[i : i+1])
				e.Invalidate()
				got, gotMeta := e.linesAndMeta(th, width)
				ref := &Entry{Event: e.Event, whole: true}
				ref.Body.WriteString(src[:i+1])
				want, wantMeta := ref.linesAndMeta(th, width)
				if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotMeta, wantMeta) {
					t.Fatalf("width %d, after %q:\n got:\n%s\nwant:\n%s", width, src[max(0, i-20):i+1], lineText(got), lineText(want))
				}
			}
		}
	}
}

func TestStreamedThoughtBlocksMatchAWholeRender(t *testing.T) {
	src := "It:\n\n    a *b* c\n\n1. ```\n   x\n   ```\n   and *more* of it here\\\n   done\n"
	th := unicodeDark()
	var md mdState
	md.thought = true
	var kept []string
	for _, line := range strings.SplitAfter(src, "\n") {
		if line == "" {
			continue
		}
		rows, _, _ := md.blocksWithMeta([]render.Line{}, []rowMeta{}, strings.TrimSuffix(line, "\n"), th, 24, true)
		for _, r := range rows {
			kept = append(kept, r.Text())
		}
	}
	kept = append(kept, "") // the line after the last break
	var whole []string
	for _, r := range renderReasoningMarkdown(src, th, 24, md.text(th)) {
		whole = append(whole, r.Text())
	}
	if !reflect.DeepEqual(kept, whole) {
		t.Errorf("got %q\nwant %q", kept, whole)
	}
}

// A row kept from a line still arriving never leaves the next one to start with
// a '-' or '/' cut off from the word it can be wrapped after.
func TestStreamedLongWordsWithDelimitersMatchAWholeRender(t *testing.T) {
	th := unicodeDark()
	kept := false
	for _, word := range []string{"abcdefg-hijk", "abc--defghij/", "--ab(-cdefgh", "https://a.bc/d-", "é/é--éé",
		"--no-verify", "(--ab-cd", "界--ab-c", "x(-ab-cd", "**a**-b-cd-", "--" + strings.Repeat("ab-", 30)} {
		for _, width := range []int{12, 13, 14, 15, 16, 17} {
			e := &Entry{Event: ui.Event{Kind: ui.KindText}}
			src := "words first, then " + strings.Repeat(word, 12) + " and " + strings.Repeat(word+" ", 12)
			for i := range len(src) {
				e.Body.WriteString(src[i : i+1])
				e.Invalidate()
				if got, want := lineText(e.Lines(th, width)), lineText(wholeLines(e, th, width)); got != want {
					t.Fatalf("width %d, after %q:\n got:\n%s\nwant:\n%s", width, src[:i+1], got, want)
				}
			}
			rows, _ := openCached(e, th, width)
			kept = kept || rows > 0
		}
	}
	if !kept {
		t.Error("no row was kept, so nothing was checked")
	}
}

// Random orders of the lines whose drawing depends on the ones ahead of them.
func TestStreamedRandomBlocksMatchAWholeRender(t *testing.T) {
	pieces := []string{"\n", "\n", "\n\n", "    ", "  ", "\t", "- ", "1. ", "```", "```go\n", "~~~\n", "a*b*c ", "| a | b |\n", "|---|---|\n",
		"| c |\n", "x | y | z\n", "> ", "\\\n", "\\", "*", "**", "word ", "--flag ", "\\[ x^2 \\]\n", "# h\n", "a-b/c-d "}
	th := unicodeDark()
	for seed := int64(1); seed <= 150; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		width := 11 + rng.Intn(50)
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for range 80 {
			e.Body.WriteString(pieces[rng.Intn(len(pieces))])
			e.Invalidate()
			got, gotMeta := e.linesAndMeta(th, width)
			ref := &Entry{Event: e.Event, whole: true}
			ref.Body.WriteString(e.Body.String())
			want, wantMeta := ref.linesAndMeta(th, width)
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotMeta, wantMeta) {
				t.Fatalf("seed %d, width %d, after %q:\n got:\n%s\nwant:\n%s", seed, width, e.Body.String(), lineText(got), lineText(want))
			}
			for _, l := range got {
				if l.Width() > width {
					t.Fatalf("seed %d: row %q is wider than %d", seed, l.Text(), width)
				}
			}
		}
	}
}
