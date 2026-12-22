package tui

import (
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

const (
	// maxIntralineBytes bounds intraline diff work per paired line.
	maxIntralineBytes = 512
	// maxIntralineTokens caps LCS token count per side.
	maxIntralineTokens = 160
	// maxIntralineProduct caps LCS DP table size (midA * midB).
	maxIntralineProduct = 20000
	// minIntralineSimilarityPct requires paired lines to share enough text to
	// make intraline highlights informative rather than noisy.
	minIntralineSimilarityPct = 35
)

// byteSpan is a half-open byte range [start, end) within a single diff line.
type byteSpan struct {
	start int
	end   int
}

type wordTok struct {
	start   int
	end     int
	text    string
	isSpace bool
}

func splitIntralineTokens(s string) []wordTok {
	out := make([]wordTok, 0, 8)
	n := len(s)
	for i := 0; i < n; {
		r, size := utf8.DecodeRuneInString(s[i:])
		if size <= 0 {
			size = 1
		}
		switch {
		case r == ' ' || r == '\t':
			j := i + size
			for j < n && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			out = append(out, wordTok{start: i, end: j, text: s[i:j], isSpace: true})
			i = j
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			j := i + size
			for j < n {
				nr, nsz := utf8.DecodeRuneInString(s[j:])
				if nsz <= 0 || (!unicode.IsLetter(nr) && !unicode.IsDigit(nr) && nr != '_') {
					break
				}
				j += nsz
			}
			out = append(out, wordTok{start: i, end: j, text: s[i:j]})
			i = j
		default:
			out = append(out, wordTok{start: i, end: i + size, text: s[i : i+size]})
			i += size
		}
	}
	return out
}

// computeIntralineSpans computes changed byte spans between a paired removed
// line and added line using a bounded token-level LCS algorithm. It returns
// (nil, nil) when either line exceeds safe thresholds or the pair shares too
// little similarity, signalling callers to fall back to plain syntax styling.
func computeIntralineSpans(oldLine, newLine string) (oldChanged, newChanged []byteSpan) {
	if oldLine == "" || newLine == "" || oldLine == newLine {
		return nil, nil
	}
	if len(oldLine) > maxIntralineBytes || len(newLine) > maxIntralineBytes {
		return nil, nil
	}
	ta := splitIntralineTokens(oldLine)
	tb := splitIntralineTokens(newLine)
	if len(ta) > maxIntralineTokens || len(tb) > maxIntralineTokens {
		return nil, nil
	}

	// Trim common leading tokens.
	pref := 0
	for pref < len(ta) && pref < len(tb) && ta[pref].text == tb[pref].text {
		pref++
	}
	// Trim common trailing tokens.
	aEnd, bEnd := len(ta), len(tb)
	for aEnd > pref && bEnd > pref && ta[aEnd-1].text == tb[bEnd-1].text {
		aEnd--
		bEnd--
	}

	midA, midB := ta[pref:aEnd], tb[pref:bEnd]
	if len(midA)*len(midB) > maxIntralineProduct {
		return nil, nil
	}

	matchA := make([]bool, len(ta))
	matchB := make([]bool, len(tb))
	for i := 0; i < pref; i++ {
		matchA[i] = true
		matchB[i] = true
	}
	for i := 0; i < len(ta)-aEnd; i++ {
		matchA[aEnd+i] = true
		matchB[bEnd+i] = true
	}

	// Bounded LCS over the middle token slices.
	m, n := len(midA), len(midB)
	if m > 0 && n > 0 {
		dp := make([]int, (m+1)*(n+1))
		stride := n + 1
		for i := m - 1; i >= 0; i-- {
			row := i * stride
			nextRow := (i + 1) * stride
			for j := n - 1; j >= 0; j-- {
				if midA[i].text == midB[j].text {
					dp[row+j] = dp[nextRow+j+1] + 1
				} else if dp[nextRow+j] >= dp[row+j+1] {
					dp[row+j] = dp[nextRow+j]
				} else {
					dp[row+j] = dp[row+j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m && j < n {
			switch {
			case midA[i].text == midB[j].text:
				matchA[pref+i] = true
				matchB[pref+j] = true
				i++
				j++
			case dp[(i+1)*stride+j] >= dp[i*stride+j+1]:
				i++
			default:
				j++
			}
		}
	}

	// Measure similarity across matched tokens.
	commonBytes := 0
	commonNonSpace := 0
	for i, tk := range ta {
		if matchA[i] {
			sz := tk.end - tk.start
			commonBytes += sz
			if !tk.isSpace {
				commonNonSpace += sz
			}
		}
	}
	totalBytes := len(oldLine) + len(newLine)
	if commonNonSpace == 0 || 2*commonBytes*100 < totalBytes*minIntralineSimilarityPct {
		return nil, nil
	}

	oldChanged = collectChangedSpans(ta, matchA)
	newChanged = collectChangedSpans(tb, matchB)
	if len(oldChanged) == 0 && len(newChanged) == 0 {
		return nil, nil
	}
	return oldChanged, newChanged
}

func collectChangedSpans(toks []wordTok, matched []bool) []byteSpan {
	spans := make([]byteSpan, 0, 4)
	for i, tk := range toks {
		if matched[i] {
			continue
		}
		if n := len(spans); n > 0 && spans[n-1].end == tk.start {
			spans[n-1].end = tk.end
		} else {
			spans = append(spans, byteSpan{start: tk.start, end: tk.end})
		}
	}
	return spans
}

// diffTokenStyle maps a lexical token inside a diff line onto the Theme
// palette. Context lines use full syntax styling; added and removed lines keep
// th.Success / th.Danger on identifiers, punctuation, and spaces so diff
// polarity remains clear across wrapped continuation rows while keywords,
// strings, numbers, keys, and comments preserve syntax distinctions.
func diffTokenStyle(tk tokenKind, diffKind byte, th Theme, bg render.Color) render.Style {
	code := codeTokenStyle(tk, th)
	code.Bg = bg
	if diffKind == ' ' {
		return code
	}
	lineFg := th.Success
	if diffKind == '-' {
		lineFg = th.Danger
	}
	if th.monochrome() {
		return code
	}
	switch tk {
	case tokKeyword:
		return render.Style{Fg: th.Info, Bg: bg, Attrs: render.Bold}
	case tokKey:
		return render.Style{Fg: th.Info, Bg: bg}
	case tokString:
		return render.Style{Fg: th.FgMuted, Bg: bg}
	case tokNumber:
		return render.Style{Fg: th.Accent, Bg: bg}
	case tokComment:
		return render.Style{Fg: th.FgSubtle, Bg: bg, Attrs: render.Italic}
	default:
		return render.Style{Fg: lineFg, Bg: bg}
	}
}

// intralineEmphasisStyle overlays emphasis on a changed intraline token span
// while preserving its foreground color and staying legible on 16-color and
// NoColor terminals without introducing non-neutral background hues.
func intralineEmphasisStyle(base render.Style, diffKind byte, th Theme) render.Style {
	_ = diffKind
	if th.reducedPalette() {
		return base.With(render.Reverse | render.Bold)
	}
	base.Bg = th.BgOverlay
	base.Attrs |= render.Bold | render.Underline
	return base
}

// renderDiffCodeLine lexes raw using lang and *st, applies diff-aware syntax
// styling, and overlays intraline emphasis on any changed byte spans before
// wrapping so emphasis persists across soft-wrapped continuation rows.
func renderDiffCodeLine(raw string, lang string, diffKind byte, st *lexState, changed []byteSpan, th Theme, bg render.Color) render.Line {
	if raw == "" {
		return nil
	}
	var cur lexState
	if st != nil {
		cur = *st
	}
	toks, next := lexLine(raw, lang, cur)
	if st != nil {
		*st = next
	}

	line := make(render.Line, 0, len(toks)+len(changed))
	ci := 0
	for _, tk := range toks {
		pos := tk.start
		base := diffTokenStyle(tk.kind, diffKind, th, bg)
		for pos < tk.end {
			for ci < len(changed) && changed[ci].end <= pos {
				ci++
			}
			if ci >= len(changed) || changed[ci].start >= tk.end {
				line = line.Append(raw[pos:tk.end], base)
				break
			}
			if pos < changed[ci].start {
				line = line.Append(raw[pos:changed[ci].start], base)
				pos = changed[ci].start
			}
			hiEnd := min(tk.end, changed[ci].end)
			if hiEnd > pos {
				line = line.Append(raw[pos:hiEnd], intralineEmphasisStyle(base, diffKind, th))
				pos = hiEnd
			}
		}
	}
	return line
}
