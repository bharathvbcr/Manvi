# DevMap Agent Lift Evaluation

## 1. Pre-stated claim

> **Claim:** Installing and indexing DevMap inside a coding agent's workspace reduces total token consumption and wall-clock time (`wall_s`) without degrading task pass rates or breaking repository regression suites across multi-language codebases.

## 2. Refuting result (preregistered study `cl-main`)

The preregistered controlled A/B/C evaluation (`cl-main`, 162 runs: 9 tasks × 3 arms × 6 repeats, originally recorded in `bharathvbcr/DevCouncil: benchmarks/agenttokens/PREREG.md`) **refutes** the pre-stated claim:

| Comparison (8 caller tasks) | Tokens ratio (95% CI) | Cost ratio (95% CI) | DevMap adoption | Verdict |
|---|---|---|---|---|
| **P / V** (shipped plugin vs. vanilla) | **1.259×** `[1.15, 1.37]` | **1.487×** `[1.37, 1.61]` | **0 / 54** (0.0%) | **Refuted** — higher tokens and +48.7% cost with zero tool usage |
| **F / V** (agent build vs. vanilla) | **0.917×** `[0.80, 1.07]` | **1.156×** `[1.08, 1.23]` | 33 / 48 (68.8%) | **Refuted** — no detectable token saving (CI crosses 1.0); +15.6% cost |
| **F / P** (agent build vs. shipped plugin) | **0.728×** `[0.63, 0.85]` | **0.777×** `[0.72, 0.84]` | — | Internal product improvement only; still above vanilla cost |

Key findings behind the refutation:
1. **Zero shipped-plugin adoption:** Arm P connected `plugin:devmap:devmap` (21 tools), yet the agent invoked DevMap in **0 of 54 runs** while paying **1.487×** vanilla dollar cost due to always-loaded context overhead.
2. **Cache-write overhead outweighs turn savings:** Even where arm F used fewer total tokens on 5 of 8 tasks, higher prompt-cache write volume (9.7–13.7k vs. 6.9–9.6k tokens/run) made dollar cost **1.156×** vanilla across 7 of 8 tasks.
3. **Redundant verification calls:** On tasks such as `truncaterunes`, the agent ran `devmap impact` and then immediately ran `grep`/`awk` over the same symbols, adding steps instead of replacing them.

## 3. Why evaluation was unified into `manvibench`

The legacy `DevCouncil/benchmarks/agenttokens/` harness had five structural limitations that prevented broader, reproducible lift evaluation:

1. **Single-model lock-in:** Hardcoded one Claude Code CLI binary and model (`claude-sonnet-5-5`).
2. **Owner-repo bias:** Tested only 4 owner-authored repositories (`DevCouncil`, `Manvi`, `GitPulse`, `Jarvis`).
3. **No repository regression gate:** `gradeEdit` discarded agent test edits and ran only 1–2 targeted test functions instead of repository-level regression suites.
4. **Missing wall-clock statistics:** `Row.WallS` was recorded per run but dropped from pooled bootstrap summaries.
5. **Uncommitted artifacts:** Results lived outside git under `~/.local/share/dc-agent-bench`.

DevMap lift evaluation is now unified inside `bharathvbcr/Manvi`'s `manvibench` harness (`manvi/cmd/manvibench/`):

- **Single multi-provider CLI:** `--devmap-mode=off|on`, `--devmap-bin`, and `--devmap-sha256` work across all supported Manvi providers (`anthropic`, `gemini`, `xai`, `local`, `labs`, `bedrock`).
- **OS containment preserved:** `ContainmentProvesItself` runs before both arms on Linux (`bwrap`) and macOS (`sandbox-exec`). Control arms (`--devmap-mode=off`) strip `.devmap/`, `.devcouncil/`, `.mcp.json`, `AGENTS.md`, `CLAUDE.md`, and deny host `devmap` binaries.
- **Multi-language in-tree fixtures:** `bench/tasks-devmap/` holds a Go fixture (`ext-go-semver`) and a Python fixture (`ext-py-urlnorm`). Both are small modules written in this repository for the benchmark; they are not copies of an upstream repository, so they carry no upstream URL or commit. (An earlier draft named `Masterminds/semver` and `urllib3/urllib3` commits for them; GitHub reports neither commit exists in those repositories, so the claim was removed.)
- **Hidden + repository regression grading:** `python3 -m mh.bench verify` executes both hidden tests and `regression_commands` under OS containment and fails the episode whenever either suite fails.
- **Statistical lift & noise-floor gate:** `bench/compare.py` computes paired per-repeat bootstrapped ratios for `wall_s`, total tokens, cost (when present), and pass rate, and enforces an identical-repeat noise-floor gate (`--fail-on-noise-floor`) that refuses zero-variance or sub-noise-floor lift claims.

## 4. Reproducing paired DevMap arms in `manvibench`

```bash
# Control arm (DevMap off)
go -C manvi run ./cmd/manvibench \
  --tasks-dir bench/tasks-devmap \
  --provider anthropic \
  --model <model> \
  --config devmap-off \
  --devmap-mode off \
  --repeat 5 \
  --tag devmap-lift-v1

# Treatment arm (DevMap on, SHA-256 pinned)
DEVMAP_SHA=$(shasum -a 256 /path/to/devmap | awk '{print $1}')
go -C manvi run ./cmd/manvibench \
  --tasks-dir bench/tasks-devmap \
  --provider anthropic \
  --model <model> \
  --config devmap-on \
  --devmap-mode on \
  --devmap-bin /path/to/devmap \
  --devmap-sha256 "$DEVMAP_SHA" \
  --repeat 5 \
  --tag devmap-lift-v1

# Paired statistical comparison with identical-repeat noise-floor gate
python3 bench/compare.py --tag devmap-lift-v1 --fail-on-noise-floor --json-out bench/results/devmap-lift-v1.json
```

## 5. Pipeline fixtures

Two replay-provider `manvibench` cells and their `bench/compare.py` output are committed as pipeline fixtures under `bench/testdata/devmap-agent-lift-pipeline/`:

- `bench/testdata/devmap-agent-lift-pipeline/replay-devmap-parity__devmap-off__parity-v1/summary.json`
- `bench/testdata/devmap-agent-lift-pipeline/replay-devmap-parity__devmap-on__parity-v1/summary.json`
- `bench/testdata/devmap-agent-lift-pipeline/comparison.json`

They come from scripted replay episodes, not from a live model, so they are not a study result and say nothing about DevMap lift. They show only that the `manvibench` -> `mh.bench verify` (hidden + regression) -> `bench/compare.py` pipeline produces the expected fields (`wall_s`, token, cost and pass-rate ratios, and the identical-repeat noise-floor gate) without host paths, secrets or API keys.

## 6. Status of the legacy harness

`bharathvbcr/DevCouncil: benchmarks/agenttokens/` is **not deprecated** by this change. It is to be marked deprecated only once DevCouncil #551 merges; until then it remains the harness of record, and `benchmarks/agenttokens/PREREG.md` remains the record of the `cl-main` refutation.
