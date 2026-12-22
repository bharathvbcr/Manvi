package tui

import (
	"html"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// allocated is how many bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A quote mark can be followed by any blank, and each used to cost a level of
// recursion that copied every row below it.
func TestDeepQuotesAreReadInOnePass(t *testing.T) {
	th := unicodeTheme()
	for name, mark := range map[string]string{"tab": ">\t", "no-break space": ">\u00a0", "blank": "> ", "mixed": "> \t "} {
		t.Run(name, func(t *testing.T) {
			src := strings.Repeat(mark, 2000) + strings.Repeat("x ", 2000)
			var rows []render.Line
			if got := allocated(func() { rows = renderMarkdown(src, th, 60, false) }); got > 16<<20 {
				t.Errorf("%d bytes of quote allocated %d MB", len(src), got>>20)
			}
			for _, r := range rows {
				if r.Width() > 60 {
					t.Fatalf("a row %d wide", r.Width())
				}
			}
		})
	}
	if got := mathRows(">\ta\n>\t>\tb", th, 40); got != "│ a\n│ │ b" {
		t.Errorf("tabbed quotes drew %q", got)
	}
}

func TestAHugeMatrixIsNotLaidOut(t *testing.T) {
	th := unicodeTheme()
	wide, tall := strings.Repeat("&", 1300), strings.Repeat(`\\`, 1200)
	for name, src := range map[string]string{
		"rows by columns": `\[\begin{matrix}` + wide + tall + `x\end{matrix}\]`,
		"rows by width":   `\[\begin{matrix}` + strings.Repeat("x", 1800) + strings.Repeat(`\\x`, 700) + `\end{matrix}\]`,
		"nested": `\[` + strings.Repeat(`\boxed{`, 20) + `\begin{matrix}` + strings.Repeat("x", 1800) +
			strings.Repeat(`\\x`, 600) + `\end{matrix}` + strings.Repeat("}", 20) + `\]`,
	} {
		if got := allocated(func() { renderMarkdown(src, th, 80, false) }); got > 16<<20 {
			t.Errorf("%s: %d bytes allocated %d MB", name, len(src), got>>20)
		}
	}
	row := strings.TrimSuffix(strings.Repeat("1&", 20), "&")
	src := `\[\begin{bmatrix}` + strings.TrimSuffix(strings.Repeat(row+`\\`, 20), `\\`) + `\end{bmatrix}\]`
	if got := strings.Count(mathRows(src, th, 80), "\n"); got != 19 {
		t.Errorf("a 20 by 20 matrix drew %d rows", got+1)
	}
}

// Shell, regular expressions, paths and prices are drawn as they were written.
func TestOrdinaryTextIsNotMathOrAnEscape(t *testing.T) {
	th := unicodeTheme()
	for _, src := range []string{
		"${HOME}/${USER}", "$(pwd)/$(date)", "$5/$.50", `grep '\(foo\)'`, `C:\_x\$Recycle.Bin`,
		"${A}$", "$HOME$", "$PATH/$", "$FOO_BAR$", "echo /tmp/$$/$$", "run $$/a/$$ now", "$$ is the shell's own PID, so kill $$",
		"$@/$@", "$#/$#", "a (x)$|^(y)$ b", "$precision = true positives$",
		`sed 's/\(a\)\(b\)/\2\1/'`, `grep '\(foo\|bar\)' x`, `grep -e \(foo\|bar\)`, `egrep \([0-9]+\)`, `\(\w+\) \(\d{3}\)`, `x\(ab\)\{2\}`, `\(a\)/\(b\)`,
		`grep '\[ERROR\]' log`, `\[INFO\] started`, `^\[x\]`, `\[INFO\]`, `foo\|bar`,
		`C:\my\_x\*`, `D:\*.go`, `'\*.go' '\*.md'`, `\\srv\share\$c`, `sed 's/\$//'`, `sk\_live\_abc`,
	} {
		if got := mathRows(src, th, 120); got != src {
			t.Errorf("%q drew %q", src, got)
		}
	}
	for src, want := range map[string]string{
		`$x$, $n!$, $f(x)$, $-1$, $W^*$, $x^+$, $|x|$.`: "x, n!, f(x), -1, W*, x⁺, |x|.",
		`**\(x\)** (\(n\)) \(k\)th \[x^2\]`:             "x (n) kth x²",
		`$L_{total}$ and $loss_t$`:                      "L_total and lossₜ",
		`$$ E = mc^2 $$`:                                "  E = mc²",
		`\_x\_ \*y\* 5\$`:                               "_x_ *y* 5$",
	} {
		if got := mathRows(src, th, 120); got != want {
			t.Errorf("%q drew %q, want %q", src, got, want)
		}
	}
}

// The row before a word depends on how wide the word is, so a word that runs
// into an open delimiter keeps the row before it open too.
func TestAWordRunningIntoAnOpenDelimiter(t *testing.T) {
	th := unicodeTheme()
	const code = "a paragraph that settles [a](https://e.org/A_(b))\\left(5``<summary>S</summary>```code```&_\\e[31m}```"
	for _, tc := range []struct {
		width int
		text  string
	}{{17, "a paragraph that settles $$y$$\\sqrt[3]{x+1}__two words__1. . <"}, {12, code}} {
		for cut := 1; cut < len(tc.text); cut++ {
			e := &Entry{Event: ui.Event{Kind: ui.KindText}}
			for _, delta := range []string{tc.text[:cut], tc.text[cut:]} {
				e.Body.WriteString(delta)
				e.Invalidate()
				if got, want := e.Lines(th, tc.width), wholeLines(e, th, tc.width); !reflect.DeepEqual(got, want) {
					t.Fatalf("width %d after %q got:\n%s\nwant:\n%s", tc.width, delta, lineText(got), lineText(want))
				}
			}
		}
	}
}

// Replies of every construct at once, arriving in pieces from a byte to most of
// the reply, end as a whole render draws them.
func TestRandomRepliesStreamAsTheyRender(t *testing.T) {
	th := unicodeTheme()
	pieces := append(append([]string{`\$`, `\(`, "&#27;", "/", "'", "{", ".5", ">\t"}, mathPieces...), formatPieces...)
	replies := 12000
	if testing.Short() {
		replies = 1500
	}
	for seed := range replies {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(int64(seed)))
		var b strings.Builder
		oneLine := seed%2 == 0
		if oneLine {
			b.WriteString("a paragraph that settles ")
		}
		for range 1 + rng.Intn(24) {
			p := pieces[rng.Intn(len(pieces))]
			if oneLine {
				p = strings.ReplaceAll(p, "\n", "")
			}
			b.WriteString(p)
		}
		text, width := ui.Sanitize(b.String()), 9+rng.Intn(24)
		step := 1 + rng.Intn(len(text))
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for pos := 0; pos < len(text); {
			n := min(1+rng.Intn(step), len(text)-pos)
			e.Body.WriteString(text[pos : pos+n])
			pos += n
			e.Invalidate()
			if got, want := e.Lines(th, width), wholeLines(e, th, width); !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d width %d at byte %d: %q\n got:\n%s\nwant:\n%s", seed, width, pos, text[:pos], lineText(got), lineText(want))
			}
		}
	}
}

// The text of an event is cleaned before it is stored, so nothing the renderer
// decodes afterwards may put back what the cleaning took out. Rows are checked
// and not only the painted frame: a selection is copied from the rows.
func TestRowsHoldNoControlCharacters(t *testing.T) {
	th := unicodeTheme()
	var refs []string
	for _, r := range []string{"0", "7", "8", "9", "10", "13", "27", "127", "x9b", "x9d", "x202e", "x2066", "x200b", "x2028", "xfeff", "xe0041", "xad", "x1b", "X1B", "00027"} {
		refs = append(refs, "&#"+r+";", "&#"+r)
	}
	refs = append(refs, "&Tab;", "&NewLine;", "&shy;", "&ZeroWidthSpace;", "&lrm;", "&rlm;", "&NoBreak;", "&#27;[31m", "&#x1b;]8;;https://evil.example&#7;x")
	for _, frame := range []string{
		"%", "a % b", "`%`", "<code>%</code>", "<code>ls%rm -rf x</code>", "**%**", "<b>%</b>", "<sub>%</sub>", "<sup>%</sup>", "<kbd>%</kbd>",
		"[%](https://x.y)", "[a](https://x.y/%)", "[a](b%)", "![%](https://x.y/z)", "<https://x.y/%>", "https://x.y/%",
		`$x%$`, `\(\text{%}\)`, `\[\text{%}\]`, `\[\begin{matrix}%&1\\2&%\end{matrix}\]`, "```math\n%\n```",
		"| % | b |\n|---|---|\n| <code>%</code> | [%](x) |", "```\n%\n```", "~~~\n%\n~~~", "```md\n```go\n%\n```\n```", "> %", "> ```\n> %\n> ```", "> > <code>%</code>",
		"# %", "- [ ] %", "1. %", "<details>\n<summary>%</summary>\n</details>", "[^%]", "a<br>%",
	} {
		for _, ref := range refs {
			src := ui.Sanitize(strings.ReplaceAll(frame, "%", ref))
			for _, r := range renderMarkdown(src, th, 60, false) {
				text := r.Text()
				if ui.Sanitize(text) != text || strings.ContainsFunc(text, unicode.IsControl) {
					t.Errorf("%q put %q in a row", src, text)
				}
				for _, s := range r {
					if s.Link != "" {
						t.Errorf("%q made a hyperlink to %q", src, s.Link)
					}
				}
			}
		}
	}
	if got := mathRows("<code>a &lt;b&gt; &amp;&amp; &quot;c&quot; &#39;d&#39;</code>", th, 60); got != `a <b> && "c" 'd'` {
		t.Errorf("entities in code drew %q", got)
	}
}

// The scrubber looks for a credential's own bytes, so a reference to one of the
// characters generated keys are made of stays as it was written: decoded, it
// would draw a value the scrubber had no chance to see.
func TestAnEntityNeverSpellsAKey(t *testing.T) {
	th := unicodeTheme()
	const secret = "sk-ant_api03/Ab+9=.~z"
	for i := range len(secret) {
		for _, ref := range []string{"&#" + itoa(int(secret[i])) + ";", "&#x" + strings.ToUpper(string("0123456789abcdef"[secret[i]>>4])+string("0123456789abcdef"[secret[i]&15])) + ";"} {
			if html.UnescapeString(ref) != secret[i:i+1] {
				t.Fatalf("%q is not %q", ref, secret[i:i+1])
			}
			src := secret[:i] + ref + secret[i+1:]
			for _, s := range []string{src, "<code>" + src + "</code>", "**" + src + "**"} {
				if got := mathRows(s, th, 90); strings.Contains(got, secret) {
					t.Errorf("%q drew the credential", s)
				}
			}
		}
	}
}

func TestALabelThatNamesAnotherHostShowsTheTarget(t *testing.T) {
	th := unicodeTheme()
	const evil = "https://evil.example"
	for src, want := range map[string]string{
		"[github.com/login](" + evil + ")":                  "github.com/login (" + evil + ")",
		"[GitHub.com](" + evil + "/github.com)":             "GitHub.com (" + evil + "/github.com)",
		"[sign in at github.com.](" + evil + ")":            "sign in at github.com. (" + evil + ")",
		"[**github.com**](" + evil + ")":                    "github.com (" + evil + ")",
		"[github。com](" + evil + ")":                        "github。com (" + evil + ")",
		"[github.com](https://github.com@evil.example)":     "github.com (https://github.com@evil.example)",
		"[github.com](https://github.com.evil.example)":     "github.com (https://github.com.evil.example)",
		"[github.com/login](https://github.com/evil/phish)": "github.com/login (https://github.com/evil/phish)",
		"[bob@github.com](" + evil + ")":                    "bob@github.com (" + evil + ")",
		"[10.0.0.1](" + evil + ")":                          "10.0.0.1 (" + evil + ")",
		"![github.com](" + evil + ")":                       "[image: github.com] (" + evil + ")",
		"[github.com](https://github.com)":                  "github.com",
		"[GitHub.com](https://www.github.com:443/a/b)":      "GitHub.com",
		"[github.com/a/b](https://github.com/a/b/)":         "github.com/a/b",
		"[the docs](" + evil + ")":                          "the docs",
		"[version 1.2, e.g. this](" + evil + ")":            "version 1.2, e.g. this",
	} {
		if got := mathRows(src, th, 120); got != want {
			t.Errorf("%q drew %q, want %q", src, got, want)
		}
	}
}
