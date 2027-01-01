package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	sampleGoMod = `module github.com/bharathvbcr/Manvi/manvi

go 1.27.5

require (
	github.com/awnumar/memguard v0.23.0
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261214002113-1d82b1cf63bb
	github.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18
	github.com/quasilyte/go-ruleguard/dsl v0.3.23
	golang.org/x/sys v0.51.0
)

require (
	github.com/awnumar/memcall v0.4.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
)
`
	sampleVerifySh = `#!/usr/bin/env bash
allowed_base='github\.com/awnumar/(memguard|memcall)|golang\.org/x/(crypto|sys)|github\.com/bharathvbcr/DevCouncil/backend/go_orchestrator'
allowed_nocgo="^(${allowed_base})(/|$)"
allowed_cgo="^(${allowed_base}|github\.com/bharathvbcr/gusset)(/|$)"
`
	sampleGateGo        = "// The gate's Matcher stays nil: fnmatch decides every pattern question\n"
	sampleGussetCheckGo = "func MatcherWithLogWriter(w io.Writer) policy.Matcher { return nil }\n"
	sampleGussetTestGo  = "func TestEvaluateHostWriteUsesGussetMatcher(t *testing.T) {}\nfunc TestGussetAndGoFnmatchDifferentialParity(t *testing.T) {}\nfunc TestEvaluateHostWriteFailsClosedOnPoisonedHandle(t *testing.T) {}\n"
)

func setupFixtureRepo(t *testing.T, goMod, verifySh string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"manvi/go.mod":                           goMod,
		"verify.sh":                              verifySh,
		"manvi/cmd/manvi/gate.go":                sampleGateGo,
		"manvi/gussetcheck/check.go":             sampleGussetCheckGo,
		"manvi/serve/gusset_policy_test.go":      sampleGussetTestGo,
		"README.md":                              "intro\n<!-- BEGIN GENERATED: readme-gusset-approach -->\nstale\n<!-- END GENERATED: readme-gusset-approach -->\nmid\n<!-- BEGIN GENERATED: readme-go-dependencies -->\nstale\n<!-- END GENERATED: readme-go-dependencies -->\n",
		"CONTRIBUTING.md":                        "intro\n<!-- BEGIN GENERATED: contributing-go-dependencies -->\nstale\n<!-- END GENERATED: contributing-go-dependencies -->\n",
		"docs/ARCHITECTURE.md":                   "intro\n<!-- BEGIN GENERATED: architecture-go-dependencies -->\nstale\n<!-- END GENERATED: architecture-go-dependencies -->\n",
		"docs/04-visual-architecture-guide.html": "<div>\n  <!-- BEGIN GENERATED: visual-guide-gusset-callout -->\n  stale\n  <!-- END GENERATED: visual-guide-gusset-callout -->\n</div>\n<div class=\"card\">\n  <!-- BEGIN GENERATED: visual-guide-go-dependencies -->\n  stale\n  <!-- END GENERATED: visual-guide-go-dependencies -->\n</div>\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

func TestParseGoModAndAllowlists(t *testing.T) {
	allow, err := parseVerifyAllowlists(sampleVerifySh)
	if err != nil {
		t.Fatalf("parseVerifyAllowlists: %v", err)
	}
	ver, direct, indirect, err := parseGoMod(sampleGoMod, allow)
	if err != nil {
		t.Fatalf("parseGoMod: %v", err)
	}
	if ver != "1.27.5" {
		t.Fatalf("go version = %q, want 1.27.5", ver)
	}
	if len(direct) != 5 {
		t.Fatalf("direct deps = %d, want 5: %+v", len(direct), direct)
	}
	if len(indirect) != 2 {
		t.Fatalf("indirect deps = %d, want 2: %+v", len(indirect), indirect)
	}
	scopes := map[string]string{}
	for _, d := range direct {
		scopes[d.Module] = d.Scope
	}
	if scopes["github.com/bharathvbcr/gusset"] != "cgo-only" {
		t.Errorf("gusset scope = %q, want cgo-only", scopes["github.com/bharathvbcr/gusset"])
	}
	if scopes["github.com/quasilyte/go-ruleguard/dsl"] != "lint-only" {
		t.Errorf("ruleguard scope = %q, want lint-only", scopes["github.com/quasilyte/go-ruleguard/dsl"])
	}
	if scopes["github.com/awnumar/memguard"] != "cgo-off + cgo" {
		t.Errorf("memguard scope = %q, want cgo-off + cgo", scopes["github.com/awnumar/memguard"])
	}
}

func TestFixIsIdempotentAndCheckCatchesDrift(t *testing.T) {
	dir := setupFixtureRepo(t, sampleGoMod, sampleVerifySh)

	var out, errBuf bytes.Buffer
	if err := run([]string{"--root", dir, "--check"}, &out, &errBuf); err == nil {
		t.Fatal("expected --check to fail on stale fixture docs")
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"--root", dir, "--fix"}, &out, &errBuf); err != nil {
		t.Fatalf("--fix failed: %v (stderr: %s)", err, errBuf.String())
	}

	// Second --fix run must produce zero updates.
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"--root", dir, "--fix"}, &out, &errBuf); err != nil {
		t.Fatalf("second --fix failed: %v", err)
	}
	if !strings.Contains(out.String(), "already up to date") {
		t.Fatalf("expected second --fix to report already up to date, got: %s", out.String())
	}

	// --check must now succeed cleanly.
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"--root", dir, "--check"}, &out, &errBuf); err != nil {
		t.Fatalf("--check after --fix failed: %v (stderr: %s)", err, errBuf.String())
	}

	// Editing go.mod without regenerating must fail --check.
	mutated := strings.Replace(sampleGoMod, "golang.org/x/sys v0.51.0", "golang.org/x/sys v0.51.0\n\texample.com/newdep v1.0.0", 1)
	if err := os.WriteFile(filepath.Join(dir, "manvi", "go.mod"), []byte(mutated), 0o600); err != nil {
		t.Fatalf("mutate go.mod: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"--root", dir, "--check"}, &out, &errBuf); err == nil {
		t.Fatal("expected --check to fail after go.mod changed without regeneration")
	}
	if !strings.Contains(errBuf.String(), "example.com/newdep") {
		t.Fatalf("expected diff to mention example.com/newdep, got: %s", errBuf.String())
	}
}
