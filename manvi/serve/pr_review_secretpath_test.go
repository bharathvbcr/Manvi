package serve

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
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

func TestDevMapBlastWithholdsSecretPathsFromCollectionsAndPrompt(t *testing.T) {
	root := t.TempDir()
	base := "1111111111111111111111111111111111111111"
	head := "2222222222222222222222222222222222222222"

	makeBlast := func(seeds, impacted, files, tests []map[string]any) string {
		t.Helper()
		if seeds == nil {
			seeds = []map[string]any{}
		}
		if impacted == nil {
			impacted = []map[string]any{}
		}
		if files == nil {
			files = []map[string]any{}
		}
		if tests == nil {
			tests = []map[string]any{}
		}
		raw, err := json.Marshal(map[string]any{
			"change":        base + ".." + head,
			"complete":      true,
			"changed_files": []any{},
			"repository":    map[string]any{"root": root},
			"seeds":         seeds,
			"impacted":      impacted,
			"files":         files,
			"tests":         tests,
			"unattributed":  []any{},
			"unavailable":   []any{},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	t.Run("isSecretBlastPath catches empty FilePath with secret QualifiedName", func(t *testing.T) {
		for _, tc := range []struct {
			filePath, qualifiedName string
			want                    bool
		}{
			{"", ".env::DB_SECRET", true},
			{"", "certs/server.pem::CertBlock", true},
			{"", "conf/.env.prod::ProdEnvCaller", true},
			{"", "../.env::ParentSecret", true},
			{".env", "pkg/safe.go::Safe", true},
			{"deploy/id_rsa", "", true},
			{"a.go", "a.go::PublicFunc", false},
			{"", "a.go::PublicFunc", false},
			{"a_test.go", "", false},
		} {
			if got := isSecretBlastPath(tc.filePath, tc.qualifiedName); got != tc.want {
				t.Errorf("isSecretBlastPath(%q, %q) = %v, want %v", tc.filePath, tc.qualifiedName, got, tc.want)
			}
		}
	})

	t.Run("filters seeds, impacted, files, tests, and secret QualifiedName", func(t *testing.T) {
		blastJSON := makeBlast(
			[]map[string]any{
				{"file_path": "a.go", "qualified_name": "a.go::PublicFunc", "distance": 0},
				{"file_path": ".env", "qualified_name": ".env::DB_SECRET", "distance": 0},
				{"file_path": "wrapper.go", "qualified_name": "certs/server.pem::CertBlock", "distance": 0},
			},
			[]map[string]any{
				{"file_path": "c.go", "qualified_name": "c.go::SafeCaller", "distance": 1, "confidence": 0.95},
				{"file_path": "deploy/id_rsa", "qualified_name": "deploy/id_rsa::KeyCaller", "distance": 1, "confidence": 0.95},
				{"file_path": "wrapper.go", "qualified_name": "conf/.env.prod::ProdEnvCaller", "distance": 1, "confidence": 0.95},
				{"file_path": "d.go", "qualified_name": "d.go::FarSafe", "distance": 2, "confidence": 0.95},
				{"file_path": "secrets/tls.key", "qualified_name": "secrets/tls.key::FarSecret", "distance": 2, "confidence": 0.95},
			},
			[]map[string]any{
				{"path": "c.go", "nearest_distance": 1},
				{"path": ".env", "nearest_distance": 1},
				{"path": "deploy/id_rsa", "nearest_distance": 1},
			},
			[]map[string]any{
				{"path": "a_test.go", "distance": 1},
				{"path": ".env.test", "distance": 1},
				{"path": "certs/test.pem", "distance": 1},
			},
		)
		dm := &fakeBlastDevmap{data: blastJSON}
		mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
		view := mod.devmapImpactRunner(root, head, false)(context.Background(), base)

		if view.report.Status != PRDevMapImpactUsed {
			t.Fatalf("status = %q (reason=%q), want used", view.report.Status, view.report.Reason)
		}
		if !slices.Equal(view.changedSymbols, []string{"a.go::PublicFunc"}) {
			t.Errorf("changedSymbols = %v, want [a.go::PublicFunc]", view.changedSymbols)
		}
		if len(view.directCallers) != 1 || view.directCallers[0].QualifiedName != "c.go::SafeCaller" {
			t.Errorf("directCallers = %+v, want only c.go::SafeCaller", view.directCallers)
		}
		if !slices.Equal(view.callerFiles, []string{"c.go"}) {
			t.Errorf("callerFiles = %v, want [c.go]", view.callerFiles)
		}
		if !slices.Equal(view.tests, []string{"a_test.go"}) {
			t.Errorf("tests = %v, want [a_test.go]", view.tests)
		}
		if view.report.DeeperImpacted != 1 {
			t.Errorf("DeeperImpacted = %d, want 1 (only d.go::FarSafe)", view.report.DeeperImpacted)
		}
		if view.report.Complete {
			t.Errorf("Complete = true, want false when secret blast entries are withheld")
		}
		if view.report.CompletenessEnvelope == nil || view.report.CompletenessEnvelope.Complete {
			t.Fatalf("CompletenessEnvelope = %+v, want non-nil with Complete=false", view.report.CompletenessEnvelope)
		}
		if !slices.Contains(view.report.CompletenessEnvelope.DegradedReasons, "blast_secret_path_skipped") {
			t.Errorf("DegradedReasons = %v, want blast_secret_path_skipped", view.report.CompletenessEnvelope.DegradedReasons)
		}

		var prompt strings.Builder
		writePRImpactSection(&prompt, view, []string{"a.go"})
		rendered := prompt.String()
		for _, leak := range []string{".env", "DB_SECRET", "server.pem", "CertBlock", "id_rsa", "KeyCaller", "ProdEnvCaller", "tls.key", "test.pem"} {
			if strings.Contains(rendered, leak) {
				t.Errorf("writePRImpactSection leaked secret token %q:\n%s", leak, rendered)
			}
		}
		for _, want := range []string{"a.go::PublicFunc", "c.go::SafeCaller", "a_test.go"} {
			if !strings.Contains(rendered, want) {
				t.Errorf("writePRImpactSection missing ordinary entry %q:\n%s", want, rendered)
			}
		}
	})

	t.Run("all-secret seeds early return in addEdges does not leave raw secret directCallers", func(t *testing.T) {
		blastJSON := makeBlast(
			[]map[string]any{
				{"file_path": ".env", "qualified_name": ".env::ONLY_SECRET_SEED", "distance": 0},
			},
			[]map[string]any{
				{"file_path": "deploy/id_rsa", "qualified_name": "deploy/id_rsa::SecretCaller", "distance": 1, "confidence": 0.95},
				{"file_path": "c.go", "qualified_name": "c.go::NormalCaller", "distance": 1, "confidence": 0.95},
			},
			[]map[string]any{
				{"path": "deploy/id_rsa", "nearest_distance": 1},
				{"path": "c.go", "nearest_distance": 1},
			},
			nil,
		)
		dm := &fakeBlastDevmap{data: blastJSON}
		mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
		view := mod.devmapImpactRunner(root, head, false)(context.Background(), base)

		if len(view.changedSymbols) != 0 {
			t.Errorf("changedSymbols = %v, want empty", view.changedSymbols)
		}
		if len(view.directCallers) != 1 || view.directCallers[0].QualifiedName != "c.go::NormalCaller" {
			t.Errorf("directCallers = %+v, want only c.go::NormalCaller", view.directCallers)
		}
		if !slices.Equal(view.callerFiles, []string{"c.go"}) {
			t.Errorf("callerFiles = %v, want [c.go]", view.callerFiles)
		}
		if view.report.Complete {
			t.Errorf("Complete = true, want false")
		}
		if view.report.CompletenessEnvelope == nil || !slices.Contains(view.report.CompletenessEnvelope.DegradedReasons, "blast_secret_path_skipped") {
			t.Errorf("DegradedReasons = %+v, want blast_secret_path_skipped", view.report.CompletenessEnvelope)
		}
	})

	t.Run("neighbor query failure early return in addEdges does not leave raw secret directCallers", func(t *testing.T) {
		blastJSON := makeBlast(
			[]map[string]any{
				{"file_path": "a.go", "qualified_name": "a.go::PublicFunc", "distance": 0},
			},
			[]map[string]any{
				{"file_path": "certs/private.pem", "qualified_name": "certs/private.pem::LeakOnFail", "distance": 1, "confidence": 0.95},
				{"file_path": "c.go", "qualified_name": "c.go::NormalCaller", "distance": 1, "confidence": 0.95},
			},
			nil,
			nil,
		)
		// Returning invalid JSON for neighbors forces prNeighborEdges to record a
		// failure with zero edges, triggering the early return in addEdges.
		dm := &fakeBlastDevmap{
			data:   blastJSON,
			byKind: map[mapclient.QueryKind]string{devmapext.QueryNeighbors: "not-json"},
		}
		mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
		view := mod.devmapImpactRunner(root, head, false)(context.Background(), base)

		if len(view.directCallers) != 1 || view.directCallers[0].QualifiedName != "c.go::NormalCaller" {
			t.Errorf("directCallers = %+v, want only c.go::NormalCaller", view.directCallers)
		}
		if view.report.Complete {
			t.Errorf("Complete = true, want false")
		}
		if view.report.CompletenessEnvelope == nil || !slices.Contains(view.report.CompletenessEnvelope.DegradedReasons, "blast_secret_path_skipped") {
			t.Errorf("DegradedReasons = %+v, want blast_secret_path_skipped", view.report.CompletenessEnvelope)
		}
	})
}

func TestPRReviewIncrementalWideningSkipsSecretCallerFiles(t *testing.T) {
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
	write("a.go", "package p\nfunc A() int { return 1 }\n")
	write("b.go", "package p\nfunc B() int { return 2 }\n")
	write(".env", "KEY=1\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")

	write("a.go", "package p\nfunc A() int { return 10 }\n")
	write(".env", "KEY=2\n")
	git("add", ".")
	git("commit", "-qm", "head1")
	head1 := git("rev-parse", "HEAD")

	write("b.go", "package p\nfunc B() int { return 20 }\n")
	git("add", ".")
	git("commit", "-qm", "head2")
	head2 := git("rev-parse", "HEAD")

	// Stubbed prImpactRunner directly supplying a secret path in callerFiles
	// verifies the incremental widening loop in pr_review.go guards itself
	// independently of devmapImpactRunner.
	stubImpact := func(_ context.Context, _ string) prImpactView {
		return prImpactView{
			report:      PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: true},
			callerFiles: []string{".env", "a.go"},
		}
	}
	scope, err := buildPRDiffScope(context.Background(), dir, base, head2, head1, nil, stubImpact)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(scope.Impact.report.WidenedFiles, []string{"a.go"}) {
		t.Errorf("WidenedFiles = %v, want [a.go]", scope.Impact.report.WidenedFiles)
	}
	if slices.Contains(scope.FilesReviewed, ".env") {
		t.Errorf("FilesReviewed = %v, must not include secret path .env", scope.FilesReviewed)
	}
}

func TestPRWithholdSecretSectionsAndDevmapFilterWithholdWindowsAliases(t *testing.T) {
	probePaths := []string{
		"id_rsa.",
		"server.pem.",
		"secrets./token",
		".aws /credentials",
		"id_rsa.::$DATA",
	}

	t.Run("prWithholdSecretSections omits all V3-26 Windows-aliased secret paths", func(t *testing.T) {
		var sb strings.Builder
		for i, p := range probePaths {
			sb.WriteString("diff --git a/" + p + " b/" + p + "\n")
			sb.WriteString("--- a/" + p + "\n+++ b/" + p + "\n")
			sb.WriteString("@@ -0,0 +1 @@\n+SECRET_V3_26_" + string(rune('A'+i)) + "\n")
		}
		kept, omitted := prWithholdSecretSections(splitPRDiff(sb.String()))
		if len(kept) != 0 {
			t.Fatalf("kept = %d (%+v), want 0", len(kept), kept)
		}
		if len(omitted) != len(probePaths) {
			t.Fatalf("omitted = %d (%+v), want %d", len(omitted), omitted, len(probePaths))
		}
		for i, p := range probePaths {
			if omitted[i].Path != p || omitted[i].Reason != PROmitSecretPath {
				t.Errorf("omitted[%d] = %+v, want {Path:%q Reason:%q}", i, omitted[i], p, PROmitSecretPath)
			}
		}
	})

	t.Run("prWithholdSecretSections reports non-secret unsafe Windows paths as unsafe_path", func(t *testing.T) {
		diff := "diff --git a/pkg/safe.go b/pkg/safe.go\n" +
			"--- a/pkg/safe.go\n+++ b/pkg/safe.go\n@@ -1 +1 @@\n-a\n+b\n" +
			"diff --git a/notes.txt. b/notes.txt.\n" +
			"--- a/notes.txt.\n+++ b/notes.txt.\n@@ -0,0 +1 @@\n+hello\n"
		kept, omitted := prWithholdSecretSections(splitPRDiff(diff))
		if len(kept) != 1 || kept[0].path != "pkg/safe.go" {
			t.Fatalf("kept = %+v, want only pkg/safe.go", kept)
		}
		if len(omitted) != 1 || omitted[0] != (PRFileOmission{Path: "notes.txt.", Reason: PROmitUnsafePath}) {
			t.Fatalf("omitted = %+v, want [{Path:notes.txt. Reason:unsafe_path}]", omitted)
		}
	})

	t.Run("filterSecretPathsValue scrubs V3-26 aliased secret paths without mangling normal DevMap strings", func(t *testing.T) {
		payload := []byte(`{
			"id_rsa.": "dropped-key",
			"items": [
				"server.pem.",
				{"path": "secrets./token", "line": 1},
				{"file_path": ".aws /credentials", "line": 2},
				{"path": "pkg/ok.go", "qualified_name": "pkg/ok.go::Run", "note": "All checks passed.", "ref": "id_rsa.::$DATA"}
			]
		}`)
		filtered, withheld, err := filterSecretPathsInDevmapJSON(payload)
		if err != nil {
			t.Fatalf("filterSecretPathsInDevmapJSON: %v", err)
		}
		if withheld != 5 {
			t.Errorf("withheld = %d, want 5; filtered = %s", withheld, filtered)
		}
		for _, leak := range probePaths {
			if strings.Contains(filtered, leak) {
				t.Errorf("aliased secret path %q leaked in filtered JSON: %s", leak, filtered)
			}
		}
		if !strings.Contains(filtered, "pkg/ok.go::Run") {
			t.Errorf("legitimate DevMap qualified_name was wrongly scrubbed: %s", filtered)
		}
		if !strings.Contains(filtered, "All checks passed.") {
			t.Errorf("legitimate prose string ending in period was wrongly scrubbed: %s", filtered)
		}
		if !strings.Contains(filtered, "[WITHHELD_SECRET_PATH]") {
			t.Errorf("expected [WITHHELD_SECRET_PATH] marker in filtered JSON: %s", filtered)
		}
	})

	t.Run("review_grep withholds matches on Windows-aliased secret paths", func(t *testing.T) {
		matches := make([]dcgrep.Match, 0, len(probePaths)+1)
		matches = append(matches, dcgrep.Match{Path: "pkg/foo.go", LineNumber: 1, Line: "package pkg"})
		for _, p := range probePaths {
			matches = append(matches, dcgrep.Match{Path: p, LineNumber: 1, Line: "SECRET_LINE_" + p})
		}
		grepClient := &fakePRReviewGrepClient{matches: matches}
		reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{
			grep:       grepClient,
			dcScrubber: &dcredact.Scrubber{},
			allowance:  maxPRReviewToolBytes,
			atHead:     true,
		})
		if err != nil {
			t.Fatalf("buildPRReviewToolRegistry: %v", err)
		}
		args, err := json.Marshal(map[string]any{"pattern": "SECRET"})
		if err != nil {
			t.Fatal(err)
		}
		res := reg.Run(context.Background(), tools.Call{Name: toolReviewGrep, Arguments: args})
		if res.IsError {
			t.Fatalf("review_grep returned error: %s", res.Text)
		}
		if !strings.Contains(res.Text, "dcgrep matches=1 withheld_secret_paths=5") {
			t.Errorf("unexpected review_grep summary: %s", res.Text)
		}
		for _, p := range probePaths {
			if strings.Contains(res.Text, "SECRET_LINE_"+p) {
				t.Errorf("review_grep leaked secret match for %q: %s", p, res.Text)
			}
		}
	})
}
