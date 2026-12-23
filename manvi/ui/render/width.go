package render

import (
	"unicode"
	"unicode/utf8"
)

// RuneWidth reports how many terminal columns a rune occupies: 0, 1, or 2.
//
// Getting this wrong is not a cosmetic bug. The painter positions text by
// counting columns, so a rune the harness thinks is one column wide and the
// terminal draws as two shifts every cell to its right for the rest of the
// line, and the damage persists until a full repaint. A CJK task title or an
// emoji in a commit message is enough to trigger it.
//
// Three classes:
//
//   - Zero. Combining marks, enclosing marks, and format characters — the
//     accent in "é" when it is written as two runes, the zero-width joiner
//     between emoji. These attach to the preceding cell and consume no column
//     of their own.
//   - Two. East Asian Wide and Fullwidth, and the emoji that terminals render
//     double-width.
//   - One. Everything else.
//
// The zero-width classes come from the standard library's Unicode tables, which
// are versioned with the Go release. The wide table is carried here because the
// standard library does not ship East Asian width data.
func RuneWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case r < 0x20 || (r >= 0x7f && r < 0xa0):
		// Control characters, C0 and C1. Sanitize is what removes these before
		// they reach a buffer, and this answer used to say it "should have" —
		// which was the assumption, not the enforcement. It was false: nothing
		// on the full-screen path called Sanitize, and a zero width here is
		// exactly what routed an ESC into the preceding cell's combining marks,
		// from which the painter reassembled it. Buffer.SetRune now refuses to
		// store a control character at all, so this width is only ever consulted
		// for a rune that is about to be dropped.
		return 0
	case r < 0x300:
		// Latin, Greek, Cyrillic and punctuation: the common case, and worth
		// answering before touching a table.
		return 1
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case inRanges(r, wideRanges[:]):
		return 2
	}
	return 1
}

// StringWidth is the column count of a string, measured by UAX #29 grapheme
// cluster using Unicode 16.0 width tables.
func StringWidth(s string) int {
	w := 0
	runes := 0
	probe := runesMeasured
	for len(s) > 0 {
		if b0 := s[0]; b0 < utf8.RuneSelf && (len(s) == 1 || s[1] < utf8.RuneSelf) {
			if b0 >= 0x20 && b0 != 0x7f {
				w++
			}
			if probe != nil {
				runes++
			}
			s = s[1:]
			continue
		}
		cluster, rest := nextGrapheme(s)
		s = rest
		w += clusterWidth(cluster)
		if probe != nil {
			runes += clusterRuneCount(cluster)
		}
	}
	if probe != nil {
		probe(runes)
	}
	return w
}

// clusterWidth reports the terminal column width (0, 1, or 2) of a single
// UAX #29 extended grapheme cluster.
func clusterWidth(cluster string) int {
	if len(cluster) == 0 {
		return 0
	}
	if len(cluster) == 1 && cluster[0] < utf8.RuneSelf {
		if cluster[0] < 0x20 || cluster[0] == 0x7f {
			return 0
		}
		return 1
	}
	r0, size := utf8.DecodeRuneInString(cluster)
	if size == len(cluster) {
		return RuneWidth(r0)
	}
	return clusterWidthParts(r0, cluster[size:])
}

// clusterWidthParts reports the terminal column width of a multi-rune grapheme
// cluster whose first rune is r0 and whose trailing runes are tail.
func clusterWidthParts(r0 rune, tail string) int {
	if tail == "" {
		return RuneWidth(r0)
	}
	// Regional Indicator flag pair (e.g. U+1F1FA + U+1F1F8).
	if isRegionalIndicator(r0) {
		r1, _ := utf8.DecodeRuneInString(tail)
		if isRegionalIndicator(r1) {
			return 2
		}
		return 1
	}
	// Keycap sequence: [0-9#*] + optional U+FE0F + U+20E3.
	if (r0 >= '0' && r0 <= '9') || r0 == '#' || r0 == '*' {
		for _, r := range tail {
			if r == 0x20E3 {
				return 2
			}
		}
	}
	w := RuneWidth(r0)
	if w == 1 && isExtendedPictographic(r0) {
		vs16 := false
		sawZWJ := false
		for _, r := range tail {
			switch r {
			case 0xFE0F:
				vs16 = true
			case 0xFE0E:
				vs16 = false
			case 0x200D:
				sawZWJ = true
			default:
				if sawZWJ && isExtendedPictographic(r) {
					return 2
				}
			}
		}
		if vs16 {
			return 2
		}
	}
	if w == 0 {
		for _, r := range tail {
			if rw := RuneWidth(r); rw > 0 {
				return rw
			}
		}
	}
	return w
}

func clusterRuneCount(cluster string) int {
	if len(cluster) == 1 && cluster[0] < utf8.RuneSelf {
		return 1
	}
	return utf8.RuneCountInString(cluster)
}

// runesMeasured, when a test sets it, is told how many runes each width
// measurement read (StringWidth, and the prefix hardBreak scans). It exists so
// a test can bound the total work of a wrap by counting it, which a clock
// cannot do on a loaded machine. Production code never sets it.
var runesMeasured func(runes int)

// TruncateWidth cuts s to at most w columns, appending tail if it had to cut.
//
// The cut is by column rather than by rune or byte, because those are the two
// ways this is usually written and both are wrong for the case that matters: a
// status bar holding a path with CJK characters overflows and wraps, which on a
// full-screen TUI scrolls the whole frame by one line.
func TruncateWidth(s string, w int, tail string) string {
	if w <= 0 {
		return ""
	}
	if StringWidth(s) <= w {
		return s
	}
	budget := w - StringWidth(tail)
	if budget < 0 {
		budget = 0
	}
	used := 0
	pos := 0
	for pos < len(s) {
		cluster, _ := nextGrapheme(s[pos:])
		cw := clusterWidth(cluster)
		if used+cw > budget {
			return s[:pos] + tail
		}
		used += cw
		pos += len(cluster)
	}
	return s + tail
}

// PadWidth right-pads s with spaces to exactly w columns, truncating if longer.
func PadWidth(s string, w int) string {
	cw := StringWidth(s)
	if cw > w {
		return TruncateWidth(s, w, "")
	}
	return s + spaces(w-cw)
}

const spaceRun = "                                                                "

func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	if n <= len(spaceRun) {
		return spaceRun[:n]
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = ' '
	}
	return string(b)
}

func inRanges(r rune, ranges [][2]rune) bool {
	lo, hi := 0, len(ranges)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		switch {
		case r < ranges[mid][0]:
			hi = mid - 1
		case r > ranges[mid][1]:
			lo = mid + 1
		default:
			return true
		}
	}
	return false
}
