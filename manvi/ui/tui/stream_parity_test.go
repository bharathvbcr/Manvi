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
		// Non-link brackets: JSON arrays and bracketed log tags must stay on the
		// incremental open-line cache path.
		`["a","b"]`, `{"tags":["a","b"],"v":1.5},`, "[INFO] ", "[warn] ", "[label]",
	}
	// openOtherBlanks are blanks that are not ' ' or '\t' but that Wrap's
	// TrimSpace calls blank. A line holding one is laid out whole, so they are
	// mixed in for some seeds only: a line that has one stops testing the cache.
	openOtherBlanks  = []string{rs(0xa0), rs(0x3000), rs(0x2003), rs(0x85), rs(0x2028), "\r", "\v"}
	openMarkupPieces = []string{
		"`", "``", "```", "`code`", "`unclosed ", "**", "**bold**", "*", "*italic*", "~~", "~~strike~~", "~",
		"[doc](https://example.com)", "[", "[label](https://example.com/a)", "[label](url", `["a","b"],`, "[a]([b](",
		"\n", "\n\n", "\r\n",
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
		live: e.live, until: e.until, foldSet: e.foldSet, secrets: e.secrets,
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
		openRun := 0
		for _, raw := range strings.Split(b.String(), "\n") {
			wasCode := st.inCode
			// A fence opens on three or more backticks with none after them, and
			// closes on at least as many with nothing after them. One can open
			// beside a list marker.
			trimmed := strings.TrimSpace(raw)
			if !wasCode {
				trimmed = trimmed[markerLen(trimmed):]
			}
			info := strings.TrimLeft(trimmed, "`")
			run := len(trimmed) - len(info)
			fence := run >= 3 && !strings.Contains(info, "`")
			if wasCode {
				fence = run >= openRun && info == ""
			} else if fence {
				openRun = run
			}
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
			if fence {
				wantRows := 0
				if !wasCode && (normalizeLang(strings.TrimSpace(info)) != "" || trimmed != strings.TrimSpace(raw)) {
					wantRows = 1
				}
				if len(rows) != wantRows {
					t.Fatalf("seed %d: fence line %q drew %d row(s), want %d", seed, raw, len(rows), wantRows)
				}
			}
			lines++
		}
	}
	t.Logf("%d lines over 60 seeds", lines)
}

// TestSettledMeansForGood: a line settled calls a paragraph stays one, and
// laid out as a paragraph, whatever is added to it on the same line — including
// inline markup, which openRows checkpoints incrementally. The flips are the
// ones a looser test gets wrong: a "-" that is a list item only when text
// follows its blank, and a fence that needs a third backtick.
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
			if !st.settled(head + tail) {
				t.Fatalf("%q: settled became false after extending on the same line", head+tail)
			}
			width := 8 + rng.Intn(100)
			got := st.line(nil, head+tail, th, width)
			want := parseInlineSpans(head+tail, th, th.Base()).Wrap(width)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%q at %d: a settled line is not laid out as parseInlineSpans.Wrap", head+tail, width)
			}
		}
	}
	if settled == 0 {
		t.Fatal("no generated line settled; the test checked nothing")
	}
	if (&mdState{inCode: true}).settled(strings.Repeat("x", 40)) {
		t.Fatal("a line inside a fence settled")
	}
	t.Logf("%d settled lines extended and re-laid out as paragraphs", settled)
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

// A late inline marker preserves previously cached rows while matching a whole
// render, whereas a line break (or fence after a break) finishes the open line
// and clears the open-line cache.
func TestLateMarkerDropsTheOpenLineCache(t *testing.T) {
	th := Dark()
	for _, tc := range []struct {
		name     string
		deltas   []string
		wantDrop bool
	}{
		{"backtick", []string{"`"}, false},
		{"bold in one delta", []string{"**"}, false},
		{"bold split across deltas", []string{"*", "*"}, false},
		{"code span", []string{" see `code` here"}, false},
		{"link in one delta", []string{" see [label](https://example.com) here"}, false},
		{"link split across deltas", []string{" see [label]", "(https://example.com) here"}, false},
		{"break", []string{"\n"}, true},
		{"break then fence", []string{"\n```go\nx := 1"}, true},
	} {
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		const w = 60
		for i := 0; i < 400; i++ {
			e.Body.WriteString("plain-words-and-more-plain-words-without-end,")
			e.Invalidate()
			e.Lines(th, w)
		}
		before, _ := openCached(e, th, w)
		if before == 0 {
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
		after, _ := openCached(e, th, w)
		if tc.wantDrop && after != 0 {
			t.Errorf("%s: %d rows still cached after block break", tc.name, after)
		}
		if !tc.wantDrop && after < before {
			t.Errorf("%s: inline marker dropped cached rows (%d -> %d)", tc.name, before, after)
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

// Minified JSON containing array brackets (the benchmark's "json" shape) must
// stay on the incremental open-line cache path rather than falling back to a
// full-line layout on every frame.
func TestOpenLineKeepsItsRowsForJSON(t *testing.T) {
	th := Dark()
	e := &Entry{Event: ui.Event{Kind: ui.KindText}}
	const w = 80
	const chunk = 20
	payload := openLinePayload("json", (3000+50)*chunk)
	pos := 0
	for i := 0; i < 3000; i++ {
		e.Body.WriteString(payload[pos : pos+chunk])
		pos += chunk
		e.Invalidate()
		e.Lines(th, w)
	}
	sl := &e.stream[e.streamLast]
	kept := len(sl.open.rows)
	if kept < 700 {
		t.Fatalf("a %d-byte json line holds %d finished rows; expected nearly all of its %d", e.Body.Len(), kept, e.Body.Len()/(w-gutter))
	}
	first := &sl.open.rows[0][0]
	for i := 0; i < 50; i++ {
		e.Body.WriteString(payload[pos : pos+chunk])
		pos += chunk
		e.Invalidate()
		got := e.Lines(th, w)
		if i == 49 {
			want := wholeLines(e, th, w)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("final json rows differ from a whole render (%d vs %d rows)", len(got), len(want))
			}
		}
	}
	if &sl.open.rows[0][0] != first {
		t.Fatal("a json delta rebuilt rows that were already final")
	}
	if tail := e.Body.Len() - len(sl.src) - len(sl.open.prefix); tail > 6*w {
		t.Fatalf("a frame wraps %d bytes of a json line; it should wrap a few rows", tail)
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

// TestOpenLineCachesMinifiedJSONAndClosedInlineSpans verifies that openCached
// advances incrementally on 160 KB minified JSON (containing literal "[...]")
// and on long single-line paragraphs containing closed inline markdown spans,
// while matching wholeLines cell-for-cell and style-for-style.
func TestOpenLineCachesMinifiedJSONAndClosedInlineSpans(t *testing.T) {
	th := Dark()
	const w = 120

	t.Run("minified_json_160kb", func(t *testing.T) {
		payload := openLinePayload("json", 160_000)
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		prev := 0
		advances := 0
		for pos := 0; pos < len(payload); {
			n := min(200, len(payload)-pos)
			e.Body.WriteString(payload[pos : pos+n])
			pos += n
			e.Invalidate()
			got := e.Lines(th, w)
			if pos%(20_000) == 0 || pos == len(payload) {
				want := wholeLines(e, th, w)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("json at byte %d: incremental rows differ from wholeLines", pos)
				}
			}
			if c, ok := openCached(e, th, w); ok && c > prev {
				advances++
				prev = c
			}
		}
		if prev < 1000 || advances < 100 {
			t.Fatalf("minified JSON did not cache incrementally: cached=%d advances=%d", prev, advances)
		}
	})

	t.Run("closed_inline_spans", func(t *testing.T) {
		segment := "Here is `code_span`, **bold text**, ~~old text~~, *italic*, [docs](https://example.com/docs), and [literal] array. "
		payload := strings.Repeat(segment, 60)
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		prev := 0
		advances := 0
		for pos := 0; pos < len(payload); {
			n := min(17, len(payload)-pos)
			e.Body.WriteString(payload[pos : pos+n])
			pos += n
			e.Invalidate()
			got := e.Lines(th, w)
			want := wholeLines(e, th, w)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("closed spans at byte %d: incremental rows differ from wholeLines\n got tail: %q\nwant tail: %q",
					pos, lineText(got[max(0, len(got)-3):]), lineText(want[max(0, len(want)-3):]))
			}
			if c, ok := openCached(e, th, w); ok && c > prev {
				advances++
				prev = c
			}
		}
		if prev < 30 || advances < 10 {
			t.Fatalf("closed inline spans did not cache incrementally: cached=%d advances=%d", prev, advances)
		}
	})
}

// TestOpenLineLateClosingAndUnpairedDelimiters verifies parity when delimiters
// close across arbitrary delta boundaries (including width-shrinking pull-ups),
// when unpaired delimiters appear mid-line, and when links/brackets are literal.
func TestOpenLineLateClosingAndUnpairedDelimiters(t *testing.T) {
	th := Dark()
	cases := []struct {
		name  string
		text  string
		width int
	}{
		{
			name:  "late_closing_bold_shrinks_onto_previous_row",
			text:  strings.Repeat("word ", 20) + "xxxxx **open** tail " + strings.Repeat("more ", 20),
			width: 14,
		},
		{
			name:  "late_closing_link_shrinks_onto_previous_row",
			text:  strings.Repeat("word ", 20) + "see [lbl](https://example.com/very/long/url/that/disappears) end " + strings.Repeat("more ", 20),
			width: 18,
		},
		{
			name:  "late_closing_code_italic_strike",
			text:  strings.Repeat("alpha beta ", 15) + "`code across words` and *italic across words* and ~~strike across words~~ " + strings.Repeat("gamma ", 20),
			width: 24,
		},
		{
			name:  "unpaired_delimiters_and_literal_brackets",
			text:  strings.Repeat(`{"tags":["a","b"],"x":[nested [br]]} `, 10) + "[lbl](bad url) `unclosed " + strings.Repeat("tail ", 20) + "**also open " + strings.Repeat("end ", 20),
			width: 30,
		},
		{
			name:  "trailing_tilde_and_star_runs",
			text:  strings.Repeat("plain text here ", 10) + "****bold** ~~~~strike~~ *a *b* a``b " + strings.Repeat("after ", 20),
			width: 22,
		},
		{
			name:  "empty_code_span_with_spaces",
			text:  strings.Repeat("xxxx ", 12) + "xxxx `` yyyy " + strings.Repeat("zzzz ", 12),
			width: 14,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, step := range []int{1, 2, 3, 7, 19} {
				e := &Entry{Event: ui.Event{Kind: ui.KindText}}
				for pos := 0; pos < len(tc.text); {
					n := min(step, len(tc.text)-pos)
					e.Body.WriteString(tc.text[pos : pos+n])
					pos += n
					e.Invalidate()
					got, want := e.Lines(th, tc.width), wholeLines(e, th, tc.width)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("step %d at byte %d/%d: rows differ (%d vs %d)\n got:\n%s\nwant:\n%s",
							step, pos, len(tc.text), len(got), len(want), lineText(got), lineText(want))
					}
				}
			}
		})
	}
}

// TestInlineScannerLinearTime verifies that scanInlineSpans stays linear and
// marks permanent literals accurately on adversarial repeated delimiters.
func TestInlineScannerLinearTime(t *testing.T) {
	th := Dark()
	base := th.Base()

	// Permanently literal bracket patterns must leave unresolved == len(s).
	for _, s := range []string{
		`{"tags":["a","b"],"v":1.5},`,
		"[outer [inner] tail",
		"[label](url with space) tail",
		"[label]() tail",
		"[] tail",
		"a * b * c",
		"a ~ b ~ c",
	} {
		_, _, unresolved := scanInlineSpans(s, th, base, true)
		if unresolved != len(s) {
			t.Errorf("%q: unresolved = %d, want %d (permanently literal)", s, unresolved, len(s))
		}
	}

	// Adversarial repeated unpaired delimiters must complete quickly (O(n), not O(n^2)).
	for _, tc := range []struct {
		name string
		s    string
	}{
		{"backticks", strings.Repeat("`a", 20000) + "`"},
		{"double_stars", strings.Repeat("**", 20000) + "x"},
		{"single_stars", strings.Repeat("*a ", 20000)},
		{"double_tildes", strings.Repeat("~~", 20000) + "x"},
		{"nested_links_unclosed", strings.Repeat("[a](", 20000)},
		{"nested_links_space", strings.Repeat("[a](", 20000) + " "},
		{"underscores", strings.Repeat("_a ", 20000)},
		{"tags", strings.Repeat("<b>", 20000)},
		{"nested_tags", strings.Repeat("<b><i><u><s>", 5000) + "x</s></u></i></b>"},
		{"addresses", strings.Repeat("https://a", 20000)},
		{"backtick_runs", strings.Repeat("` `` ``` ```` ", 5000)},
		{"dollars", strings.Repeat("$a ", 20000)},
		{"math_opens", strings.Repeat(`\(`, 20000)},
	} {
		line, _, _ := scanInlineSpans(tc.s, th, base, true)
		if len(line) == 0 {
			t.Fatalf("%s: unexpected empty output", tc.name)
		}
	}
}

// An indented line keeps its finished rows as one at the margin does, whether
// it is set in under an item or is code, and draws what a whole render draws.
func TestIndentedOpenLineKeepsItsRows(t *testing.T) {
	th := unicodeDark()
	for name, head := range map[string]string{
		"item": "- item\n  ", "nested": "- item\n\n    ", "tab": "- item\n\t", "code": "It:\n\n    ",
		"deep": "- item\n             ", "deep code": "It:\n\n             ", "alone": "  ", "deep tabs": "- item\n\t\t\t",
	} {
		for _, width := range []int{12, 17, 40, 80} {
			for _, agent := range []string{"", "child"} {
				e := &Entry{Event: ui.Event{Kind: ui.KindText, Agent: agent}}
				text := head + "the first words of it " + strings.Repeat("and more words --no-verify, 界界 a/path/of-it **with  ** `code` ", 12) +
					strings.Repeat("0123456789", 30) + " end\n  and *one* more"
				most := 0
				for pos := 0; pos < len(text); pos += 7 {
					e.Body.WriteString(text[pos:min(pos+7, len(text))])
					e.Invalidate()
					got, gotMeta := e.linesAndMeta(th, width)
					ref := &Entry{Event: e.Event, whole: true}
					ref.Body.WriteString(e.Body.String())
					want, wantMeta := ref.linesAndMeta(th, width)
					if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotMeta, wantMeta) {
						t.Fatalf("%s at %d, after %d bytes:\n got:\n%s\nwant:\n%s", name, width, e.Body.Len(), lineText(got), lineText(want))
					}
					kept, _ := openCached(e, th, width)
					most = max(most, kept)
				}
				// Blanks that leave the first word no room are a row of their own,
				// and nothing is kept after one.
				if most < 5 && (width >= 40 || !strings.HasPrefix(name, "deep")) {
					t.Errorf("%s at %d: at most %d rows were kept", name, width, most)
				}
			}
		}
	}
}

// Random indented lines, with every construct that ends or bypasses the cache.
func TestRandomIndentedOpenLinesMatchAWholeRender(t *testing.T) {
	th := Dark()
	kept := 0
	for seed := int64(1); seed <= 60; seed++ {
		// #nosec G404 -- seeded fixture data: reproducing a run is the point, secrecy is not.
		rng := rand.New(rand.NewSource(seed))
		text := []string{"", "- a\n", "It:\n\n", "- a\n\n"}[rng.Intn(4)] + strings.Repeat([]string{" ", " ", "\t"}[rng.Intn(3)], 1+rng.Intn(12)) +
			growOpenLine(rng, 120, 25*rng.Intn(3), rng.Intn(4) == 0)
		width := 11 + rng.Intn(70)
		e := &Entry{Event: ui.Event{Kind: ui.KindText}}
		for pos := 0; pos < len(text); {
			n := min(1+rng.Intn(40), len(text)-pos)
			e.Body.WriteString(text[pos : pos+n])
			pos += n
			e.Invalidate()
			got, gotMeta := e.linesAndMeta(th, width)
			ref := &Entry{Event: e.Event, whole: true}
			ref.Body.WriteString(e.Body.String())
			want, wantMeta := ref.linesAndMeta(th, width)
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotMeta, wantMeta) {
				t.Fatalf("seed %d at %d, after %q:\n got:\n%s\nwant:\n%s", seed, width, e.Body.String(), lineText(got), lineText(want))
			}
			if c, ok := openCached(e, th, width); ok {
				kept += c
			}
		}
	}
	if kept == 0 {
		t.Error("no row was kept, so nothing was checked")
	}
}
