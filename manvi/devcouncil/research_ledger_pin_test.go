package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	manviResearchLedgerSchemaRel    = "contracts/research-ledger.schema.json"
	devcouncilResearchLedgerSchema  = "protocols/research-ledger/v1.schema.json"
	manviResearchLedgerRel          = "docs/research/ledger.json"
	researchLedgerGitCommandTimeout = 30 * time.Second
)

// checkResearchLedgerSchemaAtPin verifies that Manvi's
// contracts/research-ledger.schema.json matches DevCouncil's
// protocols/research-ledger/v1.schema.json at the commit pinned in
// scripts/module-pins.txt.
//
// When requireInPin is false and the pinned DevCouncil commit predates the
// introduction of protocols/research-ledger/v1.schema.json, the check still
// verifies the pinned commit is present in ../DevCouncil and, if the sibling
// working tree carries the mirrored schema, compares against it.
func checkResearchLedgerSchemaAtPin(root string, requireInPin bool) (comparedPinned bool, err error) {
	localPath := filepath.Join(root, filepath.FromSlash(manviResearchLedgerSchemaRel))
	localBytes, err := os.ReadFile(localPath)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", manviResearchLedgerSchemaRel, err)
	}
	sha, err := pinnedDevCouncilSHA(root)
	if err != nil {
		return false, err
	}
	sibling := filepath.Join(root, "..", "DevCouncil")

	ctx, cancel := context.WithTimeout(context.Background(), researchLedgerGitCommandTimeout)
	defer cancel()

	verifyCommit := exec.CommandContext(ctx, "git", "-C", sibling, "cat-file", "-e", sha+"^{commit}")
	if out, err := verifyCommit.CombinedOutput(); err != nil {
		return false, fmt.Errorf(
			"DevCouncil pinned commit %s is absent in %s: %w\n%s\nrun scripts/fetch-modules.sh to put DevCouncil at the pin",
			sha, sibling, err, strings.TrimSpace(string(out)),
		)
	}

	spec := sha + ":" + devcouncilResearchLedgerSchema
	hasFile := exec.CommandContext(ctx, "git", "-C", sibling, "cat-file", "-e", spec)
	if err := hasFile.Run(); err != nil {
		if requireInPin {
			return false, fmt.Errorf(
				"DevCouncil at pinned commit %s is missing %s",
				sha[:12], devcouncilResearchLedgerSchema,
			)
		}
		// Pinned commit predates protocols/research-ledger/v1.schema.json.
		// If the sibling checkout already has the mirrored file, verify parity.
		siblingPath := filepath.Join(sibling, filepath.FromSlash(devcouncilResearchLedgerSchema))
		if siblingBytes, readErr := os.ReadFile(siblingPath); readErr == nil {
			if !bytes.Equal(localBytes, siblingBytes) {
				return false, fmt.Errorf(
					"%s differs from sibling DevCouncil %s",
					manviResearchLedgerSchemaRel, devcouncilResearchLedgerSchema,
				)
			}
		}
		return false, nil
	}

	readPinned := exec.CommandContext(ctx, "git", "-C", sibling, "cat-file", "-p", spec)
	pinnedBytes, err := readPinned.Output()
	if err != nil {
		return false, fmt.Errorf("read %s from DevCouncil at %s: %w", devcouncilResearchLedgerSchema, sha[:12], err)
	}
	if !bytes.Equal(localBytes, pinnedBytes) {
		return true, fmt.Errorf(
			"%s differs from DevCouncil %s at pinned commit %s",
			manviResearchLedgerSchemaRel, devcouncilResearchLedgerSchema, sha[:12],
		)
	}
	return true, nil
}

func TestResearchLedgerConformsToSchema(t *testing.T) {
	root := repoRoot(t)
	schemaPath := filepath.Join(root, filepath.FromSlash(manviResearchLedgerSchemaRel))
	ledgerPath := filepath.Join(root, filepath.FromSlash(manviResearchLedgerRel))

	schemaRaw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var schemaDoc any
	if err := json.Unmarshal(schemaRaw, &schemaDoc); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	const schemaURL = "https://manvi.vbcr.dev/contracts/research-ledger.schema.json"
	if err := compiler.AddResource(schemaURL, schemaDoc); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	compiled, err := compiler.Compile(schemaURL)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}

	ledgerRaw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var ledgerDoc any
	if err := json.Unmarshal(ledgerRaw, &ledgerDoc); err != nil {
		t.Fatalf("unmarshal ledger: %v", err)
	}
	if err := compiled.Validate(ledgerDoc); err != nil {
		t.Fatalf("%s violates %s: %v", manviResearchLedgerRel, manviResearchLedgerSchemaRel, err)
	}
}

func TestResearchLedgerSchemaMatchesPinnedDevCouncil(t *testing.T) {
	root := repoRoot(t)
	comparedPinned, err := checkResearchLedgerSchemaAtPin(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if !comparedPinned {
		t.Logf("pinned DevCouncil commit predates %s; verified pinned commit presence and sibling parity when available", devcouncilResearchLedgerSchema)
	}
}

func TestResearchLedgerSchemaPinFixtureParityAndDrift(t *testing.T) {
	top := t.TempDir()
	root := filepath.Join(top, "Manvi")
	sibling := filepath.Join(top, "DevCouncil")

	schemaV1 := `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","title":"v1"}` + "\n"
	schemaV2 := `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","title":"v2"}` + "\n"

	writeFixtureFile(t, filepath.Join(sibling, filepath.FromSlash(devcouncilResearchLedgerSchema)), schemaV1)
	gitIn(t, sibling, "init", "--quiet")
	gitIn(t, sibling, "add", "-A")
	gitIn(t, sibling, "commit", "--quiet", "-m", "pin")
	pinSHA := gitIn(t, sibling, "rev-parse", "HEAD")

	// Advance sibling HEAD past the pin with a different schema.
	writeFixtureFile(t, filepath.Join(sibling, filepath.FromSlash(devcouncilResearchLedgerSchema)), schemaV2)
	gitIn(t, sibling, "commit", "--quiet", "-am", "newer")

	writeFixtureFile(t, filepath.Join(root, "scripts", "module-pins.txt"), "DevCouncil\thttps://github.com/example/DevCouncil.git\t"+pinSHA+"\n")
	writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(manviResearchLedgerSchemaRel)), schemaV1)

	// Matches pinned commit (v1), even though sibling HEAD moved to v2.
	compared, err := checkResearchLedgerSchemaAtPin(root, true)
	if err != nil {
		t.Fatalf("expected parity against pinned commit: %v", err)
	}
	if !compared {
		t.Fatal("expected checkResearchLedgerSchemaAtPin to compare pinned commit")
	}

	// Drift local schema to v2 -> must fail against pinned v1.
	writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(manviResearchLedgerSchemaRel)), schemaV2)
	if _, err := checkResearchLedgerSchemaAtPin(root, true); err == nil || !strings.Contains(err.Error(), "differs from DevCouncil") {
		t.Fatalf("expected schema drift error, got: %v", err)
	}

	// Absent pinned commit -> must fail naming fetch-modules.sh.
	writeFixtureFile(t, filepath.Join(root, "scripts", "module-pins.txt"), "DevCouncil\thttps://github.com/example/DevCouncil.git\t"+strings.Repeat("b", 40)+"\n")
	if _, err := checkResearchLedgerSchemaAtPin(root, true); err == nil || !strings.Contains(err.Error(), "fetch-modules.sh") {
		t.Fatalf("expected absent-pin error naming fetch-modules.sh, got: %v", err)
	}
}
