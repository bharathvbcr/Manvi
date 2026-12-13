package tui

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func fullThinkLinesReference(text string, th Theme, width int) []render.Line {
	shown, rest := capRendered(text)
	lines := render.WrapText(shown, width, th.Muted().With(render.Italic))
	if rest != "" {
		lines = append(lines, render.WrapText(omittedMarker(rest), width, th.Subtle())...)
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
			want := fullThinkLinesReference(e.text(), th, 40)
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
			want := fullThinkLinesReference(e.text(), th, 28)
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
		assertRenderLinesEqual(t, "before 2000th newline", got, fullThinkLinesReference(e.text(), th, 32))

		// Add the 2000th line ending with the 2000th newline (cut == len(text)-1 special case).
		e.Body.WriteString("L1999\n")
		got = ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "at 2000th newline", got, fullThinkLinesReference(e.text(), th, 32))

		// Adding one more byte causes capRendered's shown to drop the trailing newline
		// and emit an omission marker; prefix cache must invalidate cleanly.
		e.Body.WriteString("overflow-line")
		got = ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "after 2000th newline overflow", got, fullThinkLinesReference(e.text(), th, 32))

		// Further deltas past the cap update only the omission marker.
		e.Body.WriteString("\nanother overflow line\n")
		got = ins.cachedThinkLines(e, th, 32)
		assertRenderLinesEqual(t, "further overflow", got, fullThinkLinesReference(e.text(), th, 32))
	})
}

func assertCapsulesMatchBuild(t *testing.T, label string, s *Scrollback) {
	t.Helper()
	if s.capsuleLen != len(s.entries) {
		t.Fatalf("%s: capsuleLen=%d, len(entries)=%d", label, s.capsuleLen, len(s.entries))
	}
	wantStarts := map[int]bool{}
	var lastStart int = -1
	for i := 0; i < len(s.entries); i++ {
		if !workEntry(s.entries[i]) {
			continue
		}
		end := i + 1
		for end < len(s.entries) && workEntry(s.entries[end]) {
			end++
		}
		wantStarts[i] = true
		if end == len(s.entries) {
			lastStart = i
		}
		want := buildWorkCapsule(s.entries, i, end)
		gotPtr, ok := s.capsules[i]
		if !ok || gotPtr == nil {
			t.Fatalf("%s: missing cached capsule for work run [%d, %d)", label, i, end)
		}
		got := *gotPtr
		if got.start != want.start || got.end != want.end {
			t.Fatalf("%s: capsule [%d,%d) range mismatch: got [%d,%d)", label, want.start, want.end, got.start, got.end)
		}
		if got.visible != want.visible {
			t.Fatalf("%s: capsule [%d,%d) visible mismatch: got %d, want %d", label, i, end, got.visible, want.visible)
		}
		if got.thoughts != want.thoughts || got.reads != want.reads || got.edits != want.edits ||
			got.runs != want.runs || got.searches != want.searches || got.other != want.other ||
			got.added != want.added || got.removed != want.removed {
			t.Fatalf("%s: capsule [%d,%d) counts mismatch:\n got: %+v\nwant: %+v", label, i, end, got, want)
		}
		if !reflect.DeepEqual(got.subagents, want.subagents) {
			t.Fatalf("%s: capsule [%d,%d) subagents mismatch: got %v, want %v", label, i, end, got.subagents, want.subagents)
		}
		if got.running != want.running || got.runningLabel != want.runningLabel {
			t.Fatalf("%s: capsule [%d,%d) running mismatch: got (%v, %q), want (%v, %q)", label, i, end, got.running, got.runningLabel, want.running, want.runningLabel)
		}
		if got.duration != want.duration {
			t.Fatalf("%s: capsule [%d,%d) duration mismatch: got %v, want %v", label, i, end, got.duration, want.duration)
		}
		if !reflect.DeepEqual(got.pinned, want.pinned) {
			t.Fatalf("%s: capsule [%d,%d) pinned mismatch: got %v, want %v", label, i, end, got.pinned, want.pinned)
		}
		th := Dark()
		for _, exp := range []bool{false, true} {
			gh := got.headerLine(th, 120, exp)
			wh := want.headerLine(th, 120, exp)
			if !reflect.DeepEqual(gh, wh) {
				t.Fatalf("%s: capsule [%d,%d) headerLine(expanded=%v) mismatch:\n got: %#v\nwant: %#v", label, i, end, exp, gh, wh)
			}
		}
		i = end - 1
	}
	for k := range s.capsules {
		if !wantStarts[k] {
			t.Fatalf("%s: stale cached capsule key %d not in %v", label, k, wantStarts)
		}
	}
	if lastStart >= 0 {
		if s.activeCapsule != s.capsules[lastStart] {
			t.Fatalf("%s: activeCapsule mismatch: got %p, want %p (start=%d)", label, s.activeCapsule, s.capsules[lastStart], lastStart)
		}
	} else if s.activeCapsule != nil {
		t.Fatalf("%s: activeCapsule=%+v, want nil when tail is not a workEntry", label, s.activeCapsule)
	}
}

func TestStatefulWorkCapsuleParity(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	events := []ui.Event{
		{Kind: ui.KindTurnStart, Text: "implement feature", At: t0},
		// Live reasoning + deltas
		{Kind: ui.KindReasoning, Text: "Step 1: ", At: t0.Add(1 * time.Second)},
		{Kind: ui.KindReasoning, Text: "read files\n", At: t0.Add(2 * time.Second)},
		{Kind: ui.KindReasoning, Text: "more detail", At: t0.Add(3 * time.Second)},
		// Adjacent read_file call + result (call absorbed)
		{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`), At: t0.Add(4 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c1", Tool: "read_file", Text: "package a\n", At: t0.Add(5 * time.Second)},
		// Adjacent patch_file call + succeeded result
		{Kind: ui.KindToolStart, CallID: "c2", Tool: "patch_file", Arguments: []byte(`{"path":"a.go","target_content":"old1\nold2","replacement_content":"new1\nnew2\nnew3"}`), At: t0.Add(6 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c2", Tool: "patch_file", Text: "patched a.go", At: t0.Add(7 * time.Second)},
		// Failed write_file call + error result (must NOT add editSize, result pinned)
		{Kind: ui.KindToolStart, CallID: "c3", Tool: "write_file", Arguments: []byte(`{"path":"b.go","content":"line1\nline2\n"}`), At: t0.Add(8 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c3", Tool: "write_file", Text: "permission denied", IsError: true, At: t0.Add(9 * time.Second)},
		// Non-adjacent patch_file with intervening policy + approval + approval done + restating result (result absorbed)
		{Kind: ui.KindToolStart, CallID: "c4", Tool: "patch_file", Arguments: []byte(`{"path":"c.go","target_content":"x := 1","replacement_content":"x := 2"}`), At: t0.Add(10 * time.Second)},
		{Kind: ui.KindPolicy, CallID: "c4", Text: "requires approval", Severity: "soft", At: t0.Add(11 * time.Second)},
		{Kind: ui.KindApproval, CallID: "c4", Text: "approve patch c.go?", At: t0.Add(12 * time.Second)},
		{Kind: ui.KindApprovalDone, CallID: "c4", Text: "approved", At: t0.Add(13 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c4", Tool: "patch_file", Text: "patched c.go (6 bytes)", At: t0.Add(14 * time.Second)},
		// Granted write_file
		{Kind: ui.KindToolStart, CallID: "c5", Tool: "write_file", Arguments: []byte(`{"path":"d.go","content":"a\nb\nc\n"}`), At: t0.Add(15 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c5", Tool: "write_file", Text: "wrote d.go", GrantID: "grant-1", At: t0.Add(16 * time.Second)},
		// Subagent + spawn_subagents + degraded exec_command
		{Kind: ui.KindToolStart, CallID: "c6", Tool: "spawn_subagents", At: t0.Add(17 * time.Second)},
		{Kind: ui.KindToolStart, CallID: "c7", Agent: "helper", Tool: "grep", Arguments: []byte(`{"query":"foo"}`), At: t0.Add(18 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c7", Agent: "helper", Tool: "grep", Text: "hit", At: t0.Add(19 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c6", Tool: "spawn_subagents", Text: "done", At: t0.Add(20 * time.Second)},
		{Kind: ui.KindToolStart, CallID: "c8", Tool: "exec_command", Arguments: []byte(`{"command":"go test"}`), At: t0.Add(21 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c8", Tool: "exec_command", Text: "ok", Degraded: []string{"lint"}, At: t0.Add(22 * time.Second)},
		// Unpaired tool result
		{Kind: ui.KindToolResult, Tool: "custom_mcp", Text: "unpaired output", At: t0.Add(23 * time.Second)},
		// ToolStart that stays open across a non-work KindNotice (cross-capsule pairing)
		{Kind: ui.KindToolStart, CallID: "c9", Tool: "patch_file", Arguments: []byte(`{"path":"e.go","target_content":"a","replacement_content":"b\nc"}`), At: t0.Add(24 * time.Second)},
		{Kind: ui.KindNotice, Text: "intervening notice", At: t0.Add(25 * time.Second)},
		{Kind: ui.KindToolResult, CallID: "c9", Tool: "patch_file", Text: "patched e.go", At: t0.Add(26 * time.Second)},
		// Slash command (not a work entry)
		{Kind: ui.KindToolStart, Tool: "/doctor", At: t0.Add(27 * time.Second)},
		{Kind: ui.KindToolResult, Tool: "/doctor", Text: "all good", At: t0.Add(28 * time.Second)},
		// Trailing live reasoning + TurnEnd settle
		{Kind: ui.KindReasoning, Text: "wrapping up", At: t0.Add(29 * time.Second)},
		{Kind: ui.KindReasoning, Text: " now", At: t0.Add(31 * time.Second)},
		{Kind: ui.KindTurnEnd, At: t0.Add(32 * time.Second)},
		{Kind: ui.KindText, Text: "Done!", At: t0.Add(33 * time.Second)},
	}

	for i, ev := range events {
		s.Append(ev)
		assertCapsulesMatchBuild(t, "event "+itoa(i)+" ("+string(ev.Kind)+")", s)
	}

	// Toggle StackWork off and back on; parity must hold.
	s.ToggleStackWork()
	assertCapsulesMatchBuild(t, "StackWork off", s)
	s.ToggleStackWork()
	assertCapsulesMatchBuild(t, "StackWork on", s)

	// Enforce MaxEntries eviction across both full-capsule drops and straddling-capsule drops.
	s.MaxEntries = len(s.entries) - 4
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "new turn thought", At: t0.Add(40 * time.Second)})
	assertCapsulesMatchBuild(t, "after straddling MaxEntries drop", s)

	for i := 0; i < 15; i++ {
		s.Append(ui.Event{Kind: ui.KindToolStart, CallID: "ev" + itoa(i), Tool: "read_file", Arguments: []byte(`{"path":"x.go"}`), At: t0.Add(time.Duration(41+i) * time.Second)})
		assertCapsulesMatchBuild(t, "evict start "+itoa(i), s)
		s.Append(ui.Event{Kind: ui.KindToolResult, CallID: "ev" + itoa(i), Tool: "read_file", Text: "ok", At: t0.Add(time.Duration(42+i) * time.Second)})
		assertCapsulesMatchBuild(t, "evict result "+itoa(i), s)
	}
}

func TestScrollbackCollapsedReasoningDeltaSkipsLayoutInvalidation(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "work"})
	for i := 0; i < 10; i++ {
		id := "p" + itoa(i)
		s.Append(ui.Event{
			Kind: ui.KindToolStart, CallID: id, Tool: "patch_file",
			Arguments: []byte(`{"path":"f.go","target_content":"a","replacement_content":"b\nc"}`),
		})
		s.Append(ui.Event{Kind: ui.KindToolResult, CallID: id, Tool: "patch_file", Text: "patched f.go"})
	}
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "thinking start"})

	buf := render.NewBuffer(160, 40)
	th := Dark()
	s.Draw(buf, buf.Bounds(), th, true)

	wantLen := len(s.entries)
	for k := range s.slots {
		if s.slots[k].used && s.slots[k].valid != wantLen {
			t.Fatalf("slot %d valid=%d before deltas, want %d", k, s.slots[k].valid, wantLen)
		}
	}

	// Stream 20 reasoning deltas while the enclosing capsule is collapsed:
	// layout slots must stay valid (no s.changed invalidation).
	for i := 0; i < 20; i++ {
		s.Append(ui.Event{Kind: ui.KindReasoning, Text: " delta " + itoa(i)})
		for k := range s.slots {
			if s.slots[k].used && s.slots[k].valid != wantLen {
				t.Fatalf("collapsed reasoning delta %d invalidated slot %d: valid=%d, want %d", i, k, s.slots[k].valid, wantLen)
			}
		}
	}

	// Expanding the capsule and streaming a delta MUST invalidate layout so the
	// visible expanded thought row updates.
	capStart := s.activeCapsule.start
	s.ToggleCapsule(capStart)
	s.Draw(buf, buf.Bounds(), th, true)
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: " visible delta"})
	invalidated := false
	for k := range s.slots {
		if s.slots[k].used && s.slots[k].valid < wantLen {
			invalidated = true
		}
	}
	if !invalidated {
		t.Fatal("expanded capsule reasoning delta did not invalidate layout")
	}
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

func BenchmarkScrollbackDrawReasoningDelta(b *testing.B) {
	for _, edits := range []int{5, 50} {
		b.Run("edits="+itoa(edits), func(b *testing.B) {
			s := NewScrollback()
			s.StackWork = true
			s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "refactor"})
			for i := 0; i < edits; i++ {
				id := "e" + itoa(i)
				s.Append(ui.Event{
					Kind: ui.KindToolStart, CallID: id, Tool: "patch_file",
					Arguments: []byte(`{"path":"pkg/file_` + itoa(i) + `.go","target_content":"oldLine1\noldLine2\noldLine3","replacement_content":"newLine1\nnewLine2\nnewLine3\nnewLine4"}`),
				})
				s.Append(ui.Event{Kind: ui.KindToolResult, CallID: id, Tool: "patch_file", Text: "patched"})
			}
			s.Append(ui.Event{Kind: ui.KindReasoning, Text: "analyzing next step"})

			buf := render.NewBuffer(160, 40)
			r := buf.Bounds()
			th := Dark()
			s.Draw(buf, r, th, true)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.Append(ui.Event{Kind: ui.KindReasoning, Text: " delta-chunk"})
				s.Draw(buf, r, th, true)
			}
		})
	}
}
