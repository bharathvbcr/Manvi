package tui

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// TestStreamedReplyLaysOutAsAWholeOne holds the incremental tail layout to the
// full one on the inputs a wrap is most likely to get wrong: double-width runes
// and emoji, combining marks, escape sequences that arrive whole, a line far
// wider than the pane, fences opened and closed across deltas, a multi-byte
// rune split between two deltas, and a resize between any two deltas. After
// every delta the frame must equal, cell for cell and style for style, what a
// transcript that renders the same text in one pass draws.
func TestStreamedReplyLaysOutAsAWholeOne(t *testing.T) {
	deltas := []string{
		"plain words ", "宽字符混合ですよ", "😀👩‍👩‍👧 ", "é́ ", "\x1b[31mred\x1b[0m ",
		"\x1b]0;title\x07", "\n", "\r\n", "\t tabbed ", strings.Repeat("w", 5000), strings.Repeat("界", 700),
		"```go\nx := 1\n", "```\n", "**bold", "** and `code", "` done\n", "# head\n", "- item\n", "1. one\n",
		"> quote\n", "|a|b|\n", "​‍", "a\xe7", "\x95b", "  \n", "",
	}
	themes := []Theme{Dark(), NoColorTheme()}
	for seed := int64(1); seed <= 8; seed++ {
		rng := rand.New(rand.NewSource(seed))
		s := NewScrollback()
		s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "turn"})
		th := themes[seed%2]
		w, h := 60, 20
		for step := 0; step < 150; step++ {
			s.Append(ui.Event{Kind: ui.KindText, Text: deltas[rng.Intn(len(deltas))]})
			if rng.Intn(6) == 0 {
				w, h = 8+rng.Intn(120), 3+rng.Intn(40)
			}
			if rng.Intn(3) != 0 {
				continue
			}
			ref := cloneUncached(s)
			got, want := render.NewBuffer(w, h), render.NewBuffer(w, h)
			gt := s.Draw(got, got.Bounds(), th, true)
			wt := ref.Draw(want, want.Bounds(), th, true)
			if gt != wt || !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d step %d (%dx%d): streamed layout differs from a whole one (total %d vs %d)\n got:\n%s\nwant:\n%s",
					seed, step, w, h, gt, wt, bufferString(got), bufferString(want))
			}
		}
	}
}

// openPlainPieces and openMarkupPieces are what a long open line is grown from. The plain ones are
// the classes a wrap can get wrong — double-width and ZWJ runes, combining and
// zero-width marks, tabs and runs of blanks, escape sequences, a long unbroken
// token — and a rune is cut between deltas wherever the cut falls. The markup
// ones are what ends the cache: a marker, a break, anything that can make the
// line something other than a paragraph.
var (
	openPlainPieces = []string{
		"plain words here ", "a", "bc ", " ", "  ", "\t", " \t ",
		"宽字符混合ですよ", "界", "日本語のテキスト", "ｆｕｌｌ", "한국어",
		"😀", "👩‍👩‍👧 ", "👩\u200d", "\u200d", "\u200b", "\ufeff",
		"é", "́̂", "é́", "\xcc\x81", "\xe7\x95\x8c",
		"\x1b[31m", "\x1b[0m", "\x1b]0;title\x07", "\x1b]8;;http://x\x1b\\",
		"a\xe7", "\x95b", "\xe7", "\xff", "\xf0\x9f", "\xe6\x97",
		"https://example.com/a/very/long/path/that/never/breaks/anywhere?q=1&r=2",
		// A zero-width rune of four bytes (a tag character, a variation
		// selector, as in a flag emoji), which is three invalid bytes of one
		// column each until its last byte arrives.
		rs(0xE0067), rs(0xE0100), rs(0x1F3F4, 0xE0067, 0xE0062, 0xE0065, 0xE007F), rs(0x1D400),
	}
	// openOtherBlanks are blanks that are not ' ' or '\t' but that Wrap's
	// TrimSpace calls blank. A line holding one is laid out whole, so they are
	// mixed in for some seeds only: a line that has one stops testing the cache.
	openOtherBlanks  = []string{rs(0xa0), rs(0x3000), rs(0x2003), rs(0x85), rs(0x2028), "\r", "\v"}
	openMarkupPieces = []string{
		"`", "``", "```", "`code`", "`unclosed ", "**", "**bold**", "*", "\n", "\n\n", "\r\n",
		"```go\n", " - ", "- item\n", "* item\n", "# head\n", "+added\n", "-removed\n", "@@ -1 +1 @@\n", "> quote ",
		// A diff fence, a numbered item and a rule: what a line is then depends
		// on the fence it is in, which a delta boundary must not change.
		"```diff\n", "```patch\n", "1. item\n", "---\n", "diff --git a/x b/x\n",
	}
	// openStarts are how a reply may begin: some settle at once, and some are
	// something else for a while — a list item, a heading, a diff, a fence.
	openStarts = []string{
		"A plain beginning of a reply, long enough. ", "plain-token-with-no-break-at-all-in-it-",
		"   indented but plain, and long enough to settle ", "- a list item that goes on and on and on ",
		"# a heading that goes on and on and on ", "+an added line that goes on and on and on ",
		"```\nfenced text that goes on and on and on and on ", "-", "  -", "--- a/x\n", "diff --git a/x b/x\n",
	}
)

// growOpenLine builds a reply of n pieces: a start, then mostly plain pieces
// with a markup one now and then, as a late marker would arrive.
func growOpenLine(rng *rand.Rand, n int, markupRate int, otherBlanks bool) string {
	var b strings.Builder
	b.WriteString(openStarts[rng.Intn(len(openStarts))])
	for i := 0; i < n; i++ {
		switch {
		case markupRate > 0 && rng.Intn(markupRate) == 0:
			b.WriteString(openMarkupPieces[rng.Intn(len(openMarkupPieces))])
		case otherBlanks && rng.Intn(12) == 0:
			b.WriteString(openOtherBlanks[rng.Intn(len(openOtherBlanks))])
		case rng.Intn(10) == 0: // a long word: what the hard break is for
			b.WriteString(strings.Repeat(openPlainPieces[rng.Intn(len(openPlainPieces))], 1+rng.Intn(40)))
		default:
			b.WriteString(openPlainPieces[rng.Intn(len(openPlainPieces))])
		}
	}
	return b.String()
}

// rs is the string of the given code points, for the runes a source file
// would otherwise carry invisibly.
func rs(cps ...rune) string { return string(cps) }

func wholeLines(e *Entry, th Theme, width int) []render.Line {
	fresh := &Entry{Event: e.Event, Folded: e.Folded, Foldable: e.Foldable, whole: true,
		live: e.live, until: e.until, foldSet: e.foldSet,
		call: e.call, absorbed: e.absorbed, under: e.under, result: e.result}
	fresh.Body.WriteString(e.Body.String())
	return fresh.Lines(th, width)
}

// openCached is how many rows of the open line the entry's slot for a width
// holds, and false if it has no slot for it.
func openCached(e *Entry, th Theme, width int) (int, bool) {
	body := max(width-gutter, 8)
	for i := range e.stream {
		if sl := &e.stream[i]; sl.used && sl.body == body && sl.theme == th.Name {
			return len(sl.open.rows), true
		}
	}
	return 0, false
}

// TestMDLinesFitThePaneAndOnlyAFenceChangesState runs mdState.line over random
// lines that hit every construct, its near misses, and fences opening and
// closing, and holds it to the two properties the incremental render is built
// on: every row fits the width it was laid out for, and the only state a line
// leaves behind is whether a fence is open.
//
// It replaces a test that compared line against a copy of its branches as they
// were before the classification moved into kind. That copy pinned the old
// rendering — a diff recognised ahead of a list, so "- item" drew as a removed
// line, and a fence drawn as a box — which is the rendering this package no
// longer has. What each construct now draws is pinned by name in
// cleanui_test.go.
func TestMDLinesFitThePaneAndOnlyAFenceChangesState(t *testing.T) {
	th := Dark()
	lines := 0
	for seed := int64(1); seed <= 60; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		var b strings.Builder
		for i := 0; i < 150; i++ {
			if rng.Intn(3) == 0 {
				b.WriteString(openPlainPieces[rng.Intn(len(openPlainPieces))])
			} else {
				b.WriteString(mdPieces[rng.Intn(len(mdPieces))])
			}
			if rng.Intn(4) == 0 {
				b.WriteString(openMarkupPieces[rng.Intn(len(openMarkupPieces))])
			}
		}
		width := 8 + rng.Intn(120)
		var st mdState
		for _, raw := range strings.Split(b.String(), "\n") {
			wasCode := st.inCode
			fence := strings.HasPrefix(strings.TrimSpace(raw), "```")
			rows := st.line(nil, raw, th, width)
			for _, r := range rows {
				if r.Width() > width {
					t.Fatalf("seed %d: line %q at width %d laid out a row %d wide: %q",
						seed, raw, width, r.Width(), r.Text())
				}
			}
			if (st.inCode != wasCode) != fence {
				t.Fatalf("seed %d: line %q moved the fence state %v -> %v", seed, raw, wasCode, st.inCode)
			}
			if st.pre || st.diff {
				t.Fatalf("seed %d: line %q of a reply set tool-output state", seed, raw)
			}
			if fence && len(rows) != 0 {
				t.Fatalf("seed %d: fence line %q drew %d row(s)", seed, raw, len(rows))
			}
			lines++
		}
	}
	t.Logf("%d lines over 60 seeds", lines)
}

// TestSettledMeansForGood: a line settled calls a paragraph stays one, and
// laid out as a paragraph, whatever is added to it that is not markup — and
// is no longer settled once markup arrives. The flips are the ones a looser
// test gets wrong: a "-" that is a list item only when text follows its
// blank, and a fence that needs a third backtick.
func TestSettledMeansForGood(t *testing.T) {
	th := Dark()
	for _, tc := range []struct{ head, tail string }{
		{"   -          ", "x y"}, {"-          ", "x"}, {"          ``", "`x"}, {"  ", "- item here"},
		{"diff --git", " a/x"}, {"index", " 1234"}, {"@", "@ x"}, {"##", " x"}, {"###", " x"},
		{"+", "+x"}, {"+", "x"}, {"-", "x"}, {"-", "-"},
	} {
		var st mdState
		if st.settled(tc.head) {
			t.Errorf("%q settled, but %q makes it something else (kind %d)", tc.head, tc.head+tc.tail, st.kind(tc.head+tc.tail))
		}
	}

	var st mdState
	settled := 0
	for seed := int64(1); seed <= 40; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		for i := 0; i < 400; i++ {
			head := strings.NewReplacer("\n", "", "\r", "").Replace(growOpenLine(rng, rng.Intn(8), 0, false))
			if !st.settled(head) {
				continue
			}
			settled++
			tail := strings.NewReplacer("\n", "", "\r", "").Replace(growOpenLine(rng, rng.Intn(6), 5, false))
			if k := st.kind(head + tail); k != mdParagraph {
				t.Fatalf("%q settled, but %q is kind %d", head, head+tail, k)
			}
			if got, want := st.settled(head+tail), !hasInlineMarkup(head+tail); got != want {
				t.Fatalf("%q: settled %v, markup-free %v", head+tail, got, want)
			}
			width := 8 + rng.Intn(100)
			if !hasInlineMarkup(head + tail) {
				got := st.line(nil, head+tail, th, width)
				want := render.Styled(head+tail, th.Base()).Wrap(width)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%q at %d: a settled line is not laid out as a plain wrap", head+tail, width)
				}
			}
		}
	}
	if settled == 0 {
		t.Fatal("no generated line settled; the test checked nothing")
	}
	if (&mdState{inCode: true}).settled(strings.Repeat("x", 40)) {
		t.Fatal("a line inside a fence settled")
	}
	// Refined literal-markup predicate: provably literal tokens settle, while
	// active or potentially completable tokens do not.
	prefix := "A plain paragraph long enough to settle: "
	for _, literal := range []string{
		prefix + `["a","b"],`,
		prefix + `[["a","b"],`,
		prefix + `[]`,
		prefix + `a * b * c`,
		prefix + `~10ms ~20ms`,
	} {
		if !st.settled(literal) {
			t.Errorf("provably literal line %q did not settle", literal)
		}
		if got, want := parseInlineSpans(literal, th, th.Base()), render.Styled(literal, th.Base()); !reflect.DeepEqual(got, want) {
			t.Errorf("settled literal line %q rendered differently under parseInlineSpans vs render.Styled", literal)
		}
	}
	for _, nonLiteral := range []string{
		prefix + `["a","b"]`,
		prefix + `["unclosed`,
		prefix + `[label](`,
		prefix + "`code",
		prefix + `**bold`,
		prefix + `~~strike`,
		prefix + `*em`,
		prefix + `trailing~`,
		prefix + `trailing*`,
	} {
		if st.settled(nonLiteral) {
			t.Errorf("active or completable line %q unexpectedly settled", nonLiteral)
		}
	}
	t.Logf("%d settled lines extended and re-laid out as paragraphs", settled)
}

// TestLiteralMarkupRemainsCachedAndActiveMarkupDrops verifies that provably
// literal punctuation keeps the open-line cache engaged while active or
// immediately-openable inline markdown drops it and matches wholeLines.
func TestLiteralMarkupRemainsCachedAndActiveMarkupDrops(t *testing.T) {
	th := Dark()
	const w = 60

	newLongEntry := func() *Entry {
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for i := 0; i < 120; i++ {
			e.Body.WriteString("plain-words-and-more-plain-words-without-end,")
			e.Invalidate()
			e.Lines(th, w)
		}
		if c, _ := openCached(e, th, w); c == 0 {
			t.Fatal("cache never engaged on long plain paragraph")
		}
		return e
	}

	// Literal punctuation must remain cached (including when split across deltas).
	for _, tc := range []struct {
		name   string
		deltas []string
	}{
		{"json array", []string{`["a","b"]`}},
		{"json array split", []string{`["a`, `","b"]`, `,"v":1.5}`}},
		{"nested brackets", []string{`[[nested]`, `,ok`}},
		{"empty brackets", []string{`[]`}},
		{"spaced asterisk", []string{`a * b`}},
		{"spaced asterisk split", []string{`a *`, ` b`}},
		{"single tilde", []string{`~10ms`}},
		{"single tilde split", []string{`~`, `10ms`}},
	} {
		t.Run("keep/"+tc.name, func(t *testing.T) {
			e := newLongEntry()
			for _, d := range tc.deltas {
				e.Body.WriteString(d)
				e.Invalidate()
				got, want := e.Lines(th, w), wholeLines(e, th, w)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("after %q: rows differ from whole render", d)
				}
				if c, _ := openCached(e, th, w); c == 0 {
					t.Fatalf("after %q: cache was unexpectedly dropped", d)
				}
			}
		})
	}

	// Active or immediately-openable markdown must drop the cache and match wholeLines.
	for _, tc := range []struct {
		name   string
		deltas []string
	}{
		{"link open", []string{`[label](`}},
		{"link split", []string{`[label]`, `(https://example.com)`}},
		{"backtick code", []string{"`code"}},
		{"bold", []string{"**bold"}},
		{"strike", []string{"~~strike"}},
		{"strike split", []string{"~", "~strike"}},
		{"italic", []string{"*em"}},
		{"italic split", []string{"*", "em"}},
	} {
		t.Run("drop/"+tc.name, func(t *testing.T) {
			e := newLongEntry()
			for _, d := range tc.deltas {
				e.Body.WriteString(d)
				e.Invalidate()
				got, want := e.Lines(th, w), wholeLines(e, th, w)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("after %q: rows differ from whole render", d)
				}
			}
			if c, _ := openCached(e, th, w); c != 0 {
				t.Fatalf("%d rows still cached after %q", c, tc.name)
			}
		})
	}
}

// TestOpenLineIncrementalScanCursorOn160KBJSON verifies that streaming a 160KB
// minified JSON open line keeps the cache engaged across every delta boundary
// (including frames ending inside an unclosed `["a` array) and advances the
// incremental scan cursor monotonically in O(delta) steps without rescanning
// the full line.
func TestOpenLineIncrementalScanCursorOn160KBJSON(t *testing.T) {
	th := Dark()
	const w = 120
	const base = 160_000
	const extraFrames = 24
	const deltaBytes = 200
	payload := openLinePayload("json", base+extraFrames*deltaBytes)

	e := &Entry{Event: ui.Event{Kind: ui.KindText}}
	e.Body.WriteString(payload[:base])
	e.Invalidate()
	e.Lines(th, w)

	sl := &e.stream[e.streamLast]
	if len(sl.open.rows) < 1000 {
		t.Fatalf("expected >=1000 cached rows on 160KB JSON, got %d", len(sl.open.rows))
	}
	firstRowPtr := &sl.open.rows[0][0]
	prevScanned := len(sl.open.scanned)
	if prevScanned < base-64 {
		t.Fatalf("expected scanned cursor near %d, got %d", base, prevScanned)
	}

	pos := base
	for f := 0; f < extraFrames; f++ {
		e.Body.WriteString(payload[pos : pos+deltaBytes])
		pos += deltaBytes
		e.Invalidate()
		got := e.Lines(th, w)

		if len(sl.open.rows) == 0 {
			t.Fatalf("frame %d (pos %d): cache dropped on JSON payload", f, pos)
		}
		if &sl.open.rows[0][0] != firstRowPtr {
			t.Fatalf("frame %d (pos %d): cached rows were rebuilt instead of reused", f, pos)
		}
		curScanned := len(sl.open.scanned)
		if curScanned < prevScanned {
			t.Fatalf("frame %d (pos %d): scan cursor regressed from %d to %d", f, pos, prevScanned, curScanned)
		}
		// Unscanned tail should stay bounded by a single JSON array element
		// (never rescanning from 0).
		if unscanned := pos - curScanned; unscanned > 64 {
			t.Fatalf("frame %d (pos %d): unscanned tail too large (%d bytes)", f, pos, unscanned)
		}
		prevScanned = curScanned

		// Spot-check parity with whole render (including frames ending inside `["a`).
		if f%3 == 0 || pos%48 == 32 {
			want := wholeLines(e, th, w)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("frame %d (pos %d): incremental JSON rows differ from whole render", f, pos)
			}
		}
	}
}

// TestParseInlineSpansByteParityAndLinearTime verifies UTF-8 byte-level
// parseInlineSpans behavior across all inline constructs and confirms unpaired
// delimiter sequences do not degrade quadratically.
func TestParseInlineSpansByteParityAndLinearTime(t *testing.T) {
	th := Dark()
	base := th.Base()

	// Verify exact spans for mixed ASCII/UTF-8 inline constructs.
	line := "α `code` **bold** ~~strike~~ *em* [lbl](https://x.y) a * b ~10ms [] [[x] ****a**"
	got := parseInlineSpans(line, th, base)
	want := render.Line{
		{Text: "α ", Style: base},
		{Text: "code", Style: th.Status(StatusInfo)},
		{Text: " ", Style: base},
		{Text: "bold", Style: base.With(render.Bold)},
		{Text: " ", Style: base},
		{Text: "strike", Style: base.With(render.Strike)},
		{Text: " ", Style: base},
		{Text: "em", Style: base.With(render.Italic)},
		{Text: " ", Style: base},
		{Text: "lbl", Style: th.Status(StatusInfo).With(render.Underline)},
		{Text: " a * b ~10ms [] [[x] *", Style: base},
		{Text: "*a", Style: base.With(render.Bold)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseInlineSpans mismatch:\n got: %#v\nwant: %#v", got, want)
	}

	// Unstyled lines containing literal punctuation must return a single base-styled span.
	for _, plain := range []string{
		`{"tags":["a","b"],"v":1.5}`,
		`a * b * c`,
		`~10ms`,
		`[label](no-close-paren`,
		`[label](has space)`,
		`[](https://empty-label)`,
		`[label]()`,
		`*unclosed`,
		`**unclosed`,
		`~~unclosed`,
		"`unclosed",
	} {
		g := parseInlineSpans(plain, th, base)
		w := render.Styled(plain, base)
		if !reflect.DeepEqual(g, w) {
			t.Errorf("parseInlineSpans(%q) = %#v, want single base span %#v", plain, g, w)
		}
	}

	// Adversarial unpaired delimiters must stay linear time.
	for _, adv := range []string{
		strings.Repeat("[a](", 10_000) + " ",
		strings.Repeat("[a](", 10_000),
		strings.Repeat("*a ", 10_000),
		strings.Repeat("**", 10_000),
		strings.Repeat("~~", 10_000),
	} {
		g := parseInlineSpans(adv, th, base)
		if g.Text() != adv {
			t.Fatalf("adversarial input altered text length (%d vs %d)", len(g.Text()), len(adv))
		}
	}
}

// TestOpenLineLayoutMatchesAWholeOne is the guard on the open-line cache:
// across random growth of one reply — wide and zero-width runes, ZWJ,
// escapes, tabs, a rune cut between deltas, markers and breaks arriving late,
// a resize between any two deltas, two widths alternating, an attributed
// entry — the rows a delta's frame gets are exactly the rows a render of the
// whole text in one pass gets, and the cache is shown to have run: it
// advanced, and it was dropped by a late marker.
func TestOpenLineLayoutMatchesAWholeOne(t *testing.T) {
	themes := []Theme{Dark(), NoColorTheme()}
	var compared, advanced, dropped, engaged int
	for seed := int64(1); seed <= 48; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		th := themes[seed%2]
		markupRate := []int{0, 0, 40, 300}[seed%4]
		text := growOpenLine(rng, 400, markupRate, seed%5 < 2)
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		if seed%3 == 0 {
			e.Event.Agent = "sub-agent"
		}
		w1, w2 := 11+rng.Intn(30), 11+rng.Intn(100)
		cached := map[int]int{}
		for pos := 0; pos < len(text); {
			n := 1 + rng.Intn(40)
			if rng.Intn(30) == 0 {
				n = 200 + rng.Intn(2000)
			}
			if rng.Intn(5) == 0 { // a cut inside a rune or an escape sequence
				n = 1 + rng.Intn(4)
			}
			n = min(n, len(text)-pos)
			e.Body.WriteString(text[pos : pos+n])
			pos += n
			e.Invalidate()
			switch rng.Intn(12) {
			case 0:
				w1 = 11 + rng.Intn(130)
			case 1:
				w2 = 11 + rng.Intn(130)
			case 2:
				w1 = 1 + rng.Intn(10) // below the minimum body: clamped
			}
			for _, w := range []int{w1, w2} {
				got := e.Lines(th, w)
				want := wholeLines(e, th, w)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("seed %d at byte %d/%d, width %d: incremental rows differ from a whole render (%d vs %d rows)\n got tail: %q\nwant tail: %q",
						seed, pos, len(text), w, len(got), len(want), lineText(got[max(0, len(got)-3):]), lineText(want[max(0, len(want)-3):]))
				}
				compared++
				if c, ok := openCached(e, th, w); ok {
					if c > cached[w] {
						advanced++
					}
					if c == 0 && cached[w] > 0 {
						dropped++
					}
					if c > 0 {
						engaged++
					}
					cached[w] = c
				}
			}
		}
	}
	t.Logf("%d frames compared with a whole render; cache held rows in %d, advanced %d times, dropped %d times", compared, engaged, advanced, dropped)
	if engaged == 0 || advanced == 0 || dropped == 0 {
		t.Fatalf("the cache did not run (held rows %d, advanced %d, dropped %d): the comparison proved nothing", engaged, advanced, dropped)
	}
}

// A late marker ends the cache however it arrives, including split across two
// deltas, and the rows after it are those of a whole render.
func TestLateMarkerDropsTheOpenLineCache(t *testing.T) {
	th := Dark()
	for _, tc := range []struct {
		name   string
		deltas []string
	}{
		{"backtick", []string{"`"}},
		{"bold in one delta", []string{"**"}},
		{"bold split across deltas", []string{"*", "*"}},
		{"code span", []string{" see `code` here"}},
		{"break", []string{"\n"}},
		{"break then fence", []string{"\n```go\nx := 1"}},
	} {
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		const w = 60
		for i := 0; i < 400; i++ {
			e.Body.WriteString("plain-words-and-more-plain-words-without-end,")
			e.Invalidate()
			e.Lines(th, w)
		}
		if c, _ := openCached(e, th, w); c == 0 {
			t.Fatalf("%s: the cache never engaged on a long plain paragraph", tc.name)
		}
		for _, d := range tc.deltas {
			e.Body.WriteString(d)
			e.Invalidate()
			got, want := e.Lines(th, w), wholeLines(e, th, w)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: rows after %q differ from a whole render\n got tail: %q\nwant tail: %q", tc.name, d, lineText(got[max(0, len(got)-3):]), lineText(want[max(0, len(want)-3):]))
			}
		}
		if c, _ := openCached(e, th, w); c != 0 {
			t.Errorf("%s: %d rows still cached after the marker", tc.name, c)
		}
	}
}

// The rows of an open line that have been kept are the same rows, not equal
// ones, on the next frame, and a frame wraps a few rows' worth of text rather
// than the line: this is what the cache is for.
func TestOpenLineKeepsItsRows(t *testing.T) {
	th := Dark()
	e := &Entry{Event: ui.Event{Kind: ui.KindText}}
	const w = 80
	word := "0123456789abcdefghij"
	for i := 0; i < 3000; i++ {
		e.Body.WriteString(word)
		e.Invalidate()
		e.Lines(th, w)
	}
	sl := &e.stream[e.streamLast]
	first := &sl.open.rows[0][0]
	kept := len(sl.open.rows)
	if kept < 700 {
		t.Fatalf("a %d-byte unbroken line holds %d finished rows; expected nearly all of its %d", e.Body.Len(), kept, e.Body.Len()/(w-gutter))
	}
	for i := 0; i < 50; i++ {
		e.Body.WriteString(word)
		e.Invalidate()
		e.Lines(th, w)
	}
	if &sl.open.rows[0][0] != first {
		t.Fatal("a delta rebuilt rows that were already final")
	}
	if tail := e.Body.Len() - len(sl.src) - len(sl.open.prefix); tail > 6*w {
		t.Fatalf("a frame wraps %d bytes of an unbroken line; it should wrap a few rows", tail)
	}
}

// A four-byte rune of zero width, cut between deltas, is three invalid bytes
// of one column each until it completes. Rows laid out around the inflated
// width must not be kept: every cut of the rune, at every width and every
// length of the word before it, must still lay out as a whole render does.
func TestPartialZeroWidthRuneDoesNotFixRows(t *testing.T) {
	th := Dark()
	for _, cp := range []rune{0xE0100, 0xE0067, 0xE007F} {
		r := rs(cp)
		for w := 11; w <= 40; w++ {
			body := w - gutter
			for rlen := 1; rlen <= 3; rlen++ {
				for plen := body; plen >= 1; plen-- {
					wlen := body - rlen - 1
					if wlen < 1 {
						continue
					}
					text := strings.Repeat("p", plen) + " " + strings.Repeat("r", rlen) + " " + strings.Repeat("w", wlen)
					for cut := 1; cut < len(r); cut++ {
						e := &Entry{Event: ui.Event{Kind: ui.KindText}}
						for _, d := range []string{"0123456789ab ", text + r[:cut], r[cut:] + " tail tail tail tail tail tail tail tail tail"} {
							e.Body.WriteString(d)
							e.Invalidate()
							got, want := e.Lines(th, w), wholeLines(e, th, w)
							if !reflect.DeepEqual(got, want) {
								t.Fatalf("U+%X cut at %d, width %d, word %d, r %d: rows differ\n got:\n%s\nwant:\n%s", cp, cut, w, plen, rlen, lineText(got), lineText(want))
							}
						}
					}
				}
			}
		}
	}
}

// A word of blanks other than ' ' and '\t' is a break to Wrap but not to the
// bookkeeping that keeps rows: it must not leave a kept row that a whole
// render does not have, or an empty one where it has none. The pinned cases are
// streams that did, found by searching 400 seeds; the rest are a few seeds of
// each kind of blank at every width.
func TestOtherBlanksDoNotFixRows(t *testing.T) {
	th := Dark()
	blanks := map[string]string{
		"nbsp": rs(0xa0), "ideographic": rs(0x3000), "em space": rs(0x2003), "next line": rs(0x85),
		"line separator": rs(0x2028), "carriage return": "\r", "vertical tab": "\v", "form feed": "\f",
	}
	stream := func(blank string, seed int64) []string {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		alphabet := []string{"abc ", "word ", " ", "xxxxxxxxxxxx", blank, blank + blank + blank, "plain text", ""}
		deltas := []string{"A plain beginning of a reply, long enough. "}
		for i := 0; i < 160; i++ {
			var b strings.Builder
			for k := 1 + rng.Intn(4); k > 0; k-- {
				b.WriteString(alphabet[rng.Intn(len(alphabet))])
			}
			deltas = append(deltas, b.String())
		}
		return deltas
	}
	frames := 0
	run := func(name string, seed int64, w int) {
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for i, d := range stream(blanks[name], seed) {
			e.Body.WriteString(d)
			e.Invalidate()
			got, want := e.Lines(th, w), wholeLines(e, th, w)
			frames++
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s seed %d width %d delta %d: rows differ\n got:\n%s\nwant:\n%s", name, seed, w, i, lineText(got), lineText(want))
			}
		}
	}
	run("ideographic", 8, 15)
	for name := range blanks {
		for seed := int64(1); seed <= 6; seed++ {
			for _, w := range []int{11, 13, 19, 25} {
				run(name, seed, w)
			}
		}
	}
	t.Logf("%d frames over 8 kinds of blank, compared with a whole render", frames)
}

// FuzzOpenLineLayout streams arbitrary text, cut at arbitrary byte offsets,
// at two widths, and holds every frame to a whole render. Run it for as long as
// the change deserves with: go test ./ui/tui -run '^$' -fuzz FuzzOpenLineLayout
func FuzzOpenLineLayout(f *testing.F) {
	f.Add("A plain beginning of a reply, long enough. xxxxxxxxxxxxxxxxxxxxxxxxxxx yyyyyyyyyyyyyyyyyy zzzzzzzzzzzzzzzzzzzzzzzz", int64(1), uint8(5))
	for _, p := range append(append([]string{}, openPlainPieces...), openOtherBlanks...) {
		f.Add("plain-token-with-no-break "+strings.Repeat(p, 12)+strings.Repeat("abc ", 20), int64(2), uint8(0))
	}
	for _, p := range openMarkupPieces {
		f.Add("plain-token-with-no-break and more more more more "+p+strings.Repeat("abc ", 20), int64(3), uint8(9))
	}
	f.Fuzz(func(t *testing.T, text string, seed int64, wb uint8) {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		if wb%2 == 0 {
			e.Event.Agent = "sub-agent"
		}
		widths := []int{11 + int(wb)%40, 11 + int(wb/3)%60}
		th := Dark()
		for pos := 0; pos < len(text); {
			n := min(1+rng.Intn(24), len(text)-pos)
			e.Body.WriteString(text[pos : pos+n])
			pos += n
			e.Invalidate()
			for _, w := range widths {
				got, want := e.Lines(th, w), wholeLines(e, th, w)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("byte %d/%d width %d: rows differ (%d vs %d)\ntext %q\n got:\n%s\nwant:\n%s", pos, len(text), w, len(got), len(want), e.Body.String(), lineText(got), lineText(want))
				}
			}
		}
	})
}
