# Self-Hosted GPU Runner Pool for `manvibench`

`.github/workflows/bench-live.yml` executes local open-weight model sweeps (`ollama`, `vllm`, or `lm-studio`) on a dedicated self-hosted Linux GPU runner pool labeled `[self-hosted, linux, gpu]`.

## Security Guardrails

1. **Never execute untrusted pull request code**: `.github/workflows/bench-live.yml` is triggered ONLY by `workflow_call` (from `.github/workflows/release.yml`), `schedule` (nightly on `main`), and `workflow_dispatch` (maintainer-approved runs). It has no `pull_request` trigger and explicitly refuses forked repositories.
2. **OS containment mandatory**: Every `manvibench` episode runs with bubblewrap (`bwrap`) OS containment enabled (never `--allow-uncontained`).
3. **Single-model residency**: Local GPU sweeps run with `--share-gpu=false` (the default) and a loopback-only runtime endpoint so GPU memory and latency measurements are uncontended.
4. **Pinned seeds**: Every local sweep passes an explicit `--seed` (default `0`, so repeat `r` uses `seed + r`) and `scripts/release-bench-gate.sh` fails closed (`REQUIRE_SEEDED=1`) if any unseeded row is produced.

## Provisioning a Runner Host

1. Provision a dedicated Linux `x86_64` host with an NVIDIA GPU (e.g., H100 80GB or GH200), `nvidia-smi`, `bubblewrap` (`bwrap`), `curl`, `jq`, Go (matching `manvi/go.mod`), and Python 3.11+.
2. Install and start one supported local runtime on loopback:
   - **Ollama**: `http://127.0.0.1:11434` (pull the pinned model, e.g. `ollama pull qwen3.8:27b`)
   - **vLLM**: `http://127.0.0.1:8000/v1`
   - **LM Studio**: `http://127.0.0.1:1234/v1`
3. Register the GitHub Actions runner with labels `self-hosted,linux,gpu` (see `bash scripts/setup-gpu-runner.sh --print-registration`).
4. Validate host readiness before enabling releases:

```bash
bash scripts/setup-gpu-runner.sh --check --runtime ollama
```
