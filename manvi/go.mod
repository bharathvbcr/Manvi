module github.com/bharathvbcr/Manvi/manvi

go 1.27.5

require (
	github.com/awnumar/memguard v0.23.0
	github.com/aws/aws-sdk-go-v2 v1.49.1
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.30
	github.com/aws/aws-sdk-go-v2/config v1.33.30
	github.com/aws/aws-sdk-go-v2/credentials v1.21.11
	github.com/aws/aws-sdk-go-v2/service/bedrock v1.76.0
	github.com/aws/aws-sdk-go-v2/service/bedrockruntime v1.65.0
	github.com/aws/aws-sdk-go-v2/service/s3 v1.118.1
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0
	github.com/bharathvbcr/gusset v0.0.0
	github.com/quasilyte/go-ruleguard/dsl v0.3.23
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.44.0
)

require (
	github.com/awnumar/memcall v0.4.0 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.13 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.28 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.11.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.20.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.15.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.40.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.45.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.56.1 // indirect
	github.com/aws/smithy-go v1.29.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
)

replace github.com/bharathvbcr/DevCouncil/backend/go_orchestrator => ../../DevCouncil/backend/go_orchestrator

replace github.com/bharathvbcr/gusset => ../../gusset
