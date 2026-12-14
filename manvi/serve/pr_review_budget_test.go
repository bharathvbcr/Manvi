package serve

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// budgetRepo commits one file at base, then adds files more files of about
// fileBytes each at head.
func budgetRepo(t *testing.T, files, fileBytes int) (root, base, head string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet", "--initial-branch=main")
	write("main.go", "package main\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base = git("rev-parse", "HEAD")
	line := "var x = \"" + strings.Repeat("y", 60) + "\"\n"
	for i := range files {
		write(fmt.Sprintf("f%02d.go", i), "package main\n\n"+strings.Repeat(line, fileBytes/len(line)))
	}
	git("add", ".")
	git("commit", "-qm", "head")
	return dir, base, git("rev-parse", "HEAD")
}

// A pull request of about 190 KB of diff, the size of a real 46-file change
// that the old 64 KiB budget cut to 8 files, now reaches the reviewers whole.
func TestPRReviewDiffBudgetShowsALargePullRequestWhole(t *testing.T) {
	root, base, head := budgetRepo(t, 16, 12<<10)
	scope, err := buildPRDiffScope(context.Background(), root, base, head, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.FilesOmitted) != 0 || len(scope.FilesReviewed) != 16 {
		t.Fatalf("reviewed %d file(s), omitted %v; want all 16 shown (diff %d bytes, budget %d)",
			len(scope.FilesReviewed), scope.FilesOmitted, len(scope.DiffText), maxPRReviewDiffBytes)
	}
}

// The budget is still a bound: a diff past it names what it left out rather
// than growing the prompt without limit.
func TestPRReviewDiffBudgetStillBoundsAnOversizedPullRequest(t *testing.T) {
	root, base, head := budgetRepo(t, 24, 12<<10)
	scope, err := buildPRDiffScope(context.Background(), root, base, head, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.FilesOmitted) == 0 || len(scope.FilesReviewed)+len(scope.FilesOmitted) != 24 {
		t.Fatalf("reviewed %d, omitted %d; want some omitted and every file accounted for",
			len(scope.FilesReviewed), len(scope.FilesOmitted))
	}
	for _, o := range scope.FilesOmitted {
		if o.Reason != PROmitBudget {
			t.Fatalf("omission %+v, want reason %q", o, PROmitBudget)
		}
	}
	if len(scope.DiffText) > maxPRReviewDiffBytes {
		t.Fatalf("diff %d bytes exceeds the %d byte budget", len(scope.DiffText), maxPRReviewDiffBytes)
	}
}
