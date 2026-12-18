# Study 003: Task-Aware DevMap Tier/Effort Routing and Selective Fan-Out

## 1. Pre-registered hypothesis

Manvi's default sub-agent router (`manvi/agents/route.go`) routes purely by role, write permission, verdict flag, and fan-out width (`BasicFanoutWidth = 4`), sending every write-capable child to `TierHeavy` (`claude-opus-5-5` in `DefaultTierProfile`). Intra-model effort escalation (`manvi/agent/effort.go`) reacts only after repeat or progress refusals and documents a 2.6× token and 1.8× wall-clock penalty from unnecessary reasoning on mechanical edits.

> **Hypothesis:** Replacing static write-to-`TierHeavy` routing with a pre-dispatch DevMap structural complexity gate (`Blast` in `DevCouncil/backend/go_orchestrator/dc/devmap/blast.go`) plus cheap-first tier and effort escalation — paired with selective `N=2` fan-out only on verified high-risk blast edits — will reduce median token spend by **at least 30%** relative to Manvi's current static router and always-frontier baselines while keeping paired pass rate within **2 percentage points** of always-frontier and pre-dispatch DevMap wall-clock overhead at or below **15%**.

### Success metrics

| Metric | Target | Comparator |
|---|---|---|
| Median token spend ratio | `<= 0.70×` (`>= 30%` reduction) | Manvi static `agents/route.go` (`devmap-off`) and `always-frontier` |
| Paired pass-rate delta | `>= -2.0 pp` | `always-frontier` across `>= 20` `manvibench` tasks (`n >= 3` repeats) |
| Statistical gate | `PASS` with zero cell-assembly conflicts | `python3 bench/compare.py --fail-on-noise-floor` |
| Pre-dispatch DevMap overhead | `<= 1.15×` median `wall_s` (`<= +15%`) | Direct dispatch (`devmap-off`) |

## 2. Refutation criteria

The prototype **must be dropped or pivoted** if live head-to-head `manvibench` evaluation (`>= 20` tasks, `n >= 3` repeats per arm) triggers any of the following:

1. **Noise-floor gate failure:** Paired bootstrap 95% confidence intervals fail `bench/compare.py --fail-on-noise-floor` (insufficient repeats, zero-variance degenerate repeats, or control-arm DevMap contamination).
2. **Quality regression:** Paired pass rate drops by more than **2 percentage points** versus `always-frontier`.
3. **Latency regression:** Median wall-clock overhead exceeds **15%** (`wall_s_ratio > 1.15×`) versus direct static dispatch.
4. **Insufficient savings:** Token spend reduction fails to clear the 30% target (`tokens_ratio > 0.70×` or 95% CI crosses `1.0`) versus static routing or `always-frontier`.

## 3. Feature-gated prototype design

All prototype code in `bharathvbcr/Manvi` is gated behind both the opt-in Go build tag `research_task_router` and the runtime environment variable `MANVI_RESEARCH_TASK_ROUTER=1`, with **zero new Go module dependencies** and **zero changes** to default builds (`DefaultTierProfile`, `Route`, `PlanEffort`, and `PlanTierEffort` remain byte-for-byte identical without `-tags research_task_router`).

### Components

- **Pre-dispatch DevMap blast gating (`manvi/agents/research_task_router.go`):**
  - `BlastSignals` mirrors `DevCouncil/backend/go_orchestrator/dc/devmap/blast.go:L27-L82` (`ImpactedFiles`, `ImpactedSymbols`, `AffectedTests`, `MaxDistance`, `Complete`, `UnavailableCount`, `TimedOut`).
  - `RouteTask(ctx DispatchContext, policy TaskRouterPolicy)` routes write-capable, non-verdict sub-agents to `TierLite` (`Mechanical: true`) only when `Complete == true`, `UnavailableCount == 0`, `ImpactedFiles <= 2`, `ImpactedSymbols <= 6`, `MaxDistance <= 1`, and `AffectedTests >= 1`.
  - High-blast, untested, or incomplete-blast writes stay on `TierHeavy`.
  - Absent (`Blast == nil`), timed-out (`Blast.TimedOut == true`), or disabled (`MANVI_RESEARCH_TASK_ROUTER != "1"`) calls fall back strictly to static `Route` with `FanoutN = 1`.
  - Every decision enforces `role.Ceiling()` (falling back to `PermissionCeiling()`) and never routes or escalates any child to `TierMain`.
- **Coordinated effort & at-most-once tier escalation (`manvi/agent/research_task_effort.go`, `manvi/agents/research_task_router.go`):**
  - `PlanMechanicalTierEffort` starts mechanical write children at a low effort rung (`"low"` when supported, preserving any lower explicit rung such as `"none"`) and caps effort escalation to at most one rung via `PlanTierEffort`.
  - `CoordinatedEscalator` climbs effort (on repeat/progress refusal) or tier along `agents.Tiers()` (on verification failure or exhausted effort) **at most once**, skipping duplicate models via `TierSpec.Same` so the harness never re-runs the identical model on a cold cache.
- **Selective fan-out gate (`SelectiveFanoutWidth`):**
  - Runs `N = 1` by default for all children.
  - Triggers `N = 2` parallel candidates only for write-capable, non-verdict children when `HasVerifier == true` and DevMap blast exceeds high-risk thresholds (`ImpactedFiles >= 5 || ImpactedSymbols >= 12 || MaxDistance >= 3`).

## 4. Reproducing head-to-head `manvibench` arms

The 5-arm comparison covers at least 20 tasks (`bench/tasks/` + `bench/tasks-devmap/`) at `n >= 3` repeats per arm:

1. **`devmap-off` (static router):** Current Manvi `agents/route.go` behavior (`MANVI_RESEARCH_TASK_ROUTER=0`, `--devmap-mode off`).
2. **`devmap-on` (DevMap task router prototype):** Built with `-tags research_task_router`, `MANVI_RESEARCH_TASK_ROUTER=1`, `--devmap-mode on` (SHA-256 pinned `devmap`).
3. **`always-cheap`:** Write sub-agents pinned to `TierLite` (`claude-sonnet-5-5`).
4. **`always-frontier`:** All sub-agents pinned to `TierHeavy` (`claude-opus-5-5`).
5. **`uniform-bon2`:** Uniform Best-of-N (`N=2`) across all write sub-agents.

```bash
# 1. Verify unit tests under both default and research-gated builds
go -C manvi test -count=1 ./agents/... ./agent/...
go -C manvi test -count=1 -tags research_task_router ./agents/... ./agent/...

# 2. Run paired live manvibench arms (>= 20 tasks, n >= 3 repeats, pinned seeds)
DEVMAP_SHA=$(shasum -a 256 /path/to/devmap | awk '{print $1}')

MANVI_RESEARCH_TASK_ROUTER=0 go -C manvi run ./cmd/manvibench \
  --tasks-dir bench/tasks --provider anthropic --model claude-opus-5-5 \
  --config devmap-off --devmap-mode off --repeat 3 --seed 0 --tag study003-live

MANVI_RESEARCH_TASK_ROUTER=1 go -C manvi run -tags research_task_router ./cmd/manvibench \
  --tasks-dir bench/tasks --provider anthropic --model claude-opus-5-5 \
  --config devmap-on --devmap-mode on --devmap-bin /path/to/devmap \
  --devmap-sha256 "$DEVMAP_SHA" --repeat 3 --seed 0 --tag study003-live

# 3. Analyze paired bootstrap 95% CIs and enforce identical-repeat noise-floor gate
python3 bench/compare.py --tag study003-live --fail-on-noise-floor \
  --json-out bench/results/study003-live.json
```

## 5. Offline 20×3 pipeline verification fixtures (not live model data)

Because live LLM provider credentials (`ANTHROPIC_API_KEY`, etc.) and a live `devmap` binary are not available in the offline CI sandbox, five replay-provider pipeline fixture cells (`20 tasks × 3 repeats = 60 episodes/arm`, `300 episodes` total) and their `bench/compare.py --fail-on-noise-floor` output are committed under `bench/testdata/study-003-task-router-pipeline/`:

- `replay-study003__devmap-off__study003-v1/summary.json` (static router control)
- `replay-study003__devmap-on__study003-v1/summary.json` (DevMap task router treatment)
- `replay-study003__always-cheap__study003-v1/summary.json`
- `replay-study003__always-frontier__study003-v1/summary.json`
- `replay-study003__uniform-bon2__study003-v1/summary.json`
- `comparison.json`

> **Important:** Following Manvi's benchmark-honesty policy (`docs/research/devmap-agent-lift.md` §5, `changelog.d/071`), these fixtures come from scripted `provider: "replay"` data — **not** from live frontier model runs. They do **not** validate or refute the live-model hypothesis; they verify only that the 5-arm, 20-task × 3-repeat `manvibench` -> `bench/compare.py --fail-on-noise-floor` pipeline assembles with zero cell-assembly conflicts, zero degenerate intervals, and valid paired bootstrap 95% CIs.

| Pipeline fixture arm (`replay-study003`, `n=3`, 20 tasks) | Pass rate [95% CI] | Total prompt + output tokens |
|---|---:|---:|
| `always-cheap` | 76.7% `[75.0, 80.0]` | 637,185 |
| `devmap-off` (static router) | 93.3% `[90.0, 95.0]` | 1,261,825 |
| `always-frontier` | 93.3% `[90.0, 95.0]` | 1,385,451 |
| `devmap-on` (DevMap task router) | 91.7% `[90.0, 95.0]` | 776,036 |
| `uniform-bon2` | 95.0% `[90.0, 100.0]` | 2,590,425 |

Paired `devmap-on` vs `devmap-off` pipeline check (`python3 bench/compare.py --tag study003-v1 --fail-on-noise-floor`):
- Cell-assembly conflicts: **0**
- Paired pass-rate delta: `-1.7 pp [-5.0, +0.0]`
- Paired tokens ratio: `0.615× [0.609, 0.624]`
- Paired `wall_s` ratio: `1.055× [1.048, 1.058]`
- Paired cost ratio: `0.603× [0.595, 0.613]`
- Identical-repeat noise-floor gate: **`PASS`** (`adoption: 60/60 episodes`, `0` control-arm calls)

## 6. Decision: **Iterate** (pending live multi-model `manvibench` execution)

**Status:** **ITERATE** — keep behind `-tags research_task_router` and `MANVI_RESEARCH_TASK_ROUTER=1`; do **not** promote to default routing yet.

**Rationale:**
1. The feature-gated router, coordinated effort/tier escalation, `TierSpec.Same` deduplication, ceiling/non-`TierMain` guardrails, selective `N=2` fan-out gate, and `MANVI_RESEARCH_TASK_ROUTER=0` bypass are implemented and verified by unit tests with zero impact on default Manvi builds.
2. The 5-arm, 20-task × 3-repeat `bench/compare.py --fail-on-noise-floor` statistical pipeline passes with zero cell-assembly conflicts on offline replay fixtures.
3. Live frontier/lite model execution against real `devmap blast` outputs has not yet been run in this offline sandbox. Under Study 003's pre-registered refutation criteria, an **Adopt** decision requires live `manvibench` cells (`n >= 3`, `>= 20` tasks) clearing `tokens_ratio <= 0.70×`, `Δpass >= -2.0 pp` vs `always-frontier`, `wall_s_ratio <= 1.15×`, and `--fail-on-noise-floor PASS`. If live runs violate any of those four bounds, **Drop** the prototype and delete the `research_task_router`-tagged files.
