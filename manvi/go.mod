module github.com/bharathvbcr/Manvi/manvi

go 1.27.4

require (
	github.com/awnumar/memguard v0.23.0
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0
	github.com/bharathvbcr/flagreg v0.0.0
	github.com/bharathvbcr/gusset v0.0.0
	github.com/quasilyte/go-ruleguard/dsl v0.3.23
	go.starlark.net v0.0.0-20261021141710-4f4267fb140d
	golang.org/x/sys v0.50.0
)

require (
	github.com/awnumar/memcall v0.4.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
)

replace github.com/bharathvbcr/DevCouncil/backend/go_orchestrator => ../../DevCouncil/backend/go_orchestrator

replace github.com/bharathvbcr/flagreg => ../../DevCouncil/pkg/flagreg

replace github.com/bharathvbcr/gusset => ../../gusset
