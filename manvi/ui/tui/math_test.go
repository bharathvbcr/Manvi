package tui

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// unicodeTheme is the dark theme with its Unicode glyphs, whatever the locale
// the tests run in.
func unicodeTheme() Theme {
	th := Dark()
	th.Unicode = true
	return th
}

// mathRows is a reply's rows as text, without trailing blanks or a last break.
func mathRows(src string, th Theme, width int) string {
	var rows []string
	for _, l := range renderMarkdown(src, th, width, false) {
		rows = append(rows, strings.TrimRight(l.Text(), " "))
	}
	return strings.Join(rows, "\n")
}

func TestDisplayMathIsDrawnInTwoDimensions(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{
			name: "temperature scaling",
			src:  "Temperature scaling\n\n\\[\nP(\\text{defect}\\mid x)=\\sigma\\left(\\frac{z(x)}{T}\\right)\n\\]\n\nafter",
			want: []string{
				"Temperature scaling",
				"",
				"                   ⎛z(x)⎞",
				"  P(defect | x) = σ⎜────⎟",
				"                   ⎝ T  ⎠",
				"",
				"after",
			},
		},
		{
			name: "one line of dollars with a full stop",
			src:  `$$\frac{a+b}{2}$$.`,
			want: []string{"  a + b", "  ─────.", "    2"},
		},
		{
			name: "limits go above and below",
			src:  `\[\sum_{i=1}^{n} x_i^2\]`,
			want: []string{"    n", "    ∑   xᵢ²", "  i = 1"},
		},
		{
			name: "a script with no small form is raised",
			src:  `\[e^{-x^2/2}\]`,
			want: []string{"   -x²/2", "  e"},
		},
		{
			name: "matrix",
			src:  `\[\begin{bmatrix} 1 & 20 \\ 30 & 4 \end{bmatrix}\]`,
			want: []string{"  ⎡1   20⎤", "  ⎣30  4 ⎦"},
		},
		{
			name: "cases",
			src:  "$$\nf(x)=\\begin{cases} x & \\text{if } x>0 \\\\ 0 & \\text{otherwise} \\end{cases}\n$$",
			want: []string{"  f(x) = ⎰x  if x > 0", "         ⎱0  otherwise"},
		},
		{
			name: "aligned",
			src:  "\\[\\begin{aligned} y &= a \\\\ &= b - 1 \\end{aligned}\\]",
			want: []string{"  y = a", "    = b - 1"},
		},
		{
			name: "root",
			src:  `\[\sqrt{x+1}\]`,
			want: []string{"   ┌─────", "  √│x + 1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, want := mathRows(tc.src, unicodeTheme(), 80), strings.Join(tc.want, "\n")
			if got != want {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestInlineMath(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"parens", `where \(\sigma\left(\frac{z(x)}{T}\right)\) is it`, "where σ(z(x)/T) is it"},
		{"dollars", `if $T > 1$, and $T$ too`, "if T > 1, and T too"},
		{"fraction operands keep their grouping", `\(\frac{a+b}{2\pi}\)`, "(a + b)/(2π)"},
		{"a fraction beside a factor", `\(\frac{1}{2}x\)`, "(1/2)x"},
		{"small scripts", `\(x_i^2 + e^{n+1}\)`, "xᵢ² + eⁿ⁺¹"},
		{"scripts with no small form", `\(L_{total}\) \(x^{a/b}\)`, "L_total x^(a/b)"},
		{"sum", `\(\sum_{i=1}^n x_i \le \infty\)`, "∑ᵢ₌₁ⁿ xᵢ ≤ ∞"},
		{"sets", `\(x \in \mathbb{R}^n\)`, "x ∈ ℝⁿ"},
		{"functions", `\(-\log p(y|x)\)`, "-log p(y|x)"},
		{"accent", `\(\hat{y}\)`, "y\u0302"},
		{"in bold", `**Temperature $T_0$**`, "Temperature T₀"},
		{"in a bullet", `- scale \(\alpha\)`, "• scale α"},
		{"in a heading", `## The $\beta$ term`, "The β term"},
		{"unknown command keeps its source", `\(\foo{x} + \alpha\)`, `\foo{x} + α`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mathRows(tc.src, unicodeTheme(), 80); got != tc.want {
				t.Errorf("%q drew %q, want %q", tc.src, got, tc.want)
			}
		})
	}
}

// Text with dollars, backslashes or brackets that is not a formula, and a
// formula that does not parse, is drawn as it was written.
func TestNotMathIsLeftAlone(t *testing.T) {
	for _, src := range []string{
		"it costs $5 and then $10 more", "$5-$10", "from $HOME to $PATH", "$HOME/$USER", "US$5 or US$6",
		"pay 5$ or 10$", "$5 and 10$", `C:\Users\me\new`, "the pid is $$ here", "$", `\`, "$$", `\(`, `\[`,
		`\(\frac{a}{b\)`, `\(a}\)`, `\(\left( x\)`, `\(\begin{matrix} a\)`, `\(x^a^b\)`, `\(\)`, "$ x $",
		"\\[\nnever closed", "$$\nblank line\n\nends it\n$$", "\\[\n\\frac{a}{\n\\]",
	} {
		if got := mathRows(src, unicodeTheme(), 80); got != src {
			t.Errorf("%q drew %q", src, got)
		}
	}
	if got := mathRows("run `echo $x$ \\(y\\)`", unicodeTheme(), 80); got != `run echo $x$ \(y\)` {
		t.Errorf("a code span was read as math: %q", got)
	}
	if got := mathRows(`\$x\$ and \$5`, unicodeTheme(), 80); got != "$x$ and $5" {
		t.Errorf("escaped dollars drew %q", got)
	}
	fenced := mathRows("```tex\n\\[\nx^2\n\\]\n$$y$$\n```", unicodeTheme(), 80)
	if fenced != "┌ tex\n│ \\[\n│ x^2\n│ \\]\n│ $$y$$" {
		t.Errorf("a code block was read as math:\n%s", fenced)
	}
}

func TestMathWithoutUnicode(t *testing.T) {
	th := NoColorTheme()
	th.Unicode = false
	src := "\\[\\sigma\\left(\\frac{\\alpha x}{T}\\right) \\le \\sqrt{x_i^2}\\]\nand \\(\\sum_i \\beta_i \\to \\infty\\), \\(\\hat{y}\\)"
	got := mathRows(src, th, 80)
	for i := 0; i < len(got); i++ {
		if got[i] >= utf8.RuneSelf {
			t.Fatalf("a non-ASCII byte in:\n%s", got)
		}
	}
	for _, want := range []string{"alpha x", "-------", "<=", "sum_i beta_i -> inf", "hat(y)"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
}

// A formula too wide to draw in two dimensions is wrapped in its one-line form.
func TestWideDisplayMathWraps(t *testing.T) {
	src := `\[\frac{` + strings.Repeat("a+", 40) + `b}{c}\]`
	rows := renderMarkdown(src, unicodeTheme(), 30, false)
	if len(rows) < 3 {
		t.Fatalf("%d rows", len(rows))
	}
	for _, r := range rows {
		if r.Width() > 30 {
			t.Errorf("a row %d wide: %q", r.Width(), r.Text())
		}
	}
	if all := mathRows(src, unicodeTheme(), 30); !strings.Contains(all, "b)/c") {
		t.Errorf("the end was lost:\n%s", all)
	}
}

var mathPieces = []string{
	`\[`, `\]`, `$$`, `$`, `\(`, `\)`, `\`, `\\`, "\n", "\n\n", "\r\n", " ", "x", "T", "5", "words here ", "é", "界", "\xe7",
	`\frac{a}{b}`, `\frac{`, `{`, `}`, `^`, `_`, `^2`, `_{i+1}`, `\sigma`, `\left(`, `\right)`, `\sum_{i=1}^{n}`, `&`,
	`\sqrt[3]{x+1}`, `\hat{y}`, `\overline{ab}`, `\text{if }`, `\begin{cases}`, `\end{cases}`, `\begin{bmatrix}1&2\\3&4\end{bmatrix}`,
	`\binom{n}{k}`, `\boxed{x}`, `\underbrace{a+b}_{c}`, `\not=`, `\foo{x}`, "`", "**", "|", "|a|b|\n|--|--|\n", "```\n", "- ", ". ",
	`$x^2$`, `\(a+b\)`, "\\[\nx=\\frac{1}{2}\n\\]\n", "$$y$$\n", "\x1b[31m", "\t",
}

// Streamed math, cut at any byte, is the same rows as the whole text, and
// every row fits.
func TestStreamedMathMatchesAWholeRender(t *testing.T) {
	themes := []Theme{unicodeTheme(), NoColorTheme()}
	themes[1].Unicode = false
	drawn := 0
	for seed := int64(1); seed <= 150; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		th, width := themes[seed%2], 11+rng.Intn(90)
		var b strings.Builder
		for range 80 {
			b.WriteString(mathPieces[rng.Intn(len(mathPieces))])
		}
		text := b.String()
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for pos := 0; pos < len(text); {
			n := min(1+rng.Intn(12), len(text)-pos)
			e.Body.WriteString(text[pos : pos+n])
			pos += n
			e.Invalidate()
			got, want := e.Lines(th, width), wholeLines(e, th, width)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d at byte %d: %q\n got:\n%s\nwant:\n%s", seed, pos, text[:pos], lineText(got), lineText(want))
			}
			for _, r := range got {
				if r.Width() > width {
					t.Fatalf("seed %d: a row %d wide in a pane of %d: %q", seed, r.Width(), width, r.Text())
				}
			}
		}
		if all := lineText(e.Lines(th, width)); strings.ContainsAny(all, "─⎛²") || strings.Contains(all, "---") {
			drawn++
		}
	}
	if drawn == 0 {
		t.Fatal("no formula was drawn; the comparison proved nothing")
	}
}

// The two answers a delta can change after the fact: a line that looked like a
// paragraph is a formula once its close arrives, and a "$" that closed one at
// the end of the text is a price once a digit follows it.
func TestStreamedMathChangesItsMind(t *testing.T) {
	th := unicodeTheme()
	for _, text := range []string{
		`\[x=\frac{1}{2}\]`,
		`$$` + strings.Repeat("a + ", 30) + `\frac{1}{2}$$`,
		strings.Repeat("abcd ", 6) + "abc $x^ {abcdefgh} + " + strings.Repeat("y + ", 30) + "y$5 and on",
	} {
		for width := 12; width < 60; width++ {
			e := &Entry{Event: ui.Event{Kind: ui.KindText}}
			for i := range len(text) {
				e.Body.WriteByte(text[i])
				e.Invalidate()
				if got, want := e.Lines(th, width), wholeLines(e, th, width); !reflect.DeepEqual(got, want) {
					t.Fatalf("width %d, %q\n got:\n%s\nwant:\n%s", width, text[:i+1], lineText(got), lineText(want))
				}
			}
		}
	}
}

// A long paragraph after a formula, or after a dollar that never closes, must
// still reach the open-line cache.
func TestMathKeepsTheOpenLineCache(t *testing.T) {
	th := unicodeTheme()
	for _, lead := range []string{`Take \(x^2\) and $\alpha$ here. `, "It costs $5 and ", "`a` It costs $x "} {
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		e.Body.WriteString(lead)
		for range 400 {
			e.Body.WriteString("more words ")
			e.Invalidate()
			if got, want := e.Lines(th, 40), wholeLines(e, th, 40); !reflect.DeepEqual(got, want) {
				t.Fatalf("%q: rows differ", lead)
			}
		}
		if n, ok := openCached(e, th, 40); !ok || n < 50 {
			t.Errorf("%q: only %d rows kept", lead, n)
		}
	}
}

func FuzzMath(f *testing.F) {
	for _, s := range mathPieces {
		f.Add(s)
	}
	f.Add(strings.Repeat(`\frac{`, 200))
	f.Add(strings.Repeat(`{`, 1000))
	f.Fuzz(func(t *testing.T, s string) {
		for _, src := range []string{`\[` + s + `\]`, `\(` + s + `\)`, "$" + s + "$"} {
			for _, r := range renderMarkdown(src, unicodeTheme(), 40, false) {
				if r.Width() > 40 {
					t.Fatalf("%q: a row %d wide", src, r.Width())
				}
			}
		}
	})
}

func BenchmarkMath(b *testing.B) {
	th := unicodeTheme()
	for name, src := range map[string]string{
		"display": `\[P(\text{defect}\mid x)=\sigma\left(\frac{z(x)}{T}\right)\]`,
		"inline":  `where \(\sigma\) is the sigmoid and $T > 0$ the temperature`,
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				renderMarkdown(src, th, 80, false)
			}
		})
	}
}
