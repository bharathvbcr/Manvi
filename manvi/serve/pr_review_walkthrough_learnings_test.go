package serve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPRReviewWalkthroughStatsReadEveryKindOfSection(t *testing.T) {
	diff := "diff --git a/gone.sql b/gone.sql\ndeleted file mode 100644\n--- a/gone.sql\n+++ /dev/null\n@@ -1,2 +0,0 @@\n--- a comment\n-select 1;\n" +
		"diff --git a/new.go b/new.go\nnew file mode 100644\n--- /dev/null\n+++ b/new.go\n@@ -0,0 +1,2 @@\n+++ b/other.go\n+x\n" +
		"diff --git a/old.go b/moved.go\nsimilarity index 100%\nrename from old.go\nrename to moved.go\n"
	w := buildPRReviewWalkthrough(prDiffScope{
		FilesReviewed: []string{"gone.sql", "new.go", "moved.go"}, DiffText: diff,
	}, nil, nil, nil)
	want := map[string]string{
		"gone.sql": "deleted (+0/-2 lines)",
		"new.go":   "added (+2/-0 lines)",
		"moved.go": "renamed (+0/-0 lines)",
	}
	for _, f := range w.Files {
		if f.Summary != want[f.Path] {
			t.Errorf("%s: %q, want %q", f.Path, f.Summary, want[f.Path])
		}
	}
}

func TestSanitizeReviewSuggestedPatchDropsRatherThanCuts(t *testing.T) {
	if got := sanitizeReviewSuggestedPatch(strings.Repeat("x", 11), 10); got != "" {
		t.Fatalf("an over-long patch was cut to %q", got)
	}
	if got := sanitizeReviewSuggestedPatch("\tif x {\r\n\t}\n", 32); got != "\tif x {\n\t}" {
		t.Fatalf("patch = %q", got)
	}
}

func appendLearning(t *testing.T, repo string, p PRReviewLearningsAppendParams) (PRReviewLearningsAppendResult, *Error) {
	t.Helper()
	p.CheckoutPath = repo
	mod := &PRReviewModule{Deps: PRReviewDeps{AllowBuiltinRedaction: true}}
	out, wireErr := mod.handleReviewLearningsAppend(t.Context(), mustJSON(t, p))
	if wireErr != nil {
		return PRReviewLearningsAppendResult{}, wireErr
	}
	res, ok := out.(PRReviewLearningsAppendResult)
	if !ok {
		t.Fatalf("result is %T", out)
	}
	return res, nil
}

func TestPRReviewLearningsAppendKeepsTheFileAPersonWrote(t *testing.T) {
	repo, _, _, _ := makeTestGitRepo(t)
	root, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll(".devcouncil", 0o750); err != nil {
		t.Fatal(err)
	}
	const byHand = "# why we keep this\nversion: 1\nlearnings:\n  # agreed in review\n  - id: one\n    rule: first rule"
	if err := root.WriteFile(defaultPRReviewLearningsPath, []byte(byHand), 0o600); err != nil {
		t.Fatal(err)
	}

	dup, wireErr := appendLearning(t, repo, PRReviewLearningsAppendParams{Rule: "First Rule"})
	if wireErr != nil || !dup.Deduplicated || dup.SHA256 != contractDigestHex([]byte(byHand)) {
		t.Fatalf("a duplicate must answer with the file on disk: %+v, %v", dup, wireErr)
	}
	if _, wireErr := appendLearning(t, repo, PRReviewLearningsAppendParams{ID: "one", Rule: "another rule"}); wireErr == nil || wireErr.Code != ErrBadRequest {
		t.Fatalf("an id that names another rule must be refused, got %v", wireErr)
	}
	if _, wireErr := appendLearning(t, repo, PRReviewLearningsAppendParams{Rule: "second rule"}); wireErr != nil {
		t.Fatal(wireErr)
	}
	got, err := root.ReadFile(defaultPRReviewLearningsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), byHand+"\n") {
		t.Fatalf("the append rewrote the file:\n%s", got)
	}
}

func TestPRReviewLearningsAppendConcurrentKeepsEveryEntry(t *testing.T) {
	repo, _, _, _ := makeTestGitRepo(t)
	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			_, errs[i] = appendPRReviewLearningFile(repo, prLearningEntry{ID: fmt.Sprintf("l%d", i), Rule: fmt.Sprintf("rule %d", i), Action: "suppress"})
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	res, err := appendPRReviewLearningFile(repo, prLearningEntry{ID: "last", Rule: "last", Action: "suppress"})
	if err != nil || res.TotalEntries != n+1 {
		t.Fatalf("entries = %d, want %d (%v)", res.TotalEntries, n+1, err)
	}
}

func TestPRReviewLearningsAppendRefusesARootOrFolderThatIsALink(t *testing.T) {
	repo, _, _, _ := makeTestGitRepo(t)
	outside := t.TempDir()
	link := filepath.Join(outside, "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if _, wireErr := appendLearning(t, link, PRReviewLearningsAppendParams{Rule: "r"}); wireErr == nil || wireErr.Code != ErrBadRoot {
		t.Fatalf("a linked root must be refused, got %v", wireErr)
	}
	if _, wireErr := appendLearning(t, outside, PRReviewLearningsAppendParams{Rule: "r"}); wireErr == nil || wireErr.Code != ErrBadRoot {
		t.Fatalf("a folder that is no checkout must be refused, got %v", wireErr)
	}
	if err := os.Symlink(outside, filepath.Join(repo, ".devcouncil")); err != nil {
		t.Fatal(err)
	}
	if _, wireErr := appendLearning(t, repo, PRReviewLearningsAppendParams{Rule: "r"}); wireErr == nil || wireErr.Code != ErrBadRequest {
		t.Fatalf("a linked .devcouncil must be refused, got %v", wireErr)
	}
	if _, err := os.Lstat(filepath.Join(outside, "review_learnings.yaml")); err == nil {
		t.Fatal("the append wrote outside the checkout")
	}
}
