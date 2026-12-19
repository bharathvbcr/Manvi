#!/usr/bin/env bash
# Study 1 wrapper: paired local-model multi-language DevMap lift study
# (--devmap-mode=off vs --devmap-mode=on) against the pinned 9-task manifest
# (goreleaser in Go, hono in TypeScript, pdm in Python).
#
# Guardrails enforced by construction:
#   - Zero paid API spend (--provider local only).
#   - OS containment always enabled (never passes --allow-uncontained).
#   - Single-resident GPU checks enabled (never passes --share-gpu).
#   - SHA-256 binary pinning verified on both arms.
#   - Paired statistical comparison via bench/compare.py --fail-on-noise-floor.
#   - Study 2 (verification-gate ablation) is NOT bundled here; keep it queued
#     as a separate follow-up study after Study 1 closes.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MANIFEST="${MANIFEST:-$REPO_ROOT/bench/manifests/devmap-discovery-multilang.json}"
RESULTS_DIR="${RESULTS_DIR:-$REPO_ROOT/bench/results}"
MODEL="${MODEL:-}"
RUNTIME="${RUNTIME:-auto}"
BASE_URL="${BASE_URL:-}"
LOCAL_SERVER_VERSION="${LOCAL_SERVER_VERSION:-}"
REPEAT="${REPEAT:-5}"
SEED="${SEED:-1000}"
MAX_STEPS="${MAX_STEPS:-20}"
NUM_CTX="${NUM_CTX:-}"
NUM_PREDICT="${NUM_PREDICT:-}"
CORE_TOOLS_ONLY="${CORE_TOOLS_ONLY:-0}"
TIMEOUT="${TIMEOUT:-5m}"
TAG="${TAG:-devmap-multilang-study-1}"
DEVMAP_BIN="${DEVMAP_BIN:-}"
DEVMAP_SHA256="${DEVMAP_SHA256:-}"
JSON_OUT="${JSON_OUT:-$RESULTS_DIR/${TAG}.comparison.json}"
MANVIBENCH_BIN="${MANVIBENCH_BIN:-}"

usage() {
  cat >&2 <<EOF
Usage:
  MODEL=<local-model-id> DEVMAP_BIN=/path/to/devmap [options...] $0

Environment variables:
  MODEL                 (required) Local model ID served by ollama, vllm, lm-studio, or llama-server
  DEVMAP_BIN            (required) Path to pinned devmap binary
  DEVMAP_SHA256         (optional) Expected 64-hex SHA-256 of DEVMAP_BIN (computed if unset)
  MANIFEST              TaskManifest path (default: $MANIFEST)
  RESULTS_DIR           Output results directory (default: $RESULTS_DIR)
  RUNTIME               Local runtime (default: auto)
  BASE_URL              Optional local server base URL override (e.g. http://127.0.0.1:8080/v1)
  LOCAL_SERVER_VERSION  Optional --local-server-version for servers without a version endpoint
  REPEAT                Repeats per task (default: 5)
  SEED                  Base RNG seed (default: 1000)
  MAX_STEPS             Max agent steps per episode (default: 20)
  TIMEOUT               Per-episode timeout (default: 5m)
  TAG                   Paired cell tag (default: devmap-multilang-study-1)
  JSON_OUT              compare.py JSON report output path (default: $JSON_OUT)
EOF
  exit 2
}

if [[ -z "$MODEL" || -z "$DEVMAP_BIN" ]]; then
  usage
fi

if [[ ! -f "$MANIFEST" ]]; then
  echo "error: manifest not found: $MANIFEST" >&2
  exit 1
fi

if [[ ! -x "$DEVMAP_BIN" ]]; then
  echo "error: DEVMAP_BIN is not an executable file: $DEVMAP_BIN" >&2
  exit 1
fi

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

ACTUAL_SHA="$(sha256_of "$DEVMAP_BIN")"
if [[ -n "$DEVMAP_SHA256" && "$ACTUAL_SHA" != "$DEVMAP_SHA256" ]]; then
  echo "error: DEVMAP_SHA256 mismatch: got $ACTUAL_SHA, want $DEVMAP_SHA256" >&2
  exit 1
fi
DEVMAP_SHA256="$ACTUAL_SHA"

if [[ -z "$MANVIBENCH_BIN" ]]; then
  MANVIBENCH_BIN="$(mktemp "${TMPDIR:-/tmp}/manvibench.XXXXXX")"
  trap 'rm -f "$MANVIBENCH_BIN"' EXIT
  echo "== Building manvibench =="
  go -C "$REPO_ROOT/manvi" build -o "$MANVIBENCH_BIN" ./cmd/manvibench
fi

COMMON_ARGS=(
  --bench-root "$REPO_ROOT/bench"
  --results-dir "$RESULTS_DIR"
  --provider local
  --runtime "$RUNTIME"
  --model "$MODEL"
  --manifest "$MANIFEST"
  --allow-network-clone
  --repeat "$REPEAT"
  --seed "$SEED"
  --max-steps "$MAX_STEPS"
  --timeout "$TIMEOUT"
  --tag "$TAG"
  --devmap-bin "$DEVMAP_BIN"
  --devmap-sha256 "$DEVMAP_SHA256"
)

if [[ -n "$BASE_URL" ]]; then
  COMMON_ARGS+=(--base-url "$BASE_URL")
fi
if [[ -n "$LOCAL_SERVER_VERSION" ]]; then
  COMMON_ARGS+=(--local-server-version "$LOCAL_SERVER_VERSION")
fi
if [[ -n "$NUM_CTX" ]]; then
  COMMON_ARGS+=(--num-ctx "$NUM_CTX")
fi
if [[ -n "$NUM_PREDICT" ]]; then
  COMMON_ARGS+=(--num-predict "$NUM_PREDICT")
fi
if [[ "$CORE_TOOLS_ONLY" == "1" ]]; then
  COMMON_ARGS+=(--core-tools-only)
fi

echo "== Study 1 Control Arm (--devmap-mode=off, repeat=$REPEAT, seed=$SEED) =="
env -u MANVI_MAP_BINARY "$MANVIBENCH_BIN" "${COMMON_ARGS[@]}" --config devmap-off --devmap-mode off

echo "== Study 1 Treatment Arm (--devmap-mode=on, repeat=$REPEAT, seed=$SEED, sha256=$DEVMAP_SHA256) =="
MANVI_MAP_BINARY="$DEVMAP_BIN" "$MANVIBENCH_BIN" "${COMMON_ARGS[@]}" --config devmap-on --devmap-mode on

echo "== Comparing paired cells with identical-repeat noise-floor gate =="
mkdir -p "$(dirname "$JSON_OUT")"
MH_RESULTS="$RESULTS_DIR" python3 "$REPO_ROOT/bench/compare.py" \
  --tag "$TAG" \
  --reference-config devmap-off \
  --fail-on-noise-floor \
  --json-out "$JSON_OUT"
