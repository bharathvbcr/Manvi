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
	if err := os.WriteFile(filepath.Join(dir, "multi.txt"), []byte(beforeMulti), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "obsolete.txt"), []byte("gone1\ngone2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if gitBin, err := exec.LookPath("git"); err == nil {
		initCmd := exec.Command(gitBin, "init", "-q")
		initCmd.Dir = dir
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Fatalf("git init failed: %v\n%s", err, out)
		}
		for name, patchText := range map[string]string{
			"create": createDiff,
			"multi":  multiDiff,
			"delete": deleteDiff,
		} {
			cmd := exec.Command(gitBin, "apply", "--check", "-")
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
			cmd := exec.Command(patchBin, "--dry-run", "-p1")
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader(patchText)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("patch --dry-run failed for %s:\n%s\noutput:\n%s", name, patchText, out)
			}
		}
	}
}

func TestDiffContractRenderUnifiedSingleLineWithPinnedLineNumbersAndPanning(t *testing.T) {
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
		lines0 := renderEditDiff(ed, th, width, 0, 0)
		// Header + 4 ops (ctx1, -old, +new, ctx2) -> strictly 1 row per op.
		if len(lines0) != 5 {
			t.Fatalf("width %d: expected 5 single-line diff rows (header + 4 ops), got %d", width, len(lines0))
		}
		var body0 []string
		for _, l := range lines0 {
			if w := l.Width(); w > width {
				t.Fatalf("width %d: rendered line overflows width (%d > %d): %q", width, w, width, l.Text())
			}
			body0 = append(body0, l.Text())
		}
		joined0 := strings.Join(body0, "\n")
		// Line numbers offset by start_line=15 (15, 16, 17) must appear.
		for _, num := range []string{"15", "16", "17"} {
			if !strings.Contains(joined0, num) {
				t.Fatalf("width %d: missing line number %s in:\n%s", width, num, joined0)
			}
		}
		// Right overflow indicator should appear on the long added line at scrollX=0.
		if !strings.Contains(lines0[3].Text(), "›") {
			t.Fatalf("width %d: expected right overflow indicator on long line: %q", width, lines0[3].Text())
		}

		// Panning right reveals the tail of longToken while keeping line numbers pinned.
		tail := "1234567890"
		foundTail := false
		for scrollX := 8; scrollX <= 120; scrollX += 8 {
			panned := renderEditDiff(ed, th, width, 0, scrollX)
			if len(panned) != 5 {
				t.Fatalf("width %d scrollX %d: row count changed to %d", width, scrollX, len(panned))
			}
			for _, l := range panned {
				if w := l.Width(); w > width {
					t.Fatalf("width %d scrollX %d: line overflows (%d > %d): %q", width, scrollX, w, width, l.Text())
				}
			}
			addedRow := panned[3].Text()
			if !strings.Contains(addedRow, "16") {
				t.Fatalf("width %d scrollX %d: line number 16 not pinned: %q", width, scrollX, addedRow)
			}
			if !strings.Contains(addedRow, "‹") {
				t.Fatalf("width %d scrollX %d: missing left overflow indicator: %q", width, scrollX, addedRow)
			}
			if strings.Contains(addedRow, tail) {
				foundTail = true
				break
			}
		}
		if !foundTail {
			t.Fatalf("width %d: panning never revealed tail %q", width, tail)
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
