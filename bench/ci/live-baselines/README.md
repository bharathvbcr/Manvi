# Live `manvibench` CI Baselines

This directory holds committed, versioned `manvibench` baselines used by `.github/workflows/bench-live.yml` and `.github/workflows/release.yml` to gate release candidates against real hosted APIs and local GPU runtimes.

Historical paper tables in `bench/paper/stats-*.json` remain immutable and are never modified by live CI re-baselining.

## Committed Baselines

| File | Cell | Serving Side | Tasks | Repeats | Seed-paired |
|---|---|---|---|---|---|
| `hosted-anthropic.json` | `claude-sonnet-4-6\|manvi` | Anthropic API (`https://api.anthropic.com`) | 19/19 | 3 | Yes (`0..2`) |
| `local-ollama.json` | `qwen3.8:27b\|manvi` | Self-hosted Linux GPU (`ollama`, single-model residency) | 19/19 | 3 | Yes (`0..2`) |

## Required Provenance & Schema Invariants

Every baseline committed here must be produced by `manvibench` + `bench/compare.py --no-coverage-audit --json-out` and satisfy:

1. `provenance.<cell>.protocol.runner == "manvibench"`
2. All 19 tasks in `bench/tasks/` present in `per_task.<cell>`
3. Multi-repeat sweep (`n_repeats >= 3`) with non-zero `wall_s` and non-degenerate 95% confidence intervals
4. Complete `tool_call_telemetry` and `malformed_rate_per_call`, `fallback_rate_per_call`, `repair_rate_per_call` fields on every cell (enforced fail-closed by `compare.py --strict-gate`)
5. Zero unseeded rows (`unseeded` absent or empty) for local GPU cells, with pinned `--seed` values, OS containment (`containment: true`), and single-model residency (`share_gpu: false`)

## Updating Baselines

When upgrading a hosted model target or a local runtime/GPU image, re-baseline cleanly with auditable provenance by dispatching `.github/workflows/bench-live.yml` (`workflow_dispatch`) with `update_baseline: true`. The workflow runs the full 19-task multi-repeat sweep, stamps full protocol metadata (`env_gpu`, `env_ollama_version`, `seed`, `tool_call_telemetry`), and opens a pull request updating the affected file(s) in `bench/ci/live-baselines/`.
