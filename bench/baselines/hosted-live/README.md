# Owner-Approved Hosted Provider Live Baselines

This directory stores committed `compare.py` JSON baselines for owner-approved
hosted provider runs in `.github/workflows/bench-gpu.yml` (`paid-comparison`).

## Layout

- `manifest.json`: Pinned provider-to-model defaults (`anthropic`, `gemini`,
  `xai`), minimum repeat count (`5`), base seed (`0`), interleaved harnesses
  (`manvi,aider`), schedule (`rotate`), owner-approval guardrails, and
  multi-metric regression thresholds.
- `anthropic.json`: Measured baseline for `--provider anthropic`.
- `gemini.json`: Measured baseline for `--provider gemini`.
- `xai.json`: Measured baseline for `--provider xai`.

## Fail-Closed Provenance Rule

No synthetic or fabricated hosted baselines are committed here. All providers
remain `pending_owner_measurement` until the repository owner runs an approved
`paid-comparison` sweep (`enable_paid_arms=true`, `owner_approval=APPROVE-PAID-BENCH`,
and `gpu-bench-paid-approval` environment approval) with `capture_baseline=true`.
Non-capture hosted runs fail closed when the target baseline file is absent.

## Capturing Initial Baselines

1. Trigger `.github/workflows/bench-gpu.yml` via `workflow_dispatch` with
   `enable_paid_arms=true`, `capture_baseline=true`, `paid_provider`,
   `paid_model`, and `owner_approval=APPROVE-PAID-BENCH`, then approve the
   `gpu-bench-paid-approval` environment gate.
2. `scripts/bench-gpu-run.sh --capture-baseline` validates that every Manvi
   cell has `mean > max_drop`, non-degenerate bootstrap 95% intervals,
   `coverage.skipped == false`, and zero `n_unserved` or `n_starved` episodes
   before emitting `baseline-candidate.json`.
3. Commit the validated file as `bench/baselines/hosted-live/<provider>.json`
   and update that provider's `status` in `manifest.json` from
   `pending_owner_measurement` to `measured`.
