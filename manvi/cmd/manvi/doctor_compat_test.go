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
// doctor delegates companion checks to dc-compat and fails closed on stale
// workbench_schema / schema_version (dcstore) and stale devmap format schemas.
func TestDoctorRefusesStaleAndMixedSchemaCompanionBinaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	root := t.TempDir()
	t.Chdir(root)
	defer setProjectRootForTest(root)()
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	stubDir := t.TempDir()
	compatStub := writeCompatScript(t, stubDir, "dc-compat", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
req=$(cat)
case "$req" in
  *'"name":"dcstore"'*)
    printf '{"ok":false,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"dcstore","path":"/tmp/dcstore","ok":false,"status":"mixed_schema","expected":{"schema_version":11,"workbench_schema":19},"reported":{"schema_version":11,"workbench_schema":18},"mismatches":[{"field":"workbench_schema","expected":19,"reported":18}],"missing_fields":[],"detail":"dcstore incompatible: workbench_schema reported 18 (expected 19)","remediation":"Rebuild or reinstall dcstore from the matching DevCouncil release."}]}\n'
    ;;
  *'"name":"devmap"'*)
    printf '{"ok":false,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"devmap","path":"/tmp/devmap","ok":false,"status":"mixed_schema","expected":{"expected_schema_version":45,"csr_graph_version":2,"resolution_reuse_epoch":"33"},"reported":{"expected_schema_version":45,"csr_graph_version":1},"mismatches":[{"field":"csr_graph_version","expected":2,"reported":1}],"missing_fields":["resolution_reuse_epoch"],"detail":"devmap incompatible: csr_graph_version reported 1 (expected 2); missing required field(s): resolution_reuse_epoch","remediation":"Rebuild or reinstall devmap from the matching DevCouncil release."}]}\n'
    ;;
  *)
    printf '{"ok":true,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"ok","path":"/tmp/ok","ok":true,"status":"compatible","expected":{},"reported":{},"mismatches":[],"missing_fields":[],"detail":"ok"}]}\n'
    ;;
esac
`, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest))

	dcstoreStub := writeCompatScript(t, stubDir, "dcstore", `printf '{"ok":true,"store":"dc-store","schema_version":11,"exclusion_index":"verified"}\n'`)
	devmapStub := writeCompatScript(t, stubDir, "devmap", `printf '{"generation_id":1,"node_count":10,"edge_count":5}\n'`)

	t.Setenv(envCompatBinary, compatStub)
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
		"expected=19 reported=18",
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

// TestDoctorRefusesStaleAndMissingCompatVerifier verifies that Manvi doctor
// fails closed when dc-compat reports an outdated manifest_digest or is absent.
func TestDoctorRefusesStaleAndMissingCompatVerifier(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}

	t.Run("stale_manifest_digest", func(t *testing.T) {
		stubDir := t.TempDir()
		staleCompat := writeCompatScript(t, stubDir, "dc-compat", fmt.Sprintf(`
printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.4","protocol_version":%d,"manifest_digest":"0000000000000000000000000000000000000000000000000000000000000000"}\n'
`, compatProtocolVersion))
		t.Setenv(envCompatBinary, staleCompat)

		_, err := verifyCompanionBinary(t.Context(), "dcstore", "/tmp/dcstore")
		if err == nil {
			t.Fatal("expected stale dc-compat manifest_digest to be refused")
		}
		if !strings.Contains(err.Error(), "stale `dc-compat` verifier") || !strings.Contains(err.Error(), compatManifestDigest) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("missing_verifier", func(t *testing.T) {
		t.Setenv(envCompatBinary, "")
		t.Setenv("PATH", t.TempDir())

		_, err := verifyCompanionBinary(t.Context(), "dcstore", "/tmp/dcstore")
		if err == nil {
			t.Fatal("expected missing dc-compat binary to fail closed")
		}
		if !strings.Contains(err.Error(), "dc-compat") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
