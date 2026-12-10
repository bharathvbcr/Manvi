#!/usr/bin/env bash
# Validates Manvi's serve wire contract and known downstream consumers against
# THIS checkout, so an exported Go symbol or wire-protocol change cannot break
# Jarvis, Waylode (GitPulse), or Vani silently.
#
#   scripts/check-consumers.sh
#
# Environment:
#   MANVI_CONSUMERS            Comma-separated list of consumers to check
#                              (default: jarvis,waylode,vani)
#   MANVI_CONSUMER_JARVIS      Jarvis checkout (default: ../Jarvis beside this repo)
#   MANVI_CONSUMER_WAYLODE     Waylode/GitPulse checkout (default: ../GitPulse)
#   MANVI_CONSUMER_VANI        Vani checkout (default: ../Vani or ../vani)
#   MANVI_CONSUMER_REPLACES    file of extra `replace` lines for the scratch
#                              go.work, for a checkout whose siblings are not
#                              where manvi/go.mod expects them
#
# Exit: 0 wire conformance and every consumer check passed; 1 a check failed;
# 2 a required consumer checkout could not be found (2 is not a pass).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
consumers=${MANVI_CONSUMERS:-jarvis,waylode,vani}

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

# 1. Build manvi from this checkout and run the black-box wire conformance suite.
echo "check-consumers: building manvi binary from $root/manvi"
manvi_bin="$scratch/manvi"
(cd "$root/manvi" && CGO_ENABLED=0 go build -o "$manvi_bin" ./cmd/manvi)

echo "check-consumers: running black-box wire conformance suite"
node "$root/scripts/run-serve-conformance.mjs" --bin "$manvi_bin"

check_jarvis() {
	local jarvis=${MANVI_CONSUMER_JARVIS:-$root/../Jarvis}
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

	echo "check-consumers: Jarvis ($jarvis) against Manvi ($root)"
	(
		cd "$jarvis"
		export GOWORK="$scratch/go.work" CGO_ENABLED=0
		go build ./...
		go vet ./...
	)
}

check_waylode() {
	local waylode=${MANVI_CONSUMER_WAYLODE:-$root/../GitPulse}
	if [ ! -f "$waylode/scripts/serve-ops-contract.test.ts" ]; then
		echo "check-consumers: Waylode (GitPulse) checkout not found at $waylode (set MANVI_CONSUMER_WAYLODE); consumers NOT checked" >&2
		exit 2
	fi
	waylode=$(cd "$waylode" && pwd)

	echo "check-consumers: Waylode ($waylode) contract + wire conformance against Manvi ($root)"
	(
		cd "$waylode"
		export GITPULSE_MANVI_ROOT="$root"
		export MANVI_BIN="$manvi_bin"
		if command -v bun >/dev/null 2>&1; then
			bun run test scripts/serve-ops-contract.test.ts
		else
			npx vitest run scripts/serve-ops-contract.test.ts
		fi
	)
}

check_vani() {
	local vani=${MANVI_CONSUMER_VANI:-}
	if [ -z "$vani" ]; then
		if [ -d "$root/../Vani" ]; then
			vani="$root/../Vani"
		else
			vani="$root/../vani"
		fi
	fi
	if [ ! -d "$vani" ]; then
		echo "check-consumers: Vani checkout not found at $vani (set MANVI_CONSUMER_VANI); consumers NOT checked" >&2
		exit 2
	fi
	vani=$(cd "$vani" && pwd)

	echo "check-consumers: Vani ($vani) against Manvi ($root)"
	(
		cd "$vani"
		export MANVI_ROOT="$root"
		export MANVI_BIN="$manvi_bin"
		if [ -x "$vani/scripts/check-manvi-contract.sh" ]; then
			"$vani/scripts/check-manvi-contract.sh"
		elif [ -f "$vani/go.mod" ]; then
			CGO_ENABLED=0 go test ./...
		elif [ -f "$vani/package.json" ]; then
			if command -v bun >/dev/null 2>&1; then
				bun run test
			else
				npm test
			fi
		else
			echo "check-consumers: Vani checkout at $vani has no recognized contract check entrypoint" >&2
			exit 1
		fi
	)
}

IFS=',' read -r -a consumer_list <<<"$consumers"
for consumer in "${consumer_list[@]}"; do
	case "$consumer" in
		jarvis)  check_jarvis ;;
		waylode) check_waylode ;;
		vani)    check_vani ;;
		"")      ;;
		*)
			echo "check-consumers: unknown consumer '$consumer' (expected jarvis, waylode, or vani)" >&2
			exit 1
			;;
	esac
done

echo "check-consumers: PASS"
