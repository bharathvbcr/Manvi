package serve

import "strings"

// compiledContractDigest is the lowercase hex SHA-256 digest of
// contracts/serve.ops.schema.json compiled into this binary. It is generated
// alongside contracts/serve.ops.schema.json by TestServeContractMatchesGoTypes
// (MANVI_UPDATE_CONTRACT=1) and verified on every test run so the embedded
// digest cannot drift from the published contract.
var compiledContractDigest = "23a30495b39436b44c29969ef2c6523803ee5084d6c0e0cdecac5d42ec4c298f"

// ContractDigest returns the compiled SHA-256 hex digest of
// contracts/serve.ops.schema.json advertised in hello responses.
func ContractDigest() string {
	return strings.TrimSpace(compiledContractDigest)
}
