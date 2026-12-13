module github.com/bharathvbcr/Manvi/manvi

go 1.27.5

require (
	github.com/awnumar/memguard v0.23.0
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0
	github.com/bharathvbcr/DevCouncil/backend/llm v0.0.0
	github.com/bharathvbcr/gusset v0.0.0
	github.com/quasilyte/go-ruleguard/dsl v0.3.23
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.44.0
)

require (
	github.com/awnumar/memcall v0.4.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
)

replace github.com/bharathvbcr/DevCouncil/backend/go_orchestrator => ../../DevCouncil/backend/go_orchestrator

replace github.com/bharathvbcr/DevCouncil/backend/llm => ../../DevCouncil/backend/llm

replace github.com/bharathvbcr/gusset => ../../gusset
