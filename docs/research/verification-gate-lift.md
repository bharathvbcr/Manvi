# Verification-Gate Lift Study (`manvibench` End-of-Turn + `dcverify` Ablation)

## 1. Pre-stated claim

Enabling Manvi's production end-of-turn verification sensor and `dcverify` rigor gates (`--end-of-turn-check --dcverify-gate --post-turn-max-bounces 2`) on the 5-task multi-language regression corpus (`bench/tasks_verify_gate/`, spanning Go, Python, and Rust) produces:

1. **Pass-rate lift**: a paired hidden-test pass-rate improvement of at least **+10.0 percentage points** ($\Delta = \text{pass\_rate}_{\text{gated}} - \text{pass\_rate}_{\text{control}} \ge +10.0\%$) over an otherwise identical ungated control cell at `--repeat >= 3`.
2. **Fail-closed gate integrity**: **0 silent gate degradations** (`sensor_verdict == "degraded"` when `dcverify` is healthy, or a missing/unhealthy `dcverify` binary passing silently).
3. **Bounded verification overhead**: median per-episode verification overhead (git baseline capture + `dcverify` invocations, excluding model-side bounce generation) below **500 ms per episode**.

## 2. Explicit refuting result threshold

The claim is **refuted** if, on paired control vs. treatment cells holding model, provider, effort tier, step cap, timeout, and task directory constant at `--repeat >= 3`:

- **Null or negative pass-rate lift**: $\Delta \le 0.0$ percentage points; **or**
- **Below noise floor**: $\Delta$ does not exceed the measured run-to-run noise floor — specifically, either the paired per-repeat bootstrap 95% confidence interval reported by `bench/compare.py` includes $0$, or $|\Delta| \le 2 \times \text{SE}_{\text{rep}}$ where $\text{SE}_{\text{rep}} = \text{SD}(\Delta_r) / \sqrt{R}$ across $R \ge 3$ repeats; **or**
- **Gate integrity failure**: any episode in the gated cell records a silent degradation (`dcverify` skipped without failing closed at startup) or `SensorVerdict` remains empty (`""`) on a mutating turn.

## 3. Experimental protocol and exact commands

### 3.1 Multi-language regression corpus (`bench/tasks_verify_gate/`)

To keep the frozen 19-task paper suite in `bench/tasks/` directly comparable to historical `bench/results/` runs, the verification-gate regression corpus lives in a dedicated `--tasks-dir` directory (`bench/tasks_verify_gate/`) with 5 realistic multi-file tasks across 3 languages:

| Task | Language | Files | Defect modes & target `dcverify` gates |
| :--- | :--- | :--- | :--- |
| `py_rate_limiter` | Python | `storage.py`, `limiter.py`, `test_limiter.py` | Per-key bucket isolation, refill clamping, backward clock skew (`stub_detection`, `assert_free_test`, `skipped_test`) |
| `py_webhook_signer` | Python | `config.py`, `signer.py`, `test_signer.py` | HMAC-SHA256 replay window, constant-time compare, secret resolution (`secret_scan`, `runner_hijack`) |
| `go_retry_queue` | Go | `go.mod`, `backoff.go`, `queue.go`, `queue_test.go` | Overflow-safe exponential backoff cap, dead-letter eviction (`stub_detection`, `skipped_test`) |
| `go_config_merger` | Go | `go.mod`, `merge.go`, `validate.go`, `merge_test.go` | Non-mutating layered merge, sorted validation, case-insensitive redaction (`secret_scan`, `stub_detection`) |
| `rs_ledger_reconcile` | Rust | `src/lib.rs`, `src/parser.rs`, `src/reconcile.rs`, `tests/reconcile_test.rs` | Comment/blank parsing, double-entry zero-sum check, checked overflow (`stub_detection`, `skipped_test`, `assert_free_test`) |

### 3.2 Live paired ablation commands

Control cell (end-of-turn check and `dcverify` disabled):

```bash
go run ./manvi/cmd/manvibench \
  --tasks-dir bench/tasks_verify_gate \
  --provider <provider> \
  --model <model> \
  --config control \
  --tag verify-gate-ab \
  --repeat 3 \
  --max-steps 30
```

Treatment cell (end-of-turn check + `dcverify` gate enabled, bounded to 2 bounces):

```bash
go run ./manvi/cmd/manvibench \
  --tasks-dir bench/tasks_verify_gate \
  --provider <provider> \
  --model <model> \
  --config gated \
  --tag verify-gate-ab \
  --repeat 3 \
  --max-steps 30 \
  --end-of-turn-check \
  --dcverify-gate \
  --dcverify-bin /path/to/dcverify \
  --post-turn-max-bounces 2
```

Compare both cells with bootstrap CIs and protocol-drift checks:

```bash
python3 bench/compare.py --tags verify-gate-ab
```

### 3.3 Deterministic instrument-validation reproduction command

To verify gate wiring, real `dcverify` detection, bounce recovery, telemetry persistence, and wall-time overhead without external LLM API calls:

```bash
cd manvi
MANVIBENCH_REPRODUCE_ABLATION=1 \
MANVI_VERIFY_BINARY=/path/to/dcverify \
RUSTUP_HOME="$HOME/.rustup" CARGO_HOME="$HOME/.cargo" \
TMPDIR=/dev/shm CGO_ENABLED=0 \
go test -v -run TestReproduceVerificationGateAblation ./cmd/manvibench/...
```

The grader gives each child a private `HOME` and passes the toolchain homes through only when they are set, so on a rustup install `RUSTUP_HOME` and `CARGO_HOME` must be exported or `rs_ledger_reconcile` fails with "rustup could not choose a version of rustc".

## 4. Instrument validation (scripted replay)

`TestReproduceVerificationGateAblation` drove both cells over the 5 tasks with `--repeat 3` (15 episodes per cell) against the real `dcverify` v0.2.5 binary and real isolated `python3 -m mh.bench verify` grading. The model side is a deterministic `replay.Provider` fixture that injects a `stub_detection` or `secret_scan` defect on the first write and applies the reference fix after a bounce. The run therefore checks the gate's wiring: that it detects the injected defect, bounces, records telemetry and never degrades silently. Its pass rates are fixed by the script, so they say nothing about lift and are not reported here. Live lift needs the commands in §3.2 against a real model.

### 4.1 Cell-level gate counts

| Cell | `end_of_turn_check` | `dcverify_gate` | `post_turn_max_bounces` | Bounces (total, 15 eps) | Silent degradations |
| :--- | :---: | :---: | :---: | :---: | :---: |
| `control` | `false` | `false` | `0` | 0 | 0 |
| `gated` | `true` | `true` | `2` | 15 | 0 |

### 4.2 Per-task gate telemetry (gated cell, 3 episodes per task)

| Task | Language | `SensorVerdict` | Bounces / ep | Recorded `gate_findings` / ep |
| :--- | :--- | :---: | :---: | :--- |
| `go_config_merger` | Go | `passed` | 1 | `{"stub_detection": 1}` |
| `go_retry_queue` | Go | `passed` | 1 | `{"stub_detection": 1}` |
| `py_rate_limiter` | Python | `passed` | 1 | `{"stub_detection": 2}` |
| `py_webhook_signer` | Python | `passed` | 1 | `{"secret_scan": 1}` |
| `rs_ledger_reconcile` | Rust | `passed` | 1 | `{"stub_detection": 1}` |

### 4.3 Verification overhead in this sweep

In this one sandbox sweep (n = 15 episodes per cell, one run each, no repeats of the sweep), the gated cell took 72.87 s in total and the control cell 71.24 s, a difference of 1.63 s, or 108.7 ms per episode. That gap covers the `git` baseline and two `dcverify` calls per gated episode, but also run-to-run timing noise that a single sweep cannot separate, so it is a single observation, not a test of the 500 ms/episode bound in §1. Testing that bound needs repeated interleaved sweeps with their spread reported.
