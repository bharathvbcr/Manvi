package render

import "unicode/utf8"

//go:generate go run gen_unicode.go

// NextGrapheme returns the first UAX #29 extended grapheme cluster in s and
// the remaining suffix without heap allocations.
func NextGrapheme(s string) (cluster, rest string) { return nextGrapheme(s) }

// nextGrapheme returns the first UAX #29 extended grapheme cluster in s and
// the remaining suffix. It performs zero heap allocations and uses a fast path
// for ASCII (< 0x80).
func nextGrapheme(s string) (cluster, rest string) {
	if len(s) == 0 {
		return "", ""
	}

	// ASCII fast path: handles CR+LF (GB3), C0/DEL controls (GB4), and
	// printable ASCII followed by ASCII without UTF-8 decoding or table lookups.
	if b0 := s[0]; b0 < utf8.RuneSelf {
		if b0 == '\r' {
			if len(s) > 1 && s[1] == '\n' {
				return s[:2], s[2:]
			}
			return s[:1], s[1:]
		}
		if b0 < 0x20 || b0 == 0x7f {
			return s[:1], s[1:]
		}
		if len(s) == 1 || s[1] < utf8.RuneSelf {
			return s[:1], s[1:]
		}
	}

	r0, size := utf8.DecodeRuneInString(s)
	pos := size
	prevProp := gcbProperty(r0)

	// GB3: CR × LF; GB4: (Control | CR | LF) ÷
	if prevProp == gcbCR {
		if pos < len(s) && s[pos] == '\n' {
			return s[:pos+1], s[pos+1:]
		}
		return s[:pos], s[pos:]
	}
	if prevProp == gcbLF || prevProp == gcbControl {
		return s[:pos], s[pos:]
	}

	const (
		epNone = 0
		epSeen = 1
		epZWJ  = 2
	)
	epState := epNone
	if isExtendedPictographic(r0) {
		epState = epSeen
	}

	const (
		incbNone      = 0
		incbConsonant = 1
		incbLinker    = 2
	)
	incbState := incbNone
	if isInCBConsonant(r0) {
		incbState = incbConsonant
	}

	riCount := 0
	if prevProp == gcbRegionalIndicator {
		riCount = 1
	}

	for pos < len(s) {
		r, sz := utf8.DecodeRuneInString(s[pos:])
		prop := gcbProperty(r)

		// GB5: ÷ (Control | CR | LF)
		if prop == gcbControl || prop == gcbCR || prop == gcbLF {
			break
		}

		// Determine if a break is forbidden between prev and current rune.
		noBreak := false
		switch {
		// GB6: L × (L | V | LV | LVT)
		case prevProp == gcbL && (prop == gcbL || prop == gcbV || prop == gcbLV || prop == gcbLVT):
			noBreak = true
		// GB7: (LV | V) × (V | T)
		case (prevProp == gcbLV || prevProp == gcbV) && (prop == gcbV || prop == gcbT):
			noBreak = true
		// GB8: (LVT | T) × T
		case (prevProp == gcbLVT || prevProp == gcbT) && prop == gcbT:
			noBreak = true
		// GB9: × (Extend | ZWJ)
		case prop == gcbExtend || prop == gcbZWJ:
			noBreak = true
		// GB9a: × SpacingMark
		case prop == gcbSpacingMark:
			noBreak = true
		// GB9b: Prepend ×
		case prevProp == gcbPrepend:
			noBreak = true
		// GB9c: \p{InCB=Consonant} [\p{InCB=Extend} \p{InCB=Linker}]* \p{InCB=Linker} [\p{InCB=Extend} \p{InCB=Linker}]* × \p{InCB=Consonant}
		case incbState == incbLinker && isInCBConsonant(r):
			noBreak = true
		// GB11: \p{Extended_Pictographic} Extend* ZWJ × \p{Extended_Pictographic}
		case epState == epZWJ && isExtendedPictographic(r):
			noBreak = true
		// GB12, GB13: sot (RI RI)* RI × RI and [^RI] (RI RI)* RI × RI
		case prop == gcbRegionalIndicator && riCount%2 == 1:
			noBreak = true
		}

		if !noBreak {
			break
		}

		pos += sz
		prevProp = prop

		// Update GB11 state.
		if isExtendedPictographic(r) {
			epState = epSeen
		} else if epState == epSeen && prop == gcbExtend {
			// stay in epSeen
		} else if epState == epSeen && prop == gcbZWJ {
			epState = epZWJ
		} else {
			epState = epNone
		}

		// Update GB9c state.
		if isInCBConsonant(r) {
			incbState = incbConsonant
		} else if incbState >= incbConsonant && isInCBLinker(r) {
			incbState = incbLinker
		} else if incbState >= incbConsonant && isInCBExtend(r) {
			// stay in current incbState (incbConsonant or incbLinker)
		} else {
			incbState = incbNone
		}

		// Update GB12/GB13 state.
		if prop == gcbRegionalIndicator {
			riCount++
		} else {
			riCount = 0
		}
	}

	return s[:pos], s[pos:]
}

func gcbProperty(r rune) gcbProp {
	if r < utf8.RuneSelf {
		switch {
		case r == '\r':
			return gcbCR
		case r == '\n':
			return gcbLF
		case r < 0x20 || r == 0x7f:
			return gcbControl
		default:
			return gcbOther
		}
	}
	lo, hi := 0, len(gcbRanges)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		e := gcbRanges[mid]
		switch {
		case r < e.lo:
			hi = mid - 1
		case r > e.hi:
			lo = mid + 1
		default:
			return e.prop
		}
	}
	return gcbOther
}

func isExtendedPictographic(r rune) bool {
	return r >= 0x00A9 && inRanges(r, extendedPictographicRanges[:])
}

func isEmojiPresentation(r rune) bool {
	return r >= 0x231A && inRanges(r, emojiPresentationRanges[:])
}

func isRegionalIndicator(r rune) bool {
	return r >= 0x1F1E6 && r <= 0x1F1FF
}

func isInCBConsonant(r rune) bool {
	return r >= 0x0915 && inRanges(r, incbConsonantRanges[:])
}

func isInCBExtend(r rune) bool {
	return r >= 0x0300 && inRanges(r, incbExtendRanges[:])
}

func isInCBLinker(r rune) bool {
	return r >= 0x094D && inRanges(r, incbLinkerRanges[:])
}
