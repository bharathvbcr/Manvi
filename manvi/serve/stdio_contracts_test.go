package serve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
)

func TestVendoredStdioContractChecksumsAndCoverage(t *testing.T) {
	contractsDir := filepath.Join("..", "..", "contracts")
	rawChecksums, err := os.ReadFile(filepath.Join(contractsDir, "CHECKSUMS"))
	if err != nil {
		t.Fatalf("read contracts/CHECKSUMS: %v", err)
	}

	recorded := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(rawChecksums)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("malformed CHECKSUMS line: %q", line)
		}
		hash, name := fields[0], fields[1]
		recorded[name] = hash
		content, err := os.ReadFile(filepath.Join(contractsDir, name))
		if err != nil {
			t.Fatalf("read vendored contract %s: %v", name, err)
		}
		sum := sha256.Sum256(content)
		if got := hex.EncodeToString(sum[:]); got != hash {
			t.Fatalf("checksum mismatch for %s: got %s, want %s", name, got, hash)
		}
	}

	stdioSchemas := []string{
		"dcgrep.stdio.v1.schema.json",
		"dcstore.stdio.v1.schema.json",
		"dcverify.stdio.v1.schema.json",
		"devmap.stdio.v1.schema.json",
	}
	for _, name := range stdioSchemas {
		if _, ok := recorded[name]; !ok {
			t.Fatalf("vendored contract %s missing from Manvi/contracts/CHECKSUMS", name)
		}
		_ = testsupport.LoadJSONSchema(t, filepath.Join(contractsDir, name))
	}

	// Verify devmap.stdio.v1.schema.json covers all 9 extended query kinds
	// dispatched by Manvi's devmap_extended.go plus core host commands.
	devmapSchema := testsupport.LoadJSONSchema(t, filepath.Join(contractsDir, "devmap.stdio.v1.schema.json"))
	extendedKinds := []mapclient.QueryKind{
		QueryBlast,
		QuerySuspects,
		QuerySkeleton,
		QueryLiterals,
		QueryDocDrift,
		QueryRoutes,
		QueryAPIImpact,
		QueryCypher,
		QueryPreview,
	}
	for _, kind := range extendedKinds {
		ptr := "#/$defs/DevmapCommandsSchema/properties/" + string(kind)
		if _, err := devmapSchema.Subschema(ptr); err != nil {
			t.Errorf("devmap.stdio.v1.schema.json missing extended query %q: %v", kind, err)
		}
	}
	for _, core := range []string{"status", "build", "build_unchanged", "explore", "impact", "trace", "affected", "ask", "error_envelope"} {
		ptr := "#/$defs/DevmapCommandsSchema/properties/" + core
		if _, err := devmapSchema.Subschema(ptr); err != nil {
			t.Errorf("devmap.stdio.v1.schema.json missing core command %q: %v", core, err)
		}
	}

	// Verify dcstore, dcverify, and dcgrep schemas expose health, version,
	// error_envelope, and framing_version_mismatch (for dcstore serve).
	dcstoreSchema := testsupport.LoadJSONSchema(t, filepath.Join(contractsDir, "dcstore.stdio.v1.schema.json"))
	for _, entry := range []string{"health", "version", "acquire", "acquire_conflict", "diagnose", "renew", "release", "framing_version_mismatch", "error_envelope"} {
		if _, err := dcstoreSchema.Subschema("#/properties/" + entry); err != nil {
			t.Errorf("dcstore.stdio.v1.schema.json missing %q: %v", entry, err)
		}
	}
	// Validate a framing_version_mismatch payload that Manvi's dc/store client decodes.
	mismatchPayload, _ := json.Marshal(map[string]any{
		"ok":             false,
		"code":           "framing_version_mismatch",
		"client_version": 2,
		"server_version": 1,
		"error":          "unsupported serve framing version 2 (server supports 1)",
	})
	dcstoreSchema.AssertValidPointer(t, "dcstore framing_version_mismatch", "#/properties/framing_version_mismatch", mismatchPayload)

	dcverifySchema := testsupport.LoadJSONSchema(t, filepath.Join(contractsDir, "dcverify.stdio.v1.schema.json"))
	for _, entry := range []string{"health", "version", "check", "evidence_check", "error_envelope"} {
		if _, err := dcverifySchema.Subschema("#/properties/" + entry); err != nil {
			t.Errorf("dcverify.stdio.v1.schema.json missing %q: %v", entry, err)
		}
	}

	dcgrepSchema := testsupport.LoadJSONSchema(t, filepath.Join(contractsDir, "dcgrep.stdio.v1.schema.json"))
	for _, entry := range []string{"health", "version", "search_request", "search_response", "files_request", "files_response", "index_request", "index_response", "rank_request", "rank_response", "error_envelope"} {
		if _, err := dcgrepSchema.Subschema("#/properties/" + entry); err != nil {
			t.Errorf("dcgrep.stdio.v1.schema.json missing %q: %v", entry, err)
		}
	}
}
