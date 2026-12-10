package devcouncil

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestWriteImpactSurfacesCompletenessEnvelopeCaveats(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 6, true)

	// Impact answer with unified CompletenessEnvelope carrying graph gaps,
	// call-blind files, and unresolved namesakes.
	s.set(t, "impact", `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"tokens_used":20,"truncated":false,`+
		`"completeness":{"staleness":{"fresh":true},"cap_truncation":{"truncated":false},`+
		`"graph_coverage_gaps":["analysis_status_gap"],`+
		`"call_blind_files":[{"path":"scripts/run.sh","language":"shell"}],`+
		`"unmatched_targets":[],`+
		`"unresolved_namesakes":{"present":true,"count":3},`+
		`"resolution":{"status":"available"}}}`)

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	for _, want := range []string{
		"analysis_status_gap",
		"1 call-blind file(s)",
		"3 unresolved namesake call site(s)",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("write impact missing completeness caveat %q:\n%s", want, res.Text)
		}
	}

	// Resolution unavailable in CompletenessEnvelope -> callers unknown.
	s.set(t, "impact", `{"items":[],"resolution":{"Unavailable":{"reason":"not indexed"}},"shown":0,"total":0,"hidden":0,"tokens_used":20,"truncated":false,`+
		`"completeness":{"staleness":{"fresh":true},"cap_truncation":{"truncated":false},`+
		`"graph_coverage_gaps":[],"call_blind_files":[],"unmatched_targets":[],`+
		`"unresolved_namesakes":{"present":false,"count":0},`+
		`"resolution":{"status":"unavailable","reason":"not indexed"}}}`)

	res2 := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n// v2\n"})
	if res2.IsError {
		t.Fatalf("second write refused: %s", res2.Text)
	}
	if !strings.Contains(res2.Text, "not in the index yet, so its callers are unknown") {
		t.Errorf("expected unavailable resolution message:\n%s", res2.Text)
	}
}

func TestCompletenessContractParityInManvi(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	contractsDir := filepath.Join(filepath.Dir(thisFile), "..", "..", "contracts")
	schemaPath := filepath.Join(contractsDir, "completeness.schema.json")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read Manvi contracts/completeness.schema.json: %v", err)
	}

	var schema struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parse completeness.schema.json: %v", err)
	}

	env := devmap.CleanCompleteness()
	encoded, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal CompletenessEnvelope: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal encoded envelope: %v", err)
	}
	for _, req := range schema.Required {
		if _, exists := decoded[req]; !exists {
			t.Errorf("CompletenessEnvelope missing required field %q", req)
		}
	}
	for k := range decoded {
		if _, allowed := schema.Properties[k]; !allowed {
			t.Errorf("CompletenessEnvelope has undeclared field %q", k)
		}
	}

	// Verify completeness.schema.json checksum matches Manvi/contracts/CHECKSUMS.
	checksumsRaw, err := os.ReadFile(filepath.Join(contractsDir, "CHECKSUMS"))
	if err != nil {
		t.Fatalf("read CHECKSUMS: %v", err)
	}
	sum := sha256.Sum256(raw)
	wantLine := hex.EncodeToString(sum[:]) + "  completeness.schema.json"
	if !strings.Contains(string(checksumsRaw), wantLine) {
		t.Errorf("Manvi/contracts/CHECKSUMS missing %q", wantLine)
	}
}
