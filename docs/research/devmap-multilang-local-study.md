# DevMap Multi-Language Local-Model Lift Study (Study 1)

## Pre-stated hypothesis

> **Hypothesis:** Running one focused paired DevMap study (`--devmap-mode=off` vs. `--devmap-mode=on`) on the pinned 9-task multi-language manifest (`bench/manifests/devmap-discovery-multilang.json`: `goreleaser` in Go, `hono` in TypeScript, `pdm` in Python) with a local model served via `--provider local` (zero paid API spend) will reduce median total tokens by at least 10% and preserve hidden-test + repository regression pass rates above the measured identical-repeat noise floor.

### Refutation thresholds

The study **refutes** DevMap lift if any of the following hold:

1. The paired total-token ratio (`on / off`) 95% bootstrap confidence interval crosses `1.0` (or fails to achieve at least a 10% reduction).
2. The treatment arm (`--devmap-mode=on`) hidden-test + regression pass rate drops below the control arm (`--devmap-mode=off`).
3. `python3 bench/compare.py --tag devmap-multilang-study-1 --reference-config devmap-off --fail-on-noise-floor` flags sub-noise-floor variance or identical repeats (`FAIL(...)`).
4. DevMap tool adoption stays below 50% of treatment episodes (`devmap_exercised_on / n_on < 0.50`).

### Study design & protocol guardrails

- **Manifest:** `bench/manifests/devmap-discovery-multilang.json` (`external_suite: "devmap-discovery-multilang"`, `external_suite_version: "1.0.0"`, `external_split_id: "goreleaser-hono-pdm-9"`), porting all 9 pinned third-party tasks from `DevCouncil/benchmarks/agenttokens/tasks-discovery.json` with explicit `verify_command` and `regression_commands` graded via `python3 -m mh.bench verify --manifest`.
- **Zero paid API spend:** Local runtime only (`--provider local --runtime auto`, served by pinned `llama.cpp` `llama-server b13468` on loopback `http://127.0.0.1:8080/v1`, model `qwen2.5-0.5b-instruct` Q4_K_M GGUF).
- **OS containment & isolation:** `bwrap` OS containment verified before both arms (`containment: true`, zero uncontained episodes; `--allow-uncontained` never passed). Single-resident GPU check enabled (`share_gpu: false`; `--share-gpu` never passed). Control arm enforces `EnsureControlArmIsolation` and `ControlArmDenyPaths` (`devmap_invocations == 0`).
- **Binary pinning:** Treatment arm pins `devmap` (`0.2.5`) by exact SHA-256 (`941745aa42045756ea2c0ae6cfe56b7c4605b992e519a0de4f4a737eeef92db1`).
- **Repeats & seeds:** `--repeat 5`, `--seed 1000`, `--max-steps 4`, `--timeout 2m`, `--num-ctx 8192`, `--num-predict 256`, `--core-tools-only` (45 paired episodes per arm; 90 live contained episodes total).
- **Frozen records untouched:** `bench/tasks/`, `bench/testdata/devmap-agent-lift-pipeline/`, and `DevCouncil/benchmarks/agenttokens/PREREG.md` were not modified.

---

## Refuting result

Live Study 1 (`qwen2.5-0.5b-instruct` on `llama-server b13468`, 9 tasks × 5 repeats × 2 arms = **90 contained episodes**, **zero protocol-drift errors**, **$0.00 API spend**) **refutes** the pre-stated DevMap lift hypothesis on three of the four refutation criteria:

| Criterion | Threshold | Measured Study 1 Result | Triggered? |
|---|---|---|---|
| Paired tokens ratio (`on / off`) | ≥10% reduction & 95% CI < `1.0` | **0.962×** `[0.900, 1.035]` (median `5624` vs `5580`; total `253,813` vs `263,774`) | **Yes** — CI crosses `1.0` and median tokens slightly higher (+0.8%) |
| Hidden-test + regression pass rate | `on >= off` above noise floor | **0 / 45** (`0.0%`) on both arms; `Δpass = +0.000 [+0.000, +0.000]` | **Floor-bound** (no drop, but 0% floor prevents lift detection) |
| Noise-floor gate (`compare.py --fail-on-noise-floor`) | Must pass (`exit 0`) | **FAIL** (`exit 1`, `identical_repeats_zero_variance`); control CV = **8.14%** (`wall_s`), **9.07%** (`tokens`); `above_noise_floor: {pass_rate: false, wall_s: false, tokens: false}` | **Yes** — all three metrics below noise floor |
| DevMap tool adoption (treatment) | ≥50% of treatment episodes | **0 / 45 (0.0%)** (`0` calls on, `0` calls off) | **Yes** — zero adoption |

Additional observed signals:
- **Wall-clock overhead:** `wall_s_ratio = 1.051× [0.918, 1.242]` (`1,299.6 s` on vs. `1,236.5 s` off; median `25.10 s` vs. `24.40 s`), including per-episode `devmap build --manifest --guides --json` indexing overhead on treatment sandboxes without any compensating tool usage.
- **Control-arm isolation held:** `devmap_invocations_off = 0` across all 45 control episodes; `local_server_version = "b13468"` attested in both cells; `protocol_drift = []` in both cells; `infra_errors = 0` in both cells.
- **Root cause of 0% pass rate & 0% adoption:** In this CPU-only sandbox, `qwen2.5-0.5b-instruct` (0.5B parameters, Q4_K_M) under `--max-steps 4 --num-predict 256` produced high tool-call error rates (`39/39` calls errored in control, `46/48` in treatment — mostly reading nonexistent guessed filenames or out-of-repo paths) and never invoked any DevMap tool before ending its turn (`end_turn` in 40/45 control and 43/45 treatment episodes).

---

## Baseline comparison

### Paired cell summary (`bench/studies/devmap-multilang-study-1/comparison.json`)

| Metric | Control (`devmap-off`) | Treatment (`devmap-on`) | Paired Ratio / Delta (`on / off`, 95% CI) | Above Noise Floor? |
|---|---:|---:|---|---|
| Episodes (`n_usable` / `n`) | 45 / 45 | 45 / 45 | 45 paired (`n_repeats = 5`) | — |
| Pass rate (hidden + regression) | 0 / 45 (0.0%) | 0 / 45 (0.0%) | `Δ = +0.000 [+0.000, +0.000]` (`ratio: null`) | No (`identical_repeats_zero_variance`) |
| Total tokens (prompt + output) | 263,774 (med 5,580) | 253,813 (med 5,624) | **0.962× `[0.900, 1.035]`** | No (control CV `9.07%`) |
| Wall-clock time (`wall_s`) | 1,236.5 s (med 24.40 s) | 1,299.6 s (med 25.10 s) | **1.051× `[0.918, 1.242]`** | No (control CV `8.14%`) |
| API cost (USD) | $0.00 | $0.00 | `null` (zero paid API spend) | — |
| DevMap adoption | 0 / 45 (0 calls) | 0 / 45 (0 calls) | 0.0% adoption | — |
| Tool calls / tool errors | 39 / 39 (100.0%) | 48 / 46 (95.8%) | +9 calls, +7 errors | — |
| Containment / protocol drift | `true` / `[]` | `true` / `[]` | 0 uncontained, 0 drift | — |

### Per-language breakdown (15 episodes per language per arm)

| Language (Repository) | Tasks (3 each) | Control Pass | Treatment Pass | Control Med `wall_s` | Treatment Med `wall_s` | Control Med Tokens | Treatment Med Tokens |
|---|---|---:|---:|---:|---:|---:|---:|
| **Go** (`goreleaser/goreleaser`) | `goreleaser-mcp-meta-nil`, `goreleaser-git-no-remotes`, `goreleaser-winget-nonascii` | 0 / 15 | 0 / 15 | 25.00 s | 25.90 s | 5,634 | 5,723 |
| **TypeScript** (`honojs/hono`) | `hono-etag-quoted-commas`, `hono-etag-retained-case`, `hono-cors-vary-origin` | 0 / 15 | 0 / 15 | 23.50 s | 22.70 s | 5,541 | 5,560 |
| **Python** (`pdm-project/pdm`) | `pdm-empty-marker-pyspec`, `pdm-ssl-context-cert`, `pdm-uvx-update-check` | 0 / 15 | 0 / 15 | 24.60 s | 25.80 s | 5,584 | 5,641 |

### Comparison against prior `cl-main` refutation

| Study | Model / Harness | Corpus | Paired Tokens (`on / off`, 95% CI) | Wall / Cost | DevMap Adoption | Outcome |
|---|---|---|---|---|---|---|
| `cl-main` (`docs/research/devmap-agent-lift.md`) | `claude-sonnet-5-5` (`agenttokens`) | 4 owner repos (162 runs) | P/V: `1.259× [1.15, 1.37]`; F/V: `0.917× [0.80, 1.07]` | Cost P/V `1.487×`, F/V `1.156×` | P: `0/54` (0%), F: `33/48` (68.8%) | **Refuted** |
| **Study 1 (this report)** | `qwen2.5-0.5b-instruct` (`manvibench`, `llama-server b13468`) | 3 third-party repos: Go, TS, Python (90 runs) | **`0.962× [0.900, 1.035]`** | `wall_s` `1.051× [0.918, 1.242]`; Cost `$0.00` | **`0/45` (0.0%)** | **Refuted** (floor-bound model + zero adoption) |

---

## Decision

**Verdict: `iterate`**

DevMap lift is **refuted** in Study 1 (`tokens_ratio = 0.962× [0.900, 1.035]`, `wall_s_ratio = 1.051× [0.918, 1.242]`, `0/45` DevMap adoption, and `compare.py --fail-on-noise-floor` exiting `1` with `identical_repeats_zero_variance`). Do **not** adopt DevMap-on as a default for local models.

We record **`iterate`** rather than `drop` because:
1. The full multi-language pipeline (`TaskManifest` → `manvibench` under `bwrap` → `python3 -m mh.bench verify --manifest` hidden + regression grading → `bench/compare.py --fail-on-noise-floor`) is now proven end-to-end on all 9 pinned upstream repositories (`goreleaser`, `hono`, `pdm`) with zero protocol drift and zero paid API spend.
2. However, the CPU-only sandbox constrained Study 1 to a 0.5B model (`qwen2.5-0.5b-instruct`) with `--max-steps 4 --num-predict 256`, which hit a `0/45` pass-rate floor on both arms and never exercised DevMap tools (`0/45` adoption).
3. Before making a final `adopt` or `drop` call on DevMap for local models, the owning loop should execute the exact same manifest and runbook on a GPU-hosted 7B–32B coding model (e.g. `qwen2.5-coder:14b` or `qwen2.5-coder:32b`) with `--max-steps 20 --timeout 5m` so baseline pass rate is non-zero and DevMap tool invocation prompts/tool exposure can be evaluated above the noise floor.

---

## Owning-loop handover spec

- **Owning loop:** `manvi-local-llm` (with DevMap CLI/MCP prompt & tool-adoption coordination in `DevCouncil`).
- **Committed reproducible artifacts:**
  - Pinned 9-task manifest: `bench/manifests/devmap-discovery-multilang.json` (plus hidden test patches in `bench/manifests/devmap-discovery-multilang-tests/`).
  - Study 1 wrapper runbook: `bench/run_devmap_multilang_study.sh`.
  - Sanitized Study 1 cell summaries & comparison JSON:
    - `bench/studies/devmap-multilang-study-1/qwen2.5-0.5b-instruct__devmap-off__devmap-multilang-study-1/summary.json`
    - `bench/studies/devmap-multilang-study-1/qwen2.5-0.5b-instruct__devmap-on__devmap-multilang-study-1/summary.json`
    - `bench/studies/devmap-multilang-study-1/comparison.json`
- **Exact Study 1 reproduction / GPU re-run command:**
  ```bash
  DEVMAP_SHA="$(sha256sum /path/to/devmap | awk '{print $1}')"
  MODEL="qwen2.5-coder:14b" \
  RUNTIME="auto" \
  DEVMAP_BIN="/path/to/devmap" \
  DEVMAP_SHA256="$DEVMAP_SHA" \
  REPEAT=5 \
  SEED=1000 \
  MAX_STEPS=20 \
  TIMEOUT=5m \
  TAG="devmap-multilang-study-1-gpu" \
  bash bench/run_devmap_multilang_study.sh
  ```
  (Never pass `--allow-uncontained` or `--share-gpu`.)
- **Measured deltas handed over (Study 1 CPU baseline, `qwen2.5-0.5b-instruct`):**
  - `pass_rate_delta`: `+0.000 [+0.000, +0.000]` (`0/45` vs `0/45`)
  - `tokens_ratio`: `0.962× [0.900, 1.035]` (control CV `9.07%`)
  - `wall_s_ratio`: `1.051× [0.918, 1.242]` (control CV `8.14%`)
  - `adoption_rate_on`: `0.0%` (`0/45` episodes; `devmap_invocations_off = 0`)
  - `noise_floor_gate`: `FAIL(identical_repeats_zero_variance)` (`exit 1`)
- **Action items for owning loop before closing Study 1:**
  1. Re-run `bench/run_devmap_multilang_study.sh` on a GPU host with a 7B–32B local coding model (`--max-steps 20 --timeout 5m`) to lift baseline pass rate off `0%`.
  2. Investigate why `devmap-on` saw `0/45` DevMap invocations under `--core-tools-only` / local tool-calling prompts and verify whether DevMap tool discovery/prompting needs adjustment to clear the ≥50% adoption threshold.
  3. Re-run `python3 bench/compare.py --tag <tag> --reference-config devmap-off --fail-on-noise-floor` and update the verdict to `adopt` or `drop`.
- **Study 2 (queued separately — NOT bundled into Study 1):**
  - **Scope:** Verification-gate ablation on the same pinned 9-task multi-language manifest (`--end-of-turn-check --dcverify-gate --post-turn-max-bounces 2` vs. baseline without verification gate) using `--provider local --repeat 5`.
  - **Sequencing:** Keep Study 2 queued as a separate PR/experiment after Study 1's GPU iteration closes, so DevMap lift and verification-gate lift are never confounded in a single sweep.
