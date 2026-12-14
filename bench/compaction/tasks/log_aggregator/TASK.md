# Task: Fix service log aggregation (`aggregator.py`)

1. Run `python3 inspect_logs.py` to inspect the full multi-service log dump and current aggregation discrepancies.
2. Read `aggregator.py` and `test_basic.py`.
3. Fix `aggregate_logs(lines)` in `aggregator.py` so that:
   - Lines with the same `request_id` are deduplicated by keeping the **last** occurrence (final retry outcome) in log order.
   - `p95_ms` is computed using the nearest-rank definition: for `n` sorted latencies `xs`, `xs[math.ceil(0.95 * n) - 1]`.
   - Malformed or blank lines are skipped safely.
4. Run `python3 test_basic.py` to verify your fix passes.
