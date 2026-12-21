package serve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestEmbeddedContractManifestMatchesSharedPackage(t *testing.T) {
	pkgManifestPath := filepath.Join("..", "..", "packages", "shared-contracts", "manifest.json")
	pkgBytes, err := os.ReadFile(pkgManifestPath)
	if err != nil {
		t.Fatalf("read %s: %v", pkgManifestPath, err)
	}
	if !bytes.Equal(embeddedContractManifest, pkgBytes) {
		t.Fatalf("manvi/serve/contract_manifest.json differs from %s", pkgManifestPath)
	}
	var m contractManifest
	if err := json.Unmarshal(pkgBytes, &m); err != nil {
		t.Fatalf("parse %s: %v", pkgManifestPath, err)
	}
	if ContractPackageVersion != m.Version {
		t.Fatalf("ContractPackageVersion = %q, want %q", ContractPackageVersion, m.Version)
	}
	if ContractManifestDigest != m.Digest {
		t.Fatalf("ContractManifestDigest = %q, want %q", ContractManifestDigest, m.Digest)
	}
	v1Path := filepath.Join("..", "..", "packages", "shared-contracts", "schema-versions", "v1.json")
	v1Bytes, err := os.ReadFile(v1Path)
	if err != nil {
		t.Fatalf("read %s: %v", v1Path, err)
	}
	sum := sha256.Sum256(v1Bytes)
	wantCompatDigest := hex.EncodeToString(sum[:])
	if CompatManifestDigest != wantCompatDigest {
		t.Fatalf("CompatManifestDigest = %q, want %q", CompatManifestDigest, wantCompatDigest)
	}
	if CompatManifestDigest != m.Files["schema-versions/v1.json"] {
		t.Fatalf("CompatManifestDigest = %q is not the manifest's pinned schema-versions/v1.json digest %q", CompatManifestDigest, m.Files["schema-versions/v1.json"])
	}
	if !bytes.Equal(EmbeddedSchemaVersionsJSON, v1Bytes) {
		t.Fatalf("manvi/serve/schema_versions_v1.json differs from %s", v1Path)
	}
	if SchemaVersionsDigest != CompatManifestDigest {
		t.Fatalf("SchemaVersionsDigest = %q, want the pinned %q", SchemaVersionsDigest, CompatManifestDigest)
	}
}

func TestHelloReportsContractVersionAndDigest(t *testing.T) {
	srv := New(io.Discard, Options{Posture: PostureHost})
	rawParams, err := json.Marshal(HelloParams{Protocol: ProtocolVersion, Host: "test-host"})
	if err != nil {
		t.Fatalf("marshal hello params: %v", err)
	}
	res, wireErr := srv.hello(rawParams)
	if wireErr != nil {
		t.Fatalf("hello returned error: %+v", wireErr)
	}
	hello, ok := res.(HelloResult)
	if !ok {
		t.Fatalf("hello returned %T, want HelloResult", res)
	}
	if hello.ContractPackageVersion != ContractPackageVersion {
		t.Fatalf("hello.ContractPackageVersion = %q, want %q", hello.ContractPackageVersion, ContractPackageVersion)
	}
	if hello.ContractManifestDigest != ContractManifestDigest {
		t.Fatalf("hello.ContractManifestDigest = %q, want %q", hello.ContractManifestDigest, ContractManifestDigest)
	}
}
