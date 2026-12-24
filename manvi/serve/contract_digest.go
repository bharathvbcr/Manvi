package serve

import "strings"

// compiledContractDigest is the lowercase hex SHA-256 digest of
// contracts/serve.ops.schema.json compiled into this binary. It is generated
// alongside contracts/serve.ops.schema.json by TestServeContractMatchesGoTypes
// (MANVI_UPDATE_CONTRACT=1) and verified on every test run so the embedded
// digest cannot drift from the published contract.
var compiledContractDigest = "a9948c20645fd732bbb54fb0659d51f640ace475749aa984999c482145c604ec"

// ContractDigest returns the compiled SHA-256 hex digest of
// contracts/serve.ops.schema.json advertised in hello responses.
func ContractDigest() string {
	return strings.TrimSpace(compiledContractDigest)
}
