package tui

import (
	"html"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Inline markup in a reply: code, emphasis, links, math, and the HTML and
// escapes models mix into Markdown.
//
// The scanner reads a line that may still be arriving. Whatever it decides
// about a delimiter is either permanent — no text added to the line can change
// it — or reported through unresolved, which is what keeps the open-line cache
// from freezing a row that a later delta would draw differently.

const (
	// inlineWindow is how far a delimiter that is common in plain text (an
	// underscore, a tag) looks for its close, and inlineURLMax the longest
	// address read. Past them it is text for good, so a stray one cannot hold
	// a long paragraph out of the cache.
	inlineWindow = 1024
	inlineURLMax = 2048
	// pathWindow is how far back an escape looks for the path it is part of.
	pathWindow = 128
	// inlineDepth bounds markup inside markup.
	inlineDepth = 6
	// maxTicks is the longest run of backticks read as a delimiter.
	maxTicks = 16
)

// hasInlineMarkup reports whether a line contains anything scanInline inspects.
func hasInlineMarkup(line string) bool {
	return strings.ContainsAny(line, "`*~$\\[<&_") || strings.Contains(line, "http")
}

// rawSpan maps one emitted render.Span back to its raw source byte range
// [rawStart, rawEnd) in the scanned line.
type rawSpan struct {
	rawStart int
	rawEnd   int
	styled   bool
	// inner is a span after the first of one construct: the raw text cannot be
	// cut where it begins.
	inner bool
}

func parseInlineSpans(line string, th Theme, baseStyle render.Style) render.Line {
	res, _, _ := scanInlineSpans(line, th, baseStyle, false)
	res, _ = th.scrub(res)
	return res
}

// scanInlineSpans parses inline markup in a single UTF-8 byte pass without
// allocating a rune slice. When track is true and at least one inline
// construct matches, spans is populated in lockstep with the returned
// render.Line; when no inline construct matches, spans is nil (signalling a
// single 1-to-1 literal span covering line). unresolved is the earliest raw
// byte offset where a future appended delta could close an open delimiter, or
// len(line) if all delimiters are resolved or permanently literal.
func scanInlineSpans(line string, th Theme, baseStyle render.Style, track bool) (res render.Line, spans []rawSpan, unresolved int) {
	return scanInlineAfter("", line, th, baseStyle, track)
}

// scanInlineAfter is scanInlineSpans for text that follows prev on the same
// line, or that starts the line when prev is empty.
func scanInlineAfter(prev, line string, th Theme, baseStyle render.Style, track bool) (res render.Line, spans []rawSpan, unresolved int) {
	s := inlineScan{line: line, prev: prev, th: th, base: baseStyle, track: track, unresolved: len(line)}
	s.run()
	return s.res, s.spans, s.unresolved
}

type inlineScan struct {
	line string
	// prev is the text ahead of line on the same line.
	prev  string
	th    Theme
	base  render.Style
	track bool
	depth int

	res        render.Line
	spans      []rawSpan
	unresolved int
	matched    bool
	lit        int

	// What a search to the end of the line did not find, it need not look for
	// again: these keep repeated unpaired delimiters linear.
	noTicks       [maxTicks + 1]bool
	noDoubleStar  bool
	noStar        bool
	noDoubleTilde bool
}

func (s *inlineScan) run() {
	if !hasInlineMarkup(s.line) {
		s.res = render.Styled(s.line, s.base)
		return
	}
	for i := 0; i < len(s.line); {
		switch s.line[i] {
		case '`':
			i = s.code(i)
		case '*':
			i = s.star(i)
		case '~':
			i = s.tilde(i)
		case '_':
			i = s.underscore(i)
		case '$', '\\':
			i = s.mathOrEscape(i)
		case '!':
			i = s.image(i)
		case '[':
			i = s.bracket(i)
		case '<':
			i = s.angle(i)
		case '&':
			i = s.entity(i)
		case 'h':
			i = s.address(i)
		default:
			i++
		}
	}
	if !s.matched {
		s.res, s.spans = render.Styled(s.line, s.base), nil
		return
	}
	s.flush(len(s.line))
}

// open records that text added to the line could change what starts at i.
func (s *inlineScan) open(i int) { s.unresolved = min(s.unresolved, i) }

// before is the byte ahead of i, or 0 at the start of the line. i may be
// negative, for a byte of prev.
func (s *inlineScan) before(i int) byte {
	if i > 0 {
		return s.line[i-1]
	}
	if n := len(s.prev) + i; n > 0 {
		return s.prev[n-1]
	}
	return 0
}

func (s *inlineScan) flush(end int) {
	if end <= s.lit {
		return
	}
	s.res = s.res.Append(s.line[s.lit:end], s.base)
	if s.track {
		s.spans = append(s.spans, rawSpan{rawStart: s.lit, rawEnd: end})
	}
}

// emit draws [from, to) of the line as parts, and returns to.
func (s *inlineScan) emit(from, to int, parts render.Line) int {
	s.flush(from)
	s.matched = true
	s.lit = to
	inner := false
	for _, p := range parts {
		if p.Text == "" {
			continue
		}
		s.res = append(s.res, p)
		if s.track {
			s.spans = append(s.spans, rawSpan{rawStart: from, rawEnd: to, styled: true, inner: inner})
		}
		inner = true
	}
	return to
}

// nested is the markup inside a construct, over the construct's own style.
func (s *inlineScan) nested(text string, style render.Style) render.Line {
	if s.depth >= inlineDepth {
		return render.Styled(text, style)
	}
	in := inlineScan{line: text, th: s.th, base: style, depth: s.depth + 1, unresolved: len(text)}
	in.run()
	return in.res
}

// runAt is how many times the byte at i repeats from there.
func runAt(line string, i int) int {
	n := 1
	for i+n < len(line) && line[i+n] == line[i] {
		n++
	}
	return n
}

// code reads a code span: it ends at a run of as many backticks as opened it,
// so “ a ` b “ can hold one.
func (s *inlineScan) code(i int) int {
	n := runAt(s.line, i)
	start := i + n
	if start == len(s.line) {
		s.open(i)
		return start
	}
	if n > maxTicks {
		return start
	}
	for p := start; !s.noTicks[n]; {
		rel := strings.IndexByte(s.line[p:], '`')
		if rel < 0 {
			break
		}
		p += rel
		m := runAt(s.line, p)
		if m != n {
			p += m
			continue
		}
		if p+n == len(s.line) {
			// Another backtick would make this a longer run, which closes
			// nothing.
			s.open(i)
		}
		text := s.line[start:p]
		if len(text) > 2 && text[0] == ' ' && text[len(text)-1] == ' ' && strings.Trim(text, " ") != "" {
			text = text[1 : len(text)-1]
		}
		// The informational colour, not the brand's red: red text in the
		// middle of a sentence reads as the part that went wrong.
		return s.emit(i, p+n, render.Styled(text, s.th.Status(StatusInfo)))
	}
	s.noTicks[n] = true
	s.open(i)
	return start
}

func (s *inlineScan) star(i int) int {
	line, n := s.line, len(s.line)
	if strings.HasPrefix(line[i:], "***") && i+3 < n && line[i+3] != '*' && line[i+3] != ' ' {
		body, whole := clipTo(line[i+3:], inlineWindow)
		if rel := strings.Index(body, "***"); rel > 0 {
			if !strings.Contains(body[:rel], "*") && body[rel-1] != ' ' {
				return s.emit(i, i+rel+6, s.nested(body[:rel], s.base.With(render.Bold|render.Italic)))
			}
		} else if whole {
			s.open(i)
		}
	}
	if i+1 < n && line[i+1] == '*' {
		if strings.HasPrefix(line[i+2:], "**") {
			// Permanently literal for byte i.
			return i + 1
		}
		end := -1
		if !s.noDoubleStar {
			end = s.closeBold(i)
		}
		if end >= 0 {
			return s.emit(i, end+2, s.nested(line[i+2:end], s.base.With(render.Bold)))
		}
		s.noDoubleStar = true
		s.open(i)
		return i + 1
	}
	// Single '*': at end of line it could still become "**" or "*italic*".
	if i+1 == n || !utf8.FullRuneInString(line[i+1:]) {
		s.open(i)
		return i + 1
	}
	// If the next rune is whitespace, this '*' can never open an italic span.
	if first, _ := utf8.DecodeRuneInString(line[i+1:]); unicode.IsSpace(first) {
		return i + 1
	}
	end := -1
	if !s.noStar {
		end = s.closeItalic(i)
	}
	if end < 0 {
		s.noStar = true
		s.open(i)
		return i + 1
	}
	if last, _ := utf8.DecodeLastRuneInString(line[i+1 : end]); unicode.IsSpace(last) {
		// Closing '*' is preceded by space: permanently literal.
		return i + 1
	}
	return s.emit(i, end+1, s.nested(line[i+1:end], s.base.With(render.Italic)))
}

// starRun is the next run of stars at or after p, or -1, looked for on behalf
// of the one at i; whether bold or italic text could begin right after it, and
// whether some could end right ahead of it.
func (s *inlineScan) starRun(i, p int) (at, n int, opens, shuts bool) {
	rel := strings.IndexByte(s.line[p:], '*')
	if rel < 0 {
		return -1, 0, false, false
	}
	at = p + rel
	n = runAt(s.line, at)
	if after := at + n; after < len(s.line) {
		opens = s.line[after] != ' ' && s.line[after] != '\t'
	} else {
		// What follows decides, and more stars would make it another run.
		s.open(i)
	}
	return at, n, opens, at > 0 && s.line[at-1] != ' ' && s.line[at-1] != '\t'
}

// closeBold is where the "**" closing the one at i starts, or -1. A run of
// three or more ends italic text opened inside the bold as well.
func (s *inlineScan) closeBold(i int) int {
	p, italic := i+2, false
	if p < len(s.line) && s.line[p] == '*' {
		p, italic = p+1, true
	}
	for p < len(s.line) {
		at, n, opens, shuts := s.starRun(i, p)
		switch {
		case at < 0:
			return -1
		case n > 2 && italic && shuts:
			return at + 1
		case n > 1:
			return at
		case italic:
			italic = !shuts
		default:
			italic = opens
		}
		p = at + n
	}
	return -1
}

// closeItalic is where the "*" closing the one at i is, or -1. Bold text inside
// is stepped over, but only once it is known to end: until then its opening run
// is the first star, as it is for an unpaired one.
func (s *inlineScan) closeItalic(i int) int {
	bold := -1
	for p := i + 1; p < len(s.line); {
		at, n, opens, shuts := s.starRun(i, p)
		switch {
		case at < 0:
			s.open(i)
			return bold
		case bold >= 0 && n > 2 && shuts:
			return at + 2
		case bold >= 0 && n == 2:
			if shuts {
				bold = -1
			}
		case bold >= 0:
			return bold
		case n == 2 && opens:
			bold = at
		default:
			return at
		}
		p = at + n
	}
	return bold
}

func (s *inlineScan) tilde(i int) int {
	line, n := s.line, len(s.line)
	if i+1 == n {
		// Trailing '~' could become "~~" on the next delta.
		s.open(i)
		return i + 1
	}
	if line[i+1] != '~' {
		return i + 1
	}
	rel := -1
	if !s.noDoubleTilde && i+2 < n {
		rel = strings.Index(line[i+2:], "~~")
	}
	if rel > 0 {
		end := i + 2 + rel
		return s.emit(i, end+2, s.nested(line[i+2:end], s.base.With(render.Strike)))
	}
	if rel < 0 {
		s.noDoubleTilde = true
		s.open(i)
	}
	// rel == 0 (e.g. "~~~~") is permanently literal for byte i.
	return i + 1
}

// clipTo is s cut to limit bytes, and whether that is all of it: a search of
// the cut that fails has failed for good, one of the whole has not.
func clipTo(s string, limit int) (cut string, whole bool) {
	if len(s) > limit {
		return s[:limit], false
	}
	return s, true
}

// underscore reads _italic_, __bold__ and ___both___. An underscore beside a
// letter, a digit, a dot or a slash is part of a name, and so is __init__: a
// coding agent writes more of those than of one-word bold.
func (s *inlineScan) underscore(i int) int {
	line, n := s.line, runAt(s.line, i)
	start := i + n
	if c := s.before(i); isAlnum(c) || c == '.' || c == '/' || c == '\\' {
		return start
	}
	if start == len(line) {
		s.open(i)
		return start
	}
	if n > 3 || line[start] == ' ' || line[start] == '\t' {
		return start
	}
	for p := start; p < len(line) && p < start+inlineWindow; {
		if line[p] != '_' {
			p++
			continue
		}
		m := runAt(line, p)
		end := p + m
		closes := m == n && line[p-1] != ' ' && (end == len(line) || !isAlnum(line[end]))
		if !closes {
			p = end
			continue
		}
		if end == len(line) {
			s.open(i)
		}
		text := line[start:p]
		if n == 2 && isLowerName(text) {
			return end
		}
		return s.emit(i, end, s.nested(text, s.base.With([]render.Attr{render.Italic, render.Bold, render.Bold | render.Italic}[n-1])))
	}
	if len(line) <= start+inlineWindow {
		s.open(i)
	}
	return start
}

func isLowerName(s string) bool {
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

func (s *inlineScan) mathOrEscape(i int) int {
	end, text, open := inlineMathAfter(s.before(i), s.line, i, s.th.Unicode)
	if open {
		s.open(i)
	}
	if end > 0 {
		return s.emit(i, end, render.Styled(text, s.base))
	}
	// An escape of a character this renderer reads as markup. The others
	// CommonMark allows stay: in this program "\." and "\|" are likelier a
	// regular expression, and "\[" math that did not parse.
	if s.line[i] == '\\' && i+1 < len(s.line) && strings.IndexByte("*_`#<>~$&!", s.line[i+1]) >= 0 {
		if s.literalEscape(i) {
			return i + 2
		}
		return s.emit(i, i+2, render.Styled(s.line[i+1:i+2], s.base))
	}
	return i + mathSkip(s.line[i:])
}

// literalEscape reports whether the backslash at i, ahead of a character of
// markup, belongs to what is written rather than to Markdown: a path, a quoted
// pattern, or the middle of a name, where showing it as written also keeps an
// underscore-escaped key from being put together past the scrubber.
func (s *inlineScan) literalEscape(i int) bool {
	prev := s.before(i)
	if prev != 0 && strings.IndexByte(`'"/^:\`, prev) >= 0 {
		return true
	}
	if s.line[i+1] == '_' && isAlnum(prev) {
		if i+2 == len(s.line) {
			s.open(i)
			return false
		}
		if isAlnum(s.line[i+2]) {
			return true
		}
	}
	// A path has a backslash ahead of a name, or after a drive.
	next := byte(0)
	for j := i; j > i-pathWindow; j-- {
		c := s.before(j)
		if c == 0 || c == ' ' || c == '\t' {
			return false
		}
		if c == '\\' && (isLetter(next) || isDigit(next) || s.before(j-1) == ':') {
			return true
		}
		next = c
	}
	return false
}

func isWebAddress(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

func (s *inlineScan) linkStyle() render.Style { return s.th.Status(StatusInfo).With(render.Bold) }

// linked is a link's label. A web address is left out, as the label reads as
// the sentence was written, except when the label names a site or an address
// and not this one; any other target is shown, being mostly the path of a file
// the reader would want.
//
// An address is never made a terminal hyperlink: one written by a model could
// show one destination and open another, which is what ui.Sanitize keeps out of
// a frame.
func (s *inlineScan) linked(label render.Line, url string) render.Line {
	text := label.Text()
	said := url[0] == '#' || strings.Contains(text, strings.TrimSuffix(url, "/"))
	if said || isWebAddress(url) && !strings.Contains(text, "://") && !namesAnotherSite(text, url) {
		return label
	}
	return label.Append(" ("+url+")", s.th.Muted())
}

// namesAnotherSite reports whether a label has a word that reads as an address
// and is not where url goes. A file name can read as one too; showing its
// address as well costs a few columns, and hiding a false one costs more.
func namesAnotherSite(label, url string) bool {
	_, rest, _ := strings.Cut(url, "://")
	host := siteOf(rest)
	rest = strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(rest), "/"), "www.")
	for _, word := range strings.FieldsFunc(label, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("()[]<>,;\"'`|", r) }) {
		word = strings.TrimRight(word, ".:!?/")
		site := siteOf(word)
		if !isSite(site) {
			continue
		}
		word = strings.TrimPrefix(strings.ToLower(word), "www.")
		if site != host || word != site && word != rest {
			return true
		}
	}
	return false
}

// siteOf is the host an address without its scheme goes to: what is ahead of
// the path, after any user name, without a port.
func siteOf(s string) string {
	if n := strings.IndexAny(s, `/?#\`); n >= 0 {
		s = s[:n]
	}
	s = s[strings.LastIndexByte(s, '@')+1:]
	if n := strings.LastIndexByte(s, ':'); n > 0 && strings.Trim(s[n+1:], "0123456789") == "" {
		s = s[:n]
	}
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune("。．｡․", r) {
			return '.'
		}
		return unicode.ToLower(r)
	}, s)
	return strings.TrimPrefix(strings.TrimSuffix(s, "."), "www.")
}

// isSite reports whether s has the form of a host name: parts joined by dots,
// ending in a name of two letters or more, or four numbers.
func isSite(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	numbers := true
	for _, p := range parts {
		if p == "" || strings.ContainsFunc(p, func(r rune) bool { return r != '-' && r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			return false
		}
		numbers = numbers && strings.Trim(p, "0123456789") == ""
	}
	if numbers {
		return len(parts) == 4
	}
	last := parts[len(parts)-1]
	return utf8.RuneCountInString(last) >= 2 && !strings.ContainsAny(last[:1], "0123456789")
}

// linkTarget reads the address of a link from just past its "(": the address,
// which may hold balanced brackets, then a quoted title or nothing. end is past
// the closing bracket, or 0; open says more text could still complete it.
func linkTarget(line string) (url string, end int, open bool) {
	line, whole := clipTo(line, inlineURLMax)
	level, p := 0, 0
scan:
	for p < len(line) {
		switch c := line[p]; {
		case c == '(':
			level++
		case c == ')':
			if level == 0 {
				break scan
			}
			level--
		case c >= utf8.RuneSelf:
			r, size := utf8.DecodeRuneInString(line[p:])
			if unicode.IsSpace(r) {
				return "", 0, false
			}
			p += size - 1
		case c == ' ' || c >= '\t' && c <= '\r':
			break scan
		}
		p++
	}
	if p == len(line) {
		return "", 0, whole
	}
	if url = line[:p]; url == "" {
		return "", 0, false
	}
	if line[p] == ')' {
		return url, p + 1, false
	}
	rest := strings.TrimLeft(line[p:], " \t")
	if rest == "" {
		return "", 0, whole
	}
	if rest[0] != '"' && rest[0] != '\'' {
		return "", 0, false
	}
	shut := strings.IndexByte(rest[1:], rest[0])
	if shut < 0 {
		return "", 0, whole
	}
	rest = strings.TrimLeft(rest[shut+2:], " \t")
	if rest == "" {
		return "", 0, whole
	}
	if rest[0] != ')' {
		return "", 0, false
	}
	return url, len(line) - len(rest) + 1, false
}

// linkAt reads "[label](address)" from the bracket at i.
func (s *inlineScan) linkAt(i int) (label, url string, end int, open bool) {
	line := s.line
	shut := i + 1
	for shut < len(line) && line[shut] != ']' && line[shut] != '[' {
		shut++
	}
	switch {
	case shut == len(line):
		// No closing ']' or nested '[' yet: a future delta could close it.
		return "", "", 0, true
	case line[shut] == '[':
		return "", "", 0, false
	case shut+1 == len(line):
		// Ends right at "[label]": the next delta could start with "(".
		return "", "", 0, true
	case line[shut+1] != '(':
		// Not a link for good (e.g. JSON arrays).
		return "", "", 0, false
	}
	url, n, open := linkTarget(line[shut+2:])
	if n == 0 {
		return "", "", 0, open
	}
	return line[i+1 : shut], url, shut + 2 + n, false
}

func (s *inlineScan) bracket(i int) int {
	line := s.line
	if strings.HasPrefix(line[i:], "[^") {
		p := i + 2
		for p < len(line) && p < i+6 && isDigit(line[p]) {
			p++
		}
		if p > i+2 && p < len(line) && line[p] == ']' && !strings.HasPrefix(line[p+1:], "(") {
			if p+1 == len(line) {
				s.open(i)
			}
			mark := mathAtom(line[i+2:p], mathOrd)
			text, ok := (&mathParser{uni: s.th.Unicode}).small(&mark, superscripts)
			if !ok {
				text = "[" + mark.rows[0] + "]"
			}
			return s.emit(i, p+1, render.Styled(text, s.th.Status(StatusInfo)))
		}
	}
	label, url, end, open := s.linkAt(i)
	if open {
		s.open(i)
	}
	if end == 0 || label == "" {
		return i + 1
	}
	return s.emit(i, end, s.linked(s.nested(label, s.linkStyle()), url))
}

func (s *inlineScan) image(i int) int {
	if i+1 == len(s.line) {
		s.open(i)
		return i + 1
	}
	if s.line[i+1] != '[' {
		return i + 1
	}
	label, url, end, open := s.linkAt(i + 1)
	if open {
		s.open(i)
	}
	if end == 0 {
		return i + 1
	}
	// Verified local workspace images render an inline preview block right
	// below the paragraph; remote URLs are never fetched and stay clickable
	// links.
	if !isRemoteImageURL(url) && s.th.WorkspaceRoot != "" {
		if img, err := s.th.images.load(s.th.WorkspaceRoot, url); err == nil {
			att := img.att
			att.Alt = label
			return s.emit(i, end, formatImageHeader(att, s.th, false))
		}
	}
	text := "[image]"
	if label != "" {
		text = "[image: " + label + "]"
	}
	return s.emit(i, end, s.linked(render.Styled(text, s.linkStyle()), url))
}

// inlineTags are the HTML elements drawn, each with the attributes it adds. Any
// other is left as written: <T> is a type far more often than it is markup.
var inlineTags = map[string]render.Attr{
	"b": render.Bold, "strong": render.Bold, "i": render.Italic, "em": render.Italic, "u": render.Underline, "ins": render.Underline,
	"s": render.Strike, "del": render.Strike, "kbd": render.Bold, "mark": render.Reverse, "code": 0, "sub": 0, "sup": 0,
}

func (s *inlineScan) angle(i int) int {
	rest := s.line[i:]
	if strings.HasPrefix(rest, "<http") {
		body, whole := clipTo(rest[1:], inlineURLMax)
		p := strings.IndexAny(body, "> \t<")
		if p < 0 && whole {
			s.open(i)
		}
		if p > 0 && body[p] == '>' && isWebAddress(body[:p]) {
			return s.emit(i, i+p+2, render.Styled(body[:p], s.th.Status(StatusInfo)))
		}
		return i + 1
	}
	n := 1
	for n < len(rest) && n < 8 && isLetter(rest[n]) {
		n++
	}
	if n == len(rest) {
		s.open(i)
		return i + 1
	}
	name := rest[1:n]
	attrs, known := inlineTags[name]
	if !known || rest[n] != '>' {
		return i + 1
	}
	body, whole := clipTo(rest[n+1:], inlineWindow)
	shut := "</" + name + ">"
	p := strings.Index(body, shut)
	if p < 0 && whole {
		s.open(i)
	}
	if p <= 0 {
		return i + 1
	}
	text, end := body[:p], i+n+1+p+len(shut)
	switch name {
	case "code":
		return s.emit(i, end, render.Styled(decodeEntities(text), s.th.Status(StatusInfo)))
	case "sub", "sup":
		from, sign := subscripts, "_"
		if name == "sup" {
			from, sign = superscripts, "^"
		}
		b := mathAtom(text, mathOrd)
		small, ok := (&mathParser{uni: s.th.Unicode}).small(&b, from)
		if !ok {
			small = sign + b.script()
		}
		return s.emit(i, end, render.Styled(small, s.base))
	}
	return s.emit(i, end, s.nested(text, s.base.With(attrs)))
}

// entity reads an HTML character reference.
func (s *inlineScan) entity(i int) int {
	text, n, open := readEntity(s.line[i:])
	if open {
		s.open(i)
	}
	if text == "" {
		return i + 1
	}
	return s.emit(i, i+n, render.Styled(text, s.base))
}

// readEntity reads the character reference s opens with: the character, and the
// bytes it takes. text is empty when s is to be drawn as written, and open says
// more text could change that.
//
// The reply was cleaned before it got here, so this is the one place a
// character can enter a row unseen. One that draws nothing, reorders text or
// controls a terminal stays a reference, as ui.Sanitize would have marked it.
// So does a letter, a digit or the punctuation of a generated key, as the
// scrubber knows a credential only by its own bytes. That narrows the gap and
// does not close it: a password may hold any character, and markup that is
// dropped from the middle of a value joins its parts just the same.
func readEntity(s string) (text string, n int, open bool) {
	n = 1
	for n < len(s) && n < 10 && (isAlnum(s[n]) || s[n] == '#') {
		n++
	}
	if n == len(s) {
		return "", 0, true
	}
	if s[n] != ';' || n == 1 {
		return "", 0, false
	}
	n++
	text = html.UnescapeString(s[:n])
	r, size := utf8.DecodeRuneInString(text)
	switch {
	case r == 0xa0:
		return " ", n, false
	case size != len(text) || r == utf8.RuneError || !unicode.IsPrint(r) || ui.Sanitize(text) != text:
		return "", 0, false
	case r < utf8.RuneSelf && (isAlnum(byte(r)) || strings.ContainsRune("+-/=.~:", r)):
		return "", 0, false
	}
	return text, n, false
}

// decodeEntities is text with its character references read.
func decodeEntities(text string) string {
	if !strings.Contains(text, "&") {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '&' {
			if c, n, _ := readEntity(text[i:]); c != "" {
				b.WriteString(c)
				i += n
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

// address reads a bare http or https address. The punctuation after one ends
// the sentence, not the address.
func (s *inlineScan) address(i int) int {
	rest := s.line[i:]
	if isAlnum(s.before(i)) {
		return i + 1
	}
	if !isWebAddress(rest) {
		if strings.HasPrefix("https://", rest) || strings.HasPrefix("http://", rest) {
			s.open(i)
		}
		return i + 1
	}
	body, whole := clipTo(rest, inlineURLMax)
	end := strings.IndexFunc(body, func(r rune) bool {
		return r <= ' ' || r >= 0x7f && r != utf8.RuneError && !unicode.IsLetter(r) && !unicode.IsDigit(r) || strings.ContainsRune("<>\"`|\\*", r)
	})
	if end < 0 {
		if !whole {
			return i + 1
		}
		end = len(body)
	}
	if i+end >= len(s.line)-utf8.UTFMax {
		s.open(i)
	}
	for end > 0 {
		c := body[end-1]
		unpaired := c == ')' && strings.Count(body[:end], ")") > strings.Count(body[:end], "(")
		if !unpaired && strings.IndexByte(".,;:!?'_~]}", c) < 0 {
			break
		}
		end--
	}
	if url := body[:end]; len(url) > len("https://") && utf8.ValidString(url) {
		return s.emit(i, i+end, render.Styled(url, s.th.Status(StatusInfo)))
	}
	return i + 1
}

// splitBreaks cuts a line at each <br> outside a code span.
func splitBreaks(line string) []string {
	if !strings.Contains(line, "<br") {
		return []string{line}
	}
	var out []string
	start := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '`':
			n := runAt(line, i)
			i += n - 1
			if end := strings.Index(line[i+1:], strings.Repeat("`", n)); end >= 0 {
				i += end + n
			}
		case '<':
			for _, tag := range []string{"<br>", "<br/>", "<br />"} {
				if strings.HasPrefix(line[i:], tag) {
					out = append(out, strings.TrimRight(line[start:i], " "))
					start = i + len(tag)
					i = start - 1
					break
				}
			}
		}
	}
	return append(out, line[start:])
}

// wrapInline lays out a line's text: its markup, its breaks, and the wrap.
func wrapInline(text string, th Theme, style render.Style, width int) []render.Line {
	lines, _ := wrapInlineMeta(text, th, style, width)
	return lines
}

func wrapInlineMeta(text string, th Theme, style render.Style, width int) ([]render.Line, []rowMeta) {
	parts := splitBreaks(text)
	if len(parts) == 1 {
		return wrapLineMeta(parseInlineSpans(text, th, style), width)
	}
	out := []render.Line{}
	meta := []rowMeta{}
	for _, p := range parts {
		rows, rm := wrapLineMeta(parseInlineSpans(strings.TrimLeft(p, " "), th, style), width)
		out = append(out, rows...)
		meta = append(meta, rm...)
	}
	return out, meta
}

// cleanCut reports whether text can be cut at pos and its end scanned alone: a
// cut inside a run of delimiters, or after a character that changes the next,
// would read what follows as something else. So would one ahead of a character
// that a word can be wrapped after, as that depends on what it follows.
func cleanCut(text string, pos int) bool {
	if pos == 0 {
		return true
	}
	if prev := text[pos-1]; pos < len(text) && strings.IndexByte("/-?", text[pos]) >= 0 && prev != ' ' && prev != '\t' {
		return false
	}
	return strings.IndexByte("`*~_$\\![]<&(", text[pos-1]) < 0
}
