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
# Exit: 0 every consumer builds and vets, with a "NOT COVERED: " line on stdout
# for each live Jarvis check that could not run; 1 a consumer check fails; 2 the check
# could not run (Jarvis missing). 2 is not a pass: a gate that cannot reach its
# consumer must not read as one that checked it.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
jarvis=${MANVI_CONSUMER_JARVIS:-$root/../Jarvis}
devcouncil=${MANVI_CONSUMER_DEVCOUNCIL:-$root/../DevCouncil}
gitpulse=${MANVI_CONSUMER_GITPULSE:-$root/../GitPulse}
vani=${MANVI_CONSUMER_VANI:-$root/../Vani}

scratch=$(mktemp -d)
jarvis_pid=""
cleanup() {
	if [ -n "$jarvis_pid" ]; then
		kill "$jarvis_pid" 2>/dev/null || true
		wait "$jarvis_pid" 2>/dev/null || true
	fi
	rm -rf "$scratch"
}
trap cleanup EXIT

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
	mkdir -p "$scratch/bin"
	go build -o "$scratch/bin/jarvis" ./cmd/jarvis
)

# 1a. The live checks run what Jarvis offers. The checkout is Jarvis's main as it
# stands, and one that does not ship its MCP plugin, or cannot serve on a socket,
# has nothing here for this tree to break. That is not a failure, but it is a
# check that did not run: a line that starts "NOT COVERED: " says so, verify.sh
# carries it to its verdict, and CI accepts it only while
# scripts/verify-expected-gaps.json lists it. The check starts by itself once
# Jarvis has the feature; delete its entry there then, or a later Jarvis that
# loses the feature stays excused.
if [ -f "$jarvis/plugins/jarvis/mcp.json" ]; then
	(
		cd "$root/manvi"
		export GOWORK="$scratch/go.work" CGO_ENABLED=0
		export PATH="$scratch/bin:$PATH"
		export MANVI_SMOKE_JARVIS_ROOT="$jarvis"
		echo "check-consumers: Jarvis live MCP runtime smoke test"
		go test -v -count=1 -run '^TestJarvisMCPRuntimeSmoke$' ./mcp
	)
else
	echo "NOT COVERED: this Jarvis ships no plugins/jarvis/mcp.json, so the live MCP smoke test did not run"
fi

# 1b. Live dynamic proxy runtime verification: start `jarvis serve --listen`,
# verify untrusted module refusal, then run `manvi serve --module` with the
# authorized SHA-256 fingerprint and invoke `jarvis.catalog.list`,
# `jarvis.doctor`, and `jarvis.inputs.get` (refused by AdmitAgent).
check_live_proxy() {
echo "check-consumers: live dynamic Jarvis proxy check"
mkdir -p "$scratch/sock"
chmod 700 "$scratch/sock"
(
	cd "$root/manvi"
	GOWORK="$scratch/go.work" CGO_ENABLED=0 go build -ldflags "-X main.stampedVersion=consumer-check" -o "$scratch/bin/manvi" ./cmd/manvi
)
jarvis_sock="$scratch/sock/jarvis.sock"
"$scratch/bin/jarvis" serve --listen "$jarvis_sock" --idle-exit 2m --root "$jarvis" >"$scratch/jarvis.stdout" 2>"$scratch/jarvis.stderr" &
jarvis_pid=$!

for _ in $(seq 1 100); do
	if [ -S "$jarvis_sock" ]; then
		break
	fi
	if ! kill -0 "$jarvis_pid" 2>/dev/null; then
		echo "check-consumers: jarvis serve --listen exited early:" >&2
		cat "$scratch/jarvis.stderr" >&2
		exit 1
	fi
	sleep 0.1
done
if [ ! -S "$jarvis_sock" ]; then
	echo "check-consumers: timed out waiting for $jarvis_sock" >&2
	cat "$scratch/jarvis.stderr" >&2
	exit 1
fi

decl_file="$scratch/jarvis-module.json"
cat >"$decl_file" <<EOF
{
  "name": "jarvis",
  "namespace": "jarvis",
  "socket": "$jarvis_sock"
}
EOF

# Confirm an untrusted declaration is refused and extract its SHA-256 fingerprint.
if MANVI_MCP_TRUST="" MANVI_MCP_TRUST_FILE="$scratch/empty-trust.json" \
	"$scratch/bin/manvi" serve --module "$decl_file" </dev/null >"$scratch/untrusted.out" 2>"$scratch/untrusted.err"; then
	echo "check-consumers: expected untrusted external module declaration to be refused" >&2
	exit 1
fi
module_fp=$(grep -Eo 'sha256:[0-9a-f]{64}' "$scratch/untrusted.err" | head -n 1 || true)
if [ -z "$module_fp" ]; then
	echo "check-consumers: failed to read SHA-256 fingerprint from refusal:" >&2
	cat "$scratch/untrusted.err" >&2
	exit 1
fi

# Run manvi serve with the authorized fingerprint and verify live RPC forwarding.
MANVI_MCP_TRUST="$module_fp" MANVI_MCP_TRUST_FILE="$scratch/empty-trust.json" \
	"$scratch/bin/manvi" serve --module "$decl_file" >"$scratch/manvi.out" 2>"$scratch/manvi.err" <<'EOF'
{"id":"1","op":"hello","params":{"protocol":1,"host":"check-consumers"}}
{"id":"2","op":"jarvis.catalog.list","params":{}}
{"id":"3","op":"jarvis.doctor","params":{}}
{"id":"4","op":"jarvis.inputs.get","params":{}}
EOF

python3 - "$scratch/manvi.out" <<'PY'
import json, sys

path = sys.argv[1]
by_id = {}
with open(path, "r", encoding="utf-8") as f:
    for line in f:
        line = line.strip()
        if not line:
            continue
        obj = json.loads(line)
        by_id[obj["id"]] = obj

r1 = by_id.get("1")
assert r1 and r1.get("ok"), f"hello failed: {r1}"
ops = r1.get("result", {}).get("ops", [])
assert "jarvis.catalog.list" in ops, f"hello missing jarvis.catalog.list: {ops}"
assert "jarvis.doctor" in ops, f"hello missing jarvis.doctor: {ops}"

r2 = by_id.get("2")
assert r2 and r2.get("ok") and "entries" in r2.get("result", {}), f"jarvis.catalog.list failed: {r2}"

r3 = by_id.get("3")
assert r3 and r3.get("ok") and r3.get("result", {}).get("job_id"), f"jarvis.doctor failed: {r3}"

r4 = by_id.get("4")
assert r4 and not r4.get("ok") and r4.get("error", {}).get("code") == "E_AGENT_REFUSED", f"jarvis.inputs.get not refused: {r4}"
print("check-consumers: dynamic proxy RPC verification OK (hello, jarvis.catalog.list, jarvis.doctor, jarvis.inputs.get refused)")
PY

kill "$jarvis_pid" 2>/dev/null || true
wait "$jarvis_pid" 2>/dev/null || true
jarvis_pid=""
}
jarvis_help=$("$scratch/bin/jarvis" serve -h 2>&1 || true)
case "$jarvis_help" in
*-idle-exit*) check_live_proxy ;;
*) echo "NOT COVERED: this Jarvis cannot serve on a socket (serve --listen), so the live proxy check did not run" ;;
esac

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
