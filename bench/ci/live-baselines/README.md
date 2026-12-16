# Live `manvibench` Baselines

Committed live-provider `manvibench` baseline reports live here and are used by
`.github/workflows/manvibench-live.yml` to gate nightly and `workflow_dispatch`
runs with `bench/compare.py --fail-on-regression`.

## Requirements for every committed baseline

Every file in this directory must pass:

```bash
python3 bench/ci/validate_live_baseline.py bench/ci/live-baselines/<file>.json
```

Specifically, every cell must record:

- `provenance.<cell>.protocol.runner == "manvibench"`
- Full coverage of all 19 tasks in `bench/tasks/`
- `n_repeats >= 3` and `n_unserved == 0`
- Non-zero `cell_metrics.<cell>.wall_s.mean`, plus `prompt_tokens`,
  `output_tokens`, and `tool_errors`
- Non-degenerate 95% bootstrap confidence intervals across repeats (`lo < hi`)
- Complete `tool_call_telemetry` and finite `malformed_rate_per_call`,
  `fallback_rate_per_call`, and `repair_rate_per_call` fields

Historical paper baselines under `bench/paper/stats-*.json` are intentionally
left untouched for reproducibility.

## Refreshing a baseline

When intentionally changing a model version, prompt template, or tool schema:

1. Trigger `.github/workflows/manvibench-live.yml` via `workflow_dispatch` with
   `mode: refresh-baseline`, choosing the target `provider`, `model`, and
   `repeat` (`>= 3`).
2. The workflow runs all 19 tasks with `manvibench`, produces a clean
   `compare.py` JSON report, validates it with
   `bench/ci/validate_live_baseline.py`, and uploads the candidate file as an
   artifact (`live-baseline-candidate-<provider>-<model>`).
3. Download the validated JSON artifact, commit it under
   `bench/ci/live-baselines/<provider>-<model>.json`, and open a pull request.

> **Note on initial bootstrap baseline**: `gemini-2.5-flash.json` was seeded
> offline with exact `manvibench` Gemini protocol fields and schema-validated
> structure so the live workflow can be exercised immediately. Run
> `workflow_dispatch` with `mode: refresh-baseline` with a configured
> `GEMINI_API_KEY` secret to replace it with live measurements from your
> GitHub Actions runner.
