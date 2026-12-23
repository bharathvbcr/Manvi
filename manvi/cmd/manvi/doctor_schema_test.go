package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func writeDoctorStub(t *testing.T, name, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub requires unix")
	}
	path := filepath.Join(t.TempDir(), name)
	if err := execfiletest.WriteFile(path, []byte(script)); err != nil {
		t.Fatal(err)
	}
	return path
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
			wantSubstr:  "missing schema field(s): workbench_schema",
		},
		{
			name:        "stale workbench_schema with matching schema_version (mixed)",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","schema_version":%d,"workbench_schema":%d}`, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema-1),
			wantSubstr:  fmt.Sprintf("schema mismatch workbench_schema: expected=%d reported=%d", expectedDCStoreWorkbenchSchema, expectedDCStoreWorkbenchSchema-1),
		},
		{
			name:        "stale schema_version with matching workbench_schema (mixed)",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","schema_version":%d,"workbench_schema":%d}`, expectedDCStoreSchemaVersion-1, expectedDCStoreWorkbenchSchema),
			wantSubstr:  fmt.Sprintf("schema mismatch schema_version: expected=%d reported=%d", expectedDCStoreSchemaVersion, expectedDCStoreSchemaVersion-1),
		},
		{
			name:        "missing schema_version with matching workbench_schema",
			versionJSON: fmt.Sprintf(`{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","workbench_schema":%d}`, expectedDCStoreWorkbenchSchema),
			wantSubstr:  "missing schema field(s): schema_version",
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
			`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":%q,"host_contract_version":4}`,
			expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapExtractionSchema, expectedDevMapResolutionReuseEpoch,
		))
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
			wantSubstr: "csr_graph_version",
		},
		{
			name: "stale expected_schema_version",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":%q,"host_contract_version":4}`,
				expectedDevMapStoreSchema-1, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapExtractionSchema, expectedDevMapResolutionReuseEpoch,
			),
			wantSubstr: fmt.Sprintf("schema mismatch expected_schema_version: expected=%d reported=%d", expectedDevMapStoreSchema, expectedDevMapStoreSchema-1),
		},
		{
			name: "mixed schema stale csr_graph_version",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":%q,"host_contract_version":4}`,
				expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion-1, expectedDevMapExtractionSchema, expectedDevMapResolutionReuseEpoch,
			),
			wantSubstr: fmt.Sprintf("schema mismatch csr_graph_version: expected=%d reported=%d", expectedDevMapCSRGraphVersion, expectedDevMapCSRGraphVersion-1),
		},
		{
			name: "mixed schema stale extraction_schema_version",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":"142","resolution_reuse_epoch":%q,"host_contract_version":4}`,
				expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapResolutionReuseEpoch,
			),
			wantSubstr: fmt.Sprintf("schema mismatch extraction_schema_version: expected=%s reported=142", expectedDevMapExtractionSchema),
		},
		{
			name: "mixed schema stale resolution_reuse_epoch",
			doctorJSON: fmt.Sprintf(
				`{"expected_schema_version":%d,"code_graph_schema_version":%d,"csr_graph_version":%d,"extraction_schema_version":%q,"resolution_reuse_epoch":"32","host_contract_version":4}`,
				expectedDevMapStoreSchema, expectedDevMapCodeGraphSchema, expectedDevMapCSRGraphVersion, expectedDevMapExtractionSchema,
			),
			wantSubstr: fmt.Sprintf("schema mismatch resolution_reuse_epoch: expected=%s reported=32", expectedDevMapResolutionReuseEpoch),
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			defer setProjectRootForTest(root)()
			stub := makeStub(t, tc.doctorJSON)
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

// pinnedSchemaManifest reads DevCouncil's schema manifest at the commit
// scripts/module-pins.txt pins. The sibling's working tree is often ahead of the
// pin, and those are not the numbers this build is meant to match.
func pinnedSchemaManifest(t *testing.T) []byte {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	sibling := filepath.Join(root, "..", "DevCouncil")
	if _, err := os.Stat(filepath.Join(sibling, "protocols", "schema-versions", "v1.json")); err != nil {
		t.Skipf("sibling DevCouncil manifest not present under %s", sibling)
	}
	pins, err := os.ReadFile(filepath.Join(root, "scripts", "module-pins.txt"))
	if err != nil {
		t.Fatal(err)
	}
	pin := regexp.MustCompile(`(?m)^DevCouncil\t\S+\t([0-9a-f]{40})\r?$`).FindSubmatch(pins)
	if pin == nil {
		t.Fatal("scripts/module-pins.txt does not pin DevCouncil to a full commit")
	}
	spec := string(pin[1]) + ":protocols/schema-versions/v1.json"
	cmd := exec.CommandContext(t.Context(), "git", "-C", sibling, "cat-file", "-p", spec) //nolint:gosec // G204: literal git; the revision is this repository's own pin
	cmd.Env = childenv.Git()
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("read %s from %s: %v; run scripts/fetch-modules.sh to put DevCouncil at the pin", spec, sibling, err)
	}
	return raw
}

func TestDoctorSchemaConstantsMatchPinnedManifestWhenPresent(t *testing.T) {
	raw := pinnedSchemaManifest(t)
	if !bytes.Equal(raw, compatManifestJSON) {
		t.Error("the embedded schema manifest differs from DevCouncil's at the pinned commit")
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
