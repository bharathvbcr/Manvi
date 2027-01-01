#!/usr/bin/env bash
# Evaluate a manvibench results directory against a committed baseline using
# bench/compare.py in fail-closed stochastic gate mode (--gate-profile stochastic
# --max-starved-fraction 0.0 --fail-on-regression).
#
# Required environment:
#   RESULTS_DIR   Path containing manvibench result directories (passed as MH_RESULTS)
#   BENCH_TAG     Tag passed to compare.py --tag
#   BASELINE_PATH Path to committed baseline JSON (e.g. bench/baselines/gpu-live/ollama.json)
#   GATE_JSON_OUT Output path for compare.py JSON report
#
# Optional threshold environment (defaults are strict):
#   MAX_DROP                      default 0.05
#   MAX_PROMPT_TOKENS_INCREASE    default 0.15
#   MAX_OUTPUT_TOKENS_INCREASE    default 0.15
#   MAX_WALL_S_INCREASE           default 0.25
#   MAX_WALL_S_ABS                default 2.0
#   MAX_TOOL_ERRORS_INCREASE      default 0.05
#   MAX_MALFORMED_RATE_INCREASE   default 0.0
#   MAX_FALLBACK_RATE_INCREASE    default 0.0
#   MAX_REPAIR_RATE_INCREASE      default 0.0
#   REQUIRE_SEEDED                "1" to fail closed if report.unseeded is non-empty (default "0")
#
# Auditable break-glass override (ONLY for external provider outages causing n_unserved > 0):
#   BREAK_GLASS_UNSERVED_OVERRIDE "true" to request override (default "false")
#   BREAK_GLASS_REASON            Required non-empty justification when override is requested
#   BREAK_GLASS_AUDIT_OUT         Optional path to write auditable override JSON record
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"

: "${RESULTS_DIR:?RESULTS_DIR is required}"
: "${BENCH_TAG:?BENCH_TAG is required}"
: "${BASELINE_PATH:?BASELINE_PATH is required}"
: "${GATE_JSON_OUT:?GATE_JSON_OUT is required}"

max_drop="${MAX_DROP:-0.05}"
max_prompt_tokens="${MAX_PROMPT_TOKENS_INCREASE:-0.15}"
max_output_tokens="${MAX_OUTPUT_TOKENS_INCREASE:-0.15}"
max_wall_s="${MAX_WALL_S_INCREASE:-0.25}"
max_wall_s_abs="${MAX_WALL_S_ABS:-2.0}"
max_tool_errors="${MAX_TOOL_ERRORS_INCREASE:-0.05}"
max_malformed="${MAX_MALFORMED_RATE_INCREASE:-0.0}"
max_fallback="${MAX_FALLBACK_RATE_INCREASE:-0.0}"
max_repair="${MAX_REPAIR_RATE_INCREASE:-0.0}"
require_seeded="${REQUIRE_SEEDED:-0}"
break_glass="${BREAK_GLASS_UNSERVED_OVERRIDE:-false}"
break_glass_reason="${BREAK_GLASS_REASON:-}"
break_glass_audit_out="${BREAK_GLASS_AUDIT_OUT:-}"

if [[ ! -f "$BASELINE_PATH" ]]; then
  echo "release-bench-gate: baseline file not found: $BASELINE_PATH" >&2
  exit 1
fi

mkdir -p "$(dirname "$GATE_JSON_OUT")"

compare_status=0
MH_RESULTS="$RESULTS_DIR" python3 "$root/bench/compare.py" \
  --tag "$BENCH_TAG" \
  --baseline "$BASELINE_PATH" \
  --max-drop "$max_drop" \
  --max-prompt-tokens-increase "$max_prompt_tokens" \
  --max-output-tokens-increase "$max_output_tokens" \
  --max-wall-s-increase "$max_wall_s" \
  --max-wall-s-abs "$max_wall_s_abs" \
  --max-tool-errors-increase "$max_tool_errors" \
  --max-malformed-rate-increase "$max_malformed" \
  --max-fallback-rate-increase "$max_fallback" \
  --max-repair-rate-increase "$max_repair" \
  --gate-profile stochastic \
  --max-starved-fraction 0.0 \
  --fail-on-regression \
  --no-coverage-audit \
  --json-out "$GATE_JSON_OUT" || compare_status=$?

# Enforce zero unseeded rows for local GPU cells even if compare.py passed.
if [[ "$require_seeded" == "1" && -s "$GATE_JSON_OUT" ]]; then
  python3 - "$GATE_JSON_OUT" <<'EOF'
import json, sys
doc = json.load(open(sys.argv[1]))
unseeded = doc.get("unseeded") or []
if unseeded:
    print("release-bench-gate: local GPU cell contains unseeded rows (seed pairing required):", file=sys.stderr)
    for line in unseeded:
        print(f"  - {line}", file=sys.stderr)
    sys.exit(1)
EOF
fi

if (( compare_status == 0 )); then
  exit 0
fi

# Exit code 2 is a cell-assembly conflict or invalid input; never overrideable.
if (( compare_status != 1 )) || [[ ! -s "$GATE_JSON_OUT" ]]; then
  echo "release-bench-gate: compare.py failed with exit ${compare_status}" >&2
  exit "$compare_status"
fi

# Check whether an auditable break-glass override was explicitly requested for
# an external provider outage (unserved_episodes ONLY).
if [[ "$break_glass" != "true" ]]; then
  echo "release-bench-gate: blocking release publication (compare.py exit 1)" >&2
  exit 1
fi

trimmed_reason="$(printf '%s' "$break_glass_reason" | tr -d '[:space:]')"
if [[ -z "$trimmed_reason" ]]; then
  echo "release-bench-gate: BREAK_GLASS_UNSERVED_OVERRIDE=true requires a non-empty BREAK_GLASS_REASON" >&2
  exit 1
fi

python3 - "$GATE_JSON_OUT" "$break_glass_reason" "$break_glass_audit_out" <<'EOF'
import datetime, json, os, sys

gate_path, reason, audit_out = sys.argv[1], sys.argv[2], sys.argv[3]
doc = json.load(open(gate_path))
gate = doc.get("regression_gate") or {}
reasons = list(gate.get("failure_reasons") or [])

# Break-glass may ONLY waive unserved_episodes from an external provider outage.
# Any pass-rate, metric, decoding-rate, protocol-drift, or missing-baseline
# failure MUST still block release publication (including co-occurring
# regressions on an unserved cell).
if reasons != ["unserved_episodes"]:
    print(
        f"release-bench-gate: break-glass override refused — only 'unserved_episodes' "
        f"may be waived, but failure_reasons={reasons}",
        file=sys.stderr,
    )
    sys.exit(1)

co_regressed = [
    k for k, c in (gate.get("cells") or {}).items()
    if isinstance(c, dict) and (
        c.get("regressed") or c.get("pass_rate_regressed") or c.get("decoding_regressed")
    )
]
if co_regressed:
    print(
        f"release-bench-gate: break-glass override refused — co-occurring regression "
        f"detected on cell(s): {', '.join(co_regressed)}",
        file=sys.stderr,
    )
    sys.exit(1)

unserved_cells = gate.get("unserved_cells") or {}
audit = {
    "override": "break_glass_unserved_episodes",
    "timestamp_utc": datetime.datetime.now(datetime.timezone.utc).isoformat(),
    "actor": os.environ.get("GITHUB_ACTOR", "local"),
    "commit": os.environ.get("GITHUB_SHA", ""),
    "run_id": os.environ.get("GITHUB_RUN_ID", ""),
    "bench_tag": os.environ.get("BENCH_TAG", ""),
    "baseline": os.environ.get("BASELINE_PATH", ""),
    "unserved_cells": unserved_cells,
    "reason": reason.strip(),
}
if audit_out:
    os.makedirs(os.path.dirname(os.path.abspath(audit_out)), exist_ok=True)
    with open(audit_out, "w") as f:
        json.dump(audit, f, indent=2)
        f.write("\n")

print(
    f"release-bench-gate: WARNING — auditable break-glass override applied for "
    f"unserved_episodes ({unserved_cells}); reason: {reason.strip()}",
    file=sys.stderr,
)
EOF
