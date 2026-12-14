package contract

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// scanServeErrorCodesAST returns the sorted list of all E_* string constants
// declared in non-test manvi/serve/*.go files.
func scanServeErrorCodesAST(t *testing.T) []string {
	t.Helper()
	serveDir := filepath.Join(moduleRoot, "serve")
	entries, err := os.ReadDir(serveDir)
	if err != nil {
		t.Fatalf("read %s: %v", serveDir, err)
	}
	fset := token.NewFileSet()
	seen := map[string]struct{}{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(serveDir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse serve/%s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, val := range vs.Values {
					lit, ok := val.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					s, err := strconv.Unquote(lit.Value)
					if err == nil && strings.HasPrefix(s, "E_") {
						seen[s] = struct{}{}
					}
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for code := range seen {
		out = append(out, code)
	}
	slices.Sort(out)
	if len(out) < 20 {
		t.Fatalf("found only %d E_* constants in manvi/serve/*.go; this check examined almost nothing", len(out))
	}
	return out
}

// TestServeHostPlaneDocumentsHelloAndErrorCodes verifies that
// docs/SERVE_HOST_PLANE.md documents every field of HelloParams, HelloResult,
// and OpLimit from contracts/serve.ops.schema.json, and every E_* error code
// declared in non-test manvi/serve/*.go files.
func TestServeHostPlaneDocumentsHelloAndErrorCodes(t *testing.T) {
	rawSchema := readDoc(t, filepath.Join(docRoot, "contracts", "serve.ops.schema.json"))
	var schema struct {
		Errors []string                   `json:"errors"`
		Types  map[string]serveSchemaNode `json:"types"`
	}
	if err := json.Unmarshal([]byte(rawSchema), &schema); err != nil {
		t.Fatalf("parse contracts/serve.ops.schema.json: %v", err)
	}

	doc := readDoc(t, filepath.Join(docRoot, "docs", "SERVE_HOST_PLANE.md"))

	for _, typeName := range []string{"HelloParams", "HelloResult", "OpLimit"} {
		typ, ok := schema.Types[typeName]
		if !ok || len(typ.Fields) == 0 {
			t.Fatalf("contracts/serve.ops.schema.json is missing type %q", typeName)
		}
		fieldNames := make([]string, 0, len(typ.Fields))
		for name := range typ.Fields {
			fieldNames = append(fieldNames, name)
		}
		slices.Sort(fieldNames)
		for _, field := range fieldNames {
			if !strings.Contains(doc, "`"+field+"`") {
				t.Errorf("docs/SERVE_HOST_PLANE.md does not document %s field %q (regenerate with MANVI_UPDATE_CONTRACT=1 go test ./serve -run TestServeContractMatchesGoTypes)", typeName, field)
			}
		}
	}

	declaredCodes := scanServeErrorCodesAST(t)
	if !slices.Equal(schema.Errors, declaredCodes) {
		t.Errorf("contracts/serve.ops.schema.json errors do not match non-test manvi/serve/*.go:\n schema: %v\n go:     %v",
			schema.Errors, declaredCodes)
	}
	for _, code := range declaredCodes {
		if !strings.Contains(doc, "`"+code+"`") {
			t.Errorf("docs/SERVE_HOST_PLANE.md does not document error code %q (regenerate with MANVI_UPDATE_CONTRACT=1 go test ./serve -run TestServeContractMatchesGoTypes)", code)
		}
	}
}

// TestCredentialFDDocumentedAcrossHostDocs verifies that MANVI_CREDENTIAL_FD v1
// and accepts_credential_fd are documented in docs/SERVE_HOST_PLANE.md,
// README.md, and docs/CLI_AND_CONFIGURATION.md.
func TestCredentialFDDocumentedAcrossHostDocs(t *testing.T) {
	fdSrc := readDoc(t, filepath.Join(moduleRoot, "credentials", "fdsource.go"))
	if !strings.Contains(fdSrc, `CredentialFDEnv = "MANVI_CREDENTIAL_FD"`) {
		t.Fatal("manvi/credentials/fdsource.go no longer declares CredentialFDEnv = \"MANVI_CREDENTIAL_FD\"")
	}
	verSrc := readDoc(t, filepath.Join(moduleRoot, "cmd", "manvi", "version.go"))
	if !strings.Contains(verSrc, `json:"accepts_credential_fd"`) {
		t.Fatal("manvi/cmd/manvi/version.go no longer declares json:\"accepts_credential_fd\"")
	}

	for _, relPath := range []string{
		"README.md",
		filepath.Join("docs", "SERVE_HOST_PLANE.md"),
		filepath.Join("docs", "CLI_AND_CONFIGURATION.md"),
	} {
		doc := readDoc(t, filepath.Join(docRoot, relPath))
		if !strings.Contains(doc, "MANVI_CREDENTIAL_FD") {
			t.Errorf("%s does not document MANVI_CREDENTIAL_FD", relPath)
		}
		if !strings.Contains(doc, "accepts_credential_fd") {
			t.Errorf("%s does not document accepts_credential_fd", relPath)
		}
	}
}

// TestGoModReplaceTargetsDocumentedForConsumers verifies that the Go
// build/embedding instructions in README.md, docs/SERVE_HOST_PLANE.md, and
// docs/COMPUTER_USE_FOUNDATIONS.md match how manvi/go.mod resolves its
// sibling modules. With local replace directives, every one is documented for
// consumers to mirror. Without them (DevCouncil and gusset are required at
// pinned pseudo-versions), no doc may still tell a consumer to add a replace
// for a bharathvbcr module, and each names go.work as the local-checkout route.
func TestGoModReplaceTargetsDocumentedForConsumers(t *testing.T) {
	gomod := readDoc(t, filepath.Join(moduleRoot, "go.mod"))
	re := regexp.MustCompile(`(?m)^replace\s+(\S+)\s+=>\s+(\S+)\s*$`)
	matches := re.FindAllStringSubmatch(gomod, -1)

	consumerDocs := []string{
		"README.md",
		filepath.Join("docs", "SERVE_HOST_PLANE.md"),
		filepath.Join("docs", "COMPUTER_USE_FOUNDATIONS.md"),
	}
	if len(matches) == 0 {
		for _, mod := range []string{
			"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator",
			"github.com/bharathvbcr/gusset",
		} {
			if !regexp.MustCompile(`(?m)^\s*(require\s+)?` + regexp.QuoteMeta(mod) + `\s+v\S+`).MatchString(gomod) {
				t.Errorf("manvi/go.mod has no replace directives and does not require %s at a version", mod)
			}
		}
		staleReplace := regexp.MustCompile(`(?m)^replace\s+github\.com/bharathvbcr/\S+\s+=>`)
		for _, relPath := range consumerDocs {
			doc := readDoc(t, filepath.Join(docRoot, relPath))
			if loc := staleReplace.FindString(doc); loc != "" {
				t.Errorf("%s still tells consumers to declare %q, but manvi/go.mod has no replace directives", relPath, loc)
			}
			if !strings.Contains(doc, "go.work") {
				t.Errorf("%s does not name go.work as the way to build against local DevCouncil or gusset checkouts", relPath)
			}
		}
		return
	}

	for _, relPath := range consumerDocs {
		doc := readDoc(t, filepath.Join(docRoot, relPath))
		for _, m := range matches {
			modPath, target := m[1], m[2]
			wantPrefix := "replace " + modPath + " =>"
			if !strings.Contains(doc, wantPrefix) {
				t.Errorf("%s omits consumer replace directive %q (manvi/go.mod replaces %s => %s)",
					relPath, wantPrefix, modPath, target)
			}
		}
	}
}

// TestComponentsAndHarnessMatchesReleaseAndCratesTruth verifies that
// docs/COMPONENTS_AND_HARNESS.md stays aligned with docs/RELEASING.md (cgo
// Gusset linking on macOS/Linux; CGO_ENABLED=0 only on Windows) and
// crates/README.md (crates/dc-* are symlinks into DevCouncil, not duplicated
// source copies).
func TestComponentsAndHarnessMatchesReleaseAndCratesTruth(t *testing.T) {
	doc := readDoc(t, filepath.Join(docRoot, "docs", "COMPONENTS_AND_HARNESS.md"))

	staleClaims := []struct {
		pattern string
		reason  string
	}{
		{"single static Go binary (`CGO_ENABLED=0`)", "macOS and Linux releases link Gusset via cgo; only Windows uses CGO_ENABLED=0"},
		{"only the *sources* are duplicated", "crates/dc-* are symlinks into DevCouncil, not duplicated source files"},
		{"crate sources currently exist in both repositories", "crates/dc-* are symlinks into DevCouncil, not duplicated source files"},
		{"edit in\n  DevCouncil and mirror", "crates/dc-* are symlinks into DevCouncil; there is no source mirror"},
		{"edit in DevCouncil and mirror", "crates/dc-* are symlinks into DevCouncil; there is no source mirror"},
	}
	for _, c := range staleClaims {
		if strings.Contains(doc, c.pattern) {
			t.Errorf("docs/COMPONENTS_AND_HARNESS.md contains stale claim %q: %s", c.pattern, c.reason)
		}
	}

	for _, want := range []string{"Gusset", "Windows", "CGO_ENABLED=0", "symlink"} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/COMPONENTS_AND_HARNESS.md no longer mentions %q", want)
		}
	}
}
