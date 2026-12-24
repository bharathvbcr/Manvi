package tui

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// spanWith is the first span whose text is text, and false without one.
func spanWith(rows []render.Line, text string) (render.Span, bool) {
	for _, r := range rows {
		for _, s := range r {
			if s.Text == text {
				return s, true
			}
		}
	}
	return render.Span{}, false
}

func TestMarkdownFormats(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"small headings", "#### Four\n##### Five\n###### Six", "Four\nFive\nSix"},
		{"closed heading", "## Closed ##", "Closed"},
		{"tasks", "- [ ] todo\n- [x] done\n1. [X] third", "☐ todo\n☑ done\n1. ☑ third"},
		{"rules", "* * *\n- - -\n-----\n____", strings.TrimSuffix(strings.Repeat(strings.Repeat("─", 32)+"\n", 4), "\n")},
		{"underscores", "__two words__ and _italic_ here", "two words and italic here"},
		{"names keep their underscores", "snake_case_name __init__ a._b_ _x", "snake_case_name __init__ a._b_ _x"},
		{"both", "***both***", "both"},
		{"nested", "**bold `code` [link](https://x.y) _it_**", "bold code link it"},
		{"double backticks", "``a ` b`` and `x` and `` ` ``", "a ` b and x and `"},
		{"escapes", "\\*not italic\\* \\_x\\_ \\# \\`tick\\` 5\\|6", "*not italic* _x_ # `tick` 5\\|6"},
		{"backslashes that escape nothing", `C:\new \d+ \\srv`, `C:\new \d+ \\srv`},
		{"tilde fence", "~~~python\nx = 1\n```\n~~~\nafter", "┌ python\n│ x = 1\n│ ```\nafter"},
		{"longer fence", "````text\n```go\nx\n```\n````\nafter", "┌ text\n│ ```go\n│ x\n│ ```\nafter"},
		{"fence in a markdown fence", "```md\nhi\n```go\nx\n```\nbye\n```\nafter", "┌ markdown\n│ hi\n│ ```go\n│ x\n│ ```\n│ bye\nafter"},
		{"backticks around a word are code, not a fence", "```code``` here", "code here"},
		{"fence in a list", "- a\n  ```text\n  x\n    y\n  ```\n  para", "• a\n  ┌ text\n  │ x\n  │   y\n  para"},
		{"math fence", "```math\nx=\\frac{1}{2}\n\n```\nafter", "      1\n  x = ─\n      2\nafter"},
		{"quotes", "> a\n>\n>> nested\n>no space\n> - item\nout", "│ a\n│\n│ │ nested\n│ no space\n│ • item\nout"},
		{"code in a quote", "> ```text\n> > x\n> ```\n> after", "│ ┌ text\n│ │ > x\n│ after"},
		{"not quotes", ">= 5\n>>> print(1)", ">= 5\n>>> print(1)"},
		{"alert", "> [!WARNING]\n> careful", "│ ⚠ Warning\n│ careful"},
		{"image", "see ![a chart](https://x.y/z.png)", "see [image: a chart]"},
		{"path behind a label", "[the parser](src/parse.go) [src/a.go](src/a.go)", "the parser (src/parse.go) src/a.go"},
		{"a label that names another address", "[https://a.b](https://c.d)", "https://a.b (https://c.d)"},
		{"address with brackets and a title", `[a](https://e.org/A_(b)) [t](https://x.y "title").`, "a t."},
		{"autolink", "<https://a.b>, and https://c.d/e.", "https://a.b, and https://c.d/e."},
		{"entities", "&amp; &lt;T&gt; a&nbsp;b &#8594; &#27; &nope; R&D", "& <T> a b → &#27; &nope; R&D"},
		{"html", "H<sub>2</sub>O x<sup>2</sup> <kbd>Ctrl</kbd> <b>b</b> <T> a < b", "H₂O x² Ctrl b <T> a < b"},
		{"breaks", "a<br>b `<br>` c<br/>d", "a\nb <br> c\nd"},
		{"details", "<details>\n<summary>More</summary>\nbody\n</details>", "▾ More\nbody"},
		{"footnotes", "text[^1] more[^12]\n[^1]: a note", "text¹ more¹²\n¹: a note"},
		{"break in a table", "| a | b |\n|---|---|\n| x<br>y | z |", "a │ b\n─────\nx │ z\ny │"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mathRows(tc.src, unicodeTheme(), 60); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestInlineStylesAndAddresses(t *testing.T) {
	th := unicodeTheme()
	rows := renderMarkdown("***both*** **b `c` _bi_** [docs](https://x.y/a_(b)) https://c.d/e. <u>u</u>", th, 200, false)
	for text, attrs := range map[string]render.Attr{
		"both": render.Bold | render.Italic, "b ": render.Bold, "bi": render.Bold | render.Italic, "u": render.Underline,
	} {
		if s, ok := spanWith(rows, text); !ok || s.Style.Attrs != attrs {
			t.Errorf("%q: found %v, attrs %v, want %v", text, ok, s.Style.Attrs, attrs)
		}
	}
	// An address a model wrote is never made a terminal hyperlink.
	if len(rows) == 0 {
		t.Fatal("nothing was rendered")
	}
	all := rows[0].Text()
	for _, want := range []string{"docs https://c.d/e."} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in %q", want, all)
		}
	}
	for _, s := range rows[0] {
		if s.Link != "" {
			t.Errorf("%q links to %q", s.Text, s.Link)
		}
	}
}

func TestCodeBlocksAreCopiedAsDrawn(t *testing.T) {
	blocks := extractCodeBlocks("````md\n```go\nx\n```\n````\n- a\n  ~~~sh\n  ls\n    -l\n  ~~~\n```x``` no\n")
	want := []codeBlock{{Index: 1, Lang: "md", Code: "```go\nx\n```"}, {Index: 2, Lang: "sh", Code: "ls\n  -l"}}
	if !reflect.DeepEqual(blocks, want) {
		t.Errorf("got %+v\nwant %+v", blocks, want)
	}
}

var formatPieces = []string{
	"#### ", "- [ ] ", "- [x] ", "+ ", "* * *", "___", "_", "__", "_it_", "__two words__", "***", "***both***", "``", "``a ` b``", "`", "**",
	"~~~\n", "````\n", "```md\n", "```go\n", "```\n", "```math\n", "```code```", "> ", ">", ">> ", "> [!NOTE]\n", "> ```\n",
	"![", "![alt](https://x.y/z)", "[a](b.go)", "[a](https://x.y \"t", "\")", "[a](https://e.org/A_(b))", "<https://a.b>", "https://c.d/e", ".", ")",
	"&amp;", "&", "&lt", ";", `\*`, `\`, `\_`, "<sub>", "</sub>", "<kbd>K</kbd>", "<b>", "</b>", "<br>", "<", ">", "<details>\n", "<summary>S</summary>\n",
	"[^1]", "[^", "]", "[", "(", "\n", "\n", "\n\n", " ", " ", "word ", "more words here ", "a", "Z", "界", "é", "|", "| a<br>b | c |\n", "|--|--|\n",
	"$x$", "$", `\(y\)`, "~~", "~~s~~", "*", "http", "https:/", "\t", "  ",
}

// Every format, streamed and cut at any byte, is the same rows as the whole
// text, and every row fits. Narrow panes break inside words, where a row kept
// from an earlier frame ends next to a delimiter.
func TestStreamedFormatsMatchAWholeRender(t *testing.T) {
	ascii := Dark()
	ascii.Unicode = false
	themes := []Theme{unicodeTheme(), ascii}
	for seed := int64(1); seed <= 400; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		th, width := themes[seed%2], 11+rng.Intn(50)
		var b strings.Builder
		oneLine := seed%4 == 0
		if oneLine {
			b.WriteString("a paragraph that settles ")
			width = 11 + rng.Intn(8)
		}
		for range 60 {
			p := formatPieces[rng.Intn(len(formatPieces))]
			if oneLine {
				p = strings.ReplaceAll(p, "\n", "")
			}
			b.WriteString(p)
		}
		text := b.String()
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for pos := 0; pos < len(text); {
			n := min(1+rng.Intn(4), len(text)-pos)
			e.Body.WriteString(text[pos : pos+n])
			pos += n
			e.Invalidate()
			got, want := e.Lines(th, width), wholeLines(e, th, width)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d width %d at byte %d: %q\n got:\n%s\nwant:\n%s", seed, width, pos, text[:pos], lineText(got), lineText(want))
			}
			for _, r := range got {
				if r.Width() > width {
					t.Fatalf("seed %d: a row %d wide in a pane of %d: %q", seed, r.Width(), width, r.Text())
				}
			}
		}
	}
}

// What a delimiter means can depend on the byte before it, which a row kept
// from an earlier frame may hold.
func TestDelimiterAfterAKeptRow(t *testing.T) {
	th := unicodeTheme()
	for _, tail := range []string{"_b_ c", "$x$ c", "https://a.b c", `\\(x\\) c`} {
		for pad := 20; pad < 48; pad++ {
			text := "settled words " + strings.Repeat("a", pad) + tail + strings.Repeat(" more", 20)
			e := &Entry{Event: ui.Event{Kind: ui.KindText}}
			for i := range len(text) {
				e.Body.WriteByte(text[i])
				e.Invalidate()
				if got, want := e.Lines(th, 14), wholeLines(e, th, 14); !reflect.DeepEqual(got, want) {
					t.Fatalf("%q\n got:\n%s\nwant:\n%s", text[:i+1], lineText(got), lineText(want))
				}
			}
		}
	}
}

func FuzzFormats(f *testing.F) {
	for _, s := range formatPieces {
		f.Add(s, s)
	}
	f.Add(strings.Repeat("> ", 3000), "x")
	f.Fuzz(func(t *testing.T, a, b string) {
		th := unicodeTheme()
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for _, delta := range []string{a, b} {
			e.Body.WriteString(delta)
			e.Invalidate()
			if got, want := e.Lines(th, 24), wholeLines(e, th, 24); !reflect.DeepEqual(got, want) {
				t.Fatalf("%q then %q\n got:\n%s\nwant:\n%s", a, b, lineText(got), lineText(want))
			}
		}
	})
}
