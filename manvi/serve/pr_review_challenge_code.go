package serve

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// Bounds on the code the second check is shown besides the diff.
const (
	maxPRFindingSymbolBytes = 4 << 10
	maxPRFindingCallers     = 3
	maxPRFindingCallerSites = 2
	prFindingCallerContext  = 3
	maxPRFindingCallerBytes = 1 << 10
	maxPRFindingCodeBytes   = 32 << 10 // of one check, over all findings
	maxPRFindingCodeTime    = 20 * time.Second
)

// prFindingCodebase is where the second check reads code the diff does not
// show: what the blast and the dependent code already found, and the reviewed
// commit. It asks DevMap nothing. The zero value reads none.
type prFindingCodebase struct {
	files      *prHeadFiles
	impact     prImpactView
	dependents []prDependent
}

// prFindingCode is the code shown for one finding: the text for the prompt,
// and its lines by file for holding a quote to.
type prFindingCode struct {
	text    string
	anchors prAnchors
}

// symbolAt is the smallest changed symbol of the blast holding line of path.
func (c prFindingCodebase) symbolAt(path string, line int) (mapclient.BlastSeed, bool) {
	var best mapclient.BlastSeed
	for _, s := range c.impact.blast.Seeds {
		if s.FilePath == path && s.StartLine <= line && line <= s.EndLine && !isStyleSelectorSymbol(s.QualifiedName) &&
			(best.QualifiedName == "" || s.EndLine-s.StartLine < best.EndLine-best.StartLine) {
			best = s
		}
	}
	return best, best.QualifiedName != ""
}

// callerFiles are the files that call symbol, code before tests.
func (c prFindingCodebase) callerFiles(symbol string) (files []string, calls int) {
	var edges []mapclient.Edge
	for _, e := range c.impact.callers {
		if e.Kind == "Calls" && e.TargetSymbol == symbol && e.SourceSymbol != symbol && e.Confidence >= prLowConfidenceThreshold {
			edges = append(edges, e)
		}
	}
	slices.SortStableFunc(edges, func(a, b mapclient.Edge) int {
		return prCompareBool(prTestCode(a.SourceFile, a.SourceSymbol), prTestCode(b.SourceFile, b.SourceSymbol))
	})
	for _, e := range edges {
		if !slices.Contains(files, e.SourceFile) {
			files = append(files, e.SourceFile)
		}
	}
	return files, len(edges)
}

// read is the changed symbol a finding is in, places that call it, and the
// dependent code its claim names. It is empty when none can be shown.
func (c prFindingCodebase) read(ctx context.Context, at *PRInlineComment, claim string) prFindingCode {
	out := prFindingCode{anchors: prAnchors{}}
	if c.files == nil || c.impact.report.Status != PRDevMapImpactUsed || c.impact.blast == nil {
		return out
	}
	var b strings.Builder
	note := func(p string, n int, line string) {
		if out.anchors[p] == nil {
			out.anchors[p] = map[int]string{}
		}
		out.anchors[p][n] = line
	}
	show := func(p, label string, lines []string, from, to int) {
		fmt.Fprintf(&b, "%s, lines %d-%d:\n", label, from, to)
		var text []string
		for n := from; n <= to; n++ {
			line := truncateUTF8Bytes(strings.TrimRight(lines[n-1], "\r"), maxPRFindingCheckLineBytes)
			note(p, n, line)
			text = append(text, line)
		}
		b.WriteString(prIndented(strings.Join(text, "\n")))
	}

	if sym, ok := c.symbolAt(at.Path, at.Line); ok {
		lines, err := c.files.lines(ctx, sym.FilePath)
		from, to := prLinesAround(lines, sym.StartLine, sym.EndLine, at.Line, maxPRFindingSymbolBytes)
		if err == nil && from > 0 {
			label := "Source of " + promptText(sym.QualifiedName)
			if from > sym.StartLine || to < sym.EndLine {
				label += fmt.Sprintf(" (all of it is lines %d-%d)", sym.StartLine, sym.EndLine)
			}
			show(sym.FilePath, label, lines, from, to)
		}
		files, calls := c.callerFiles(sym.QualifiedName)
		name, shown := prBareName(sym.QualifiedName), 0
		for _, p := range files {
			if shown == maxPRFindingCallers {
				break
			}
			lines, err := c.files.lines(ctx, p)
			if err != nil {
				continue
			}
			sites := 0
			for _, n := range prCallLines(lines, 1, "", []string{name}) {
				if p == sym.FilePath && n >= sym.StartLine && n <= sym.EndLine {
					continue
				}
				from, to := prLinesAround(lines, max(1, n-prFindingCallerContext), min(len(lines), n+prFindingCallerContext), n, maxPRFindingCallerBytes)
				if from == 0 {
					break
				}
				show(p, "Use of "+promptText(name)+" in "+promptText(p), lines, from, to)
				if sites++; sites == maxPRFindingCallerSites {
					break
				}
			}
			if sites > 0 {
				shown++
			}
		}
		fmt.Fprintf(&b, "Calls DevMap finds: %d, of which uses in %d file(s) are shown. DevMap does not see every dynamic call.\n", calls, shown)
	}

	for _, d := range c.dependents {
		if d.text == "" || !strings.Contains(claim, d.path) {
			continue
		}
		fmt.Fprintf(&b, "Dependent code the claim names, %s:\n%s", promptText(d.name), prIndented(d.text))
		for line := range strings.Lines(d.text) {
			num, text, ok := strings.Cut(line, "| ")
			if n, err := strconv.Atoi(num); ok && err == nil {
				note(d.path, n, strings.TrimSuffix(text, "\n"))
			}
		}
	}
	out.text = b.String()
	return out
}

// readCode reads the code for the findings that will be asked about, within its
// own time.
func (c prFindingChallenge) readCode(ctx context.Context, ask []int) map[int]prFindingCode {
	ctx, cancel := context.WithTimeout(ctx, maxPRFindingCodeTime)
	defer cancel()
	out := map[int]prFindingCode{}
	for _, i := range ask[:min(len(ask), maxPRFindingChecks)] {
		if code := c.codebase.read(ctx, c.targets[i].comment, c.targets[i].finding.Summary); code.text != "" {
			out[i] = code
		}
	}
	return out
}

// prLinesAround is the largest run of whole lines of [start, end] that holds
// at and fits limit bytes, or 0, 0. It grows by one line on each side in turn.
func prLinesAround(lines []string, start, end, at, limit int) (int, int) {
	if start < 1 || end > len(lines) || at < start || at > end {
		return 0, 0
	}
	cost := func(n int) int { return min(len(lines[n-1]), maxPRFindingCheckLineBytes) + 5 }
	from, to, used := at, at, cost(at)
	if used > limit {
		return 0, 0
	}
	for grew := true; grew; {
		grew = false
		if from > start && used+cost(from-1) <= limit {
			from--
			used, grew = used+cost(from), true
		}
		if to < end && used+cost(to+1) <= limit {
			to++
			used, grew = used+cost(to), true
		}
	}
	return from, to
}

// holdsDoubt is where a doubt's quote is among the shown lines, as path:line.
// Lines that are only a line comment are passed over in both, and what is left
// must be in the code of its line, not in the comment that ends it: a comment is
// what the change's author says, and the check is of the code. Text inside a
// docstring or a block comment is not told apart. A quote that more than one
// place holds must be one the finding's own line is in.
func (l prShownLines) holdsDoubt(quote string) (string, bool) {
	var quoted []string
	runes, words := 0, 0
	for _, q := range prQuoteLines(quote) {
		if q = collapsePRWhitespace(stripPRQuotePrefix(q)); q != "" && !prCommentLine(q) {
			quoted = append(quoted, q)
			// A comment that ends the line is no part of the evidence.
			runes += utf8.RuneCountInString(strings.TrimSpace(q[:prCommentAt(q)]))
			for _, r := range q[:prCommentAt(q)] {
				if prIdentRune(r) {
					words++
				}
			}
		}
	}
	if len(quoted) == 0 || min(runes, words) < minCitedPRQuoteRunes {
		return "", false
	}
	places := map[string]bool{}
	for _, anchors := range []prAnchors{l.anchors, l.code} {
		for p, shown := range anchors {
			for _, run := range prQuotedRuns(shown, quoted) {
				at := fmt.Sprintf("%s:%d", promptText(p), run[0])
				if p == l.path && run[0] <= l.line && l.line <= run[1] {
					return at, true
				}
				places[at] = true
			}
		}
	}
	if len(places) != 1 || runes < minPRQuoteRunes {
		return "", false
	}
	for at := range places {
		return at, true
	}
	return "", false
}

// prQuotedRuns is the first and last line of every run of shown lines whose code
// holds quoted, one line each and in order. Blank lines and comments between
// them are passed over; a line that is not shown ends a run.
func prQuotedRuns(shown map[int]string, quoted []string) (runs [][2]int) {
	for first, text := range shown {
		if !prQuotesCode(text, quoted[0]) {
			continue
		}
		held, last := 1, first
		for n := first + 1; held < len(quoted); n++ {
			text, in := shown[n]
			if !in {
				break
			}
			if strings.TrimSpace(text) == "" || prCommentLine(text) {
				continue
			}
			if !prQuotesCode(text, quoted[held]) {
				break
			}
			held, last = held+1, n
		}
		if held == len(quoted) {
			runs = append(runs, [2]int{first, last})
		}
	}
	return runs
}

// prQuotesCode reports whether quote, its spacing collapsed, is a part of line
// that begins in its code and not in a comment that is the line or ends it. A
// comment mark inside a string is taken for one, which only leaves a finding as
// it was.
func prQuotesCode(line, quote string) bool {
	if prCommentLine(line) {
		return false
	}
	line = collapsePRWhitespace(line)
	at := strings.Index(line, quote)
	return at >= 0 && at < prCommentAt(line)
}

// prCommentAt is where the comment that ends line begins, or its length.
func prCommentAt(line string) int {
	at := len(line)
	code := strings.ReplaceAll(line, "://", ":  ") // a URL
	for _, mark := range []string{"//", "/*", "{#", "<!--", " #", " -- ", " ; "} {
		if i := strings.Index(code, mark); i >= 0 {
			at = min(at, i)
		}
	}
	return at
}
