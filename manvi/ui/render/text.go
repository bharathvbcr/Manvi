package render

import (
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Span is a run of text sharing one style and an optional OSC 8 hyperlink.
type Span struct {
	Text  string
	Style Style
	Link  string
}

// Line is a styled line of text, built from spans.
//
// Scrollback content is authored as lines of spans rather than as pre-rendered
// strings with escapes embedded. The difference matters when the same content
// has to be wrapped to a new width, searched, copied to the clipboard, or
// re-styled as selected: escapes baked into a string have to be parsed back out
// to do any of that, and parsing escapes out of content is how a renderer
// starts executing the content it is displaying.
type Line []Span

// Text is the line's plain text.
func (l Line) Text() string {
	var b strings.Builder
	for _, s := range l {
		b.WriteString(s.Text)
	}
	return b.String()
}

// Width is the line's column count.
func (l Line) Width() int {
	w := 0
	for _, s := range l {
		w += StringWidth(s.Text)
	}
	return w
}

// Styled builds a single-span line.
func Styled(text string, s Style) Line { return Line{{Text: text, Style: s}} }

// Append adds a span, returning the extended line.
func (l Line) Append(text string, s Style) Line {
	if text == "" {
		return l
	}
	return append(l, Span{Text: text, Style: s})
}

// AppendLink adds a hyperlinked span, returning the extended line.
func (l Line) AppendLink(text, url string, s Style) Line {
	if text == "" {
		return l
	}
	return append(l, Span{Text: text, Style: s, Link: url})
}

// Concat joins two lines into one.
//
// A fresh slice rather than append-in-place: lines are cached and reused across
// frames, and appending into a shared backing array would let one frame's
// composition overwrite another's cached content.
func (l Line) Concat(other Line) Line {
	if len(other) == 0 {
		return l
	}
	out := make(Line, 0, len(l)+len(other))
	out = append(out, l...)
	out = append(out, other...)
	return out
}

// Pad extends the line to w columns with blanks in style s.
func (l Line) Pad(w int, s Style) Line {
	cur := l.Width()
	if cur >= w {
		return l
	}
	return l.Append(spaces(w-cur), s)
}

// Truncate cuts the line to w columns, marking the cut with an ellipsis in the
// style of the span it landed in.
func (l Line) Truncate(w int) Line {
	if w <= 0 {
		return nil
	}
	if l.Width() <= w {
		return l
	}
	budget := w - 1 // room for the ellipsis
	out := make(Line, 0, len(l))
	used := 0
	for _, span := range l {
		sw := StringWidth(span.Text)
		if used+sw <= budget {
			out = append(out, span)
			used += sw
			continue
		}
		cut := TruncateWidth(span.Text, budget-used, "")
		if cut != "" {
			out = append(out, Span{Text: cut, Style: span.Style, Link: span.Link})
		}
		out = append(out, Span{Text: "…", Style: span.Style, Link: span.Link})
		return out
	}
	return out
}

// Draw paints the line into a buffer at x,y and returns the columns consumed.
func (l Line) Draw(b *Buffer, x, y int) int {
	used := 0
	for _, span := range l {
		var linkID uint16
		if span.Link != "" {
			linkID = b.RegisterLink(span.Link)
		}
		used += b.SetStringLinked(x+used, y, span.Text, span.Style, linkID)
	}
	return used
}

// DrawIn paints the line into the first row of a rect, clipped to its width.
func (l Line) DrawIn(b *Buffer, r Rect) {
	if r.Empty() {
		return
	}
	l.Truncate(r.W).Draw(b, r.X, r.Y)
}

// Wrap breaks a line to a width, preferring word boundaries.
//
// Wrapping happens on the styled representation so a span that straddles a
// break keeps its style on both sides. A wrapper that operated on plain text
// and re-applied styles afterwards would have to guess where the boundaries
// went, and gets it wrong on exactly the content that needs it: a tool result
// where the path is one colour and the message another.
//
// A word longer than the width — a URL, a base64 blob, a deep path — is broken
// mid-word rather than allowed to overflow. Overflow in a full-screen TUI does
// not just look wrong; it wraps in the terminal, which shifts every row below
// it and desynchronises the painter's model of the screen.
func (l Line) Wrap(width int) []Line {
	if width <= 0 {
		return nil
	}
	if l.Width() <= width {
		return []Line{l}
	}

	var out []Line
	var cur Line
	curWidth := 0
	// pending holds the word being accumulated, which may span several styles.
	var pending Line
	pendingWidth := 0

	// appendCoalesced appends a slice of span.Text to dst, extending the last
	// Span in place when it comes from the immediately preceding byte range of
	// the same span with the same style and link. This keeps CJK and path
	// wrapping to one Span per wrapped row instead of one Span per token.
	type spanTracker struct {
		src string
		end int
	}
	var curTrack, pendTrack spanTracker
	appendTracked := func(dst Line, tr *spanTracker, span Span, start, end int) Line {
		if start >= end {
			return dst
		}
		if len(dst) > 0 && tr.src == span.Text && tr.end == start &&
			dst[len(dst)-1].Link == span.Link && dst[len(dst)-1].Style.Equal(span.Style) {
			prevLen := len(dst[len(dst)-1].Text)
			dst[len(dst)-1].Text = span.Text[start-prevLen : end]
			tr.end = end
			return dst
		}
		tr.src = span.Text
		tr.end = end
		return append(dst, Span{Text: span.Text[start:end], Style: span.Style, Link: span.Link})
	}

	flushWord := func() {
		if len(pending) == 0 {
			return
		}
		if len(cur) > 0 && len(pending) == 1 && curTrack.src == pendTrack.src &&
			curTrack.end == pendTrack.end-len(pending[0].Text) &&
			cur[len(cur)-1].Link == pending[0].Link && cur[len(cur)-1].Style.Equal(pending[0].Style) {
			prevLen := len(cur[len(cur)-1].Text)
			cur[len(cur)-1].Text = curTrack.src[curTrack.end-prevLen : pendTrack.end]
			curTrack.end = pendTrack.end
		} else {
			cur = append(cur, pending...)
			curTrack = pendTrack
		}
		curWidth += pendingWidth
		pending = nil
		pendingWidth = 0
		pendTrack = spanTracker{}
	}
	breakLine := func() {
		out = append(out, cur)
		cur = nil
		curWidth = 0
		curTrack = spanTracker{}
	}

	for _, span := range l {
		pos := 0
		for pos < len(span.Text) {
			tok, rest, kind := nextWrapToken(span.Text[pos:])
			tokStart := pos
			tokEnd := pos + len(tok)
			pos = len(span.Text) - len(rest)

			ww := StringWidth(tok)

			if kind == wrapTokSpace {
				// Whitespace is a break opportunity: commit the pending word,
				// then keep the space only if the line is not already full.
				flushWord()
				if curWidth+ww <= width {
					cur = appendTracked(cur, &curTrack, span, tokStart, tokEnd)
					curWidth += ww
				} else if curWidth > 0 {
					breakLine()
				}
				continue
			}

			// A CJK token can break before itself as well as after itself.
			if kind == wrapTokCJK {
				flushWord()
			}

			// A word too long for any line is hard-broken.
			if pendingWidth+ww > width {
				flushWord()
				if curWidth > 0 {
					breakLine()
				}
				// The width left in tok is carried down rather than measured
				// again: StringWidth and TruncateWidth each read the whole of
				// what remains, and on a word with no break in it — a base64
				// blob, minified JSON — that made the loop the square of the
				// word's length.
				for ww > width {
					cut, cutWidth := hardBreak(tok, width)
					cur = appendTracked(cur, &curTrack, span, tokStart, tokStart+cut)
					breakLine()
					tok = tok[cut:]
					tokStart += cut
					ww -= cutWidth
				}
			}

			if curWidth+pendingWidth+ww > width {
				if curWidth > 0 {
					// The pending word moves down whole rather than being split
					// at the margin.
					held := pending
					heldWidth := pendingWidth
					heldTrack := pendTrack
					pending, pendingWidth, pendTrack = nil, 0, spanTracker{}
					breakLine()
					pending, pendingWidth, pendTrack = held, heldWidth, heldTrack
				}
			}
			if tok != "" {
				if len(pending) == 0 && (kind == wrapTokCJK || kind == wrapTokBreakAfter) {
					cur = appendTracked(cur, &curTrack, span, tokStart, tokEnd)
					curWidth += ww
				} else {
					pending = appendTracked(pending, &pendTrack, span, tokStart, tokEnd)
					pendingWidth += ww
					// Soft break opportunity after CJK characters and path delimiters ('/', '-', '?').
					if kind == wrapTokCJK || kind == wrapTokBreakAfter {
						flushWord()
					}
				}
			}
		}
	}
	flushWord()
	if len(cur) > 0 || len(out) == 0 {
		out = append(out, cur)
	}
	// Trailing whitespace on a wrapped row is invisible but occupies columns,
	// which matters when the row is later padded or highlighted.
	for i := range out {
		out[i] = trimTrailingSpace(out[i])
	}
	return out
}

// hardBreak is where a word wider than a line is cut: the byte length of the
// longest prefix of at most width columns, and the columns that prefix takes.
// It reads only the prefix. A zero-width rune that follows a full row stays on
// it, as TruncateWidth always kept it, since the row has room for nothing but
// its own width.
//
// The first character may be wider than the whole line — a double-width rune
// at width 1. It is placed on a line of its own, overflowing it, rather than
// cut to nothing: an empty cut consumed nothing, and the loop that calls this
// never ended.
func hardBreak(word string, width int) (cut, cols int) {
	cut, cols, read := scanCut(word, width)
	if probe := runesMeasured; probe != nil {
		probe(read)
	}
	return cut, cols
}

// scanCut is hardBreak's scan, stepping by UAX #29 grapheme cluster so hard
// breaks never split Regional Indicator flag pairs or multi-rune emoji, and
// counting the runes it reads.
func scanCut(word string, width int) (cut, cols, read int) {
	pos := 0
	for pos < len(word) {
		cluster, _ := nextGrapheme(word[pos:])
		read += clusterRuneCount(cluster)
		cw := clusterWidth(cluster)
		if cols+cw > width {
			if pos == 0 {
				return len(cluster), cw, read
			}
			return pos, cols, read
		}
		cols += cw
		pos += len(cluster)
	}
	return len(word), cols, read
}

type wrapTokenKind uint8

const (
	wrapTokWord wrapTokenKind = iota
	wrapTokSpace
	wrapTokCJK
	wrapTokBreakAfter
)

// flagMax is how much of a word that opens like a flag is kept from ending a
// row at a '-'. No real one is longer, and with a bound a cut in a long word
// need look no further back (CutsFlag).
const flagMax = 64

// opensFlag reports whether text starts with a '-', quoted or bracketed or not.
func opensFlag(text string) bool {
	for range 3 {
		r, n := utf8.DecodeRuneInString(text)
		if !strings.ContainsRune("\"'`([{<“‘«", r) {
			break
		}
		text = text[n:]
	}
	return strings.HasPrefix(text, "-")
}

// CutsFlag reports whether text from pos on could wrap in other places by
// itself than it does as a part of text, for want of knowing whether the word
// it is in opened like a flag. It errs towards yes.
func CutsFlag(text string, pos int) bool {
	blank := func(b byte) bool { return b == ' ' || b == '\t' }
	if pos <= 0 || pos >= len(text) || blank(text[pos-1]) {
		return false
	}
	if opensFlag(text[pos:]) {
		return true
	}
	for i := pos - 1; i >= 0 && i > pos-flagMax && !blank(text[i]); i-- {
		// A wrap token starts here only at the start, or after one of these.
		if i > 0 && !blank(text[i-1]) && !isWrapDelimiter(text[i-1]) && text[i-1] < utf8.RuneSelf {
			continue
		}
		if opensFlag(text[i:]) {
			return true
		}
	}
	return false
}

// nextWrapToken returns the next grapheme-aware wrap token from text without
// allocating. It preserves runs of spaces/tabs, yields individual CJK clusters
// as breakable tokens, and ends word tokens after a run of '/', '-', or '?'
// that follows a letter or a digit. One that does not is part of what comes
// after it: a flag, a signed number, a root, the scheme of an address. Nor does
// a '-' further into a flag end one.
func nextWrapToken(text string) (tok, rest string, kind wrapTokenKind) {
	if text == "" {
		return "", "", wrapTokWord
	}
	if text[0] == ' ' || text[0] == '\t' {
		i := 1
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		return text[:i], text[i:], wrapTokSpace
	}

	pos := 0
	// joins is whether the last character ahead of the delimiters at pos is a
	// letter or a digit.
	joins := false
	flag := opensFlag(text)
	ends := func(b byte) bool {
		return joins && (pos == len(text) || !isWrapDelimiter(text[pos])) && !(flag && b == '-' && pos <= flagMax)
	}
	for pos < len(text) {
		b := text[pos]
		if b == ' ' || b == '\t' {
			return text[:pos], text[pos:], wrapTokWord
		}
		if b < utf8.RuneSelf && (pos+1 == len(text) || text[pos+1] < utf8.RuneSelf) {
			pos++
			if !isWrapDelimiter(b) {
				joins = b >= '0' && b <= '9' || b|0x20 >= 'a' && b|0x20 <= 'z'
			} else if ends(b) {
				return text[:pos], text[pos:], wrapTokBreakAfter
			}
			continue
		}
		cluster, _ := nextGrapheme(text[pos:])
		r0, _ := utf8.DecodeRuneInString(cluster)
		if isCJKBreakable(r0) {
			if pos > 0 {
				return text[:pos], text[pos:], wrapTokWord
			}
			end := pos + len(cluster)
			return text[:end], text[end:], wrapTokCJK
		}
		pos += len(cluster)
		if len(cluster) != 1 || !isWrapDelimiter(cluster[0]) {
			joins = unicode.IsLetter(r0) || unicode.IsDigit(r0)
		} else if ends(cluster[0]) {
			return text[:pos], text[pos:], wrapTokBreakAfter
		}
	}
	return text, "", wrapTokWord
}

func isWrapDelimiter(b byte) bool { return b == '/' || b == '-' || b == '?' }

// isCJKBreakable reports whether r is a CJK or fullwidth character that allows
// line break opportunities before and after itself.
func isCJKBreakable(r rune) bool {
	if r < 0x2E80 {
		return false
	}
	switch {
	case r <= 0x33FF: // CJK radicals, Kangxi, Hiragana, Katakana, Bopomofo, Hangul Jamo, CJK symbols
		return true
	case r >= 0x3400 && r <= 0x4DBF: // CJK Unified Ideographs Extension A
		return true
	case r >= 0x4E00 && r <= 0xA4CF: // CJK Unified Ideographs + Yi
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul Syllables
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK Compatibility Ideographs
		return true
	case r >= 0xFE30 && r <= 0xFE4F: // CJK Compatibility Forms
		return true
	case r >= 0xFF01 && r <= 0xFF60: // Fullwidth Forms
		return true
	case r >= 0xFFE0 && r <= 0xFFE6: // Fullwidth Symbol Variants
		return true
	case r >= 0x20000 && r <= 0x3FFFD: // CJK Extensions B-I
		return true
	}
	return false
}

func trimTrailingSpace(l Line) Line {
	for len(l) > 0 {
		last := l[len(l)-1]
		trimmed := strings.TrimRight(last.Text, " \t")
		if trimmed == last.Text {
			return l
		}
		if trimmed == "" {
			l = l[:len(l)-1]
			continue
		}
		l[len(l)-1].Text = trimmed
		return l
	}
	return l
}

// WrapText wraps plain text in one style, splitting on newlines first.
func WrapText(text string, width int, s Style) []Line {
	out := []Line{}
	for _, raw := range strings.Split(text, "\n") {
		out = append(out, Styled(raw, s).Wrap(width)...)
	}
	// This cannot be true: out starts non-nil and append never makes a slice nil.
	// It is here because nilaway does not model append, and without it reports
	// every caller that indexes the result (measured: 70 findings with it
	// absent, 68 with it).
	if out == nil {
		out = []Line{}
	}
	return out
}

// WriteLines writes styled lines to an ordinary stream, one per line.
//
// It is the line-oriented counterpart to the painter, for the places that print
// a styled fragment into a stream they do not own — a mark on stdout, a fixture
// in a test — rather than composing a frame. No cursor movement, no diffing,
// and a reset at the end of every line so a caller cannot leave the stream
// styled.
//
// Styling follows the painter's rule, which means a NoColor profile still
// carries attributes. A caller writing to a pipe that should be entirely plain
// writes Line.Text instead; that decision belongs to the caller, because only
// it knows what its destination is.
func WriteLines(w io.Writer, p Profile, lines []Line) error {
	var b strings.Builder
	for _, l := range lines {
		for _, span := range l {
			b.WriteString(span.Style.sequence(p))
			b.WriteString(span.Text)
		}
		b.WriteString("\x1b[0m\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
