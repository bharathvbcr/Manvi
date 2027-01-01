# Self-Hosted GPU Runner Pool for `manvibench`

`.github/workflows/bench-gpu.yml` is the single canonical workflow for live open-weight GPU sweeps (`ollama`, `vllm`, and `lm-studio`) on the dedicated self-hosted Linux GPU runner pool labeled `[self-hosted, linux, gpu]`, as well as optional owner-approved hosted provider comparisons.

## Security & Spend Guardrails

1. **Never execute untrusted pull request code**: `.github/workflows/bench-gpu.yml` is triggered ONLY by `schedule` (nightly at `23 7 * * *` on `main`, opt-in via repository variable `BENCH_GPU_SCHEDULE_ENABLED=true`, with `cancel-in-progress: true` for scheduled runs so stalled runs do not stack pending nightly runs), `workflow_dispatch` (maintainer-initiated runs), and `workflow_call` (reusable entry point for future release gating). It has no `pull_request` or `push` trigger and declares minimal `contents: read` permissions. Note that `.github/workflows/release.yml` does not currently invoke live GPU gating automatically until self-hosted GPU hardware is provisioned and real baselines are captured.
2. **Zero unapproved paid API spend**: Hosted provider and paid competitor runs (`anthropic`, `gemini`, `xai`, `claude`, `codex`) never run on a schedule. They run ONLY in the `paid-comparison` job when invoked via `workflow_dispatch` or `workflow_call` with `enable_paid_arms=true`, `owner_approval=APPROVE-PAID-BENCH`, the `gpu-bench-paid-approval` repository environment approval, and configured provider secrets.
3. **OS containment mandatory**: Every `manvibench` episode runs with bubblewrap (`bwrap`) OS containment enabled (never `--allow-uncontained`).
4. **Single-model residency**: Local GPU sweeps run with `max-parallel: 1`, `--share-gpu=false` (never `--share-gpu`), and a loopback-only runtime endpoint so GPU memory and latency measurements are uncontended.
5. **Pinned seeds & fail-closed provenance**: Every local sweep passes an explicit `--seed 0` (`--repeat 5`) and compares against measured baselines in `bench/baselines/gpu-live/` (and `bench/baselines/hosted-live/` for owner-approved hosted runs) using `bench/compare.py --gate-profile stochastic --max-starved-fraction 0.0 --fail-on-regression`. Missing baselines fail closed rather than passing against synthetic fixtures. When invoking `scripts/release-bench-gate.sh` directly, `REQUIRE_SEEDED=1` rejects unseeded rows and `BREAK_GLASS_UNSERVED_OVERRIDE=true` may only waive `["unserved_episodes"]` with a non-empty `BREAK_GLASS_REASON`.

## Provisioning a Runner Host

1. Provision a dedicated Linux `x86_64` host with an NVIDIA GPU (e.g., H100 80GB or GH200), `nvidia-smi`, `bubblewrap` (`bwrap`), `curl`, `jq`, Go (matching `manvi/go.mod`), Rust/Cargo, and Python 3.11+.
2. Install and start one supported local runtime on loopback with its pinned model from `bench/baselines/gpu-live/manifest.json`:
   - **Ollama**: `http://127.0.0.1:11434` (`ollama pull qwen2.5-coder:32b-instruct-q4_K_M`)
   - **vLLM**: `http://127.0.0.1:8000/v1` (`Qwen/Qwen2.5-Coder-32B-Instruct-AWQ`)
   - **LM Studio**: `http://127.0.0.1:1234/v1` (`qwen2.5-coder-32b-instruct`)
3. Register the GitHub Actions runner with labels `self-hosted,linux,gpu` (see `bash scripts/setup-gpu-runner.sh --print-registration`).
4. Validate host readiness:

```bash
bash scripts/setup-gpu-runner.sh --check --runtime ollama
```

5. Capture initial real baselines by dispatching `.github/workflows/bench-gpu.yml` with `capture_baseline=true` (validated by `scripts/bench-gpu-run.sh` and `bench/capture_baselines.py`) and commit the resulting files under `bench/baselines/gpu-live/` (or `bench/baselines/hosted-live/` for owner-approved hosted captures).
