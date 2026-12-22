package serve

import "strings"

// compiledContractDigest is the lowercase hex SHA-256 digest of
// contracts/serve.ops.schema.json compiled into this binary. It is generated
// alongside contracts/serve.ops.schema.json by TestServeContractMatchesGoTypes
// (MANVI_UPDATE_CONTRACT=1) and verified on every test run so the embedded
// digest cannot drift from the published contract.
var compiledContractDigest = "31af3360e4e882b043c29bee038121267e30f9c753bff9ff958fc0c78d687e1d"

// ContractDigest returns the compiled SHA-256 hex digest of
// contracts/serve.ops.schema.json advertised in hello responses.
func ContractDigest() string {
	return strings.TrimSpace(compiledContractDigest)
}
