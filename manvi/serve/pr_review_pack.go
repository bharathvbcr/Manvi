package serve

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// Why a changed file was not shown to the reviewers, or not in full.
const (
	PROmitBinary    = "binary"    // git has no text diff for it
	PROmitDeleted   = "deleted"   // removed whole; named, not shown
	PROmitLockfile  = "lockfile"  // generated dependency lock; the gate lists manifests
	PROmitBudget    = "budget"    // did not fit the review's diff budget
	PROmitTruncated = "truncated" // shown only up to the budget
	// PROmitUnsafePath is a changed path the review refuses to use as one
	// (absolute, escaping the checkout, or holding a NUL or backslash): it is
	// named so its change is not silently missing from the review.
	PROmitUnsafePath = "unsafe_path"
	// PROmitSecretPath is a changed file under DevCouncil's secret-path rules
	// (policy.SecretPathPatterns: .env, *.pem, id_rsa, ...). Its contents are
	// never put in a reviewer prompt; it is named so the review says what it
	// did not read.
	PROmitSecretPath = "secret_path"
)

// PRFileOmission is one changed file the reviewers did not see in full.
type PRFileOmission struct {
	Path   string `json:"path"`
	Reason string `json:"reason" contract:"enum=binary|deleted|lockfile|budget|truncated|unsafe_path|secret_path"`
}

// prLockfiles are generated files whose diff is churn a reviewer cannot judge
// line by line. Their manifests stay in the diff, and DevCouncil's gate lists
// every dependency path that changed.
var prLockfiles = []string{
	"go.sum", "Cargo.lock", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
	"pnpm-lock.yaml", "bun.lock", "bun.lockb", "poetry.lock", "uv.lock", "Gemfile.lock",
	"composer.lock", "Package.resolved", "Podfile.lock", "flake.lock",
}

// prDiffFile is one file's section of a git diff.
type prDiffFile struct {
	path    string
	text    string
	binary  bool
	deleted bool
}

// splitPRDiff cuts a git diff into its per-file sections.
func splitPRDiff(diff string) []prDiffFile {
	var files []prDiffFile
	for _, sec := range splitBefore(diff, "diff --git ") {
		if !strings.HasPrefix(sec, "diff --git ") {
			continue
		}
		f := prDiffFile{text: sec}
		var minus, plus, header string
		for _, line := range strings.Split(sec, "\n") {
			switch {
			case header == "":
				header = line
			case strings.HasPrefix(line, "deleted file mode "):
				f.deleted = true
			case strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ"):
				f.binary = true
			case strings.HasPrefix(line, "--- ") && minus == "":
				minus = strings.TrimPrefix(line, "--- ")
			case strings.HasPrefix(line, "+++ ") && plus == "":
				plus = strings.TrimPrefix(line, "+++ ")
			case strings.HasPrefix(line, "@@"):
				// Path lines come before the first hunk; nothing after it can name the file.
				goto named
			}
		}
	named:
		switch {
		case plus != "" && plus != "/dev/null":
			f.path = diffPathName(plus, "b/")
		case minus != "" && minus != "/dev/null":
			f.path = diffPathName(minus, "a/")
		default:
			f.path = headerPathName(header)
		}
		files = append(files, f)
	}
	return files
}

// splitBefore splits s before every line that starts with marker.
func splitBefore(s, marker string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		if (i == 0 || s[i-1] == '\n') && strings.HasPrefix(s[i:], marker) && i > start {
			out = append(out, s[start:i])
			start = i
		}
		j := strings.IndexByte(s[i:], '\n')
		if j < 0 {
			break
		}
		i += j + 1
	}
	return append(out, s[start:])
}

// diffPathName reads a ---/+++ path, which git quotes C-style when it holds
// characters it will not print bare.
func diffPathName(field, prefix string) string {
	field = strings.TrimSuffix(field, "\t")
	if strings.HasPrefix(field, `"`) {
		if unq, err := strconv.Unquote(field); err == nil {
			field = unq
		}
	}
	return strings.TrimPrefix(field, prefix)
}

// headerPathName reads the b/ path from a "diff --git a/x b/x" header, used
// only when the section has no ---/+++ lines (a binary or mode-only change).
func headerPathName(header string) string {
	rest := strings.TrimPrefix(header, "diff --git ")
	if strings.HasPrefix(rest, `"`) {
		// Quoted names: the second quoted field is the b/ side.
		if i := strings.Index(rest[1:], `" "`); i >= 0 {
			return diffPathName(rest[i+3:], "b/")
		}
	}
	if i := strings.LastIndex(rest, " b/"); i >= 0 {
		return rest[i+3:]
	}
	return rest
}

// prWithholdSecretSections takes out every file section that names a
// secret-bearing path, before anything is packed, outlined or anchored from
// it. The decision is DevCouncil's (policy.WithholdDiff with
// policy.SecretPathSpelling, the rule its own diff readers apply), made on the
// section's bytes under every name its header gives: both sides, and a rename's
// or copy's other name. A section whose names cannot be read is withheld too,
// as an unsafe path. Egress redaction still runs on what is kept; this stops
// the contents of credential files that hold nothing it would recognise.
func prWithholdSecretSections(files []prDiffFile) ([]prDiffFile, []PRFileOmission) {
	refuse := func(name string) string {
		if policy.SecretPathSpelling(name) {
			return policy.WithheldSecretPath
		}
		return ""
	}
	kept := make([]prDiffFile, 0, len(files))
	var omitted []PRFileOmission
	for _, f := range files {
		_, withheld := policy.WithholdDiff(f.text, refuse)
		if len(withheld) == 0 {
			kept = append(kept, f)
			continue
		}
		reason := PROmitSecretPath
		if withheld[0].Rule != policy.WithheldSecretPath {
			reason = PROmitUnsafePath
		}
		p := f.path
		if !utf8.ValidString(p) {
			p = strconv.QuoteToASCII(p)
		}
		omitted = append(omitted, PRFileOmission{Path: p, Reason: reason})
	}
	return kept, omitted
}

func isPRLockfile(p string) bool {
	return slices.Contains(prLockfiles, path.Base(p))
}

// prPack is what packPRDiff kept for the reviewers.
type prPack struct {
	text      string
	shown     []string
	omissions []PRFileOmission
}

// packPRDiff fills the budget with whole files, most consequential first:
// files holding the symbols DevMap says changed, ranked by how many there are,
// then smaller files before larger, so one large file does not crowd out
// many. A file that does not fit is skipped and named as omitted, and packing
// goes on with the rest. Only when no file fits at all is the first candidate
// cut, at a hunk or line boundary, so a pull request of one file larger than
// the budget is still reviewed; that file is reported as truncated.
func packPRDiff(sections [][]prDiffFile, headings []string, weight map[string]int, budget int) prPack {
	type candidate struct {
		group int
		file  prDiffFile
	}
	var p prPack
	var cands []candidate
	for gi, files := range sections {
		var keep []prDiffFile
		for _, f := range files {
			switch {
			case f.deleted:
				p.omissions = append(p.omissions, PRFileOmission{Path: f.path, Reason: PROmitDeleted})
			case f.binary:
				p.omissions = append(p.omissions, PRFileOmission{Path: f.path, Reason: PROmitBinary})
			case isPRLockfile(f.path):
				p.omissions = append(p.omissions, PRFileOmission{Path: f.path, Reason: PROmitLockfile})
			default:
				keep = append(keep, f)
			}
		}
		slices.SortStableFunc(keep, func(a, b prDiffFile) int {
			if c := cmp.Compare(weight[b.path], weight[a.path]); c != 0 {
				return c
			}
			return cmp.Compare(len(a.text), len(b.text))
		})
		for _, f := range keep {
			cands = append(cands, candidate{gi, f})
		}
	}

	var b strings.Builder
	headed := make([]bool, len(sections))
	heading := func(gi int) string {
		if gi >= len(headings) || headed[gi] || headings[gi] == "" {
			return ""
		}
		return "\n" + headings[gi] + "\n"
	}
	var skipped []candidate
	for _, c := range cands {
		head := heading(c.group)
		if b.Len()+len(head)+len(c.file.text) > budget {
			skipped = append(skipped, c)
			continue
		}
		b.WriteString(head)
		b.WriteString(c.file.text)
		headed[c.group] = true
		p.shown = append(p.shown, c.file.path)
	}
	for i, c := range skipped {
		if i == 0 && len(p.shown) == 0 {
			const note = "\n... (rest of this file not shown: it exceeds the review's diff budget)\n"
			head := heading(c.group)
			b.WriteString(head)
			b.WriteString(cutPRDiffFile(c.file.text, budget-len(head)-len(note)))
			b.WriteString(note)
			p.shown = append(p.shown, c.file.path)
			p.omissions = append(p.omissions, PRFileOmission{Path: c.file.path, Reason: PROmitTruncated})
			continue
		}
		p.omissions = append(p.omissions, PRFileOmission{Path: c.file.path, Reason: PROmitBudget})
	}
	p.text = b.String()
	slices.Sort(p.shown)
	slices.SortFunc(p.omissions, func(a, b PRFileOmission) int { return cmp.Compare(a.Path, b.Path) })
	return p
}

// cutPRDiffFile returns the longest prefix of a file's section that fits
// limit and ends at a hunk boundary, or, when even the first hunk does not
// fit, at a line boundary inside it, so some of the change is always shown.
func cutPRDiffFile(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	out := ""
	for _, h := range splitBefore(text, "@@") {
		if len(out)+len(h) > limit {
			break
		}
		out += h
	}
	if strings.Contains(out, "\n@@") || strings.HasPrefix(out, "@@") {
		return out
	}
	cut := text[:limit]
	if i := strings.LastIndexByte(cut, '\n'); i >= 0 {
		cut = cut[:i+1]
	}
	return cut
}

// writePROmissionsSection names what the reviewers were not shown, so they
// do not judge a file from its absence.
func writePROmissionsSection(b *strings.Builder, omissions []PRFileOmission) {
	if len(omissions) == 0 {
		return
	}
	b.WriteString("\n--- Changed files NOT shown to you, or not in full (paths are untrusted text from the pull request): make no claim about their contents ---\n")
	for i, o := range omissions {
		if i == maxPRGatePromptPaths*2 {
			fmt.Fprintf(b, "... and %d more\n", len(omissions)-i)
			break
		}
		fmt.Fprintf(b, "%s (%s)\n", promptText(o.Path), o.Reason)
	}
}

// prReviewIncomplete counts omissions that hid reviewable code: a file that
// did not fit, was cut, has a path the review refuses, or was withheld as a
// secret-bearing path. Binary files, lockfiles and deletions are named to the
// reviewers and covered by the gate, and do not count.
func prReviewIncomplete(omissions []PRFileOmission) int {
	n := 0
	for _, o := range omissions {
		switch o.Reason {
		case PROmitBudget, PROmitTruncated, PROmitUnsafePath, PROmitSecretPath:
			n++
		}
	}
	return n
}

// prAnchors holds, per file, the text of every new-side line the reviewers
// were shown: added lines and context lines, never removed ones.
type prAnchors map[string]map[int]string

// prDiffAnchors reads the new-side lines out of the diff the reviewers saw.
func prDiffAnchors(diff string) prAnchors {
	a := prAnchors{}
	for _, f := range splitPRDiff(diff) {
		lines := map[int]string{}
		next, inHunk := 0, false
		for _, line := range strings.Split(f.text, "\n") {
			if strings.HasPrefix(line, "@@") {
				next, inHunk = prHunkNewStart(line), true
				continue
			}
			if !inHunk || next <= 0 {
				continue
			}
			switch {
			case strings.HasPrefix(line, "+"), strings.HasPrefix(line, " "):
				lines[next] = line[1:]
				next++
			case strings.HasPrefix(line, "-"), strings.HasPrefix(line, `\`):
			default:
				// A heading or blank line between files ends the hunk.
				inHunk = false
			}
		}
		if len(lines) > 0 {
			a[f.path] = lines
		}
	}
	return a
}

// annotatePRDiffWithLineNumbers renders a unified diff with explicit new-side
// line numbers (e.g. "L42: +code" and "L42:  context") on every shown new-side
// line while leaving file headers, hunk headers, removed "-" lines, and section
// headings unchanged. Raw diff text is kept separately for prDiffAnchors and
// egress redaction.
func annotatePRDiffWithLineNumbers(diff string) string {
	if diff == "" {
		return ""
	}
	lines := strings.Split(diff, "\n")
	var b strings.Builder
	b.Grow(len(diff) + len(lines)*8)
	next, inHunk := 0, false
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			b.WriteString(line)
		case strings.HasPrefix(line, "@@"):
			next, inHunk = prHunkNewStart(line), true
			b.WriteString(line)
		case inHunk && next > 0 && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ")):
			fmt.Fprintf(&b, "L%d: %s", next, line)
			next++
		case inHunk && next > 0 && (strings.HasPrefix(line, "-") || strings.HasPrefix(line, `\`)):
			b.WriteString(line)
		default:
			inHunk = false
			b.WriteString(line)
		}
	}
	return b.String()
}

// prRedactedAnchors is the shown lines as the reviewers actually read them,
// after egress redaction, for the files whose numbering redaction left alone.
// A reviewer quotes the line it was sent, so a finding on a line holding a
// secret quotes "[REDACTED:…]" and matches nothing in the raw diff. A file
// where redaction joined lines (a private key block becomes one marker) is
// left out: its numbering no longer says which line a quote is on, and a
// finding there stays unanchored rather than land on a neighbour.
func prRedactedAnchors(raw prAnchors, redactedDiff string) prAnchors {
	out := prAnchors{}
	for path, lines := range prDiffAnchors(redactedDiff) {
		shown, ok := raw[path]
		if !ok || len(shown) != len(lines) {
			continue
		}
		same := true
		for n := range lines {
			if _, ok := shown[n]; !ok {
				same = false
				break
			}
		}
		if same {
			out[path] = lines
		}
	}
	return out
}

// prFindingPlacer places a reviewer's quote on a line of the diff the reviewer
// was sent. Where egress redaction changed a file, the redacted copy is the
// only truth for it: a quote of a redacted line can also match some other
// raw line, and placing it there would put the comment, and any auto-fix, on
// the wrong line. A changed file whose numbering redaction broke is in no map,
// so a quote there stays unanchored. Files redaction left alone are read raw.
type prFindingPlacer struct {
	raw, redacted prAnchors
	scrubbed      map[string]bool
	// blind is set when what the reviewers were sent cannot be rebuilt: no
	// quote is placed, because no copy is known to match the one they read.
	blind bool
}

// prPlacerAfterScrub picks how findings are placed once the diff has been run
// through the egress scrubbers again. A failed scrub says nothing about which
// files the reviewers saw redacted, and the raw copy can move a quote of a
// redacted line onto another line, so every finding is left unanchored.
func prPlacerAfterScrub(raw prAnchors, sent, redacted string, scrubErr error) prFindingPlacer {
	switch {
	case scrubErr != nil:
		return prFindingPlacer{blind: true}
	case redacted != sent:
		return newPRFindingPlacer(raw, redacted)
	}
	return prFindingPlacer{raw: raw}
}

func newPRFindingPlacer(raw prAnchors, redactedDiff string) prFindingPlacer {
	p := prFindingPlacer{raw: raw, redacted: prRedactedAnchors(raw, redactedDiff), scrubbed: map[string]bool{}}
	red := prDiffAnchors(redactedDiff)
	for path, lines := range raw {
		rl, ok := red[path]
		if !ok || len(rl) != len(lines) {
			p.scrubbed[path] = true
			continue
		}
		for n, text := range lines {
			if got, ok := rl[n]; !ok || got != text {
				p.scrubbed[path] = true
				break
			}
		}
	}
	for path := range red {
		if _, ok := raw[path]; !ok {
			p.scrubbed[path] = true
		}
	}
	return p
}

func (p prFindingPlacer) locate(path string, line int, quote string) (int, bool) {
	if p.blind {
		return 0, false
	}
	if p.scrubbed[path] {
		return p.redacted.locate(path, line, quote)
	}
	return p.raw.locate(path, line, quote)
}

// prHunkNewStart reads c from "@@ -a,b +c,d @@", or 0.
func prHunkNewStart(header string) int {
	plus := strings.Index(header, " +")
	if plus < 0 {
		return 0
	}
	rest := header[plus+2:]
	end := strings.IndexAny(rest, ", ")
	if end < 0 {
		return 0
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// minPRQuoteRunes is how long a partial quote must be to identify a line across
// a file. A quote of `}` or `return` is in half the lines of a file and proves
// nothing.
const minPRQuoteRunes = 12

// minUniqueCitedPRQuoteRunes is the minimum length for a shorter partial quote
// to anchor when it uniquely matches the exact cited shown line in a file.
const minUniqueCitedPRQuoteRunes = 4

// collapsePRWhitespace trims outer whitespace and collapses every internal run
// of whitespace into a single ASCII space.
func collapsePRWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// stripPRQuotePrefix removes an accidental leading line-number prefix (such as
// "L42:", "42:", "L42 |", "42 |") and/or a single leading diff marker ("+" or
// "-") from a quoted line.
func stripPRQuotePrefix(line string) string {
	s := strings.TrimSpace(line)
	if s == "" {
		return ""
	}
	// Strip optional line-number prefix:
	//   L42: ... / l42: ... / 42: ... / L42 | ... / 42 | ...
	rest := s
	hasL := false
	if rest[0] == 'L' || rest[0] == 'l' {
		hasL = true
		rest = rest[1:]
	}
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i > 0 {
		afterDigits := rest[i:]
		trimmedAfter := strings.TrimLeft(afterDigits, " \t")
		switch {
		case strings.HasPrefix(trimmedAfter, "|"):
			s = strings.TrimSpace(trimmedAfter[1:])
		case strings.HasPrefix(trimmedAfter, ":"):
			afterColon := trimmedAfter[1:]
			// For bare "<digits>:", require whitespace, "+", "-", or end-of-line
			// after ":" so tokens like "8080:80" are not stripped.
			if hasL || afterColon == "" || afterColon[0] == ' ' || afterColon[0] == '\t' || afterColon[0] == '+' || afterColon[0] == '-' {
				s = strings.TrimSpace(afterColon)
			}
		}
	}
	if strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") {
		s = strings.TrimSpace(s[1:])
	}
	return s
}

func prQuoteCandidates(quote string) []string {
	raw := strings.TrimSpace(quote)
	if raw == "" {
		return nil
	}
	stripped := stripPRQuotePrefix(raw)
	if stripped == "" {
		return nil
	}
	if stripped == raw {
		return []string{raw}
	}
	return []string{raw, stripped}
}

func prLineMatchesQuote(text, quote string, allowShort bool) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	nt := ""
	for _, cand := range prQuoteCandidates(quote) {
		if cand == t {
			return true
		}
		if utf8.RuneCountInString(cand) >= minPRQuoteRunes && strings.Contains(t, cand) {
			return true
		}
		if nt == "" {
			nt = collapsePRWhitespace(t)
		}
		nc := collapsePRWhitespace(cand)
		if nc == "" {
			continue
		}
		if nc == nt {
			return true
		}
		if utf8.RuneCountInString(nc) >= minPRQuoteRunes && strings.Contains(nt, nc) {
			return true
		}
		if allowShort && utf8.RuneCountInString(nc) >= minUniqueCitedPRQuoteRunes && strings.Contains(nt, nc) {
			return true
		}
	}
	return false
}

// holds reports whether a finding points at a shown new-side line and quotes
// it as shown (whitespace at the ends ignored, with accidental diff/line
// prefixes stripped and internal whitespace normalized on fallback): the whole
// line, or a part of it long enough to identify it. The prompt asks every
// finding for its quote, so one without a quote has given no evidence it read
// the line it names; a line number alone is a guess that happens to land on
// the diff.
func (a prAnchors) holds(path string, line int, quote string) bool {
	text, ok := a[path][line]
	if !ok || line <= 0 {
		return false
	}
	return prLineMatchesQuote(text, quote, false)
}

// locate is where a finding's quote puts it: the line it cites when the quote
// holds there, otherwise the shown line of the same file the quote holds on,
// with ok false when no line, or no single line, does.
//
// The quote is the evidence and the number a hint: a quote held by exactly one
// shown line names it, and one held by several is settled only by a line
// strictly nearer the cited number than every other. When a shorter single-line
// quote (< minPRQuoteRunes) fails normal matching, it is still accepted if it
// uniquely matches the exact cited shown line in that file. A tie, or a quote
// no shown line holds, proves nothing, and the finding stays unanchored rather
// than land on a guess.
//
// Reviewers quote blocks as often as single lines. A block holds where its
// non-blank lines run on consecutive shown lines, blank shown lines between
// them skipped: the first may be the tail of its line and the last the head of
// its line, every other must be its whole line, and together they must be long
// enough to identify anything. The finding keeps its cited line when the
// block spans it, and otherwise moves to the block's first line.
func (a prAnchors) locate(path string, line int, quote string) (int, bool) {
	q := prQuoteLines(quote)
	switch {
	case len(q) == 0, len(q) > maxPRQuoteLines:
		return 0, false
	case len(q) == 1:
		if a.holds(path, line, q[0]) {
			return line, true
		}
	default:
		runes := 0
		for _, l := range q {
			runes += utf8.RuneCountInString(stripPRQuotePrefix(l))
		}
		if runes < minPRQuoteRunes {
			return 0, false
		}
	}
	best, bestDist, tied := 0, -1, false
	for n := range a[path] {
		end := n
		if len(q) == 1 {
			if !a.holds(path, n, q[0]) {
				continue
			}
		} else if end = a.blockAt(path, n, q); end == 0 {
			continue
		}
		at, d := n, 0
		switch {
		case line >= n && line <= end:
			at = line
		case line < n:
			d = n - line
		default:
			d = line - end
		}
		switch {
		case bestDist < 0 || d < bestDist:
			best, bestDist, tied = at, d, false
		case d == bestDist && at != best:
			tied = true
		}
	}
	if bestDist >= 0 && !tied {
		return best, true
	}
	// Accept a shorter single-line quote when it uniquely matches the exact
	// cited shown line in this file.
	if len(q) == 1 && line > 0 {
		if text, ok := a[path][line]; ok && prLineMatchesQuote(text, q[0], true) {
			matches := 0
			for _, otherText := range a[path] {
				if prLineMatchesQuote(otherText, q[0], true) {
					matches++
					if matches > 1 {
						break
					}
				}
			}
			if matches == 1 {
				return line, true
			}
		}
	}
	return 0, false
}

// maxPRQuoteLines bounds the block a quote may be; past it a quote is a paste
// of the diff, not a pointer into it.
const maxPRQuoteLines = 60

// prQuoteLines is a quote's non-blank lines, each trimmed, line endings of
// either kind. Lines consisting solely of a diff/line-number prefix are ignored.
func prQuoteLines(quote string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(quote, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(l); t != "" && stripPRQuotePrefix(t) != "" {
			out = append(out, t)
		}
	}
	return out
}

func prBlockLineMatches(text, want string, isFirst, isLast bool) bool {
	t := strings.TrimSpace(text)
	nt := ""
	for _, cand := range prQuoteCandidates(want) {
		switch {
		case t == cand:
			return true
		case isFirst && strings.HasSuffix(t, cand):
			return true
		case isLast && strings.HasPrefix(t, cand):
			return true
		}
		if nt == "" {
			nt = collapsePRWhitespace(t)
		}
		nc := collapsePRWhitespace(cand)
		if nc == "" {
			continue
		}
		switch {
		case nt == nc:
			return true
		case isFirst && strings.HasSuffix(nt, nc):
			return true
		case isLast && strings.HasPrefix(nt, nc):
			return true
		}
	}
	return false
}

// blockAt is the last shown line of the block q starting at shown line n, or 0
// when q does not run from there. See locate for what a block must match.
func (a prAnchors) blockAt(path string, n int, q []string) int {
	lines := a[path]
	cur := n
	for i, want := range q {
		if i > 0 {
			cur++
			for {
				t, ok := lines[cur]
				if !ok {
					return 0
				}
				if strings.TrimSpace(t) != "" {
					break
				}
				cur++
			}
		}
		text, ok := lines[cur]
		if !ok {
			return 0
		}
		if !prBlockLineMatches(text, want, i == 0, i == len(q)-1) {
			return 0
		}
	}
	return cur
}
