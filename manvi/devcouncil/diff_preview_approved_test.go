package devcouncil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Ported from PR #389 (TestFileEscalationsPopulateRequestDiff): the preview is
// read through the same pin the write then uses, so an approved write, patch
// and delete must still land after their preview was built.
func TestApprovedFileEscalationsCarryADiffAndStillApply(t *testing.T) {
	t.Run("write_create", func(t *testing.T) {
		approver := &recordingApprover{decision: ui.Decision{Allow: true, Reason: "reviewed new helper", By: "human"}}
		f := newFixture(t).withApprover(approver)
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		res := f.call("devcouncil_write_file", map[string]string{
			"path":    "internal/helper.go",
			"content": "package calc\n\nfunc Helper() int { return 42 }\n",
		})
		if res.IsError {
			t.Fatalf("approved write failed: %s", res.Text)
		}
		if len(approver.asked) != 1 {
			t.Fatalf("expected 1 escalation, got %d", len(approver.asked))
		}
		diff := approver.asked[0].Diff
		if !strings.Contains(diff, "--- /dev/null") || !strings.Contains(diff, "+++ b/internal/helper.go") ||
			!strings.Contains(diff, "+func Helper() int { return 42 }") {
			t.Fatalf("create preview incomplete:\n%s", diff)
		}
		if _, err := os.Stat(filepath.Join(f.root, "internal", "helper.go")); err != nil {
			t.Fatalf("approved write did not land: %v", err)
		}
	})

	t.Run("patch_modify", func(t *testing.T) {
		approver := &recordingApprover{decision: ui.Decision{Allow: true, Reason: "reviewed patch", By: "human"}}
		f := newFixture(t).withApprover(approver)
		target := filepath.Join(f.root, "internal", "existing.go")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("package calc\n\nfunc Old() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		res := f.call("devcouncil_patch_file", map[string]any{
			"path":                "internal/existing.go",
			"target_content":      "func Old() int { return 1 }",
			"replacement_content": "func Old() int { return 2 }",
		})
		if res.IsError {
			t.Fatalf("approved patch failed: %s", res.Text)
		}
		if len(approver.asked) != 1 {
			t.Fatalf("expected 1 escalation, got %d", len(approver.asked))
		}
		diff := approver.asked[0].Diff
		if !strings.Contains(diff, "@@ ") || !strings.Contains(diff, "-func Old() int { return 1 }") ||
			!strings.Contains(diff, "+func Old() int { return 2 }") {
			t.Fatalf("patch preview incomplete:\n%s", diff)
		}
		got, err := os.ReadFile(target)
		if err != nil || !strings.Contains(string(got), "return 2") {
			t.Fatalf("approved patch did not land: %q, %v", got, err)
		}
	})

	t.Run("delete_remove", func(t *testing.T) {
		approver := &recordingApprover{decision: ui.Decision{Allow: true, Reason: "reviewed delete", By: "human"}}
		f := newFixture(t).withApprover(approver)
		target := filepath.Join(f.root, "internal", "obsolete.go")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("package calc\n\nfunc Gone() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		res := f.call("devcouncil_delete_file", map[string]string{"path": "internal/obsolete.go"})
		if res.IsError {
			t.Fatalf("approved delete failed: %s", res.Text)
		}
		if len(approver.asked) != 1 {
			t.Fatalf("expected 1 escalation, got %d", len(approver.asked))
		}
		diff := approver.asked[0].Diff
		if !strings.Contains(diff, "+++ /dev/null") || !strings.Contains(diff, "-func Gone() {}") {
			t.Fatalf("delete preview incomplete:\n%s", diff)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("approved delete did not land: %v", err)
		}
	})
}

// Ported from PR #389 (TestBuildApprovalDiffBoundsAndBinary): content with a
// NUL byte is never drawn as text.
func TestDiffPreviewOmitsBinaryContent(t *testing.T) {
	got := buildUnifiedDiffPreview("bin.dat", "abc\x00def", "xyz", false, false)
	if !strings.Contains(got, "binary file preview omitted") || strings.ContainsRune(got, 0) {
		t.Fatalf("binary preview = %q", got)
	}
}
