package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCompatVerifierFailClosedMatrix pins the reason each fail-closed case
// refuses with. Manifest-level failures return a *compatRefusal error, since no
// verdict about any companion can be trusted; companion-level failures return
// an unavailable verdict. Both are refusals in doctor.
func TestCompatVerifierFailClosedMatrix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	t.Setenv(envCompatBinary, "")
	compatibleStore := writeDoctorDCStoreStub(t, expectedDCStoreSchemaVersion, expectedDCStoreWorkbenchSchema)

	// withManifest swaps in manifest bytes and pins their digest, so a row
	// reaches the parse step rather than stopping at the digest check.
	withManifest := func(t *testing.T, raw []byte, pinItsDigest bool) {
		t.Helper()
		oldRaw, oldPin := compatManifestJSON, compatManifestDigest
		t.Cleanup(func() { compatManifestJSON, compatManifestDigest = oldRaw, oldPin })
		compatManifestJSON = raw
		if pinItsDigest {
			sum := sha256.Sum256(raw)
			compatManifestDigest = hex.EncodeToString(sum[:])
		}
	}
	withoutKey := strings.Replace(string(compatManifestJSON), `"workbench_schema"`, `"workbench_schema_renamed"`, 1)
	if withoutKey == string(compatManifestJSON) {
		t.Fatal("fixture: embedded manifest no longer contains workbench_schema")
	}
	wrongType := strings.Replace(string(compatManifestJSON), `"csr_graph_version": 2`, `"csr_graph_version": "two"`, 1)
	if wrongType == string(compatManifestJSON) {
		t.Fatal(`fixture: embedded manifest no longer contains "csr_graph_version": 2`)
	}

	refusals := []struct {
		name   string
		setup  func(t *testing.T)
		reason string
		detail string
	}{
		{"empty_manifest", func(t *testing.T) { withManifest(t, nil, false) }, compatReasonManifestUnreadable, "empty"},
		{"unparsable_manifest", func(t *testing.T) { withManifest(t, []byte("{not json"), true) }, compatReasonManifestUnreadable, "not valid JSON"},
		{"manifest_not_an_object", func(t *testing.T) { withManifest(t, []byte("[1,2]"), true) }, compatReasonManifestUnreadable, "not valid JSON"},
		{"manifest_missing_key", func(t *testing.T) { withManifest(t, []byte(withoutKey), true) }, compatReasonManifestSchemaUnknown, "dc_store.workbench_schema"},
		{"manifest_key_wrong_type", func(t *testing.T) { withManifest(t, []byte(wrongType), true) }, compatReasonManifestSchemaUnknown, "devmap_formats.csr_graph_version"},
		{"tampered_manifest", func(t *testing.T) { withManifest(t, []byte(withoutKey), false) }, compatReasonManifestDigestMismatch, "does not match the digest"},
		{"stale_pinned_digest", func(t *testing.T) {
			old := compatManifestDigest
			t.Cleanup(func() { compatManifestDigest = old })
			compatManifestDigest = strings.Repeat("0", 64)
		}, compatReasonManifestDigestMismatch, strings.Repeat("0", 64)},
		{"broken_override", func(t *testing.T) {
			t.Setenv(envCompatBinary, filepath.Join(t.TempDir(), "dc-compat"))
		}, compatReasonVerifierOverride, envCompatBinary},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			res, err := verifyCompanionBinary(t.Context(), "dcstore", compatibleStore)
			var refusal *compatRefusal
			if !errors.As(err, &refusal) {
				t.Fatalf("want a %s refusal, got res=%+v err=%v", tc.reason, res, err)
			}
			if refusal.Reason != tc.reason || !strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("refusal %q: want reason %s naming %q", err, tc.reason, tc.detail)
			}
		})
	}

	verdicts := []struct {
		name, companion, path, reason string
	}{
		{"empty_path", "dcstore", "", compatReasonCompanionMissing},
		{"nonexistent_binary", "dcstore", filepath.Join(t.TempDir(), "dcstore"), compatReasonCompanionMissing},
		{"path_is_directory", "dcstore", t.TempDir(), compatReasonCompanionMissing},
		{"bare_name_not_on_path", "dcstore", "dcstore-not-installed-anywhere", compatReasonCompanionMissing},
		{"unknown_companion", "not-a-companion", compatibleStore, compatReasonUnknownCompanion},
	}
	for _, tc := range verdicts {
		t.Run(tc.name, func(t *testing.T) {
			res, err := verifyCompanionBinary(t.Context(), tc.companion, tc.path)
			if err != nil {
				t.Fatalf("want an unavailable verdict, got error %v", err)
			}
			if res.OK || res.Status != "unavailable" || !strings.HasPrefix(res.Detail, tc.reason+":") {
				t.Fatalf("want unavailable verdict with reason %s, got %+v", tc.reason, res)
			}
			if diag := strings.Join(formatCompatDiagnostics(res), "\n"); !strings.Contains(diag, "unavailable") {
				t.Fatalf("doctor diagnostics do not report the refusal: %q", diag)
			}
		})
	}

	t.Run("control_compatible_companion_passes", func(t *testing.T) {
		res, err := verifyCompanionBinary(t.Context(), "dcstore", compatibleStore)
		if err != nil || !res.OK {
			t.Fatalf("compatible dcstore refused: res=%+v err=%v", res, err)
		}
	})
}
