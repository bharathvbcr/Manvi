# Verification-Gate Cloud Study Addendum (2026-12-18)

This dated addendum accompanies the preregistered study in
[`verification-gate-lift.md`](verification-gate-lift.md) (which remains
unmodified as the canonical preregistered baseline) and records the pre-flight
budget-gate wrapper (`bench/cloud_study.py`), owner-approval protocol, Study 1
execution status, and Study 2 queueing contract.

## Pre-stated hypothesis

Enabling Manvi's production end-of-turn verification sensor and `dcverify`
rigor gates (`--end-of-turn-check --dcverify-gate --post-turn-max-bounces 2`)
on a frontier cloud model (`anthropic` or `gemini`) across the 5-task Go,
Python, and Rust corpus (`bench/tasks_verify_gate/`) at `--repeat 5` and
`--max-steps 30` will:

1. Raise paired hidden-test pass rate by at least **+10.0 percentage points**
   over an identical ungated `control` cell;
2. Record **0 silent gate degradations** (`manvi.loop.sensor_verdict == "degraded"`
   or empty `sensor_verdict` on a mutating turn); and
3. Keep median per-episode verification overhead below **500 ms per episode**.

## Refuting result

Per [`verification-gate-lift.md`](verification-gate-lift.md), Study 1 is
refuted (`drop`) if any of the following hold on paired `control` vs. `gated`
cells at `--repeat 5`:

- Paired pass-rate delta (`gated - control`) is $\le 0.0$ percentage points;
- The 95% paired bootstrap confidence interval reported by
  `python3 bench/compare.py --tag <tag> --reference-config control --fail-on-noise-floor --json-out <path>`
  includes $0$;
- `bench/compare.py --fail-on-noise-floor` rejects the delta; or
- Any episode in the `gated` cell records a silent gate degradation.

## Baseline comparison

### Live execution status: Pending owner budget approval (0 live API calls executed)

No paid cloud model or API calls were executed in this change because no signed
owner-approval record or cloud API credentials exist in the sandbox. Live cell
metrics, measured noise floor, and verification overhead spread will be
populated only from an owner-approved live run via `bench/cloud_study.py`.

| Metric | Prior Replay Wiring Check (`verification-gate-lift.md`) | Live Study 1 (`--repeat 5`, `tasks_verify_gate`) |
| :--- | :--- | :--- |
| Model / provider | Deterministic `replay.Provider` (wiring only) | *Pending owner approval (`anthropic` or `gemini`)* |
| Corpus | 5 tasks (`go_config_merger`, `go_retry_queue`, `py_rate_limiter`, `py_webhook_signer`, `rs_ledger_reconcile`) | Same 5 tasks (`bench/tasks_verify_gate/`) |
| Episodes | 15 control + 15 gated (`--repeat 3`) | 25 control + 25 gated (`--repeat 5`, 50 total) |
| Paired pass-rate delta (95% CI) | Not applicable (scripted fixture) | *Pending live run* |
| Silent gate degradations | 0 / 15 | *Pending live run (must be 0 / 25)* |
| Verification overhead spread | 108.7 ms/ep single sweep (no spread) | *Pending live run (target median < 500 ms/ep)* |
| Pre-flight cost estimate | $0.00 | ~$17.50 (`anthropic` conservative $0.35/ep) or ~$10.00 (`gemini` conservative $0.20/ep); bounded by signed `cap_usd` |

### Study 2 queueing (DevMap lift)

Study 2 (DevMap lift on a pinned third-party `--manifest` comparing against the
`cl-main` baseline in [`devmap-agent-lift.md`](devmap-agent-lift.md)) is
**strictly queued behind a separate owner-approval record** (`"study": "devmap-lift"`).
`bench/cloud_study.py` fails closed on any approval file that attempts to
combine Study 1 and Study 2 into a single budget or reuse a Study 1 approval
for Study 2.

## Decision

- **Current verdict**: `pending-owner-approval` (infrastructure ready; 0 live
  cloud API calls made).
- **Post-run decision rule** (computed automatically in
  `<results-dir>/<tag>__budget_ledger.json` by `bench/cloud_study.py`):
  - `adopt`: paired pass-rate delta $\ge +10.0$ pp, 95% CI strictly above $0$,
    noise-floor gate passed, 0 silent degradations, and median verification
    overhead $< 500$ ms/episode.
  - `iterate`: statistically positive lift clearing the noise floor with 0
    silent degradations, but delta $< +10.0$ pp or overhead $\ge 500$ ms/episode.
  - `drop`: any refutation criterion triggered.

## Owning-loop handover spec

- **Owning loop**: `manvi-verification-gate` (Study 1) and `manvi-devmap-lift`
  (Study 2, queued behind a separate approval).
- **Guardrails enforced by `bench/cloud_study.py`**:
  - Fail-closed owner approval JSON matching `study`, `tag`, `provider`,
    `model`, `repeat`, and `cap_usd`.
  - Repeat-by-repeat execution (`--repeat 1 --rep-offset <r>`) checking both
    `per_run_cap_usd` and cumulative `cap_usd` before and after each cell run
    (exit `3` on clean budget halt).
  - OS containment always enabled (`--allow-uncontained` forbidden).
  - `dcverify` health probe (`--version`) required before Study 1 starts.
  - Sanitized spend ledger JSON (`<tag>__budget_ledger.json`) with zero API
    keys, transcripts, or host paths.
- **Exact owner-approved execution steps (Study 1)**:

```bash
# 1. Generate an unsigned template approval file for owner review
python3 bench/cloud_study.py \
  --emit-template-approval /tmp/study1-approval.json \
  --study verify-gate \
  --tag verify-gate-live-20261218 \
  --provider anthropic \
  --model <approved-model-id> \
  --repeat 5 \
  --cap-usd 25.00

# 2. Owner reviews estimate, replaces approved_by / approved_at, and saves signed file.
# 3. Pre-flight dry-run (verifies approval, dcverify health, and containment; 0 API calls)
python3 bench/cloud_study.py \
  --approval /tmp/study1-approval.json \
  --dcverify-bin /path/to/dcverify \
  --dry-run

# 4. Execute Study 1 under hard USD cap (runs control + gated at --repeat 5 and compare.py)
python3 bench/cloud_study.py \
  --approval /tmp/study1-approval.json \
  --study verify-gate \
  --tag verify-gate-live-20261218 \
  --provider anthropic \
  --model <approved-model-id> \
  --repeat 5 \
  --cap-usd 25.00 \
  --dcverify-bin /path/to/dcverify \
  --compare-out bench/results/verify-gate-live-20261218__compare.json
```

After the live run completes, commit the sanitized cell summaries,
`compare.py` JSON output, spend ledger, and update this addendum's live table
and `Decision` section with the resulting `adopt`, `iterate`, or `drop`
verdict.
