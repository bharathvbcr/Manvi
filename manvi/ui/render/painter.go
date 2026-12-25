package render

import (
	"bytes"
	"io"
	"strconv"
)

// Cursor is where the caret should sit after a frame, and whether it shows.
type Cursor struct {
	X, Y    int
	Visible bool
}

// Painter turns successive buffers into the escape sequences that get a
// terminal from one to the next.
//
// It owns two buffers: the one the UI draws into, and the one the terminal is
// believed to be showing. Flush compares them, writes the difference, and swaps.
//
// The frame is assembled into memory and written with a single Write. Writing
// incrementally is the standard way to get a TUI that tears: a terminal renders
// whatever has arrived when it next paints, so a frame split across several
// writes can be shown half-updated, and over ssh the halves can be seconds
// apart.
type Painter struct {
	profile Profile
	cur     *Buffer
	prev    *Buffer
	scratch bytes.Buffer

	// full forces the next flush to repaint every cell. Set on construction, on
	// resize, and by Invalidate — the three cases where what the terminal is
	// showing is no longer known.
	full bool

	// style is the SGR state the terminal is believed to be in. Tracking it is
	// what keeps a styled frame from costing an SGR sequence per cell.
	style    Style
	styleSet bool
	// curLink is the active OSC 8 LinkID currently open in the terminal.
	curLink uint16

	// lastCursor is where the caret was left. Together with "no cell changed"
	// it is what lets an idle frame write nothing at all.
	lastCursor Cursor
	// painted records that at least one frame has been written, so the first
	// call cannot be mistaken for an idle one.
	painted bool
	// synchronized wraps non-empty frames in DEC 2026 synchronized output
	// (\x1b[?2026h ... \x1b[?2026l) so terminals that support it avoid tearing.
	synchronized bool

	// graphics selects native inline image emission (Kitty APC or iTerm2 OSC
	// 1337), and activeImages tracks the placements currently believed to be on
	// screen so stale placements are cleared on scroll, resize, redraw, or exit.
	graphics     GraphicsProtocol
	activeImages []ImagePlacement
	// sent holds the images whose pixels a Kitty terminal still has, by ID, with
	// their byte length, so moving one places it again without sending it again.
	// It is emptied wherever KittyClearAll goes out, which frees them.
	sent map[uint32]int
	// covered are the images an iTerm2 terminal already shows and this frame
	// keeps. A cell written there replaces the picture, so none is.
	covered []ImagePlacement
}

// maxKittySent bounds how many images' pixels are left in a Kitty terminal.
const maxKittySent = 8

// SetSynchronized enables or disables DEC 2026 synchronized output wrapping.
func (p *Painter) SetSynchronized(on bool) { p.synchronized = on }

// SetGraphics configures the native terminal graphics protocol and forces a
// repaint so placements match the new protocol.
func (p *Painter) SetGraphics(g GraphicsProtocol) {
	if p.graphics == g {
		return
	}
	p.graphics = g
	p.Invalidate()
}

// Graphics reports the native graphics protocol currently configured.
func (p *Painter) Graphics() GraphicsProtocol { return p.graphics }

// ClearImages emits an immediate cleanup sequence for any active native
// placements and forgets them.
func (p *Painter) ClearImages(out io.Writer) error {
	if len(p.activeImages) == 0 {
		return nil
	}
	p.activeImages = p.activeImages[:0]
	clear(p.sent)
	if p.graphics == GraphicsKitty && out != nil {
		_, err := io.WriteString(out, KittyClearAll)
		return err
	}
	return nil
}

// NewPainter builds a painter for a screen of the given size.
func NewPainter(w, h int, p Profile) *Painter {
	return &Painter{
		profile: p,
		cur:     NewBuffer(w, h),
		prev:    NewBuffer(w, h),
		full:    true,
	}
}

// Buffer is the frame under construction. The UI draws here.
func (p *Painter) Buffer() *Buffer { return p.cur }

// Profile reports the colour profile in use.
func (p *Painter) Profile() Profile { return p.profile }

// SetProfile changes the colour profile and forces a repaint.
func (p *Painter) SetProfile(prof Profile) {
	p.profile = prof
	p.Invalidate()
}

// Size reports the current dimensions.
func (p *Painter) Size() (int, int) { return p.cur.W, p.cur.H }

// Resize reshapes both buffers and forces a full repaint.
func (p *Painter) Resize(w, h int) {
	if w == p.cur.W && h == p.cur.H {
		return
	}
	p.cur.Resize(w, h)
	p.prev.Resize(w, h)
	p.full = true
}

// Invalidate discards the painter's belief about the screen.
//
// Needed whenever something else wrote to the terminal: a Ctrl+L, a resume from
// suspend, a subprocess that took the tty. Without it the diff would skip cells
// that are correct in the model and wrong on screen, and the corruption would
// persist for as long as those cells do not change.
func (p *Painter) Invalidate() {
	p.full = true
	p.styleSet = false
	p.curLink = 0
}

// Flush writes the difference to out and adopts the new frame as current.
func (p *Painter) Flush(out io.Writer, cur Cursor) error {
	p.scratch.Reset()
	b := &p.scratch

	if p.synchronized {
		b.WriteString("\x1b[?2026h")
	}
	// The cursor is hidden for the duration of the paint. Without this it
	// visibly races across the screen following the writes, which on a frame
	// with many small changes looks like flicker.
	b.WriteString("\x1b[?25l")
	prefix := b.Len()
	p.styleSet = false
	p.curLink = 0

	// Determine whether native image placements changed compared to the last
	// flushed frame. Stale placements must be cleared before painting new ones
	// so scroll, resize, and redraw never leave ghost images behind.
	var wantImages []ImagePlacement
	if p.graphics != GraphicsNone && p.profile != NoColor {
		wantImages = p.cur.images
	}
	imagesChanged := p.full || !sameImagePlacements(wantImages, p.activeImages)
	p.covered = nil
	if !imagesChanged && p.graphics == GraphicsITerm2 {
		p.covered = wantImages
	}
	if imagesChanged {
		switch p.graphics {
		case GraphicsKitty:
			if !p.full && p.keepsPixels(wantImages) {
				b.WriteString(kittyClearPlacements)
				break
			}
			clear(p.sent)
			if len(p.activeImages) > 0 || p.full && len(wantImages) > 0 {
				b.WriteString(KittyClearAll)
			}
		case GraphicsITerm2:
			// Dirty every cell previously covered by an iTerm2 image so the
			// cell diff below overwrites stale image cells with current text.
			for _, old := range p.activeImages {
				p.dirtyPrevRect(old.Rect())
			}
		}
	}

	// Position is tracked so a run that continues where the last one ended
	// needs no cursor move. On text-heavy frames most runs do.
	lastX, lastY := -1, -1

	for y := 0; y < p.cur.H; y++ {
		x := 0
		for x < p.cur.W {
			if !p.full && p.same(x, y) {
				x++
				continue
			}
			start := x
			// A continuation cell cannot be addressed on its own — the glyph
			// belongs to the cell on its left, and repainting from here would
			// draw the right half of a character the terminal has no way to
			// render.
			if p.cur.Cell(start, y).IsContinuation() && start > 0 {
				start--
			}

			end := p.runEnd(start, y)

			if p.eraseRest(b, start, y, &lastX, &lastY) {
				x = p.cur.W
				continue
			}

			if lastY != y || lastX != start {
				if p.curLink != 0 {
					b.WriteString("\x1b]8;;\x1b\\")
					p.curLink = 0
				}
				b.WriteString("\x1b[")
				b.WriteString(strconv.Itoa(y + 1))
				b.WriteByte(';')
				b.WriteString(strconv.Itoa(start + 1))
				b.WriteByte('H')
			}

			col := start
			for col <= end && col < p.cur.W {
				cell := p.cur.Cell(col, y)
				if cell.IsContinuation() {
					// Already emitted as the second half of the wide rune to
					// the left; the terminal's cursor has moved over it.
					col++
					continue
				}
				p.applyLink(b, cell.LinkID)
				p.applyStyle(b, cell.Style)
				if cell.R == 0 {
					b.WriteByte(' ')
				} else {
					b.WriteRune(cell.R)
				}
				b.WriteString(cell.Comb)
				p.prev.storeCell(col, y, cell)
				w := 1
				if col+1 < p.cur.W && p.cur.Cell(col+1, y).IsContinuation() {
					w = 2
					p.prev.storeCell(col+1, y, p.cur.Cell(col+1, y))
				}
				col += w
			}
			lastX, lastY = col, y
			x = col
		}
	}

	// Any open OSC 8 hyperlink must be closed before the final SGR reset so
	// trailing output never inherits a clickable link and frames still end with
	// "\x1b[0m" when styled.
	if p.curLink != 0 {
		b.WriteString("\x1b]8;;\x1b\\")
		p.curLink = 0
	}
	// The style is reset at the end of every frame. Leaving the terminal in a
	// coloured state means anything else that writes — a panic trace, a shell
	// prompt after a crash — inherits it.
	if p.styleSet {
		b.WriteString("\x1b[0m")
		p.styleSet = false
	}

	// Emit native inline image placements after cell updates and SGR reset so
	// graphics sit cleanly on their reserved rectangles without inheriting SGR.
	if imagesChanged && len(wantImages) > 0 {
		for i, img := range wantImages {
			var seq string
			switch p.graphics {
			case GraphicsKitty:
				seq = p.placeKitty(img, i+1)
			case GraphicsITerm2:
				seq = EncodeITerm2Image(img)
			}
			if seq == "" {
				continue
			}
			b.WriteString("\x1b[")
			b.WriteString(strconv.Itoa(img.Y + 1))
			b.WriteByte(';')
			b.WriteString(strconv.Itoa(img.X + 1))
			b.WriteByte('H')
			b.WriteString(seq)
		}
	}
	// Measured before the cursor block, which always writes when the caret is
	// visible and would otherwise mask an idle frame.
	changed := b.Len() > prefix

	if cur.Visible {
		b.WriteString("\x1b[")
		b.WriteString(strconv.Itoa(cur.Y + 1))
		b.WriteByte(';')
		b.WriteString(strconv.Itoa(cur.X + 1))
		b.WriteByte('H')
		b.WriteString("\x1b[?25h")
	}

	// An idle frame writes nothing. Emitting even the hide/show pair every tick
	// would put a steady trickle on the wire — which over ssh is the difference
	// between a session that is quiet when nothing happens and one that is not,
	// and which makes the diffing above pointless.
	if p.painted && !p.full && !changed && cur == p.lastCursor {
		return nil
	}
	if p.synchronized {
		b.WriteString("\x1b[?2026l")
	}

	p.prev.links = append(p.prev.links[:0], p.cur.links...)
	p.activeImages = append(p.activeImages[:0], wantImages...)
	p.full = false
	p.painted = true
	p.lastCursor = cur
	if out == nil {
		return nil
	}
	_, err := out.Write(b.Bytes())
	return err
}

// keepsPixels reports whether this frame can take the placements down and leave
// the pixels in the terminal: some picture is still wanted, and what is held
// stays within maxKittySent.
func (p *Painter) keepsPixels(want []ImagePlacement) bool {
	if len(p.activeImages) == 0 || len(want) == 0 {
		return false
	}
	fresh := 0
	for _, img := range want {
		if _, ok := p.sent[img.ID]; !ok {
			fresh++
		}
	}
	return fresh == 0 || len(p.sent)+fresh <= maxKittySent
}

// placeKitty places img at the cursor, as the frame's nth placement, sending
// its pixels only if the terminal does not have them.
func (p *Painter) placeKitty(img ImagePlacement, nth int) string {
	if size, ok := p.sent[img.ID]; ok && size == len(img.Data) {
		return kittyPlace(img, nth)
	}
	seq := EncodeKittyImage(img)
	if seq != "" && img.ID != 0 {
		if p.sent == nil {
			p.sent = map[uint32]int{}
		}
		p.sent[img.ID] = len(img.Data)
	}
	return seq
}

// underImage reports whether a picture that must not be written over covers a
// cell.
func (p *Painter) underImage(x, y int) bool {
	for _, img := range p.covered {
		if img.Rect().Contains(x, y) {
			return true
		}
	}
	return false
}

func sameImagePlacements(a, b []ImagePlacement) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].EqualGeometry(b[i]) {
			return false
		}
	}
	return true
}

func (p *Painter) dirtyPrevRect(r Rect) {
	if p.prev == nil || r.Empty() {
		return
	}
	for y := max(0, r.Y); y < min(p.prev.H, r.Bottom()); y++ {
		for x := max(0, r.X); x < min(p.prev.W, r.Right()); x++ {
			p.prev.storeCell(x, y, Cell{R: -1})
		}
	}
}

// same reports whether a cell is already correct on screen.
func (p *Painter) same(x, y int) bool {
	if p.underImage(x, y) {
		return true
	}
	a, b := p.cur.Cell(x, y), p.prev.Cell(x, y)
	if a.R != b.R || a.Comb != b.Comb || !a.Style.Equal(b.Style) || a.LinkID != b.LinkID {
		return false
	}
	if a.LinkID != 0 && p.cur.LinkURL(a.LinkID) != p.prev.LinkURL(b.LinkID) {
		return false
	}
	return true
}

// runEnd finds the last column worth including in one run starting at start.
//
// Runs absorb short stretches of unchanged cells rather than stopping at the
// first one. A cursor move costs six to ten bytes, so breaking a run to skip
// three identical cells sends more data than repainting them — and each break
// is another chance for the terminal to paint a partial line. A picture ends the
// run: its cells are not to be written at all.
func (p *Painter) runEnd(start, y int) int {
	const gapTolerance = 6
	last := start
	gap := 0
	for x := start; x < p.cur.W && !p.underImage(x, y); x++ {
		if p.full || !p.same(x, y) {
			last = x
			gap = 0
			continue
		}
		gap++
		if gap > gapTolerance {
			break
		}
	}
	return last
}

// eraseRest emits an erase-to-end-of-line when the remainder of the row is
// uniform blanks, and reports whether it did.
//
// This is the difference between a cheap frame and an expensive one on a screen
// with wide empty regions — a scrollback pane on a 200-column terminal is
// mostly trailing blanks, and EL is three bytes against two hundred.
func (p *Painter) eraseRest(b *bytes.Buffer, x, y int, lastX, lastY *int) bool {
	if x >= p.cur.W {
		return false
	}
	want := p.cur.Cell(x, y)
	if want.R != ' ' || want.Comb != "" || want.LinkID != 0 {
		return false
	}
	// EL paints with the current background, so it can only stand in for a run
	// of blanks that all share one style and carry no hyperlink.
	for col := x; col < p.cur.W; col++ {
		c := p.cur.Cell(col, y)
		if c.R != ' ' || c.Comb != "" || !c.Style.Equal(want.Style) || c.LinkID != 0 || p.underImage(col, y) {
			return false
		}
	}
	// Only worth it if enough of the row actually needs repainting.
	const minRun = 8
	if p.cur.W-x < minRun {
		return false
	}
	// Erasing is pointless if the row is already blank there.
	if !p.full {
		identical := true
		for col := x; col < p.cur.W; col++ {
			if !p.same(col, y) {
				identical = false
				break
			}
		}
		if identical {
			return false
		}
	}

	if p.curLink != 0 {
		b.WriteString("\x1b]8;;\x1b\\")
		p.curLink = 0
	}
	if *lastY != y || *lastX != x {
		b.WriteString("\x1b[")
		b.WriteString(strconv.Itoa(y + 1))
		b.WriteByte(';')
		b.WriteString(strconv.Itoa(x + 1))
		b.WriteByte('H')
	}
	p.applyStyle(b, want.Style)
	b.WriteString("\x1b[K")
	for col := x; col < p.cur.W; col++ {
		p.prev.storeCell(col, y, want)
	}
	*lastX, *lastY = x, y
	return true
}

// applyLink emits an OSC 8 open or close sequence when the cell's LinkID changes.
func (p *Painter) applyLink(b *bytes.Buffer, id uint16) {
	if id == p.curLink {
		return
	}
	if id == 0 {
		b.WriteString("\x1b]8;;\x1b\\")
		p.curLink = 0
		return
	}
	url := p.cur.LinkURL(id)
	if url == "" {
		if p.curLink != 0 {
			b.WriteString("\x1b]8;;\x1b\\")
			p.curLink = 0
		}
		return
	}
	b.WriteString("\x1b]8;;")
	b.WriteString(url)
	b.WriteString("\x1b\\")
	p.curLink = id
}

// applyStyle emits an SGR only when the terminal's state differs.
func (p *Painter) applyStyle(b *bytes.Buffer, s Style) {
	if p.styleSet && p.style.Equal(s) {
		return
	}
	b.WriteString(s.sequence(p.profile))
	p.style = s
	p.styleSet = true
}
