package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestReadRefusalAtAndContainedRelRefuseQuotedTrailingDotAndControls(t *testing.T) {
	root := t.TempDir()
	// Create a normal file inside the repository so positive control works.
	if err := os.WriteFile(filepath.Join(root, "normal.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := &Registry{deps: Deps{Root: root}}

	// Adversarial probes FS-01..FS-03 plus preserved controls.
	refused := []string{
		`"id_rsa."/`,
		`".git."/`,
		`".devcouncil."/`,
		`.env.`,
		`C:.env`,
		`\\server\share\.env`,
		`.env::$DATA`,
	}
	for _, p := range refused {
		if why := readRefusalAt(root, p); why == "" {
			t.Errorf("readRefusalAt(root, %q) = \"\", want refusal", p)
		}
		if rel, ok := reg.containedRel(p); ok {
			t.Errorf("containedRel(%q) = (%q, true), want (_, false)", p, rel)
		}
	}

	// Normal file remains allowed and contained.
	if why := readRefusalAt(root, "normal.go"); why != "" {
		t.Errorf("readRefusalAt(root, %q) = %q, want \"\"", "normal.go", why)
	}
	if rel, ok := reg.containedRel("normal.go"); !ok || rel != "normal.go" {
		t.Errorf("containedRel(%q) = (%q, %v), want (%q, true)", "normal.go", rel, ok, "normal.go")
	}
}

func TestPathWithinAndLeaseShimDirHandleIrregularJunctions(t *testing.T) {
	origResolve := resolvePathFunc
	t.Cleanup(func() { resolvePathFunc = origResolve })

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "repo")
	repoBin := filepath.Join(root, "bin")
	outside := filepath.Join(base, "outside")
	outsideJunction := filepath.Join(outside, "junc-into-repo")
	for _, d := range []string{repoBin, outsideJunction} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("junction outside repo pointing inside repo is detected as within root", func(t *testing.T) {
		resolvePathFunc = func(p string) (string, error) {
			if filepath.Clean(p) == filepath.Clean(outsideJunction) {
				return repoBin, nil
			}
			return winpath.ResolvePath(p)
		}
		if !pathWithin(root, outsideJunction) {
			t.Fatalf("pathWithin(%q, %q) = false, want true when junction resolves inside root", root, outsideJunction)
		}
		t.Setenv("WAYLODE_LEASE_BIN", outsideJunction)
		t.Setenv("GITPULSE_LEASE_BIN", "")
		if got := leaseShimDir(root); got != "" {
			t.Fatalf("leaseShimDir(%q) = %q, want \"\" for junction into repo", root, got)
		}
	})

	t.Run("unresolvable ModeIrregular entry fails closed", func(t *testing.T) {
		resolvePathFunc = func(p string) (string, error) {
			if filepath.Clean(p) == filepath.Clean(outsideJunction) {
				return "", fmt.Errorf("%w: simulated irregular entry", winpath.ErrUnresolvableReparsePoint)
			}
			return winpath.ResolvePath(p)
		}
		if !pathWithin(root, outsideJunction) {
			t.Fatalf("pathWithin(%q, %q) = false, want true (fail closed) on unresolvable reparse point", root, outsideJunction)
		}
		t.Setenv("WAYLODE_LEASE_BIN", outsideJunction)
		t.Setenv("GITPULSE_LEASE_BIN", "")
		if got := leaseShimDir(root); got != "" {
			t.Fatalf("leaseShimDir(%q) = %q, want \"\" when reparse point cannot be resolved", root, got)
		}
	})
}

func newPureGoBoundaryRegistry(t *testing.T, root string, posture string) *Registry {
	t.Helper()
	regFlags := flags.New()
	if err := flags.DefineHarnessFlags(regFlags); err != nil {
		t.Fatal(err)
	}
	if err := regFlags.LoadConfig(map[string]string{flags.HarnessPosture: posture}); err != nil {
		t.Fatal(err)
	}
	g, err := gate.New(regFlags, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &Registry{
		deps:    Deps{Root: root, Gate: g},
		session: &Session{},
	}
}

func TestDevCouncilBoundariesRefuseWindowsAliasesAndReservedDevices(t *testing.T) {
	t.Run("gitStage refuses quoted trailing-dot secret alias", func(t *testing.T) {
		root := t.TempDir()
		for _, args := range [][]string{
			{"init", "-q"}, {"config", "user.email", "t@test"}, {"config", "user.name", "t"},
		} {
			cmd := exec.CommandContext(t.Context(), "git", args...)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		reg := newPureGoBoundaryRegistry(t, root, flags.PostureDev)
		for _, bad := range []string{`"id_rsa."/`, "CON"} {
			raw, err := json.Marshal(map[string]any{"paths": []string{bad}})
			if err != nil {
				t.Fatal(err)
			}
			res := reg.gitStage(context.Background(), tools.Call{ID: "c1", Name: "devcouncil_git_stage", Arguments: raw})
			if !res.IsError || !strings.Contains(res.Text, "does not resolve inside the repository") {
				t.Fatalf("gitStage(%q) = %+v, want inside-repository refusal", bad, res)
			}
		}
	})

	t.Run("deleteFile refuses CON without unlinking file", func(t *testing.T) {
		root := t.TempDir()
		conPath := filepath.Join(root, "CON")
		if runtime.GOOS != "windows" {
			if err := os.WriteFile(conPath, []byte("keep-me\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Dev posture allows unleased in-repo deletes so this proves CON is
		// refused by safe path normalization before pinForOp / pinned.Remove.
		reg := newPureGoBoundaryRegistry(t, root, flags.PostureDev)
		raw, err := json.Marshal(map[string]string{"path": "CON"})
		if err != nil {
			t.Fatal(err)
		}
		res := reg.deleteFile(context.Background(), tools.Call{ID: "c1", Name: "devcouncil_delete_file", Arguments: raw})
		if !res.IsError {
			t.Fatalf("deleteFile(CON): expected error, got %+v", res)
		}
		if runtime.GOOS != "windows" {
			if _, err := os.Stat(conPath); err != nil {
				t.Fatalf("CON file was removed or unreadable after refused deleteFile: %v", err)
			}
		}
	})

	t.Run("resolveContainmentAllowPaths rejects trailing-dot alias and reserved device", func(t *testing.T) {
		root := t.TempDir()
		for _, bad := range []string{`"id_rsa."/`, "CON", ".env.", "C:.env"} {
			if got, err := resolveContainmentAllowPaths(root, []string{bad}); err == nil {
				t.Errorf("resolveContainmentAllowPaths(%q) = (%v, nil), want error", bad, got)
			}
		}
		got, err := resolveContainmentAllowPaths(root, []string{"pkg/foo.go"})
		if err != nil {
			t.Fatalf("resolveContainmentAllowPaths(pkg/foo.go) unexpected error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("resolveContainmentAllowPaths(pkg/foo.go) = %v, want 1 entry", got)
		}
	})

	t.Run("canonicalWriteRel falls back to opaque barrier for unsafe paths", func(t *testing.T) {
		root := t.TempDir()
		reg := &Registry{deps: Deps{Root: root}}
		for _, bad := range []string{`"id_rsa."/`, ".env.", "CON", "C:.env"} {
			if rel, ok := reg.canonicalWriteRel(bad); ok || rel != "" {
				t.Errorf("canonicalWriteRel(%q) = (%q, %v), want (\"\", false)", bad, rel, ok)
			}
		}
		if rel, ok := reg.canonicalWriteRel("pkg/foo.go"); !ok || rel != "pkg/foo.go" {
			t.Errorf("canonicalWriteRel(\"pkg/foo.go\") = (%q, %v), want (\"pkg/foo.go\", true)", rel, ok)
		}
	})
}

func TestNoDirectPolicyNormalizeRepoPathOutsideCentralWrapper(t *testing.T) {
	allowedFuncs := map[string]bool{
		"normalizeRepoPathGuarded": true,
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading devcouncil dir: %v", err)
	}
	fset := token.NewFileSet()
	var violations []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel == nil || sel.Sel.Name != "NormalizeRepoPath" {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok || ident.Name != "policy" {
					return true
				}
				if !allowedFuncs[fn.Name.Name] {
					pos := fset.Position(sel.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d in %s", name, pos.Line, fn.Name.Name))
				}
				return true
			})
		}
	}
	if len(violations) > 0 {
		t.Fatalf("direct policy.NormalizeRepoPath calls outside central wrapper:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestWithholdDiffAndHistoryDiffWithholdWindowsAliasedSecrets(t *testing.T) {
	probePaths := []string{
		"id_rsa.",
		"server.pem.",
		"secrets./token",
		".aws /credentials",
		"id_rsa.::$DATA",
	}

	buildSection := func(p, body string) string {
		return fmt.Sprintf(
			"diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -0,0 +1 @@\n+%s\n",
			p, p, p, p, body,
		)
	}

	var sb strings.Builder
	sb.WriteString(buildSection("pkg/safe.go", "package pkg"))
	for i, p := range probePaths {
		sb.WriteString(buildSection(p, fmt.Sprintf("SECRET_MARKER_%d", i)))
	}
	sb.WriteString(buildSection("notes.txt.", "UNSAFE_NON_SECRET_MARKER"))
	diff := sb.String()

	check := func(t *testing.T, label, kept string, withheld []withheldRead) {
		t.Helper()
		if !strings.Contains(kept, "package pkg") {
			t.Errorf("%s: safe section was unexpectedly removed; kept=\n%s", label, kept)
		}
		for i, p := range probePaths {
			marker := fmt.Sprintf("SECRET_MARKER_%d", i)
			if strings.Contains(kept, marker) {
				t.Errorf("%s: leaked secret body %q for aliased path %q", label, marker, p)
			}
		}
		if strings.Contains(kept, "UNSAFE_NON_SECRET_MARKER") {
			t.Errorf("%s: leaked non-secret unsafe Windows path body", label)
		}

		rules := make(map[string]string, len(withheld))
		for _, w := range withheld {
			rules[w.Path] = w.Rule
		}
		for _, p := range probePaths {
			rule, ok := rules[p]
			if !ok {
				t.Errorf("%s: probe path %q not recorded in withheld=%+v", label, p, withheld)
				continue
			}
			if rule != string(policy.RuleSecretRead) {
				t.Errorf("%s: probe path %q withheld with rule %q, want %q", label, p, rule, string(policy.RuleSecretRead))
			}
		}
		if rule, ok := rules["notes.txt."]; !ok {
			t.Errorf("%s: non-secret unsafe path %q not recorded in withheld=%+v", label, "notes.txt.", withheld)
		} else if rule != ruleOutsideRoot {
			t.Errorf("%s: non-secret unsafe path %q withheld with rule %q, want %q", label, "notes.txt.", rule, ruleOutsideRoot)
		}
	}

	reg := &Registry{deps: Deps{Root: t.TempDir()}}
	keptWork, withheldWork := reg.withholdDiff(diff)
	check(t, "withholdDiff", keptWork, withheldWork)

	keptHist, withheldHist := withholdHistoryDiff(diff)
	check(t, "withholdHistoryDiff", keptHist, withheldHist)
}
