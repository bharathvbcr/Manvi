package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

func writeCompatScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestDoctorRefusesStaleAndMixedSchemaCompanionBinaries verifies that Manvi
// doctor evaluates companion binaries directly against the embedded
// @bharathvbcr/shared-contracts schema manifest (with no dc-compat binary on
// PATH) and fails closed on stale workbench_schema / schema_version (dcstore)
// and stale devmap format schemas.
func TestDoctorRefusesStaleAndMixedSchemaCompanionBinaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	root := t.TempDir()
	t.Chdir(root)
	defer setProjectRootForTest(root)()
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")
	// Ensure no dc-compat binary is on PATH.
	t.Setenv("PATH", t.TempDir())

	stubDir := t.TempDir()
	dcstoreStub := writeCompatScript(t, stubDir, "dcstore", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.4","schema_version":%d,"workbench_schema":%d}\n'
  exit 0
fi
printf '{"ok":true,"store":"dc-store","schema_version":%d,"exclusion_index":"verified"}\n'
`, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema-1, expectedDCStoreSchemaVersion))
	devmapStub := writeCompatScript(t, stubDir, "devmap", `
if [ "$1" = "doctor" ]; then
  printf '{"version":"0.2.4","expected_schema_version":45,"code_graph_schema_version":2,"csr_graph_version":1,"extraction_schema_version":"146","host_contract_version":4}\n'
  exit 0
fi
printf '{"generation_id":1,"node_count":10,"edge_count":5}\n'
`)

	t.Setenv("MANVI_STORE_BINARY", dcstoreStub)
	t.Setenv("MANVI_MAP_BINARY", devmapStub)

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()

	for _, want := range []string{
		"workbench_schema",
		fmt.Sprintf("expected=%d reported=%d", expectedDCStoreWorkbenchSchema, expectedDCStoreWorkbenchSchema-1),
		"csr_graph_version",
		"expected=2 reported=1",
		"missing schema field(s): resolution_reuse_epoch",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "active lease(s)") {
		t.Errorf("stale dcstore must not pass doctor:\n%s", text)
	}
	if strings.Contains(text, "index generation 1") {
		t.Errorf("stale devmap must not pass doctor:\n%s", text)
	}
}

// TestEmbeddedCompatWorksWithoutDCCompatOnPath verifies that embedded
// manifest-driven verification succeeds for compatible binaries and fails
// closed on missing/unrunnable binaries without any dc-compat binary on PATH.
func TestEmbeddedCompatWorksWithoutDCCompatOnPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}

	t.Run("compatible_without_dc_compat_on_path", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		stubDir := t.TempDir()
		dcstoreStub := writeCompatScript(t, stubDir, "dcstore", fmt.Sprintf(`
printf '{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.5","schema_version":%d,"workbench_schema":%d}\n'
`, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema))
		res, err := verifyCompanionBinary(t.Context(), "dcstore", dcstoreStub)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK || res.Status != "compatible" {
			t.Fatalf("expected compatible result, got %+v", res)
		}
	})

	t.Run("missing_companion_binary_fails_closed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		res, err := verifyCompanionBinary(t.Context(), "dcstore", filepath.Join(t.TempDir(), "missing-dcstore"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK || res.Status != "unavailable" {
			t.Fatalf("expected unavailable result for missing companion binary, got %+v", res)
		}
	})
}
