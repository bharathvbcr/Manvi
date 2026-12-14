#!/usr/bin/env bash
#
# bench/live/run.sh — thin compatibility wrapper around bench/live/run_live.py.
#
# Credentials are resolved by run_live.py from GEMINI_API_KEY / GOOGLE_API_KEY
# in the shell environment or .env.local at the repository root (shell wins).
#
# Options, as environment variables:
#   MODEL              model to drive                (default gemini-3.7-flash)
#   FANOUT             max concurrent children       (default 6)
#   MAX_STEPS          step ceiling per turn         (default 60)
#   OUT                output directory              (default bench/results/live-gemini)
#   REPEAT             repeats per scenario          (default 3)
#   BUDGET_USD         USD spend ceiling             (default 5.0)
#   UPSTREAM           upstream Gemini base host     (default https://generativelanguage.googleapis.com)
#   ENV_FILE           credential file path          (default .env.local)
#   NO_PROXY_CAPTURE=1 talk to Google directly, record nothing
#
# Any extra arguments are forwarded directly to `run_live.py run`.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

args=(
  --model "${MODEL:-gemini-3.7-flash}"
  --fanout "${FANOUT:-6}"
  --max-steps "${MAX_STEPS:-60}"
  --out "${OUT:-$REPO_ROOT/bench/results/live-gemini}"
)

if [ -n "${REPEAT:-}" ]; then
  args+=(--repeat "$REPEAT")
fi
if [ -n "${BUDGET_USD:-}" ]; then
  args+=(--budget-usd "$BUDGET_USD")
fi
if [ -n "${UPSTREAM:-}" ]; then
  args+=(--upstream "$UPSTREAM")
fi
if [ -n "${ENV_FILE:-}" ]; then
  args+=(--env-file "$ENV_FILE")
fi
if [ "${NO_PROXY_CAPTURE:-0}" = "1" ]; then
  args+=(--no-proxy-capture)
fi

exec python3 "$SCRIPT_DIR/run_live.py" run "${args[@]}" "$@"
