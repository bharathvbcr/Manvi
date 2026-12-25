package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type goldenVectorFile struct {
	SchemaVersion int            `json:"schema_version"`
	Vectors       []goldenVector `json:"vectors"`
}

type goldenVector struct {
	ID                   string   `json:"id"`
	Binary               string   `json:"binary"`
	ExitCode             int      `json:"exit_code"`
	Stdout               string   `json:"stdout"`
	Stderr               string   `json:"stderr"`
	ExpectOK             bool     `json:"expect_ok"`
	ExpectStatus         string   `json:"expect_status"`
	ExpectMismatchFields []string `json:"expect_mismatch_fields"`
	ExpectMissingFields  []string `json:"expect_missing_fields"`
}

func TestEmbeddedCompatMatchesGoldenVectorsWithoutDCCompat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	// Strip PATH so dc-compat cannot possibly be invoked.
	t.Setenv("PATH", t.TempDir())

	vectorsPath := filepath.Join("..", "..", "..", "protocols", "schema-versions", "compat-golden-vectors.json")
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read golden vectors: %v", err)
	}
	var golden goldenVectorFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse golden vectors: %v", err)
	}
	if len(golden.Vectors) == 0 {
		t.Fatal("golden vectors must not be empty")
	}

	dir := t.TempDir()
	for _, v := range golden.Vectors {
		t.Run(v.ID, func(t *testing.T) {
			outFile := filepath.Join(dir, v.ID+".stdout")
			errFile := filepath.Join(dir, v.ID+".stderr")
			if err := os.WriteFile(outFile, []byte(v.Stdout), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(errFile, []byte(v.Stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			stub := writeCompatScript(t, dir, v.ID, fmt.Sprintf("/bin/cat '%s'\n/bin/cat '%s' >&2\nexit %d", outFile, errFile, v.ExitCode))

			res, err := verifyCompanionBinary(t.Context(), v.Binary, stub)
			if err != nil {
				t.Fatalf("verifyCompanionBinary(%s): %v", v.Binary, err)
			}
			if res.OK != v.ExpectOK {
				t.Errorf("ok=%v, want %v (res=%+v)", res.OK, v.ExpectOK, res)
			}
			if res.Status != v.ExpectStatus {
				t.Errorf("status=%q, want %q (res=%+v)", res.Status, v.ExpectStatus, res)
			}

			gotMismatches := make([]string, 0, len(res.Mismatches))
			for _, m := range res.Mismatches {
				gotMismatches = append(gotMismatches, m.Field)
			}
			sort.Strings(gotMismatches)
			wantMismatches := append([]string(nil), v.ExpectMismatchFields...)
			sort.Strings(wantMismatches)
			if len(gotMismatches) == 0 {
				gotMismatches = nil
			}
			if len(wantMismatches) == 0 {
				wantMismatches = nil
			}
			if !reflect.DeepEqual(gotMismatches, wantMismatches) {
				t.Errorf("mismatch fields=%v, want %v", gotMismatches, wantMismatches)
			}

			gotMissing := append([]string(nil), res.MissingFields...)
			sort.Strings(gotMissing)
			wantMissing := append([]string(nil), v.ExpectMissingFields...)
			sort.Strings(wantMissing)
			if len(gotMissing) == 0 {
				gotMissing = nil
			}
			if len(wantMissing) == 0 {
				wantMissing = nil
			}
			if !reflect.DeepEqual(gotMissing, wantMissing) {
				t.Errorf("missing fields=%v, want %v", gotMissing, wantMissing)
			}
		})
	}
}

func TestEmbeddedSharedContractsMatchRepoManifest(t *testing.T) {
	pkgDir := filepath.Join("..", "..", "..", "packages", "shared-contracts")
	manifestRaw, err := os.ReadFile(filepath.Join(pkgDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read packages/shared-contracts/manifest.json: %v", err)
	}
	var m struct {
		Version string            `json:"version"`
		Digest  string            `json:"digest"`
		Files   map[string]string `json:"files"`
	}
	if err := json.Unmarshal(manifestRaw, &m); err != nil {
		t.Fatal(err)
	}
	if serve.ContractPackageVersion != m.Version {
		t.Errorf("serve.ContractPackageVersion=%q, want %q", serve.ContractPackageVersion, m.Version)
	}
	if serve.ContractManifestDigest != m.Digest {
		t.Errorf("serve.ContractManifestDigest=%q, want %q", serve.ContractManifestDigest, m.Digest)
	}
	v1Raw, err := os.ReadFile(filepath.Join(pkgDir, "schema-versions", "v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(v1Raw)
	v1Digest := hex.EncodeToString(sum[:])
	if embeddedManifestDigest() != v1Digest {
		t.Errorf("embeddedManifestDigest()=%q, want %q", embeddedManifestDigest(), v1Digest)
	}
	if m.Files["schema-versions/v1.json"] != v1Digest {
		t.Errorf("manifest schema-versions/v1.json=%q, want %q", m.Files["schema-versions/v1.json"], v1Digest)
	}
}

func TestLiveCompanionBinariesVerifyWithoutDCCompat(t *testing.T) {
	devmapBin := os.Getenv("MANVI_LIVE_DEVMAP_BIN")
	if devmapBin == "" {
		cand := filepath.Join("..", "..", "..", "..", "DevCouncil", "rust", "target", "debug", "devmap")
		if _, err := os.Stat(cand); err == nil {
			devmapBin, _ = filepath.Abs(cand)
		}
	}
	dcstoreBin := os.Getenv("MANVI_LIVE_DCSTORE_BIN")
	if dcstoreBin == "" {
		cand := filepath.Join("..", "..", "..", "..", "DevCouncil", "rust", "target", "debug", "dcstore")
		if _, err := os.Stat(cand); err == nil {
			dcstoreBin, _ = filepath.Abs(cand)
		}
	}
	if devmapBin == "" && dcstoreBin == "" {
		t.Skip("live devmap/dcstore binaries not built; set MANVI_LIVE_DEVMAP_BIN / MANVI_LIVE_DCSTORE_BIN")
	}

	allowSlowLiveProbes(t)

	// Confirm no dc-compat binary is needed on PATH.
	t.Setenv("PATH", t.TempDir())

	if devmapBin != "" {
		res, err := verifyCompanionBinary(t.Context(), "devmap", devmapBin)
		if err != nil {
			t.Fatalf("verifyCompanionBinary(devmap): %v", err)
		}
		if !res.OK || res.Status != "compatible" {
			t.Fatalf("live devmap failed embedded compat check: %+v", res)
		}
		// Also verify shared-contracts handshake parity between devmap and manvi serve.
		out, err := exec.CommandContext(t.Context(), devmapBin, "doctor", "--json").Output()
		if err != nil {
			t.Fatalf("devmap doctor --json: %v", err)
		}
		var doc struct {
			ContractPackageVersion string `json:"contract_package_version"`
			ContractManifestDigest string `json:"contract_manifest_digest"`
		}
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("parse devmap doctor --json: %v", err)
		}
		if doc.ContractPackageVersion != serve.ContractPackageVersion {
			t.Errorf("devmap contract_package_version=%q, manvi serve=%q", doc.ContractPackageVersion, serve.ContractPackageVersion)
		}
		if doc.ContractManifestDigest != serve.ContractManifestDigest {
			t.Errorf("devmap contract_manifest_digest=%q, manvi serve=%q", doc.ContractManifestDigest, serve.ContractManifestDigest)
		}
	}

	if dcstoreBin != "" {
		res, err := verifyCompanionBinary(t.Context(), "dcstore", dcstoreBin)
		if err != nil {
			t.Fatalf("verifyCompanionBinary(dcstore): %v", err)
		}
		if !res.OK || res.Status != "compatible" {
			t.Fatalf("live dcstore failed embedded compat check: %+v", res)
		}
	}
}
