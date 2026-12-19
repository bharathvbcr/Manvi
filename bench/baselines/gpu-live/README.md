# Self-Hosted GPU Live Baselines

This directory stores committed `compare.py` JSON baselines for the nightly
cross-runtime self-hosted GPU benchmark gate (`.github/workflows/bench-gpu.yml`).

## Layout

- `manifest.json`: Pinned runtime-to-model mapping, minimum repeat count (`5`),
  base seed (`0`), interleaved harnesses (`manvi,aider`), schedule (`rotate`),
  and multi-metric regression thresholds.
- `ollama.json`: Measured baseline for `--runtime ollama`.
- `vllm.json`: Measured baseline for `--runtime vllm`.
- `lm-studio.json`: Measured baseline for `--runtime lm-studio`.

## Fail-Closed Provenance Rule

No synthetic or unmeasured GPU baselines are committed here. Until the runner
owner provisions a labeled `[self-hosted, linux, gpu]` runner and captures real
initial baselines for each runtime, scheduled runs fail closed rather than
passing against fabricated numbers.

## Capturing Initial Baselines

Once the self-hosted GPU runner is registered with single-model GPU residency
(no `--share-gpu`) and server version attestation:

1. Trigger `.github/workflows/bench-gpu.yml` via `workflow_dispatch` with
   `capture_baseline=true` (or run `scripts/bench-gpu-run.sh --capture-baseline`
   on the runner).
2. Inspect the uploaded `baseline-candidate.json` artifact for non-degenerate
   bootstrap 95% confidence intervals, zero `n_unserved` episodes, and attested
   `local_server_version`.
3. Commit the measured file as `bench/baselines/gpu-live/<runtime>.json` and
   update that runtime's `status` in `manifest.json` from
   `pending_owner_measurement` to `measured`.
