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
#   MANVI_CONSUMER_DEVCOUNCIL  Optional DevCouncil checkout (default: ../DevCouncil beside this repo)
#   MANVI_CONSUMER_GITPULSE    Optional GitPulse checkout (default: ../GitPulse beside this repo)
#   MANVI_CONSUMER_VANI        Optional Vani checkout (default: ../Vani beside this repo)
#   MANVI_CONSUMER_VANI_CMD    Optional custom check command to run in Vani checkout
#   MANVI_CONSUMER_REPLACES    file of extra `replace` lines for the scratch
#                              go.work, for a checkout whose siblings are not
#                              where manvi/go.mod expects them
#
# Exit: 0 every consumer builds and vets; 1 a consumer check fails; 2 the check
# could not run (Jarvis missing). 2 is not a pass: a gate that cannot reach its
# consumer must not read as one that checked it.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
jarvis=${MANVI_CONSUMER_JARVIS:-$root/../Jarvis}
devcouncil=${MANVI_CONSUMER_DEVCOUNCIL:-$root/../DevCouncil}
gitpulse=${MANVI_CONSUMER_GITPULSE:-$root/../GitPulse}
vani=${MANVI_CONSUMER_VANI:-$root/../Vani}

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

# 1. Required Jarvis consumer Go parity, build & vet check.
if [ ! -f "$jarvis/go.mod" ]; then
	echo "check-consumers: Jarvis checkout not found at $jarvis (set MANVI_CONSUMER_JARVIS); consumers NOT checked" >&2
	exit 2
fi
jarvis=$(cd "$jarvis" && pwd)

if [ ! -f "$root/manvi/go.mod" ]; then
	echo "check-consumers: missing $root/manvi/go.mod" >&2
	exit 1
fi
manvi_go_version=$(awk '/^go /{print $2; exit}' "$root/manvi/go.mod")
if [ -z "$manvi_go_version" ]; then
	echo "check-consumers: could not read go directive from $root/manvi/go.mod" >&2
	exit 1
fi

# manvi/go.mod states a language floor (go 1.27.0) and pins its own toolchain
# separately. A consumer may declare that floor or anything newer. One that
# declares less cannot require this module, so that is what is refused.
check_go_version_floor() {
	local label="$1"
	local go_mod="$2"
	local other_version
	other_version=$(awk '/^go /{print $2; exit}' "$go_mod")
	if [ -z "$other_version" ]; then
		echo "check-consumers: could not read go directive from $label ($go_mod)" >&2
		exit 1
	fi
	if [ "$(printf '%s\n%s\n' "$manvi_go_version" "$other_version" | sort -V | head -n 1)" != "$manvi_go_version" ]; then
		echo "check-consumers: $label ($go_mod) declares go $other_version, below the go $manvi_go_version manvi/go.mod requires" >&2
		exit 1
	fi
	echo "check-consumers: Go version OK ($label: go $other_version, manvi: go $manvi_go_version)"
}

# DevCouncil is the other way round: manvi requires it, so it may declare less
# than manvi, and a floor above manvi's is what Go would refuse.
check_go_dependency_floor() {
	local label="$1"
	local go_mod="$2"
	local other_version
	other_version=$(awk '/^go /{print $2; exit}' "$go_mod")
	if [ -z "$other_version" ]; then
		echo "check-consumers: could not read go directive from $label ($go_mod)" >&2
		exit 1
	fi
	if [ "$(printf '%s\n%s\n' "$manvi_go_version" "$other_version" | sort -V | tail -n 1)" != "$manvi_go_version" ]; then
		echo "check-consumers: $label ($go_mod) declares go $other_version, above the go $manvi_go_version of manvi/go.mod, which requires it" >&2
		exit 1
	fi
	echo "check-consumers: Go version OK ($label: go $other_version, manvi: go $manvi_go_version)"
}

# newest_go <go.mod>: the higher of its go line and manvi's, which is the least
# a go.work using both may declare.
newest_go() {
	printf '%s\n%s\n' "$manvi_go_version" "$(awk '/^go /{print $2; exit}' "$1")" | sort -V | tail -n 1
}

# DevCouncil's go.mod requires gusset at the placeholder v0.0.0 and replaces it
# with its sibling checkout. Only a main module's replaces count, and a workspace
# loads the whole module graph, so without this line Go tries to download a
# version that does not exist. It is answered with the commit manvi/go.mod pins.
gusset_version=$(awk '$1 == "github.com/bharathvbcr/gusset" {print $2; exit}' "$root/manvi/go.mod")
gusset_replace=""
if [ -n "$gusset_version" ]; then
	gusset_replace="replace github.com/bharathvbcr/gusset v0.0.0 => github.com/bharathvbcr/gusset $gusset_version"
fi

check_go_version_floor "Jarvis" "$jarvis/go.mod"

if [ -f "$devcouncil/backend/go_orchestrator/go.mod" ]; then
	check_go_dependency_floor "DevCouncil" "$devcouncil/backend/go_orchestrator/go.mod"
fi

if [ -f "$gitpulse/go/go.mod" ]; then
	check_go_version_floor "GitPulse" "$gitpulse/go/go.mod"
fi

{
	echo "go $(newest_go "$jarvis/go.mod")"
	printf 'use (\n\t%s\n\t%s\n)\n' "$root/manvi" "$jarvis"
	echo "$gusset_replace"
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

# 2. Optional Vani consumer check hook when a Vani checkout is present.
if [ -f "$vani/go.mod" ]; then
	vani=$(cd "$vani" && pwd)
	check_go_version_floor "Vani" "$vani/go.mod"
	if [ -n "${MANVI_CONSUMER_VANI_CMD:-}" ]; then
		echo "check-consumers: Vani ($vani) custom hook"
		(cd "$vani" && bash -c "$MANVI_CONSUMER_VANI_CMD")
	else
		{
			echo "go $(newest_go "$vani/go.mod")"
			printf 'use (\n\t%s\n\t%s\n)\n' "$root/manvi" "$vani"
			echo "$gusset_replace"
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
