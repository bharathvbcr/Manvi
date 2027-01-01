# Retired: `bench/ci/live-baselines/`

This directory and `.github/workflows/bench-live.yml` have been retired.

Live benchmark regression gating is consolidated into `.github/workflows/bench-gpu.yml`, which gates against real measured baselines stored in:

- `bench/baselines/gpu-live/` — self-hosted Linux GPU baselines (`ollama`, `vllm`, `lm-studio`)
- `bench/baselines/hosted-live/` — owner-approved hosted provider baselines (`anthropic`, `gemini`, `xai`)

## Provenance Policy

- Synthetic or fabricated baselines are prohibited and have been removed from this directory.
- Missing baselines under `bench/baselines/gpu-live/` and `bench/baselines/hosted-live/` fail closed until captured from real runs via `.github/workflows/bench-gpu.yml` (`capture_baseline=true`) and validated with `bench/capture_baselines.py`.
- Historical paper tables in `bench/paper/stats-*.json` remain immutable and are never modified by live CI re-baselining.
