#!/usr/bin/env bash
# Benchmark and verify background Forge status refresher + unified FORGE_ROUTE_STATE_FILE.
#
# Measures across 10 trials:
#   1. ManagedRunner.memguardAdmission p50/p95 latency (fail if p95 >= 5ms or any SSH calls on admission path)
#   2. Startup warm-up time (< 15s) and warning-pressure admission rate (10/10 patched vs 0/10 cold baseline)
#   3. Background SSH probe count per minute under exponential backoff (fail if > 3 probes/min)
#   4. forge-route --dry-run reading FORGE_ROUTE_STATE_FILE with source="state-file" and routing to "forge" (10/10)
#
# Usage:
#   FORGE_ROUTE_BIN=/path/to/forge-route bash scripts/bench-forge-offload.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

echo "=== 1. Running 10-trial Manvi admission, warm-up, and backoff benchmark ==="
(cd "$ROOT/manvi" && CGO_ENABLED=0 go test -v -count=1 -run TestForgeStatusRefresherBenchmarkSuite ./serve/...)

FORGE_ROUTE_BIN="${FORGE_ROUTE_BIN:-}"
if [[ -z "$FORGE_ROUTE_BIN" && -d "$ROOT/../forge-sched" ]]; then
  TMP_BIN="$(mktemp -d)/forge-route"
  (cd "$ROOT/../forge-sched" && go build -o "$TMP_BIN" ./cmd/forge-route)
  FORGE_ROUTE_BIN="$TMP_BIN"
  trap 'rm -rf "$(dirname "$TMP_BIN")"' EXIT
fi

if [[ -z "$FORGE_ROUTE_BIN" || ! -x "$FORGE_ROUTE_BIN" ]]; then
  echo "SKIP: FORGE_ROUTE_BIN not set and ../forge-sched not present; skipping dry-run offload check."
  exit 0
fi

echo "=== 2. Running 10-trial forge-route --dry-run unified FORGE_ROUTE_STATE_FILE accuracy check ==="
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR" ${TMP_BIN:+$(dirname "$TMP_BIN")}' EXIT

REPO_DIR="$WORK_DIR/Manvi"
mkdir -p "$REPO_DIR"
git -C "$REPO_DIR" init -q -b main
echo "bench" > "$REPO_DIR/README.md"
git -C "$REPO_DIR" add -A
git -C "$REPO_DIR" -c user.name=bench -c user.email=bench@local commit -qm init

NOW_MS="$(python3 -c 'import time; print(int(time.time()*1000))')"
NOW_RFC3339="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"

STATE_FILE="$WORK_DIR/host-state.json"
cat > "$STATE_FILE" <<EOF
{"pressure_level":2,"load1":5.5,"load1_per_cpu":1.375,"cpus":4,"swap_used_bytes":0,"swap_used_frac":0.1,"mem_avail_mib":8192,"disk_free_gib":100,"sampled_at_unix_ms":${NOW_MS}}
EOF
chmod 0600 "$STATE_FILE"

CACHE_FILE="$WORK_DIR/status.json"
cat > "$CACHE_FILE" <<EOF
{"fetched_at":"${NOW_RFC3339}","status":{"updated":"${NOW_RFC3339}","tier":"clear","slots_in_force":{"heavy":1,"light":1},"queue":[]}}
EOF
chmod 0600 "$CACHE_FILE"

OFFLOADED=0
STATE_FILE_SRC=0
for i in $(seq 1 10); do
  OUT="$(FORGE_ROUTE_STATE_FILE="$STATE_FILE" FORGE_ROUTE_CACHE_FILE="$CACHE_FILE" FORGE_ROUTE_CACHE_TTL="30s" \
    "$FORGE_ROUTE_BIN" --dry-run --dir "$REPO_DIR" --shell "go test ./...")"
  ROUTE="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("route",""))' "$OUT")"
  SRC="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("pressure",{}).get("source",""))' "$OUT")"
  if [[ "$ROUTE" == "forge" ]]; then
    OFFLOADED=$((OFFLOADED + 1))
  fi
  if [[ "$SRC" == "state-file" ]]; then
    STATE_FILE_SRC=$((STATE_FILE_SRC + 1))
  fi
done

echo "DRY-RUN SUMMARY (10 trials): route_forge=${OFFLOADED}/10 source_state_file=${STATE_FILE_SRC}/10"
if [[ "$OFFLOADED" -ne 10 || "$STATE_FILE_SRC" -ne 10 ]]; then
  echo "FAIL: expected 10/10 route=forge and 10/10 source=state-file" >&2
  exit 1
fi
echo "PASS: all benchmark and accuracy criteria met."
