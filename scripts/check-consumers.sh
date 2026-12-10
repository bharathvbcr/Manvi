#!/usr/bin/env bash
# Verifies schema-first IDL freshness, black-box NDJSON wire conformance across
# every host SDK (Manvi Go server + Go client SDK, Vani TypeScript SDK, Waylode
# Rust SDK), and builds the known downstream Go consumers of manvi/ against
# THIS checkout so an exported symbol cannot be removed while a consumer still
# calls it.
#
#   scripts/check-consumers.sh
#
# Environment:
#   MANVI_CONSUMER_JARVIS      Jarvis checkout (default: ../Jarvis beside this repo)
#   MANVI_CONSUMER_WAYLODE     Waylode/GitPulse checkout (default: ../GitPulse beside this repo)
#   MANVI_CONSUMER_REPLACES    file of extra `replace` lines for the scratch
#                              go.work, for a checkout whose siblings are not
#                              where manvi/go.mod expects them
#
# Exit: 0 every consumer builds, vets, and passes wire conformance; 1 a check or
# consumer fails; 2 the check could not run (Jarvis consumer missing). 2 is not
# a pass: a gate that cannot reach its consumer must not read as one that
# checked it.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
jarvis=${MANVI_CONSUMER_JARVIS:-$root/../Jarvis}
waylode=${MANVI_CONSUMER_WAYLODE:-$root/../GitPulse}

# 1. Schema-first IDL freshness + Go server & Go client SDK wire conformance.
if [ -d "$root/manvi/cmd/servegen" ] && [ -f "$root/contracts/serve.openrpc.json" ]; then
	(
		cd "$root/manvi"
		export CGO_ENABLED=0
		check_args=(check --manvi-root "$root")
		if [ -f "$waylode/src-tauri/crates/manvi-serve-sdk/src/lib.rs" ]; then
			check_args+=(--waylode-root "$waylode")
		fi
		echo "check-consumers: IDL freshness & generated SDK sync"
		go run ./cmd/servegen "${check_args[@]}"
		echo "check-consumers: Manvi Go server + Go client SDK wire conformance"
		go test ./cmd/servegen -count=1
		go test ./serve -run "TestServeContract|TestServeWireConformance" -count=1
		go test ./serve/client -count=1
	)
fi

# 2. Vani TypeScript SDK black-box NDJSON wire conformance.
if [ -f "$root/contracts/gen/vani/serve_sdk.test.mjs" ] && command -v bun >/dev/null 2>&1; then
	echo "check-consumers: Vani TypeScript SDK wire conformance"
	bun test "$root/contracts/gen/vani/serve_sdk.test.mjs"
fi

# 3. Waylode (GitPulse) Rust SDK black-box NDJSON wire conformance.
if [ -f "$waylode/src-tauri/crates/manvi-serve-sdk/Cargo.toml" ] && command -v cargo >/dev/null 2>&1; then
	echo "check-consumers: Waylode Rust SDK wire conformance ($waylode)"
	cargo test --manifest-path "$waylode/src-tauri/crates/manvi-serve-sdk/Cargo.toml"
fi

# 4. Jarvis Go consumer build & vet against this checkout.
if [ ! -f "$jarvis/go.mod" ]; then
	echo "check-consumers: Jarvis checkout not found at $jarvis (set MANVI_CONSUMER_JARVIS); consumers NOT checked" >&2
	exit 2
fi
jarvis=$(cd "$jarvis" && pwd)

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
{
	echo "go $(awk '/^go /{print $2; exit}' "$root/manvi/go.mod")"
	printf 'use (\n\t%s\n\t%s\n)\n' "$root/manvi" "$jarvis"
	if [ -n "${MANVI_CONSUMER_REPLACES:-}" ]; then
		cat "$MANVI_CONSUMER_REPLACES"
	fi
} >"$scratch/go.work"

cd "$jarvis"
export GOWORK="$scratch/go.work" CGO_ENABLED=0
echo "check-consumers: Jarvis ($jarvis) against Manvi ($root)"
go build ./...
go vet ./...
echo "check-consumers: PASS"
