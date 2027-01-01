package tui

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func typeInto(a *App, text string) {
	for _, r := range text {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
}

func openTestFile(t *testing.T, res FileReadResult, line int) (*App, *FileViewState) {
	t.Helper()
	a := newFileViewTestApp(t, &fileViewTestHost{files: map[string]FileReadResult{res.Path: res}})
	a.openFileView(res.Path, line)
	renderAppText(a, 100, 24)
	return a, mustFileView(t, a)
}

func textFile(path, src string) FileReadResult {
	return FileReadResult{Path: path, Content: src, Size: int64(len(src))}
}

func TestViewShowsImageFile(t *testing.T) {
	data := makeMultimodalTestPNG(t, 40, 20)
	for _, tc := range []struct {
		name     string
		data     []byte
		size     int64
		graphics render.GraphicsProtocol
		want     []string
		placed   bool
	}{
		{"half-blocks", data, int64(len(data)), render.GraphicsNone, []string{"▀", "40×20", "PNG"}, false},
		{"kitty", data, int64(len(data)), render.GraphicsKitty, []string{"▀", "40×20"}, true},
		{"webp", testWebP(), 65, render.GraphicsNone, []string{"Binary file", "400×200", "no preview: WebP"}, false},
		{"broken", data[:len(data)/2], 40, render.GraphicsKitty, []string{"Binary file", "no preview: cannot decode"}, false},
		{"over the byte limit", nil, ui.MaxImageBytes + 1, render.GraphicsKitty, []string{"Binary file", "no preview: over the 8.0 MiB limit"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newFileViewTestApp(t, &fileViewTestHost{files: map[string]FileReadResult{
				"s.png": {Path: "s.png", Size: tc.size, Binary: true, Image: tc.data},
			}})
			a.Theme = colourTheme(tc.graphics)
			mustCurrentView(t, a).Prompt.SetValue("/view s.png")
			a.Dispatch(ActionKey{Binding: "enter"})
			buf, frame := renderAppText(a, 80, 24)
			for _, want := range tc.want {
				if !strings.Contains(frame, want) {
					t.Errorf("no %q in:\n%s", want, frame)
				}
			}
			if (len(buf.Images()) == 1) != tc.placed {
				t.Fatalf("%d placements, placed wanted %v", len(buf.Images()), tc.placed)
			}
			for _, p := range buf.Images() {
				if buf.Cell(p.X, p.Y).R != '▀' || buf.Cell(p.X+p.Cols-1, p.Y+p.Rows-1).R != '▀' {
					t.Errorf("placement %+v is not over its half-blocks", p.Rect())
				}
			}
			// The rows are decoded once for a size, not once for a frame.
			fv := mustFileView(t, a)
			if tc.placed {
				first := &fv.preview.rows[0]
				renderAppText(a, 80, 24)
				if first != &fv.preview.rows[0] {
					t.Error("an unchanged frame decoded the image again")
				}
			}
			buf, _ = renderAppText(a, 40, 12)
			for _, p := range buf.Images() {
				if r := p.Rect(); r.Right() > a.overlayRect.Right()-1 || r.Bottom() > a.overlayRect.Bottom()-1 {
					t.Errorf("placement %+v leaves the resized viewer %+v", r, a.overlayRect)
				}
			}
		})
	}
}

func TestFileViewSearchPansToTheMatch(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", "needle first\n"+strings.Repeat("\tx世", 60)+"NEEDLE tail\n"), 1)
	a.Dispatch(ActionKey{Binding: "/"})
	typeInto(a, "needle")
	a.Dispatch(ActionKey{Binding: "enter"})
	if fv.colOffset != 0 {
		t.Fatalf("panned to %d for a match that was in view", fv.colOffset)
	}
	a.Dispatch(ActionKey{Binding: "n"})
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "NEEDLE") {
		t.Fatalf("notice %q, colOffset %d, but the match is not on screen:\n%s", a.notice, fv.colOffset, frame)
	}
	a.Dispatch(ActionKey{Binding: "N"})
	if _, frame := renderAppText(a, 100, 24); fv.colOffset != 0 || !strings.Contains(frame, "needle first") {
		t.Fatalf("N left the first match off screen at column %d", fv.colOffset)
	}
	// Lowercasing can change a line's length in bytes, never past its end.
	a, fv = openTestFile(t, textFile("g.txt", strings.Repeat("İ", 300)+"needle\n"), 1)
	fv.UpdateSearch("needle")
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "needle") {
		t.Fatalf("match after İ is not on screen, column %d", fv.colOffset)
	}
}

func TestFileViewPanStopsAtTheLongestLine(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", "short\nlonger tail\n"), 1)
	for range 40 {
		a.Dispatch(ActionKey{Binding: "l"})
	}
	if _, frame := renderAppText(a, 100, 24); fv.colOffset != len("longer tail")-1 || !strings.Contains(frame, " l ") {
		t.Fatalf("panned to column %d of an 11-column file:\n%s", fv.colOffset, frame)
	}
}

func TestFileViewFirstPageDownScrolls(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", makeNumberedGoSource(200)), 1)
	step := fv.PageStep()
	for i, key := range []string{"pgdn", "space", " "} {
		a.Dispatch(ActionKey{Binding: key})
		renderAppText(a, 100, 24)
		if want := (i + 1) * step; fv.top != want || fv.cursor != want {
			t.Errorf("%q: top %d cursor %d, want both at %d", key, fv.top, fv.cursor, want)
		}
	}
	a.Dispatch(ActionRune{Runes: []rune{' '}})
	a.Dispatch(ActionKey{Binding: "pgup"})
	if fv.top != 3*step {
		t.Errorf("first PgUp after a page down: top %d, want %d", fv.top, 3*step)
	}
	a.Dispatch(ActionKey{Binding: "ctrl+d"})
	if fv.top <= 3*step {
		t.Errorf("ctrl+d: top still %d", fv.top)
	}
	for range 30 {
		a.Dispatch(ActionKey{Binding: "pgdn"})
	}
	if fv.cursor != 199 {
		t.Errorf("paging down stops at line %d of 200", fv.cursor+1)
	}
	for range 30 {
		a.Dispatch(ActionKey{Binding: "pgup"})
	}
	if fv.cursor != 0 || fv.top != 0 {
		t.Errorf("paging up stops at line %d, top %d", fv.cursor+1, fv.top)
	}
}

func TestFileViewTruncatedCopyAndJumpSaySo(t *testing.T) {
	big := FileReadResult{Path: "big.log", Content: strings.Repeat("line\n", 1000), Size: 9 << 20, Truncated: true}
	a, fv := openTestFile(t, big, 90000)
	if fv.cursor != 999 || !strings.Contains(a.notice, "90000") || !strings.Contains(a.notice, "past the loaded part") {
		t.Errorf("/view big.log:90000 opened at line %d and said %q", fv.cursor+1, a.notice)
	}
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "/1000+ ") {
		t.Errorf("the header gives the loaded lines as the file's:\n%s", frame)
	}
	fx := a.Dispatch(ActionKey{Binding: "Y"})
	if len(fx) != 1 {
		t.Fatalf("Y gave %v", fx)
	}
	e, ok := fx[0].(EffectCopy)
	if !ok {
		t.Fatalf("Y gave %T", fx[0])
	}
	a.Dispatch(ActionCopyResult{Label: e.Label, Bytes: len(e.Text), Backend: "pbcopy"})
	if !strings.Contains(a.notice, "first part of big.log") || !strings.Contains(a.notice, "9.0 MiB") {
		t.Errorf("Y on a 9 MiB file copied %d bytes and reported %q", len(e.Text), a.notice)
	}
	a.Dispatch(ActionKey{Binding: ":"})
	typeInto(a, "5000")
	a.Dispatch(ActionKey{Binding: "enter"})
	if !strings.Contains(a.notice, "past the loaded part") {
		t.Errorf(":5000 said %q", a.notice)
	}

	a, _ = openTestFile(t, textFile("s.txt", "a\nb\n"), 9)
	if !strings.Contains(a.notice, "2 lines") {
		t.Errorf("/view s.txt:9 on two lines said %q", a.notice)
	}
	a.notice = ""
	a.openFileView("s.txt", 2)
	if a.notice != "" {
		t.Errorf("a line that is there was remarked on: %q", a.notice)
	}
}

func TestViewTargetAcceptsLineAndColumn(t *testing.T) {
	for _, s := range []string{"a.go:12", "a.go:12:5", "a.go:12:5:", "a.go:12:", "a.go:12:0", "a.go#L12", "'a.go:12:5'"} {
		if p, line, err := parseViewTarget(s); p != "a.go" || line != 12 || err != nil {
			t.Errorf("%q parses as path %q line %d, %v", s, p, line, err)
		}
	}
	for _, s := range []string{"a.go", "a.go:", "a.go:x", "a.go:0", `C:\a.go`, "a.go#L", "a.go#x", "#L12", ":12", "::"} {
		if p, line, err := parseViewTarget(s); p != s || line != 0 || err != nil {
			t.Errorf("%q parses as path %q line %d, %v", s, p, line, err)
		}
	}
	if p, line, err := parseViewTarget(`C:\a.go:12:5`); p != `C:\a.go` || line != 12 || err != nil {
		t.Errorf("drive path parses as %q line %d, %v", p, line, err)
	}
}

type missingFileHost struct{ fileViewTestHost }

func (h *missingFileHost) ReadWorkspaceFile(path string, n int64) (FileReadResult, error) {
	if _, ok := h.files[path]; ok || h.fileErrs[path] != nil {
		return h.fileViewTestHost.ReadWorkspaceFile(path, n)
	}
	return FileReadResult{}, fmt.Errorf("openat %s: %w", path, fs.ErrNotExist)
}

// A name that ends like a location is still a name.
func TestViewFindsFilesNamedLikeLocations(t *testing.T) {
	h := &missingFileHost{}
	h.files = map[string]FileReadResult{"log:7": textFile("log:7", "x\ny\nz\n"), "odd#L3": textFile("odd#L3", "x\n")}
	h.fileErrs = map[string]error{"no": errors.New("refused: a link")}
	a := NewApp(Dark(), h)
	if a.AddSession("S1", "one") == nil {
		t.Fatal("no session")
	}
	for arg, want := range map[string]struct {
		path string
		line int
	}{"log:7": {"log:7", 1}, "log:7:2": {"log:7", 2}, "odd#L3": {"odd#L3", 1}} {
		a.overlay = nil
		a.runViewCommand(arg)
		if fv := mustFileView(t, a); fv.Path != want.path || fv.cursor+1 != want.line {
			t.Errorf("/view %s opened %s at line %d", arg, fv.Path, fv.cursor+1)
		}
	}
	a.overlay = nil
	a.runViewCommand("gone.go:12:5")
	if a.overlay != nil || !strings.Contains(a.notice, "cannot view gone.go:") {
		t.Errorf("a missing file said %q", a.notice)
	}
	a.runViewCommand("no:3")
	if a.overlay != nil || !strings.Contains(a.notice, "refused") {
		t.Errorf("a refused file said %q", a.notice)
	}
}

func TestFileViewFooterKeepsTheWayOut(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", makeNumberedGoSource(40)), 1)
	for _, query := range []string{"", "value", strings.Repeat("long query ", 9)} {
		fv.UpdateSearch(query)
		for _, w := range []int{40, 80, 120} {
			if _, frame := renderAppText(a, w, 24); !strings.Contains(frame, "Esc/q close") {
				t.Errorf("query %q at %d columns does not say how to close:\n%s", query, w, frame)
			}
		}
	}
	fv.UpdateSearch("")
	if _, frame := renderAppText(a, 80, 24); !strings.Contains(frame, "/ search") || !strings.Contains(frame, ": line") || !strings.Contains(frame, "n/N match") {
		t.Errorf("the 80-column footer lost its other keys:\n%s", frame)
	}
}

func TestFileViewSearchOmitsRedundantNoticesAndKeepsWarnings(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", "alpha\nbeta\nalpha\n"), 1)

	// Pressing n/N with no active search keeps the helpful prompt notice.
	a.notice = ""
	a.Dispatch(ActionKey{Binding: "n"})
	if !strings.Contains(a.notice, "no active search") {
		t.Fatalf("expected no active search notice on n, got %q", a.notice)
	}
	a.notice = ""
	a.Dispatch(ActionKey{Binding: "N"})
	if !strings.Contains(a.notice, "no active search") {
		t.Fatalf("expected no active search notice on N, got %q", a.notice)
	}

	// Committing a search and stepping with n/N must not post redundant match-count notices.
	a.notice = ""
	a.Dispatch(ActionKey{Binding: "/"})
	typeInto(a, "alpha")
	a.Dispatch(ActionKey{Binding: "enter"})
	if a.notice != "" {
		t.Fatalf("expected no notice on search Enter, got %q", a.notice)
	}
	if _, frame := renderAppText(a, 80, 24); !strings.Contains(frame, "/alpha (1/2)") {
		t.Fatalf("expected footer to show /alpha (1/2):\n%s", frame)
	}

	a.Dispatch(ActionKey{Binding: "n"})
	if a.notice != "" {
		t.Fatalf("expected no notice on n, got %q", a.notice)
	}
	if fv.SearchStatus() != "2/2" {
		t.Fatalf("after n: SearchStatus = %q, want 2/2", fv.SearchStatus())
	}

	a.Dispatch(ActionKey{Binding: "N"})
	if a.notice != "" {
		t.Fatalf("expected no notice on N, got %q", a.notice)
	}
	if fv.SearchStatus() != "1/2" {
		t.Fatalf("after N: SearchStatus = %q, want 1/2", fv.SearchStatus())
	}

	// Zero-match search is also shown in the footer as (0/0) without a redundant notice.
	a.Dispatch(ActionKey{Binding: "/"})
	typeInto(a, "zzz")
	a.Dispatch(ActionKey{Binding: "enter"})
	if a.notice != "" {
		t.Fatalf("expected no notice on 0-match Enter, got %q", a.notice)
	}
	a.Dispatch(ActionKey{Binding: "n"})
	if a.notice != "" {
		t.Fatalf("expected no notice on 0-match n, got %q", a.notice)
	}
	if _, frame := renderAppText(a, 80, 24); !strings.Contains(frame, "/zzz (0/0)") {
		t.Fatalf("expected footer to show /zzz (0/0):\n%s", frame)
	}

	// Invalid line number and past-end line jump warnings remain intact.
	a.Dispatch(ActionKey{Binding: ":"})
	typeInto(a, "abc")
	a.Dispatch(ActionKey{Binding: "enter"})
	if !strings.Contains(a.notice, "invalid line number") {
		t.Fatalf("expected invalid line number warning, got %q", a.notice)
	}

	a.notice = ""
	a.Dispatch(ActionKey{Binding: ":"})
	typeInto(a, "99")
	a.Dispatch(ActionKey{Binding: "enter"})
	if !strings.Contains(a.notice, "3 lines") {
		t.Fatalf("expected pastEnd warning, got %q", a.notice)
	}
}

func TestFileViewSecondSearchStartsFresh(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", "needle\nbar\nneedle\n"), 1)
	a.Dispatch(ActionKey{Binding: "/"})
	typeInto(a, "needle")
	a.Dispatch(ActionKey{Binding: "enter"})
	a.Dispatch(ActionKey{Binding: "/"})
	a.notice = ""
	if _, frame := renderAppText(a, 100, 24); strings.Contains(frame, "1/2") {
		t.Errorf("an empty search field counts the last query's matches:\n%s", frame)
	}
	a.Dispatch(ActionKey{Binding: "esc"})
	if fv.searchQuery != "needle" || len(fv.matches) != 2 {
		t.Errorf("leaving the field dropped the last search: %q, %d matches", fv.searchQuery, len(fv.matches))
	}
	a.Dispatch(ActionKey{Binding: "/"})
	typeInto(a, "bar")
	a.Dispatch(ActionKey{Binding: "enter"})
	if fv.searchQuery != "bar" || len(fv.matches) != 1 {
		t.Fatalf("the second search looked for %q and found %d", fv.searchQuery, len(fv.matches))
	}
}

func TestDecodeLatin1(t *testing.T) {
	for in, want := range map[string]string{
		"caf\xe9\n":                  "café\n",
		"na\xefve \xa31\tol\xe9\r\n": "naïve £1\tolé\r\n",
	} {
		if got, ok := DecodeLatin1([]byte(in)); !ok || got != want {
			t.Errorf("%q decodes to %q, %v; want %q", in, got, ok, want)
		}
	}
	for name, in := range map[string]string{
		"NUL":                      "caf\xe9\x00",
		"a control byte":           "caf\xe9\x01",
		"a C1 byte":                "caf\xe9\x9c",
		"mostly high bytes":        "\xff\xfe\xfd",
		"UTF-8 with one bad byte":  "caf\xc3\xa9 caf\xe9 and more plain text",
		"a UTF-16 byte order mark": "\xff\xfeplain words after it",
		"nothing":                  "",
	} {
		if got, ok := DecodeLatin1([]byte(in)); ok {
			t.Errorf("%s was read as text: %q", name, got)
		}
	}
}

func TestFileViewNamesAConvertedEncoding(t *testing.T) {
	res := textFile("f.txt", "café\n")
	res.Encoding = "Latin-1"
	a, _ := openTestFile(t, res, 1)
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "Latin-1") {
		t.Fatalf("the header does not say the text was converted:\n%s", frame)
	}
}

func TestFileViewEnterOnAnEmptySearchKeepsTheLast(t *testing.T) {
	a, fv := openTestFile(t, textFile("f.txt", "needle\nx\nneedle\n"), 1)
	a.Dispatch(ActionKey{Binding: "/"})
	typeInto(a, "nee")
	a.Dispatch(ActionKey{Binding: "enter"})
	a.Dispatch(ActionKey{Binding: "/"})
	a.Dispatch(ActionKey{Binding: "enter"})
	if fv.searchQuery != "nee" || len(fv.matches) != 2 {
		t.Fatalf("the last search is now %q with %d matches", fv.searchQuery, len(fv.matches))
	}
	a.Dispatch(ActionKey{Binding: "n"})
	if fv.SearchStatus() != "2/2" {
		t.Fatalf("after n: SearchStatus = %q, want 2/2", fv.SearchStatus())
	}
	if a.notice != "" {
		t.Fatalf("expected no redundant search notice on n, got %q", a.notice)
	}
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "/nee (2/2)") {
		t.Fatalf("expected footer to show /nee (2/2):\n%s", frame)
	}
}

// Columns are counted as the row is drawn, by the character and not the rune:
// a sign with a variation selector and a keycap are two columns wide.
func TestFileViewSearchPansPastEmoji(t *testing.T) {
	for _, tc := range []struct{ path, before, after string }{
		{"f.md", "⚠️", ""},
		{"f.md", "❤️", ""},
		{"f.txt", "1️⃣", ""},
		// Digits are a token of their own in code.
		{"f.py", "1️⃣", ""},
		// The last column is the ellipsis of a line that goes on.
		{"f.txt", "x", " and more words after it"},
	} {
		for n := 1; n < 200; n++ {
			a, fv := openTestFile(t, textFile(tc.path, strings.Repeat(tc.before, n)+"needle"+tc.after+"\n"), 1)
			fv.UpdateSearch("needle")
			if _, frame := renderAppText(a, 100, 24); !strings.Contains(strings.Split(frame, "\n")[4], "needle") {
				t.Errorf("%q x%d in %s: the match is off screen, column %d", tc.before, n, tc.path, fv.colOffset)
				break
			}
		}
	}
	// Each keycap before the last match is a match in part, and highlighted.
	a, fv := openTestFile(t, textFile("f.txt", strings.Repeat("1️⃣", 90)+" 1Q\n"), 1)
	fv.UpdateSearch("1")
	fv.StepMatch(-1)
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, " 1Q") {
		t.Errorf("the match after 90 others is off screen, column %d:\n%s", fv.colOffset, frame)
	}
}

func TestFileViewHighlightKeepsCharactersWhole(t *testing.T) {
	plain, match := render.Style{}, render.Style{Attrs: render.Bold}
	line := joinClusters(applyLineMatchHighlights(render.Styled("a1️⃣b", plain),
		eachMatch([]fileViewMatch{{runeStart: 1, runeEnd: 2}}), false, fileViewMatch{}, match, match))
	if len(line) != 3 || line[1].Text != "1️⃣" || line[1].Style != match || line[2].Style != plain {
		t.Fatalf("the highlight splits a character: %+v", line)
	}
}

// The part shown is measured as it is in the file, not as converted.
func TestFileViewBannerCountsBytesOfTheFile(t *testing.T) {
	res := FileReadResult{Path: "f.txt", Content: strings.Repeat("café crème\n", 47663), Size: 528000,
		Read: 512 << 10, Truncated: true, Encoding: "Latin-1"}
	a, _ := openTestFile(t, res, 1)
	if _, frame := renderAppText(a, 100, 24); !strings.Contains(frame, "showing first 512.0 KiB of 515.6 KiB") {
		t.Fatalf("the banner does not say how much was read:\n%s", frame)
	}
}
