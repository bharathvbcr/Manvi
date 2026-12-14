package devcouncil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A preview that cannot show the whole change has to say so: the operator is
// deciding on what the card shows, and a partial preview that reads as a
// complete one is a wrong answer, not a shorter one.

func TestWritePreviewOutsideTheRepositoryDoesNotReadAsACreate(t *testing.T) {
	// No pin and not creating: the path is outside the repository and the
	// existing content was never read. Without a notice the diff below claims
	// the file is nothing but the new lines.
	got := writeDiffPreview("../elsewhere.txt", nil, false, "one\ntwo\n")
	if !strings.Contains(got, "+one") {
		t.Fatalf("preview lost the new content:\n%s", got)
	}
	if !strings.Contains(got, "outside the repository and was not read") {
		t.Fatalf("overwrite outside the repository previewed as a plain addition:\n%s", got)
	}
	if created := writeDiffPreview("../new.txt", nil, true, "one\n"); strings.Contains(created, "was not read") {
		t.Fatalf("a create carries the not-read notice:\n%s", created)
	}
}

// seedLines writes n numbered lines of fixed width to rel and returns them.
func seedLines(t *testing.T, root, rel string, n int) string {
	t.Helper()
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "line-%05d %s\n", i, strings.Repeat("x", 88))
	}
	if err := os.WriteFile(filepath.Join(root, rel), []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("seed %s: %v", rel, err)
	}
	return sb.String()
}

func TestWritePreviewSaysWhenTheChangeRunsPastThePreviewLimit(t *testing.T) {
	f := newFixture(t)
	approver := &denyingApprover{}
	f.reg.deps.Approver = approver
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

	// 600 lines of 100 bytes: under the 64 KiB read limit, so the existing
	// file is read. The write appends lines that start just under the limit
	// and run past it, so the preview can show only the first of them.
	before := seedLines(t, f.root, "notes.txt", 600)
	var tail strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&tail, "appended-%03d %s\n", i, strings.Repeat("y", 86))
	}
	f.call("devcouncil_write_file", map[string]any{"path": "notes.txt", "content": before + tail.String()})
	if len(approver.asked) != 1 {
		t.Fatalf("asked %d times, want 1", len(approver.asked))
	}
	diff := approver.asked[0].Diff
	if !strings.Contains(diff, "+appended-001") {
		t.Fatalf("preview lost the start of the change:\n%s", diff)
	}
	if strings.Contains(diff, "appended-060") {
		t.Fatalf("expected the end of the change to lie past the preview limit:\n%s", diff)
	}
	if !strings.Contains(diff, "64 KiB preview limit") {
		t.Fatalf("a preview cut at the read limit does not say so:\n%s", diff)
	}
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+appended-") && len(l) != len("+appended-001 ")+86 {
			t.Fatalf("preview shows a half-written line %q", l)
		}
	}
}

func TestPreviewNamesWhyAnExistingFileWasNotRead(t *testing.T) {
	f := newFixture(t)
	approver := &denyingApprover{}
	f.reg.deps.Approver = approver
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

	seedLines(t, f.root, "big.txt", 1000) // ~98 KiB, past the read limit
	f.call("devcouncil_delete_file", map[string]any{"path": "big.txt"})
	f.call("devcouncil_patch_file", map[string]any{
		"path":                "big.txt",
		"target_content":      "line-00500",
		"replacement_content": "line-0050X",
	})
	if len(approver.asked) != 2 {
		t.Fatalf("asked %d times, want 2", len(approver.asked))
	}
	if del := approver.asked[0].Diff; !strings.Contains(del, "existing file not previewed") || !strings.Contains(del, "limit") {
		t.Fatalf("delete preview does not say why the file was not read:\n%s", del)
	}
	patch := approver.asked[1].Diff
	if !strings.Contains(patch, "-line-00500") || !strings.Contains(patch, "+line-0050X") {
		t.Fatalf("patch fallback lost the target and replacement:\n%s", patch)
	}
	if !strings.Contains(patch, "only the target text and its replacement") {
		t.Fatalf("snippet fallback reads as a diff of the file:\n%s", patch)
	}
}
