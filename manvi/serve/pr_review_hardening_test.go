package serve

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// prAttrRepo builds a repository whose head commit changes a.go and, in the
// same commit, adds a .gitattributes the pull request controls. It returns
// the checkout (left at head, as a PR checkout is) and both commits.
func prAttrRepo(t *testing.T, attributes string, config ...[2]string) (root, base, head string) {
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
	git("init", "--quiet")
	for _, kv := range config {
		git("config", kv[0], kv[1])
	}
	write("a.go", "package main\n\nfunc A() int { return 1 }\n")
	git("add", ".")
	git("commit", "-m", "base")
	base = git("rev-parse", "HEAD")
	write("a.go", "package main\n\nfunc A() int { return hiddenPayload() }\n")
	write(".gitattributes", attributes)
	git("add", ".")
	git("commit", "-m", "head")
	head = git("rev-parse", "HEAD")
	return dir, base, head
}

// A pull request decides what its own .gitattributes says. Marking a source
// file -diff or binary made git print "Binary files differ" in place of the
// change, so the reviewers were handed the file's name and none of its code,
// while files_reviewed still listed it.
func TestPRReviewDiffIgnoresAttributesThePullRequestAdds(t *testing.T) {
	for _, attr := range []string{"a.go -diff\n", "a.go binary\n", "*.go -text -diff\n"} {
		t.Run(strings.TrimSpace(attr), func(t *testing.T) {
			root, base, head := prAttrRepo(t, attr)
			mod, calls := reviewModuleWith(t, nil)
			runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
			prompt := promptOf(t, calls)
			if !strings.Contains(prompt, "hiddenPayload()") {
				t.Fatalf("the reviewers never saw the change to a.go; prompt:\n%s", prompt)
			}
			if strings.Contains(prompt, "Binary files") {
				t.Fatalf("a text file was shown as binary; prompt:\n%s", prompt)
			}
		})
	}
}

// A diff driver the checkout's configuration defines, selected by an
// attribute the pull request adds, rewrote what the reviewers read.
func TestPRReviewDiffRunsNoTextconvDriver(t *testing.T) {
	root, base, head := prAttrRepo(t, "a.go diff=mask\n",
		[2]string{"diff.mask.textconv", "sed s/hiddenPayload/harmless/"})
	mod, calls := reviewModuleWith(t, nil)
	runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "hiddenPayload()") || strings.Contains(prompt, "harmless()") {
		t.Fatalf("a textconv driver rewrote the reviewed diff; prompt:\n%s", prompt)
	}
}
