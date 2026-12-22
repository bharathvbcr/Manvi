package render

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestGraphemeBreakConformanceUnicode16 verifies nextGrapheme against every
// test vector in the official Unicode 16.0.0 GraphemeBreakTest.txt suite.
func TestGraphemeBreakConformanceUnicode16(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "GraphemeBreakTest.txt"))
	if err != nil {
		t.Fatalf("open GraphemeBreakTest.txt: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close GraphemeBreakTest.txt: %v", err)
		}
	}()

	sc := bufio.NewScanner(f)
	lineNo := 0
	tested := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// Parse sequence of "÷" / "×" and hex code points.
		fields := strings.Fields(line)
		var wantClusters []string
		var cur strings.Builder
		var full strings.Builder
		for _, tok := range fields {
			switch tok {
			case "÷":
				if cur.Len() > 0 {
					wantClusters = append(wantClusters, cur.String())
					cur.Reset()
				}
			case "×":
				// continue current cluster
			default:
				cp, err := strconv.ParseInt(tok, 16, 32)
				if err != nil {
					t.Fatalf("line %d: parse %q: %v", lineNo, tok, err)
				}
				r := rune(cp)
				cur.WriteRune(r)
				full.WriteRune(r)
			}
		}
		if cur.Len() > 0 {
			wantClusters = append(wantClusters, cur.String())
		}

		input := full.String()
		var gotClusters []string
		for rest := input; len(rest) > 0; {
			c, next := nextGrapheme(rest)
			if len(c) == 0 {
				t.Fatalf("line %d: nextGrapheme returned empty cluster on %q", lineNo, rest)
			}
			gotClusters = append(gotClusters, c)
			rest = next
		}

		if len(gotClusters) != len(wantClusters) {
			t.Fatalf("line %d (%s): got %d clusters %+q, want %d clusters %+q",
				lineNo, line, len(gotClusters), gotClusters, len(wantClusters), wantClusters)
		}
		for i := range wantClusters {
			if gotClusters[i] != wantClusters[i] {
				t.Fatalf("line %d (%s): cluster %d = %+q, want %+q",
					lineNo, line, i, gotClusters[i], wantClusters[i])
			}
		}
		tested++
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan GraphemeBreakTest.txt: %v", err)
	}
	if tested < 600 {
		t.Fatalf("expected at least 600 conformance vectors, ran %d", tested)
	}
	t.Logf("verified %d Unicode 16.0.0 GraphemeBreakTest.txt vectors", tested)
}

func TestNextGraphemeZeroAllocs(t *testing.T) {
	samples := []string{
		"hello world 1234567890",
		"👨‍👩‍👧‍👦👍🏽⚠️🇺🇸漢字e\u0301",
	}
	for _, s := range samples {
		allocs := testing.AllocsPerRun(50, func() {
			for rest := s; len(rest) > 0; {
				_, rest = nextGrapheme(rest)
			}
		})
		if allocs != 0 {
			t.Errorf("nextGrapheme(%q) allocated %.1f times, want 0", s, allocs)
		}
	}
}

func TestStringWidthUnicode16AndClusters(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"zwj technologist", "\U0001F468\u200D\U0001F4BB", 2},
		{"zwj family", "\U0001F468\u200D\U0001F469\u200D\U0001F467\u200D\U0001F466", 2},
		{"skin tone thumbs up", "\U0001F44D\U0001F3FD", 2},
		{"standalone skin tone not wide", "\U0001F3FD", 1},
		{"vs16 warning", "\u26A0\uFE0F", 2},
		{"vs16 heart", "\u2764\uFE0F", 2},
		{"vs15 text heart", "\u2764\uFE0E", 1},
		{"regional indicator US flag", "\U0001F1FA\U0001F1F8", 2},
		{"two flags", "\U0001F1FA\U0001F1F8\U0001F1EF\U0001F1F5", 4},
		{"unicode 15 wireless", "\U0001F6DC", 2},
		{"unicode 14 pouring liquid", "\U0001FAD7", 2},
		{"unicode 15 ginger", "\U0001FADA", 2},
		{"unicode 16 splatter", "\U0001FADF", 2},
		{"unicode 14 melting face", "\U0001FAE0", 2},
		{"unicode 16 bags under eyes", "\U0001FAE9", 2},
		{"unicode 15 pushing hand", "\U0001FAF8", 2},
		{"keycap 1", "1\uFE0F\u20E3", 2},
		{"mixed row", "a \U0001F468\u200D\U0001F4BB \U0001F44D\U0001F3FD \u26A0\uFE0F \U0001F1FA\U0001F1F8 b", 1 + 1 + 2 + 1 + 2 + 1 + 2 + 1 + 2 + 1 + 1},
	}
	for _, tc := range cases {
		if got := StringWidth(tc.in); got != tc.want {
			t.Errorf("%s: StringWidth(%+q) = %d, want %d", tc.name, tc.in, got, tc.want)
		}
	}
	// Skin-tone modifiers U+1F3FB..U+1F3FF must not be in standalone wideRanges.
	for r := rune(0x1F3FB); r <= 0x1F3FF; r++ {
		if got := RuneWidth(r); got == 2 {
			t.Errorf("RuneWidth(%#U) = 2, want != 2 (removed from standalone wideRanges)", r)
		}
	}
}

func TestTruncateWidthPreservesClusters(t *testing.T) {
	// Never split a ZWJ emoji, VS16 emoji, skin-tone emoji, or Regional Indicator flag pair.
	s := "\U0001F1FA\U0001F1F8\U0001F468\u200D\U0001F4BB"
	if got := TruncateWidth(s, 3, "…"); got != "\U0001F1FA\U0001F1F8…" {
		t.Fatalf("TruncateWidth(%+q, 3, …) = %+q, want flag + ellipsis", s, got)
	}
	if got := TruncateWidth("\u26A0\uFE0Fok", 2, ""); got != "\u26A0\uFE0F" {
		t.Fatalf("TruncateWidth(VS16+ok, 2) = %+q, want VS16 cluster", got)
	}
}

func TestBufferAndPainterSynchronizeTwoColumnClusters(t *testing.T) {
	clusters := []struct {
		name string
		seq  string
	}{
		{"zwj", "\U0001F468\u200D\U0001F4BB"},
		{"skin tone", "\U0001F44D\U0001F3FD"},
		{"vs16", "\u26A0\uFE0F"},
		{"flag", "\U0001F1FA\U0001F1F8"},
		{"unicode 15", "\U0001F6DC"},
		{"unicode 16", "\U0001FAE9"},
	}

	for _, tc := range clusters {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPainter(20, 1, NoColor)
			n := p.Buffer().SetString(0, 0, tc.seq+"|", Plain)
			if n != 3 {
				t.Fatalf("SetString consumed %d columns, want 3", n)
			}
			c0 := p.Buffer().Cell(0, 0)
			c1 := p.Buffer().Cell(1, 0)
			c2 := p.Buffer().Cell(2, 0)
			if c0.IsContinuation() {
				t.Fatalf("col 0 should be base cell, got continuation")
			}
			if !c1.IsContinuation() {
				t.Fatalf("col 1 should be continuation cell, got %+v", c1)
			}
			if c2.R != '|' {
				t.Fatalf("col 2 = %q, want '|'", c2.R)
			}

			var out bytes.Buffer
			if err := p.Flush(&out, Cursor{}); err != nil {
				t.Fatalf("frame 1 flush: %v", err)
			}
			if !strings.Contains(out.String(), tc.seq+"|") {
				t.Fatalf("frame 1 output missing %+q: %q", tc.seq+"|", out.String())
			}

			// Idle second frame must write zero bytes (prev buffer synchronized on continuation cell).
			out.Reset()
			if err := p.Flush(&out, Cursor{}); err != nil {
				t.Fatalf("frame 2 flush: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("idle frame after %s wrote %d bytes: %q", tc.name, out.Len(), out.String())
			}

			// Mutating only col 2 must address col 3 (1-based) without repainting the cluster.
			p.Buffer().SetString(2, 0, "!", Plain)
			out.Reset()
			if err := p.Flush(&out, Cursor{}); err != nil {
				t.Fatalf("frame 3 flush: %v", err)
			}
			if !strings.Contains(out.String(), "\x1b[1;3H") || !strings.Contains(out.String(), "!") || strings.Contains(out.String(), tc.seq) {
				t.Fatalf("frame 3 did not position '|'->'!' at col 3 (1-based) without repainting cluster: %q", out.String())
			}
		})
	}
}

func TestWrapMixedLatinCJKAndPaths(t *testing.T) {
	// Mixed Latin + CJK wraps smoothly at CJK boundaries without leaving empty space.
	lines := Styled("hello 世界你好", Plain).Wrap(10)
	if len(lines) != 2 || lines[0].Text() != "hello 世界" || lines[1].Text() != "你好" {
		t.Fatalf("mixed Latin/CJK wrap = %q, want [\"hello 世界\" \"你好\"]", linesText(lines))
	}

	// Long path breaks after '/', '-', or '?'.
	path := "https://example.com/alpha/beta-gamma/delta?query=1"
	wrapped := Styled(path, Plain).Wrap(22)
	for i, l := range wrapped {
		if l.Width() > 22 {
			t.Fatalf("path row %d exceeds width 22 (%d): %q", i, l.Width(), l.Text())
		}
	}
	if len(wrapped) < 3 {
		t.Fatalf("expected path to wrap into at least 3 rows, got %q", linesText(wrapped))
	}
	// First row should end on a soft delimiter ('/', '-', or '?'), not mid-word.
	first := wrapped[0].Text()
	lastChar := first[len(first)-1]
	if lastChar != '/' && lastChar != '-' && lastChar != '?' {
		t.Fatalf("expected first path row to break after '/', '-', or '?', got %q", first)
	}
	if strings.Join(linesText(wrapped), "") != path {
		t.Fatalf("path wrap lost characters: %q", linesText(wrapped))
	}

	// Styled spans and OSC 8 links are preserved across path and CJK breaks.
	url := "https://example.com/docs"
	styled := Styled("open ", Plain).AppendLink("src/ui/render/grapheme.go", url, Plain.With(Underline))
	sw := styled.Wrap(15)
	for i, wl := range sw {
		for _, sp := range wl {
			if strings.Contains(sp.Text, "src/") || strings.Contains(sp.Text, "grapheme.go") {
				if sp.Link != url || !sp.Style.Equal(Plain.With(Underline)) {
					t.Fatalf("row %d span %+v lost style or link", i, sp)
				}
			}
		}
	}

	// Hard break (scanCut) never splits Regional Indicator flag pairs or multi-rune emoji.
	flags := "\U0001F1FA\U0001F1F8\U0001F1EF\U0001F1F5\U0001F1EC\U0001F1E7"
	fw := Styled(flags, Plain).Wrap(3)
	if len(fw) != 3 {
		t.Fatalf("flag wrap at width 3 got %d rows: %+q", len(fw), linesText(fw))
	}
	wantFlags := []string{"\U0001F1FA\U0001F1F8", "\U0001F1EF\U0001F1F5", "\U0001F1EC\U0001F1E7"}
	for i, want := range wantFlags {
		if fw[i].Text() != want {
			t.Fatalf("flag row %d = %+q, want %+q", i, fw[i].Text(), want)
		}
	}
}

func linesText(lines []Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text()
	}
	return out
}
