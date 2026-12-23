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

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func writeCompatScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := execfiletest.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n")); err != nil {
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

// writeDCCompatStub writes a stand-in for DevCouncil's dc-compat that answers
// `--version` with versionJSON and `check` with checkJSON, and touches
// sentinel on every invocation so a test can prove whether it was consulted.
func writeDCCompatStub(t *testing.T, dir, sentinel, versionJSON, checkJSON string) string {
	t.Helper()
	return writeCompatScript(t, dir, "dc-compat", fmt.Sprintf(`: > '%s'
if [ "$1" = "--version" ]; then
  printf '%%s\n' '%s'
  exit 0
fi
cat >/dev/null
printf '%%s\n' '%s'
`, sentinel, versionJSON, checkJSON))
}

// dcCompatVersionJSON is a dc-compat `--version` reply on wire protocol 1.
func dcCompatVersionJSON(id, digest string) string {
	return fmt.Sprintf(`{"ok":true,"id":%q,"component":%q,"version":"0.2.5","protocol_version":1,"manifest_digest":%q}`, id, id, digest)
}

// dcCompatCheckJSON is a dc-compat `check` response carrying one verdict.
func dcCompatCheckJSON(protocol int, digest, name, path string, ok bool, status string) string {
	return fmt.Sprintf(`{"ok":%t,"protocol_version":%d,"manifest_digest":%q,"verifier_version":"0.2.5","results":[{"name":%q,"path":%q,"ok":%t,"status":%q,"expected":{},"reported":{},"mismatches":[],"missing_fields":[],"detail":"stub verdict %s"}]}`,
		ok, protocol, digest, name, path, ok, status, status)
}

// writeDoctorDCStoreStub writes a dcstore that reports the given schema pair on
// `--version`, answers health, and fails every lease query. A doctor run that
// gets past the compatibility verifier therefore always prints
// "active leases UNAVAILABLE", which the refusal tests use as the marker that
// the verifier let the companion through.
func writeDoctorDCStoreStub(t *testing.T, schema, workbench int) string {
	t.Helper()
	return writeCompatScript(t, t.TempDir(), "dcstore", fmt.Sprintf(`
for arg in "$@"; do
  if [ "$arg" = "--version" ]; then
    printf '{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.5","schema_version":%d,"workbench_schema":%d}\n'
    exit 0
  fi
  if [ "$arg" = "serve" ]; then
    printf '{"ok":false,"error":"serve unsupported"}\n'
    exit 1
  fi
  if [ "$arg" = "health" ]; then
    printf '{"ok":true,"store":"dc-store","schema_version":%d,"exclusion_index":"verified"}\n'
    exit 0
  fi
done
printf '{"ok":false,"error":"database is locked"}\n'
exit 1
`, schema, workbench, schema))
}

// TestDoctorRefusesStaleAndMissingCompatVerifier verifies that doctor refuses a
// companion whenever the in-process verifier cannot vouch for it: the embedded
// manifest does not hash to the digest pinned from the shared-contracts
// manifest, an explicit DC_COMPAT_BINARY verifier is stale or missing, or the
// companion itself is stale or missing. The control row runs the same harness
// with a compatible companion and must get past the verifier, so every refusal
// below is the verifier's doing rather than the harness's.
func TestDoctorRefusesStaleAndMissingCompatVerifier(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	const passedVerifier = "active leases UNAVAILABLE"
	zeroDigest := strings.Repeat("0", 64)

	runDoctor := func(t *testing.T, storeBinary string) string {
		t.Helper()
		root := t.TempDir()
		t.Chdir(root)
		restore := setProjectRootForTest(root)
		defer restore()
		isolatedUserConfig(t)
		t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")
		t.Setenv("PATH", t.TempDir())
		t.Setenv("MANVI_STORE_BINARY", storeBinary)
		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := doctor(t.Context(), &out, reg); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	refused := func(t *testing.T, text string, reasons ...string) {
		t.Helper()
		if strings.Contains(text, passedVerifier) {
			t.Fatalf("doctor let the companion past the compatibility verifier:\n%s", text)
		}
		for _, reason := range reasons {
			if !strings.Contains(text, reason) {
				t.Fatalf("doctor refusal does not name %q:\n%s", reason, text)
			}
		}
	}
	compatible := func(t *testing.T) string {
		return writeDoctorDCStoreStub(t, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema)
	}

	t.Run("control_compatible_companion_passes", func(t *testing.T) {
		t.Setenv(envCompatBinary, "")
		text := runDoctor(t, compatible(t))
		if !strings.Contains(text, passedVerifier) {
			t.Fatalf("a compatible dcstore did not get past the verifier, so the refusal rows prove nothing:\n%s", text)
		}
	})

	t.Run("stale_manifest_digest", func(t *testing.T) {
		t.Setenv(envCompatBinary, "")
		pinned := compatManifestDigest
		compatManifestDigest = zeroDigest
		t.Cleanup(func() { compatManifestDigest = pinned })
		refused(t, runDoctor(t, compatible(t)), "manifest_digest_mismatch", zeroDigest)
	})

	t.Run("stale_dc_compat_override", func(t *testing.T) {
		dir := t.TempDir()
		stub := writeDCCompatStub(t, dir, filepath.Join(dir, "called"),
			dcCompatVersionJSON("dc-compat", zeroDigest),
			dcCompatCheckJSON(1, zeroDigest, "dcstore", "", true, "compatible"))
		t.Setenv(envCompatBinary, stub)
		refused(t, runDoctor(t, compatible(t)), "stale `dc-compat` verifier", compatManifestDigest)
	})

	t.Run("missing_dc_compat_override", func(t *testing.T) {
		t.Setenv(envCompatBinary, filepath.Join(t.TempDir(), "dc-compat"))
		refused(t, runDoctor(t, compatible(t)), envCompatBinary)
	})

	t.Run("stale_companion", func(t *testing.T) {
		t.Setenv(envCompatBinary, "")
		stale := writeDoctorDCStoreStub(t, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema-1)
		refused(t, runDoctor(t, stale), fmt.Sprintf("schema mismatch workbench_schema: expected=%d reported=%d", expectedDCStoreWorkbenchSchema, expectedDCStoreWorkbenchSchema-1))
	})

	t.Run("missing_companion", func(t *testing.T) {
		t.Setenv(envCompatBinary, "")
		refused(t, runDoctor(t, filepath.Join(t.TempDir(), "dcstore")), "companion_missing")
	})
}

// TestCompatVerifierHonoursDCCompatBinary verifies the DC_COMPAT_BINARY
// override. Unset, no dc-compat is consulted, not even one on PATH. Set, the
// named verifier must pass main's identity, protocol, digest and result-shape
// checks, and its verdict can only withhold trust: a companion it accepts must
// still pass the in-process verifier, and a companion it rejects is refused.
func TestCompatVerifierHonoursDCCompatBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	zeroDigest := strings.Repeat("0", 64)
	compatibleStore := writeDoctorDCStoreStub(t, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema)
	staleStore := writeDoctorDCStoreStub(t, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema-1)

	override := func(t *testing.T, versionJSON, checkJSON string) string {
		t.Helper()
		dir := t.TempDir()
		sentinel := filepath.Join(dir, "called")
		t.Setenv(envCompatBinary, writeDCCompatStub(t, dir, sentinel, versionJSON, checkJSON))
		return sentinel
	}
	called := func(sentinel string) bool {
		_, err := os.Stat(sentinel)
		return err == nil
	}

	t.Run("unset_never_consults_dc_compat_on_path", func(t *testing.T) {
		dir := t.TempDir()
		sentinel := filepath.Join(dir, "called")
		writeDCCompatStub(t, dir, sentinel, dcCompatVersionJSON("dc-compat", compatManifestDigest), "{}")
		t.Setenv("PATH", dir)
		t.Setenv(envCompatBinary, "")
		res, err := verifyCompanionBinary(t.Context(), "dcstore", compatibleStore)
		if err != nil || !res.OK {
			t.Fatalf("compatible dcstore refused without an override: res=%+v err=%v", res, err)
		}
		if called(sentinel) {
			t.Fatal("dc-compat on PATH was consulted although DC_COMPAT_BINARY is unset")
		}
	})

	t.Run("set_is_consulted_and_agrees", func(t *testing.T) {
		sentinel := override(t, dcCompatVersionJSON("dc-compat", compatManifestDigest),
			dcCompatCheckJSON(1, compatManifestDigest, "dcstore", compatibleStore, true, "compatible"))
		res, err := verifyCompanionBinary(t.Context(), "dcstore", compatibleStore)
		if err != nil || !res.OK {
			t.Fatalf("agreeing override refused a compatible dcstore: res=%+v err=%v", res, err)
		}
		if !called(sentinel) {
			t.Fatal("DC_COMPAT_BINARY is set but the verifier it names was never run")
		}
	})

	t.Run("override_rejection_is_refused", func(t *testing.T) {
		override(t, dcCompatVersionJSON("dc-compat", compatManifestDigest),
			dcCompatCheckJSON(1, compatManifestDigest, "dcstore", compatibleStore, false, "stale"))
		res, err := verifyCompanionBinary(t.Context(), "dcstore", compatibleStore)
		if err == nil && res.OK {
			t.Fatalf("override verdict stale was ignored: %+v", res)
		}
	})

	t.Run("override_cannot_grant_trust", func(t *testing.T) {
		override(t, dcCompatVersionJSON("dc-compat", compatManifestDigest),
			dcCompatCheckJSON(1, compatManifestDigest, "dcstore", staleStore, true, "compatible"))
		res, err := verifyCompanionBinary(t.Context(), "dcstore", staleStore)
		if err == nil && res.OK {
			t.Fatalf("override accepted a stale dcstore the in-process verifier rejects: %+v", res)
		}
	})

	for _, tc := range []struct {
		name        string
		versionJSON string
		checkJSON   string
		want        string
	}{
		{
			name:        "verifier_identity_mismatch",
			versionJSON: dcCompatVersionJSON("impostor", compatManifestDigest),
			checkJSON:   dcCompatCheckJSON(1, compatManifestDigest, "dcstore", compatibleStore, true, "compatible"),
			want:        "unexpected identity",
		},
		{
			name:        "verifier_stale_digest",
			versionJSON: dcCompatVersionJSON("dc-compat", zeroDigest),
			checkJSON:   dcCompatCheckJSON(1, compatManifestDigest, "dcstore", compatibleStore, true, "compatible"),
			want:        "stale `dc-compat` verifier",
		},
		{
			name:        "response_stale_digest",
			versionJSON: dcCompatVersionJSON("dc-compat", compatManifestDigest),
			checkJSON:   dcCompatCheckJSON(1, zeroDigest, "dcstore", compatibleStore, true, "compatible"),
			want:        "stale `dc-compat` response",
		},
		{
			name:        "response_stale_protocol",
			versionJSON: dcCompatVersionJSON("dc-compat", compatManifestDigest),
			checkJSON:   dcCompatCheckJSON(2, compatManifestDigest, "dcstore", compatibleStore, true, "compatible"),
			want:        "protocol_version=2",
		},
		{
			name:        "response_for_another_binary",
			versionJSON: dcCompatVersionJSON("dc-compat", compatManifestDigest),
			checkJSON:   dcCompatCheckJSON(1, compatManifestDigest, "devmap", compatibleStore, true, "compatible"),
			want:        "devmap",
		},
		{
			name:        "response_without_results",
			versionJSON: dcCompatVersionJSON("dc-compat", compatManifestDigest),
			checkJSON:   fmt.Sprintf(`{"ok":true,"protocol_version":1,"manifest_digest":%q,"verifier_version":"0.2.5","results":[]}`, compatManifestDigest),
			want:        "0 results",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			override(t, tc.versionJSON, tc.checkJSON)
			res, err := verifyCompanionBinary(t.Context(), "dcstore", compatibleStore)
			if err == nil {
				t.Fatalf("override failure was not refused: %+v", res)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), envCompatBinary) {
				t.Fatalf("refusal %q does not name %q and %s", err, tc.want, envCompatBinary)
			}
		})
	}
}
