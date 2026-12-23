package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestDiffContractStepIncludesPendingAndResetsScroll(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()

	// 1. Applied edit.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"one.go","target_content":"a := 1\n","replacement_content":"a := 2\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "patch_file",
		Text: "patched one.go",
	}})
	// 2. Pending edit (no result yet).
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"two_pending.go","target_content":"b := 1\n","replacement_content":"b := 2\n"}`),
	}})

	// Applied-only editsOf must still exclude the pending edit.
	if got := len(editsOf(v.Scroll.Entries())); got != 1 {
		t.Fatalf("editsOf returned %d edits, want 1 (excluding pending)", got)
	}
	if got := len(inspectorEditsOf(v.Scroll.Entries())); got != 2 {
		t.Fatalf("inspectorEditsOf returned %d edits, want 2 (including pending)", got)
	}

	v.Inspector.Toggle()
	v.Inspector.SetTab(TabDiffs)
	v.Focus = CtxInspector
	v.Inspector.scroll = 7

	// Initially following latest (index 1, the pending edit).
	if label, _ := v.Inspector.CopyContent(v); !strings.Contains(label, "two_pending.go") {
		t.Fatalf("initial selected diff label = %q, want two_pending.go", label)
	}

	// Step left with 'h' -> reaches index 0 (one.go) and resets scroll to 0.
	a.Dispatch(ActionKey{Binding: "h"})
	if v.Inspector.diffIdx != 0 {
		t.Fatalf("after 'h', diffIdx = %d, want 0", v.Inspector.diffIdx)
	}
	if v.Inspector.scroll != 0 {
		t.Fatalf("after 'h', scroll = %d, want 0", v.Inspector.scroll)
	}
	if label, _ := v.Inspector.CopyContent(v); !strings.Contains(label, "one.go") {
		t.Fatalf("after 'h', selected diff label = %q, want one.go", label)
	}

	// Step right with 'l' -> returns to latest (-1, index 1 = two_pending.go) and resets scroll.
	v.Inspector.scroll = 5
	a.Dispatch(ActionKey{Binding: "l"})
	if v.Inspector.diffIdx != -1 {
		t.Fatalf("after 'l', diffIdx = %d, want -1 (following latest pending edit)", v.Inspector.diffIdx)
	}
	if v.Inspector.scroll != 0 {
		t.Fatalf("after 'l', scroll = %d, want 0", v.Inspector.scroll)
	}
	if label, _ := v.Inspector.CopyContent(v); !strings.Contains(label, "two_pending.go") {
		t.Fatalf("after 'l', selected diff label = %q, want two_pending.go", label)
	}

	// Also verify arrow keys left / right.
	a.Dispatch(ActionKey{Binding: "left"})
	if v.Inspector.diffIdx != 0 {
		t.Fatalf("after left, diffIdx = %d, want 0", v.Inspector.diffIdx)
	}
	a.Dispatch(ActionKey{Binding: "right"})
	if v.Inspector.diffIdx != -1 {
		t.Fatalf("after right, diffIdx = %d, want -1", v.Inspector.diffIdx)
	}
}

func TestDiffContractUnifiedFormatHeadersAndApplyCheck(t *testing.T) {
	// 1. Pure file creation (write_file without prior baseline).
	createDiff := formatUnifiedDiffText(fileEdit{
		Path:   "created.txt",
		Tool:   "write_file",
		Before: "",
		After:  "hello\nworld\n",
	})
	if !strings.HasPrefix(createDiff, "--- /dev/null\n+++ b/created.txt\n@@ -0,0 +1,2 @@\n+hello\n+world\n") {
		t.Fatalf("unexpected create diff:\n%s", createDiff)
	}

	// 2. Patch with start_line offset.
	offsetDiff := formatUnifiedDiffText(fileEdit{
		Path:      "main.go",
		Tool:      "patch_file",
		StartLine: 10,
		Before:    "line10\nold\nline12\n",
		After:     "line10\nnew\nline12\n",
	})
	if !strings.Contains(offsetDiff, "--- a/main.go\n+++ b/main.go\n@@ -10,3 +10,3 @@\n") {
		t.Fatalf("unexpected start_line offset diff:\n%s", offsetDiff)
	}

	// 3. Multi-hunk modification separated by > 4 unchanged lines.
	beforeMulti := strings.Join([]string{
		"L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8", "L9", "L10", "L11", "L12",
	}, "\n") + "\n"
	afterMulti := strings.Join([]string{
		"L1", "L2_CHANGED", "L3", "L4", "L5", "L6", "L7", "L8", "L9", "L10", "L11_CHANGED", "L12",
	}, "\n") + "\n"
	multiDiff := formatUnifiedDiffText(fileEdit{
		Path:        "multi.txt",
		Tool:        "write_file",
		Before:      beforeMulti,
		After:       afterMulti,
		HasBaseline: true,
	})
	if strings.Count(multiDiff, "@@ ") != 2 {
		t.Fatalf("expected 2 hunks in multi-hunk diff, got:\n%s", multiDiff)
	}
	if !strings.Contains(multiDiff, "@@ -1,4 +1,4 @@\n") || !strings.Contains(multiDiff, "@@ -9,4 +9,4 @@\n") {
		t.Fatalf("unexpected multi-hunk headers:\n%s", multiDiff)
	}

	// 4. File deletion with prior baseline.
	deleteDiff := formatUnifiedDiffText(fileEdit{
		Path:        "obsolete.txt",
		Tool:        "delete_file",
		Before:      "gone1\ngone2\n",
		After:       "",
		HasBaseline: true,
	})
	if !strings.HasPrefix(deleteDiff, "--- a/obsolete.txt\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-gone1\n-gone2\n") {
		t.Fatalf("unexpected delete diff:\n%s", deleteDiff)
	}

	// Validate with real git apply --check and patch --dry-run when available.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "multi.txt"), []byte(beforeMulti), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "obsolete.txt"), []byte("gone1\ngone2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if gitBin, err := exec.LookPath("git"); err == nil {
		initCmd := exec.CommandContext(t.Context(), gitBin, "init", "-q")
		initCmd.Dir = dir
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Fatalf("git init failed: %v\n%s", err, out)
		}
		for name, patchText := range map[string]string{
			"create": createDiff,
			"multi":  multiDiff,
			"delete": deleteDiff,
		} {
			cmd := exec.CommandContext(t.Context(), gitBin, "apply", "--check", "-")
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader(patchText)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git apply --check failed for %s:\n%s\noutput:\n%s", name, patchText, out)
			}
		}
	}

	if patchBin, err := exec.LookPath("patch"); err == nil {
		for name, patchText := range map[string]string{
			"create": createDiff,
			"multi":  multiDiff,
			"delete": deleteDiff,
		} {
			cmd := exec.CommandContext(t.Context(), patchBin, "--dry-run", "-p1")
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader(patchText)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("patch --dry-run failed for %s:\n%s\noutput:\n%s", name, patchText, out)
			}
		}
	}
}

func TestDiffContractRenderUnifiedWrapsWithLineNumbers(t *testing.T) {
	th := unicodeDark()
	longToken := "superLongIdentifierNameThatCannotBeTruncatedInNarrowDrawerColumns1234567890"
	ed := fileEdit{
		Path:      "narrow.go",
		Tool:      "patch_file",
		Added:     1,
		Removed:   1,
		StartLine: 15,
		Before:    "ctx1\noldValue := 1\nctx2\n",
		After:     "ctx1\nnewValue := " + longToken + "\nctx2\n",
	}

	for _, width := range []int{40, 68} {
		lines := renderEditDiff(ed, th, width, 0)
		if len(lines) < 5 {
			t.Fatalf("width %d: expected wrapped diff rows, got %d", width, len(lines))
		}
		var body []string
		for _, l := range lines {
			if w := l.Width(); w > width {
				t.Fatalf("width %d: rendered line overflows width (%d > %d): %q", width, w, width, l.Text())
			}
			body = append(body, l.Text())
		}
		joined := strings.Join(body, "\n")
		// Line numbers offset by start_line=15 (15, 16, 17) must appear.
		for _, num := range []string{"15", "16", "17"} {
			if !strings.Contains(joined, num) {
				t.Fatalf("width %d: missing line number %s in:\n%s", width, num, joined)
			}
		}
		// Zero clipped characters: the tail of longToken must appear across continuation rows.
		reconstructed := ""
		for _, l := range lines[1:] {
			txt := l.Text()
			// Strip leading vertical rule and gutter spaces to check full token continuity.
			reconstructed += strings.TrimSpace(strings.TrimPrefix(txt, th.Glyphs().VBar))
		}
		if !strings.Contains(reconstructed, longToken) {
			t.Fatalf("width %d: long token was clipped or lost:\n%s", width, joined)
		}
	}
}

func TestDiffContractDeleteAllowMultipleAndTranscriptBaseline(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()

	// 1. read_file followed by write_file overwrite -> should diff against read_file content.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "read_file",
		Arguments: []byte(`{"path":"overwritten.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "read_file",
		Text: "package main\nconst v = 1\n",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "write_file",
		Arguments: []byte(`{"path":"overwritten.go","content":"package main\nconst v = 2\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "write_file",
		Text: "wrote overwritten.go",
	}})

	// 2. write_file without any prior read_file/write_file -> explicit full-file write label.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "write_file",
		Arguments: []byte(`{"path":"brand_new.go","content":"package main\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "write_file",
		Text: "wrote brand_new.go",
	}})

	// 3. patch_file with allow_multiple: true -> non-zero per-match counts + /match marker.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "patch_file",
		Arguments: []byte(`{"path":"multi_patch.go","target_content":"foo()\n","replacement_content":"bar()\nbaz()\n","allow_multiple":true}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "patch_file",
		Text: "patched multi_patch.go",
	}})

	// 4. delete_file -> recognized with D badge and baseline from earlier read_file.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "read_file",
		Arguments: []byte(`{"path":"removed.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "read_file",
		Text: "package dead\nfunc unused() {}\n",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "delete_file",
		Arguments: []byte(`{"path":"removed.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult,
		Tool: "delete_file",
		Text: "deleted removed.go",
	}})

	eds := inspectorEditsOf(v.Scroll.Entries())
	if len(eds) != 4 {
		t.Fatalf("inspectorEditsOf returned %d edits, want 4", len(eds))
	}

	// Verify overwritten.go diffed against prior read_file (+1 -1, HasBaseline=true).
	if !eds[0].edit.HasBaseline || eds[0].edit.Before != "package main\nconst v = 1\n" {
		t.Fatalf("overwritten.go missing transcript baseline: %+v", eds[0].edit)
	}
	if eds[0].edit.Added != 1 || eds[0].edit.Removed != 1 {
		t.Fatalf("overwritten.go counts = +%d -%d, want +1 -1", eds[0].edit.Added, eds[0].edit.Removed)
	}

	// Verify brand_new.go has no baseline.
	if eds[1].edit.HasBaseline || eds[1].edit.Before != "" {
		t.Fatalf("brand_new.go unexpectedly has baseline: %+v", eds[1].edit)
	}

	// Verify multi_patch.go has non-zero per-match counts and AllowMultiple=true.
	if !eds[2].edit.AllowMultiple || eds[2].edit.Added != 2 || eds[2].edit.Removed != 1 {
		t.Fatalf("multi_patch.go = %+v, want AllowMultiple=true +2 -1", eds[2].edit)
	}

	// Verify removed.go is a delete_file with baseline from read_file.
	if eds[3].edit.Tool != "delete_file" || !eds[3].edit.HasBaseline || eds[3].edit.Removed != 2 {
		t.Fatalf("removed.go = %+v, want delete_file with Removed=2", eds[3].edit)
	}

	// Render Inspector TabDiffs and verify badges and labels.
	v.Inspector.Toggle()
	v.Inspector.SetTab(TabDiffs)
	p := render.NewPainter(140, 34, render.TrueColor)
	a.Draw(p.Buffer())
	frame := rectString(p.Buffer(), v.Inspector.rect)
	if !strings.Contains(frame, "D removed.go") {
		t.Fatalf("TabDiffs missing D badge for deleted file:\n%s", frame)
	}
	if !strings.Contains(frame, "+2 -1 /match") {
		t.Fatalf("TabDiffs missing per-match counts for allow_multiple patch:\n%s", frame)
	}

	// Select brand_new.go (index 1) and verify explicit full-file write label.
	v.Inspector.diffIdx = 1
	p2 := render.NewPainter(140, 34, render.TrueColor)
	a.Draw(p2.Buffer())
	frame2 := rectString(p2.Buffer(), v.Inspector.rect)
	if !strings.Contains(frame2, "full-file write") && !strings.Contains(frame2, "Full-file write") {
		t.Fatalf("TabDiffs missing explicit full-file write label for baseline-less write_file:\n%s", frame2)
	}
}

func TestDiffContractSideBySideUnicodeWidthAndWrapping(t *testing.T) {
	leftLong := "oldLongIdentifierAlphaBetaGammaDeltaEpsilonZetaEtaThetaIotaKappaLambda12345"
	rightLong := "newLongIdentifierOneTwoThreeFourFiveSixSevenEightNineTenElevenTwelve67890"
	ed := fileEdit{
		Path:      "wide.go",
		Tool:      "patch_file",
		Added:     1,
		Removed:   1,
		StartLine: 10,
		Before:    "ctxStart\n" + leftLong + "\nctxEnd\n",
		After:     "ctxStart\n" + rightLong + "\nctxEnd\n",
	}

	const width = 110
	// Display width of " │ " and " | " is 3, so colW must be (110 - 3) / 2 = 53 in both themes.
	wantColW := (width - 3) / 2

	asciiTh := unicodeDark()
	asciiTh.Unicode = false

	for _, tc := range []struct {
		name string
		th   Theme
		sep  string
	}{
		{name: "unicode", th: unicodeDark(), sep: " │ "},
		{name: "ascii", th: asciiTh, sep: " | "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := renderEditDiff(ed, tc.th, width, 0)
			if len(lines) < 6 {
				t.Fatalf("expected wrapped side-by-side rows, got %d", len(lines))
			}

			// Verify every row respects width.
			for i, l := range lines {
				if w := l.Width(); w > width {
					t.Fatalf("row %d overflows width (%d > %d): %q", i, w, width, l.Text())
				}
			}

			// Row 1 is the BEFORE │ AFTER header; separator must start at column wantColW.
			hdr := lines[1].Text()
			sepIdx := strings.Index(hdr, tc.sep)
			if sepIdx < 0 {
				t.Fatalf("header missing separator %q: %q", tc.sep, hdr)
			}
			if gotColW := render.StringWidth(hdr[:sepIdx]); gotColW != wantColW {
				t.Fatalf("side-by-side colW = %d, want %d (header=%q)", gotColW, wantColW, hdr)
			}

			// Collect left and right column contents across body rows to verify:
			// 1. Neither long token is truncated.
			// 2. Context row after the wrapped pair stays aligned on the same row.
			// 3. Deletion and addition styles persist across continuation rows.
			var leftJoined, rightJoined strings.Builder
			foundAlignedEnd := false
			delContStyled := false
			addContStyled := false
			for _, l := range lines[2:] {
				txt := l.Text()
				parts := strings.SplitN(txt, tc.sep, 2)
				if len(parts) != 2 {
					t.Fatalf("body row missing separator %q: %q", tc.sep, txt)
				}
				leftPart, rightPart := parts[0], parts[1]
				if got := render.StringWidth(leftPart); got != wantColW {
					t.Fatalf("left column width = %d, want %d in %q", got, wantColW, txt)
				}
				if strings.Contains(leftPart, "ctxEnd") && strings.Contains(rightPart, "ctxEnd") {
					foundAlignedEnd = true
				}
				leftJoined.WriteString(strings.TrimSpace(leftPart))
				rightJoined.WriteString(strings.TrimSpace(rightPart))

				// Continuation rows have blank gutters (leading spaces, no line number or sign).
				if strings.HasPrefix(leftPart, "      ") && strings.TrimSpace(leftPart) != "" {
					for _, sp := range l {
						if strings.Contains(sp.Text, strings.TrimSpace(leftPart)) && sp.Style.Fg == tc.th.Danger {
							delContStyled = true
						}
					}
				}
				if strings.HasPrefix(rightPart, "      ") && strings.TrimSpace(rightPart) != "" {
					for _, sp := range l {
						if strings.Contains(sp.Text, strings.TrimSpace(rightPart)) && sp.Style.Fg == tc.th.Success {
							addContStyled = true
						}
					}
				}
			}

			if !strings.Contains(leftJoined.String(), leftLong) {
				t.Fatalf("left long token was truncated; left=%q", leftJoined.String())
			}
			if !strings.Contains(rightJoined.String(), rightLong) {
				t.Fatalf("right long token was truncated; right=%q", rightJoined.String())
			}
			if !foundAlignedEnd {
				t.Fatalf("trailing context row ctxEnd lost vertical alignment across panes")
			}
			if !delContStyled {
				t.Fatalf("deletion continuation row did not preserve Danger color")
			}
			if !addContStyled {
				t.Fatalf("addition continuation row did not preserve Success color")
			}
		})
	}
}

func TestDiffContractMaxLinesCountsVisualRowsAndCapsEntryAndInspector(t *testing.T) {
	th := unicodeDark()

	// 1. Unified mode: 4 long lines that each wrap to multiple visual rows must stop at maxLines visual rows.
	longLine := strings.Repeat("abcdefghij", 12) // 120 chars -> wraps to >= 4 visual rows at width 40
	edWrap := fileEdit{
		Path:   "wrap_cap.go",
		Tool:   "write_file",
		Before: "",
		After:  strings.Join([]string{longLine, longLine, longLine, longLine}, "\n") + "\n",
	}
	const smallCap = 6
	uLines := renderEditDiff(edWrap, th, 40, smallCap)
	// Expected: 1 diff header + smallCap visual rows + 1 omitted summary row = smallCap + 2.
	if len(uLines) != smallCap+2 {
		t.Fatalf("unified visual-row cap: got %d rows, want %d", len(uLines), smallCap+2)
	}
	if !strings.Contains(uLines[len(uLines)-1].Text(), "more diff rows") {
		t.Fatalf("unified visual-row cap missing omitted indicator, last row=%q", uLines[len(uLines)-1].Text())
	}

	// 2. Side-by-side mode: wrapped pairs must stop at maxLines visual rows.
	edWideWrap := fileEdit{
		Path:   "wide_cap.go",
		Tool:   "patch_file",
		Before: strings.Join([]string{"old1_" + longLine, "old2_" + longLine, "old3_" + longLine}, "\n") + "\n",
		After:  strings.Join([]string{"new1_" + longLine, "new2_" + longLine, "new3_" + longLine}, "\n") + "\n",
	}
	sLines := renderEditDiff(edWideWrap, th, 110, smallCap)
	// Expected: 1 diff header + 1 BEFORE|AFTER header + smallCap visual rows + 1 omitted summary row = smallCap + 3.
	if len(sLines) != smallCap+3 {
		t.Fatalf("side-by-side visual-row cap: got %d rows, want %d", len(sLines), smallCap+3)
	}
	if !strings.Contains(sLines[len(sLines)-1].Text(), "more diff rows") {
		t.Fatalf("side-by-side visual-row cap missing omitted indicator, last row=%q", sLines[len(sLines)-1].Text())
	}

	// 3. Large 2500-line write_file capped in both Entry.build and Inspector.cachedDiffLines,
	// while formatUnifiedDiffText exports all 2500 lines without truncation.
	var big strings.Builder
	for i := 1; i <= 2500; i++ {
		big.WriteString("line content\n")
	}
	bigContent := big.String()

	// Verify formatUnifiedDiffText is NOT capped by renderedMaxLines.
	exported := formatUnifiedDiffText(fileEdit{
		Path:   "big.txt",
		Tool:   "write_file",
		Before: "",
		After:  bigContent,
	})
	if !strings.Contains(exported, "@@ -0,0 +1,2500 @@\n") {
		t.Fatalf("formatUnifiedDiffText missing full hunk header for 2500-line write:\n%.200s", exported)
	}
	if got := strings.Count(exported, "\n+line content"); got != 2500 {
		t.Fatalf("formatUnifiedDiffText exported %d lines, want 2500", got)
	}

	// Verify Entry.build caps the unfolded diff at renderedMaxLines.
	s := NewScrollback()
	argsJSON := `{"path":"big.txt","content":` + `"` + strings.ReplaceAll(bigContent, "\n", `\n`) + `"` + `}`
	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "write_file",
		Arguments: []byte(argsJSON),
	})
	s.Append(ui.Event{
		Kind: ui.KindToolResult,
		Tool: "write_file",
		Text: "wrote big.txt",
	})
	s.selected = 1
	if !s.ToggleFold() {
		t.Fatal("ToggleFold returned false for large write_file result")
	}
	entryRows := s.rows(th, 80)
	if len(entryRows) > renderedMaxLines+10 {
		t.Fatalf("Entry.build rendered %d rows for 2500-line write, want <= %d", len(entryRows), renderedMaxLines+10)
	}
	foundOmitted := false
	for _, r := range entryRows {
		if strings.Contains(r.line.Text(), "more diff rows") {
			foundOmitted = true
			break
		}
	}
	if !foundOmitted {
		t.Fatalf("Entry.build missing omitted-row indicator for 2500-line write")
	}

	// Verify Inspector.cachedDiffLines caps the diff at renderedMaxLines.
	ins := NewInspector()
	eds := inspectorEditsOf(s.Entries())
	if len(eds) != 1 {
		t.Fatalf("expected 1 inspector edit, got %d", len(eds))
	}
	insLines := ins.cachedDiffLines(eds[0], th, 68)
	if len(insLines) == 0 {
		t.Fatal("Inspector.cachedDiffLines rendered nothing")
	}
	if len(insLines) > renderedMaxLines+5 {
		t.Fatalf("Inspector.cachedDiffLines rendered %d rows for 2500-line write, want <= %d", len(insLines), renderedMaxLines+5)
	}
	if !strings.Contains(insLines[len(insLines)-1].Text(), "more diff rows") {
		t.Fatalf("Inspector.cachedDiffLines missing omitted-row indicator, last row=%q", insLines[len(insLines)-1].Text())
	}
}

func TestDiffContractUnifiedMinWidthAndEmptyExport(t *testing.T) {
	th := unicodeDark()

	// Empty ops in formatUnifiedDiffText must not panic and must emit no hunk header.
	emptyDiff := formatUnifiedDiffText(fileEdit{Path: "empty.txt", Tool: "patch_file", Before: "", After: ""})
	if strings.Contains(emptyDiff, "@@") {
		t.Fatalf("expected no hunk header for empty ops, got:\n%s", emptyDiff)
	}

	// Minimum width clamping (width < 20 clamps to 20) must never loop or overflow width 20.
	ed := fileEdit{
		Path:   "tiny.go",
		Tool:   "write_file",
		Before: "",
		After:  "abcdefghijklmnopqrstuvwxyz0123456789\n",
	}
	lines := renderEditDiff(ed, th, 10, 0)
	if len(lines) < 3 {
		t.Fatalf("expected wrapped rows at clamped width 20, got %d", len(lines))
	}
	for i, l := range lines {
		if w := l.Width(); w > 20 {
			t.Fatalf("row %d overflows clamped width 20 (%d > 20): %q", i, w, l.Text())
		}
	}
	// Continuation rows of an addition must retain Success color.
	addContStyled := false
	for _, l := range lines[2:] {
		for _, sp := range l {
			if strings.TrimSpace(sp.Text) != "" && sp.Style.Fg == th.Success {
				addContStyled = true
			}
		}
	}
	if !addContStyled {
		t.Fatalf("unified addition continuation row did not preserve Success color")
	}
}

func TestDiffChromeSharedRendererOptions(t *testing.T) {
	th := unicodeDark()
	ed := fileEdit{
		Path:    "shared.go",
		Tool:    "patch_file",
		Added:   1,
		Removed: 1,
		Before:  "a := 1\n",
		After:   "a := 2\n",
	}

	// Default renderEditDiff emits the hairline header rule.
	withHdr := renderEditDiff(ed, th, 60, 0)
	if len(withHdr) < 3 || !strings.Contains(withHdr[0].Text(), "─ diff shared.go") {
		t.Fatalf("renderEditDiff default should emit hairline header, got: %q", withHdr[0].Text())
	}

	// SuppressHeader omits the hairline header rule while preserving BgOverlay.
	noHdr := renderEditDiffWithOpts(ed, th, 60, diffChromeOpts{
		SuppressHeader: true,
		Bg:             th.BgOverlay,
	})
	if len(noHdr) != len(withHdr)-1 {
		t.Fatalf("SuppressHeader row count = %d, want %d", len(noHdr), len(withHdr)-1)
	}
	if strings.Contains(noHdr[0].Text(), "diff shared.go") {
		t.Fatalf("SuppressHeader unexpectedly emitted header: %q", noHdr[0].Text())
	}
	for _, sp := range noHdr[0] {
		if sp.Style.Bg != th.BgOverlay {
			t.Fatalf("expected BgOverlay on suppressed diff span %q, got %v", sp.Text, sp.Style.Bg)
		}
	}

	// renderUnifiedDiffPreview renders borderless hairline rule + line cap + no box corners.
	raw := "@@ -1,2 +1,2 @@\n-old\n+new\n ctx\n"
	preview := renderUnifiedDiffPreview(raw, th, 50, diffChromeOpts{
		HeaderLabel: "diff preview",
		Bg:          th.BgOverlay,
		MaxLines:    2,
	})
	if len(preview) != 4 { // 1 header + 2 capped lines + 1 omitted notice
		t.Fatalf("renderUnifiedDiffPreview rows = %d, want 4", len(preview))
	}
	if !strings.Contains(preview[0].Text(), "─ diff preview") {
		t.Fatalf("preview header = %q, want hairline '─ diff preview'", preview[0].Text())
	}
	if !strings.Contains(preview[3].Text(), "2 more diff lines") {
		t.Fatalf("preview omitted notice = %q, want '2 more diff lines'", preview[3].Text())
	}
	for i, l := range preview {
		if strings.ContainsAny(l.Text(), "╭╮╰╯┌┐└┘") {
			t.Fatalf("preview row %d contains box corner: %q", i, l.Text())
		}
		if l.Width() > 50 {
			t.Fatalf("preview row %d overflows width 50: %d", i, l.Width())
		}
	}
}

// A diff drawn on another surface is highlighted and stays on that surface: the
// background option reaches the code itself, not only the chrome around it, in
// the unified layout and the side-by-side one.
func TestDiffBackgroundOptionReachesHighlightedCode(t *testing.T) {
	th := unicodeDark()
	ed := fileEdit{
		Path: "shared.go", Tool: "patch_file", Added: 1, Removed: 1,
		Before: "func f() int {\n\treturn 1 // was \"one\"\n}\n",
		After:  "func f() int {\n\treturn 2 // now \"two\"\n}\n",
	}
	for _, width := range []int{60, 120} {
		lines := renderEditDiffWithOpts(ed, th, width, diffChromeOpts{Bg: th.BgOverlay, MaxLines: 40})
		keyword := false
		for i, l := range lines {
			for _, sp := range l {
				if sp.Style.Bg != th.BgOverlay {
					t.Errorf("width %d row %d: %q is drawn on %v, not the overlay ground", width, i, sp.Text, sp.Style.Bg)
				}
				if sp.Text == "return" && sp.Style.Fg == th.Info && sp.Style.Attrs&render.Bold != 0 {
					keyword = true
				}
			}
		}
		if !keyword {
			t.Errorf("width %d: the keyword lost its colour", width)
		}
	}
}
