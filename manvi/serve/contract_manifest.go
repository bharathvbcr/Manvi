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

// CompatManifestDigest is the pinned SHA-256 hex digest of
// schema-versions/v1.json derived from the embedded contract manifest.
var CompatManifestDigest string

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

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
	compatDigest := strings.TrimSpace(m.Files["schema-versions/v1.json"])
	if !isSHA256Hex(compatDigest) {
		panic(fmt.Sprintf("serve: embedded contract_manifest.json has invalid schema-versions/v1.json digest %q", compatDigest))
	}
	if ContractPackageVersion == "" {
		ContractPackageVersion = version
	}
	if ContractManifestDigest == "" {
		ContractManifestDigest = digest
	}
	if CompatManifestDigest == "" {
		CompatManifestDigest = compatDigest
	}
}
