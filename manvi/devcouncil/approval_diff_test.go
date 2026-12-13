package devcouncil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestFileEscalationsPopulateRequestDiff(t *testing.T) {
	t.Run("writeFile_create", func(t *testing.T) {
		approver := &recordingApprover{decision: ui.Decision{
			Allow: true, Reason: "reviewed new helper", By: "human",
		}}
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
		if !strings.Contains(diff, "--- /dev/null") || !strings.Contains(diff, "+++ b/internal/helper.go") {
			t.Fatalf("missing unified diff headers for create:\n%s", diff)
		}
		if !strings.Contains(diff, "+func Helper() int { return 42 }") {
			t.Fatalf("missing added line in writeFile create diff:\n%s", diff)
		}
	})

	t.Run("patchFile_modify", func(t *testing.T) {
		approver := &recordingApprover{decision: ui.Decision{
			Allow: true, Reason: "reviewed patch", By: "human",
		}}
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
		if !strings.Contains(diff, "--- a/internal/existing.go") || !strings.Contains(diff, "+++ b/internal/existing.go") {
			t.Fatalf("missing unified diff headers for patch:\n%s", diff)
		}
		if !strings.Contains(diff, "@@ ") || !strings.Contains(diff, "-func Old() int { return 1 }") || !strings.Contains(diff, "+func Old() int { return 2 }") {
			t.Fatalf("missing hunk or +/- lines in patchFile diff:\n%s", diff)
		}
	})

	t.Run("deleteFile_remove", func(t *testing.T) {
		approver := &recordingApprover{decision: ui.Decision{
			Allow: true, Reason: "reviewed delete", By: "human",
		}}
		f := newFixture(t).withApprover(approver)
		target := filepath.Join(f.root, "internal", "obsolete.go")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("package calc\n\nfunc Gone() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

		res := f.call("devcouncil_delete_file", map[string]string{
			"path": "internal/obsolete.go",
		})
		if res.IsError {
			t.Fatalf("approved delete failed: %s", res.Text)
		}
		if len(approver.asked) != 1 {
			t.Fatalf("expected 1 escalation, got %d", len(approver.asked))
		}
		diff := approver.asked[0].Diff
		if !strings.Contains(diff, "--- a/internal/obsolete.go") || !strings.Contains(diff, "+++ /dev/null") {
			t.Fatalf("missing unified diff headers for delete:\n%s", diff)
		}
		if !strings.Contains(diff, "-func Gone() {}") {
			t.Fatalf("missing removed line in deleteFile diff:\n%s", diff)
		}
	})
}

func TestBuildApprovalDiffBoundsAndBinary(t *testing.T) {
	if got := buildApprovalDiff("bin.dat", "abc\x00def", "xyz", false, false); got != "(binary file diff omitted)" {
		t.Fatalf("binary diff = %q, want binary omitted notice", got)
	}

	var big strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&big, "line-%03d\n", i)
	}
	diff := buildApprovalDiff("big.txt", "", big.String(), true, false)
	lines := strings.Split(diff, "\n")
	if len(lines) > maxApprovalDiffLines+1 {
		t.Fatalf("diff exceeded line cap: got %d lines (cap %d)", len(lines), maxApprovalDiffLines)
	}
	if !strings.HasSuffix(diff, "... (diff truncated)") {
		t.Fatalf("expected truncation marker at end of bounded diff:\n%s", diff)
	}
}
