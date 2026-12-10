#!/usr/bin/env bash
# Builds the known downstream consumers of manvi/ against THIS checkout, so an
# exported symbol cannot be removed while a consumer still calls it.
#
# Neither `deadcode` nor `devmap dead` can see a caller in another repository,
# which is how cab5166 and 995027c removed symbols Jarvis still used and left
# it unbuildable (ft-8e5a8922). Consumers named here are checked with the
# compiler, the only check that sees them.
#
#   scripts/check-consumers.sh
#
# Environment:
#   MANVI_CONSUMER_JARVIS      Jarvis checkout (default: ../Jarvis beside this repo)
#   MANVI_CONSUMER_VANI        Optional Vani checkout (default: ../Vani beside this repo)
#   MANVI_CONSUMER_VANI_CMD    Optional custom check command to run in Vani checkout
#   MANVI_CONSUMER_REPLACES    file of extra `replace` lines for the scratch
#                              go.work, for a checkout whose siblings are not
#                              where manvi/go.mod expects them
#   MANVI_SMOKE_BIN            Prebuilt manvi binary for the NDJSON wire smoke test
#
# Exit: 0 every consumer builds and vets and wire smoke passes; 1 a consumer or
# wire smoke check fails; 2 the check could not run (Jarvis missing). 2 is not a
# pass: a gate that cannot reach its consumer must not read as one that checked it.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
jarvis=${MANVI_CONSUMER_JARVIS:-$root/../Jarvis}
vani=${MANVI_CONSUMER_VANI:-$root/../Vani}

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

# 1. Live NDJSON wire smoke test against a compiled `manvi serve` binary.
if [ -n "${MANVI_SMOKE_BIN:-}" ]; then
	echo "check-consumers: wire smoke against $MANVI_SMOKE_BIN"
	node "$root/scripts/smoke-serve-wire.mjs" "$MANVI_SMOKE_BIN"
elif [ -d "$root/manvi/cmd/manvi" ]; then
	smoke_bin="$scratch/manvi"
	# Stamp main.stampedVersion like every other built manvi: an unstamped
	# binary is a developer build that resolves its tools by walking up from
	# its own directory, which is the scratch dir here, not the repository.
	smoke_version="$(git -C "$root" describe --tags --always --dirty 2>/dev/null || echo unknown)-consumer-smoke"
	echo "check-consumers: building manvi ${smoke_version} for live NDJSON wire smoke"
	(cd "$root/manvi" && CGO_ENABLED=0 go build -ldflags "-X main.stampedVersion=${smoke_version}" -o "$smoke_bin" ./cmd/manvi)
	node "$root/scripts/smoke-serve-wire.mjs" "$smoke_bin"
fi

# 2. Required Jarvis consumer build & vet check.
if [ ! -f "$jarvis/go.mod" ]; then
	echo "check-consumers: Jarvis checkout not found at $jarvis (set MANVI_CONSUMER_JARVIS); consumers NOT checked" >&2
	exit 2
fi
jarvis=$(cd "$jarvis" && pwd)

{
	echo "go $(awk '/^go /{print $2; exit}' "$root/manvi/go.mod")"
	printf 'use (\n\t%s\n\t%s\n)\n' "$root/manvi" "$jarvis"
	if [ -n "${MANVI_CONSUMER_REPLACES:-}" ]; then
		cat "$MANVI_CONSUMER_REPLACES"
	fi
} >"$scratch/go.work"

(
	cd "$jarvis"
	export GOWORK="$scratch/go.work" CGO_ENABLED=0
	echo "check-consumers: Jarvis ($jarvis) against Manvi ($root)"
	go build ./...
	go vet ./...
)

# 3. Optional Vani consumer check hook when a Vani checkout is present.
if [ -f "$vani/go.mod" ]; then
	vani=$(cd "$vani" && pwd)
	if [ -n "${MANVI_CONSUMER_VANI_CMD:-}" ]; then
		echo "check-consumers: Vani ($vani) custom hook"
		(cd "$vani" && bash -c "$MANVI_CONSUMER_VANI_CMD")
	else
		{
			echo "go $(awk '/^go /{print $2; exit}' "$root/manvi/go.mod")"
			printf 'use (\n\t%s\n\t%s\n)\n' "$root/manvi" "$vani"
			if [ -n "${MANVI_CONSUMER_REPLACES:-}" ]; then
				cat "$MANVI_CONSUMER_REPLACES"
			fi
		} >"$scratch/vani.work"
		(
			cd "$vani"
			export GOWORK="$scratch/vani.work" CGO_ENABLED=0
			echo "check-consumers: Vani ($vani) against Manvi ($root)"
			go build ./...
			go vet ./...
		)
	fi
else
	echo "check-consumers: Vani checkout not found at $vani (optional); skipping Vani hook"
fi

echo "check-consumers: PASS"
