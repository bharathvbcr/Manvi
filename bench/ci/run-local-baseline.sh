#!/usr/bin/env bash
# bench/ci/run-local-baseline.sh — run manvibench against a local model server
# (ollama, vllm, or lm-studio) with a pinned --seed and compare against a
# committed baseline via bench/compare.py --fail-on-regression (or write and
# validate a new baseline file).
#
# Examples:
#   # Gate a local Ollama model against a baseline:
#   ./bench/ci/run-local-baseline.sh \
#     --runtime ollama \
#     --model qwen3:8b \
#     --seed 0 \
#     --repeat 3 \
#     --baseline bench/ci/live-baselines/local-qwen3_8b.json
#
#   # Record and validate a fresh baseline on local vLLM or LM Studio hardware:
#   ./bench/ci/run-local-baseline.sh \
#     --runtime vllm \
#     --base-url http://127.0.0.1:8000/v1 \
#     --model Qwen/Qwen2.5-Coder-14B-Instruct \
#     --seed 0 \
#     --repeat 3 \
#     --write-baseline bench/ci/live-baselines/local-qwen2.5-coder-14b.json
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

RUNTIME="ollama"
MODEL=""
SEED="0"
REPEAT="3"
MAX_STEPS="40"
EPISODE_TIMEOUT="10m"
TASKS=""
BASE_URL=""
CONFIG_NAME="manvi"
TAG="local-baseline"
BASELINE=""
WRITE_BASELINE=""
JSON_OUT=""
ALLOW_DRIFT=0

# Calibrated default regression thresholds (override via flags).
MAX_DROP="0.10"
MAX_PROMPT_TOKENS_INC="0.25"
MAX_OUTPUT_TOKENS_INC="0.25"
MAX_WALL_S_INC="0.35"
MAX_WALL_S_ABS="5.0"
MAX_TOOL_ERRORS_INC="0.25"
MAX_MALFORMED_INC="0.05"
MAX_FALLBACK_INC="0.05"
MAX_REPAIR_INC="0.05"

usage() {
  cat <<'EOF'
Usage: bench/ci/run-local-baseline.sh --model MODEL [options]

Runs manvibench with --provider local against a local GPU server (ollama, vllm,
or lm-studio) with pinned --seed, then either gates against --baseline via
bench/compare.py --fail-on-regression or writes & validates --write-baseline.

Required:
  --model MODEL                   Local model ID served by the runtime

Options:
  --runtime RUNTIME               ollama | vllm | lm-studio (default: ollama)
  --seed N                        Base RNG seed; repeat r uses seed+r (default: 0)
  --repeat N                      Repeats per task (default: 3)
  --tasks CSV                     Optional comma-separated task subset (default: all 19)
  --max-steps N                   Per-episode step ceiling (default: 40)
  --timeout DURATION              Per-episode wall-clock timeout (default: 10m)
  --base-url URL                  Override local server base URL
  --config NAME                   Benchmark config name (default: manvi)
  --tag TAG                       Result directory tag (default: local-baseline)
  --baseline PATH                 Compare & fail closed against this baseline JSON
  --write-baseline PATH           Write & validate a new baseline JSON to PATH
  --json-out PATH                 Write compare.py report JSON to PATH
  --allow-drift                   Pass --allow-drift to compare.py
  --max-drop FLOAT                Pass-rate drop ceiling (default: 0.10)
  --max-prompt-tokens-increase F  Relative prompt_tokens ceiling (default: 0.25)
  --max-output-tokens-increase F  Relative output_tokens ceiling (default: 0.25)
  --max-wall-s-increase F         Relative wall_s ceiling (default: 0.35)
  --max-wall-s-abs F              Absolute wall_s floor in seconds (default: 5.0)
  --max-tool-errors-increase F    Absolute tool_errors ceiling (default: 0.25)
  --max-malformed-rate-increase F Malformed rate increase ceiling (default: 0.05)
  --max-fallback-rate-increase F  Fallback rate increase ceiling (default: 0.05)
  --max-repair-rate-increase F    Repair rate increase ceiling (default: 0.05)
  -h, --help                      Show this help text
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --runtime) RUNTIME="$2"; shift 2 ;;
    --model) MODEL="$2"; shift 2 ;;
    --seed) SEED="$2"; shift 2 ;;
    --repeat) REPEAT="$2"; shift 2 ;;
    --tasks) TASKS="$2"; shift 2 ;;
    --max-steps) MAX_STEPS="$2"; shift 2 ;;
    --timeout) EPISODE_TIMEOUT="$2"; shift 2 ;;
    --base-url) BASE_URL="$2"; shift 2 ;;
    --config) CONFIG_NAME="$2"; shift 2 ;;
    --tag) TAG="$2"; shift 2 ;;
    --baseline) BASELINE="$2"; shift 2 ;;
    --write-baseline) WRITE_BASELINE="$2"; shift 2 ;;
    --json-out) JSON_OUT="$2"; shift 2 ;;
    --allow-drift) ALLOW_DRIFT=1; shift ;;
    --max-drop) MAX_DROP="$2"; shift 2 ;;
    --max-prompt-tokens-increase) MAX_PROMPT_TOKENS_INC="$2"; shift 2 ;;
    --max-output-tokens-increase) MAX_OUTPUT_TOKENS_INC="$2"; shift 2 ;;
    --max-wall-s-increase) MAX_WALL_S_INC="$2"; shift 2 ;;
    --max-wall-s-abs) MAX_WALL_S_ABS="$2"; shift 2 ;;
    --max-tool-errors-increase) MAX_TOOL_ERRORS_INC="$2"; shift 2 ;;
    --max-malformed-rate-increase) MAX_MALFORMED_INC="$2"; shift 2 ;;
    --max-fallback-rate-increase) MAX_FALLBACK_INC="$2"; shift 2 ;;
    --max-repair-rate-increase) MAX_REPAIR_INC="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "$MODEL" ]]; then
  echo "ERROR: --model is required." >&2
  usage >&2
  exit 2
fi

case "$RUNTIME" in
  ollama|vllm|lm-studio) ;;
  *)
    echo "ERROR: --runtime must be one of ollama, vllm, lm-studio (got: $RUNTIME)" >&2
    exit 2
    ;;
esac

if [[ -z "$BASELINE" && -z "$WRITE_BASELINE" ]]; then
  echo "ERROR: specify either --baseline PATH (gate mode) or --write-baseline PATH (refresh mode)." >&2
  exit 2
fi

RUN_TMP="$(mktemp -d "${TMPDIR:-/tmp}/manvibench-local.XXXXXX")"
trap 'rm -rf "$RUN_TMP"' EXIT

MANVI_ARGS=(
  --bench-root "${REPO_ROOT}/bench"
  --results-dir "${RUN_TMP}/results"
  --work-dir "${RUN_TMP}/work"
  --provider local
  --runtime "${RUNTIME}"
  --model "${MODEL}"
  --config "${CONFIG_NAME}"
  --tag "${TAG}"
  --seed "${SEED}"
  --repeat "${REPEAT}"
  --max-steps "${MAX_STEPS}"
  --timeout "${EPISODE_TIMEOUT}"
)

if [[ -n "$TASKS" ]]; then
  MANVI_ARGS+=(--tasks "${TASKS}")
fi
if [[ -n "$BASE_URL" ]]; then
  MANVI_ARGS+=(--base-url "${BASE_URL}")
fi

echo "==> Running manvibench (--provider local --runtime ${RUNTIME} --model ${MODEL} --seed ${SEED} --repeat ${REPEAT})"
(cd "${REPO_ROOT}/manvi" && go run ./cmd/manvibench "${MANVI_ARGS[@]}")

if [[ -n "$WRITE_BASELINE" ]]; then
  mkdir -p "$(dirname "$WRITE_BASELINE")"
  MH_RESULTS="${RUN_TMP}/results" python3 "${REPO_ROOT}/bench/compare.py" \
    --tag "${TAG}" \
    --no-coverage-audit \
    --json-out "${WRITE_BASELINE}"
  python3 -c '
import json, sys
p = sys.argv[1]
doc = json.load(open(p))
for prov in (doc.get("provenance") or {}).values():
    proto = prov.get("protocol")
    if isinstance(proto, dict):
        proto["env_client_node"] = "redacted-host"
with open(p, "w") as f:
    json.dump(doc, f, indent=2)
    f.write("\n")
' "${WRITE_BASELINE}"
  if [[ -z "$TASKS" ]]; then
    python3 "${REPO_ROOT}/bench/ci/validate_live_baseline.py" "${WRITE_BASELINE}" --min-repeats "${REPEAT}"
  fi
  echo "==> Wrote baseline: ${WRITE_BASELINE}"
fi

if [[ -n "$BASELINE" ]]; then
  REPORT_OUT="${JSON_OUT:-${RUN_TMP}/local-gate-report.json}"
  COMPARE_ARGS=(
    --tag "${TAG}"
    --baseline "${BASELINE}"
    --max-drop "${MAX_DROP}"
    --max-prompt-tokens-increase "${MAX_PROMPT_TOKENS_INC}"
    --max-output-tokens-increase "${MAX_OUTPUT_TOKENS_INC}"
    --max-wall-s-increase "${MAX_WALL_S_INC}"
    --max-wall-s-abs "${MAX_WALL_S_ABS}"
    --max-tool-errors-increase "${MAX_TOOL_ERRORS_INC}"
    --max-malformed-rate-increase "${MAX_MALFORMED_INC}"
    --max-fallback-rate-increase "${MAX_FALLBACK_INC}"
    --max-repair-rate-increase "${MAX_REPAIR_INC}"
    --fail-on-regression
    --no-coverage-audit
    --json-out "${REPORT_OUT}"
  )
  if (( ALLOW_DRIFT == 1 )); then
    COMPARE_ARGS+=(--allow-drift)
  fi
  MH_RESULTS="${RUN_TMP}/results" python3 "${REPO_ROOT}/bench/compare.py" "${COMPARE_ARGS[@]}"
fi
