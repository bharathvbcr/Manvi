# Research Study: Task-Aware DevMap Tier/Effort Routing and Selective Fan-Out (`MANVI_EXP_TASK_ROUTER=1`)

- **Study ID**: `task-router`
- **Repository**: `Manvi`
- **Flag**: `MANVI_EXP_TASK_ROUTER` (opt-in env var; compiled only with `-tags research_task_router`)
- **Code references**: `manvi/agents/research_task_router.go`, `manvi/agent/research_task_effort.go`, `manvi/devcouncil/research_task_router.go`, `manvi/cmd/manvi/research_task_router.go`, `manvi/cmd/manvibench/research_task_router.go`
- **Preregistered record (frozen)**: [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md)
- **Status**: `iterate`
- **Owning loop**: `manvi-agent-routing`

## Build and invocation (`MANVI_EXP_TASK_ROUTER=1`)

Use the live flag `MANVI_EXP_TASK_ROUTER=1` (registered in `docs/research/ledger.json`; do not copy stale flag names from the frozen preregistered record) together with the `-tags research_task_router` build tag:

```bash
# Build manvi / manvibench with Study 003 task-router wiring enabled
CGO_ENABLED=0 go -C manvi build -tags research_task_router -o /tmp/manvi-task-router ./cmd/manvi
CGO_ENABLED=0 go -C manvi build -tags research_task_router -o /tmp/manvibench-task-router ./cmd/manvibench

# Run end-to-end integration tests for dispatch, placement, escalation, and manvibench wiring
CGO_ENABLED=0 TMPDIR=/dev/shm go -C manvi test -count=1 -tags research_task_router \
  ./agents/... ./agent/... ./devcouncil/... ./cmd/manvi/... ./cmd/manvibench/...

# Control arm (static routing, DevMap off, 0 devmap invocations)
# manvibench refuses --task-router-* models here, because static routing ignores them
MANVI_EXP_TASK_ROUTER=0 /tmp/manvibench-task-router \
  --bench-root bench --tasks-dir bench/tasks-devmap \
  --config devmap-off --devmap-mode off --repeat 3 --tag study003-ab ...

# Treatment arm (task-aware routing + bounded pre-dispatch devmap blast + selective N=2 fan-out)
MANVI_EXP_TASK_ROUTER=1 /tmp/manvibench-task-router \
  --bench-root bench --tasks-dir bench/tasks-devmap \
  --config devmap-on --devmap-mode on --devmap-bin /path/to/devmap --devmap-sha256 <sha256> \
  --repeat 3 --tag study003-ab \
  --task-router-lite-model <lite-model> --task-router-heavy-model <heavy-model> ...

# Compare paired arms with noise-floor and control-arm contamination gate
python3 bench/compare.py --tag study003-ab --fail-on-noise-floor
```

When `-tags research_task_router` is omitted, default builds compile the `!research_task_router` no-op stubs and preserve static routing byte-for-byte. When `-tags research_task_router` is enabled but `MANVI_EXP_TASK_ROUTER` is unset or `"0"`, dispatch, child placement, escalation, and `manvibench` fall back strictly to static routing with `FanoutN = 1` and zero pre-dispatch `devmap` invocations.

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

Offline pipeline verification on 5-arm replay fixtures (`20 tasks x 3 repeats = 300 episodes` under `bench/testdata/study-003-task-router-pipeline/`, documented in [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md) §5) passes `bench/compare.py --fail-on-noise-floor` with zero cell-assembly conflicts. Because those fixtures use scripted `provider: "replay"` data rather than live model runs, they verify pipeline mechanics only and do not validate or refute the live-model hypothesis.

### Zero-spend local `manvibench` A/B wiring study with real `devmap` (`bench/tasks-devmap`, `n=3`)

After fixing all three Study 003 wiring defects — replacing hardcoded `--since HEAD` with prompt-derived `--at <path[:line]>` / branch base-ref `--since` queries (`manvi/devcouncil/research_task_router.go`), wiring `req.FanoutN == 2` into `runFanout` with isolated worktrees, verifier scoring, and combined `SubAgentUsage`/`SubAgentAdmitter` accounting (`manvi/devcouncil/subagent_tools.go`, `manvi/devcouncil/research_task_router.go`), and adding `--task-router-lite-model` / `--task-router-heavy-model` flags so non-Anthropic providers preserve distinct `TierLite` and `TierHeavy` specs (`manvi/cmd/manvibench/main.go`, `manvi/cmd/manvibench/research_task_router.go`) — we verified end-to-end mechanics against a **real** `devmap` binary (no shell stubs) in both Go integration tests (`DEVMAP_BIN=... go -C manvi test -tags research_task_router ./devcouncil ./cmd/manvibench`) and a paired `devmap-off` (`MANVI_EXP_TASK_ROUTER=0`) vs `devmap-on` (`MANVI_EXP_TASK_ROUTER=1`) A/B run on `bench/tasks-devmap` (`ext-go-semver`, `ext-py-urlnorm`, `n = 3` repeats, `6` paired episodes per arm) against a deterministic loopback OpenAI-compatible HTTP server (`127.0.0.1`, `$0.00` spend):

| Arm | `MANVI_EXP_TASK_ROUTER` | Pass rate (`n=3`) | Total tokens (6 eps) | DevMap adoption (explicit / pre-dispatch `blast --at`) | Control-arm contamination | `bench/compare.py --fail-on-noise-floor` |
| --- | --- | --- | --- | --- | --- | --- |
| `devmap-off` (control) | `0` | `4/6` (`66.7%`) | `8,318` | `0/6` (`0 / 0`) | `0` (`devmap_invocations_off = 0`) | — |
| `devmap-on` (treatment) | `1` | `6/6` (`100.0%`) | `14,209` (`1.708x` `[1.371, 1.956]`) | `6/6` (`6 / 6`) | — | **`PASS`** (`gate = PASS`) |

- Real `devmap blast --at` queries ran before every `devmap-on` write sub-agent dispatch while `devmap-off` executed `0` `devmap` invocations (`0` control-arm contamination).
- On `ext-go-semver` (`compare.go:29`), real `devmap blast --at` reported `MaxDistance = 4` (`>= FanoutHighRiskDistance = 3`) with `AffectedTests = 2`, which triggered selective `N=2` fan-out across two isolated worktrees per repeat (explaining the `1.708x` token ratio on this 2-task suite). On `ext-py-urlnorm` (`urlnorm/normalize.py:9`), real `devmap blast --at` reported `MaxDistance = 2` (due to Python test-class containment at hop 2) and routed to `TierHeavy` (`N=1`). In the real-`devmap` Go integration suite (`pkg/leaf.go:3`, `MaxDistance = 1`, `AffectedTests = 1`), low-blast writes routed to `TierLite` and escalated to `TierHeavy` via `NextEscalationTier` on refusal.
- **Honesty caveat**: Live open-weights or frontier model weights are not installed in this sandbox, so this paired A/B used a deterministic loopback server at `$0.00` spend. It verifies real `devmap` blast wiring, selective `N=2` worktree fan-out, distinct lite/heavy tier switching, control-arm isolation, and `bench/compare.py --fail-on-noise-floor`, but does **not** validate or refute the live-model 30% token-reduction hypothesis. Live local open-weights or owner-approved paid evaluation remains required for a final `adopt` or `drop` decision.

## Decision

**Status: `iterate` (opt-in, default-off).**

Keep the Study 003 prototype gated behind `-tags research_task_router` and `MANVI_EXP_TASK_ROUTER=1` with zero impact on default builds. Do not promote to default routing until owner-approved live multi-model `manvibench` runs (`>= 20` tasks, `n >= 3` repeats) satisfy all four preregistered criteria in [`003-task-aware-routing-and-selective-fanout.md`](003-task-aware-routing-and-selective-fanout.md).

## Owning-loop handover spec

- **Owner**: `manvi-agent-routing` (`manvi/agents/research_task_router.go`, `manvi/agent/research_task_effort.go`).
- **Graduation (`adopt`)**: Run owner-approved live `manvibench` arms against real `devmap blast` outputs, record results clearing all four preregistered bounds, remove `MANVI_EXP_TASK_ROUTER` and `-tags research_task_router`, and update `docs/research/ledger.json` to `adopt`.
- **Retirement (`drop`)**: If live runs trigger any refutation criterion, update `docs/research/ledger.json` to `drop` and delete the `research_task_router`-tagged files so `npm run check:research-ledger` reports zero dangling flags or tags.
- **Guardrails**: Keep default builds unchanged, enforce `role.Ceiling()` and `TierMain` exclusion, and never edit the frozen preregistered record in `docs/research/003-task-aware-routing-and-selective-fanout.md`.
