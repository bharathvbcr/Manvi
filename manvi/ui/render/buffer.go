package render

import (
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Cell is one character position on the screen.
type Cell struct {
	// R is the base rune. A zero R marks the right-hand half of a double-width
	// character: the cell is occupied but nothing is drawn into it, and the
	// painter must not address it as a cursor destination.
	R rune
	// Comb holds combining marks that attach to R — the accent in a decomposed
	// "é", the variation selector and zero-width joiners inside an emoji
	// sequence. Kept as a string because it is empty for essentially every
	// cell, and an empty string costs no allocation, whereas a []rune field
	// would put a slice header in every cell of every frame.
	Comb   string
	Style  Style
	LinkID uint16
}

// MaxCombPerCell is how many combining marks one cell keeps; a mark past it is
// dropped.
//
// Without a bound a run of n marks cost O(n^2), each one copying everything the
// cell already held, so a line of 200,000 of them (a model reply or a tool
// result; Sanitize passes them, and they are zero width, so the line stays one
// row) took 4.6 s to draw, on every frame that showed it. A cell has no use for
// that many: the longest sequences real text needs are a base with a handful of
// stacked marks (Vietnamese, Thai, Hebrew with cantillation, Arabic with its
// vowel signs) and an emoji tag sequence, which is a base and seven tag
// characters. Thirty is the limit the Stream-Safe Text Format (UAX #15,
// section 13) puts on a run of non-starters for the same reason, well above
// what any of those uses, and at it the cost per mark is a constant.
const MaxCombPerCell = 30

// addMark appends a combining mark to the cell unless it already holds
// MaxCombPerCell of them.
func (c *Cell) addMark(r rune) {
	// A mark is at least one byte, so under the cap in bytes is under the cap
	// in marks, and the common case never counts.
	if len(c.Comb) >= MaxCombPerCell && utf8.RuneCountInString(c.Comb) >= MaxCombPerCell {
		return
	}
	c.Comb += string(r)
}

// blank is the cell an erased position holds.
func blank(s Style) Cell { return Cell{R: ' ', Style: s} }

// IsContinuation reports whether this cell is the second half of a wide rune.
func (c Cell) IsContinuation() bool { return c.R == 0 }

// Rect is a region of the screen, in cells.
type Rect struct {
	X, Y, W, H int
}

// Inset shrinks a rect by n on every side, never past empty.
func (r Rect) Inset(n int) Rect {
	out := Rect{X: r.X + n, Y: r.Y + n, W: r.W - 2*n, H: r.H - 2*n}
	if out.W < 0 {
		out.W = 0
	}
	if out.H < 0 {
		out.H = 0
	}
	return out
}

// Pad shrinks a rect by a different amount on each side.
func (r Rect) Pad(top, right, bottom, left int) Rect {
	out := Rect{X: r.X + left, Y: r.Y + top, W: r.W - left - right, H: r.H - top - bottom}
	if out.W < 0 {
		out.W = 0
	}
	if out.H < 0 {
		out.H = 0
	}
	return out
}

// Empty reports whether the rect has no area.
func (r Rect) Empty() bool { return r.W <= 0 || r.H <= 0 }

// Contains reports whether a point falls inside.
func (r Rect) Contains(x, y int) bool {
	return x >= r.X && x < r.X+r.W && y >= r.Y && y < r.Y+r.H
}

// Bottom is one past the last row.
func (r Rect) Bottom() int { return r.Y + r.H }

// Right is one past the last column.
func (r Rect) Right() int { return r.X + r.W }

// SplitTop cuts n rows off the top, returning them and the remainder.
func (r Rect) SplitTop(n int) (Rect, Rect) {
	if n > r.H {
		n = r.H
	}
	if n < 0 {
		n = 0
	}
	return Rect{r.X, r.Y, r.W, n}, Rect{r.X, r.Y + n, r.W, r.H - n}
}

// SplitBottom cuts n rows off the bottom, returning the remainder and them.
func (r Rect) SplitBottom(n int) (Rect, Rect) {
	if n > r.H {
		n = r.H
	}
	if n < 0 {
		n = 0
	}
	return Rect{r.X, r.Y, r.W, r.H - n}, Rect{r.X, r.Y + r.H - n, r.W, n}
}

// SplitLeft cuts n columns off the left, returning them and the remainder.
func (r Rect) SplitLeft(n int) (Rect, Rect) {
	if n > r.W {
		n = r.W
	}
	if n < 0 {
		n = 0
	}
	return Rect{r.X, r.Y, n, r.H}, Rect{r.X + n, r.Y, r.W - n, r.H}
}

// SplitRight cuts n columns off the right, returning the remainder and them.
func (r Rect) SplitRight(n int) (Rect, Rect) {
	if n > r.W {
		n = r.W
	}
	if n < 0 {
		n = 0
	}
	return Rect{r.X, r.Y, r.W - n, r.H}, Rect{r.X + r.W - n, r.Y, n, r.H}
}

// MaxLinksPerFrame caps how many distinct OSC 8 hyperlinks one frame may intern.
const MaxLinksPerFrame = 2048

// Buffer is a grid of cells: one frame's worth of screen.
//
// Every write is clipped to the buffer's bounds rather than panicking. A TUI
// computes coordinates from a terminal size that can change between the layout
// pass and the draw pass, and a renderer that panics on an off-by-one during a
// window resize is a renderer that takes the user's session with it.
type Buffer struct {
	W, H      int
	cells     []Cell
	links     []string
	linkIndex map[string]uint16
	images    []ImagePlacement
}

// NewBuffer allocates a blank buffer.
func NewBuffer(w, h int) *Buffer {
	if w < 0 {
		w = 0
	}
	if h < 0 {
		h = 0
	}
	b := &Buffer{W: w, H: h, cells: make([]Cell, w*h)}
	b.Clear(Plain)
	return b
}

// Bounds is the whole buffer as a rect.
func (b *Buffer) Bounds() Rect { return Rect{0, 0, b.W, b.H} }

// Clone is an independent copy: nothing drawn into either afterwards shows in
// the other, link table and image bytes included.
func (b *Buffer) Clone() *Buffer {
	if b == nil {
		return nil
	}
	out := &Buffer{
		W: b.W, H: b.H,
		cells:     slices.Clone(b.cells),
		links:     slices.Clone(b.links),
		linkIndex: maps.Clone(b.linkIndex),
		images:    slices.Clone(b.images),
	}
	for i := range out.images {
		out.images[i].Data = slices.Clone(out.images[i].Data)
		out.images[i].PNGData = slices.Clone(out.images[i].PNGData)
	}
	return out
}

// Resize reshapes the buffer, discarding contents.
//
// Contents are discarded rather than reflowed because reflowing is a lie: the
// caller is about to redraw from its own model, and preserved cells that the
// new layout does not overwrite would be stale content presented as current.
func (b *Buffer) Resize(w, h int) {
	if w < 0 {
		w = 0
	}
	if h < 0 {
		h = 0
	}
	if b.W == w && b.H == h {
		return
	}
	b.W, b.H = w, h
	if cap(b.cells) >= w*h {
		b.cells = b.cells[:w*h]
	} else {
		b.cells = make([]Cell, w*h)
	}
	b.Clear(Plain)
}

// Clear fills the whole buffer with blanks in the given style and clears the
// per-frame hyperlink table while retaining its backing capacity.
func (b *Buffer) Clear(s Style) {
	c := blank(s)
	for i := range b.cells {
		b.cells[i] = c
	}
	b.links = b.links[:0]
	clear(b.linkIndex)
	b.images = b.images[:0]
}

// ClearImages removes all native image placements queued for the current frame.
func (b *Buffer) ClearImages() {
	b.images = b.images[:0]
}

// AddImage registers a native image placement for the current frame if its
// entire cell rectangle lies within the buffer's bounds. Out-of-bounds or
// empty placements are skipped so native graphics never bleed outside the screen.
func (b *Buffer) AddImage(p ImagePlacement) {
	if p.Cols <= 0 || p.Rows <= 0 || len(p.Data) == 0 {
		return
	}
	if p.X < 0 || p.Y < 0 || p.X+p.Cols > b.W || p.Y+p.Rows > b.H {
		return
	}
	if p.ID == 0 {
		p.ID = ImageContentID(p.Data)
	}
	b.images = append(b.images, p)
}

// Images returns the native image placements queued for the current frame.
func (b *Buffer) Images() []ImagePlacement {
	return b.images
}

// ClearImagesInRect drops any queued native image placement that intersects r
// so modal overlays, approval cards, and notices are never occluded by native
// terminal graphics layers.
func (b *Buffer) ClearImagesInRect(r Rect) {
	if len(b.images) == 0 || r.Empty() {
		return
	}
	kept := b.images[:0]
	for _, img := range b.images {
		if !rectsOverlap(img.Rect(), r) {
			kept = append(kept, img)
		}
	}
	b.images = kept
}

// RegisterLink validates and interns url for the current frame, returning its
// 1-based LinkID, or 0 if url contains control characters, uses a disallowed
// scheme (only file, http, and https are permitted), is empty, or
// MaxLinksPerFrame is reached.
func (b *Buffer) RegisterLink(url string) uint16 {
	if !isPlainLink(url) || !hasAllowedScheme(url) {
		return 0
	}
	if b.linkIndex != nil {
		if id, ok := b.linkIndex[url]; ok {
			return id
		}
	}
	if len(b.links) >= MaxLinksPerFrame {
		return 0
	}
	if b.linkIndex == nil {
		b.linkIndex = make(map[string]uint16, 16)
	}
	b.links = append(b.links, url)
	id := uint16(len(b.links)) // #nosec G115 -- len(b.links) <= MaxLinksPerFrame (2048) after the cap check above, far below MaxUint16
	b.linkIndex[url] = id
	return id
}

// LinkURL resolves a 1-based LinkID registered in the current frame.
func (b *Buffer) LinkURL(id uint16) string {
	if id == 0 || int(id) > len(b.links) {
		return ""
	}
	return b.links[id-1]
}

func hasAllowedScheme(u string) bool {
	return hasPrefixFold(u, "https://") || hasPrefixFold(u, "http://") || hasPrefixFold(u, "file://")
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func isPlainLink(url string) bool {
	if url == "" {
		return false
	}
	for i := 0; i < len(url); i++ {
		c := url[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(url[i:])
			if r == utf8.RuneError || unicode.IsControl(r) || (r >= 0x7f && r <= 0x9f) {
				return false
			}
			i += size - 1
		}
	}
	return true
}

// Cell returns the cell at x,y, or a blank if out of bounds.
func (b *Buffer) Cell(x, y int) Cell {
	if x < 0 || y < 0 || x >= b.W || y >= b.H {
		return blank(Plain)
	}
	return b.cells[y*b.W+x]
}

// SetCell writes one cell, clipped, holding it to the format rule SetRune
// applies: the painter writes a cell's rune and Comb to the tty verbatim, so a
// caller that builds a Cell must not be able to carry what SetRune refuses.
// A base rune that is a control, format or other zero-width rune is stored as a
// space (the column the painter counts for it), and Comb is reduced by
// cleanComb to zero-width marks the format rule allows. The painter's own
// bookkeeping copies cells that SetRune already filtered and uses storeCell.
func (b *Buffer) SetCell(x, y int, c Cell) {
	c = cleanCell(c)
	// A wide rune in the last column would hang half a glyph off the row;
	// SetRune stores a bare space there, and so does SetCell, Comb included.
	if RuneWidth(c.R) == 2 && x+1 >= b.W {
		c = Cell{R: ' ', Style: c.Style}
	}
	b.storeCell(x, y, c)
}

// storeCell writes a cell that is already known to satisfy the format rule.
func (b *Buffer) storeCell(x, y int, c Cell) {
	if x < 0 || y < 0 || x >= b.W || y >= b.H {
		return
	}
	b.cells[y*b.W+x] = c
}

// cleanCell returns c with a control, format or zero-width base rune replaced by a space
// and its Comb reduced to what SetRune would have kept.
func cleanCell(c Cell) Cell {
	// R == 0 is the continuation marker and stays. Any other base that is zero
	// columns wide would be attached to the previous glyph by the terminal while
	// the painter counted a column for it; SetRune would have made it a mark of
	// the left cell or dropped it, and a cell write cannot reach its neighbour,
	// so the faithful equivalent is a space.
	if c.R != 0 && (c.R < 0x20 || unicode.IsControl(c.R) || unicode.Is(unicode.Cf, c.R) || RuneWidth(c.R) == 0) {
		c.R = ' '
	}
	if c.Comb != "" {
		c.Comb = cleanComb(c.R, c.Comb)
	}
	return c
}

// cleanComb keeps the runes of comb that SetRune would have attached to a cell
// whose base is base, in order and up to MaxCombPerCell.
func cleanComb(base rune, comb string) string {
	kept := make([]rune, 0, len(comb))
	for _, r := range comb {
		if len(kept) >= MaxCombPerCell {
			break
		}
		// A mark is zero columns wide: anything with width would shift the
		// columns after it, and a control character is never a mark.
		if r < 0x20 || unicode.IsControl(r) || RuneWidth(r) != 0 {
			continue
		}
		if unicode.Is(unicode.Cf, r) && !formatMarkAllowed(r, base, string(kept)) {
			continue
		}
		kept = append(kept, r)
	}
	return string(kept)
}

// FormatScanner decides, rune by rune and in context, which format runes
// (category Cf) the buffer keeps. Feed it the runes of a string in order and
// Keep answers for each. Every rune that is not a format rune is kept; a Cf rune
// is kept only by the contextual rule in formatMarkAllowed: a joiner after a
// pictograph, a letter or a mark, and a well-formed flag tag sequence. Bidi
// controls and invisible separators are never kept. It is the one owner of that
// decision: StripFormatRunes and ui.Sanitize both read it, so the text layer
// and the buffer cannot disagree about which format runes are drawn. Control
// characters are not its concern. The zero value is ready to use and Keep does
// not allocate.
type FormatScanner struct {
	base      rune
	comb      [4 * MaxCombPerCell]byte
	combBytes int
	combRunes int
}

// Keep reports whether r, the next rune of the text, is kept.
func (s *FormatScanner) Keep(r rune) bool {
	w := RuneWidth(r)
	cf := unicode.Is(unicode.Cf, r)
	switch {
	case w > 0:
		if cf {
			return false
		}
		s.base, s.combBytes, s.combRunes = r, 0, 0
	case cf:
		if s.combRunes >= MaxCombPerCell || !formatMarkAllowed(r, s.base, string(s.comb[:s.combBytes])) {
			return false
		}
		s.combBytes += utf8.EncodeRune(s.comb[s.combBytes:], r)
		s.combRunes++
	case !unicode.IsControl(r) && s.combRunes < MaxCombPerCell:
		s.combBytes += utf8.EncodeRune(s.comb[s.combBytes:], r)
		s.combRunes++
	}
	return true
}

// StripFormatRunes returns s without the format runes (category Cf) that
// Buffer.SetRune would refuse to draw, by the same contextual rule
// (FormatScanner). It is for text that reaches the tty without passing through
// a Buffer, such as a window title.
func StripFormatRunes(s string) string {
	hasCf := false
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) {
			hasCf = true
			break
		}
	}
	if !hasCf {
		return s
	}
	var out strings.Builder
	var scan FormatScanner
	for _, r := range s {
		if scan.Keep(r) {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// SetRune writes a single rune and returns the columns it consumed.
//
// A double-width rune claims the cell to its right as a continuation. Writing
// one in the last column would leave half a glyph hanging off the edge, so it
// is replaced by a space: the terminal's own behaviour there is undefined and
// varies between wrapping, clipping, and corrupting the line.
func (b *Buffer) SetRune(x, y int, r rune, s Style) int {
	return b.SetRuneLinked(x, y, r, s, 0)
}

// SetRuneLinked writes a single rune carrying linkID and returns the columns it consumed.
func (b *Buffer) SetRuneLinked(x, y int, r rune, s Style, linkID uint16) int {
	if y < 0 || y >= b.H || x >= b.W {
		return 0
	}
	w := RuneWidth(r)
	if w == 0 {
		// A control character is zero-width, but it is not a combining mark.
		// Appending it here was how an escape sequence reassembled itself on
		// the far side of the frame: RuneWidth answers 0 for ESC, the run below
		// hung it off the preceding cell's Comb, and the painter writes Comb to
		// the tty verbatim — so "a\x1b[31mX" arrived at the terminal as a
		// working SGR sequence with the buffer none the wiser. Untrusted text is
		// cleaned before it becomes an event, and this is the backstop for the
		// path that forgets: a control character can be dropped here without
		// losing anything, because there is no legitimate producer of one.
		if unicode.IsControl(r) || r < 0x20 {
			return 0
		}
		// A combining mark attaches to the cell on its left. With no cell to
		// its left there is nothing to attach to, and it is dropped rather
		// than promoted to a base character it is not.
		if x-1 >= 0 {
			target := &b.cells[y*b.W+x-1]
			if target.R == 0 {
				// The left cell is the continuation of a wide rune, which
				// the painter skips: a mark kept there is never drawn. It
				// belongs to the wide base one cell further left.
				if x-2 < 0 {
					return 0
				}
				target = &b.cells[y*b.W+x-2]
				if target.R == 0 {
					return 0
				}
			}
			if unicode.Is(unicode.Cf, r) && !formatMarkAllowed(r, target.R, target.Comb) {
				return 0
			}
			target.addMark(r)
		}
		return 0
	}
	// A Cf rune that RuneWidth gives a column (U+00AD soft hyphen is the one
	// below U+0300) is not a mark, but it is the same invisible format rune and
	// would be stored as a base cell. Apply the format rule here too: drop it.
	if unicode.Is(unicode.Cf, r) {
		return 0
	}
	if x < 0 {
		return w
	}
	if w == 2 {
		if x+1 >= b.W {
			b.cells[y*b.W+x] = Cell{R: ' ', Style: s, LinkID: linkID}
			return 1
		}
		b.cells[y*b.W+x] = Cell{R: r, Style: s, LinkID: linkID}
		b.cells[y*b.W+x+1] = Cell{R: 0, Style: s, LinkID: linkID}
		return 2
	}
	b.cells[y*b.W+x] = Cell{R: r, Style: s, LinkID: linkID}
	return 1
}

// formatMarkAllowed reports whether a zero-width format rune (category Cf) may
// attach to a cell whose base rune is base and which already holds comb.
//
// Cf is the category of every bidirectional override and isolate (U+202A-202E,
// U+2066-2069, the LRM/RLM/ALM marks), of the invisible separators (ZWSP,
// word joiner, BOM) and of the tag block. None is control, so the check in
// SetRune does not catch them, and all are zero-width, so they would be stored
// as a combining mark and written to the tty verbatim: a bidi override
// reorders what a reviewer reads (Trojan Source), and the rest carry text that
// nothing displays. ui.Sanitize replaces a bidi rune with a visible marker of
// several columns. A cell cannot grow, and RuneWidth promises callers this rune
// is zero columns wide, so the closest faithful behaviour here is to drop it,
// as SetRune already does for control characters; Sanitize remains the layer
// that shows the reader something was there. Bidi runes are dropped in every
// context.
//
// Three uses are legitimate and kept, each bounded so a cell cannot become a
// carrier for hidden data:
//   - A zero-width joiner after a pictograph builds an emoji sequence.
//   - A joiner (ZWNJ U+200C or ZWJ U+200D) after a letter or combining mark is
//     script shaping: Persian "می‌خواهم", Hindi क्‍ष, Bengali, Sinhala and the
//     Malayalam chillu letters change meaning without it. Dropping it was a
//     regression for those scripts. After a digit, space, punctuation or at the
//     start of a line it joins nothing and is dropped.
//   - Tag characters after the black flag U+1F3F4 spell a subdivision flag: the
//     flag, one to six tag letters, then the cancel tag U+E007F, and nothing
//     after the cancel tag. Anywhere else they are invisible smuggled ASCII.
//
// A cell holds at most ONE joiner of either kind (a run of them joins nothing
// and is hidden payload), and at most one tag sequence.
func formatMarkAllowed(r, base rune, comb string) bool {
	switch {
	case r == 0x200C || r == 0x200D:
		if idx := strings.LastIndexAny(comb, "\u200c\u200d"); idx >= 0 {
			if r != 0x200D {
				return false
			}
			// Inside a single-cell ZWJ emoji cluster (e.g. 👨‍👩‍👧), allow a
			// subsequent ZWJ only if another pictograph appeared after the
			// previous joiner — never consecutive joiners.
			_, jsz := utf8.DecodeRuneInString(comb[idx:])
			for _, c := range comb[idx+jsz:] {
				if isPictographic(c) {
					return true
				}
			}
			return false
		}
		if r == 0x200D && isPictographic(base) {
			return true
		}
		last := base
		if comb != "" {
			last, _ = utf8.DecodeLastRuneInString(comb)
		}
		return isLetterOrMark(base) && isLetterOrMark(last)
	case r >= 0xE0020 && r <= 0xE007F:
		if base != 0x1F3F4 {
			return false
		}
		specs := 0
		for _, c := range comb {
			switch {
			case c == 0xE007F:
				return false // nothing follows the cancel tag
			case c >= 0xE0020 && c <= 0xE007E:
				specs++
			case c != 0xFE0F:
				return false
			}
		}
		if r == 0xE007F {
			return specs >= 1
		}
		return specs < maxFlagTagSpecs
	}
	return false
}

// maxFlagTagSpecs is the most tag letters a subdivision flag carries: an ISO
// 3166-2 code is a two-letter region plus at most four characters.
const maxFlagTagSpecs = 6

func isLetterOrMark(r rune) bool { return unicode.IsLetter(r) || unicode.IsMark(r) }

// isPictographic reports whether r can anchor a zero-width-joiner emoji
// sequence: a symbol or emoji outside the scripts, which excludes letters,
// digits and marks.
func isPictographic(r rune) bool {
	return r >= 0x2190 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !unicode.IsSpace(r)
}

// SetString writes a string left to right and returns the columns consumed.
func (b *Buffer) SetString(x, y int, text string, s Style) int {
	return b.SetStringLinked(x, y, text, s, 0)
}

// SetStringLinked writes a string carrying linkID left to right and returns the columns consumed.
// Each UAX #29 grapheme cluster is stored in one base cell (R plus Comb) with
// a continuation cell at x+1 when the cluster's width is 2.
func (b *Buffer) SetStringLinked(x, y int, text string, s Style, linkID uint16) int {
	if y < 0 || y >= b.H {
		return 0
	}
	used := 0
	for len(text) > 0 {
		// ASCII fast path: single printable ASCII byte followed by ASCII or end.
		if b0 := text[0]; b0 < utf8.RuneSelf && (len(text) == 1 || text[1] < utf8.RuneSelf) {
			text = text[1:]
			if b0 < 0x20 || b0 == 0x7f {
				continue
			}
			if x+used >= b.W {
				break
			}
			if x+used >= 0 {
				b.cells[y*b.W+x+used] = Cell{R: rune(b0), Style: s, LinkID: linkID}
			}
			used++
			continue
		}

		cluster, rest := nextGrapheme(text)
		text = rest

		var base rune
		hasBase := false
		var combBuf [4 * MaxCombPerCell]byte
		combBytes := 0
		combRunes := 0

		for _, r := range cluster {
			if r < 0x20 || unicode.IsControl(r) {
				continue
			}
			if !hasBase {
				if unicode.Is(unicode.Cf, r) || RuneWidth(r) == 0 {
					// Leading combining or format mark with no base in this cluster:
					// delegate to SetRuneLinked so it attaches to the preceding cell
					// if allowed, or is dropped if disallowed.
					b.SetRuneLinked(x+used, y, r, s, linkID)
					continue
				}
				base = r
				hasBase = true
				continue
			}
			if unicode.Is(unicode.Cf, r) {
				if combRunes >= MaxCombPerCell || !formatMarkAllowed(r, base, string(combBuf[:combBytes])) {
					continue
				}
			}
			if combRunes < MaxCombPerCell {
				combBytes += utf8.EncodeRune(combBuf[combBytes:], r)
				combRunes++
			}
		}

		if !hasBase {
			continue
		}
		if x+used >= b.W {
			break
		}

		comb := ""
		if combBytes > 0 {
			comb = string(combBuf[:combBytes])
		}
		w := clusterWidthParts(base, comb)
		if w < 1 {
			w = 1
		}
		if x+used < 0 {
			used += w
			continue
		}
		if w == 2 {
			if x+used+1 >= b.W {
				b.cells[y*b.W+x+used] = Cell{R: ' ', Style: s, LinkID: linkID}
				used++
				break
			}
			b.cells[y*b.W+x+used] = Cell{R: base, Comb: comb, Style: s, LinkID: linkID}
			b.cells[y*b.W+x+used+1] = Cell{R: 0, Style: s, LinkID: linkID}
			used += 2
			continue
		}
		b.cells[y*b.W+x+used] = Cell{R: base, Comb: comb, Style: s, LinkID: linkID}
		used++
	}
	return used
}

// SetStringClipped writes a string bounded to max columns, adding an ellipsis
// when it does not fit.
func (b *Buffer) SetStringClipped(x, y int, text string, max int, s Style) int {
	return b.SetString(x, y, TruncateWidth(text, max, "…"), s)
}

// Fill paints a rect with one rune in one style.
func (b *Buffer) Fill(r Rect, ch rune, s Style) {
	for y := r.Y; y < r.Bottom(); y++ {
		for x := r.X; x < r.Right(); x++ {
			b.SetRune(x, y, ch, s)
		}
	}
}

// FillStyle repaints a rect's background without disturbing its runes.
//
// This is what makes a selected row, a focused pane, or a hovered item possible
// as a post-pass: the content is drawn once by whatever owns it, and the
// highlight is applied over the region afterwards.
func (b *Buffer) FillStyle(r Rect, s Style) {
	for y := r.Y; y < r.Bottom(); y++ {
		if y < 0 || y >= b.H {
			continue
		}
		for x := r.X; x < r.Right(); x++ {
			if x < 0 || x >= b.W {
				continue
			}
			b.cells[y*b.W+x].Style = s
		}
	}
}

// BlendBackground tints a rect's background toward c, leaving foregrounds and
// attributes alone. Used for selection bands that must not destroy the syntax
// or severity colouring underneath them.
func (b *Buffer) BlendBackground(r Rect, c Color, t float64) {
	for y := r.Y; y < r.Bottom(); y++ {
		if y < 0 || y >= b.H {
			continue
		}
		for x := r.X; x < r.Right(); x++ {
			if x < 0 || x >= b.W {
				continue
			}
			cell := &b.cells[y*b.W+x]
			cell.Style.Bg = cell.Style.Bg.Blend(c, t)
		}
	}
}
