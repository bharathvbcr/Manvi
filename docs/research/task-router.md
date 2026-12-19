# Research Study: Task-Aware DevMap Tier/Effort Routing and Selective Fan-Out (`MANVI_EXP_TASK_ROUTER=1`)

- **Study ID**: `task-router`
- **Repository**: `Manvi`
- **Flag**: `MANVI_EXP_TASK_ROUTER` (opt-in env var; compiled only with `-tags research_task_router`)
- **Code references**: `manvi/agents/research_task_router.go`, `manvi/agent/research_task_effort.go`
- **Preregistered record (frozen)**: [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md)
- **Status**: `iterate`
- **Owning loop**: `manvi-agent-routing`

## Pre-stated hypothesis

As preregistered in [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md) (§1), replacing static write-to-`TierHeavy` sub-agent routing (`manvi/agents/route.go`) with a pre-dispatch DevMap structural complexity gate (`BlastSignals`) plus cheap-first tier/effort escalation and selective `N=2` fan-out on verified high-risk blast edits will reduce median token spend by at least **30%** (`tokens_ratio <= 0.70x`) relative to static routing and always-frontier baselines while keeping paired pass rate within **2 percentage points** (`delta >= -2.0 pp`) of always-frontier and pre-dispatch DevMap wall-clock overhead at or below **15%** (`wall_s_ratio <= 1.15x`).

## Refuting result

Per the preregistered refutation criteria in [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md) (§2), the prototype must be dropped or pivoted if live head-to-head `manvibench` evaluation (`>= 20` tasks, `n >= 3` repeats per arm) triggers any of:

1. Noise-floor gate failure in `python3 bench/compare.py --fail-on-noise-floor` (insufficient repeats, zero-variance degenerate repeats, or control-arm DevMap contamination).
2. Paired pass-rate drop greater than **2.0 percentage points** versus `always-frontier`.
3. Median wall-clock overhead exceeding **15%** (`wall_s_ratio > 1.15x`) versus direct static dispatch.
4. Token spend reduction failing to clear **30%** (`tokens_ratio > 0.70x` or 95% CI crosses `1.0`) versus static routing or `always-frontier`.

## Baseline comparison

Default Manvi builds omit `-tags research_task_router` entirely and keep `Route`, `DefaultTierProfile`, `PlanEffort`, and `PlanTierEffort` byte-for-byte unchanged. Even in `-tags research_task_router` builds, setting `MANVI_EXP_TASK_ROUTER` to anything other than `"1"` (or leaving it unset) falls back strictly to static `Route` with `FanoutN = 1`.

Offline pipeline verification on 5-arm replay fixtures (`20 tasks x 3 repeats = 300 episodes` under `bench/testdata/study-003-task-router-pipeline/`, documented in [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md) §5) passes `bench/compare.py --fail-on-noise-floor` with zero cell-assembly conflicts. Because those fixtures use scripted `provider: "replay"` data rather than live model runs, they verify pipeline mechanics only and do not validate or refute the live-model hypothesis. Live paid `manvibench` evaluation remains out of scope until owner approval for API spend is granted.

## Decision

**Status: `iterate` (opt-in, default-off).**

Keep the Study 003 prototype gated behind `-tags research_task_router` and `MANVI_EXP_TASK_ROUTER=1` with zero impact on default builds. Do not promote to default routing until owner-approved live multi-model `manvibench` runs (`>= 20` tasks, `n >= 3` repeats) satisfy all four preregistered criteria in [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md).

## Owning-loop handover spec

- **Owner**: `manvi-agent-routing` (`manvi/agents/research_task_router.go`, `manvi/agent/research_task_effort.go`).
- **Graduation (`adopt`)**: Run owner-approved live `manvibench` arms against real `devmap blast` outputs, record results clearing all four preregistered bounds, remove `MANVI_EXP_TASK_ROUTER` and `-tags research_task_router`, and update `docs/research/ledger.json` to `adopt`.
- **Retirement (`drop`)**: If live runs trigger any refutation criterion, update `docs/research/ledger.json` to `drop` and delete the `research_task_router`-tagged files so `npm run check:research-ledger` reports zero dangling flags or tags.
- **Guardrails**: Keep default builds unchanged, enforce `role.Ceiling()` and `TierMain` exclusion, and never edit the frozen preregistered record in `docs/research/003-task-aware-routing-and-selective-fanout.md`.
