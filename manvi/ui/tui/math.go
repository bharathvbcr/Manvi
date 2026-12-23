package tui

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// LaTeX math in a reply, drawn in cells.
//
// A formula set on its own lines — \[…\] or $$…$$ — is drawn in two dimensions:
// fractions stacked, limits over and under their sign, brackets as tall as what
// they hold. One inside a sentence — \(…\) or $…$ — takes one row, with the
// small scripts Unicode has and a slash for a fraction. Both are one evaluator
// (mathParser) that builds boxes of text and differs only in flat.
//
// Anything that does not parse is left as it was written, and a command this
// does not know keeps its source inside the formula: a reply must never lose a
// part of an expression because the renderer had no picture for it.

const (
	// mathInlineMax and the block limits bound how far an opening delimiter
	// looks for its close, and so how much of a reply a stray one can hold
	// out of the stream cache.
	mathInlineMax  = 1024
	mathBlockMax   = 4096
	mathBlockLines = 64
	// mathDepth bounds nesting, and with it recursion and the rows of a box.
	mathDepth = 24
	// mathSmallMax is the longest script drawn in Unicode's small letters;
	// a longer one is harder to read that way than set beside its base.
	mathSmallMax = 4
	// mathCells is the most cells in a grid, and mathArea the most columns by
	// rows in a box. Both grow as the square of the source, and neither is near
	// what a pane can show.
	mathCells = 1024
	mathArea  = 1 << 16
)

// mathClose is the offset of closer in s, or -1. A backslash takes the byte
// after it, so \$ closes nothing and the \\ ending a matrix row hides no \].
func mathClose(s, closer string) int {
	for i := 0; i < len(s); i++ {
		if strings.HasPrefix(s[i:], closer) {
			return i
		}
		if s[i] == '\\' {
			i++
		}
	}
	return -1
}

// inlineMath reads a formula opening at line[i], which is a '$' or a '\'. end
// is the offset past it and text its one-row form; end is 0 when there is no
// formula there. open says that text added to the line could change the answer.
func inlineMath(line string, i int, uni bool) (end int, text string, open bool) {
	var prev byte
	if i > 0 {
		prev = line[i-1]
	}
	return inlineMathAfter(prev, line, i, uni)
}

// inlineMathAfter is inlineMath where prev is the byte before line[i], which
// may not be in line.
func inlineMathAfter(prev byte, line string, i int, uni bool) (end int, text string, open bool) {
	rest := line[i:]
	var closer string
	switch {
	case rest == `\`:
		return 0, "", true
	case strings.HasPrefix(rest, `\(`):
		closer = `\)`
	case strings.HasPrefix(rest, `\[`):
		closer = `\]`
	case rest[0] != '$' || isAlnum(prev) || prev != 0 && strings.IndexByte(")]}", prev) >= 0:
		return 0, "", false
	case rest == "$":
		return 0, "", true
	case strings.HasPrefix(rest, "$$"):
		closer = "$$"
	case rest[1] == ' ' || rest[1] == '\t' || rest[1] == '`':
		return 0, "", false
	default:
		closer = "$"
	}
	body := rest[len(closer):]
	whole := len(body) <= mathInlineMax
	if !whole {
		body = body[:mathInlineMax]
	}
	at := mathClose(body, closer)
	if at < 0 {
		return 0, "", whole
	}
	body = body[:at]
	end = i + at + 2*len(closer)
	if closer[0] == '$' {
		if strings.TrimSpace(body) != body || !dollarMath(body) {
			return 0, "", false
		}
	} else if sign, ok := readsAsMath(body); !ok || closer == `\]` && !sign || prev != 0 && (isAlnum(prev) || strings.IndexByte(`'"/^).\]}+?|`, prev) >= 0) {
		// "\(" and "\[" are also how a regular expression groups and quotes a
		// bracket, and "\[" how Markdown does.
		return 0, "", false
	}
	// What follows the close can still make it a price, a variable or a
	// regular expression.
	after := line[end:]
	if closer == "$$" {
		after = " "
	}
	open = after == "" || closer == "$" && after == "."
	if after != "" {
		no := closer[0] == '\\' && strings.IndexByte(`\{/`, after[0]) >= 0 ||
			closer == "$" && (isAlnum(after[0]) || strings.IndexByte("${(", after[0]) >= 0 || len(after) > 1 && after[0] == '.' && isDigit(after[1]))
		if no {
			return 0, "", false
		}
	}
	text, ok := flatMath(body, uni)
	if !ok {
		return 0, "", false
	}
	return end, text, open
}

func isAlnum(c byte) bool { return isLetter(c) || c >= '0' && c <= '9' || c == '_' }

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// dollarMath tells a formula between dollars from prose between two prices,
// two shell variables or two process numbers: no code span, no shell or file
// syntax at either end, and no two words side by side.
func dollarMath(s string) bool {
	if s == "" || strings.Contains(s, "`") || s[0] == '{' && !strings.HasPrefix(s, `{\`) ||
		strings.IndexByte(`/,:;?!@#%&*'"`, s[0]) >= 0 || s[0] == '.' && !(len(s) > 1 && isDigit(s[1])) {
		return false
	}
	switch n := len(s); s[n-1] {
	case '/', ':', '"', '=', '-':
		if n < 2 || s[n-2] != '^' && s[n-2] != '_' {
			return false
		}
	}
	_, ok := readsAsMath(s)
	return ok && !hasProse(s)
}

// readsAsMath reports whether s could be a formula and no regular expression or
// name. sign says it has something only a formula would: a command, a script,
// an operator. Without one it must have a letter or a digit, and no word: a
// product of three variables is rarer than a name.
func readsAsMath(s string) (sign, ok bool) {
	for _, class := range []string{"[a-z", "[A-Z", "[0-9", "[^", "[:", ".*", ".+"} {
		if strings.Contains(s, class) {
			return false, false
		}
	}
	longest := 2
	if strings.ContainsAny(s, " \t") {
		longest = 1
	}
	some, word, run := false, false, 0
	for i, r := range s {
		if unicode.IsLetter(r) {
			run++
			word = word || run > longest
		} else {
			run = 0
		}
		some = some || r > ' ' && (r >= utf8.RuneSelf || isAlnum(byte(r)))
		switch r {
		case '^', '=', '+', '<', '>':
			sign = true
		case '_':
			// loss_t is a variable, MY_VAR a name.
			sign = sign || letterRun(s[:i], -1) < 2 || letterRun(s[i+1:], 1) < 2
		}
	}
	for i := 0; i+1 < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		i++
		if strings.IndexByte("wWdDsSbBnrt", s[i]) >= 0 && (i+1 == len(s) || !isLetter(s[i+1])) {
			return false, false
		}
		sign = sign || isLetter(s[i]) || strings.IndexByte("{},;:! \\", s[i]) >= 0
	}
	return sign, some && (sign || !word)
}

// letterRun is how many letters s starts with, or ends with when step is -1.
func letterRun(s string, step int) int {
	n, i := 0, 0
	if step < 0 {
		i = len(s) - 1
	}
	for i >= 0 && i < len(s) && isLetter(s[i]) {
		n, i = n+1, i+step
	}
	return n
}

// hasProse reports two words side by side outside any braces, which is a
// sentence: TeX sets them as one.
func hasProse(s string) bool {
	level, words := 0, 0
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\\':
			i++
			n := letterRun(s[i:], 1)
			i += max(n, 1)
			words = 0
			continue
		case c == '{':
			level++
			words = 0
		case c == '}':
			level--
			words = 0
		case isLetter(c):
			n := letterRun(s[i:], 1)
			i += n
			if n < 2 || level > 0 {
				words = 0
			} else if words++; words == 2 {
				return true
			}
			continue
		case c != ' ' && c != '\t' && c != ',':
			words = 0
		}
		i++
	}
	return false
}

// mathText is s with every formula in it in its one-row form, for the text
// inside a formula.
func mathText(s string, uni bool) string {
	if !strings.ContainsAny(s, `$\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '$' || s[i] == '\\' {
			end, text, _ := inlineMath(s, i, uni)
			if end == 0 {
				end = i + mathSkip(s[i:])
				text = s[i:end]
			}
			b.WriteString(text)
			i = end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// mathSkip is how much of s, which opens with a '$' or '\' that starts no
// formula, is plain text: an escaped dollar or backslash and a pair of dollars
// go together, so that the second byte is not read as a delimiter of its own.
func mathSkip(s string) int {
	if len(s) > 1 && (s[1] == '$' || s[0] == '\\' && s[1] == '\\') {
		return 2
	}
	return 1
}

// opensMath reports whether raw, a line still arriving, could be a formula on
// its own line once its close arrives.
func opensMath(raw string) bool {
	s := strings.TrimSpace(raw)
	return len(raw) <= mathBlockMax && (strings.HasPrefix(s, `\[`) || strings.HasPrefix(s, "$$"))
}

// readMath reads a formula that has its lines to itself. n is how many lines it
// takes: 0 when, in prefix mode, its close may be in a line still to come, and
// -1 when there is no formula here. A blank line or a fence ends the search, as
// a blank line inside a formula is an error in TeX.
func (st *mdState) readMath(lines []string, prefix bool) (src string, n int) {
	if st.inCode {
		return "", -1
	}
	if _, run, info := fenceRun(strings.TrimSpace(lines[0])); run > 0 && info == "math" {
		return readMathFence(lines, prefix)
	}
	if !opensMath(lines[0]) {
		return "", -1
	}
	line := strings.TrimSpace(lines[0])
	closer := `\]`
	if line[0] == '$' {
		closer = "$$"
	}
	line = line[2:]
	var b strings.Builder
	size := len(lines[0])
	for n = 1; ; n++ {
		if at := mathClose(line, closer); at >= 0 {
			after := strings.TrimSpace(line[at+2:])
			if len(after) > 1 || strings.Trim(after, ".,;:") != "" {
				return "", -1
			}
			b.WriteString(line[:at])
			body := strings.TrimSpace(b.String())
			if _, ok := readsAsMath(body); !ok || closer == "$$" && !dollarMath(body) {
				return "", -1
			}
			return b.String() + after, n
		}
		b.WriteString(line + " ")
		if n == mathBlockLines {
			return "", -1
		}
		if n == len(lines) {
			if prefix {
				return "", 0
			}
			return "", -1
		}
		size += len(lines[n])
		line = strings.TrimSpace(lines[n])
		if line == "" || size > mathBlockMax || st.fence(line) != fenceNone {
			return "", -1
		}
	}
}

// readMathFence reads a ```math block, as readMath does.
func readMathFence(lines []string, prefix bool) (src string, n int) {
	var st mdState
	st.stepFence(lines[0])
	var b strings.Builder
	size := 0
	for n = 1; n < len(lines) && n < mathBlockLines; n++ {
		if size += len(lines[n]); size > mathBlockMax {
			return "", -1
		}
		if st.stepFence(lines[n]) == fenceClose {
			return b.String(), n + 1
		}
		b.WriteString(lines[n] + " ")
	}
	if n == len(lines) && prefix {
		return "", 0
	}
	return "", -1
}

// drawMath appends the rows of a formula on its own lines, set in from the
// margin. One wider than the pane is wrapped in its one-row form instead: a
// two-dimensional row cannot be broken without tearing the picture. ok is false
// when src does not parse, and nothing is drawn.
func drawMath(out []render.Line, raw, src string, th Theme, width int) (rows []render.Line, ok bool) {
	box, ok := parseMath(src, false, th.Unicode)
	if !ok {
		return out, false
	}
	lead := 2 + min(render.StringWidth(expandTabs(raw[:len(raw)-len(strings.TrimLeft(raw, " \t"))])), 8)
	if lead+box.w > width {
		lead = 0
	}
	if box.w <= width {
		pad := strings.Repeat(" ", lead)
		for _, r := range box.rows {
			row, cut := th.scrub(render.Styled(strings.TrimRight(pad+r, " "), th.Base()))
			if cut {
				out = append(out, row.Wrap(width)...)
				continue
			}
			out = append(out, row)
		}
		return out, true
	}
	flat, ok := parseMath(src, true, th.Unicode)
	if !ok {
		return out, false
	}
	for _, r := range strings.Split(flat.rows[0], "\n") {
		row, _ := th.scrub(render.Styled(r, th.Base()))
		out = append(out, row.Wrap(width)...)
	}
	return out, true
}

// flatMath is a formula on one row.
func flatMath(src string, uni bool) (string, bool) {
	box, ok := parseMath(src, true, uni)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(strings.ReplaceAll(box.rows[0], "\n", "; ")), true
}

// parseMath evaluates a formula. ok is false for one that is empty, unbalanced,
// nested too deep, or holds bytes that are not text.
func parseMath(src string, flat, uni bool) (box mathBox, ok bool) {
	src = strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(src)
	if !utf8.ValidString(src) || strings.ContainsFunc(src, unicode.IsControl) {
		return mathBox{}, false
	}
	p := mathParser{s: src, flat: flat, uni: uni}
	box = p.layout("", p.grid(true))
	return box, !p.bad && p.i == len(p.s) && box.w > 0
}

// mathClass is what an item is to its neighbours, which is what decides the
// blanks between them.
type mathClass uint8

const (
	mathOrd mathClass = iota
	mathFunc
	mathBig
	mathBin
	mathRel
	mathOpen
	mathCloser
	mathPunct
	mathSpace
)

// How tightly the one-row form of a box holds together: whether it can stand
// beside a slash or a caret without parentheses.
const (
	bindLoose   uint8 = iota // a + b
	bindProduct              // 2x
	bindTight                // x, f(x), 12
)

// mathBox is a laid out piece of a formula: rows of equal width, and which of
// them is level with the text around it.
type mathBox struct {
	rows  []string
	base  int
	w     int
	class mathClass
	bind  uint8
	// limits puts scripts over and under the box instead of beside it.
	limits bool
	// fenced is a bracketed group, which needs no blank after a function name.
	fenced bool
	// ratio is a one-row fraction, which a factor beside it would change.
	ratio bool
	// word is a name of several letters, which must not run into a neighbour.
	word bool
}

func mathAtom(s string, class mathClass) mathBox {
	bind := bindTight
	if strings.Contains(s, " ") {
		bind = bindLoose
	}
	return mathBox{rows: []string{s}, w: render.StringWidth(s), class: class, bind: bind}
}

// parens is the box in parentheses when it is looser than need.
func (b mathBox) parens(need uint8) string {
	if b.bind < need {
		return "(" + b.rows[0] + ")"
	}
	return b.rows[0]
}

// script is the box as it follows a caret or an underscore: in parentheses
// unless it is one thing or one word.
func (b mathBox) script() string {
	for i := 0; i < len(b.rows[0]); i++ {
		if !isAlnum(b.rows[0][i]) {
			return b.parens(bindTight)
		}
	}
	return b.rows[0]
}

// centred is row k of the box in the middle of w columns.
func (b mathBox) centred(k, w int) string {
	left := (w - b.w) / 2
	return strings.Repeat(" ", left) + b.rows[k] + strings.Repeat(" ", w-b.w-left)
}

// mathStack sets boxes one above another, centred. base is the row level with
// the text.
func mathStack(base int, boxes ...mathBox) mathBox {
	out := mathBox{base: base, bind: bindTight}
	for _, b := range boxes {
		out.w = max(out.w, b.w)
	}
	for _, b := range boxes {
		for k := range b.rows {
			out.rows = append(out.rows, b.centred(k, out.w))
		}
	}
	return out
}

// mathBeside sets boxes side by side with their base rows level, each after
// its gap.
func mathBeside(boxes []mathBox, gaps []int) mathBox {
	above, below := 0, 0
	for _, b := range boxes {
		above = max(above, b.base)
		below = max(below, len(b.rows)-b.base-1)
	}
	out := mathBox{base: above, bind: bindTight, rows: make([]string, above+below+1)}
	for r := range out.rows {
		var line strings.Builder
		for i, b := range boxes {
			line.WriteString(strings.Repeat(" ", gaps[i]))
			if k := r - above + b.base; k >= 0 && k < len(b.rows) {
				line.WriteString(b.rows[k])
			} else {
				line.WriteString(strings.Repeat(" ", b.w))
			}
		}
		out.rows[r] = line.String()
	}
	for i, b := range boxes {
		out.w += gaps[i] + b.w
	}
	return out
}

type mathParser struct {
	s         string
	i         int
	depth     int
	flat, uni bool
	bad       bool
}

func (p *mathParser) fail() mathBox {
	p.bad = true
	return mathAtom("", mathSpace)
}

// pick is the glyph for the theme.
func (p *mathParser) pick(uni, ascii string) string {
	if p.uni {
		return uni
	}
	return ascii
}

func (p *mathParser) blanks() {
	for p.i < len(p.s) && p.s[p.i] == ' ' {
		p.i++
	}
}

// name is the command at the cursor, which is on a backslash: its letters, or
// the one character after it. It is empty at the end of the text.
func (p *mathParser) name() string {
	rest := p.s[p.i+1:]
	n := 0
	for n < len(rest) && isLetter(rest[n]) {
		n++
	}
	if n == 0 && rest != "" {
		_, n = utf8.DecodeRuneInString(rest)
	}
	return rest[:n]
}

// atEnd reports whether the cursor is on something that ends a run of items.
func (p *mathParser) atEnd() bool {
	if p.bad || p.i >= len(p.s) {
		return true
	}
	switch p.s[p.i] {
	case '}', '&':
		return true
	case '\\':
		switch p.name() {
		case `\`, "right", "end", "cr":
			return true
		}
	}
	return false
}

// eat takes lit if it is next.
func (p *mathParser) eat(lit string) bool {
	p.blanks()
	if !strings.HasPrefix(p.s[p.i:], lit) {
		return false
	}
	p.i += len(lit)
	return true
}

// raw is the text of a braced argument, unparsed, or of a single character.
func (p *mathParser) raw() string {
	p.blanks()
	if p.i >= len(p.s) {
		p.bad = true
		return ""
	}
	if p.s[p.i] != '{' {
		_, n := utf8.DecodeRuneInString(p.s[p.i:])
		p.i += n
		return p.s[p.i-n : p.i]
	}
	level := 0
	for i := p.i; i < len(p.s); i++ {
		switch p.s[i] {
		case '\\':
			i++
		case '{':
			level++
		case '}':
			if level--; level == 0 {
				s := p.s[p.i+1 : i]
				p.i = i + 1
				return s
			}
		}
	}
	p.bad = true
	return ""
}

// grid reads items up to what ends them, as rows of cells: \\ ends a row and &
// a cell. In aligned text the cell after an & continues the one before it, so
// the sign opening it is an operator and not the sign of a number.
func (p *mathParser) grid(aligned bool) [][]mathBox {
	p.depth++
	defer func() { p.depth-- }()
	rows := [][]mathBox{{}}
	if p.depth > mathDepth {
		p.bad = true
		return rows
	}
	for {
		row := &rows[len(rows)-1]
		prev := mathOpen
		if aligned && len(*row)%2 == 1 {
			prev = mathOrd
		}
		*row = append(*row, p.join(p.items(), prev))
		if p.bad || p.i >= len(p.s) {
			return rows
		}
		switch {
		case p.s[p.i] == '&':
			p.i++
		case p.s[p.i] == '\\' && (p.name() == `\` || p.name() == "cr"):
			p.i += 1 + len(p.name())
			p.rowSpace()
			rows = append(rows, []mathBox{})
		default:
			return rows
		}
	}
}

// rowSpace drops the space a row break may ask for: \\[4pt].
func (p *mathParser) rowSpace() {
	if !strings.HasPrefix(p.s[p.i:], "[") {
		return
	}
	end := strings.IndexByte(p.s[p.i:], ']')
	if end < 0 {
		return
	}
	for _, unit := range []string{"pt", "em", "ex", "cm", "mm"} {
		if strings.HasSuffix(p.s[p.i:p.i+end], unit) {
			p.i += end + 1
			return
		}
	}
}

func (p *mathParser) items() []mathBox {
	var out []mathBox
	for {
		p.blanks()
		if p.atEnd() {
			return out
		}
		b := mathAtom("", mathOrd)
		if c := p.s[p.i]; c != '^' && c != '_' {
			b = p.atom()
		}
		if b.class != mathSpace {
			b = p.scripts(b)
		}
		out = append(out, b)
	}
}

// group reads a braced group.
func (p *mathParser) group() mathBox {
	p.i++
	b := p.layout("substack", p.grid(false))
	if p.bad || p.i >= len(p.s) || p.s[p.i] != '}' {
		return p.fail()
	}
	p.i++
	return b
}

// arg reads one argument of a command or a script: a group or a single item.
func (p *mathParser) arg() mathBox {
	p.blanks()
	if p.atEnd() || p.s[p.i] == '^' || p.s[p.i] == '_' {
		return p.fail()
	}
	if p.s[p.i] == '{' {
		return p.group()
	}
	// A command taken as an argument reads its own, so this recurses too.
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > mathDepth {
		return p.fail()
	}
	return p.atom()
}

func (p *mathParser) atom() mathBox {
	c := p.s[p.i]
	switch c {
	case '{':
		return p.group()
	case '\\':
		return p.command()
	}
	r, n := utf8.DecodeRuneInString(p.s[p.i:])
	p.i += n
	s := string(r)
	switch c {
	case '~':
		return mathBlank(1)
	case '+', '-', '*':
		return mathAtom(s, mathBin)
	case '=', '<', '>':
		return mathAtom(s, mathRel)
	case '(', '[':
		return mathAtom(s, mathOpen)
	case ')', ']':
		return mathAtom(s, mathCloser)
	case '\'':
		return mathAtom(p.pick("′", "'"), mathOrd)
	case ';':
		return mathAtom(s, mathPunct)
	case ',':
		// 1,000 is one number.
		if n := p.i; n >= 2 && n < len(p.s) && isDigit(p.s[n-2]) && isDigit(p.s[n]) {
			return mathAtom(s, mathOrd)
		}
		return mathAtom(s, mathPunct)
	case ':':
		if strings.HasPrefix(p.s[p.i:], "=") {
			p.i++
			return mathAtom(":=", mathRel)
		}
		return mathAtom(s, mathPunct)
	}
	if r >= utf8.RuneSelf && unicode.Is(unicode.Sm, r) {
		return mathAtom(s, mathRel)
	}
	return mathAtom(s, mathOrd)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func mathBlank(n int) mathBox {
	return mathBox{rows: []string{strings.Repeat(" ", n)}, w: n, class: mathSpace}
}

// scripts reads the ^ and _ after a box and attaches them.
func (p *mathParser) scripts(b mathBox) mathBox {
	var sup, sub *mathBox
	for !p.bad {
		p.blanks()
		rest := p.s[p.i:]
		switch {
		case strings.HasPrefix(rest, `\limits`):
			p.i += len(`\limits`)
			b.limits = true
			continue
		case strings.HasPrefix(rest, `\nolimits`):
			p.i += len(`\nolimits`)
			b.limits = false
			continue
		case rest == "" || rest[0] != '^' && rest[0] != '_':
			return p.attach(b, sup, sub)
		}
		to := &sup
		if rest[0] == '_' {
			to = &sub
		}
		if *to != nil {
			return p.fail()
		}
		p.i++
		s := p.arg()
		*to = &s
	}
	return p.fail()
}

// attach sets scripts on a box: over and under it for a sum, in small letters
// where Unicode has them all, and otherwise raised and lowered, or, on one row,
// after a caret and an underscore.
func (p *mathParser) attach(b mathBox, sup, sub *mathBox) mathBox {
	if sup == nil && sub == nil {
		return b
	}
	var out mathBox
	upper, upOK := p.small(sup, superscripts)
	lower, lowOK := p.small(sub, subscripts)
	switch {
	case p.flat:
		text := b.rows[0]
		if b.ratio {
			text = "(" + text + ")"
		}
		if sub != nil {
			if !lowOK {
				lower = "_" + sub.script()
			}
			text += lower
		}
		if sup != nil {
			if !upOK {
				upper = "^" + sup.script()
			}
			text += upper
		}
		out = mathAtom(text, mathOrd)
	case b.limits:
		boxes := []mathBox{b}
		base := b.base
		if sup != nil {
			boxes = []mathBox{*sup, b}
			base += len(sup.rows)
		}
		if sub != nil {
			boxes = append(boxes, *sub)
		}
		out = mathStack(base, boxes...)
	case upOK && lowOK && len(b.rows) == 1:
		out = mathAtom(b.rows[0]+lower+upper, mathOrd)
	default:
		// A column beside the box: the superscript ends at its top row and the
		// subscript starts at its bottom one when small, a row further when not.
		col := mathBox{base: b.base}
		if sup != nil {
			if upOK {
				col.rows = append(col.rows, upper)
			} else {
				col.rows = append(col.rows, sup.rows...)
				col.base += len(sup.rows)
			}
		}
		height := col.base - b.base + len(b.rows)
		if sub != nil && lowOK {
			height--
		}
		for len(col.rows) < height {
			col.rows = append(col.rows, "")
		}
		if sub != nil {
			if lowOK {
				col.rows = append(col.rows, lower)
			} else {
				col.rows = append(col.rows, sub.rows...)
			}
		}
		for _, r := range col.rows {
			col.w = max(col.w, render.StringWidth(r))
		}
		for i, r := range col.rows {
			col.rows[i] = r + strings.Repeat(" ", col.w-render.StringWidth(r))
		}
		out = mathBeside([]mathBox{b, col}, []int{0, 0})
	}
	out.class, out.bind, out.fenced, out.word = b.class, bindTight, b.fenced, b.word
	return out
}

// small is a script in Unicode's small letters. ok is false when it has a
// character with no small form, and true for a script that is not there.
func (p *mathParser) small(b *mathBox, from map[rune]rune) (s string, ok bool) {
	if b == nil {
		return "", true
	}
	if !p.uni || len(b.rows) != 1 {
		return "", false
	}
	var out strings.Builder
	n := 0
	for _, r := range b.rows[0] {
		if r == ' ' {
			continue
		}
		to, found := from[r]
		if n++; !found || n > mathSmallMax {
			return "", false
		}
		out.WriteRune(to)
	}
	return out.String(), true
}

// join sets a run of items on one line with the blanks their classes ask for.
// prev is the class of what comes before the run.
func (p *mathParser) join(items []mathBox, prev mathClass) mathBox {
	var boxes []mathBox
	var gaps []int
	pending := 0
	bind := bindTight
	digits := true
	for _, b := range items {
		if b.class == mathSpace {
			pending += b.w
			continue
		}
		unary := false
		if b.class == mathBin {
			switch prev {
			case mathOpen, mathBin, mathRel, mathPunct, mathBig, mathFunc:
				b.class, unary = mathOrd, true
			}
		}
		gap := 0
		if len(boxes) > 0 {
			last := &boxes[len(boxes)-1]
			sign := last.rows[0] == "-" && prev == mathOrd
			gap = mathGap(prev, b)
			if sign {
				gap = 0
			}
			if gap > 0 || pending > 0 {
				bind = bindLoose
			}
			// Two bars that touch, or a sign and a bar, read as one.
			bar := strings.HasPrefix(b.rows[b.base], "─") || strings.HasPrefix(b.rows[b.base], "-")
			if len(b.rows) > 1 && (len(last.rows) > 1 || sign && bar) {
				gap = max(gap, 1)
			}
			if (last.word || b.word) && wordsTouch(last.rows[last.base], b.rows[b.base]) {
				gap = max(gap, 1)
			}
			// 1/2 x and 1/(2x) must not look alike.
			if last.ratio && b.class <= mathBig || last.ratio && b.fenced {
				*last = mathAtom("("+last.rows[0]+")", last.class)
			}
			factor := prev == mathOrd || prev == mathFunc || prev == mathCloser
			if b.ratio && factor && !sign {
				b = mathAtom("("+b.rows[0]+")", b.class)
			}
			gap = max(gap, pending)
		}
		pending = 0
		digits = digits && len(b.rows) == 1 && len(b.rows[0]) == 1 && (isDigit(b.rows[0][0]) || b.rows[0] == ".")
		boxes, gaps = append(boxes, b), append(gaps, gap)
		if prev = b.class; unary {
			prev = mathOrd
		}
	}
	switch len(boxes) {
	case 0:
		return mathAtom("", mathOrd)
	case 1:
		b := boxes[0]
		b.class = mathOrd
		if b.w*len(b.rows) > mathArea {
			return p.fail()
		}
		return b
	}
	out := mathBeside(boxes, gaps)
	if len(out.rows) > 1 && out.w*len(out.rows) > mathArea {
		return p.fail()
	}
	out.bind = min(bind, bindProduct)
	if digits || mathCall(boxes) {
		out.bind = bindTight
	}
	return out
}

// mathGap is the blanks between an item of class prev and b.
func mathGap(prev mathClass, b mathBox) int {
	switch {
	case b.class == mathPunct || b.class == mathCloser && prev != mathRel && prev != mathBin:
		return 0
	case prev == mathRel || prev == mathBin || prev == mathPunct || prev == mathBig,
		b.class == mathRel || b.class == mathBin:
		return 1
	case prev == mathFunc:
		if b.fenced || b.class == mathOpen {
			return 0
		}
		return 1
	case b.class == mathFunc || b.class == mathBig:
		if prev == mathOpen {
			return 0
		}
		return 1
	}
	return 0
}

// mathCall reports whether the boxes are a name and one bracketed argument, as
// in f(x), which reads as a single thing.
func mathCall(boxes []mathBox) bool {
	if len(boxes) == 2 {
		return boxes[1].fenced
	}
	level := 0
	for i, b := range boxes[1:] {
		switch b.class {
		case mathOpen:
			level++
		case mathCloser:
			level--
		}
		if level == 0 {
			return i > 0 && i == len(boxes)-2
		}
	}
	return false
}

func wordsTouch(a, b string) bool {
	return a != "" && b != "" && isAlnum(a[len(a)-1]) && isAlnum(b[0])
}

func (p *mathParser) command() mathBox {
	name := p.name()
	if name == "" {
		return p.fail()
	}
	p.i += 1 + len(name)
	switch name {
	case "frac", "dfrac", "tfrac", "cfrac":
		num := p.arg()
		return p.frac(num, p.arg())
	case "binom", "dbinom", "tbinom":
		n := p.arg()
		return p.binom(n, p.arg())
	case "sqrt":
		return p.root()
	case "text", "textrm", "textnormal", "mbox", "textsf", "texttt", "textbf", "textit":
		s := strings.NewReplacer(`\_`, "_", `\&`, "&", `\%`, "%", `\#`, "#", `\$`, "$", "~", " ").Replace(mathText(p.raw(), p.uni))
		b := mathAtom(s, mathOrd)
		b.word = true
		return b
	case "mathrm", "mathbf", "mathit", "mathsf", "mathtt", "mathnormal", "boldsymbol", "bm", "mathcal", "mathfrak", "mathscr":
		b := p.arg()
		b.word = b.w > 1
		if b.bind == bindProduct {
			b.bind = bindTight
		}
		return b
	case "mathbb":
		return mathAtom(strings.Map(p.blackboard, p.raw()), mathOrd)
	case "operatorname":
		star := p.eat("*")
		b := p.arg()
		b.class, b.bind, b.limits, b.word = mathFunc, bindTight, star, true
		return b
	case "hat", "widehat", "bar", "tilde", "widetilde", "vec", "dot", "ddot", "check", "overline", "underline":
		return p.accent(name, p.arg())
	case "underbrace", "overbrace":
		return p.brace(name, p.arg())
	case "overset", "stackrel", "underset":
		script := p.arg()
		b := p.arg()
		b.limits = true
		if name == "stackrel" {
			b.class = mathRel
		}
		if name == "underset" {
			return p.attach(b, nil, &script)
		}
		return p.attach(b, &script, nil)
	case "xrightarrow", "xleftarrow":
		script := p.arg()
		arrow := mathAtom(p.pick("→", "->"), mathRel)
		if name == "xleftarrow" {
			arrow = mathAtom(p.pick("←", "<-"), mathRel)
		}
		arrow.limits = true
		return p.attach(arrow, &script, nil)
	case "boxed", "fbox":
		return p.boxed(p.arg())
	case "not":
		b := p.arg()
		if len(b.rows) != 1 {
			return p.fail()
		}
		return mathAtom(p.negate(b.rows[0]), mathRel)
	case "pmod":
		b := p.arg()
		mod := mathAtom("mod", mathFunc)
		out := p.fence("(", p.join([]mathBox{mod, b}, mathOpen), ")")
		out.class = mathRel
		return out
	case "left":
		return p.leftRight()
	case "middle":
		return mathAtom(p.delim(), mathRel)
	case "big", "Big", "bigg", "Bigg", "bigl", "bigr", "Bigl", "Bigr", "biggl", "biggr", "Biggl", "Biggr", "bigm", "Bigm",
		"displaystyle", "textstyle", "scriptstyle", "limits", "nolimits", "nonumber", "notag", "hline", "!":
		return mathBlank(0)
	case "label", "color", "phantom", "hphantom", "vphantom":
		p.raw()
		return mathBlank(0)
	case "textcolor":
		p.raw()
		return p.arg()
	case "tag":
		b := mathAtom("  ("+p.raw()+")", mathOrd)
		return b
	case ",", ":", ";", ">", " ", "thinspace", "enspace":
		return mathBlank(1)
	case "quad":
		return mathBlank(2)
	case "qquad":
		return mathBlank(4)
	case "begin":
		return p.environment()
	case "(", ")", "[", "]":
		return p.fail()
	}
	if sym, ok := mathSymbols()[name]; ok {
		ascii := sym.ascii
		if ascii == "" {
			ascii = name
		}
		b := mathAtom(p.pick(sym.uni, ascii), sym.class)
		b.limits = sym.limits
		b.word = b.w > 1
		return b
	}
	// Not known: its source, arguments and braces with it.
	b := mathAtom(`\`+name, mathOrd)
	b.word = true
	for strings.HasPrefix(p.s[p.i:], "{") {
		arg := p.group()
		if p.bad {
			return b
		}
		word := b.word
		b = mathBeside([]mathBox{b, p.fence("{", arg, "}")}, []int{0, 0})
		b.word = word
	}
	return b
}

func (p *mathParser) blackboard(r rune) rune {
	if i := strings.IndexRune("RNZQCPHE", r); p.uni && i >= 0 {
		return []rune("ℝℕℤℚℂℙℍ𝔼")[i]
	}
	return r
}

func (p *mathParser) negate(s string) string {
	switch {
	case s == "=":
		return p.pick("≠", "!=")
	case s == "∈":
		return "∉"
	case p.uni && utf8.RuneCountInString(s) == 1:
		return s + "\u0338"
	}
	return "!" + s
}

func (p *mathParser) frac(num, den mathBox) mathBox {
	if p.bad {
		return num
	}
	if p.flat {
		b := mathAtom(num.parens(bindProduct)+"/"+den.parens(bindTight), mathOrd)
		b.bind, b.ratio = bindLoose, true
		return b
	}
	w := max(num.w, den.w, 1)
	// The bar of a fraction of fractions is the longest one.
	if len(num.rows) > 1 || len(den.rows) > 1 {
		w += 2
	}
	bar := mathAtom(strings.Repeat(p.pick("─", "-"), w), mathOrd)
	return mathStack(len(num.rows), num, bar, den)
}

func (p *mathParser) binom(n, k mathBox) mathBox {
	if p.bad {
		return n
	}
	if p.flat {
		return mathAtom("C("+n.rows[0]+", "+k.rows[0]+")", mathOrd).tight()
	}
	return p.fence("(", mathStack(len(n.rows)-1, n, k), ")")
}

func (b mathBox) tight() mathBox {
	b.bind = bindTight
	return b
}

func (p *mathParser) root() mathBox {
	index := ""
	if p.eat("[") {
		end := strings.IndexByte(p.s[p.i:], ']')
		if end < 0 {
			return p.fail()
		}
		index = strings.TrimSpace(p.s[p.i : p.i+end])
		p.i += end + 1
	}
	x := p.arg()
	if p.bad {
		return x
	}
	sign := "sqrt"
	if p.uni {
		sign = "√"
	}
	if index != "" {
		at := mathAtom(index, mathOrd)
		if small, ok := p.small(&at, superscripts); ok {
			sign = small + sign
		} else {
			sign = "root[" + index + "]"
		}
	}
	plain := strings.HasSuffix(sign, "√")
	if len(x.rows) == 1 && (p.flat || !plain || x.bind == bindTight) {
		text := x.parens(bindTight)
		if !plain {
			text = "(" + x.rows[0] + ")"
		}
		return mathAtom(sign+text, mathOrd).tight()
	}
	if !plain {
		return mathBeside([]mathBox{mathAtom(sign, mathOrd), p.fence("(", x, ")")}, []int{0, 0})
	}
	w := render.StringWidth(sign)
	out := mathBox{base: x.base + 1, w: w + 1 + x.w, bind: bindTight}
	out.rows = append(out.rows, strings.Repeat(" ", w)+"┌"+strings.Repeat("─", x.w))
	for k, r := range x.rows {
		lead := strings.Repeat(" ", w)
		if k == len(x.rows)-1 {
			lead = sign
		}
		out.rows = append(out.rows, lead+"│"+r)
	}
	return out
}

var mathAccents = map[string]string{
	"hat": "\u0302", "widehat": "\u0302", "bar": "\u0304", "overline": "\u0304", "tilde": "\u0303", "widetilde": "\u0303",
	"vec": "\u20d7", "dot": "\u0307", "ddot": "\u0308", "check": "\u030c", "underline": "\u0332",
}

func (p *mathParser) accent(name string, x mathBox) mathBox {
	if p.bad {
		return x
	}
	if p.uni && len(x.rows) == 1 && utf8.RuneCountInString(x.rows[0]) == 1 && x.w == 1 {
		return mathAtom(x.rows[0]+mathAccents[name], mathOrd)
	}
	if !p.flat && x.w > 0 {
		switch name {
		case "bar", "overline":
			return mathStack(x.base+1, mathAtom(strings.Repeat("_", x.w), mathOrd), x)
		case "underline":
			return mathStack(x.base, x, mathAtom(strings.Repeat(p.pick("‾", "-"), x.w), mathOrd))
		}
	}
	if len(x.rows) == 1 {
		return mathAtom(name+"("+x.rows[0]+")", mathOrd).tight()
	}
	return mathBeside([]mathBox{mathAtom(name, mathOrd), p.fence("(", x, ")")}, []int{0, 0})
}

// brace draws the brace of \underbrace and leaves its label to the script that
// follows it.
func (p *mathParser) brace(name string, x mathBox) mathBox {
	if p.bad {
		return x
	}
	if p.flat {
		x = mathAtom(x.parens(bindTight), mathOrd).tight()
		x.limits = true
		return x
	}
	w := max(x.w, 2)
	mid := strings.Repeat(p.pick("─", "-"), w-2)
	if name == "overbrace" {
		x = mathStack(x.base+1, mathAtom(p.pick("┌", "+")+mid+p.pick("┐", "+"), mathOrd), x)
	} else {
		x = mathStack(x.base, x, mathAtom(p.pick("└", "+")+mid+p.pick("┘", "+"), mathOrd))
	}
	x.limits = true
	return x
}

func (p *mathParser) boxed(x mathBox) mathBox {
	if p.bad {
		return x
	}
	if p.flat {
		return mathAtom("["+x.rows[0]+"]", mathOrd).tight()
	}
	bar, side := strings.Repeat(p.pick("─", "-"), x.w+2), p.pick("│", "|")
	out := mathBox{base: x.base + 1, w: x.w + 4, bind: bindTight}
	out.rows = append(out.rows, p.pick("┌", "+")+bar+p.pick("┐", "+"))
	for _, r := range x.rows {
		out.rows = append(out.rows, side+" "+r+" "+side)
	}
	out.rows = append(out.rows, p.pick("└", "+")+bar+p.pick("┘", "+"))
	return out
}

// delim reads the bracket after \left, \middle or \right. "." is none.
func (p *mathParser) delim() string {
	p.blanks()
	if p.i >= len(p.s) {
		p.bad = true
		return ""
	}
	if p.s[p.i] != '\\' {
		r, n := utf8.DecodeRuneInString(p.s[p.i:])
		p.i += n
		if r == '.' {
			return ""
		}
		return string(r)
	}
	name := p.name()
	sym, ok := mathSymbols()[name]
	if !ok || name == "" {
		p.bad = true
		return ""
	}
	p.i += 1 + len(name)
	return p.pick(sym.uni, sym.ascii)
}

func (p *mathParser) leftRight() mathBox {
	open := p.delim()
	body := p.layout("substack", p.grid(false))
	if p.bad || p.i >= len(p.s) || p.s[p.i] != '\\' || p.name() != "right" {
		return p.fail()
	}
	p.i += len(`\right`)
	return p.fence(open, body, p.delim())
}

// fence puts brackets as tall as the box around it.
func (p *mathParser) fence(open string, x mathBox, end string) mathBox {
	out := mathBeside([]mathBox{p.bracket(open, x), x, p.bracket(end, x)}, []int{0, 0, 0})
	out.fenced = true
	return out
}

// mathBrackets are the top, middle and bottom pieces of the brackets that grow.
var mathBrackets = map[string][3]string{
	"(": {"⎛", "⎜", "⎝"}, ")": {"⎞", "⎟", "⎠"},
	"[": {"⎡", "⎢", "⎣"}, "]": {"⎤", "⎥", "⎦"},
	"{": {"⎧", "⎪", "⎩"}, "}": {"⎫", "⎪", "⎭"},
	"⌈": {"⎡", "⎢", "⎢"}, "⌉": {"⎤", "⎥", "⎥"},
	"⌊": {"⎢", "⎢", "⎣"}, "⌋": {"⎥", "⎥", "⎦"},
	"|": {"│", "│", "│"}, "‖": {"‖", "‖", "‖"},
}

func (p *mathParser) bracket(d string, x mathBox) mathBox {
	h := len(x.rows)
	out := mathBox{base: x.base, w: render.StringWidth(d), rows: make([]string, h)}
	pieces, grows := mathBrackets[d]
	if !p.uni {
		pieces = [3]string{d, d, d}
		switch d {
		case "(":
			pieces = [3]string{"/", "|", `\`}
		case ")":
			pieces = [3]string{`\`, "|", "/"}
		}
		grows = true
	}
	for k := range out.rows {
		switch {
		case h == 1:
			out.rows[k] = d
		case !grows && k != x.base:
			out.rows[k] = strings.Repeat(" ", out.w)
		case !grows:
			out.rows[k] = d
		case k == 0:
			out.rows[k] = pieces[0]
		case k == h-1:
			out.rows[k] = pieces[2]
		default:
			out.rows[k] = pieces[1]
		}
	}
	if p.uni && (d == "{" || d == "}") && h > 1 {
		switch {
		case h > 2 && d == "{":
			out.rows[h/2] = "⎨"
		case h > 2:
			out.rows[h/2] = "⎬"
		case d == "{":
			out.rows[0], out.rows[1] = "⎰", "⎱"
		default:
			out.rows[0], out.rows[1] = "⎱", "⎰"
		}
	}
	return out
}

func (p *mathParser) environment() mathBox {
	env := p.raw()
	kind := strings.TrimSuffix(env, "*")
	switch kind {
	case "array", "alignat", "alignedat":
		p.raw()
	}
	aligned := mathAligned(kind)
	cells := p.grid(aligned)
	if p.bad || p.i >= len(p.s) || p.s[p.i] != '\\' || p.name() != "end" {
		return p.fail()
	}
	p.i += len(`\end`)
	if p.raw() != env {
		return p.fail()
	}
	b := p.layout(kind, cells)
	if ends, ok := mathEnvFences[kind]; ok {
		return p.fence(p.pick(ends[0], ends[2]), b, p.pick(ends[1], ends[3]))
	}
	return b
}

// mathEnvFences are the brackets an environment brings with it, for each glyph
// set.
var mathEnvFences = map[string][4]string{
	"pmatrix": {"(", ")", "(", ")"}, "bmatrix": {"[", "]", "[", "]"}, "Bmatrix": {"{", "}", "{", "}"},
	"vmatrix": {"|", "|", "|", "|"}, "Vmatrix": {"‖", "‖", "||", "||"}, "cases": {"{", "", "{", ""},
}

// mathAligned reports whether an environment's cells are pairs that meet at a
// sign. "" is a whole formula, whose rows may be aligned without one.
func mathAligned(env string) bool {
	switch env {
	case "", "aligned", "align", "alignat", "alignedat", "split", "eqnarray", "gather", "gathered", "equation", "multline":
		return true
	}
	return false
}

// layout sets rows of cells in columns.
func (p *mathParser) layout(env string, cells [][]mathBox) mathBox {
	if n := len(cells); n > 1 && len(cells[n-1]) == 1 && cells[n-1][0].w == 0 {
		cells = cells[:n-1]
	}
	if len(cells) == 1 && len(cells[0]) == 1 {
		return cells[0][0]
	}
	cols := 0
	for _, row := range cells {
		cols = max(cols, len(row))
	}
	if !p.flat && cols*len(cells) > mathCells {
		return p.fail()
	}
	aligned := mathAligned(env)
	if p.flat {
		between, after := ", ", "; "
		if aligned {
			// drawMath gives each of these a line of its own.
			between, after = " ", "\n"
		}
		var rows []string
		for _, row := range cells {
			var texts []string
			for _, c := range row {
				if c.w > 0 {
					texts = append(texts, c.rows[0])
				}
			}
			rows = append(rows, strings.Join(texts, between))
		}
		b := mathAtom(strings.Join(rows, after), mathOrd)
		b.bind = bindLoose
		return b
	}
	var widths []int
	for _, row := range cells {
		for j, c := range row {
			if j == len(widths) {
				widths = append(widths, 0)
			}
			widths[j] = max(widths[j], c.w)
		}
	}
	total := 3 * cols
	for _, w := range widths {
		total += w
	}
	if total*len(cells) > mathArea {
		return p.fail()
	}
	out := mathBox{bind: bindTight}
	tall := false
	for i, row := range cells {
		set, gaps := make([]mathBox, len(widths)), make([]int, len(widths))
		for j, w := range widths {
			c := mathAtom("", mathOrd)
			if j < len(row) {
				c = row[j]
			}
			left := (w - c.w) / 2
			switch {
			case aligned && len(widths) > 1:
				left = (w - c.w) * ((j + 1) % 2)
				gaps[j] = 1 + 2*((j+1)%2)
			case env == "cases" || env == "gathered":
				left, gaps[j] = 0, 2
			default:
				gaps[j] = 2
			}
			if j == 0 {
				gaps[j] = 0
			}
			set[j] = mathBeside([]mathBox{c, mathAtom("", mathOrd)}, []int{left, w - c.w - left})
		}
		line := mathBeside(set, gaps)
		// Fractions in neighbouring rows would run into one another.
		if i > 0 && env != "substack" && (tall || len(line.rows) > 1) {
			out.rows = append(out.rows, strings.Repeat(" ", line.w))
		}
		tall = len(line.rows) > 1
		out.rows, out.w = append(out.rows, line.rows...), line.w
	}
	out.base = (len(out.rows) - 1) / 2
	return out
}

func mathRunes(from, to string) map[rune]rune {
	small := []rune(to)
	out := make(map[rune]rune, len(small))
	for i, r := range []rune(from) {
		out[r] = small[i]
	}
	return out
}

var (
	superscripts = mathRunes("0123456789+-=()abcdefghijklmnoprstuvwxyzT⊤′'*†∘βγ",
		"⁰¹²³⁴⁵⁶⁷⁸⁹⁺⁻⁼⁽⁾ᵃᵇᶜᵈᵉᶠᵍʰⁱʲᵏˡᵐⁿᵒᵖʳˢᵗᵘᵛʷˣʸᶻᵀᵀ′′*†°ᵝᵞ")
	subscripts = mathRunes("0123456789+-=()aehijklmnoprstuvxβγρ",
		"₀₁₂₃₄₅₆₇₈₉₊₋₌₍₎ₐₑₕᵢⱼₖₗₘₙₒₚᵣₛₜᵤᵥₓᵦᵧᵨ")
)

type mathSymbol struct {
	uni string
	// ascii is empty for a symbol whose name says it as well as anything.
	ascii  string
	class  mathClass
	limits bool
}

var mathSymbols = sync.OnceValue(buildMathSymbols)

func buildMathSymbols() map[string]mathSymbol {
	out := map[string]mathSymbol{}
	// Each entry is name, glyph and, where the name does not serve, ASCII form.
	add := func(class mathClass, limits bool, list string) {
		for _, entry := range strings.Split(list, "\n") {
			f := strings.Fields(entry)
			for i := 0; i+2 < len(f); i += 3 {
				s := mathSymbol{uni: f[i+1], ascii: f[i+2], class: class, limits: limits}
				if s.ascii == "." {
					s.ascii = ""
				}
				out[f[i]] = s
			}
		}
	}
	add(mathOrd, false, `
alpha α . beta β . gamma γ . delta δ . epsilon ϵ . varepsilon ε epsilon zeta ζ . eta η . theta θ . vartheta ϑ theta
iota ι . kappa κ . lambda λ . mu μ . nu ν . xi ξ . pi π . varpi ϖ pi rho ρ . varrho ϱ rho sigma σ . varsigma ς sigma
tau τ . upsilon υ . phi ϕ . varphi φ phi chi χ . psi ψ . omega ω .
Gamma Γ . Delta Δ . Theta Θ . Lambda Λ . Xi Ξ . Pi Π . Sigma Σ . Upsilon Υ . Phi Φ . Psi Ψ . Omega Ω .
infty ∞ inf partial ∂ d nabla ∇ . ell ℓ l hbar ℏ . Re ℜ . Im ℑ . aleph ℵ . emptyset ∅ {} varnothing ∅ {}
forall ∀ . exists ∃ . nexists ∄ !exists neg ¬ ! lnot ¬ ! top ⊤ T bot ⊥ _|_ angle ∠ . triangle △ . square □ [] Box □ []
ldots … ... dots … ... cdots ⋯ ... vdots ⋮ : ddots ⋱ ... prime ′ ' dagger † + ddagger ‡ ++ star ⋆ * checkmark ✓ ok
imath ı i jmath ȷ j wp ℘ P S § . degree ° deg | ‖ || Vert ‖ || vert | | $ $ $ % % % & & & # # # _ _ _ backslash \ \`)
	add(mathBin, false, `
times × x cdot · * div ÷ / pm ± +/- mp ∓ -/+ ast * * circ ∘ o bullet • * oplus ⊕ (+) ominus ⊖ (-) otimes ⊗ (x) odot ⊙ (.)
cap ∩ . cup ∪ . setminus ∖ \ wedge ∧ ^ land ∧ and vee ∨ v lor ∨ or sqcap ⊓ . sqcup ⊔ . uplus ⊎ . bmod mod mod mod mod mod`)
	add(mathRel, false, `
le ≤ <= leq ≤ <= leqslant ≤ <= ge ≥ >= geq ≥ >= geqslant ≥ >= ne ≠ != neq ≠ != lt < < gt > > ll ≪ << gg ≫ >>
approx ≈ ~= sim ∼ ~ simeq ≃ ~= cong ≅ ~= equiv ≡ == propto ∝ . triangleq ≜ := coloneqq ≔ := doteq ≐ =
in ∈ . notin ∉ !in ni ∋ . subset ⊂ . subseteq ⊆ . subsetneq ⊊ . supset ⊃ . supseteq ⊇ .
mid | | nmid ∤ !| parallel ∥ || perp ⊥ _|_ vdash ⊢ |- models ⊨ |= prec ≺ . succ ≻ . preceq ⪯ . succeq ⪰ .
to → -> rightarrow → -> longrightarrow ⟶ --> gets ← <- leftarrow ← <- longleftarrow ⟵ <-- leftrightarrow ↔ <->
Rightarrow ⇒ => Longrightarrow ⟹ ==> implies ⟹ ==> Leftarrow ⇐ <= impliedby ⟸ <== Leftrightarrow ⇔ <=> iff ⟺ <=>
mapsto ↦ |-> longmapsto ⟼ |-> uparrow ↑ ^ downarrow ↓ v hookrightarrow ↪ -> rightharpoonup ⇀ -> rightleftharpoons ⇌ <=>
leadsto ⇝ ~> therefore ∴ . because ∵ . colon : :`)
	add(mathBig, true, `
sum ∑ . prod ∏ . coprod ∐ . bigcup ⋃ . bigcap ⋂ . bigoplus ⨁ (+) bigotimes ⨂ (x) bigvee ⋁ . bigwedge ⋀ .`)
	add(mathBig, false, `int ∫ . iint ∬ . iiint ∭ . oint ∮ .`)
	add(mathOpen, false, `{ { { lbrace { { langle ⟨ < lfloor ⌊ floor[ lceil ⌈ ceil[ lvert | | lVert ‖ || lbrack [ [`)
	add(mathCloser, false, `} } } rbrace } } rangle ⟩ > rfloor ⌋ ] rceil ⌉ ] rvert | | rVert ‖ || rbrack ] ]`)
	for _, f := range strings.Fields("max min sup inf lim limsup liminf argmax argmin det gcd Pr") {
		out[f] = mathSymbol{uni: f, class: mathFunc, limits: true}
	}
	for _, f := range strings.Fields("log ln lg exp sin cos tan cot sec csc sinh cosh tanh coth arcsin arccos arctan arg deg dim hom ker") {
		out[f] = mathSymbol{uni: f, class: mathFunc}
	}
	return out
}
