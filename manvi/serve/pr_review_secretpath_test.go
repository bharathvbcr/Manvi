package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pull request that changes a credential file must not hand its contents to
// the reviewers. Egress redaction only scrubs values it recognises; a file
// under DevCouncil's secret-path rules (.env, *.pem, id_rsa, ...) is withheld
// whole. It is named as omitted, and it counts as unreviewed code. Ported
// from the secret-path withholding in PR #409.
func TestPRReviewDiffWithholdsSecretPathSections(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return gitIn(t, dir, args...)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet", "--initial-branch=main")
	write("main.go", "package main\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	write("main.go", "package main\n\nfunc main() {}\n")
	write(".env", "AWS_SECRET_ACCESS_KEY=UNIQUE-DOTENV-VALUE\n")
	write("deploy/id_rsa", "UNIQUE-ID-RSA-BODY\n")
	git("add", ".")
	git("commit", "-qm", "head")
	head := git("rev-parse", "HEAD")

	scope, err := buildPRDiffScope(context.Background(), dir, base, head, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"UNIQUE-DOTENV-VALUE", "UNIQUE-ID-RSA-BODY"} {
		if strings.Contains(scope.DiffText, leak) {
			t.Errorf("reviewer diff carries %q from a secret-bearing path:\n%s", leak, scope.DiffText)
		}
	}
	if !strings.Contains(scope.DiffText, "func main() {}") {
		t.Errorf("the ordinary change to main.go was not shown:\n%s", scope.DiffText)
	}
	withheld := map[string]bool{}
	for _, o := range scope.FilesOmitted {
		if o.Reason == "secret_path" {
			withheld[o.Path] = true
		}
	}
	for _, p := range []string{".env", "deploy/id_rsa"} {
		if !withheld[p] {
			t.Errorf("%s is not named as withheld (secret_path); omitted = %+v", p, scope.FilesOmitted)
		}
	}
	for _, p := range scope.FilesReviewed {
		if withheld[p] {
			t.Errorf("%s is listed as reviewed, but its contents were withheld", p)
		}
	}
	if n := prReviewIncomplete(scope.FilesOmitted); n != 2 {
		t.Errorf("prReviewIncomplete = %d, want 2: a withheld file is code no reviewer read", n)
	}
	// Repacking to a smaller budget (the fit does this) must not bring a
	// withheld section back.
	small := scope.repacked(maxPRReviewDiffBytes / 2)
	for _, leak := range []string{"UNIQUE-DOTENV-VALUE", "UNIQUE-ID-RSA-BODY"} {
		if strings.Contains(small.DiffText, leak) {
			t.Errorf("repacked diff carries %q", leak)
		}
	}
}

// A section is judged under every name its header gives. A diff read without
// pathspecs pairs a rename, and a credential renamed to an ordinary name must
// not pass under its new name alone. (A review diff limited to changed paths
// names only the new side; that content reaches the reviewers through egress
// redaction like any other file.)
func TestPRWithholdSecretSectionsJudgesEveryHeaderName(t *testing.T) {
	diff := "diff --git a/main.go b/main.go\n" +
		"--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n" +
		"diff --git a/certs/server.pem b/notes.txt\n" +
		"similarity index 90%\nrename from certs/server.pem\nrename to notes.txt\n" +
		"--- a/certs/server.pem\n+++ b/notes.txt\n@@ -1 +1,2 @@\n UNIQUE-PEM\n+more\n" +
		"diff --git a/conf/.env.prod b/conf/.env.prod\n" +
		"--- a/conf/.env.prod\n+++ b/conf/.env.prod\n@@ -1 +1 @@\n-K=1\n+K=UNIQUE-ENV\n"
	kept, omitted := prWithholdSecretSections(splitPRDiff(diff))
	if len(kept) != 1 || kept[0].path != "main.go" {
		t.Fatalf("kept %+v, want only main.go", kept)
	}
	want := []PRFileOmission{{Path: "notes.txt", Reason: PROmitSecretPath}, {Path: "conf/.env.prod", Reason: PROmitSecretPath}}
	if len(omitted) != len(want) {
		t.Fatalf("omitted %+v, want %+v", omitted, want)
	}
	for i := range want {
		if omitted[i] != want[i] {
			t.Errorf("omitted[%d] = %+v, want %+v", i, omitted[i], want[i])
		}
	}
}
