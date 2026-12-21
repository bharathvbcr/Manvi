package serve

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed contract_manifest.json
var embeddedContractManifest []byte

//go:embed schema_versions_v1.json
var EmbeddedSchemaVersionsJSON []byte

type contractManifest struct {
	Package string            `json:"package"`
	Version string            `json:"version"`
	Digest  string            `json:"digest"`
	Files   map[string]string `json:"files"`
}

// ContractPackageVersion is the pinned @bharathvbcr/shared-contracts version
// embedded into this binary at build time.
var ContractPackageVersion string

// ContractManifestDigest is the canonical SHA-256 digest of the pinned shared
// contracts manifest embedded into this binary at build time.
var ContractManifestDigest string

// SchemaVersionsDigest is the canonical SHA-256 digest of the embedded
// schema-versions/v1.json file, verified against contract_manifest.json at init.
var SchemaVersionsDigest string

func init() {
	var m contractManifest
	if err := json.Unmarshal(embeddedContractManifest, &m); err != nil {
		panic(fmt.Sprintf("serve: invalid embedded contract_manifest.json: %v", err))
	}
	version := strings.TrimSpace(m.Version)
	digest := strings.TrimSpace(m.Digest)
	if version == "" || digest == "" {
		panic("serve: embedded contract_manifest.json must declare non-empty version and digest")
	}
	expectedV1Digest := strings.TrimSpace(m.Files["schema-versions/v1.json"])
	if expectedV1Digest == "" {
		panic("serve: embedded contract_manifest.json missing files[\"schema-versions/v1.json\"]")
	}
	sum := sha256.Sum256(EmbeddedSchemaVersionsJSON)
	actualV1Digest := hex.EncodeToString(sum[:])
	if actualV1Digest != expectedV1Digest {
		panic(fmt.Sprintf("serve: embedded schema_versions_v1.json sha256=%s does not match contract_manifest.json=%s", actualV1Digest, expectedV1Digest))
	}
	if ContractPackageVersion == "" {
		ContractPackageVersion = version
	}
	if ContractManifestDigest == "" {
		ContractManifestDigest = digest
	}
	SchemaVersionsDigest = actualV1Digest
}
