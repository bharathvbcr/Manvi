package render

import "testing"

func TestLineSliceColsASCIIAndStyles(t *testing.T) {
	stA := Style{Fg: RGB(255, 0, 0)}
	stB := Style{Fg: RGB(0, 255, 0), Attrs: Bold}
	line := Line{
		{Text: "abcd", Style: stA, Link: "https://a.example"},
		{Text: "efgh", Style: stB, Link: "https://b.example"},
	}

	got := line.SliceCols(2, 4)
	if got.Text() != "cdef" {
		t.Fatalf("SliceCols(2, 4).Text() = %q, want %q", got.Text(), "cdef")
	}
	if got.Width() != 4 {
		t.Fatalf("SliceCols(2, 4).Width() = %d, want 4", got.Width())
	}
	if len(got) != 2 {
		t.Fatalf("SliceCols(2, 4) spans = %d, want 2", len(got))
	}
	if got[0].Text != "cd" || got[0].Style != stA || got[0].Link != "https://a.example" {
		t.Fatalf("span[0] = %+v, want cd with stA and link a", got[0])
	}
	if got[1].Text != "ef" || got[1].Style != stB || got[1].Link != "https://b.example" {
		t.Fatalf("span[1] = %+v, want ef with stB and link b", got[1])
	}

	if empty := line.SliceCols(8, 4); len(empty) != 0 {
		t.Fatalf("SliceCols past end = %+v, want nil", empty)
	}
	if empty := line.SliceCols(0, 0); len(empty) != 0 {
		t.Fatalf("SliceCols width=0 = %+v, want nil", empty)
	}
	if clamped := line.SliceCols(-3, 3); clamped.Text() != "abc" {
		t.Fatalf("SliceCols(-3, 3) = %q, want %q", clamped.Text(), "abc")
	}
}

func TestLineSliceColsWideRunesBoundarySplitting(t *testing.T) {
	st := Style{Fg: RGB(10, 20, 30)}
	// Each CJK character is 2 display columns wide: あ=[0,2), い=[2,4), う=[4,6).
	line := Styled("あいう", st)

	cases := []struct {
		offset int
		width  int
		want   string
		wantW  int
	}{
		{0, 6, "あいう", 6},
		{0, 3, "あ ", 3}, // い straddles right edge
		{1, 3, " い", 3}, // あ straddles left edge
		{1, 2, "  ", 2}, // あ straddles left, い straddles right
		{2, 4, "いう", 4},
		{5, 3, " ", 1}, // う straddles left edge at end
		{6, 3, "", 0},
		{1, 1, " ", 1}, // single column inside wide rune
	}

	for _, tc := range cases {
		got := line.SliceCols(tc.offset, tc.width)
		if got.Text() != tc.want || got.Width() != tc.wantW {
			t.Errorf("SliceCols(%d, %d) = %q (w=%d), want %q (w=%d)",
				tc.offset, tc.width, got.Text(), got.Width(), tc.want, tc.wantW)
		}
		for _, s := range got {
			if s.Style != st {
				t.Errorf("SliceCols(%d, %d) lost style: got %+v, want %+v", tc.offset, tc.width, s.Style, st)
			}
		}
	}
}

func TestLineSliceColsCombiningMarks(t *testing.T) {
	st := Style{Fg: RGB(200, 200, 200)}
	// "e\u0301" is 1 display column ('e' + combining acute).
	line := Styled("ae\u0301b", st)

	if got := line.SliceCols(1, 1).Text(); got != "e\u0301" {
		t.Fatalf("SliceCols(1, 1) = %q, want %q", got, "e\u0301")
	}
	if got := line.SliceCols(2, 1).Text(); got != "b" {
		t.Fatalf("SliceCols(2, 1) = %q, want %q (combining mark must not leak into next col)", got, "b")
	}
}
