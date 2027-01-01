# `bench/` — a lightweight harness for small local models

A stdlib-only Python harness and benchmark rig, built to test one claim
from **Meta-Harness** (arXiv:2603.28052): that harness structure matters far more
for weak models than for strong ones. It adds no dependencies to this repo.

It is deliberately *not* MANVI. MANVI is the production harness — policy ladder,
grants, leases, Rust verifier. This is a measurement instrument: small enough to
read in one sitting, with every component switchable so its contribution can be
measured rather than assumed.

## Layout

```
mh/model.py     ollama / Gemini / Cerebras clients, per-model serving specs;
                tolerant parsing of reasoning + tool-call shapes
mh/tools.py     five tools, sandboxed by resolved path
mh/harness.py   the agent loop and the switchable components
mh/bench.py     task loading, tamper detection, verification
mh/stats.py     bootstrap CIs, paired ablation Δ, weak-vs-strong interaction
mh/compute.py   GH200 snapshots: decode tok/s, power, HBM, mem controller (not GPU-Util)
tasks/<name>/   TASK.md, setup/, reference/, hidden_test.*, task.json
run.py          the runner; one resident model; --seed pinned per repeat
grid.py         resumable 3×7×5 CUDA matrix
compare.py      result tables plus bootstrap CIs on pass rates and Δ
selftest.py     proves the suite is valid before any GPU time is spent
stress_test.py  adversarial tests of the harness itself, no GPU needed
test_stats.py   bootstrap / Δ / seed unit tests, no GPU needed
test_pool.py    cell-assembly guards and pooling refusals, no GPU needed
test_external.py Terminal-Bench adapter, importer, and --reference-config tests
test_runtime.py resume, extension and starvation semantics, no GPU needed
test_compute.py nvidia-smi parse + tok/s, no GPU needed
test_gemini_wire.py    Gemini request shape, no network or credential
test_cerebras_wire.py  Cerebras request/response shape, no network or credential
import_external.py     stdlib-only Terminal-Bench verdict/telemetry importer
cloud_study.py         owner-approval and hard USD budget-gate wrapper for cloud studies
test_cloud_study.py    offline budget-gate, approval, and verdict tests (0 API calls)
external/manvi_tb_agent.py Terminal-Bench agent adapter + tb-smoke-v1 runner
```

## Use

```bash
python3 selftest.py                 # every task starts broken, accepts its reference, rejects tampering
python3 stress_test.py              # harness defences, mock model, seconds
python3 test_stats.py               # bootstrap CIs, paired Δ, seed pinning
python3 test_pool.py                # cell assembly, pooling refusals, CLI end-to-end
python3 test_external.py            # Terminal-Bench adapter, importer, --reference-config
python3 test_runtime.py             # resume, extensions, starvation classification
python3 test_compute.py             # nvidia-smi parse, decode tok/s
python3 test_gemini_wire.py         # Gemini wire shape, no network
python3 test_cerebras_wire.py       # Cerebras wire shape, no network
python3 run.py --model qwen3.8:27b --config full --repeat 5 --seed 0 --tag grid
python3 compare.py --tag grid --json-out results/stats.json
python3 compare.py --tag tb-core-0.1.1 --reference-config manvi --json-out results/tb-compare.json
python3 compare.py --tag pr-gate --baseline paper/stats-ext-cerebras.json --max-drop 0.05 --fail-on-regression --json-out results/pr-gate.json
python3 grid.py --smoke             # CUDA host: one cell, prove the box
python3 grid.py --tag hard --models mid --configs full,baseline --hard
```

### Multi-metric regression gate (offline PR replay)

`compare.py --baseline <path> --max-drop <float> --fail-on-regression` compares
each cell's pass rate and weighted bootstrap 95% CI against a committed
`compare.py` JSON report, writing per-repeat non-pass metric intervals under
`cell_metrics` and gate verdicts under `regression_gate` without altering the
frozen `cells`, `deltas`, `interaction`, `per_task`, or `stops` sections.

Optional multi-metric thresholds enforce fail-closed upper bounds on cost,
latency, and tool errors alongside `--max-drop`:

- `--max-prompt-tokens-increase FLOAT`: max allowed relative fractional increase
  in mean `prompt_tokens` per episode (e.g. `0.15` for +15%).
- `--max-output-tokens-increase FLOAT`: max allowed relative fractional increase
  in mean `output_tokens` per episode (e.g. `0.15` for +15%).
- `--max-wall-s-increase FLOAT`: max allowed relative fractional increase in
  mean `wall_s` per episode (with optional `--max-wall-s-abs FLOAT` absolute
  seconds floor for fast sub-second replay runs).
- `--max-tool-errors-increase FLOAT`: max allowed absolute increase in mean
  `tool_errors` per episode.
- `--max-malformed-rate-increase FLOAT`, `--max-fallback-rate-increase FLOAT`,
  `--max-repair-rate-increase FLOAT`: max allowed increases in per-call
  malformed, fallback-parse, and argument-repair rates. When configured,
  increases fail closed with `tool_call_decoding_regression`, and baselines
  missing decoding telemetry fail closed with
  `missing_baseline_decoding_telemetry`.

When only `--max-drop` is requested, legacy baselines without `cell_metrics`
or decoding telemetry (such as `paper/stats-ext-cerebras.json`) continue to
work. When any non-pass metric or decoding-rate threshold is enabled and the
baseline lacks that metric or telemetry, the gate fails closed and names the
missing baseline field. The gate also enforces baseline completeness by default:
dropped baseline cells (`missing_candidate_cells`, waiveable for targeted local
runs with `--allow-partial-cells`), missing or underrepresented baseline tasks
(`task_set_mismatch`), reduced repeat counts (`insufficient_repeats`), and
zero- or single-repeat degenerate intervals (`degenerate_interval`; multi-repeat
zero-variance saturated cells remain allowed) all fail closed. It exits `0` on
passing runs, `1` on statistically confirmed pass-rate drops, metric or decoding
regressions, completeness or repeat-floor failures, unserved provider refusals
(`n_unserved > 0`), protocol drift without `--allow-drift`, or missing baseline
cells/metrics/telemetry, and `2` on cell-assembly conflicts or invalid input.

CI enforces the gate offline, with no provider credential anywhere:

- **Pull-request offline replay gate (`./verify.sh --leg bench`)**: runs
  `manvibench --provider replay --replay-dir bench/ci/replay` over a committed
  7 of 19 tasks × 2 repeats cassette subset (`binsearch`, `classfix`, `globmatch`,
  `intervals`, `json_patch`, `parser`, `ttlcache`) with zero network access or
  API keys, then enforces `compare.py --fail-on-regression` against
  `bench/ci/replay-baseline.json` across pass rate, `prompt_tokens`,
  `output_tokens`, `wall_s`, `tool_errors`, decoding rates
  (`--max-malformed-rate-increase 0.0`, `--max-fallback-rate-increase 0.0`,
  `--max-repair-rate-increase 0.0`), and starvation (`--max-starved-fraction 0.0`). The baseline is regenerated with the
  same sweep the gate runs (the `go run ./cmd/manvibench ... --tag pr-replay`
  block in `verify.sh`), followed by
  `MH_RESULTS=<results-dir> python3 bench/compare.py --tag pr-replay --no-coverage-audit --json-out bench/ci/replay-baseline.json`;
  `env_client_node` is then replaced with `redacted-host` (it is
  provenance only and never compared).
- **No live gate yet.** A scheduled live-provider gate is deliberately not
  wired: it needs an opt-in repository variable, workflow_dispatch first, only
  the selected provider's secret, a hard spend cap, a model id checked against
  current provider docs, and a baseline committed from a real run with its run
  id. Until then no live baseline is committed.

### Multi-harness head-to-head output layout (`manvibench`)

When `manvibench` runs more than one harness (`--harnesses manvi,claude,...`),
it writes **flat sibling** per-harness summary directories alongside the
head-to-head manifest directory rather than nesting subdirectories inside
`--out-dir`:

```text
<out-dir>/head_to_head.json                   # head-to-head manifest with 95% bootstrap CIs, paired deltas vs manvi, noise floor
<out-dir>/report.md                           # human-readable comparison table + paired deltas + noise floor
<out-dir>__<harness>/summary.json             # flat sibling dir (untagged runs)
<model>__<config>__<harness>__<tag>/summary.json  # flat sibling dir (tagged runs, preserving __<tag> suffix for compare.py --tag)
```

No `<out-dir>/summary.json` is written in multi-harness mode. Runs made before
this layout wrote an aggregate `<out-dir>/summary.json` with `rows: []` and
nested `<out-dir>/<harness>/` cells; `compare.py` reads those through the
nested cells and never loads the aggregate as an arm. Because
`compare.py` scans one level deep under `bench/results/` (`*/summary.json`)
and filters `--tag <tag>` by the trailing `__<tag>` suffix, each flat sibling
directory is ingested directly without polluting `compare.py` with empty
`rows: []` cells:

```bash
MH_RESULTS=<parent-of-out-dir> python3 compare.py --tag <tag> --reference-config manvi --json-out compare.json
```

Episode rows emit JSON `null` (rather than `0`) for `steps`, `prompt_tokens`,
and `output_tokens` whenever an external driver does not report that metric, so
both `manvibench` and `compare.py` distinguish unrecorded telemetry from
measured zeros; a cell whose rows carry `prompt_tokens: null` reports its
`prompt_tokens` total as `null`. Committed head-to-head runs are under
[`published/`](published/); quarantined ones are listed in
[`published/quarantine.json`](published/quarantine.json).

External harnesses run with provider credentials withheld (the same
`childenv.Inherit()` environment every child process gets) and must find
credentials through their own configuration. `--forward-provider-credentials`
(default off) is the one exception, and it applies only to the first-party
`manvi-cli` harness: that arm then receives the selected provider's API key
(only that provider's) and the run's `MANVI_*` model and sampling settings.
Without the flag, `manvi-cli` still gets those settings (never a key) for a
local endpoint.
`aider` and `pi` never receive them, and a run that passes the flag without a
`manvi-cli` arm is refused. The `manvi-cli` arm's protocol stamps
`provider_credentials_forwarded` (a protocol key, so a forwarded arm never
pools with a withheld one) and `forwarded_env_names`, the sorted variable
names it was given (provenance only; values are never recorded).

In a comparison with other agents, use `manvi-cli`: it runs the real command,
with its own prompt, tools and end-of-turn check. The in-process `manvi` harness
uses a short prompt of the benchmark's own and serves ablations. On a local
endpoint `--max-steps` counts model requests for every agent except in-process
`manvi`, whose own limit charges a repeated or fruitless step more than one.
Every agent starts in a git repository with the task files committed.

`--config` selects a harness variant: `full`, `baseline`, or a single-component
ablation (`no-envboot`, `no-verifygate`, `no-checklist`, `no-loopbreak`,
`no-outcap`, `no-groundfs`, `no-nativetools`). Native file tools stay on
except in `no-nativetools`.

`--seed N --repeat 5` pins seeds `N .. N+4`, one per repeat index. That is
what makes a cell reproducible; omitting `--seed` on a multi-repeat run still
pins to `0 .. repeat-1`.

### Calibration before a local sweep

`--manifest bench/manifests/local-calibration-v1.json --tier local-calibration`
runs the easy tier of the tiered manifest. `--tier` without `--manifest` is
refused.

`--pilot-tasks N` checks the first N tasks before the rest run: the sweep stops
when their pass rate is below `--pilot-min-pass-rate` (0.15) or the share stopped
by the step limit is above `--pilot-max-cap-share` (0.25). Episodes kept from an
earlier run count. `--pilot-abort=false` only warns.

Before a local sweep `manvibench` also checks the model server and refuses
settings that confound a comparison; `--skip-preflight` turns that off.
Transcripts are written for every episode unless `--transcripts=false`.

### Protocol contract and constrained tool decoding A/B

The protocol stamp's required keys live in one file,
`manvi/cmd/manvibench/protocol_schema.json`. `manvibench` embeds it and
`mh/pool.py` reads it, so the Go runner and the Python pooling code cannot
disagree about what a protocol is. A stamp that declares
`protocol_schema_version` must carry every key in that file:
`manvibench` refuses to write an episode or `summary.json` without one, and
`compare.py` treats an omitted key on a versioned stamp as drift rather than
as agreement. Stamps written before the schema existed keep comparing as they
did, with an absent `strict_tool_decoding` read as `false`.

`manvibench --provider local --strict-tool-decoding` (or
`MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1`) asks the local adapter for constrained
tool decoding. The cell's `strict_tool_decoding` records whether the adapter
applies it, not whether it was asked: the grammar is sent only to llama.cpp,
in text-prompt tool mode, so the same flag against Ollama, vLLM or LM Studio
stamps `false` and says so in the run notes. A constrained cell never pools
with an unconstrained one. A paired A/B on llama.cpp, with pinned seeds:

```bash
go -C manvi run ./cmd/manvibench --provider local --base-url http://127.0.0.1:8080/v1 \
  --model "<model-id>" --config baseline --tag constrained-ab --seed 0 --repeat 5 --max-steps 40
go -C manvi run ./cmd/manvibench --provider local --base-url http://127.0.0.1:8080/v1 \
  --model "<model-id>" --config constrained --tag constrained-ab --seed 0 --repeat 5 --max-steps 40 \
  --strict-tool-decoding
python3 bench/compare.py --tag constrained-ab --reference-config baseline
```

Every local-model cell also records `local_server_version`, and a run whose
server cannot attest one is refused before any episode starts. Ollama
(`/api/version`) and vLLM (`/version`) report a version and need nothing
extra; llama.cpp and LM Studio do not, so `run.py` and `manvibench` stop with
an error naming the two ways on:

- `--local-server-version <ver>` records the version you read off the server
  yourself. It is refused if the server reports a different one.
- `--allow-unversioned-server` opts out and stamps `"unversioned"`, a value
  that never pools with a cell carrying a real version.

Two local cells of a runtime other than Ollama whose versions are both
unrecorded do not pool either. Both flags apply to local models only.

A `--manifest` run stamps `external_suite`, `external_suite_version` and
`external_split_id` from the manifest's top-level fields of the same names
(`manifest`, `unknown` and the manifest's file name when absent).

### API-served arms (Cerebras)

Two hosted models are addressable, in addition to local ollama:

```bash
export CEREBRAS_API_KEY=csk-...        # or a CEREBRAS_API_KEY= line in .env.local
python3 probe.py cerebras:gpt-oss-120b # test the key before spending a grid on it
python3 run.py --model cerebras:gpt-oss-120b --config full --repeat 5 --seed 0 --tag ext
python3 run.py --model cerebras:gemma-4-31b  --config full --repeat 5 --seed 0 --tag ext
```

`probe.py` reports where it looked for the credential, whether the endpoint
accepts it, whether a real tool call round-trips, the usage / reasoning-token /
rate-limit counters, and whether the same seed twice produces the same output
(pilot gate §5.1). It never prints the key. Exit 0 clean, 1 a live failure,
2 no credential found.

`.env.local` is read from this checkout's root **and**, when run from a linked
git worktree, from the main checkout's root — a worktree does not carry the main
checkout's untracked files, so a key at the main root used to be invisible to
every provider.

The `cerebras:` prefix is required and is what routes the request. `gpt-oss-120b`
and `gemma-4-31b` are also local ollama tags, and a bare name that means the
hosted model on one host and a local quantised build on another is exactly what
the protocol stamp exists to prevent. The key is read from the environment or
from `.env.local`; it is never written into an episode.

Each model carries its own serving specification (`mh/model.py`, `MODEL_SPECS`),
so `--num-ctx`, `--num-predict`, `--temperature` and `--top-p` default to the
vendor's documented values rather than to the local suite's. Every local model
still resolves to the suite's historical `32768 / 4096 / 0.6 / 0.95 / top_k 20`,
so no frozen cell changes because this table exists. Anything given on the
command line wins over both, and the resolved values are what the episode's
protocol block records.

| | `cerebras:gpt-oss-120b` | `cerebras:gemma-4-31b` | local default |
|---|---|---|---|
| `num_ctx` | 65,536 | 65,536 | 32,768 |
| `num_predict` | 16,384 | 8,192 | 4,096 |
| `temperature` | 0.6 | **1.0** (vendor's recommendation) | 0.6 |
| `top_p` | 0.95 | 0.95 | 0.95 |
| `top_k` | *not sent* | *not sent* | 20 |
| reasoning | `--think` → effort `medium`, `--no-think` → `low` | `--think` → `medium`, `--no-think` → off (its default) | `think` boolean |
| price | $0.35 / $1M in, $0.75 / $1M out | $0.99 / $1M in, $1.49 / $1M out | GPU-hours |

`num_ctx` is a harness-side guard, not a wire parameter: the endpoint's own
window is 65k on the free trial and 131k on Developer, and 65,536 is the floor
across both. `num_predict` becomes `max_completion_tokens`, which on
`gpt-oss-120b` covers reasoning tokens as well as the answer — that is why its
ceiling is four times the local arms' and not the same number.

**Four declared deviations from the local protocol.** None of them is absorbed
silently; each is either stamped into every episode or announced by the runner.

1. `top_k` is absent from the documented parameter set and is not sent. The
   local arms run at `top_k=20`.
2. Gemma 4 31B runs at `temperature=1.0`, the vendor's recommended starting
   value, against the suite's 0.6. Within-model ablation deltas are unaffected
   (both arms of every paired contrast run at the same temperature); a
   cross-model comparison has to say so.
3. `seed` is documented as best-effort, not as a determinism guarantee, and the
   serving stack behind a fixed model id can change under a run. Measured
   2026-08-25 on `gpt-oss-120b`, the seed does control sampling — same seed
   twice is byte-identical, a different seed differs — so a repeat is a genuine
   seeded replicate *within* a serving stack. What is not guaranteed is that it
   stays so across one. `system_fingerprint` does **not** identify the stack
   (measured: it varies with request content, not with the server build); use
   the fixed-canary check in `paper/extension-cerebras.md` §5.4 instead.
4. Sole tenancy, the GH200 compute envelope, and decode tok/s from ollama do not
   exist for these arms. `decode_tok_s` is instead derived from the provider's
   own `time_info` block, which is its measurement and not ours.

`--reasoning-effort low|medium|high` overrides the mapping above and is recorded
in the protocol stamp; a local model refuses it rather than accepting it and
ignoring it.

**The free trial will not run an experiment.** Its 30k tokens/minute and 1M
tokens/day ceilings are below one episode's appetite; a 429 whose `Retry-After`
exceeds 60 s is refused outright rather than slept through, because that sleep
would come out of `--max-wall` and turn a rate limit into an episode the model
appears to have failed. Use the Developer tier.

### Linux / CUDA (Lambda GH200)

`qwen3.8:27b-mlx` is Apple-only and will not run on NVIDIA. The grid uses the
CUDA/Ollama tags:

| role | tag |
|---|---|
| mid | `qwen3.8:27b` |
| mid (larger, not stronger on this suite) | `hf.co/ornith-ai/Ornith-1.5-35B-A3B-GGUF:Q8_0` |

Capability for the interaction test is the empirical full-harness mean, not
this table. `expand_hard.sh` runs the one-flag ladder on those two models
only, sole tenant, `max_steps=0`.

## Parallelism, and the one shape that is safe

Renting a GPU by the hour makes parallelism tempting. Only one shape of it is
supported, and the others are refused in code rather than discouraged in prose.

```bash
python3 grid.py --models qwen3.8:27b --hard --repeats 20 --seed 0 \
                --tag v2 --parallel 4
```

**One resident model, N cells in flight.** The weights load once; N episodes
decode against them. Every parallel cell carries `--keep-resident` so none of
them evicts the others, and each runner announces the model it holds in
`results/.runners/<pid>.json`.

What is refused, and why:

| | |
|---|---|
| `--parallel` with two models | Each cell calls `unload_all(keep=its own model)` and would evict the other's weights mid-episode. The victim's next `/api/chat` returns 0 tokens, times out, and is scored a failure with nothing in the row naming the cause. Refused by the grid, and again by the runner's lease if you launch by hand. |
| `--parallel` with `--share-gpu` | Two models *and* N episodes contending at once. v1 already recorded what one axis of that did: concurrent Qwen+Ornith starved Qwen's first turn. Refused. |

**`--parallel N` is stamped on every episode as `concurrency`, and it is a
pooling key.** A contended GPU moves wall clock, `--max-wall` scores a fail,
and a cell run four-up is therefore not the same experiment as one run alone
even when every other setting matches. Cells at different `N` will not pool,
and `compare.py` will say so rather than average them.

That last point is the one that costs money if ignored: pick an `N`, measure
that it does not push episodes into `wall_timeout`, and keep it for the whole
grid. Changing `N` partway through splits the grid into two experiments.

A lease whose process is gone is treated as stale and deleted, so a crashed
runner does not lock the box against every later one.

## The one hard rule

The runner evicts every other model before it starts and refuses to run if one is
still resident. On a 64 GB Mac that is a memory fact (a 38 GB Q8 MoE and an 18 GB
dense model cannot coexist). On GH200 it is experimental isolation: every cell
sees the same sole-tenant GPU. Either way it is enforced in code.

This is a **1×GH200** serial agent loop, not a multi-node cluster. GPU-Util
near 100% only means the SM is occupied; it is not saturation. Episode rows
record decode tok/s (ollama `eval_count`/`eval_duration`), power vs 900 W
cap, HBM occupancy, and memory-controller %. A sidecar
`python3 mh/compute.py --out results/compute.jsonl` logs the same envelope
without interrupting a running cell. Do not restart Ollama mid-cell.

## Tasks

Fifteen tasks became nineteen after Qwen 3.8 27B scored 11/11 on the original
suite. The last eight are the high-difficulty tier (`grid.py --hard`).

| task | what makes it hard |
|---|---|
| `binsearch` | off-by-one that makes the second bound search hang, not fail |
| `classfix`  | passing the three visible cases is easy; the contract is the test |
| `ttlcache`  | two interacting bugs: recency never refreshed, expired entries hold capacity |
| `perf`      | needs an algorithmic change, not a micro-optimisation |
| `cryptic`   | the `KeyError` names a symbol in a file that is not the buggy one |
| `multifile` | the fix spans two modules and requires the stale-write insight |
| `envbuild`  | the build names a compiler this machine does not have, plus a C loop bug |
| `parser`    | implement to a written spec, including error cases and escaping |
| `globmatch` | implement fnmatch semantics with no `re`/`fnmatch`, checked on ~2,300 pairs |
| `intervals` | half-open interval algebra, checked against a point-set oracle |
| `navigate`  | wrong totals in a 6-module package; the cause is two files from the symptom |
| `concurrency_race` | deadlock / lost-wakeup in a bounded queue; FIFO and `close()` under contention |
| `ast_transformer` | desugar `async for` / `async with` including break-aclose and aexit suppression |
| `state_machine_fuzz` | incremental binary protocol: CRC, seq, fragments, resync; stateful fuzzer |
| `cache_invalidation_dist` | split-brain cache; heal must not resurrect a deleted key from a stale replica |
| `pratt_parse` | unary vs `^` vs postfix `!`, right-assoc power, integer division toward zero |
| `ot_transform` | concurrent ins/del operational transform; site-id tie-break; convergence |
| `nfa_match` | regex `| * + ? () .` fullmatch with no `re`, checked on hundreds of pairs |
| `json_patch` | RFC 6901/6902 pointer escaping, array `-`, move-into-self, no mutation |

Verification is separate from the visible tests on purpose: `classfix` and `parser`
both pass their visible tests with implementations that are wrong in general.

## Non-cheating invariant

Inherited from this repo's own rules and enforced in `mh/bench.py`:

- protected files are hashed at load and re-checked at verify time; editing or
  deleting a test fails the task and says so,
- the hidden test *file* is copied to a fresh temp directory and run from there,
  so a same-named file inside the sandbox cannot shadow the test itself. This does
  **not** extend to the modules the test imports: the sandbox is put on
  `PYTHONPATH` (it has to be — that is how the test reaches the model's
  solution), which places it ahead of the standard library on `sys.path`. A
  `json.py` or `re.py` written into the sandbox is therefore imported by the
  hidden test in preference to the stdlib module of that name. Nothing currently
  detects that: `tampered()` hashes only the paths a task lists in `protect` (the
  visible test, and `SPEC.md` where there is one), and a file the model newly
  creates is not one of them. This applies to the eighteen `python`-kind tasks;
  `envbuild` is `shell`-kind and runs with an unmodified environment,
- a verifier that could not run returns *failed*, never *passed*,
- the verifier runs at the end of every episode regardless of what the model
  claimed, and its verdict — not the model's `finish` call — is the score.
