package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

func writeDoctorStub(t *testing.T, name, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub requires unix")
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func setPassingCompatStubForTest(t *testing.T, name, binaryPath string) {
	t.Helper()
	compatStub := writeCompatScript(t, t.TempDir(), "dc-compat", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
printf '{"ok":true,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"%s","path":"%s","ok":true,"status":"compatible","expected":{},"reported":{},"mismatches":[],"missing_fields":[],"detail":"%s compatibility verified against manifest"}]}\n'
`, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest, name, binaryPath, name))
	t.Setenv(envCompatBinary, compatStub)
}

func TestDoctorRejectsStaleAndMixedSchemaDCStore(t *testing.T) {
	cases := []struct {
		name        string
		versionJSON string
		wantSubstr  string
	}{
		{
			name:        "missing workbench_schema",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","schema_version":%d}`, expectedDCStoreSchemaVersion),
			wantSubstr:  "workbench_schema=<missing>",
		},
		{
			name:        "stale workbench_schema with matching schema_version (mixed)",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","schema_version":%d,"workbench_schema":%d}`, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema-1),
			wantSubstr:  fmt.Sprintf("workbench_schema=%d", expectedDCStoreWorkbenchSchema-1),
		},
		{
			name:        "stale schema_version with matching workbench_schema (mixed)",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","schema_version":%d,"workbench_schema":%d}`, expectedDCStoreSchemaVersion-1, expectedDCStoreWorkbenchSchema),
			wantSubstr:  fmt.Sprintf("schema_version=%d", expectedDCStoreSchemaVersion-1),
		},
		{
			name:        "missing schema_version with matching workbench_schema",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","workbench_schema":%d}`, expectedDCStoreWorkbenchSchema),
			wantSubstr:  "schema_version=<missing>",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			defer setProjectRootForTest(root)()
			isolatedUserConfig(t)
			t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

			script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "--version" ]; then
    printf '%%s\n' '%s'
    exit 0
  fi
  if [ "$arg" = "health" ]; then
    printf '{"ok":true,"store":"dc-store","schema_version":%d,"exclusion_index":"verified","active_leases":0}\n'
    exit 0
  fi
  if [ "$arg" = "active" ]; then
    printf '{"ok":true,"leases":[]}\n'
    exit 0
  fi
done
exit 1
`, tc.versionJSON, expectedDCStoreSchemaVersion)
			stub := writeDoctorStub(t, "dcstore", script)
			setPassingCompatStubForTest(t, "dcstore", stub)
			t.Setenv("MANVI_STORE_BINARY", stub)

			reg, err := newRegistry("")
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := doctor(t.Context(), &out, reg); err != nil {
				t.Fatal(err)
			}
			text := out.String()
			if !strings.Contains(text, "UNAVAILABLE:") {
				t.Fatalf("expected UNAVAILABLE for %s:\n%s", tc.name, text)
			}
			if !strings.Contains(text, tc.wantSubstr) {
				t.Fatalf("expected %q in doctor output:\n%s", tc.wantSubstr, text)
			}
			if !strings.Contains(text, stub) {
				t.Fatalf("expected binary path %q in doctor output:\n%s", stub, text)
			}
			if strings.Contains(text, "active lease(s)") {
				t.Fatalf("stale dcstore must not report reachable/ready:\n%s", text)
			}
		})
	}
}

func TestDoctorDevMapEnforcesFullSchemaManifestHandshake(t *testing.T) {
	statusJSON := `{"db_path":".devcouncil/codeintel/devmap.sqlite","generation_id":4,"node_count":42,"edge_count":10,"pending_count":0,"quarantined_count":0,"is_fresh":true,"schema_version":45,"expected_schema_version":45,"reader_ready":true,"query_ready":true}`

	makeStub := func(t *testing.T, doctorJSON string) string {
		script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" doctor "*)
    printf '%%s\n' '%s'
    exit 0
    ;;
  *" status "*)
    printf '%%s\n' '%s'
    exit 0
    ;;
esac
exit 1
`, doctorJSON, statusJSON)
		return writeDoctorStub(t, "devmap", script)
	}

	t.Run("accepts full matching schema", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		defer setProjectRootForTest(root)()
		stub := makeStub(t, fmt.Sprintf(
			`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":%q}`,
			expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapExtractionSchema, expectedDevMapResolutionReuseEpoch,
		))
		setPassingCompatStubForTest(t, "devmap", stub)
		var out bytes.Buffer
		reportDevMap(&out, t.Context(), devmap.New(stub, root))
		text := out.String()
		if !strings.Contains(text, "index generation 4 (42 symbols, 10 edges)") {
			t.Fatalf("expected ready devmap output:\n%s", text)
		}
		if strings.Contains(text, "UNAVAILABLE:") {
			t.Fatalf("valid devmap reported UNAVAILABLE:\n%s", text)
		}
	})

	badCases := []struct {
		name       string
		doctorJSON string
		wantSubstr string
	}{
		{
			name:       "legacy doctor omitting CSR, extraction, and epoch",
			doctorJSON: fmt.Sprintf(`{"expected_schema_version":%d,"code_graph_schema_version":%d}`, expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema),
			wantSubstr: "csr_graph_version=<missing>",
		},
		{
			name: "stale expected_schema_version",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":%q}`,
				expectedDevMapStoreSchema-1, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapExtractionSchema, expectedDevMapResolutionReuseEpoch,
			),
			wantSubstr: fmt.Sprintf("expected_schema_version=%d", expectedDevMapStoreSchema-1),
		},
		{
			name: "mixed schema stale csr_graph_version",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":%q}`,
				expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion-1, expectedDevMapExtractionSchema, expectedDevMapResolutionReuseEpoch,
			),
			wantSubstr: fmt.Sprintf("csr_graph_version=%d", expectedDevMapCSRGraphVersion-1),
		},
		{
			name: "mixed schema stale extraction_schema_version",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":"142","resolution_reuse_epoch":%q}`,
				expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapResolutionReuseEpoch,
			),
			wantSubstr: `extraction_schema_version="142"`,
		},
		{
			name: "mixed schema stale resolution_reuse_epoch",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":"32"}`,
				expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapExtractionSchema,
			),
			wantSubstr: `resolution_reuse_epoch="32"`,
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			defer setProjectRootForTest(root)()
			stub := makeStub(t, tc.doctorJSON)
			setPassingCompatStubForTest(t, "devmap", stub)
			var out bytes.Buffer
			reportDevMap(&out, t.Context(), devmap.New(stub, root))
			text := out.String()
			if !strings.Contains(text, "UNAVAILABLE:") {
				t.Fatalf("expected UNAVAILABLE for %s:\n%s", tc.name, text)
			}
			if !strings.Contains(text, tc.wantSubstr) {
				t.Fatalf("expected %q in output:\n%s", tc.wantSubstr, text)
			}
			if strings.Contains(text, "index generation 4") {
				t.Fatalf("incompatible devmap must not report ready:\n%s", text)
			}
		})
	}
}

func TestDoctorSchemaConstantsMatchCanonicalManifestWhenPresent(t *testing.T) {
	manifestPath := filepath.Join("..", "..", "..", "..", "DevCouncil", "protocols", "schema-versions", "v1.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Skipf("sibling DevCouncil manifest not present at %s", manifestPath)
	}
	var m struct {
		DevMapStore struct {
			CurrentSchemaVersion int `json:"current_schema_version"`
		} `json:"devmap_store"`
		DevMapFormats struct {
			CodeGraphSchemaVersion  int    `json:"code_graph_schema_version"`
			CSRGraphVersion         int    `json:"csr_graph_version"`
			ExtractionSchemaVersion string `json:"extraction_schema_version"`
			ResolutionReuseEpoch    string `json:"resolution_reuse_epoch"`
		} `json:"devmap_formats"`
		DCStore struct {
			SchemaVersion   int `json:"schema_version"`
			WorkbenchSchema int `json:"workbench_schema"`
		} `json:"dc_store"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if expectedDCStoreSchemaVersion != m.DCStore.SchemaVersion {
		t.Errorf("expectedDCStoreSchemaVersion=%d, manifest=%d", expectedDCStoreSchemaVersion, m.DCStore.SchemaVersion)
	}
	if expectedDCStoreWorkbenchSchema != m.DCStore.WorkbenchSchema {
		t.Errorf("expectedDCStoreWorkbenchSchema=%d, manifest=%d", expectedDCStoreWorkbenchSchema, m.DCStore.WorkbenchSchema)
	}
	if expectedDevMapStoreSchema != m.DevMapStore.CurrentSchemaVersion {
		t.Errorf("expectedDevMapStoreSchema=%d, manifest=%d", expectedDevMapStoreSchema, m.DevMapStore.CurrentSchemaVersion)
	}
	if expectedDevMapCodeGraphSchema != m.DevMapFormats.CodeGraphSchemaVersion {
		t.Errorf("expectedDevMapCodeGraphSchema=%d, manifest=%d", expectedDevMapCodeGraphSchema, m.DevMapFormats.CodeGraphSchemaVersion)
	}
	if expectedDevMapCSRGraphVersion != m.DevMapFormats.CSRGraphVersion {
		t.Errorf("expectedDevMapCSRGraphVersion=%d, manifest=%d", expectedDevMapCSRGraphVersion, m.DevMapFormats.CSRGraphVersion)
	}
	if expectedDevMapExtractionSchema != m.DevMapFormats.ExtractionSchemaVersion {
		t.Errorf("expectedDevMapExtractionSchema=%q, manifest=%q", expectedDevMapExtractionSchema, m.DevMapFormats.ExtractionSchemaVersion)
	}
	if expectedDevMapResolutionReuseEpoch != m.DevMapFormats.ResolutionReuseEpoch {
		t.Errorf("expectedDevMapResolutionReuseEpoch=%q, manifest=%q", expectedDevMapResolutionReuseEpoch, m.DevMapFormats.ResolutionReuseEpoch)
	}
}
