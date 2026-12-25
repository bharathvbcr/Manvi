package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// replyApp is an app whose current session holds one reply.
func replyApp(t *testing.T, text string) *App {
	t.Helper()
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the test app has no current session")
	}
	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: text})
	return a
}

// copied is the text of the single copy among fx, or "" when there is none.
func copied(fx []Effect) string {
	if len(fx) != 1 {
		return ""
	}
	cp, ok := fx[0].(EffectCopy)
	if !ok {
		return ""
	}
	return cp.Text
}

// dragCopy drags from one cell to another and returns what the release copies.
func dragCopy(a *App, x0, y0, x1, y1 int) string {
	a.clickCount = 0 // never the second click of a double-click
	a.Dispatch(ActionClick{X: x0, Y: y0, Button: 1})
	a.Dispatch(ActionMotion{X: x1, Y: y1, Button: 1})
	return copied(a.Dispatch(ActionRelease{X: x1, Y: y1, Button: 1}))
}

// clickCopy clicks n times on one cell and returns what the last release copies.
func clickCopy(a *App, x, y, n int) string {
	var fx []Effect
	for i := 0; i < n; i++ {
		a.Dispatch(ActionClick{X: x, Y: y, Button: 1})
		fx = a.Dispatch(ActionRelease{X: x, Y: y, Button: 1})
	}
	return copied(fx)
}

func TestReleaseWithoutADragCopiesNothing(t *testing.T) {
	a := replyApp(t, "alpha first line\n\n```bash\nmake deploy\n```")
	y := -1
	for i, r := range screen(a, 100, 30) {
		if strings.Contains(r, "alpha") {
			y = i
		}
	}
	if got := dragCopy(a, 3, y, 7, y); got != "alp" {
		t.Fatalf("drag copied %q", got)
	}
	key(a, "Y")
	screen(a, 100, 30)
	if a.overlay == nil {
		t.Fatal("Y did not open the copy menu")
	}
	r := a.overlay.list.Rect()
	for click := 0; click < 2; click++ { // highlight "Last reply", then accept it
		a.Dispatch(ActionClick{X: r.X + 2, Y: r.Y + 2, Button: 1})
		if fx := a.Dispatch(ActionRelease{X: r.X + 2, Y: r.Y + 2, Button: 1}); len(fx) != 0 {
			t.Errorf("click %d: release re-copied the old selection over the clipboard: %#v", click+1, fx)
		}
	}
}

// sideBySideApp draws one unfolded edit wide enough for BEFORE | AFTER.
func sideBySideApp(t *testing.T, before, after string) (*App, []string) {
	t.Helper()
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the test app has no current session")
	}
	appendRan(v, toolStartEvent("patch_file", "p1", map[string]any{"path": "a.go",
		"target_content": before, "replacement_content": after}))
	for _, e := range v.Scroll.entries {
		e.Folded, e.foldSet = false, true
		e.Invalidate()
	}
	v.Scroll.touch()
	return a, screen(a, 140, 30)
}

func TestSideBySideDiffDragCopiesOneSide(t *testing.T) {
	a, rows := sideBySideApp(t, "x := 1\ny := 2\nz := 3", "x := 1\ny := 20\nz := 30")
	y, left, right := -1, -1, -1
	for i, r := range rows {
		if j := strings.Index(r, "y := 20"); j >= 0 {
			y, left, right = i, render.StringWidth(r[:strings.Index(r, "y := 2")]), render.StringWidth(r[:j])
		}
	}
	if y < 0 || left == right {
		t.Fatalf("no side-by-side diff:\n%s", strings.Join(rows, "\n"))
	}
	for _, tc := range []struct {
		name           string
		x0, y0, x1, y1 int
		want           string
	}{
		{"before", left, y, left + 5, y + 1, "y := 2\nz := 3"},
		{"after", right, y, right + 6, y + 1, "y := 20\nz := 30"},
		{"after, upward", right + 6, y + 1, right, y, "y := 20\nz := 30"},
		{"after, upward into before", right + 6, y + 1, left, y, "y := 20\nz := 30"},
		{"before, on into after", left, y, right + 6, y + 1, "y := 2\nz := 3"},
		{"after, from its header", right, y - 2, right + 6, y + 1, "x := 1\ny := 20\nz := 30"},
	} {
		if got := dragCopy(a, tc.x0, tc.y0, tc.x1, tc.y1); got != tc.want {
			t.Errorf("%s: copied %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := clickCopy(a, right+5, y, 3); got != "y := 20" {
		t.Errorf("triple-click copied %q", got)
	}
}

// A line that wraps on one side only must not break or blank the other side.
func TestSideBySideDiffDragJoinsItsOwnWraps(t *testing.T) {
	long := "return compute(firstParameter, secondParameter, thirdParameter, fourthParameter, fifthParameter)"
	before, after := "a := 1\nreturn 0\nb := 2", "a := 1\n"+long+"\nnew := 3\nb := 2"
	a, rows := sideBySideApp(t, before, after)
	top, bottom, left, right := -1, -1, -1, -1
	for i, r := range rows {
		if j := strings.Index(r, "a := 1"); j >= 0 {
			top, left, right = i, render.StringWidth(r[:j]), render.StringWidth(r[:strings.LastIndex(r, "a := 1")])
		}
		if strings.Contains(r, "b := 2") {
			bottom = i
		}
	}
	if top < 0 || left == right || bottom-top < 4 {
		t.Fatalf("no wrapped side-by-side diff:\n%s", strings.Join(rows, "\n"))
	}
	if got := dragCopy(a, left, top, left+20, bottom); got != before {
		t.Errorf("before: copied %q, want %q", got, before)
	}
	if got := dragCopy(a, right, top, right+20, bottom); got != after {
		t.Errorf("after: copied %q, want %q", got, after)
	}
	// The highlight covers what is copied and nothing on the other side.
	b := render.NewBuffer(140, 30)
	a.Draw(b)
	plain := b.Cell(left, bottom).Style.Bg
	if b.Cell(right, bottom).Style.Bg == plain {
		t.Error("the copied side is not highlighted")
	}
	if b.Cell(left, bottom-1).Style.Bg != plain {
		t.Error("the other side is highlighted")
	}
}

func TestDoubleClickCopiesWholeURL(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("path/", 25) + "end?a=1&b=%20#x"
	for _, tc := range []struct{ text, want string }{
		{"see https://example.com/a/b?x=1&y=2#frag ok", "https://example.com/a/b?x=1&y=2#frag"},
		{"see " + long + " ok", long},
		{"see https://example.com/a?b=(c). Then", "https://example.com/a?b=(c)"},
		{"see (https://example.com/a?b=c), then", "https://example.com/a?b=c"},
		{"a \"https://example.com/a?b=c\" quoted", "https://example.com/a?b=c"},
	} {
		a := replyApp(t, tc.text)
		var on []int
		for i, r := range screen(a, 80, 30) {
			if strings.Contains(r, "example.com") || strings.Contains(r, "path/") {
				on = append(on, i)
			}
		}
		if len(on) == 0 {
			t.Fatalf("%q is not drawn", tc.text)
		}
		// On any of its rows.
		for _, y := range on {
			if got := clickCopy(a, 15, y, 2); got != tc.want {
				t.Errorf("row %d: double-click copied %q, want %q", y, got, tc.want)
			}
			screen(a, 80, 30)
			a.clickCount = 0
		}
	}
}

func TestDragOverCodeBlockLeavesOutTheLanguageLabel(t *testing.T) {
	a := replyApp(t, "Run:\n\n```bash\nmake deploy\nmake verify\n```")
	top, bottom := -1, -1
	for i, r := range screen(a, 80, 30) {
		if strings.HasSuffix(strings.TrimSpace(r), "bash") {
			top = i
		}
		if strings.Contains(r, "make verify") {
			bottom = i
		}
	}
	if top < 0 || bottom < 0 {
		t.Fatal("the code block is not drawn")
	}
	if got := dragCopy(a, 3, top, 70, bottom); got != "make deploy\nmake verify" {
		t.Errorf("copied %q", got)
	}
	if got := dragCopy(a, 3, top-2, 70, bottom); got != "Run:\n\nmake deploy\nmake verify" {
		t.Errorf("from the line above: copied %q", got)
	}
	if got := dragCopy(a, 3, top, 70, top); got != "bash" {
		t.Errorf("the label alone: copied %q", got)
	}
}

func TestDragKeepsBlanksDroppedAtAWrap(t *testing.T) {
	for _, code := range []string{
		"data:\n        " + strings.Repeat("abcdef", 14),
		"printf '" + strings.Repeat("x", 58) + "      end'",
		"printf '" + strings.Repeat("x", 63) + "      end'",
	} {
		a := replyApp(t, "```yaml\n"+code+"\n```")
		top, bottom := -1, -1
		for i, r := range screen(a, 80, 30) {
			if strings.HasSuffix(strings.TrimSpace(r), "yaml") {
				top = i + 1
			}
			if strings.Contains(r, "end'") || strings.Contains(r, "abcdef") {
				bottom = i
			}
		}
		if got := dragCopy(a, 3, top, 77, bottom); got != code {
			t.Errorf("copied %q\nwant %q", got, code)
		}
	}
}

// Every width must give a line back exactly, blanks in separate spans included.
func TestWrapMetaRestoresRunsOfBlanks(t *testing.T) {
	var l render.Line
	for i, p := range []string{"    lead", "  ", "   ", "two", " ", " ", strings.Repeat("long", 9), "      ", "日本語", "   ", "end"} {
		l = l.Append(p, render.Style{Attrs: render.Attr(i % 2)})
	}
	for w := 2; w < l.Width()+2; w++ {
		lines, meta := wrapLineMeta(l, w)
		refs := make([]rowRef, len(lines))
		for i := range lines {
			refs[i] = rowRef{line: lines[i], softWrapped: meta[i].softWrapped,
				softWrapSpace: meta[i].softWrapSpace, wrapSpaces: meta[i].wrapSpaces}
		}
		var sel TextSelection
		sel.Begin(0, 0)
		sel.Update(len(refs), w)
		want := l.Text()
		if w < 4 { // an indentation wider than the pane has no row to stand on
			want = strings.TrimLeft(want, " ")
		}
		if got := sel.Extract(refs); got != want {
			t.Errorf("width %d: got %q, want %q", w, got, want)
		}
	}
}

// Rows kept while a line streams record the same blanks as a whole render.
func TestStreamedLineKeepsBlanksDroppedAtAWrap(t *testing.T) {
	text := strings.Repeat("some words     then more  and   again ", 30) + "end"
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the test app has no current session")
	}
	for i := 0; i < len(text); i += 7 {
		v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: text[i:min(i+7, len(text))]})
		v.Scroll.rows(a.Theme, 80)
	}
	rows := v.Scroll.rows(a.Theme, 80)
	var sel TextSelection
	sel.Begin(0, 0)
	sel.Update(len(rows)-1, 79)
	if got := sel.Extract(rows); got != text {
		t.Errorf("copied %q\nwant %q", got, text)
	}
}
