package devcouncil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

type denyingApprover struct {
	asked []ui.Request
}

func (a *denyingApprover) Approve(_ context.Context, req ui.Request) (ui.Decision, error) {
	a.asked = append(a.asked, req)
	return ui.Decision{Allow: false, Reason: "denied in test", By: "human"}, nil
}

func TestEscalationDiffPreviewForWritePatchAndDelete(t *testing.T) {
	f := newFixture(t)
	approver := &denyingApprover{}
	f.reg.deps.Approver = approver
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})

	// Create an unplanned file outside TASK-001's planned files (src/calc.go)
	// so write, patch, and delete are blocked by scope.unplanned and escalated.
	unplanned := filepath.Join(f.root, "notes.txt")
	if err := os.WriteFile(unplanned, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("seed notes.txt: %v", err)
	}

	// 1. Blocked write_file on existing file.
	f.call("devcouncil_write_file", map[string]any{
		"path":    "notes.txt",
		"content": "alpha\nBETA\ngamma\ndelta\n",
	})
	if len(approver.asked) != 1 {
		t.Fatalf("write_file: asked %d times, want 1", len(approver.asked))
	}
	writeDiff := approver.asked[0].Diff
	if !strings.Contains(writeDiff, "--- a/notes.txt") || !strings.Contains(writeDiff, "+++ b/notes.txt") ||
		!strings.Contains(writeDiff, "-beta") || !strings.Contains(writeDiff, "+BETA") || !strings.Contains(writeDiff, "+delta") {
		t.Fatalf("write_file escalation missing expected unified diff:\n%s", writeDiff)
	}

	// 2. Blocked write_file creating a new unplanned file.
	f.call("devcouncil_write_file", map[string]any{
		"path":    "brand_new.txt",
		"content": "hello\nworld\n",
	})
	if len(approver.asked) != 2 {
		t.Fatalf("write_file (create): asked %d times, want 2", len(approver.asked))
	}
	createDiff := approver.asked[1].Diff
	if !strings.Contains(createDiff, "--- /dev/null") || !strings.Contains(createDiff, "+++ b/brand_new.txt") ||
		!strings.Contains(createDiff, "+hello") || !strings.Contains(createDiff, "+world") {
		t.Fatalf("write_file (create) escalation missing expected unified diff:\n%s", createDiff)
	}

	// 3. Blocked patch_file on existing file.
	f.call("devcouncil_patch_file", map[string]any{
		"path":                "notes.txt",
		"target_content":      "beta",
		"replacement_content": "beta-patched",
	})
	if len(approver.asked) != 3 {
		t.Fatalf("patch_file: asked %d times, want 3", len(approver.asked))
	}
	patchDiff := approver.asked[2].Diff
	if !strings.Contains(patchDiff, "--- a/notes.txt") || !strings.Contains(patchDiff, "+++ b/notes.txt") ||
		!strings.Contains(patchDiff, "-beta") || !strings.Contains(patchDiff, "+beta-patched") {
		t.Fatalf("patch_file escalation missing expected unified diff:\n%s", patchDiff)
	}

	// 4. Blocked delete_file on existing file.
	f.call("devcouncil_delete_file", map[string]any{
		"path": "notes.txt",
	})
	if len(approver.asked) != 4 {
		t.Fatalf("delete_file: asked %d times, want 4", len(approver.asked))
	}
	delDiff := approver.asked[3].Diff
	if !strings.Contains(delDiff, "--- a/notes.txt") || !strings.Contains(delDiff, "+++ /dev/null") ||
		!strings.Contains(delDiff, "-alpha") || !strings.Contains(delDiff, "-gamma") {
		t.Fatalf("delete_file escalation missing expected unified diff:\n%s", delDiff)
	}
}

func TestEscalationDiffPreviewIsBoundedForLargeFiles(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&sb, "line-%04d %s\n", i, strings.Repeat("x", 80))
	}
	diff := buildUnifiedDiffPreview("big.txt", "", sb.String(), true, false)
	if diff == "" {
		t.Fatal("expected non-empty bounded diff preview")
	}
	lines := strings.Split(diff, "\n")
	if len(lines) > maxDiffPreviewLines+2 {
		t.Fatalf("diff preview exceeded line bound: got %d lines, max %d", len(lines), maxDiffPreviewLines+2)
	}
	if len(diff) > maxDiffPreviewBytes+64 {
		t.Fatalf("diff preview exceeded byte bound: got %d bytes, max %d", len(diff), maxDiffPreviewBytes+64)
	}
	if !strings.Contains(diff, "truncated") {
		t.Fatalf("expected truncation marker in bounded diff preview:\n%s", diff)
	}
}
