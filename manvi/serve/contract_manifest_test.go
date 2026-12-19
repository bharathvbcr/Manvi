package serve

import (
	"bytes"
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
