package serve

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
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

// Caller-supplied DevMapSlices matching DevCouncil's secret-path rules (.env,
// id_rsa, *.pem, ...) must be dropped before reaching any reviewer prompt and
// named in FilesOmitted under secret_path, even when those files are not part
// of the git diff.
func TestPRReviewDevMapSlicesWithholdSecretPaths(t *testing.T) {
	root, base, head1, _ := makeTestGitRepo(t)
	slicesIn := []PRDevMapSlice{
		{
			Path:            "a.go",
			ImpactedSymbols: []string{"A"},
			Snippet:         "func A() int { return 10 }",
		},
		{
			Path:            ".env",
			ImpactedSymbols: []string{"DOTENV_SYMBOL"},
			Snippet:         "DB_PASSWORD=UNIQUE-SLICE-DOTENV-SECRET",
		},
		{
			Path:            "deploy/id_rsa",
			ImpactedSymbols: []string{"SSH_KEY_SYMBOL"},
			Snippet:         "UNIQUE-SLICE-ID-RSA-SECRET",
		},
	}

	scope, err := buildPRDiffScope(context.Background(), root, base, head1, "", slicesIn, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.Slices) != 1 || scope.Slices[0].Path != "a.go" {
		t.Fatalf("scope.Slices = %+v, want only a.go", scope.Slices)
	}
	withheld := map[string]bool{}
	for _, o := range scope.FilesOmitted {
		if o.Reason == PROmitSecretPath {
			withheld[o.Path] = true
		}
	}
	for _, p := range []string{".env", "deploy/id_rsa"} {
		if !withheld[p] {
			t.Errorf("%s not recorded in FilesOmitted as %q; got %+v", p, PROmitSecretPath, scope.FilesOmitted)
		}
	}

	// End-to-end through handleReviewPR: no persona prompt may see the secret
	// slice paths, symbols, or snippets, and FilesOmitted must report them.
	mod, calls := reviewModuleWith(t, nil)
	res := runReview(t, mod, PRReviewParams{
		CheckoutPath: root,
		BaseSHA:      base,
		HeadSHA:      head1,
		DevMapSlices: slicesIn,
	})
	if len(*calls) < 2 {
		t.Fatalf("expected at least 2 reviewer calls, got %d", len(*calls))
	}
	for i, c := range *calls {
		prompt := c.Messages[0].Content[0].Text
		for _, leak := range []string{
			"UNIQUE-SLICE-DOTENV-SECRET",
			"UNIQUE-SLICE-ID-RSA-SECRET",
			"DOTENV_SYMBOL",
			"SSH_KEY_SYMBOL",
		} {
			if strings.Contains(prompt, leak) {
				t.Errorf("reviewer %d prompt leaked secret-path DevMapSlice content %q", i, leak)
			}
		}
		if !strings.Contains(prompt, "File: a.go") {
			t.Errorf("reviewer %d prompt missing ordinary a.go DevMapSlice", i)
		}
	}
	resWithheld := map[string]bool{}
	for _, o := range res.FilesOmitted {
		if o.Reason == PROmitSecretPath {
			resWithheld[o.Path] = true
		}
	}
	for _, p := range []string{".env", "deploy/id_rsa"} {
		if !resWithheld[p] {
			t.Errorf("result FilesOmitted missing %q with reason %q; got %+v", p, PROmitSecretPath, res.FilesOmitted)
		}
	}
}

type countingPRReviewDevmapClient struct {
	calls int
}

func (c *countingPRReviewDevmapClient) Status(_ context.Context) (*mapclient.Status, error) {
	return &mapclient.Status{}, nil
}

func (c *countingPRReviewDevmapClient) Advanced(_ context.Context, _ mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	c.calls++
	return mapclient.AdvancedResult{Data: []byte(`{"symbols":[]}`)}, nil
}

func TestPRReviewRepoPathAndToolsRefuseWindowsAliasesAndDrivePaths(t *testing.T) {
	refused := []string{
		"id_rsa.",
		"C:.env",
		"C:/foo/bar.go",
		"CON",
		".env::$DATA",
		`"id_rsa."/`,
	}
	for _, p := range refused {
		if err := checkPRReviewRepoPath(p); err == nil {
			t.Errorf("checkPRReviewRepoPath(%q) = nil, want error", p)
		}
	}

	allowed := []string{
		"pkg/foo.go",
		"docs/README.md",
		".github/workflows/verify.yml",
	}
	for _, p := range allowed {
		if err := checkPRReviewRepoPath(p); err != nil {
			t.Errorf("checkPRReviewRepoPath(%q) = %v, want nil", p, err)
		}
	}

	grepClient := &fakePRReviewGrepClient{
		matches: []dcgrep.Match{{Path: "pkg/foo.go", LineNumber: 1, Line: "package pkg"}},
	}
	devmapClient := &countingPRReviewDevmapClient{}
	reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{grep: grepClient, devmap: devmapClient, dcScrubber: &dcredact.Scrubber{}, allowance: maxPRReviewToolBytes})
	if err != nil {
		t.Fatalf("buildPRReviewToolRegistry: %v", err)
	}
	ctx := context.Background()

	for _, bad := range []string{"id_rsa.", "C:.env"} {
		grepArgs, err := json.Marshal(map[string]any{"pattern": "secret", "path": bad})
		if err != nil {
			t.Fatal(err)
		}
		res := reg.Run(ctx, tools.Call{Name: toolReviewGrep, Arguments: grepArgs})
		if !res.IsError {
			t.Errorf("review_grep(path=%q) succeeded (%+v), want error", bad, res)
		}

		outlineArgs, err := json.Marshal(map[string]any{"path": bad})
		if err != nil {
			t.Fatal(err)
		}
		res = reg.Run(ctx, tools.Call{Name: toolReviewDevmapOutline, Arguments: outlineArgs})
		if !res.IsError {
			t.Errorf("review_devmap_outline(path=%q) succeeded (%+v), want error", bad, res)
		}
	}

	if len(grepClient.reqs) != 0 {
		t.Errorf("dcgrep.Search was invoked %d times for refused paths: %+v", len(grepClient.reqs), grepClient.reqs)
	}
	if devmapClient.calls != 0 {
		t.Errorf("devmapClient.Advanced was invoked %d times for refused paths, want 0", devmapClient.calls)
	}
}
