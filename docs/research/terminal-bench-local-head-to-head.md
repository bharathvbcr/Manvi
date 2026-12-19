# External Terminal-Bench Head-to-Head Study (Local Endpoint)

- **Study ID:** `tb-core-0.1.1-local-h2h-v1`
- **Track:** Manvi harness only (no DevMap or `dcverify` ablations mixed in)
- **External suite:** `terminal-bench==0.2.18` / `terminal-bench-core==0.1.1`
- **Pinned split manifest:** [`bench/external/tb-core-0.1.1-local-h2h-v1.json`](../../bench/external/tb-core-0.1.1-local-h2h-v1.json) (10 tasks across Shell/Bash, Python, C, Fortran/Make, SQL/SQLite, HTTP, and OpenSSL; zero collisions with `bench/tasks/`)
- **Local endpoint:** `llama-server` (`llama.cpp` `b13494`) serving `qwen2.5-coder-1.5b-instruct-q4_k_m.gguf` on `http://172.17.0.1:8080/v1` (`--ctx-size 16384 --n-predict 256 --threads 4 --jinja --parallel 1 --cache-ram 2048 --alias qwen2.5-coder-1.5b-instruct`, CPU-only, zero paid API spend, zero paid competitor accounts)
- **Committed sanitized artifacts:**
  - [`bench/external/studies/tb-core-0.1.1-local-h2h-v1/manvi_summary.json`](../../bench/external/studies/tb-core-0.1.1-local-h2h-v1/manvi_summary.json)
  - [`bench/external/studies/tb-core-0.1.1-local-h2h-v1/terminus-1_summary.json`](../../bench/external/studies/tb-core-0.1.1-local-h2h-v1/terminus-1_summary.json)
  - [`bench/external/studies/tb-core-0.1.1-local-h2h-v1/comparison.json`](../../bench/external/studies/tb-core-0.1.1-local-h2h-v1/comparison.json)

## Pre-stated hypothesis

> **Hypothesis:** On a pinned 10-task multi-language subset of `terminal-bench-core==0.1.1` backed by the same local OpenAI-compatible endpoint (`MANVI_LLM_PROVIDER_DEFAULT=local`) at 3 interleaved repeats per task, `ManviTerminalBenchAgent` (`bench.external.manvi_tb_agent:ManviTerminalBenchAgent`) will match or beat an open-source baseline harness (`terminus-1` from `terminal-bench==0.2.18`) on pass rate while reducing median wall-clock time (`wall_s`) by at least 10%.

### Refutation criteria

The study refutes Manvi harness lift if any of the following hold:

1. `bench/compare.py --tag tb-local-h2h-v1 --reference-config manvi --fail-on-noise-floor` reports a negative pass-rate delta whose 95% bootstrap confidence interval excludes `0`.
2. Median wall-clock time (`wall_s`) improvement fails to clear the pre-stated 10% reduction target or stays within the empirical repeat noise floor.
3. `bench/mh/pool.py` / `bench/compare.py` flags any split, suite, provider, or endpoint parity mismatch (`protocol_drift` or `contrast_drift`).

### Stated repeat noise floor

Across 3 interleaved repeats (schedule: `manvi-rep0 -> terminus-1-rep0 -> terminus-1-rep1 -> manvi-rep1 -> manvi-rep2 -> terminus-1-rep2`, 60 total live trials, `max_steps=4` / `max_episodes=4`, `max_wall=180s`, `temperature=0.0`):

- **Pass-rate repeat noise floor:** `manvi` per-repeat pass rates were `[10.0%, 10.0%, 0.0%]` (repeat SD = **5.77 pp**; usable-trial rates `[11.1%, 10.0%, 0.0%]`). `terminus-1` per-repeat pass rates were `[0.0%, 0.0%, 0.0%]` (repeat SD = **0.00 pp**, degenerate zero-width interval). Monte-Carlo interval audit (`bench/compare.py`, 5,000 trials for 3 repeats × 10 Bernoulli tasks at `p = 0.034`) measures **62.5% ± 0.7%** actual coverage (36.6% zero-width intervals) vs. 95.0% nominal.
- **Wall-clock repeat noise floor:**
  - `manvi` per-repeat median `wall_s`: `[62.27s, 44.87s, 39.08s]` (spread **23.19s**, SD **12.07s**); per-repeat mean `wall_s`: `[80.13s, 62.52s, 46.71s]` (spread **33.42s**, SD **16.72s**; usable-trial mean `59.05s`, 95% CI `[46.71s, 68.89s]`).
  - `terminus-1` per-repeat median `wall_s`: `[31.52s, 18.40s, 18.60s]` (spread **13.12s**, SD **7.52s**); per-repeat mean `wall_s`: `[38.65s, 31.02s, 28.02s]` (spread **10.62s**, SD **5.48s**; 95% CI `[28.02s, 38.65s]`).

## Refuting result

The live 60-trial study **refutes the pre-stated wall-clock lift hypothesis** while showing a small, non-significant positive pass-rate edge for `manvi`:

1. **Wall-clock lift refuted (wrong direction):** `manvi` did **not** reduce median `wall_s` by ≥10%. Instead, `manvi` was **1.81× slower** on median `wall_s` (**50.39s** vs. **27.84s**) and **1.94× slower** on total `wall_s` (**1,893.6s** vs. **976.9s**; usable mean **59.05s** `[46.71, 68.89]` vs. **32.56s** `[28.02, 38.65]`, non-overlapping 95% CIs). Two concrete mechanisms drove this gap:
   - **Prompt-token overhead on CPU prefill:** `manvi` sent **642,511** prompt tokens across 30 trials (usable mean **22,155.6** prompt tokens/trial, ~10.3k tokens/turn), dominated by always-advertised DevMap/DevCouncil tool schemas even when `devmap` was absent from container `$PATH`.
   - **Early baseline aborts:** `terminus-1` aborted early on **18/30 (60.0%)** trials after a single truncated turn (`OutputLengthExceededError` at `n_predict=256`), shortening its wall time without solving tasks.
2. **Pass-rate delta positive but within the repeat noise floor:** `manvi` resolved **2/30** trials (`hello-world` in `rep0` and `rep1`; raw **6.7%**, usable **6.9%** `[0.0%, 11.1%]` excluding 1 starved wall-timeout trial on `fibonacci-server`), whereas `terminus-1` resolved **0/30** (`0.0%` `[0.0%, 0.0%]`). The paired pass-rate delta is **+0.069 `[+0.000, +0.111]`** — non-negative, but its 95% bootstrap CI includes `0` and 9 of 10 tasks were 0/3 for both harnesses at the 1.5B CPU model floor.
3. **Protocol parity verified clean:** `bench/import_external.py` imported both 3-repeat cells with matching `external_suite="terminal-bench"`, `external_suite_version="0.2.18"`, `external_split_id="tb-core-0.1.1-local-h2h-v1"`, `env_api_provider="local-llamacpp"`, and `env_api_endpoint="http://172.17.0.1:8080/v1"`. `bench/compare.py --tag tb-local-h2h-v1 --reference-config manvi --fail-on-noise-floor` exited `0` with `protocol_drift: null` and `contrast_drift: null`.

## Baseline comparison

### Cell-level summary (10 tasks × 3 interleaved repeats = 60 live trials)

| Metric | `manvi` (`ManviTerminalBenchAgent`) | `terminus-1` (`terminal-bench==0.2.18`) | Paired delta (`manvi - terminus-1`) |
|---|---:|---:|---:|
| Completed trials (`n` / `n_usable` / `n_starved`) | 30 / 29 / 1 | 30 / 30 / 0 | — |
| Resolved trials (raw pass rate) | 2 / 30 (6.7%) | 0 / 30 (0.0%) | +6.7 pp raw |
| Usable pass rate [95% bootstrap CI] | 6.9% `[0.0%, 11.1%]` | 0.0% `[0.0%, 0.0%]` (degenerate) | **+0.069 `[+0.000, +0.111]`** |
| Median `wall_s` per trial | **50.39s** | **27.84s** | **+22.55s (+81.0%, refuted)** |
| Mean `wall_s` (usable) [95% CI] | 59.05s `[46.71s, 68.89s]` | 32.56s `[28.02s, 38.65s]` | +26.48s (+81.3%) |
| Total `wall_s` across 30 trials | 1,893.6s | 976.9s | +916.7s (+93.8%) |
| Prompt tokens (total / usable mean) | 642,511 / 22,155.6 | `null` (not reported by `terminus-1`) | n/a |
| Output tokens (total / usable mean) | 7,866 / 271.2 | `null` (not reported by `terminus-1`) | n/a |
| Tool calls / Tool errors | 36 / 23 (63.9% error/call) | `null` / `null` | n/a |
| Finish rate (`stop_reason == "finished"`) | 16 / 30 (53.3%) | 12 / 30 (40.0%) | +13.3 pp |
| Stop reasons | `finished`: 16, `verify_not_run`: 8, `step_ceiling`: 5, `wall_timeout`: 1 | `error:unknown_agent_error`: 18, `finished`: 12 | — |

### Per-task outcomes (3 repeats each)

| Task ID | Difficulty | Languages | `manvi` | `terminus-1` | Observed failure pattern |
|---|---|---|---|---|---|
| `hello-world` | easy | shell | **2/3** | 0/3 | `manvi` solved rep0 & rep1 (exit 11 `verify_not_run`); `terminus-1` failed verification |
| `fix-permissions` | easy | bash | 0/3 | 0/3 | `manvi` invoked unavailable `devmap` `trace` tool |
| `processing-pipeline` | easy | bash, shell | 0/3 | 0/3 | `manvi` invoked `blast` without required args; `terminus-1` hit `max_tokens` |
| `csv-to-parquet` | easy | python | 0/3 | 0/3 | `manvi` hit `step_ceiling` (4); `terminus-1` hit `max_tokens` |
| `modernize-fortran-build` | easy | fortran, make | 0/3 | 0/3 | `manvi` invoked unavailable `devmap` `explore` tool; `terminus-1` hit `max_tokens` |
| `polyglot-c-py` | medium | c, python | 0/3 | 0/3 | `manvi` finished/verify_not_run without passing tests; `terminus-1` hit `max_tokens` |
| `heterogeneous-dates` | medium | python, shell | 0/3 | 0/3 | `manvi` tool errors on fallback calls; `terminus-1` failed verification |
| `sqlite-db-truncate` | medium | sql, sqlite, python | 0/3 | 0/3 | `manvi` passed `offset: 0` to `devcouncil_read_file`; `terminus-1` hit `max_tokens` |
| `fibonacci-server` | medium | python, http | 0/3 | 0/3 | `manvi` 1 `wall_timeout` (rep0, starved); `terminus-1` hit `max_tokens` |
| `openssl-selfsigned-cert` | medium | shell, openssl | 0/3 | 0/3 | `manvi` `devcouncil_grep` errors; `terminus-1` hit `max_tokens` |

### Note on baseline selection (`terminus-1` vs. `terminus-2`)

Initial pilot runs against `terminus-2` (`terminal-bench==0.2.18`) revealed an unbounded recursion bug in upstream `terminus_2.py` (`except OutputLengthExceededError: return self._query_llm(...)`) that retries indefinitely without incrementing `episode` whenever a local endpoint truncates a completion at `n_predict`. We switched the baseline to `terminus-1` (`terminal-bench==0.2.18`), which handles `OutputLengthExceededError` without infinite recursion and is an unmodified open-source Terminal-Bench baseline harness.

### Protocol boundaries

Per [`bench/external/README.md`](../../bench/external/README.md):

1. **Containment:** Container-based Terminal-Bench runs (Docker) do not replicate Manvi's host-level `bwrap` or `sandbox-exec` containment (`bench/mh/tools.py`).
2. **GPU residency:** External Terminal-Bench runs do not enforce `bench/run.py`'s single-resident-GPU check (this study ran CPU-only on 4 vCPUs).
3. **Seed pairing:** Terminal-Bench `tb run` does not pass deterministic per-repeat seeds to either agent; `bench/compare.py` explicitly flags both cells as unseeded.
4. **No local/external pooling:** `bench/external/tb-core-0.1.1-local-h2h-v1.json` has zero task ID overlap with `bench/tasks/`, and `bench/mh/pool.py` refuses pooling local and external cells.

### Reproduction commands

```bash
# 1. Start local OpenAI-compatible llama.cpp server (zero paid API spend)
llama-server \
  -m qwen2.5-coder-1.5b-instruct-q4_k_m.gguf \
  --host 0.0.0.0 --port 8080 \
  --ctx-size 16384 --n-predict 256 --threads 4 --jinja \
  --alias qwen2.5-coder-1.5b-instruct --parallel 1 --cache-ram 2048

# 2. Run 3 interleaved repeats (M0 -> T0 -> T1 -> M1 -> M2 -> T2) on the pinned split
#    (using --task-id values from bench/external/tb-core-0.1.1-local-h2h-v1.json)
PYTHONPATH="$PWD" MANVI_LLM_PROVIDER_DEFAULT=local \
  MANVI_LLM_LOCAL_BASE_URL="http://172.17.0.1:8080/v1" \
  tb run --dataset-name terminal-bench-core --dataset-version 0.1.1 \
  --agent-import-path bench.external.manvi_tb_agent:ManviTerminalBenchAgent \
  --model qwen2.5-coder-1.5b-instruct \
  --agent-kwarg manvi_bin=/path/to/manvi \
  --agent-kwarg provider=local --agent-kwarg api_base=http://172.17.0.1:8080/v1 \
  --agent-kwarg max_steps=4 --agent-kwarg timeout_s=180 \
  --n-concurrent 1 --global-agent-timeout-sec 180 --global-test-timeout-sec 90 \
  --output-path /tmp/tb-h2h/manvi-rep0

# 3. Import both 3-repeat cells with identical provenance
MH_RESULTS=/tmp/tb-h2h/mh-results python3 bench/import_external.py \
  --input /tmp/tb-h2h/manvi-rep0/<run> \
  --input /tmp/tb-h2h/manvi-rep1/<run> \
  --input /tmp/tb-h2h/manvi-rep2/<run> \
  --tag tb-local-h2h-v1 --harness manvi --harness-version dev \
  --model qwen2.5-coder-1.5b-instruct \
  --suite terminal-bench --suite-version 0.2.18 \
  --split-id tb-core-0.1.1-local-h2h-v1 \
  --provider local-llamacpp --endpoint http://172.17.0.1:8080/v1 \
  --max-steps 4 --max-wall 180 --temperature 0.0

MH_RESULTS=/tmp/tb-h2h/mh-results python3 bench/import_external.py \
  --input /tmp/tb-h2h/terminus1-rep0/<run> \
  --input /tmp/tb-h2h/terminus1-rep1/<run> \
  --input /tmp/tb-h2h/terminus1-rep2/<run> \
  --tag tb-local-h2h-v1 --harness terminus-1 --harness-version 0.2.18 \
  --model qwen2.5-coder-1.5b-instruct \
  --suite terminal-bench --suite-version 0.2.18 \
  --split-id tb-core-0.1.1-local-h2h-v1 \
  --provider local-llamacpp --endpoint http://172.17.0.1:8080/v1 \
  --max-steps 4 --max-wall 180 --temperature 0.0

# 4. Compare with noise-floor gating
MH_RESULTS=/tmp/tb-h2h/mh-results python3 bench/compare.py \
  --tag tb-local-h2h-v1 --reference-config manvi \
  --fail-on-noise-floor --json-out /tmp/tb-h2h/comparison.json
```

## Decision

**Decision: `iterate`**

- **Why not `adopt`:** The pre-stated wall-clock target (≥10% median `wall_s` reduction) was refuted (`manvi` median `wall_s` was `50.39s` vs. `27.84s`, +81.0%), and the pass-rate advantage (`+0.069 [+0.000, +0.111]`) did not exclude `0` at the 1.5B CPU model floor.
- **Why not `drop`:** `ManviTerminalBenchAgent` completed all 30 live Docker trials end-to-end with zero protocol drift, solved `hello-world` in 2/3 repeats where `terminus-1` solved 0/30, and exposed four concrete, high-leverage harness fixes directly visible in the live trajectories.

## Owning-loop handover spec

**Owning loop:** Manvi harness loop (`manvi/cmd/manvi`, `manvi/internal/harnessrun`, `bench/external/manvi_tb_agent.py`, `bench/import_external.py`).

### Actionable harness fixes surfaced by live trajectories

1. **Gate unavailable `devmap` tools out of the offered tool surface (P0 — wall-clock & tool-error lever):**
   - **Evidence:** `manvi` sent **~10.3k prompt tokens/turn** (`642,511` total across 30 trials) and incurred **23 tool errors across 36 calls (63.9%)**. Trajectories on `fix-permissions`, `modernize-fortran-build`, and `processing-pipeline` show the model invoking `trace`, `explore`, and `blast` only to fail with `exec: "devmap": executable file not found in $PATH`.
   - **Fix:** Probe `devmap` availability once at session startup (or via a `--no-devmap` / container profile flag) and omit code-graph tool schemas from the LLM prompt when `devmap` is absent. Target: cut per-turn prompt tokens by ≥50% on local endpoints and eliminate `devmap`-not-found tool errors.
2. **Stop tagging exit code 11 (`verify_not_run`) as `unknown_agent_error` in external suites (P1):**
   - **Evidence:** **8/30** `manvi` trials — including **both passing `hello-world` trials** — exited with code `11` (`verify_not_run`), which `manvi_tb_agent.py` mapped to `FailureMode.UNKNOWN_AGENT_ERROR`. In Terminal-Bench, verification is owned by `/tests/run-tests.sh`, not by `manvi`.
   - **Fix:** Either support a non-verifying `--skip-verify` mode in `manvi run --json` for external graders or map exit code `11` cleanly to `FailureMode.NONE` / `unset` in `manvi_tb_agent.py` while preserving `stop_reason="verify_not_run"` in `trajectory.json`.
3. **Propagate fallback-parse telemetry from `manvi_stdout.ndjson` into `import_external.py` (P1):**
   - **Evidence:** Live `tool.result` events carried `call_id: "call_fallback_..."`, proving `manvi`'s fallback tool-call parser fired on local 1.5B output, yet `comparison.json` reported `fallback_parses: 0` because `manvi_tb_agent.py` / `import_external.py` do not yet populate `tool_call_telemetry` from NDJSON loop events.
   - **Fix:** Emit structured decoding counts from `manvi_tb_agent.py` into `trajectory.json` and read them in `import_external.py` so `compare.py` decoding gates cover external Terminal-Bench runs.
4. **Re-run the pinned split on a 7B–32B local GPU model before any `adopt` gate (P2):**
   - **Evidence:** At `qwen2.5-coder-1.5b-instruct` Q4_K_M + `n_predict=256` on CPU, 9/10 tasks scored 0/3 for both harnesses and measured CI coverage was 62.5% (36.6% zero-width intervals).
   - **Exit criteria for follow-up run:** Re-run `bench/external/tb-core-0.1.1-local-h2h-v1.json` (≥3 interleaved repeats, `n_predict >= 2048`, `max_steps=12`) on a local 7B–32B GPU endpoint against both `terminus-1` and `aider`, targeting ≥10% median `wall_s` reduction with non-negative paired pass-rate CI and zero `protocol_drift`.
