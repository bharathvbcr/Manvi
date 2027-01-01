package tui

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// fileViewMode tracks whether the modal file viewer has an inline mini-prompt
// open in its footer.
type fileViewMode int

const (
	fileViewNormal fileViewMode = iota
	fileViewSearch
	fileViewJump
)

// fileViewMatch identifies one case-insensitive search match in FileViewState.
type fileViewMatch struct {
	line      int // 0-based line index
	runeStart int // 0-based rune offset in the expanded/sanitized line
	runeEnd   int // exclusive rune offset
}

// FileViewState holds the document and navigation state of OverlayFileView.
type FileViewState struct {
	Path string
	Lang string
	Size int64
	// read is how many bytes of the file are loaded.
	read         int64
	Truncated    bool
	Binary       bool
	IsArtifact   bool
	ArtifactMeta string
	Encoding     string

	// image is a binary file that is a picture. preview holds its rows at the
	// size last drawn, and placed is where this frame puts it natively.
	image   *ui.ImageAttachment
	preview filePreview
	placed  *render.ImagePlacement

	// rawContent is the sanitized text copied by Y (full file copy).
	rawContent string
	// lines holds sanitized, tab-expanded lines for rendering and searching.
	lines []string
	// rawLines holds sanitized lines before tab expansion for single-line copy.
	rawLines []string
	// lineLexStates holds the entry lexState for each line in lines so
	// multiline constructs stay highlighted at any scroll offset.
	lineLexStates []lexState

	// cursor is the 0-based active line index; top is the first visible line;
	// colOffset is the horizontal pan offset in display columns.
	cursor    int
	top       int
	colOffset int
	viewH     int
	viewW     int
	// codeW is the width of the text beside the line numbers, and maxW that of
	// the longest line.
	codeW int
	maxW  int
	// textRect is the screen rectangle of the code cells (excluding gutter and
	// scrollbar) from the last rendered frame.
	textRect render.Rect

	// sel tracks a cell-level mouse drag selection in document (line, col) space.
	sel          TextSelection
	dragX, dragY int

	// mode and input drive the `/` search and `:` jump-to-line mini-prompts.
	mode  fileViewMode
	input *Prompt

	// searchQuery, matches, and matchIdx track the active case-insensitive search.
	searchQuery string
	matches     []fileViewMatch
	matchIdx    int
}

// filePreview is an image file's rows, drawn for one size, theme and terminal.
type filePreview struct {
	w, h     int
	theme    string
	graphics render.GraphicsProtocol
	rows     []render.Line
	span     *entryImageSpan
}

// FileViewOverlay builds a modal file viewer overlay for res positioned at
// startLine (1-based; values <= 1 open at the first line).
//
// The host reads the file, so none of it came in as an event and was cleaned
// there. The credentials secrets watches are taken out here, ahead of anything
// that is drawn, searched or copied.
func FileViewOverlay(res FileReadResult, startLine int, secrets *credentials.Scrubber) *Overlay {
	cleanPath := sanitizeHeaderPath(ui.CleanText(secrets, res.Path))
	if cleanPath == "" {
		cleanPath = "(unnamed)"
	}
	lang := detectFileLang(cleanPath)
	if res.Binary {
		lang = "binary"
	}

	fv := &FileViewState{
		Path:         cleanPath,
		Lang:         lang,
		Size:         res.Size,
		Truncated:    res.Truncated,
		Binary:       res.Binary,
		IsArtifact:   res.IsArtifact,
		ArtifactMeta: sanitizeHeaderPath(ui.CleanText(secrets, res.ArtifactMeta)),
		Encoding:     res.Encoding,
		matchIdx:     -1,
	}

	if res.Binary && len(res.Image) > 0 {
		if media, w, h, err := ui.ValidateImageBytes(res.Image); err == nil {
			fv.image = &ui.ImageAttachment{MediaType: media, Width: w, Height: h, Data: res.Image}
			fv.Lang = strings.ToLower(ui.ShortMediaType(media))
		}
	}

	if !res.Binary {
		// Scrubbed before the line endings change, for a value that holds some,
		// and again by CleanText, for one that only this rewriting made whole.
		clean := strings.ToValidUTF8(ui.ScrubText(secrets, res.Content), "")
		clean = strings.ReplaceAll(clean, "\r\n", "\n")
		clean = strings.ReplaceAll(clean, "\r", "\n")
		clean = ui.CleanText(secrets, clean)
		fv.rawContent = clean
		if fv.read = res.Read; fv.read <= 0 {
			fv.read = int64(len(res.Content))
		}
		if clean == "" {
			fv.lines = nil
			fv.rawLines = nil
		} else {
			parts := strings.Split(clean, "\n")
			// Drop trailing empty line caused by a standard trailing newline.
			if len(parts) > 1 && parts[len(parts)-1] == "" {
				parts = parts[:len(parts)-1]
			}
			fv.rawLines = parts
			fv.lines = make([]string, len(parts))
			for i, l := range parts {
				fv.lines[i] = expandTabs(l)
				fv.maxW = max(fv.maxW, render.StringWidth(fv.lines[i]))
			}
			if spec := langSpecs()[normalizeLang(fv.Lang)]; spec != nil && !spec.isMarkdown {
				fv.lineLexStates = make([]lexState, len(fv.lines))
				var st lexState
				for i, line := range fv.lines {
					fv.lineLexStates[i] = st
					_, st = lexLine(line, fv.Lang, st)
				}
			}
		}
		if startLine > 1 && len(fv.lines) > 0 {
			fv.JumpToLine(startLine)
		}
	}

	title := cleanPath
	if res.IsArtifact {
		title = "artifact: " + cleanPath
	}
	o := &Overlay{
		Kind:     OverlayFileView,
		Title:    title,
		hover:    -1,
		fileView: fv,
	}
	return o
}

// FileView returns the file viewer state when the overlay is OverlayFileView.
func (o *Overlay) FileView() *FileViewState {
	if o == nil || o.Kind != OverlayFileView {
		return nil
	}
	return o.fileView
}

// JumpToLine positions the cursor at the 1-based line number (clamped to valid
// bounds) and centers it in the viewport when possible.
func (fv *FileViewState) JumpToLine(line int) {
	if len(fv.lines) == 0 {
		fv.cursor, fv.top = 0, 0
		return
	}
	idx := line - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(fv.lines) {
		idx = len(fv.lines) - 1
	}
	fv.cursor = idx
	fv.centerCursor()
}

// pastEnd says that a 1-based line is after the last one here, or returns "".
func (fv *FileViewState) pastEnd(line int) string {
	n := len(fv.lines)
	switch {
	case fv.Binary || line <= max(n, 1):
		return ""
	case fv.Truncated:
		return fmt.Sprintf("line %d is past the loaded part of this truncated file — showing line %d", line, n)
	case n == 0:
		return "the file is empty"
	case n == 1:
		return "the file has 1 line — showing it"
	}
	return fmt.Sprintf("the file has %d lines — showing line %d", n, n)
}

func (fv *FileViewState) centerCursor() {
	if len(fv.lines) == 0 {
		fv.top = 0
		return
	}
	h := fv.viewH
	if h <= 0 {
		h = 20
	}
	fv.top = fv.cursor - h/3
	fv.clampScroll()
}

func (fv *FileViewState) ensureCursorVisible() {
	if len(fv.lines) == 0 {
		fv.cursor, fv.top = 0, 0
		return
	}
	if fv.cursor < 0 {
		fv.cursor = 0
	}
	if fv.cursor >= len(fv.lines) {
		fv.cursor = len(fv.lines) - 1
	}
	h := fv.viewH
	if h <= 0 {
		h = 1
	}
	if fv.cursor < fv.top {
		fv.top = fv.cursor
	} else if fv.cursor >= fv.top+h {
		fv.top = fv.cursor - h + 1
	}
	fv.clampScroll()
}

func (fv *FileViewState) clampScroll() {
	if len(fv.lines) == 0 {
		fv.top = 0
		return
	}
	h := fv.viewH
	if h <= 0 {
		h = 1
	}
	maxTop := len(fv.lines) - h
	if maxTop < 0 {
		maxTop = 0
	}
	if fv.top > maxTop {
		fv.top = maxTop
	}
	if fv.top < 0 {
		fv.top = 0
	}
}

// MoveCursor moves the active line by delta and keeps it visible.
func (fv *FileViewState) MoveCursor(delta int) {
	if len(fv.lines) == 0 {
		return
	}
	fv.cursor += delta
	fv.ensureCursorVisible()
}

// PageBy moves the page and the active line together, so the first press scrolls
// too. At either end of the file the line goes on to the last one.
func (fv *FileViewState) PageBy(delta int) {
	fv.top += delta
	fv.clampScroll()
	fv.MoveCursor(delta)
}

// ScrollBy shifts the viewport by delta lines (used by mouse wheel).
func (fv *FileViewState) ScrollBy(delta int) {
	if len(fv.lines) == 0 || delta == 0 {
		return
	}
	fv.top += delta
	fv.clampScroll()
	h := fv.viewH
	if h <= 0 {
		h = 1
	}
	if fv.cursor < fv.top {
		fv.cursor = fv.top
	} else if fv.cursor >= fv.top+h {
		fv.cursor = fv.top + h - 1
	}
	if fv.cursor >= len(fv.lines) {
		fv.cursor = len(fv.lines) - 1
	}
	if fv.cursor < 0 {
		fv.cursor = 0
	}
}

// PageStep returns the full-page line step based on the last rendered height.
func (fv *FileViewState) PageStep() int {
	if fv.viewH > 1 {
		return fv.viewH - 1
	}
	return 16
}

// Pan shifts the horizontal column offset by delta columns, no further than the
// last column of the longest line.
func (fv *FileViewState) Pan(delta int) {
	fv.colOffset = min(fv.colOffset+delta, fv.maxW-1)
	if fv.colOffset < 0 {
		fv.colOffset = 0
	}
}

// BeginSearch opens the `/` incremental search mini-prompt on a new query. The
// last one stands until something is typed.
func (fv *FileViewState) BeginSearch() {
	fv.mode = fileViewSearch
	fv.input = NewPrompt()
	fv.input.Placeholder = "search (case-insensitive)"
}

// BeginJump opens the `:` jump-to-line mini-prompt.
func (fv *FileViewState) BeginJump() {
	fv.mode = fileViewJump
	fv.input = NewPrompt()
	fv.input.Placeholder = "line number"
}

// CancelPrompt exits the active mini-prompt without dismissing the viewer.
func (fv *FileViewState) CancelPrompt() {
	fv.mode = fileViewNormal
	fv.input = nil
}

// UpdateSearch recomputes case-insensitive matches for query and jumps to the
// first match at or after the current cursor line.
func (fv *FileViewState) UpdateSearch(query string) {
	fv.searchQuery = query
	fv.matches = nil
	fv.matchIdx = -1
	if query == "" || len(fv.lines) == 0 {
		return
	}
	lowerQ := strings.ToLower(query)
	qRunes := []rune(lowerQ)
	if len(qRunes) == 0 {
		return
	}
	for lineIdx, line := range fv.lines {
		lowerLine := []rune(strings.ToLower(line))
		for i := 0; i+len(qRunes) <= len(lowerLine); i++ {
			if matchRunesAt(lowerLine, qRunes, i) {
				fv.matches = append(fv.matches, fileViewMatch{
					line:      lineIdx,
					runeStart: i,
					runeEnd:   i + len(qRunes),
				})
				i += len(qRunes) - 1
			}
		}
	}
	if len(fv.matches) == 0 {
		return
	}
	// Pick first match at or after cursor; wrap to 0 if none after cursor.
	fv.matchIdx = 0
	for i, m := range fv.matches {
		if m.line >= fv.cursor {
			fv.matchIdx = i
			break
		}
	}
	fv.showMatch()
}

// showMatch makes the active match's line the current one and pans to it when
// it is off to either side.
func (fv *FileViewState) showMatch() {
	m := fv.matches[fv.matchIdx]
	fv.cursor = m.line
	fv.centerCursor()
	if fv.codeW <= 0 {
		return
	}
	// The match counts runes of the line in lower case, which has as many.
	line := []rune(fv.lines[m.line])
	to := min(m.runeEnd, len(line))
	from := min(m.runeStart, to)
	start := render.StringWidth(string(line[:from]))
	end := render.StringWidth(string(line[:to]))
	room := fv.codeW
	if room > 1 && render.StringWidth(fv.lines[m.line]) > room {
		// The last column of a longer line is its ellipsis.
		room--
	}
	switch {
	case start >= fv.colOffset && end <= fv.colOffset+room:
	case end <= room:
		fv.colOffset = 0
	default:
		// With what comes before it, as far as the match leaves room.
		fv.colOffset = start - max(0, min(room/3, room-(end-start)))
	}
}

func matchRunesAt(haystack, needle []rune, pos int) bool {
	for j, r := range needle {
		if haystack[pos+j] != r {
			return false
		}
	}
	return true
}

// StepMatch moves to the next (delta=+1) or previous (delta=-1) search match,
// wrapping around the end of the file.
func (fv *FileViewState) StepMatch(delta int) bool {
	if len(fv.matches) == 0 {
		return false
	}
	if fv.matchIdx < 0 {
		fv.matchIdx = 0
	} else {
		fv.matchIdx = wrap(fv.matchIdx+delta, len(fv.matches))
	}
	fv.showMatch()
	return true
}

// CommitPrompt applies the active mini-prompt (search or jump-to-line).
func (fv *FileViewState) CommitPrompt() (notice string, status StatusKind) {
	if fv.input == nil {
		fv.mode = fileViewNormal
		return "", StatusNeutral
	}
	typed := fv.input.Value()
	val := strings.TrimSpace(typed)
	mode := fv.mode
	fv.mode = fileViewNormal
	fv.input = nil
	switch mode {
	case fileViewSearch:
		if typed == "" {
			// Nothing was asked for, so the last search stands.
			return "", StatusNeutral
		}
		fv.UpdateSearch(val)
		if val == "" {
			return "", StatusNeutral
		}
		if len(fv.matches) == 0 {
			return "no matches for: " + val, StatusWarn
		}
		return fmt.Sprintf("match %d/%d for %q", fv.matchIdx+1, len(fv.matches), val), StatusInfo
	case fileViewJump:
		if val == "" {
			return "", StatusNeutral
		}
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return "invalid line number: " + val, StatusWarn
		}
		fv.JumpToLine(n)
		if past := fv.pastEnd(n); past != "" {
			return past, StatusWarn
		}
		return fmt.Sprintf("jumped to line %d", fv.cursor+1), StatusInfo
	}
	return "", StatusNeutral
}

// CurrentLineText returns the active line's sanitized text for `y` copy.
func (fv *FileViewState) CurrentLineText() (string, int) {
	if fv.Binary || len(fv.rawLines) == 0 {
		return "", 0
	}
	idx := fv.cursor
	if idx < 0 {
		idx = 0
	}
	if idx >= len(fv.rawLines) {
		idx = len(fv.rawLines) - 1
	}
	return fv.rawLines[idx], idx + 1
}

// FullText returns the loaded file text for `Y` copy.
func (fv *FileViewState) FullText() string {
	if fv.Binary {
		return ""
	}
	return fv.rawContent
}

// ClearSelection clears any active drag selection in the file viewer.
func (fv *FileViewState) ClearSelection() { fv.sel.Clear() }

// Dragging reports whether a pointer drag selection is currently in progress.
func (fv *FileViewState) Dragging() bool { return fv.sel.Dragging }

// EdgeDragging reports whether a drag selection is held past the top or bottom
// edge of the code viewport.
func (fv *FileViewState) EdgeDragging() bool {
	return fv.sel.Dragging && !fv.Binary && !fv.textRect.Empty() &&
		(fv.dragY < fv.textRect.Y || fv.dragY >= fv.textRect.Bottom())
}

// BeginDrag moves the cursor and starts a cell-level selection when (x, y)
// lands inside the code viewport. Clicks on chrome (border, header, footer,
// gutter, scrollbar) or binary files return false without altering selection.
func (fv *FileViewState) BeginDrag(x, y int) bool {
	if fv.Binary || fv.textRect.Empty() || !fv.textRect.Contains(x, y) {
		return false
	}
	row := fv.top + (y - fv.textRect.Y)
	if row < 0 || row >= len(fv.lines) {
		return false
	}
	fv.cursor = row
	col := fv.colOffset + (x - fv.textRect.X)
	fv.dragX, fv.dragY = x, y
	fv.sel.Begin(row, col)
	return true
}

// UpdateDrag extends an active cell-level selection, autoscrolling vertically
// when the pointer moves above or below the code viewport.
func (fv *FileViewState) UpdateDrag(x, y int) bool {
	if !fv.sel.Dragging || fv.Binary || fv.textRect.Empty() || len(fv.lines) == 0 {
		return false
	}
	fv.dragX, fv.dragY = x, y
	var row int
	switch {
	case y < fv.textRect.Y:
		fv.ScrollBy(-1)
		row = fv.top
	case y >= fv.textRect.Bottom():
		fv.ScrollBy(1)
		row = min(fv.top+fv.textRect.H-1, len(fv.lines)-1)
	default:
		row = fv.top + (y - fv.textRect.Y)
	}
	if row < 0 {
		row = 0
	}
	if row >= len(fv.lines) {
		row = len(fv.lines) - 1
	}
	fv.cursor = row
	relCol := x - fv.textRect.X
	if relCol < 0 {
		relCol = 0
	}
	if fv.textRect.W > 0 && relCol >= fv.textRect.W {
		relCol = fv.textRect.W - 1
	}
	col := fv.colOffset + relCol
	return fv.sel.Update(row, col)
}

// TickDrag advances edge autoscroll by one line per tick while dragging past
// the top or bottom of the code viewport.
func (fv *FileViewState) TickDrag() bool {
	if !fv.EdgeDragging() || len(fv.lines) == 0 {
		return false
	}
	prevTop := fv.top
	prevEndRow, prevEndCol := fv.sel.EndRow, fv.sel.EndCol
	fv.UpdateDrag(fv.dragX, fv.dragY)
	return fv.top != prevTop || fv.sel.EndRow != prevEndRow || fv.sel.EndCol != prevEndCol
}

// SelectedText returns the scrubbed text covered by the active drag selection.
func (fv *FileViewState) SelectedText() string {
	if fv.Binary || !fv.sel.Active || len(fv.lines) == 0 {
		return ""
	}
	r0, c0, r1, c1 := fv.sel.Bounds()
	if r0 < 0 {
		r0 = 0
	}
	if r1 >= len(fv.lines) {
		r1 = len(fv.lines) - 1
	}
	if r0 > r1 {
		return ""
	}
	var b strings.Builder
	for r := r0; r <= r1; r++ {
		if r > r0 {
			b.WriteByte('\n')
		}
		line := fv.lines[r]
		lineW := render.StringWidth(line)
		sc := 0
		if r == r0 {
			sc = max(0, c0)
		}
		ec := lineW - 1
		if r == r1 {
			ec = min(ec, c1)
		}
		if sc <= ec {
			b.WriteString(sliceColumns(line, sc, ec))
		}
	}
	return b.String()
}

// EndDrag completes a drag selection and returns the extracted scrubbed text
// if the press it ends produced a non-empty selection.
func (fv *FileViewState) EndDrag() string {
	if !fv.sel.End() {
		return ""
	}
	return fv.SelectedText()
}

// selectionSpan maps the active selection on lineIdx into visible viewport
// columns [visStart, visEnd] inclusive within contentW, accounting for colOffset.
func (fv *FileViewState) selectionSpan(lineIdx, contentW int) (visStart, visEnd int, ok bool) {
	if !fv.sel.Active || contentW <= 0 {
		return 0, 0, false
	}
	r0, c0, r1, c1 := fv.sel.Bounds()
	if lineIdx < r0 || lineIdx > r1 {
		return 0, 0, false
	}
	visStart = 0
	if lineIdx == r0 {
		visStart = max(0, c0-fv.colOffset)
	}
	visEnd = contentW - 1
	if lineIdx == r1 {
		visEnd = min(contentW-1, c1-fv.colOffset)
	}
	if visStart > visEnd || visStart >= contentW || visEnd < 0 {
		return 0, 0, false
	}
	return visStart, visEnd, true
}

// SearchStatus returns a concise match counter such as "2/5" or "0/0".
func (fv *FileViewState) SearchStatus() string {
	if fv.searchQuery == "" {
		return ""
	}
	if len(fv.matches) == 0 {
		return "0/0"
	}
	return fmt.Sprintf("%d/%d", fv.matchIdx+1, len(fv.matches))
}

func (o *Overlay) drawFileView(b *render.Buffer, r render.Rect, th Theme) render.Rect {
	fv := o.fileView
	if fv == nil {
		return render.Rect{}
	}
	fv.placed = nil
	fill := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	box := render.Box{
		Border: borderFor(th),
		Style:  render.Style{Fg: th.BorderFocus, Bg: th.BgOverlay},
		Title:  render.Styled(" "+o.Title+" ", render.Style{Fg: th.Accent, Bg: th.BgOverlay, Attrs: render.Bold}),
		Fill:   &fill,
	}
	inner := box.Draw(b, r)
	if inner.Empty() {
		return render.Rect{}
	}

	g := th.Glyphs()
	quiet := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}
	hdrBg := render.Style{Fg: th.Fg, Bg: th.BgRaised}
	hdrSubtle := render.Style{Fg: th.FgSubtle, Bg: th.BgRaised}
	hdrAccent := render.Style{Fg: th.Info, Bg: th.BgRaised, Attrs: render.Bold}

	// Reserve 1 row for the header and 1 row for the footer when height allows.
	var headerRect, bodyRect, footerRect render.Rect
	bodyRect = inner
	if bodyRect.H >= 2 {
		headerRect, bodyRect = bodyRect.SplitTop(1)
	}
	if bodyRect.H >= 2 {
		bodyRect, footerRect = bodyRect.SplitBottom(1)
	}

	// Optional truncation banner row.
	var truncRect render.Rect
	if fv.Truncated && !fv.Binary && bodyRect.H >= 2 {
		truncRect, bodyRect = bodyRect.SplitTop(1)
	}

	// Record viewport dimensions before computing visible line range.
	fv.viewH = max(1, bodyRect.H)
	fv.viewW = max(1, bodyRect.W)
	if !fv.Binary {
		fv.ensureCursorVisible()
	}

	// Draw header bar: sanitized path, line range, language, file size.
	if !headerRect.Empty() {
		b.Fill(headerRect, ' ', hdrBg)
		hdr := render.Styled(" "+fv.Path, hdrBg.With(render.Bold))
		sep := " " + g.Bullet + " "
		if fv.IsArtifact {
			hdr = hdr.Append(sep+"artifact", hdrAccent)
			if fv.ArtifactMeta != "" {
				hdr = hdr.Append(" ("+fv.ArtifactMeta+")", hdrSubtle)
			}
		}
		if !fv.Binary && len(fv.lines) > 0 {
			endLine := min(fv.top+fv.viewH, len(fv.lines))
			more := ""
			if fv.Truncated {
				more = "+"
			}
			hdr = hdr.Append(fmt.Sprintf("%sL%d-%d/%d%s (line %d)", sep, fv.top+1, endLine, len(fv.lines), more, fv.cursor+1), hdrSubtle)
		} else if !fv.Binary {
			hdr = hdr.Append(sep+"empty file", hdrSubtle)
		}
		if fv.Lang != "" {
			hdr = hdr.Append(sep+fv.Lang, hdrAccent)
		}
		if fv.Encoding != "" {
			hdr = hdr.Append(sep+fv.Encoding, hdrSubtle)
		}
		hdr = hdr.Append(sep+fileSizeLabel(fv.Size), hdrSubtle)
		if fv.colOffset > 0 {
			hdr = hdr.Append(fmt.Sprintf("%scol +%d", sep, fv.colOffset), hdrSubtle)
		}
		hdr.Truncate(headerRect.W).Draw(b, headerRect.X, headerRect.Y)
	}

	// Draw truncation banner.
	if !truncRect.Empty() {
		warnSt := th.Status(StatusWarn).Background(th.BgOverlay)
		msg := fmt.Sprintf(" %s Truncated: showing first %s of %s (bounded read)",
			g.Warn, fileSizeLabel(fv.read), fileSizeLabel(fv.Size))
		render.Styled(msg, warnSt).Truncate(truncRect.W).Draw(b, truncRect.X, truncRect.Y)
	}

	// Draw body: binary notice, empty file notice, or syntax-highlighted code with gutter.
	if !bodyRect.Empty() {
		switch {
		case fv.Binary:
			fv.textRect = render.Rect{}
			fv.sel.Clear()
			if !fv.drawImage(b, bodyRect, th) {
				fv.drawBinaryNotice(b, bodyRect, th)
			}
		case len(fv.lines) == 0:
			fv.textRect = render.Rect{}
			render.Styled("  (empty file)", quiet).Truncate(bodyRect.W).Draw(b, bodyRect.X, bodyRect.Y)
		default:
			fv.drawCodeViewport(b, bodyRect, th)
		}
	} else {
		fv.textRect = render.Rect{}
	}

	// Draw footer bar: active mini-prompt (`/` or `:`) or navigation hints.
	var caret render.Rect
	if !footerRect.Empty() {
		if fv.mode != fileViewNormal && fv.input != nil {
			prefix := "/"
			if fv.mode == fileViewJump {
				prefix = ":"
			}
			b.Fill(footerRect, ' ', render.Style{Fg: th.Fg, Bg: th.BgInset})
			render.Styled(" "+prefix, render.Style{Fg: th.Accent, Bg: th.BgInset, Attrs: render.Bold}).Draw(b, footerRect.X, footerRect.Y)
			rightMeta := ""
			if fv.mode == fileViewSearch && fv.searchQuery != "" && fv.input.Value() != "" {
				rightMeta = " " + fv.SearchStatus() + " "
			}
			metaW := render.StringWidth(rightMeta)
			fieldW := footerRect.W - 2 - metaW
			if fieldW < 4 {
				fieldW = max(1, footerRect.W-2)
				rightMeta = ""
				metaW = 0
			}
			field := render.Rect{X: footerRect.X + 2, Y: footerRect.Y, W: fieldW, H: 1}
			caret = fv.input.Draw(b, field, th, true)
			if rightMeta != "" {
				render.Styled(rightMeta, render.Style{Fg: th.FgSubtle, Bg: th.BgInset}).Draw(b, footerRect.Right()-metaW, footerRect.Y)
			}
		} else {
			b.Fill(footerRect, ' ', hdrBg)
			// The way out comes first, as the row is cut at its end.
			hint := " Esc/q close"
			if !fv.Binary {
				if fv.searchQuery != "" {
					hint += fmt.Sprintf("  /%s (%s)  n/N next/prev  : line  y copy", fv.searchQuery, fv.SearchStatus())
				} else {
					hint += "  j/k scroll  / search  : line  y/Y copy line/file  h/l pan  n/N match"
				}
			}
			render.Styled(hint, hdrSubtle).Truncate(footerRect.W).Draw(b, footerRect.X, footerRect.Y)
		}
	}

	return caret
}

// drawImage draws a picture file and its header, and reports whether it could.
// The rows are kept for the next frame, as making them decodes the image.
func (fv *FileViewState) drawImage(b *render.Buffer, r render.Rect, th Theme) bool {
	if fv.image == nil {
		return false
	}
	p := &fv.preview
	if p.rows == nil || p.w != r.W || p.h != r.H || p.theme != th.Name || p.graphics != th.Graphics {
		th.Bg = th.BgOverlay
		*p = filePreview{w: r.W, h: r.H, theme: th.Name, graphics: th.Graphics}
		p.rows, p.span = renderImageWithin(*fv.image, th, r.W-2, r.W-2, r.H-1, false)
	}
	if len(p.rows) < 2 {
		return false
	}
	for i, l := range p.rows {
		l.DrawIn(b, render.Rect{X: r.X + 1, Y: r.Y + i, W: r.W - 1, H: 1})
	}
	if p.span != nil {
		fv.placed = &render.ImagePlacement{
			ID: p.span.ID, X: r.X + 1, Y: r.Y + p.span.StartRow, Cols: p.span.Cols, Rows: p.span.Rows,
			MediaType: fv.image.MediaType, Data: fv.image.Data,
		}
	}
	return true
}

// imageNote is what a picture file that is not drawn is, and why it is not. It
// is empty for a file that is no picture.
func (fv *FileViewState) imageNote() string {
	switch {
	case fv.image != nil && len(fv.preview.rows) > 0:
		note := fv.preview.rows[0].Text()
		if !strings.Contains(note, "no preview") {
			note += ", no preview in this terminal"
		}
		return note
	case fv.image == nil && !fv.IsArtifact && fv.Size > ui.MaxImageBytes && ui.HasImageExtension(fv.Path):
		return "no preview: over the " + fileSizeLabel(ui.MaxImageBytes) + " limit"
	}
	return ""
}

func (fv *FileViewState) drawBinaryNotice(b *render.Buffer, r render.Rect, th Theme) {
	warnSt := th.Status(StatusWarn).With(render.Bold).Background(th.BgOverlay)
	textSt := render.Style{Fg: th.Fg, Bg: th.BgOverlay}
	subtle := render.Style{Fg: th.FgSubtle, Bg: th.BgOverlay}

	rows := []render.Line{
		render.Styled("  Binary file — raw bytes are not displayed for terminal safety.", warnSt),
		render.Styled("", subtle),
		render.Styled("  Path:  ", subtle).Append(fv.Path, textSt),
		render.Styled("  Size:  ", subtle).Append(fileSizeLabel(fv.Size)+" ("+groupDigits(int(fv.Size))+" bytes)", textSt),
		render.Styled("  Type:  ", subtle).Append("binary (detected NUL byte or non-UTF-8 payload)", textSt),
	}
	if note := fv.imageNote(); note != "" {
		rows = append(rows, render.Styled("  Image: ", subtle).Append(note, textSt))
	}
	for i, l := range rows {
		if i >= r.H {
			break
		}
		l.Truncate(r.W).Draw(b, r.X, r.Y+i)
	}
}

func (fv *FileViewState) drawCodeViewport(b *render.Buffer, r render.Rect, th Theme) {
	overflow := len(fv.lines) > r.H
	codeRect := r
	showBar := overflow && r.W > 2
	if showBar {
		codeRect.W--
	}

	digits := len(strconv.Itoa(len(fv.lines)))
	if digits < 3 {
		digits = 3
	}
	gutterSep := " " + th.Glyphs().VBar + " "
	gutterW := digits + 1 + render.StringWidth(gutterSep) // leading space + digits + " │ "
	contentW := codeRect.W - gutterW
	if contentW < 1 {
		gutterW = 0
		contentW = codeRect.W
	}
	fv.codeW = contentW
	fv.textRect = render.Rect{X: codeRect.X + gutterW, Y: codeRect.Y, W: contentW, H: codeRect.H}

	endIdx := min(fv.top+codeRect.H, len(fv.lines))
	var activeMatch fileViewMatch
	hasActiveMatch := fv.matchIdx >= 0 && fv.matchIdx < len(fv.matches)
	if hasActiveMatch {
		activeMatch = fv.matches[fv.matchIdx]
	}

	for row := 0; row < codeRect.H && fv.top+row < endIdx; row++ {
		lineIdx := fv.top + row
		y := codeRect.Y + row
		isCur := lineIdx == fv.cursor
		rowBg := th.BgOverlay
		if isCur {
			rowBg = th.BgRaised
			b.Fill(render.Rect{X: codeRect.X, Y: y, W: codeRect.W, H: 1}, ' ', render.Style{Bg: rowBg})
		}

		x := codeRect.X
		if gutterW > 0 {
			numStyle := render.Style{Fg: th.FgSubtle, Bg: rowBg}
			if isCur {
				numStyle = render.Style{Fg: th.Accent, Bg: rowBg, Attrs: render.Bold}
			}
			sepStyle := render.Style{Fg: th.Border, Bg: rowBg}
			numStr := fmt.Sprintf(" %*d", digits, lineIdx+1)
			render.Styled(numStr, numStyle).Append(gutterSep, sepStyle).Draw(b, x, y)
			x += gutterW
		}

		raw := fv.lines[lineIdx]
		var lexSt lexState
		if lineIdx < len(fv.lineLexStates) {
			lexSt = fv.lineLexStates[lineIdx]
		}
		styled := highlightCodeLineState(raw, th, fv.Lang, &lexSt)
		styled = rebackgroundLine(styled, rowBg)

		// Apply in-place search match highlights if any matches fall on this line.
		if lineMatches := fv.matchesOn(lineIdx); len(lineMatches) > 0 {
			matchSt := render.Style{Fg: th.Fg, Bg: th.Selection, Attrs: render.Bold}
			activeSt := render.Style{Fg: th.Bg, Bg: th.Status(StatusWarn).Fg, Attrs: render.Bold}
			styled = applyLineMatchHighlights(styled, eachMatch(lineMatches), hasActiveMatch, activeMatch, matchSt, activeSt)
		}

		visible := sliceLineColumns(joinClusters(styled), fv.colOffset, contentW)
		visible.Draw(b, x, y)
		if c0, c1, ok := fv.selectionSpan(lineIdx, contentW); ok {
			band := render.Rect{X: x + c0, Y: y, W: c1 - c0 + 1, H: 1}
			th.HighlightDragSpan(b, band)
		}
	}

	if showBar {
		drawScrollbarOn(b, render.Rect{X: r.Right() - 1, Y: r.Y, W: 1, H: r.H}, fv.top, r.H, len(fv.lines), th, th.BgOverlay)
	}
}

func rebackgroundLine(line render.Line, bg render.Color) render.Line {
	out := make(render.Line, len(line))
	for i, sp := range line {
		sp.Style.Bg = bg
		out[i] = sp
	}
	return out
}

// matchesOn is the matches on one line. They are in file order, so a row does
// not have to look at those of every other.
func (fv *FileViewState) matchesOn(line int) []fileViewMatch {
	byLine := func(m fileViewMatch, line int) int { return cmp.Compare(m.line, line) }
	from, _ := slices.BinarySearchFunc(fv.matches, line, byLine)
	n, _ := slices.BinarySearchFunc(fv.matches[from:], line+1, byLine)
	return fv.matches[from : from+n]
}

// eachMatch hands over matches one at a time.
func eachMatch(matches []fileViewMatch) func() (fileViewMatch, bool) {
	return func() (fileViewMatch, bool) {
		if len(matches) == 0 {
			return fileViewMatch{}, false
		}
		m := matches[0]
		matches = matches[1:]
		return m, true
	}
}

// applyLineMatchHighlights overlays search match styles onto an already
// syntax-highlighted render.Line using rune offsets. next hands over the line's
// matches in order, each once: a minified file has tens of thousands on a line
// as long, and comparing each character with all of them took seconds a frame.
func applyLineMatchHighlights(line render.Line, next func() (fileViewMatch, bool), hasActive bool, active fileViewMatch, matchSt, activeSt render.Style) render.Line {
	m, more := next()
	var out render.Line
	pos := 0
	for _, sp := range line {
		runes := []rune(sp.Text)
		if len(runes) == 0 {
			continue
		}
		var buf strings.Builder
		curStyle := sp.Style
		flush := func() {
			if buf.Len() > 0 {
				out = append(out, render.Span{Text: buf.String(), Style: curStyle, Link: sp.Link})
				buf.Reset()
			}
		}
		for _, r := range runes {
			st := sp.Style
			for more && pos >= m.runeEnd {
				m, more = next()
			}
			if more && pos >= m.runeStart {
				st = matchSt
				if hasActive && m == active {
					st = activeSt
				}
			}
			if st != curStyle {
				flush()
				curStyle = st
			}
			buf.WriteRune(r)
			pos++
		}
		flush()
	}
	return out
}

// joinClusters moves the rest of a character that a token or a highlight split,
// such as the marks of a keycap after its digit, into the span it starts in.
// Drawn apart they are not that character, nor as wide.
func joinClusters(line render.Line) render.Line {
	mayJoin := func(sp render.Span) bool { return sp.Text != "" && sp.Text[0] >= utf8.RuneSelf }
	if !slices.ContainsFunc(line, mayJoin) {
		return line
	}
	out := make(render.Line, 0, len(line))
	for _, sp := range line {
		if n := len(out); n > 0 && mayJoin(sp) {
			tail, rest := render.NextGrapheme(out[n-1].Text)
			for rest != "" {
				tail, rest = render.NextGrapheme(rest)
			}
			whole, after := render.NextGrapheme(tail + sp.Text)
			if more := len(whole) - len(tail); more > 0 {
				out[n-1].Text += sp.Text[:more]
				sp.Text = after
			}
		}
		if sp.Text != "" {
			out = append(out, sp)
		}
	}
	return out
}

// sliceLineColumns skips colOffset display columns from the left of line and
// keeps up to maxW display columns.
func sliceLineColumns(line render.Line, colOffset, maxW int) render.Line {
	if maxW <= 0 {
		return nil
	}
	if colOffset <= 0 {
		return line.Truncate(maxW)
	}
	var out render.Line
	col := 0
	used := 0
	for _, sp := range line {
		var buf strings.Builder
		for text := sp.Text; text != ""; {
			var cluster string
			cluster, text = render.NextGrapheme(text)
			rw := render.StringWidth(cluster)
			if col+rw <= colOffset {
				col += rw
				continue
			}
			if col < colOffset {
				// A wide character straddling colOffset: emit a space placeholder.
				col += rw
				if used+1 <= maxW {
					buf.WriteByte(' ')
					used++
				}
				continue
			}
			if used+rw > maxW {
				if buf.Len() > 0 {
					out = append(out, render.Span{Text: buf.String(), Style: sp.Style, Link: sp.Link})
				}
				return out
			}
			buf.WriteString(cluster)
			col += rw
			used += rw
		}
		if buf.Len() > 0 {
			out = append(out, render.Span{Text: buf.String(), Style: sp.Style, Link: sp.Link})
		}
	}
	return out
}

// detectFileLang maps common file extensions to language tags recognized by
// highlightCodeLine.
func detectFileLang(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".js", ".mjs", ".cjs", ".jsx":
		return "js"
	case ".ts", ".mts", ".cts", ".tsx":
		return "ts"
	case ".rs":
		return "rust"
	case ".sh", ".bash", ".zsh":
		return "sh"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".sql":
		return "sql"
	case ".json", ".jsonl":
		return "json"
	case ".md", ".markdown":
		return "markdown"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp":
		return "cpp"
	case ".java":
		return "java"
	case ".rb":
		return "ruby"
	default:
		base := strings.ToLower(filepath.Base(path))
		switch base {
		case "makefile", "dockerfile":
			return "sh"
		}
		return "text"
	}
}

func fileSizeLabel(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
}

// IsBinarySample reports whether data's leading chunk looks like a binary
// payload (contains a NUL byte or invalid UTF-8). If truncated is true, up to
// 3 trailing bytes that could be a split multi-byte UTF-8 sequence are ignored.
func IsBinarySample(data []byte, truncated bool) bool {
	if len(data) == 0 {
		return false
	}
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	for _, b := range sample {
		if b == 0 {
			return true
		}
	}
	if truncated || len(data) > len(sample) {
		sample = trimIncompleteUTF8Tail(sample)
	}
	return !utf8.Valid(sample)
}

// IsUTF8 reports whether all of data is UTF-8, which IsBinarySample asks only of
// its start. A character that truncated cut short at the end is not counted.
func IsUTF8(data []byte, truncated bool) bool {
	if truncated {
		data = trimIncompleteUTF8Tail(data)
	}
	return utf8.Valid(data)
}

func trimIncompleteUTF8Tail(b []byte) []byte {
	// Up to 3 trailing bytes can be an incomplete multi-byte UTF-8 rune.
	for trim := 0; trim < 4 && len(b) > 0; trim++ {
		if utf8.Valid(b) {
			return b
		}
		// Only trim if the last byte is a continuation byte or multi-byte starter.
		last := b[len(b)-1]
		if last < 0x80 {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}

// DecodeLatin1 converts data that is not UTF-8 but reads as Latin-1 (ISO 8859-1)
// text. Any byte is a character there, so it only answers for what looks like
// writing: no control bytes, mostly ASCII, no byte order mark, and nothing that
// is a character in UTF-8, which would make it that with a damaged byte in it.
func DecodeLatin1(data []byte) (text string, ok bool) {
	if utf8.Valid(data) || strings.HasPrefix(string(data[:min(2, len(data))]), "\xff\xfe") ||
		strings.HasPrefix(string(data[:min(2, len(data))]), "\xfe\xff") {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(data) + len(data)/8)
	high := 0
	for i, c := range data {
		switch {
		case c == '\t', c == '\n', c == '\r', c == '\f', c >= ' ' && c < 0x7f:
		case c >= 0xa0:
			high++
			if r, n := utf8.DecodeRune(data[i:]); r != utf8.RuneError && n > 1 {
				return "", false
			}
		default:
			return "", false
		}
		b.WriteRune(rune(c))
	}
	if high*10 > len(data)*3 {
		return "", false
	}
	return b.String(), true
}

// parseViewTarget parses a `/view PATH[:LINE]` argument string into path and
// 1-based line number (0 when omitted). It takes the ways a compiler, a linter,
// grep -n and a link to a forge write one: PATH:LINE:COLUMN, a colon left at the
// end, and PATH#LLINE.
func parseViewTarget(raw string) (path string, line int, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0, fmt.Errorf("usage: /view PATH[:LINE]")
	}
	s = unquoteArg(s)
	loc := strings.TrimSuffix(s, ":")
	if rest, n, ok := cutNumber(loc, ":"); ok {
		if file, ln, ok := cutNumber(rest, ":"); ok && ln > 0 {
			return file, ln, nil
		}
		if n > 0 {
			return rest, n, nil
		}
	}
	if file, n, ok := cutNumber(s, "#L"); ok && n > 0 {
		return file, n, nil
	}
	return s, 0, nil
}

// unquoteArg strips matching surrounding quotes.
func unquoteArg(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// cutNumber splits a number off the end of s, after sep. A Windows drive prefix
// like "C:\foo" has none there.
func cutNumber(s, sep string) (rest string, n int, ok bool) {
	idx := strings.LastIndex(s, sep)
	if idx <= 0 || !allASCII(s[idx+len(sep):]) {
		return s, 0, false
	}
	n, err := strconv.Atoi(s[idx+len(sep):])
	return s[:idx], n, err == nil
}

func allASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// runViewCommand handles `/view PATH[:LINE]` (and `/open PATH[:LINE]`).
func (a *App) runViewCommand(args string) []Effect {
	path, line, err := parseViewTarget(args)
	if err != nil {
		a.setNotice(err.Error(), StatusWarn)
		return nil
	}
	// A file's own name can end like a location: what was split off is put back
	// a number at a time when nothing has the shorter name.
	arg := unquoteArg(strings.TrimSpace(args))
	targets := []viewTarget{{path, line}}
	if rest, n, ok := cutNumber(strings.TrimSuffix(arg, ":"), ":"); ok && n > 0 && rest != path {
		targets = append(targets, viewTarget{rest, n})
	}
	if arg != path {
		targets = append(targets, viewTarget{arg, 0})
	}
	return a.openFirstFile(targets)
}

// viewTarget is a file to view and the 1-based line to open it at.
type viewTarget struct {
	path string
	line int
}

func (a *App) openFileView(path string, startLine int) []Effect {
	return a.openFirstFile([]viewTarget{{path, startLine}})
}

// openFirstFile opens the first of targets that exists. When none does, or one
// cannot be read, it is the first that is reported.
func (a *App) openFirstFile(targets []viewTarget) []Effect {
	fr, ok := a.Host.(FileReader)
	if !ok {
		a.setNotice("file viewer is unavailable in this host", StatusWarn)
		return nil
	}
	path, startLine := targets[0].path, targets[0].line
	res, err := fr.ReadWorkspaceFile(path, DefaultFileViewMaxBytes)
	for _, t := range targets[1:] {
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
		if other, otherErr := fr.ReadWorkspaceFile(t.path, DefaultFileViewMaxBytes); otherErr == nil {
			res, err, startLine = other, nil, t.line
		}
	}
	if err != nil {
		a.setNotice(ui.CleanText(a.secrets, "cannot view "+sanitizeHeaderPath(path)+": "+err.Error()), StatusWarn)
		return nil
	}
	a.overlay = FileViewOverlay(res, startLine, a.secrets)
	if fv := a.overlay.FileView(); fv != nil {
		if past := fv.pastEnd(startLine); past != "" {
			a.setNotice(past, StatusWarn)
		}
	}
	return nil
}

func (a *App) openArtifactView(name string) []Effect {
	fr, ok := a.Host.(FileReader)
	if !ok {
		a.setNotice("file viewer is unavailable in this host", StatusWarn)
		return nil
	}
	res, err := fr.ReadArtifact(name, DefaultFileViewMaxBytes)
	if err != nil {
		a.setNotice(ui.CleanText(a.secrets, "cannot view artifact "+sanitizeHeaderPath(name)+": "+err.Error()), StatusWarn)
		return nil
	}
	res.IsArtifact = true
	a.overlay = FileViewOverlay(res, 1, a.secrets)
	return nil
}

// openFromScrollback opens the file or artifact associated with the currently
// selected transcript entry (read_file, patch_file, write_file, delete_file,
// create_artifact, or update_artifact).
func (a *App) openFromScrollback(v *AgentView) []Effect {
	sel := v.Scroll.Selected()
	if sel == nil {
		a.setNotice("select a file or artifact entry first", StatusInfo)
		return nil
	}
	ev := sel.Event
	// When the operator selects a KindToolResult row, resolve its paired
	// KindToolStart entry so arguments (path, name, start_line) are available.
	if ev.Kind == ui.KindToolResult && len(ev.Arguments) == 0 {
		entries := v.Scroll.Entries()
		for i := v.Scroll.selected - 1; i >= 0; i-- {
			prev := entries[i].Event
			if prev.Kind != ui.KindToolStart {
				continue
			}
			if ev.CallID != "" {
				if prev.CallID == ev.CallID {
					ev = prev
					break
				}
				continue
			}
			if ev.Tool == "" || prev.Tool == ev.Tool {
				ev = prev
				break
			}
		}
	}

	tool := strings.TrimPrefix(ev.Tool, toolPrefix)
	fields := callArgs(ev)
	switch tool {
	case "create_artifact", "update_artifact":
		name, _ := fields["name"].(string)
		if name == "" {
			name = ev.Path
		}
		if name == "" {
			a.setNotice("artifact entry has no name", StatusWarn)
			return nil
		}
		return a.openArtifactView(name)
	case "read_file", "patch_file", "write_file", "delete_file":
		path, _ := fields["path"].(string)
		if path == "" {
			path, _ = fields["file_path"].(string)
		}
		if path == "" {
			path = ev.Path
		}
		if path == "" {
			a.setNotice("selected entry has no file path", StatusWarn)
			return nil
		}
		line := intField(fields, "start_line")
		if line <= 0 {
			line = intField(fields, "offset")
		}
		return a.openFileView(path, line)
	default:
		if ev.Path != "" {
			return a.openFileView(ev.Path, 0)
		}
		a.setNotice("selected entry has no viewable file or artifact", StatusInfo)
		return nil
	}
}

// openFromInspector opens the selected edited file from Inspector TabDiffs at
// its diff StartLine.
func (a *App) openFromInspector(v *AgentView) []Effect {
	if v.Inspector == nil || v.Inspector.Tab != TabDiffs {
		a.setNotice("switch to the Diffs tab to view an edited file", StatusInfo)
		return nil
	}
	edits := inspectorEditsOf(v.Scroll.Entries())
	if len(edits) == 0 {
		a.setNotice("no file edits in this session yet", StatusInfo)
		return nil
	}
	idx := v.Inspector.diffIdx
	if idx < 0 || idx >= len(edits) {
		idx = len(edits) - 1
	}
	ed := edits[idx].edit
	return a.openFileView(ed.Path, ed.StartLine)
}

// fileViewKey handles keyboard navigation, search, jump-to-line, copy, and
// dismiss while OverlayFileView is open.
func (a *App) fileViewKey(binding string) []Effect {
	fv := a.overlay.FileView()
	if fv == nil {
		a.overlay = nil
		return nil
	}

	// Global escape hatches that always work.
	switch binding {
	case "ctrl+q":
		return a.requestQuit()
	case "ctrl+l":
		return []Effect{EffectRedraw{}}
	case "ctrl+z":
		return []Effect{EffectSuspend{}}
	}

	// Active `/` search or `:` jump-to-line mini-prompt owns keys.
	if fv.mode != fileViewNormal && fv.input != nil {
		switch binding {
		case "esc", "ctrl+c":
			fv.CancelPrompt()
			return nil
		case "enter":
			notice, status := fv.CommitPrompt()
			if notice != "" {
				a.setNotice(notice, status)
			}
			return nil
		}
		cmd := resolveIn(binding, CtxTextEdit)
		if cmd == CmdPasteClipboard {
			return []Effect{EffectPasteClipboard{}}
		}
		if a.promptKey(fv.input, cmd) {
			if fv.mode == fileViewSearch {
				fv.UpdateSearch(fv.input.Value())
			}
		}
		return nil
	}

	// Normal file-viewer navigation mode.
	switch binding {
	case "esc", "ctrl+c", "q":
		a.overlay = nil
		return nil
	case "j", "down", "ctrl+n":
		fv.MoveCursor(1)
	case "k", "up", "ctrl+p":
		fv.MoveCursor(-1)
	case "pgdn", "space", " ":
		fv.PageBy(fv.PageStep())
	case "pgup":
		fv.PageBy(-fv.PageStep())
	case "ctrl+d":
		fv.PageBy(max(1, fv.PageStep()/2))
	case "ctrl+u":
		fv.PageBy(-max(1, fv.PageStep()/2))
	case "g", "home":
		fv.JumpToLine(1)
	case "G", "end":
		if len(fv.lines) > 0 {
			fv.JumpToLine(len(fv.lines))
		}
	case "h", "left":
		fv.Pan(-4)
	case "l", "right":
		fv.Pan(4)
	case "0":
		fv.colOffset = 0
	case "/", "ctrl+f":
		if !fv.Binary {
			fv.BeginSearch()
		}
	case ":":
		if !fv.Binary {
			fv.BeginJump()
		}
	case "n":
		if fv.Binary {
			return nil
		}
		if fv.StepMatch(1) {
			a.setNotice(fmt.Sprintf("match %d/%d for %q", fv.matchIdx+1, len(fv.matches), fv.searchQuery), StatusInfo)
		} else if fv.searchQuery != "" {
			a.setNotice("no matches for: "+fv.searchQuery, StatusWarn)
		} else {
			a.setNotice("no active search — press / to search", StatusInfo)
		}
	case "N":
		if fv.Binary {
			return nil
		}
		if fv.StepMatch(-1) {
			a.setNotice(fmt.Sprintf("match %d/%d for %q", fv.matchIdx+1, len(fv.matches), fv.searchQuery), StatusInfo)
		} else if fv.searchQuery != "" {
			a.setNotice("no matches for: "+fv.searchQuery, StatusWarn)
		} else {
			a.setNotice("no active search — press / to search", StatusInfo)
		}
	case "y":
		if sel := fv.SelectedText(); sel != "" {
			return a.copySelectionEffect(sel)
		}
		if text, lineNo := fv.CurrentLineText(); lineNo > 0 {
			return []Effect{EffectCopy{Text: text, Label: fmt.Sprintf("line %d", lineNo)}}
		}
	case "Y":
		if text := fv.FullText(); text != "" {
			label := fv.Path
			if fv.Truncated {
				label = "first part of " + fv.Path + ", truncated from " + fileSizeLabel(fv.Size)
			}
			return []Effect{EffectCopy{Text: text, Label: label}}
		}
	}
	return nil
}
