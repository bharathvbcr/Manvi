package ui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// CleanText prepares untrusted text for a terminal: credentials removed, then
// control sequences neutralised.
//
// The scrub comes first because Sanitize expands a control character into a
// visible marker, and a credential whose bytes were rewritten no longer matches
// the value the scrubber watches. The carriage returns Sanitize would delete go
// next, with a second scrub: a credential with one inside it matches only once
// that is gone, and other unseen characters in it are still themselves, not yet
// markers. It comes again last, for one that sanitizing itself spelled.
func CleanText(s *credentials.Scrubber, text string) string {
	scrubbed := ScrubText(s, text)
	if strings.Contains(scrubbed, "\r") {
		scrubbed = ScrubText(s, strings.ReplaceAll(scrubbed, "\r", ""))
	}
	clean := Sanitize(scrubbed)
	if clean == scrubbed {
		return clean
	}
	return ScrubText(s, clean)
}

// ScrubText removes the credentials s watches from text a person will read.
//
// It differs from the scrubber's own Clean in two ways. A mark left by an
// earlier pass is not searched, so that text cleaned more than once — a streamed
// reply is, at each piece — does not have its marks wrapped in marks when a
// watched value is a part of one. And a credential with characters inside it
// that draw nothing is found, as it reads as whole.
func ScrubText(s *credentials.Scrubber, text string) string {
	if s == nil || text == "" {
		return text
	}
	text = scrubAroundMarks(s, text)
	seen := dropUnseen(text)
	if seen == text {
		return text
	}
	if clean := scrubAroundMarks(s, seen); clean != seen {
		return clean
	}
	return text
}

func scrubAroundMarks(s *credentials.Scrubber, text string) string {
	if !strings.Contains(text, credentials.Redacted) {
		return s.Clean(text)
	}
	var b strings.Builder
	for i, part := range strings.Split(text, credentials.Redacted) {
		if i > 0 {
			b.WriteString(credentials.Redacted)
		}
		if part == "" {
			continue
		}
		clean := s.Clean(part)
		if clean != part && strings.HasPrefix(clean, credentials.Withheld) {
			// The scrubber vouches for none of it.
			return clean
		}
		b.WriteString(clean)
	}
	return b.String()
}

// ScrubReach is the offset in text from which its last n visible bytes run: as
// far back as a credential of n bytes that ends with text can begin. Characters
// that draw nothing are not counted, up to a bound that keeps the search short.
func ScrubReach(text string, n int) int {
	at, limit := len(text), max(0, len(text)-n-unseenMax)
	for n > 0 && at > limit {
		r, size := utf8.DecodeLastRuneInString(text[:at])
		at -= size
		if !drawsNothing(r) {
			n -= size
		}
	}
	return at
}

// unseenMax is the most bytes of unseen characters ScrubReach looks past.
const unseenMax = 4096

// drawsNothing reports a character that takes no room and leaves no trace: a
// joiner, a variation selector, or another that Unicode says to ignore.
func drawsNothing(r rune) bool {
	return r >= utf8.RuneSelf && unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// dropUnseen is text without the characters that draw nothing between two
// printable ASCII ones, where they have no work to do. Elsewhere they shape a
// script or build an emoji, and stay.
func dropUnseen(text string) string {
	first := strings.IndexFunc(text, drawsNothing)
	if first < 0 {
		return text
	}
	graphic := func(r rune) bool { return r > ' ' && r < 0x7f }
	var b strings.Builder
	prev, _ := utf8.DecodeLastRuneInString(text[:first])
	kept, run := 0, first
	for i, r := range text[first:] {
		if drawsNothing(r) {
			continue
		}
		i += first
		if run < i && graphic(prev) && graphic(r) {
			b.WriteString(text[kept:run])
			kept = i
		}
		prev, run = r, i+utf8.RuneLen(r)
		if r == utf8.RuneError {
			_, size := utf8.DecodeRuneInString(text[i:])
			run = i + size
		}
	}
	if kept == 0 {
		return text
	}
	b.WriteString(text[kept:])
	return b.String()
}
