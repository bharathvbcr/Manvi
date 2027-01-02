# MANVI Research Ledger

Every experimental code path in MANVI must be bound to a tracked research study
in this directory and registered in [`ledger.json`](ledger.json), which conforms
to [`contracts/research-ledger.schema.json`](../../contracts/research-ledger.schema.json)
(mirrored in DevCouncil at `protocols/research-ledger/v1.schema.json`).

## Reserved experimental namespaces

- **Environment variables**: `MANVI_EXP_<TOPIC>` (all new runtime experimental toggles in Go or Rust).
- **Cargo features**: `exp-<topic>` in `crates/*/Cargo.toml` and `native/*/Cargo.toml` manifests. All `exp-*` features **must remain disabled** in `default` features so release builds never activate unverified prototypes.

## Lifecycle

1. **Add an experiment**: Create `docs/research/<topic>.md` with the five required sections below, register it in `docs/research/ledger.json` (`status: "proposed"` or `"active"`), and gate the code behind `MANVI_EXP_<TOPIC>` or Cargo feature `exp-<topic>`.
2. **Evaluate**: Record baseline comparisons and refuting results in the study file.
3. **Graduate or retire**: Update `status` to `"adopt"` or `"drop"`, remove the `MANVI_EXP_*` / `exp-*` flag from code, and run `npm run check:research-ledger` to verify no dangling flags remain.

## Required study sections

Every `docs/research/<topic>.md` file must include these headings:

- `## Pre-stated hypothesis`
- `## Refuting result`
- `## Baseline comparison`
- `## Decision`
- `## Owning-loop handover spec`

## Registered studies

| Study ID | Flag | Kind | Status | Study |
|---|---|---|---|---|
| `local-model-constrained-tools` | `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS` | `env` | `active` | [`local-model-constrained-tools.md`](local-model-constrained-tools.md) |
| `claim-verification` | `MANVI_EXP_CLAIM_VERIFY` | `env` | `iterate` | [`claim-verification.md`](claim-verification.md) |
| `task-router` | `MANVI_EXP_TASK_ROUTER` (`//go:build research_task_router`) | `env` | `iterate` | [`task-router.md`](task-router.md) |
| `affected-tests-gate` | `MANVI_EXP_AFFECTED_TESTS_GATE` | `env` | `drop` | [`affected-tests-gate.md`](affected-tests-gate.md) ([round-2 results](2027-01-01-affected-tests-gate-round2-results.md)) |
| `review-dependent-code` | `MANVI_EXP_REVIEW_DEPENDENT_CODE` | `env` | `iterate` | [`review-dependent-code.md`](review-dependent-code.md) |
