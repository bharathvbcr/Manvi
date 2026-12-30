#!/usr/bin/env bash
# Driver for self-hosted GPU cross-runtime and opt-in paid benchmark sweeps.
# Invoked by .github/workflows/bench-gpu.yml and exercised by
# scripts/bench-gpu-workflow.test.mjs against mock local HTTP endpoints.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

PROVIDER="local"
RUNTIME=""
MODEL=""
BASE_URL=""
LOCAL_SERVER_VERSION=""
REPEAT=5
SEED=0
HARNESSES="manvi,aider"
SCHEDULE="rotate"
TASKS=""
BASELINE=""
ARTIFACT_DIR=""
TAG=""
MAX_STEPS=40
TIMEOUT="10m"
MANVIBENCH_BIN=""
CAPTURE_BASELINE=0
ALLOW_PAID_SPEND=0
ALLOW_SHORT_DRY_RUN=0
ALLOW_UNCONTAINED=0
NO_COVERAGE_AUDIT=0

# Multi-metric regression thresholds matching bench/baselines/gpu-live/manifest.json.
MAX_DROP="0.05"
MAX_PROMPT_TOKENS_INC="0.15"
MAX_OUTPUT_TOKENS_INC="0.15"
MAX_WALL_S_INC="0.35"
MAX_WALL_S_ABS="5.0"
MAX_TOOL_ERRORS_INC="0.10"
MAX_MALFORMED_RATE_INC="0.02"
MAX_FALLBACK_RATE_INC="0.02"
MAX_REPAIR_RATE_INC="0.02"

usage() {
  cat >&2 <<'EOF'
usage: scripts/bench-gpu-run.sh [options]
  --provider local|anthropic|gemini|xai   (default: local)
  --runtime ollama|vllm|lm-studio         (required when --provider local)
  --model <pinned-model-tag>              (required)
  --base-url <url>                        (optional local server override)
  --local-server-version <ver>            (optional operator version attestation)
  --repeat <N>                            (default: 5; must be >= 5 unless --allow-short-dry-run)
  --seed <N>                              (default: 0)
  --harnesses <csv>                       (default: manvi,aider; local peers: aider,pi,opencode,openhands,swe-agent)
  --schedule rotate|shuffle               (default: rotate)
  --tasks <csv>                           (default: all 19 tasks)
  --baseline <path>                       (default: bench/baselines/gpu-live/<runtime>.json or hosted-live/<provider>.json)
  --artifact-dir <dir>                    (required; emits gate.json and scrubbed transcripts/)
  --tag <tag>                             (optional run tag)
  --max-steps <N>                         (default: 40)
  --timeout <dur>                         (default: 10m)
  --manvibench-bin <path>                 (optional prebuilt manvibench binary)
  --capture-baseline                      (capture candidate baseline JSON instead of gating)
  --allow-paid-spend                      (explicit opt-in required for paid providers/harnesses)
  --allow-short-dry-run                   (test-only: allow --repeat < 5)
  --allow-uncontained                     (test-only: opt out of OS containment; never set in CI)
  --no-coverage-audit                     (skip Monte-Carlo coverage audit in compare.py)
EOF
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --provider) PROVIDER="${2:-}"; shift 2 ;;
    --runtime) RUNTIME="${2:-}"; shift 2 ;;
    --model) MODEL="${2:-}"; shift 2 ;;
    --base-url) BASE_URL="${2:-}"; shift 2 ;;
    --local-server-version) LOCAL_SERVER_VERSION="${2:-}"; shift 2 ;;
    --repeat) REPEAT="${2:-}"; shift 2 ;;
    --seed) SEED="${2:-}"; shift 2 ;;
    --harnesses) HARNESSES="${2:-}"; shift 2 ;;
    --schedule) SCHEDULE="${2:-}"; shift 2 ;;
    --tasks) TASKS="${2:-}"; shift 2 ;;
    --baseline) BASELINE="${2:-}"; shift 2 ;;
    --artifact-dir) ARTIFACT_DIR="${2:-}"; shift 2 ;;
    --tag) TAG="${2:-}"; shift 2 ;;
    --max-steps) MAX_STEPS="${2:-}"; shift 2 ;;
    --timeout) TIMEOUT="${2:-}"; shift 2 ;;
    --manvibench-bin) MANVIBENCH_BIN="${2:-}"; shift 2 ;;
    --capture-baseline) CAPTURE_BASELINE=1; shift ;;
    --allow-paid-spend) ALLOW_PAID_SPEND=1; shift ;;
    --allow-short-dry-run) ALLOW_SHORT_DRY_RUN=1; shift ;;
    --allow-uncontained) ALLOW_UNCONTAINED=1; shift ;;
    --no-coverage-audit) NO_COVERAGE_AUDIT=1; shift ;;
    --share-gpu)
      echo "bench-gpu-run: refusing --share-gpu: single-model GPU residency is mandatory" >&2
      exit 2
      ;;
    -h|--help) usage ;;
    *)
      echo "bench-gpu-run: unknown option: $1" >&2
      usage
      ;;
  esac
done

[[ -n "$MODEL" ]] || { echo "bench-gpu-run: --model is required" >&2; exit 2; }
[[ -n "$ARTIFACT_DIR" ]] || { echo "bench-gpu-run: --artifact-dir is required" >&2; exit 2; }

if ! [[ "$REPEAT" =~ ^[0-9]+$ ]] || (( REPEAT < 1 )); then
  echo "bench-gpu-run: --repeat must be a positive integer, got '$REPEAT'" >&2
  exit 2
fi
if (( ALLOW_SHORT_DRY_RUN == 0 )) && (( REPEAT < 5 )); then
  echo "bench-gpu-run: --repeat must be >= 5 for non-degenerate bootstrap CIs (got $REPEAT)" >&2
  exit 2
fi

if ! [[ "$SEED" =~ ^-?[0-9]+$ ]]; then
  echo "bench-gpu-run: --seed must be an integer, got '$SEED'" >&2
  exit 2
fi

# Validate harnesses: all five locally runnable peers (aider, pi, opencode,
# openhands, swe-agent) are capability-probed by manvibench; paid competitor
# arms (claude, codex) require --allow-paid-spend.
IFS=',' read -r -a harness_list <<< "$HARNESSES"
for raw_h in "${harness_list[@]}"; do
  h="$(printf '%s' "$raw_h" | tr -d '[:space:]')"
  case "$h" in
    manvi|manvi-cli|aider|pi|opencode|openhands|swe-agent) ;;
    claude|codex)
      if (( ALLOW_PAID_SPEND == 0 )); then
        echo "bench-gpu-run: refusing paid competitor harness '$h' without explicit --allow-paid-spend" >&2
        exit 2
      fi
      ;;
    *)
      echo "bench-gpu-run: unsupported harness '$h'" >&2
      exit 2
      ;;
  esac
done

# Validate provider & paid spend guardrails.
case "$PROVIDER" in
  local)
    case "$RUNTIME" in
      ollama|vllm|lm-studio) ;;
      *)
        echo "bench-gpu-run: --runtime must be ollama, vllm, or lm-studio for --provider local (got '$RUNTIME')" >&2
        exit 2
        ;;
    esac
    if [[ -z "$BASELINE" ]]; then
      BASELINE="$ROOT_DIR/bench/baselines/gpu-live/${RUNTIME}.json"
    fi
    if [[ -z "$TAG" ]]; then
      TAG="gpu-${RUNTIME}"
    fi
    ;;
  anthropic|gemini|xai)
    if (( ALLOW_PAID_SPEND == 0 )); then
      echo "bench-gpu-run: refusing paid provider '$PROVIDER' without explicit --allow-paid-spend" >&2
      exit 2
    fi
    case "$PROVIDER" in
      anthropic)
        [[ -n "${ANTHROPIC_API_KEY:-}" ]] || { echo "bench-gpu-run: ANTHROPIC_API_KEY is required for --provider anthropic" >&2; exit 2; }
        ;;
      gemini)
        [[ -n "${GEMINI_API_KEY:-}" ]] || { echo "bench-gpu-run: GEMINI_API_KEY is required for --provider gemini" >&2; exit 2; }
        ;;
      xai)
        [[ -n "${XAI_API_KEY:-}" ]] || { echo "bench-gpu-run: XAI_API_KEY is required for --provider xai" >&2; exit 2; }
        ;;
    esac
    if [[ -z "$BASELINE" ]]; then
      BASELINE="$ROOT_DIR/bench/baselines/hosted-live/${PROVIDER}.json"
    fi
    if [[ -z "$TAG" ]]; then
      TAG="paid-${PROVIDER}"
    fi
    ;;
  *)
    echo "bench-gpu-run: unsupported --provider '$PROVIDER' (expected local, anthropic, gemini, or xai)" >&2
    exit 2
    ;;
esac

if (( CAPTURE_BASELINE == 0 )); then
  if [[ ! -f "$BASELINE" ]]; then
    echo "bench-gpu-run: FAIL-CLOSED: baseline file not found: $BASELINE (capture initial baselines with --capture-baseline first)" >&2
    exit 1
  fi
fi

mkdir -p "$ARTIFACT_DIR/transcripts"
WORK_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/manvibench-gpu.XXXXXX")"
trap 'rm -rf "$WORK_ROOT"' EXIT

RESULTS_DIR="$WORK_ROOT/results"
SANDBOX_WORK_DIR="$WORK_ROOT/work"
mkdir -p "$RESULTS_DIR" "$SANDBOX_WORK_DIR"

cmd_args=(
  --bench-root "$ROOT_DIR/bench"
  --results-dir "$RESULTS_DIR"
  --work-dir "$SANDBOX_WORK_DIR"
  --provider "$PROVIDER"
  --model "$MODEL"
  --config manvi
  --tag "$TAG"
  --repeat "$REPEAT"
  --harnesses "$HARNESSES"
  --schedule "$SCHEDULE"
  --max-steps "$MAX_STEPS"
  --timeout "$TIMEOUT"
  --transcripts
)

if [[ "$PROVIDER" == "local" ]]; then
  cmd_args+=(--runtime "$RUNTIME" --seed "$SEED")
fi
if [[ -n "$BASE_URL" ]]; then
  cmd_args+=(--base-url "$BASE_URL")
fi
if [[ -n "$LOCAL_SERVER_VERSION" ]]; then
  cmd_args+=(--local-server-version "$LOCAL_SERVER_VERSION")
fi
if [[ -n "$TASKS" ]]; then
  cmd_args+=(--tasks "$TASKS")
fi
if (( ALLOW_UNCONTAINED == 1 )); then
  cmd_args+=(--allow-uncontained)
fi

run_status=0
if [[ -n "$MANVIBENCH_BIN" ]]; then
  "$MANVIBENCH_BIN" "${cmd_args[@]}" || run_status=$?
else
  (cd "$ROOT_DIR/manvi" && go run ./cmd/manvibench "${cmd_args[@]}") || run_status=$?
fi

# Always collect any scrubbed transcripts produced so artifacts are uploaded even on failure.
shopt -s nullglob
for cell_dir in "$RESULTS_DIR"/*; do
  if [[ -d "$cell_dir/transcripts" ]]; then
    cell_name="$(basename "$cell_dir")"
    mkdir -p "$ARTIFACT_DIR/transcripts/$cell_name"
    cp -R "$cell_dir/transcripts/." "$ARTIFACT_DIR/transcripts/$cell_name/"
  fi
done
shopt -u nullglob

if (( run_status != 0 )); then
  echo "bench-gpu-run: manvibench sweep failed (exit ${run_status})" >&2
  exit "$run_status"
fi

HEAD_TO_HEAD_JSON="$ARTIFACT_DIR/head-to-head.json"
GATE_JSON="$ARTIFACT_DIR/gate.json"

h2h_args=(
  --tag "$TAG"
  --reference-config manvi
  --json-out "$HEAD_TO_HEAD_JSON"
)
if (( NO_COVERAGE_AUDIT == 1 )); then
  h2h_args+=(--no-coverage-audit)
elif (( ALLOW_SHORT_DRY_RUN == 1 )); then
  h2h_args+=(--coverage-trials 200)
fi

h2h_status=0
MH_RESULTS="$RESULTS_DIR" python3 "$ROOT_DIR/bench/compare.py" "${h2h_args[@]}" || h2h_status=$?
if (( h2h_status != 0 )); then
  echo "bench-gpu-run: compare.py head-to-head report failed (exit ${h2h_status})" >&2
  exit "$h2h_status"
fi

# Always fail closed if ANY arm (Manvi or comparator) recorded unserved or
# starved episodes, including Go manvibench episodes that died on turn 0 with
# loop_error / error:* and zero output tokens because the server refused/failed.
python3 - "$HEAD_TO_HEAD_JSON" "$RESULTS_DIR" <<'PY'
import glob, json, os, sys
doc = json.load(open(sys.argv[1]))
results_dir = sys.argv[2]
unserved = doc.get("unserved_cells") or {}
bad = {k: v for k, v in unserved.items() if v}
if bad:
    print(f"bench-gpu-run: FAIL-CLOSED: unserved episodes detected: {bad}", file=sys.stderr)
    raise SystemExit(1)
for k, c in (doc.get("cells") or {}).items():
    if (c.get("n_unserved") or 0) > 0:
        print(f"bench-gpu-run: FAIL-CLOSED: cell {k} has n_unserved={c['n_unserved']}", file=sys.stderr)
        raise SystemExit(1)
    if (c.get("n_starved") or 0) > 0:
        print(f"bench-gpu-run: FAIL-CLOSED: cell {k} has n_starved={c['n_starved']}", file=sys.stderr)
        raise SystemExit(1)
unserved_zero_turn = []
for sp in sorted(glob.glob(os.path.join(results_dir, "*", "summary.json"))):
    cell_name = os.path.basename(os.path.dirname(sp))
    sdoc = json.load(open(sp))
    for row in sdoc.get("rows") or []:
        stop = str(row.get("stop_reason") or "")
        steps = row.get("steps") or 0
        out_tok = row.get("output_tokens") or 0
        if (stop == "loop_error" or stop.startswith("error:") or stop.startswith("runner_error:")) and steps == 0 and out_tok == 0:
            unserved_zero_turn.append(f"{cell_name}/{row.get('task')}.rep{row.get('rep')} ({stop})")
if unserved_zero_turn:
    print(
        f"bench-gpu-run: FAIL-CLOSED: {len(unserved_zero_turn)} unserved episode(s) failed before turn 1: "
        + ", ".join(unserved_zero_turn[:5]),
        file=sys.stderr,
    )
    raise SystemExit(1)
PY

# Enforce the multi-metric regression gate (pass rate, prompt/output tokens,
# wall_s, tool_errors) across Manvi AND all external peers that emit complete
# core telemetry (via the local accounting proxy or structured CLI output).
# Manvi cells are never excluded; external peers lacking complete telemetry
# (or absent from the baseline) are excluded rather than fabricating zeros.
peer_excludes=()
all_included_have_decoding_telemetry=1
while IFS= read -r line; do
  case "$line" in
    EXCLUDE:*)
      peer_excludes+=(--exclude "${line#EXCLUDE:}")
      ;;
    NO_DECODING_TELEMETRY)
      all_included_have_decoding_telemetry=0
      ;;
  esac
done < <(python3 - "$RESULTS_DIR" "$TAG" "$BASELINE" "$CAPTURE_BASELINE" <<'PY'
import glob, json, os, sys

results_dir, tag, baseline_path, capture_flag = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4] == "1"
baseline_cells = None
if not capture_flag and baseline_path and os.path.isfile(baseline_path):
    try:
        baseline_cells = set((json.load(open(baseline_path)).get("cells") or {}).keys())
    except Exception:
        baseline_cells = None

def is_finite_num(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool)

def row_has_core_telemetry(row):
    return all(is_finite_num(row.get(k)) for k in ("prompt_tokens", "output_tokens", "tool_calls", "tool_errors"))

def row_has_decoding_telemetry(row):
    return isinstance(row.get("tool_call_telemetry"), dict)

any_included_missing_decoding = False
for sp in sorted(glob.glob(os.path.join(results_dir, "*", "summary.json"))):
    cell_dir = os.path.basename(os.path.dirname(sp))
    if tag and not cell_dir.endswith("__" + tag):
        continue
    sdoc = json.load(open(sp))
    cfg = sdoc.get("config") or {}
    harness = str(cfg.get("harness") or cfg.get("name") or "").strip().lower()
    rows = sdoc.get("rows") or []
    is_manvi = harness in ("manvi", "manvi-cli")
    if not is_manvi:
        has_complete = bool(rows) and all(row_has_core_telemetry(r) for r in rows)
        if not has_complete:
            print(f"EXCLUDE:{cell_dir}")
            continue
        model = str(sdoc.get("model") or "")
        cfg_name = str(cfg.get("name") or harness)
        cell_key = f"{model}|{cfg_name}"
        if baseline_cells is not None and cell_key not in baseline_cells:
            print(f"EXCLUDE:{cell_dir}")
            continue
    if not rows or not all(row_has_decoding_telemetry(r) for r in rows):
        any_included_missing_decoding = True

if any_included_missing_decoding:
    print("NO_DECODING_TELEMETRY")
PY
)

compare_args=(
  --tag "$TAG"
  --reference-config manvi
  ${peer_excludes[@]+"${peer_excludes[@]}"}
  --json-out "$GATE_JSON"
)
if [[ "$PROVIDER" != "local" ]]; then
  compare_args+=(
    --exclude __claude__
    --exclude __codex__
  )
fi
if (( NO_COVERAGE_AUDIT == 1 )); then
  compare_args+=(--no-coverage-audit)
elif (( ALLOW_SHORT_DRY_RUN == 1 )); then
  compare_args+=(--coverage-trials 200)
fi

if (( CAPTURE_BASELINE == 1 )); then
  cap_status=0
  MH_RESULTS="$RESULTS_DIR" python3 "$ROOT_DIR/bench/compare.py" "${compare_args[@]}" || cap_status=$?
  if (( cap_status != 0 )); then
    echo "bench-gpu-run: compare.py baseline capture failed (exit ${cap_status})" >&2
    exit "$cap_status"
  fi
  python3 - "$GATE_JSON" "$MAX_DROP" "$ALLOW_SHORT_DRY_RUN" <<'PY'
import json, math, sys

gate_path = sys.argv[1]
max_drop = float(sys.argv[2])
short_dry_run = sys.argv[3] == "1"
doc = json.load(open(gate_path, encoding="utf-8"))
cells = doc.get("cells") or {}
errors = []

if not cells:
    errors.append("no Manvi cells present in candidate baseline")

for k, c in sorted(cells.items()):
    if (c.get("n_unserved") or 0) > 0:
        errors.append(f"cell {k} has n_unserved={c['n_unserved']}")
    if (c.get("n_starved") or 0) > 0:
        errors.append(f"cell {k} has n_starved={c['n_starved']}")
    if not short_dry_run:
        mean = c.get("mean")
        if not isinstance(mean, (int, float)) or isinstance(mean, bool) or not math.isfinite(mean):
            errors.append(f"cell {k} has non-finite mean={mean!r}")
        elif mean <= max_drop + 1e-12:
            errors.append(
                f"cell {k} has unmeasurable pass-rate headroom (mean={mean:.4f} <= max_drop={max_drop:.4f})"
            )

if not short_dry_run:
    degen = doc.get("degenerate_intervals") or {}
    if degen:
        errors.append(f"degenerate_intervals is non-empty: {sorted(degen.keys())}")
    cov = doc.get("coverage") or {}
    if cov.get("skipped") is True:
        errors.append(f"coverage.skipped is true ({cov.get('reason') or 'unknown reason'})")

if errors:
    print("bench-gpu-run: FAIL-CLOSED: candidate baseline rejected:", file=sys.stderr)
    for err in errors:
        print(f"  - {err}", file=sys.stderr)
    raise SystemExit(1)
PY
  cp "$GATE_JSON" "$ARTIFACT_DIR/baseline-candidate.json"
  echo "bench-gpu-run: wrote candidate baseline to $ARTIFACT_DIR/baseline-candidate.json"
  exit 0
fi

if [[ -n "$BASELINE" && -f "$BASELINE" ]]; then
  compare_args+=(
    --baseline "$BASELINE"
    --max-drop "$MAX_DROP"
    --max-prompt-tokens-increase "$MAX_PROMPT_TOKENS_INC"
    --max-output-tokens-increase "$MAX_OUTPUT_TOKENS_INC"
    --max-wall-s-increase "$MAX_WALL_S_INC"
    --max-wall-s-abs "$MAX_WALL_S_ABS"
    --max-tool-errors-increase "$MAX_TOOL_ERRORS_INC"
    --max-starved-fraction 0.0
    --fail-on-regression
  )
  if (( all_included_have_decoding_telemetry == 1 )); then
    compare_args+=(
      --max-malformed-rate-increase "$MAX_MALFORMED_RATE_INC"
      --max-fallback-rate-increase "$MAX_FALLBACK_RATE_INC"
      --max-repair-rate-increase "$MAX_REPAIR_RATE_INC"
    )
  fi
  if (( ALLOW_SHORT_DRY_RUN == 1 )); then
    compare_args+=(--gate-profile replay)
  else
    compare_args+=(--gate-profile stochastic)
  fi
fi

compare_status=0
MH_RESULTS="$RESULTS_DIR" python3 "$ROOT_DIR/bench/compare.py" "${compare_args[@]}" || compare_status=$?

if (( compare_status != 0 )); then
  echo "bench-gpu-run: compare.py regression/serving gate failed (exit ${compare_status})" >&2
  exit "$compare_status"
fi

# Enforce white-box tool-call decoding rates (malformed/fallback/repair) on
# Manvi cells without weakening fail-closed telemetry rules in bench/mh/gate.py.
if [[ -n "$BASELINE" && -f "$BASELINE" ]]; then
  decoding_args=(
    --tag "$TAG"
    --reference-config manvi
    --exclude __aider__
    --exclude __claude__
    --exclude __codex__
    --exclude __pi__
    --exclude __opencode__
    --exclude __openhands__
    --exclude __swe-agent__
    --allow-dropped-cells
    --baseline "$BASELINE"
    --max-drop "$MAX_DROP"
    --max-malformed-rate-increase "$MAX_MALFORMED_RATE_INC"
    --max-fallback-rate-increase "$MAX_FALLBACK_RATE_INC"
    --max-repair-rate-increase "$MAX_REPAIR_RATE_INC"
    --fail-on-regression
    --json-out "$ARTIFACT_DIR/manvi-decoding-gate.json"
  )
  if (( NO_COVERAGE_AUDIT == 1 )); then
    decoding_args+=(--no-coverage-audit)
  fi
  if (( ALLOW_SHORT_DRY_RUN == 1 )); then
    decoding_args+=(--gate-profile replay)
  fi
  decoding_status=0
  MH_RESULTS="$RESULTS_DIR" python3 "$ROOT_DIR/bench/compare.py" "${decoding_args[@]}" || decoding_status=$?
  if (( decoding_status != 0 )); then
    echo "bench-gpu-run: compare.py white-box decoding gate failed (exit ${decoding_status})" >&2
    exit "$decoding_status"
  fi
fi
