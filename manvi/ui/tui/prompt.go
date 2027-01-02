package tui

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// maxPasteBytes bounds any single pasted payload so unbounded clipboard contents
// cannot exhaust memory.
const maxPasteBytes = 1 << 20

type undoSnapshot struct {
	runes  []rune
	pastes map[string]string
	images map[string]ImageChip
}

// Prompt is the composer: a text editor with history, word motion, and the
// trigger detection that drives slash-command and file completion.
//
// The buffer is []rune rather than string. Every operation an editor performs —
// cursor motion, backspace, word jumps — is defined in characters, and doing
// them on a string means converting byte offsets to rune offsets at every step,
// which is where editors acquire the bug that Backspace over an accented
// character deletes half of it.
type Prompt struct {
	runes  []rune
	cursor int

	// history is previous submissions, oldest first.
	history []string
	// histIdx walks history; len(history) means "not browsing".
	histIdx int
	// draft holds what was being typed before history browsing started, so
	// walking off the end of history restores it rather than clearing it.
	draft undoSnapshot

	// killRing holds text removed by delete-word / delete-line operations.
	killRing []string
	// undoStack holds previous buffer snapshots for undo.
	undoStack []undoSnapshot
	// pastes tracks the collapsed paste chips of the text being composed, and
	// their original text. It lives for one composition: Clear (and so Submit)
	// empties it, SetValue keeps only what the new text still shows, and every
	// edit first drops the chips the buffer no longer shows, so a deleted chip
	// does not come back when its label is typed by hand and a paste is never
	// expanded into a prompt typed after it was sent.
	pastes map[string]string
	// pasteSeq numbers every chip ever issued by this prompt. It only grows: it
	// survives pruning and Clear, so a label is never issued twice and a label
	// that is in the buffer can only ever stand for the paste it was issued for.
	// Undo can bring back the label of a chip that was dropped (after Clear, a
	// submit, or a later edit); that label is then a dead chip, plain text that
	// submits as itself, and not another paste's text under the first one's name.
	pasteSeq int
	// images tracks removable image attachment chips currently present in the
	// composer buffer, modeled on pastes.
	images   map[string]ImageChip
	imageSeq int
	// Multiline makes Enter insert a newline instead of submitting.
	Multiline bool
	// Placeholder is shown when the buffer is empty.
	Placeholder string
	// view records the last-drawn wrapped line viewport so pointer clicks
	// resolve against the same vertical scroll offset Draw used.
	view viewport
}

// PasteChip describes an active collapsed paste chip currently present in the
// composer buffer.
type PasteChip struct {
	Label     string
	Text      string
	Lines     int
	Chars     int
	Truncated bool
}

// ImageChip describes an active removable image attachment chip currently
// present in the composer buffer.
type ImageChip struct {
	Label     string
	MediaType string
	Width     int
	Height    int
	ByteSize  int
	Source    string
	Data      []byte
}

// Rotating placeholder tips for feature discovery.
var rotatingTips = []string{
	"ask, or / for commands",
	"@ to attach file context",
	"Ctrl+F searches transcript",
	"Ctrl+G opens dashboard",
	"Ctrl+B toggles inspector",
}

// Tip returns a discoverability hint rotating on session activity.
func Tip(index int) string {
	if len(rotatingTips) == 0 {
		return "ask, or / for commands"
	}
	return rotatingTips[(index%len(rotatingTips)+len(rotatingTips))%len(rotatingTips)]
}

// NewPrompt builds an empty composer.
func NewPrompt() *Prompt {
	return &Prompt{Placeholder: "ask, or / for commands"}
}

// Value is the current text, with any collapsed paste chips expanded.
func (p *Prompt) Value() string {
	s, _ := p.expand(string(p.runes))
	return s
}

// expand replaces the paste chips in s with the text they stand for and
// reports whether it replaced any.
//
// It reads s once from left to right and never reads what it has written, so
// the result is one string for one buffer: a pasted block that itself contains
// another chip's text (a copied transcript does) is inserted as it is, not
// expanded again in an order that depended on map iteration. Only chips that
// the text shows are replaced; one that was deleted from the buffer stands for
// nothing. Where two chips could match at one place the longer wins, which
// makes that choice a rule rather than an accident.
func (p *Prompt) sortedChips() []string {
	if len(p.pastes) == 0 {
		return nil
	}
	chips := make([]string, 0, len(p.pastes))
	for chip := range p.pastes {
		chips = append(chips, chip)
	}
	sort.Slice(chips, func(i, j int) bool {
		if len(chips[i]) != len(chips[j]) {
			return len(chips[i]) > len(chips[j])
		}
		return chips[i] < chips[j]
	})
	return chips
}

func (p *Prompt) expand(s string) (string, bool) {
	chips := p.sortedChips()
	if len(chips) == 0 {
		return s, false
	}
	var b strings.Builder
	expanded := false
	for i := 0; i < len(s); {
		if s[i] == '[' {
			if chip := matchChip(s[i:], chips); chip != "" {
				b.WriteString(p.pastes[chip])
				i += len(chip)
				expanded = true
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	if !expanded {
		return s, false
	}
	return b.String(), true
}

// matchChip returns the first of chips that s begins with.
func matchChip(s string, chips []string) string {
	for _, chip := range chips {
		if strings.HasPrefix(s, chip) {
			return chip
		}
	}
	return ""
}

// forgetAbsentPastes drops the chips that text no longer shows, which bounds
// what a composition holds on to and keeps a deleted chip from being expanded
// if the same words are typed later.
func (p *Prompt) forgetAbsentPastes(text string) {
	for chip := range p.pastes {
		if !strings.Contains(text, chip) {
			delete(p.pastes, chip)
		}
	}
	if len(p.pastes) == 0 {
		p.pastes = nil
	}
}

func (p *Prompt) sortedImageChips() []string {
	if len(p.images) == 0 {
		return nil
	}
	chips := make([]string, 0, len(p.images))
	for chip := range p.images {
		chips = append(chips, chip)
	}
	sort.Slice(chips, func(i, j int) bool {
		if len(chips[i]) != len(chips[j]) {
			return len(chips[i]) > len(chips[j])
		}
		return chips[i] < chips[j]
	})
	return chips
}

func (p *Prompt) forgetAbsentImages(text string) {
	if p == nil {
		return
	}
	for chip := range p.images {
		if !strings.Contains(text, chip) {
			delete(p.images, chip)
		}
	}
	if len(p.images) == 0 {
		p.images = nil
	}
}

// InspectImages returns the active image chips currently present in the
// composer buffer, in left-to-right appearance order.
func (p *Prompt) InspectImages() []ImageChip {
	out := []ImageChip{}
	chips := p.sortedImageChips()
	if len(chips) == 0 {
		return out
	}
	s := string(p.runes)
	for i := 0; i < len(s); {
		if s[i] == '[' {
			if chip := matchChip(s[i:], chips); chip != "" {
				out = append(out, p.images[chip])
				i += len(chip)
				continue
			}
		}
		i++
	}
	return out
}

// InsertImage validates att, enforces the 4-image per-turn cap and 8 MiB size
// limit, inserts a removable image chip at the cursor, and returns its label.
func (p *Prompt) InsertImage(att ui.ImageAttachment) (string, error) {
	media, w, h, err := ui.ValidateImageBytes(att.Data)
	if err != nil {
		return "", err
	}
	p.forgetAbsentImages(string(p.runes))
	if len(p.images) >= ui.MaxImagesPerTurn {
		return "", fmt.Errorf("at most %d images per turn", ui.MaxImagesPerTurn)
	}
	if p.images == nil {
		p.images = make(map[string]ImageChip)
	}
	if w > 0 {
		att.Width = w
	}
	if h > 0 {
		att.Height = h
	}
	att.MediaType = media
	att.ByteSize = len(att.Data)

	p.imageSeq++
	name := filepath.Base(att.Source)
	if name == "" || name == "." || name == "/" {
		name = "clipboard." + strings.ToLower(ui.ShortMediaType(media))
	}
	label := fmt.Sprintf("[image: %s #%d]", name, p.imageSeq)

	// Add a separating space if needed so adjacent chips stay readable.
	insert := label + " "
	if p.cursor > 0 && !unicode.IsSpace(p.runes[p.cursor-1]) {
		insert = " " + insert
	}
	p.InsertString(insert)
	p.images[label] = ImageChip{
		Label:     label,
		MediaType: media,
		Width:     att.Width,
		Height:    att.Height,
		ByteSize:  att.ByteSize,
		Source:    att.Source,
		Data:      att.Data,
	}
	return label, nil
}

// RemoveImage removes an active image chip from the buffer by label.
func (p *Prompt) RemoveImage(label string) bool {
	if _, ok := p.images[label]; !ok {
		return false
	}
	s := string(p.runes)
	idx := strings.Index(s, label)
	if idx < 0 {
		delete(p.images, label)
		return false
	}
	p.saveUndo()
	updated := strings.Replace(s, label, "", 1)
	p.runes = []rune(updated)
	if p.cursor > len(p.runes) {
		p.cursor = len(p.runes)
	}
	delete(p.images, label)
	if len(p.images) == 0 {
		p.images = nil
	}
	return true
}

// stripImageChips removes active image chip labels from s and collects their
// llm.ImageBlock payloads in left-to-right appearance order.
func (p *Prompt) stripImageChips(s string) (string, []llm.ImageBlock) {
	chips := p.sortedImageChips()
	if len(chips) == 0 {
		return s, nil
	}
	var b strings.Builder
	var blocks []llm.ImageBlock
	for i := 0; i < len(s); {
		if s[i] == '[' {
			if chip := matchChip(s[i:], chips); chip != "" {
				ic := p.images[chip]
				blocks = append(blocks, llm.ImageBlock{
					MediaType: ic.MediaType,
					Data:      ic.Data,
				})
				i += len(chip)
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return strings.TrimSpace(b.String()), blocks
}

// RawValue returns the literal runes in the buffer without expanding paste chips.
func (p *Prompt) RawValue() string { return string(p.runes) }

// InspectPastes returns the active collapsed paste chips currently present in
// the composer buffer, in left-to-right appearance order.
func (p *Prompt) InspectPastes() []PasteChip {
	out := []PasteChip{}
	chips := p.sortedChips()
	if len(chips) == 0 {
		return out
	}
	s := string(p.runes)
	for i := 0; i < len(s); {
		if s[i] == '[' {
			if chip := matchChip(s[i:], chips); chip != "" {
				text := p.pastes[chip]
				out = append(out, PasteChip{
					Label:     chip,
					Text:      text,
					Lines:     strings.Count(text, "\n") + 1,
					Chars:     len(text),
					Truncated: strings.Contains(chip, "· truncated to 1 MiB"),
				})
				i += len(chip)
				continue
			}
		}
		i++
	}
	return out
}

// expandConsecutivePaste replaces a collapsed chip immediately before the
// cursor with its raw inline text when the exact same payload (>200 chars) is
// pasted a second time consecutively.
func (p *Prompt) expandConsecutivePaste(s string) bool {
	if len(p.pastes) == 0 {
		return false
	}
	before := string(p.runes[:p.cursor])
	for _, chip := range p.sortedChips() {
		if p.pastes[chip] != s || !strings.HasSuffix(before, chip) {
			continue
		}
		chipLen := len([]rune(chip))
		start := p.cursor - chipLen
		p.saveUndo()
		rs := []rune(s)
		tail := append([]rune(nil), p.runes[p.cursor:]...)
		p.runes = append(append(p.runes[:start], rs...), tail...)
		p.cursor = start + len(rs)
		delete(p.pastes, chip)
		if len(p.pastes) == 0 {
			p.pastes = nil
		}
		return true
	}
	return false
}

// sanitizeInputText normalizes CRLF/CR line endings to LF, strips C0/DEL/C1
// control characters (preserving \n and \t), and when maxBytes > 0 caps the
// payload on a UTF-8 rune boundary, reporting whether truncation occurred.
func sanitizeInputText(s string, maxBytes int) (string, bool) {
	truncated := false
	if maxBytes > 0 && len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
		truncated = true
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			if i < len(s) && s[i] == '\n' {
				i++
			}
			b.WriteByte('\n')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			// Strip C0, DEL, and C1 control characters.
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), truncated
}

// sanitizePasteText normalizes CRLF/CR line endings to LF, strips C0/DEL/C1
// control characters (preserving \n and \t), and caps the payload to
// maxPasteBytes, reporting whether truncation occurred.
func sanitizePasteText(s string) (string, bool) {
	return sanitizeInputText(s, maxPasteBytes)
}

// InsertPaste inserts text, collapsing large pastes (>200 chars) into a compact
// chip. Pasting the exact same large payload consecutively while its chip sits
// immediately before the cursor expands that chip inline for quick editing.
func (p *Prompt) InsertPaste(s string) string {
	s, truncated := sanitizePasteText(s)
	if len(s) <= 200 {
		p.InsertString(s)
		return ""
	}
	p.forgetAbsentPastes(string(p.runes))
	if p.expandConsecutivePaste(s) {
		return ""
	}
	if p.pastes == nil {
		p.pastes = make(map[string]string)
	}
	// Numbered every time, not only on a clash with a live chip: a label that is
	// free now may be one an earlier paste of this prompt held and Undo can
	// bring back.
	p.pasteSeq++
	truncSuffix := ""
	if truncated {
		truncSuffix = " · truncated to 1 MiB"
	}
	var chip string
	if lines := strings.Count(s, "\n") + 1; lines > 1 {
		chip = fmt.Sprintf("[pasted %d lines · %d chars%s #%d]", lines, len(s), truncSuffix, p.pasteSeq)
	} else {
		chip = fmt.Sprintf("[pasted %d chars%s #%d]", len(s), truncSuffix, p.pasteSeq)
	}
	// Inserted before it is registered: the insert's own edit forgets chips the
	// buffer does not show yet, and this one is not in it until the insert.
	p.InsertString(chip)
	p.pastes[chip] = s
	return chip
}

// ExpandPastes expands all collapsed paste chips in the buffer into their raw text.
func (p *Prompt) ExpandPastes() bool {
	s, expanded := p.expand(string(p.runes))
	if !expanded {
		return false
	}
	p.saveUndo()
	p.runes = []rune(s)
	p.cursor = len(p.runes)
	p.pastes = nil
	return true
}

// Empty reports whether anything has been typed.
func (p *Prompt) Empty() bool { return len(p.runes) == 0 }

// SetValue replaces the buffer and puts the cursor at the end.
func (p *Prompt) SetValue(s string) {
	p.saveUndo()
	p.runes = []rune(s)
	p.cursor = len(p.runes)
	if len(p.runes) == 0 {
		p.view.Reset()
	}
	p.forgetAbsentPastes(s)
	p.forgetAbsentImages(s)
}

// Clear empties the buffer and stops history browsing.
func (p *Prompt) Clear() {
	p.saveUndo()
	p.runes = p.runes[:0]
	p.cursor = 0
	p.view.Reset()
	p.histIdx = len(p.history)
	p.draft = undoSnapshot{}
	// A paste belongs to the text it was made into. Keeping it would expand
	// the next prompt that merely mentions the chip's words, which re-sends
	// whatever was pasted, a credential included.
	p.pastes = nil
	p.images = nil
	for i := range p.undoStack {
		p.undoStack[i].pastes = nil
		p.undoStack[i].images = nil
	}
}

func clonePastes(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneImages(src map[string]ImageChip) map[string]ImageChip {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]ImageChip, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (p *Prompt) snapshotState() undoSnapshot {
	// Prune chips absent from the current buffer so deleted chips are never
	// retained in undo or draft snapshots.
	if len(p.pastes) > 0 {
		p.forgetAbsentPastes(string(p.runes))
	}
	if len(p.images) > 0 {
		p.forgetAbsentImages(string(p.runes))
	}
	return undoSnapshot{
		runes:  append([]rune(nil), p.runes...),
		pastes: clonePastes(p.pastes),
		images: cloneImages(p.images),
	}
}

func (p *Prompt) saveUndo() {
	// Every edit starts here, before it changes the buffer, so what this sees
	// is the buffer as the last edit left it: a chip that edit removed is
	// forgotten before anything can retype its label.
	// An empty buffer is the undo target for the first edit, including a whole draft.
	p.undoStack = append(p.undoStack, p.snapshotState())
	if len(p.undoStack) > 50 {
		p.undoStack = p.undoStack[len(p.undoStack)-50:]
	}
}

func (p *Prompt) pushKill(s string) {
	if s == "" {
		return
	}
	p.killRing = append(p.killRing, s)
	if len(p.killRing) > 32 {
		p.killRing = p.killRing[len(p.killRing)-32:]
	}
}

// Undo restores the previous buffer state.
func (p *Prompt) Undo() bool {
	if len(p.undoStack) == 0 {
		return false
	}
	prev := p.undoStack[len(p.undoStack)-1]
	p.undoStack = p.undoStack[:len(p.undoStack)-1]
	p.runes = append([]rune(nil), prev.runes...)
	if len(prev.pastes) > 0 {
		p.pastes = make(map[string]string, len(prev.pastes))
		for k, v := range prev.pastes {
			p.pastes[k] = v
		}
	} else {
		p.pastes = nil
	}
	if len(prev.images) > 0 {
		p.images = make(map[string]ImageChip, len(prev.images))
		for k, v := range prev.images {
			p.images[k] = v
		}
	} else {
		p.images = nil
	}
	if p.cursor > len(p.runes) {
		p.cursor = len(p.runes)
	}
	if len(p.runes) == 0 {
		p.view.Reset()
	}
	return true
}

// Yank inserts the most recently killed text at the cursor.
func (p *Prompt) Yank() bool {
	if len(p.killRing) == 0 {
		return false
	}
	text := p.killRing[len(p.killRing)-1]
	p.InsertString(text)
	return true
}

// KillRing exposes killed text fragments for testing.
func (p *Prompt) KillRing() []string { return p.killRing }

// Insert adds a rune at the cursor.
func (p *Prompt) Insert(r rune) {
	p.saveUndo()
	p.runes = append(p.runes, 0)
	copy(p.runes[p.cursor+1:], p.runes[p.cursor:])
	p.runes[p.cursor] = r
	p.cursor++
}

// InsertString adds text at the cursor, which is how a paste lands.
func (p *Prompt) InsertString(s string) {
	if s == "" {
		return
	}
	p.saveUndo()
	rs := []rune(s)
	p.runes = append(p.runes, rs...)
	copy(p.runes[p.cursor+len(rs):], p.runes[p.cursor:len(p.runes)-len(rs)])
	copy(p.runes[p.cursor:], rs)
	p.cursor += len(rs)
}

// Backspace deletes the rune before the cursor.
func (p *Prompt) Backspace() {
	if p.cursor == 0 {
		return
	}
	p.saveUndo()
	p.runes = append(p.runes[:p.cursor-1], p.runes[p.cursor:]...)
	p.cursor--
}

// Delete removes the rune at the cursor.
func (p *Prompt) Delete() {
	if p.cursor >= len(p.runes) {
		return
	}
	p.saveUndo()
	p.runes = append(p.runes[:p.cursor], p.runes[p.cursor+1:]...)
}

// DeleteWord removes the word before the cursor — Ctrl+W.
func (p *Prompt) DeleteWord() {
	start := p.wordStart()
	if start == p.cursor {
		return
	}
	p.saveUndo()
	p.pushKill(string(p.runes[start:p.cursor]))
	p.runes = append(p.runes[:start], p.runes[p.cursor:]...)
	p.cursor = start
}

// DeleteToStart removes everything before the cursor on this line — Ctrl+U.
func (p *Prompt) DeleteToStart() {
	start := p.lineStart()
	if start == p.cursor {
		return
	}
	p.saveUndo()
	p.pushKill(string(p.runes[start:p.cursor]))
	p.runes = append(p.runes[:start], p.runes[p.cursor:]...)
	p.cursor = start
}

// DeleteToEnd removes everything after the cursor on this line — Ctrl+K.
func (p *Prompt) DeleteToEnd() {
	end := p.lineEnd()
	if end == p.cursor {
		return
	}
	p.saveUndo()
	p.pushKill(string(p.runes[p.cursor:end]))
	p.runes = append(p.runes[:p.cursor], p.runes[end:]...)
}

// MoveLeft steps back one rune.
func (p *Prompt) MoveLeft() {
	if p.cursor > 0 {
		p.cursor--
	}
}

// SetCursor places the caret at a buffer index, clamped. Clicking in the
// composer lands here; it also ends history browsing, exactly as typing
// would, because a caret that moved under the pointer is no longer a draft
// being browsed.
func (p *Prompt) SetCursor(i int) {
	if i < 0 {
		i = 0
	}
	if i > len(p.runes) {
		i = len(p.runes)
	}
	p.cursor = i
	p.histIdx = len(p.history)
}

// ResetViewport clears the last-drawn viewport geometry.
func (p *Prompt) ResetViewport() {
	p.view.Reset()
}

// IndexAtPoint maps a screen point within the last-drawn prompt viewport back
// to a buffer index, accounting for vertical scroll offset. It returns false
// when the point falls outside the last-drawn viewport.
func (p *Prompt) IndexAtPoint(x, y int) (int, bool) {
	rect := p.view.Rect()
	if rect.Empty() || !rect.Contains(x, y) {
		return -1, false
	}
	row := p.view.HitTest(x, y)
	if row < 0 {
		return len(p.runes), true
	}
	return p.IndexAt(rect.W, row, x-rect.X), true
}

// IndexAt maps a (row, col) in the wrapped layout back to a buffer index —
// the inverse of layout, so a click in the composer puts the caret where it
// landed rather than at the nearest end.
//
// A click past a line's end lands at that line's end rather than wrapping to
// the next row's start: that is where the pointer is, and a caret that jumps
// to a different visual row than the one clicked reads as a miss.
func (p *Prompt) IndexAt(width, row, col int) int {
	if width < 1 {
		width = 1
	}
	if row < 0 || col < 0 {
		return 0
	}
	r, c, prev := 0, 0, 0
	rest := string(p.runes)
	for i := 0; ; {
		// The caret sits before the cluster at rune i, at column c of row r.
		if r == row && c >= col {
			return i
		}
		if rest == "" {
			break
		}
		var cluster string
		cluster, rest = render.NextGrapheme(rest)
		n := utf8.RuneCountInString(cluster)
		if strings.HasSuffix(cluster, "\n") {
			if r == row {
				return i
			}
			r++
			c = 0
			prev, i = i, i+n
			continue
		}
		w := render.StringWidth(cluster)
		if c+w > width {
			if r == row {
				// This cluster belongs to the next row. Keep a click
				// in the spare cell before a wide one on this row.
				return prev
			}
			r++
			c = 0
			// The wrapped cluster opens the next row: column 0 of that
			// row is before it, so a click there lands on it, not past it.
			if r == row && c >= col {
				return i
			}
		}
		c += w
		prev, i = i, i+n
	}
	return len(p.runes)
}

// Autosuggestion returns the ghost text matching history for the current prefix.
func (p *Prompt) Autosuggestion() string {
	if len(p.runes) == 0 || p.histIdx < len(p.history) {
		return ""
	}
	cur := string(p.runes)
	for i := len(p.history) - 1; i >= 0; i-- {
		h := p.history[i]
		if strings.HasPrefix(h, cur) && len(h) > len(cur) {
			return h[len(cur):]
		}
	}
	return ""
}

// AcceptAutosuggestion accepts any visible history suggestion.
func (p *Prompt) AcceptAutosuggestion() bool {
	sug := p.Autosuggestion()
	if sug == "" {
		return false
	}
	p.InsertString(sug)
	return true
}

// MoveRight steps forward one rune, or accepts ghost autosuggestion at line end.
func (p *Prompt) MoveRight() {
	if p.cursor < len(p.runes) {
		p.cursor++
	} else if p.cursor == len(p.runes) {
		p.AcceptAutosuggestion()
	}
}

// MoveWordLeft jumps to the start of the previous word.
func (p *Prompt) MoveWordLeft() { p.cursor = p.wordStart() }

// MoveWordRight jumps past the end of the next word.
func (p *Prompt) MoveWordRight() {
	i := p.cursor
	for i < len(p.runes) && isWordBoundary(p.runes[i]) {
		i++
	}
	for i < len(p.runes) && !isWordBoundary(p.runes[i]) {
		i++
	}
	p.cursor = i
}

// MoveHome goes to the start of the current line.
func (p *Prompt) MoveHome() { p.cursor = p.lineStart() }

// MoveEnd goes to the end of the current line, or accepts autosuggestion at line end.
func (p *Prompt) MoveEnd() {
	if p.cursor == p.lineEnd() && p.cursor == len(p.runes) && p.Autosuggestion() != "" {
		p.AcceptAutosuggestion()
		return
	}
	p.cursor = p.lineEnd()
}

// MoveStart goes to the start of the whole buffer.
func (p *Prompt) MoveStart() { p.cursor = 0 }

// MoveBufferEnd goes to the end of the whole buffer.
func (p *Prompt) MoveBufferEnd() { p.cursor = len(p.runes) }

// MoveLine follows visual rows, including soft wraps. Before the first
// paint only explicit line breaks are known. History owns the outer edges.
func (p *Prompt) MoveLine(delta int) bool {
	if delta == 0 || p.Empty() {
		return false
	}
	width := p.view.Rect().W
	if width < 1 {
		width = len(p.runes)*2 + 1
	}
	lines, row, col := p.layout(width)
	target := row + delta
	if target < 0 || target >= len(lines) {
		return false
	}
	p.cursor = p.IndexAt(width, target, col)
	return true
}

func (p *Prompt) wordStart() int {
	i := p.cursor
	for i > 0 && isWordBoundary(p.runes[i-1]) {
		i--
	}
	for i > 0 && !isWordBoundary(p.runes[i-1]) {
		i--
	}
	return i
}

func (p *Prompt) lineStart() int {
	for i := p.cursor - 1; i >= 0; i-- {
		if p.runes[i] == '\n' {
			return i + 1
		}
	}
	return 0
}

func (p *Prompt) lineEnd() int {
	for i := p.cursor; i < len(p.runes); i++ {
		if p.runes[i] == '\n' {
			return i
		}
	}
	return len(p.runes)
}

func isWordBoundary(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("/\\.,;:()[]{}\"'`", r)
}

// Submit records the text in history and clears the buffer.
func (p *Prompt) Submit() string {
	text, _ := p.SubmitContent()
	return text
}

// SubmitContent extracts the prompt text (with paste chips expanded and image
// chips stripped) alongside all active image attachments in appearance order,
// records non-empty text in history, and clears the buffer.
func (p *Prompt) SubmitContent() (string, []llm.ImageBlock) {
	raw := string(p.runes)
	p.forgetAbsentPastes(raw)
	p.forgetAbsentImages(raw)
	stripped, images := p.stripImageChips(raw)
	expanded, _ := p.expand(stripped)
	text := strings.TrimRight(expanded, " \t\n")
	if text == "" && len(images) == 0 {
		p.Clear()
		return "", nil
	}
	if text != "" && (len(p.history) == 0 || p.history[len(p.history)-1] != text) {
		p.history = append(p.history, text)
	}
	p.Clear()
	return text, images
}

// RemoveTrigger deletes an active completion trigger (e.g. "@foo") so it can
// be replaced by an image chip.
func (p *Prompt) RemoveTrigger(t Trigger) {
	if t.Kind == 0 || t.Start < 0 || t.Start > len(p.runes) {
		return
	}
	end := t.Start + 1 + len([]rune(t.Query))
	if end > len(p.runes) {
		end = len(p.runes)
	}
	p.saveUndo()
	p.runes = append(p.runes[:t.Start], p.runes[end:]...)
	p.cursor = t.Start
}

// HistoryPrev walks backward through submissions.
func (p *Prompt) HistoryPrev() bool {
	if len(p.history) == 0 || p.histIdx == 0 {
		return false
	}
	if p.histIdx == len(p.history) {
		p.draft = p.snapshotState()
	}
	p.histIdx--
	p.SetValue(p.history[p.histIdx])
	p.pastes = nil
	p.images = nil
	return true
}

// HistoryNext walks forward, restoring the draft at the end.
func (p *Prompt) HistoryNext() bool {
	if p.histIdx >= len(p.history) {
		return false
	}
	p.histIdx++
	if p.histIdx == len(p.history) {
		p.restoreDraft()
		return true
	}
	p.SetValue(p.history[p.histIdx])
	p.pastes = nil
	p.images = nil
	return true
}

func (p *Prompt) restoreDraft() {
	p.saveUndo()
	p.runes = append([]rune(nil), p.draft.runes...)
	p.pastes = clonePastes(p.draft.pastes)
	p.images = cloneImages(p.draft.images)
	p.draft = undoSnapshot{}
	p.cursor = len(p.runes)
	if len(p.runes) == 0 {
		p.view.Reset()
	}
}

// History exposes the recorded submissions for the history panel.
func (p *Prompt) History() []string { return p.history }

// triggerFileArg is the internal Trigger.Kind for /view and /open file-path
// argument completion, which replaces the path token without a leading sigil.
const triggerFileArg rune = 'F'

// Trigger describes an in-progress completion.
type Trigger struct {
	// Kind is '/' for a slash command or '@' for a file reference; zero for none.
	Kind rune
	// Query is the text typed after the trigger.
	Query string
	// Start is the rune offset of the trigger character.
	Start int
}

// ActiveTrigger reports whether the cursor sits inside a completion context.
//
// A slash command only counts at the very start of the buffer. Anywhere else a
// slash is a path separator, and popping a command menu in the middle of
// "src/main.go" is the behaviour that makes completion feel hostile.
func (p *Prompt) ActiveTrigger() Trigger {
	if p.cursor <= 0 || p.cursor > len(p.runes) {
		return Trigger{}
	}
	if len(p.runes) > 0 && p.runes[0] == '/' {
		upto := string(p.runes[1:p.cursor])
		if !strings.ContainsAny(upto, " \n") {
			return Trigger{Kind: '/', Query: upto, Start: 0}
		}
		if cmd, rest, ok := strings.Cut(upto, " "); ok && (cmd == "view" || cmd == "open") {
			if !strings.ContainsAny(rest, " \n:") {
				return Trigger{Kind: triggerFileArg, Query: rest, Start: 1 + len([]rune(cmd)) + 1}
			}
		}
	}
	for i := p.cursor - 1; i >= 0; i-- {
		r := p.runes[i]
		if r == '@' {
			// The trigger must begin a word, or an email address opens a file
			// picker on every keystroke.
			if i == 0 || unicode.IsSpace(p.runes[i-1]) {
				return Trigger{Kind: '@', Query: string(p.runes[i+1 : p.cursor]), Start: i}
			}
			return Trigger{}
		}
		if unicode.IsSpace(r) {
			return Trigger{}
		}
	}
	return Trigger{}
}

// ApplyCompletion replaces the active trigger's text with the chosen value.
// wordFrom is the text from start to the next space or the end.
func (p *Prompt) wordFrom(start int) string {
	if start < 0 || start > len(p.runes) {
		return ""
	}
	end := start
	for end < len(p.runes) && !unicode.IsSpace(p.runes[end]) {
		end++
	}
	return string(p.runes[start:end])
}

func (p *Prompt) ApplyCompletion(t Trigger, value string) {
	if t.Kind == 0 {
		return
	}
	head := append([]rune(nil), p.runes[:t.Start]...)
	// The rest of the word the caret is inside is part of what is completed:
	// "/pu|ll" completes to "/pull", not "/pull ll".
	end := p.cursor
	for end < len(p.runes) && !unicode.IsSpace(p.runes[end]) {
		end++
	}
	tail := append([]rune(nil), p.runes[end:]...)
	if len(tail) > 0 && tail[0] == ' ' {
		// The completion supplies its own trailing space; a line break stays.
		tail = tail[1:]
	}
	prefix := string(t.Kind)
	if t.Kind == triggerFileArg {
		prefix = ""
	}
	inserted := []rune(prefix + value + " ")
	p.runes = append(append(head, inserted...), tail...)
	p.cursor = t.Start + len(inserted)
}

// layout wraps the buffer to a width and reports where the cursor lands.
func (p *Prompt) layout(width int) (lines []string, curRow, curCol int) {
	if width < 1 {
		width = 1
	}
	row, col := 0, 0
	var cur strings.Builder
	flush := func() {
		lines = append(lines, cur.String())
		cur.Reset()
	}
	rest := string(p.runes)
	for i := 0; rest != ""; {
		var cluster string
		cluster, rest = render.NextGrapheme(rest)
		start := i
		i += utf8.RuneCountInString(cluster)
		// A caret inside a cluster is drawn at the cluster's cell.
		atCursor := p.cursor >= start && p.cursor < i
		if strings.HasSuffix(cluster, "\n") {
			if atCursor {
				curRow, curCol = row, col
			}
			flush()
			row++
			col = 0
			continue
		}
		w := render.StringWidth(cluster)
		if col+w > width {
			flush()
			row++
			col = 0
		}
		if atCursor {
			curRow, curCol = row, col
		}
		cur.WriteString(cluster)
		col += w
	}
	// A full final row needs a real insertion cell beyond its last rune.
	if col == width {
		flush()
		row++
		col = 0
	}
	if p.cursor >= len(p.runes) {
		curRow, curCol = row, col
	}
	flush()
	return lines, curRow, curCol
}

// Height is how many rows the buffer needs at a width, bounded by max.
func (p *Prompt) Height(width, max int) int {
	lines, _, _ := p.layout(width)
	h := len(lines)
	if h < 1 {
		h = 1
	}
	if h > max {
		h = max
	}
	return h
}

// Draw paints the composer and returns where the caret belongs.
func (p *Prompt) Draw(b *render.Buffer, r render.Rect, th Theme, focused bool) render.Rect {
	p.view.Reset()
	if r.Empty() {
		return render.Rect{}
	}
	b.Fill(r, ' ', th.Base())

	if len(p.runes) == 0 {
		p.view.Update(r, 1, 1, 0)
		st := th.Subtle()
		b.SetStringClipped(r.X, r.Y, p.Placeholder, r.W, st)
		if !focused {
			return render.Rect{}
		}
		return render.Rect{X: r.X, Y: r.Y, W: 1, H: 1}
	}

	lines, curRow, curCol := p.layout(r.W)
	// The view follows the caret when the buffer is taller than the box.
	top := p.view.Update(r, 1, len(lines), curRow)
	for i := 0; i < r.H && top+i < len(lines); i++ {
		b.SetString(r.X, r.Y+i, lines[top+i], th.Base())
	}
	if focused && p.cursor == len(p.runes) {
		if sug := p.Autosuggestion(); sug != "" && curRow >= top && curRow < top+r.H {
			gy := r.Y + curRow - top
			gx := r.X + curCol
			if gx < r.Right() {
				ghost := render.Styled(sug, th.Subtle())
				ghost.Truncate(r.Right()-gx).Draw(b, gx, gy)
			}
		}
	}
	if !focused {
		return render.Rect{}
	}
	y := r.Y + curRow - top
	if y < r.Y {
		y = r.Y
	}
	if y >= r.Bottom() {
		y = r.Bottom() - 1
	}
	x := r.X + curCol
	if x >= r.Right() {
		x = r.Right() - 1
	}
	return render.Rect{X: x, Y: y, W: 1, H: 1}
}
