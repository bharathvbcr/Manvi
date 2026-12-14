package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type cliExitCodeEntry struct {
	Code        int    `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type upgradeSurfaceManifest struct {
	Comment                   string             `json:"$comment"`
	SchemaVersion             int                `json:"schema_version"`
	BudgetLedgerSchemaVersion int                `json:"budget_ledger_schema_version"`
	CLIExitCodes              []cliExitCodeEntry `json:"cli_exit_codes"`
	ServeErrorCodes           []string           `json:"serve_error_codes"`
}

var upgradeSurfacePath = filepath.Join("..", "..", "..", "contracts", "upgrade-surface.json")
var serveOpsSchemaPath = filepath.Join("..", "..", "..", "contracts", "serve.ops.schema.json")

// liveCLIExitCodes exercises statusFor against every documented sentinel and
// verifies via AST inspection that no return code in statusFor is omitted.
func liveCLIExitCodes(t *testing.T) []cliExitCodeEntry {
	t.Helper()
	cases := []struct {
		name        string
		description string
		sentinel    error
	}{
		{"ok", "Clean run", nil},
		{"error", "General failure", errors.New("general failure")},
		{"truncated", "Turn hit step ceiling", errTruncated},
		{"output_cap", "Turn hit output token cap", errOutputCap},
		{"no_answer", "Turn produced no answer", errNoAnswer},
		{"unfinished", "Turn ended without a finished stop reason", errUnfinished},
		{"check_blocked", "manvi check refused a write (overridable)", errCheckBlocked},
		{"check_hard_blocked", "manvi check refused a write (not overridable)", errCheckHardBlocked},
		{"update_check_failed", "version --check could not check for updates", errUpdateCheckFailed},
		{"update_cannot_compare", "version --check has no release version to compare", errUpdateCannotCompare},
		{"verify_failed", "End-of-turn verification failed", errVerifyFailed},
		{"verify_not_run", "End-of-turn verification could not complete", errVerifyNotRun},
	}

	entries := make([]cliExitCodeEntry, 0, len(cases))
	seen := make(map[int]string, len(cases))
	for _, tc := range cases {
		var notes bytes.Buffer
		code := statusFor(tc.sentinel, &notes)
		if prev, dup := seen[code]; dup {
			t.Fatalf("duplicate CLI exit code %d for %q and %q", code, prev, tc.name)
		}
		seen[code] = tc.name
		entries = append(entries, cliExitCodeEntry{
			Code:        code,
			Name:        tc.name,
			Description: tc.description,
		})
	}
	slices.SortFunc(entries, func(a, b cliExitCodeEntry) int {
		return a.Code - b.Code
	})

	// Verify via AST that every integer return in statusFor (main.go) is covered.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	foundFunc := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "statusFor" || fn.Body == nil {
			continue
		}
		foundFunc = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 1 {
				return true
			}
			lit, ok := ret.Results[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.INT {
				t.Errorf("statusFor has non-integer return expression at %s", fset.Position(ret.Pos()))
				return true
			}
			val, convErr := strconv.Atoi(lit.Value)
			if convErr != nil {
				t.Errorf("statusFor return literal %q: %v", lit.Value, convErr)
				return true
			}
			if _, ok := seen[val]; !ok {
				t.Errorf("statusFor returns exit code %d which is not recorded in liveCLIExitCodes / contracts/upgrade-surface.json", val)
			}
			return true
		})
	}
	if !foundFunc {
		t.Fatal("statusFor function not found in main.go")
	}
	return entries
}

func liveServeErrorCodes(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(serveOpsSchemaPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveOpsSchemaPath, err)
	}
	var doc struct {
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", serveOpsSchemaPath, err)
	}
	if len(doc.Errors) == 0 {
		t.Fatalf("%s declared no serve error codes", serveOpsSchemaPath)
	}
	errs := slices.Clone(doc.Errors)
	slices.Sort(errs)
	if !slices.Contains(errs, serve.ErrProviderAuth) {
		t.Fatalf("%s is missing serve.ErrProviderAuth (%q)", serveOpsSchemaPath, serve.ErrProviderAuth)
	}
	return errs
}

func encodeUpgradeSurface(t *testing.T, m upgradeSurfaceManifest) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestUpgradeSurfaceMatchesLiveContracts pins contracts/upgrade-surface.json to
// the live budget ledger schemaVersion, CLI exit codes in statusFor, and serve
// error codes. When any of those surfaces change, this test fails until
// contracts/upgrade-surface.json is updated (and check-release.mjs then gates
// that diff on a breaking or migration changelog fragment).
func TestUpgradeSurfaceMatchesLiveContracts(t *testing.T) {
	wantManifest := upgradeSurfaceManifest{
		Comment: "Generated from live Go contract surfaces by TestUpgradeSurfaceMatchesLiveContracts; " +
			"regenerate with MANVI_UPDATE_CONTRACT=1 go test ./cmd/manvi -run TestUpgradeSurfaceMatchesLiveContracts, " +
			"then refresh contracts/CHECKSUMS.",
		SchemaVersion:             1,
		BudgetLedgerSchemaVersion: budget.SchemaVersion,
		CLIExitCodes:              liveCLIExitCodes(t),
		ServeErrorCodes:           liveServeErrorCodes(t),
	}
	want := encodeUpgradeSurface(t, wantManifest)

	if os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		// #nosec G306 -- regenerates a tracked, published contract file.
		if err := os.WriteFile(upgradeSurfacePath, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	got, err := os.ReadFile(upgradeSurfacePath)
	if err != nil {
		t.Fatalf("read %s: %v (regenerate with MANVI_UPDATE_CONTRACT=1 go test ./cmd/manvi -run TestUpgradeSurfaceMatchesLiveContracts)", upgradeSurfacePath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s no longer matches the live budget schemaVersion, CLI exit codes, or serve error codes.\n"+
			"Regenerate: MANVI_UPDATE_CONTRACT=1 go test ./cmd/manvi -run TestUpgradeSurfaceMatchesLiveContracts, "+
			"refresh contracts/CHECKSUMS, and add a breaking/migration fragment under changelog.d/.", upgradeSurfacePath)
	}
}
