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
TMPDIR=/dev/shm CGO_ENABLED=0 \
go test -v -run TestReproduceVerificationGateAblation ./cmd/manvibench/...
```

## 4. Repeated-run results (`--repeat 3`, real `dcverify` 0.2.5 + `mh.bench verify`)

The table below reports the measured 30-episode paired sweep (`--repeat 3`, 5 tasks × 3 repeats = 15 episodes per cell) executed via `TestReproduceVerificationGateAblation` against the real `dcverify` v0.2.5 Rust binary and real isolated `python3 -m mh.bench verify` hidden-test grading.

> **Scope note (honesty boundary):** Because this validation sweep uses a deterministic `replay.Provider` fixture (injecting a real `stub_detection` or `secret_scan` defect on the first write and applying the reference fix upon bounce), it proves **end-to-end gate mechanics, zero silent degradations, and real `dcverify` runtime overhead** — it does **not** substitute for stochastic live-LLM pass-rate lift. Live model lift must be measured with the commands in §3.2 against a hosted or local LLM endpoint.

### 4.1 Cell-level summary

| Cell | `end_of_turn_check` | `dcverify_gate` | `post_turn_max_bounces` | Rep 0 | Rep 1 | Rep 2 | Mean pass rate | Total sweep wall time (15 eps) | Agent-loop wall time (15 eps) | Bounces (total) | Silent degradations |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| `control` | `false` | `false` | `0` | 0/5 (0.0%) | 0/5 (0.0%) | 0/5 (0.0%) | **0.0%** | 71.24 s | 0.0 s | 0 | 0 |
| `gated` | `true` | `true` | `2` | 5/5 (100.0%) | 5/5 (100.0%) | 5/5 (100.0%) | **100.0%** | 72.87 s | 1.5 s | 15 | 0 |

### 4.2 Per-task gate telemetry (gated cell, `--repeat 3`)

| Task | Language | Control pass (3 reps) | Gated pass (3 reps) | `SensorVerdict` | Bounces / ep | Recorded `gate_findings` / ep |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| `go_config_merger` | Go | 0/3 | 3/3 | `passed` | 1 | `{"stub_detection": 1}` |
| `go_retry_queue` | Go | 0/3 | 3/3 | `passed` | 1 | `{"stub_detection": 1}` |
| `py_rate_limiter` | Python | 0/3 | 3/3 | `passed` | 1 | `{"stub_detection": 2}` |
| `py_webhook_signer` | Python | 0/3 | 3/3 | `passed` | 1 | `{"secret_scan": 1}` |
| `rs_ledger_reconcile` | Rust | 0/3 | 3/3 | `passed` | 1 | `{"stub_detection": 1}` |

## 5. Noise floor calculation

### 5.1 Pass-rate noise floor (binomial / per-repeat SE and `bench/compare.py` audit)

For $K = 5$ binary tasks repeated $R = 3$ times per cell ($N = 15$ episodes per cell):

- **Deterministic replay validation cell**: observed per-repeat pass rates are $[0.0, 0.0, 0.0]$ (control) and $[1.0, 1.0, 1.0]$ (gated), giving within-cell empirical $\text{SD}_{\text{rep}} = 0.0$ and $\text{SE}_{\text{rep}} = 0.0$ (`bench/compare.py` explicitly flags both as `DEGENERATE INTERVAL` because zero spread cannot be resampled).
- **Expected live stochastic noise floor at $R = 3, K = 5$**: under maximum Bernoulli variance ($p = 0.5$), a single repeat's pass rate has standard deviation $\sigma_{\text{rep}} = \sqrt{p(1-p)/K} = \sqrt{0.25/5} \approx 0.2236$ (**22.4 pp**). Across $R = 3$ repeats, the standard error of the cell mean is:

$$\text{SE}_{\text{cell}} = \frac{\sigma_{\text{rep}}}{\sqrt{R}} = \frac{0.2236}{\sqrt{3}} \approx 0.1291 \text{ (12.9 pp)}$$

For an unpaired difference of two cells at $p = 0.5$, $\text{SE}_{\Delta} = \sqrt{2}\,\text{SE}_{\text{cell}} \approx 18.3\text{ pp}$ (reduced by within-task pairing when task difficulty correlates across cells). `bench/compare.py`'s Monte-Carlo interval audit for this exact cell shape (`3 repeats x 5 Bernoulli tasks, p=0.500`, 5,000 trials) measured **74.7% ($\pm 0.6\%$) empirical 95%-CI coverage** and **7.5% zero-width intervals** — demonstrating that while `--repeat 3` is sufficient to detect large lifts ($\ge 35\text{ pp}$) and validate gate mechanics, detecting a subtle **+10 pp** live-LLM lift above the noise floor requires either increasing repeats (`--repeat 10`) or expanding the corpus ($K \ge 15$).

### 5.2 Verification wall-time overhead

Across the 15-episode sweep (real `git` baseline + two real `dcverify` invocations per gated episode):

- Control total wall time (15 episodes, including `mh.bench verify`): **71.24 s** (mean **4.75 s/ep**)
- Gated total wall time (15 episodes, including `git` baseline + `dcverify` + `mh.bench verify`): **72.87 s** (mean **4.86 s/ep**)
- Measured net verification-gate overhead: **+1.63 s across 15 episodes = +108.7 ms/episode** (+2.3% of total sweep time, well below the 500 ms/episode budget).
