package serve

import "strings"

// compiledContractDigest is the lowercase hex SHA-256 digest of
// contracts/serve.ops.schema.json compiled into this binary. It is generated
// alongside contracts/serve.ops.schema.json by TestServeContractMatchesGoTypes
// (MANVI_UPDATE_CONTRACT=1) and verified on every test run so the embedded
// digest cannot drift from the published contract.
var compiledContractDigest = "e7a2498e6c237b923e8f27baa110b203c5ba3bd28b991ba345869fbd60a8099d"

// ContractDigest returns the compiled SHA-256 hex digest of
// contracts/serve.ops.schema.json advertised in hello responses.
func ContractDigest() string {
	return strings.TrimSpace(compiledContractDigest)
}
