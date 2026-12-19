package serve

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed contract_manifest.json
var embeddedContractManifest []byte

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
	if ContractPackageVersion == "" {
		ContractPackageVersion = version
	}
	if ContractManifestDigest == "" {
		ContractManifestDigest = digest
	}
}
