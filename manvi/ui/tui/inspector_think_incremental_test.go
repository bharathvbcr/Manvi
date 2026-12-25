package tui

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func fullThinkLinesReference(text string, th Theme, width int) []render.Line {
	shown, rest := capRendered(text)
	lines := renderReasoningMarkdown(shown, th, width, th.Muted().With(render.Italic))
	if rest != "" {
		lines = append(lines, render.WrapText(omittedMarker(rest), width, th.Subtle())...)
	}
	return lines
}

// liveThinkLinesReference is the same for a live thought, which past the cap is
// drawn from where the tab's window starts.
func liveThinkLinesReference(t *testing.T, ins *Inspector, text string, th Theme, width int) []render.Line {
	t.Helper()
	start := ins.cache.thinkStart
	if _, rest := capRendered(text); (rest != "") != (start > 0) {
		t.Fatalf("%d bytes are drawn from byte %d", len(text), start)
	}
	if _, rest := capRendered(text[start:]); rest != "" {
		t.Fatalf("%d bytes are drawn from byte %d, which is over the cap", len(text), start)
	}
	lines := renderReasoningMarkdown(text[start:], th, width, th.Muted().With(render.Italic))
	if start > 0 {
		lines = append(render.WrapText(earlierMarker(text[:start]), width, th.Subtle()), lines...)
	}
	return lines
}

func assertRenderLinesEqual(t *testing.T, label string, got, want []render.Line) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: line count mismatch: got %d, want %d", label, len(got), len(want))
	}
	for i := range got {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("%s: line %d mismatch:\n got: %#v\nwant: %#v", label, i, got[i], want[i])
		}
	}
}

func TestIncrementalThinkWrapParity(t *testing.T) {
	t.Run("multiline_streaming_and_cache_invalidations", func(t *testing.T) {
		ins := NewInspector()
		e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
		deltas := []string{
			"First",
			" line still growing",
			" with words that wrap across narrow columns.",
			"\n",
			"Second line",
			"\n\nFourth line after blank",
			"\nFifth line\nSixth line\n",
			"Seventh",
			" tail",
		}
		th := Dark()
		for step, d := range deltas {
			e.Body.WriteString(d)
			got := ins.cachedThinkLines(e, th, 24)
			want := fullThinkLinesReference(e.text(), th, 24)
			assertRenderLinesEqual(t, "step "+itoa(step), got, want)
		}

		// Width change must invalidate cleanly and match full wrap.
		got := ins.cachedThinkLines(e, th, 15)
		assertRenderLinesEqual(t, "width change", got, fullThinkLinesReference(e.text(), th, 15))

		// Theme switch must invalidate cleanly and match full wrap.
		light := Light()
		got = ins.cachedThinkLines(e, light, 15)
		assertRenderLinesEqual(t, "theme switch", got, fullThinkLinesReference(e.text(), light, 15))

		// Unicode flag change must invalidate cleanly.
		asciiLight := light
		asciiLight.Unicode = !light.Unicode
		got = ins.cachedThinkLines(e, asciiLight, 15)
		assertRenderLinesEqual(t, "unicode flip", got, fullThinkLinesReference(e.text(), asciiLight, 15))
		if ins.cache.thinkUnicode != asciiLight.Unicode {
			t.Fatalf("thinkUnicode = %v, want %v", ins.cache.thinkUnicode, asciiLight.Unicode)
		}

		// Switching target entry pointer must invalidate cleanly.
		e2 := &Entry{Event: ui.Event{Kind: ui.KindReasoning, Text: "Different thought\nline two"}, live: true}
		e2.Body.WriteString(e2.Event.Text)
		got = ins.cachedThinkLines(e2, asciiLight, 15)
		assertRenderLinesEqual(t, "entry switch", got, fullThinkLinesReference(e2.text(), asciiLight, 15))
	})

	t.Run("single_unbroken_line_past_64KiB", func(t *testing.T) {
		ins := NewInspector()
		e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
		th := Dark()
		chunk := strings.Repeat("abcdefghij", 400) // 4000 bytes, no newlines
		for i := 0; i < 18; i++ {                  // 72,000 bytes > 64 KiB
			e.Body.WriteString(chunk)
			got := ins.cachedThinkLines(e, th, 40)
			want := liveThinkLinesReference(t, ins, e.text(), th, 40)
			assertRenderLinesEqual(t, "single-line chunk "+itoa(i), got, want)
		}
	})

	t.Run("unicode_and_cjk_past_64KiB", func(t *testing.T) {
		ins := NewInspector()
		e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
		th := unicodeDark()
		// Mix CJK wide chars, emoji, and multi-byte UTF-8 across line and 64 KiB boundaries.
		unit := "日本語の思考テスト 🚀 café naïve résumé "
		for i := 0; i < 120; i++ {
			e.Body.WriteString(strings.Repeat(unit, 10))
			if i%3 == 0 {
				e.Body.WriteByte('\n')
			}
			got := ins.cachedThinkLines(e, th, 28)
			want := liveThinkLinesReference(t, ins, e.text(), th, 28)
			assertRenderLinesEqual(t, "unicode step "+itoa(i), got, want)
		}
	})

	t.Run("exact_2000_line_cap_boundary_shrink", func(t *testing.T) {
		ins := NewInspector()
		e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
		th := Dark()
		// Build exactly renderedMaxLines-1 lines with newlines first.
		for i := 0; i < renderedMaxLines-1; i++ {
			e.Body.WriteString("L" + itoa(i) + "\n")
		}
		got := ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "before 2000th newline", got, liveThinkLinesReference(t, ins, e.text(), th, 32))

		// Add the 2000th line ending with the 2000th newline (cut == len(text)-1 special case).
		e.Body.WriteString("L1999\n")
		got = ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "at 2000th newline", got, liveThinkLinesReference(t, ins, e.text(), th, 32))

		// Adding one more byte moves the window off the head of the text and puts
		// a marker there; prefix cache must invalidate cleanly.
		e.Body.WriteString("overflow-line")
		got = ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "after 2000th newline overflow", got, liveThinkLinesReference(t, ins, e.text(), th, 32))

		// Further deltas past the cap extend the window.
		e.Body.WriteString("\nanother overflow line\n")
		got = ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "further overflow", got, liveThinkLinesReference(t, ins, e.text(), th, 32))
	})

	t.Run("markdown_blocks_and_fences_streaming_parity", func(t *testing.T) {
		ins := NewInspector()
		e := &Entry{Event: ui.Event{Kind: ui.KindReasoning}, live: true}
		deltas := []string{
			"### ",
			"Investigating **root",
			" cause**\n",
			"- Check `entry.go`",
			" and **mdState**\n",
			"1. Verify `cachedThinkLines`\n",
			"> Quoted **note**\n",
			"```go\n",
			"func x() {}\n",
			"```\n",
			"| ColA | ColB |\n",
			"| --- | --- |\n",
			"| `a` | **b** |\n",
			"Trailing **bold**",
		}
		th := unicodeDark()
		for step, d := range deltas {
			e.Body.WriteString(d)
			got := ins.cachedThinkLines(e, th, 40)
			want := fullThinkLinesReference(e.text(), th, 40)
			assertRenderLinesEqual(t, "md step "+itoa(step), got, want)
		}
		var rendered strings.Builder
		for _, l := range ins.cachedThinkLines(e, th, 40) {
			rendered.WriteString(l.Text())
			rendered.WriteByte('\n')
		}
		out := rendered.String()
		for _, raw := range []string{"###", "**", "`"} {
			if strings.Contains(out, raw) {
				t.Fatalf("TabThink output leaked raw Markdown marker %q:\n%s", raw, out)
			}
		}
		for _, want := range []string{"Investigating root cause", "entry.go", "cachedThinkLines", "Quoted note", "Trailing bold"} {
			if !strings.Contains(out, want) {
				t.Fatalf("TabThink output missing %q:\n%s", want, out)
			}
		}
	})
}

func BenchmarkInspectorDrawThinkDelta(b *testing.B) {
	for _, priorLines := range []int{10, 800} {
		b.Run("priorLines="+itoa(priorLines), func(b *testing.B) {
			a, _ := newTestApp()
			a.adaptiveWork = true
			v := a.Current()
			v.Scroll.StackWork = true
			v.Inspector.Open = true
			v.Inspector.SetTab(TabThink)

			// Populate 50 prior edit steps.
			v.Scroll.Append(ui.Event{Kind: ui.KindTurnStart, Text: "refactor"})
			for i := 0; i < 50; i++ {
				id := "e" + itoa(i)
				v.Scroll.Append(ui.Event{
					Kind: ui.KindToolStart, CallID: id, Tool: "patch_file",
					Arguments: []byte(`{"path":"pkg/file_` + itoa(i) + `.go","target_content":"oldLine1\noldLine2\noldLine3","replacement_content":"newLine1\nnewLine2\nnewLine3\nnewLine4"}`),
				})
				v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, CallID: id, Tool: "patch_file", Text: "patched"})
			}

			var sb strings.Builder
			for i := 0; i < priorLines; i++ {
				sb.WriteString("Reasoning line " + itoa(i) + " analyzing architecture and invariants.\n")
			}
			v.Scroll.Append(ui.Event{Kind: ui.KindReasoning, Text: sb.String()})

			buf := render.NewBuffer(60, 40)
			r := buf.Bounds()
			th := Dark()
			v.Inspector.Draw(buf, r, th, v, false)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i%4 == 3 {
					v.Scroll.Append(ui.Event{Kind: ui.KindReasoning, Text: " token.\n"})
				} else {
					v.Scroll.Append(ui.Event{Kind: ui.KindReasoning, Text: " token"})
				}
				v.Inspector.Draw(buf, r, th, v, false)
			}
		})
	}
}
