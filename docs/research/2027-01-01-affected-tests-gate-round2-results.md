# Study Addendum: `affected-tests-gate` Round-2 Replay Results & Final Verdict (`MANVI_EXP_AFFECTED_TESTS_GATE`)

- **Study ID**: `affected-tests-gate`
- **Parent record (frozen, unmodified)**: [`docs/research/affected-tests-gate.md`](affected-tests-gate.md) (2026-12-25 round-1 held-out replay)
- **Round-2 preregistration & security brief**: [`docs/research/2026-12-29-affected-tests-gate-round2-addendum.md`](2026-12-29-affected-tests-gate-round2-addendum.md)
- **Flag**: `MANVI_EXP_AFFECTED_TESTS_GATE` (retired; permanently off in production)
- **Ledger status**: **`drop`**
- **Owning loop**: `manvi-verify`
- **Paid model / API spend**: **$0.00** (100% deterministic local test-suite replay under Linux bubblewrap)

This addendum records the round-2 replay results on 5 unseen external repositories under Option A fail-closed secret masking, evaluates all pre-stated thresholds from `docs/research/2026-12-29-affected-tests-gate-round2-addendum.md`, and closes the `affected-tests-gate` study with a final **`drop`** verdict. Neither `docs/research/affected-tests-gate.md` nor `bench/affected_tests_gate/corpus.json` was modified.

---

## 1. Security Posture (Owner Sign-Off Checklist)

The round-2 replay ran against merged HEAD `5ea7de22` (incorporating PR #999 and PR #1026) with all fail-closed security invariants intact:

- **Section 1.1 (`--tmpfs` private copy sizing)**: Ran with kernel default `--tmpfs` mounts on `/tmp` and `spec.WorktreeRoot` (`manvi/sandbox/policy.go:L1333-L1358`), bounded by `CARGO_INCREMENTAL=0`, `CARGO_PROFILE_DEV_DEBUG=0`, `maxPRVerifyCheckTimeout` (5 minutes), and `proc.ConfigureGroup` cleanup. No host checkout writes occurred. If the owner prefers an explicit `--size` cap on `--tmpfs` mounts in `manvi/sandbox/policy.go`, it can be added without affecting this verdict.
- **Section 1.2 (`--allow-verification-exec` opt-in boundary)**: `manvi serve` defaults to `AllowVerificationExec: false` and logs an explicit startup notice when opted in; `manvi-review-worker` and `relayworker.NewWorker` continue to hardcode `AllowVerificationExec: false`.
- **Section 1.3 (`*.pem` and `*.key` masking — Option A fail-closed)**: `sandbox.FindSecretPaths` (`manvi/sandbox/secret_cache.go`) and `policy.SecretPathPatterns` were **not** weakened. All secret masking remained fail-closed.

---

## 2. Unseen Round-2 Corpus

Pinned in [`bench/affected_tests_gate/corpus-round2.json`](../../bench/affected_tests_gate/corpus-round2.json) prior to running any round-2 gate, with zero overlap with round-1 tuning (`click`, `zap`, `hono`, `ripgrep`, `werkzeug`, `chi`, `h3`, `just`, `gson`) or round-1 held-out (`mdbook`, `snapbox`, `hyperfine`, `jinja`, `echo`):

| Repository | Language / Shape | Upstream URL | Pinned Commit | Source Roots | Broken Mutants | Broken Reverts | Harmless |
|---|---|---|---|---|---:|---:|---:|
| `anstyle` | Rust (multi-crate workspace) | `https://github.com/rust-cli/anstyle` | `68b5cf0eb9981517fd55a0f1313486b1e13144bd` | `crates/` | 12 | 5 | 20 |
| `zoxide` | Rust (binary) | `https://github.com/ajeetdsouza/zoxide` | `155acd3c836306a662b02983e4b77bcfe3a5e9dd` | `src/` | 4 | 0 | 20 |
| `cobra` | Go (multi-package) | `https://github.com/spf13/cobra` | `7e347144575b042e329f09a3d14110197f6d293a` | `""` | 27 | 7 | 20 |
| `zerolog` | Go (multi-package) | `https://github.com/rs/zerolog` | `c00c0a4f6d8d1fd5d892b33f8c11aa2c700f4beb` | `""` | 34 | 12 | 20 |
| `structlog` | Python (`src/` layout) | `https://github.com/hynek/structlog` | `3403c4e52671e1945ba2cd354f5b69589c17ef38` | `src/` | 33 | 11 | 20 |
| **Total** | **5 unseen repos** | | | | **110** | **35** | **100** |

### Truth Quality & Reproducibility

- **First-run failures that did not repeat**: `0 of 144` changes (`0.0%`), **`void=False`**.
- **Placebo failures**: `0` across all 5 repositories.
- **Completeness**: Every change has a verdict (`every change has a verdict: True`); `0` red commands unchecked on the clean tree.
- **Invocation**:
  ```bash
  python3 bench/affected_tests_gate/replay.py --corpus bench/affected_tests_gate/corpus-round2.json <cmd> --repo <repo>
  python3 bench/affected_tests_gate/analyze.py --corpus bench/affected_tests_gate/corpus-round2.json --split held_out
  ```

---

## 3. Aggregate Results (Round-2 Held-Out, 5 Unseen Repos)

### 3.1 Broken Mutants (`n = 110`; `dctestselect` covers Rust/Go `n = 77`)

| Gate | `n` | Pass (Miss) | Fail (Catch) | Undec | Missed% `[95% CI]` | Failed% `[95% CI]` | Undec% | Share | Med (s) |
|---|---:|---:|---:|---:|---|---|---:|---:|---:|
| `tests_prototype` | 110 | 0 | 110 | 0 | `0.0 [0.0, 7.4]` | `100.0 [92.6, 100.0]` | 0.0% | 0.68 | 25.27 |
| `fix_prototype` | 110 | 0 | 109 | 1 | `0.0 [0.0, 7.4]` | `99.1 [97.7, 100.0]` | 0.9% | 0.75 | — |
| `package` (baseline) | 110 | 2 | 108 | 0 | `1.8 [0.0, 4.5]` | `98.2 [95.5, 100.0]` | 0.0% | 0.77 | 4.42 |
| `dctestselect` (Rust/Go) | 77 | 2 | 75 | 0 | `2.6 [0.0, 6.1]` | `97.4 [93.9, 100.0]` | 0.0% | 0.93 | 5.32 |
| `tests_sandboxed` (shipped) | 110 | 0 | 102 | 8 | `0.0 [0.0, 7.4]` | `92.7 [86.4, 97.8]` | 7.3% | 0.52 | 17.11 |
| `fix_sandboxed` (shipped) | 110 | 11 | 98 | 1 | `10.0 [3.3, 18.4]` | `89.1 [81.1, 95.8]` | 0.9% | 0.52 | — |
| `fix_serve` (default off) | 110 | 11 | 0 | 99 | `10.0 [3.3, 18.4]` | `0.0 [0.0, 7.4]` | 90.0% | 0.00 | — |
| `full` | 110 | 0 | 110 | 0 | `0.0 [0.0, 7.4]` | `100.0 [92.6, 100.0]` | 0.0% | 1.00 | — |

### 3.2 Broken Reverts (`n = 35`; `dctestselect` `n = 24`)

| Gate | `n` | Pass (Miss) | Fail (Catch) | Undec | Missed% `[95% CI]` | Failed% `[95% CI]` | Undec% | Share | Med (s) |
|---|---:|---:|---:|---:|---|---|---:|---:|---:|
| `tests_prototype` | 35 | 0 | 34 | 1 | `0.0 [0.0, 19.5]` | `97.1 [89.3, 100.0]` | 2.9% | 0.63 | 26.55 |
| `fix_prototype` | 35 | 0 | 34 | 1 | `0.0 [0.0, 19.5]` | `97.1 [93.9, 100.0]` | 2.9% | 0.58 | — |
| `package` (baseline) | 35 | 0 | 35 | 0 | `0.0 [0.0, 19.5]` | `100.0 [80.5, 100.0]` | 0.0% | 0.73 | 3.96 |
| `dctestselect` (Rust/Go) | 24 | 0 | 24 | 0 | `0.0 [0.0, 23.2]` | `100.0 [76.8, 100.0]` | 0.0% | 0.93 | 5.09 |
| `tests_sandboxed` (shipped) | 35 | 0 | 34 | 1 | `0.0 [0.0, 19.5]` | `97.1 [89.3, 100.0]` | 2.9% | 0.55 | 28.46 |

### 3.3 Harmless Changes (`n = 100`; `dctestselect` `n = 80`)

| Gate | `n` | Pass | Fail (False Alarm) | Undec | Passed% `[95% CI]` | False-Alarm% `[95% CI]` | Undec% | Share | Med (s) |
|---|---:|---:|---:|---:|---|---|---:|---:|---:|
| `tests_prototype` | 100 | 71 | **26** | 3 | `71.0 [61.8, 80.7]` | **`26.0 [16.1, 35.4]`** | 3.0% | 0.63 | 22.68 |
| `fix_prototype` | 100 | 76 | **22** | 2 | `76.0 [66.3, 84.6]` | **`22.0 [13.2, 31.6]`** | 2.0% | 0.69 | — |
| `package` (baseline) | 100 | 89 | 11 | 0 | `89.0 [82.1, 95.0]` | `11.0 [5.0, 17.9]` | 0.0% | 0.69 | 3.30 |
| `dctestselect` (Rust/Go) | 80 | 70 | 10 | 0 | `87.5 [79.7, 94.8]` | `12.5 [5.2, 20.3]` | 0.0% | 0.61 | 1.29 |
| `tests_sandboxed` (shipped) | 100 | 32 | 21 | 47 | `32.0 [24.8, 40.0]` | `21.0 [13.0, 28.6]` | 47.0% | 0.34 | 0.64 |
| `fix_sandboxed` (shipped) | 100 | 82 | 18 | 0 | `82.0 [76.1, 87.5]` | `18.0 [12.5, 23.9]` | 0.0% | 0.34 | — |
| `full` | 100 | 100 | 0 | 0 | `100.0 [94.6, 100.0]` | `0.0 [0.0, 5.4]` | 0.0% | 1.00 | — |

---

## 4. Per-Repository Breakdown (`tests_prototype`, `fix_prototype`, and `package`)

| Repo | Arm | Broken Mutants (Pass/Fail/Undec, Miss%) | Broken Reverts (Pass/Fail/Undec) | Harmless (Pass/Fail/Undec, FA%, Undec%) |
|---|---|---|---|---|
| `anstyle` | `tests_prototype` | 0 / 12 / 0 (0.0%) | 0 / 5 / 0 | 8 / **10** / 2 (**50.0% FA**, 10.0% undec) |
| `anstyle` | `fix_prototype` | 0 / 12 / 0 (0.0%) | 0 / 5 / 0 | 8 / **10** / 2 (**50.0% FA**, 10.0% undec) |
| `anstyle` | `package` | 0 / 12 / 0 (0.0%) | 0 / 5 / 0 | 10 / 10 / 0 (50.0% FA, 0.0% undec) |
| `zoxide` | `tests_prototype` | 0 / 4 / 0 (0.0%) | — | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `zoxide` | `fix_prototype` | 0 / 4 / 0 (0.0%) | — | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `zoxide` | `package` | 0 / 4 / 0 (0.0%) | — | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `cobra` | `tests_prototype` | 0 / 27 / 0 (0.0%) | 0 / 7 / 0 | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `cobra` | `fix_prototype` | 0 / 27 / 0 (0.0%) | 0 / 7 / 0 | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `cobra` | `package` | 1 / 26 / 0 (3.7%) | 0 / 7 / 0 | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `zerolog` | `tests_prototype` | 0 / 34 / 0 (0.0%) | 0 / 12 / 0 | 8 / **12** / 0 (**60.0% FA**, 0.0% undec) |
| `zerolog` | `fix_prototype` | 0 / 34 / 0 (0.0%) | 0 / 12 / 0 | 8 / **12** / 0 (**60.0% FA**, 0.0% undec) |
| `zerolog` | `package` | 1 / 33 / 0 (2.9%) | 0 / 12 / 0 | 19 / 1 / 0 (5.0% FA, 0.0% undec) |
| `structlog` | `tests_prototype` | 0 / 33 / 0 (0.0%) | 0 / 10 / 1 | 15 / **4** / 1 (**20.0% FA**, 5.0% undec) |
| `structlog` | `fix_prototype` | 0 / 32 / 1 (0.0%) | 0 / 10 / 1 | 20 / 0 / 0 (0.0% FA, 0.0% undec) |
| `structlog` | `package` | 0 / 33 / 0 (0.0%) | 0 / 11 / 0 | 20 / 0 / 0 (0.0% FA, 0.0% undec) |

### Leave-One-Out Sensitivity (Harmless `passed% / failed% / undecided%`)

| Excluded Repo | `tests_prototype` | `fix_prototype` | `package` |
|---|---|---|---|
| Without `anstyle` | `79 / 20 / 1` | `85 / 15 / 0` | `99 / 1 / 0` |
| Without `cobra` | `64 / 32 / 4` | `70 / 28 / 2` | `86 / 14 / 0` |
| Without `structlog` | `70 / 28 / 2` | `70 / 28 / 2` | `86 / 14 / 0` |
| Without `zerolog` | `79 / 18 / 4` | `85 / 12 / 2` | `88 / 12 / 0` |
| Without `zoxide` | `64 / 32 / 4` | `70 / 28 / 2` | `86 / 14 / 0` |

In every single leave-one-out subset, both `tests_prototype` (18%–32% false alarms) and `fix_prototype` (12%–28% false alarms) remain far above the pre-stated 2% H2 limit.

---

## 5. Root Causes of Round-2 False Alarms

All 26 `tests_prototype` and 22 `fix_prototype` harmless failures trace to three concrete failure modes on unseen repositories:

1. **`zerolog` (12/20 false alarms in both `tests_prototype` and `fix_prototype`) — Go VCS stamping under masked `.git/config`**:
   `cmd/prettylog/prettylog_test.go` shells out to `go build`, which fails inside bubblewrap with `error obtaining VCS status: exit status 128 (Use -buildvcs=false to disable VCS stamping)` because `BuildGitBoundaryPlan` masks `.git/config` with `/dev/null` and `affectedTestsGateBuildEnv` does not set `GOFLAGS=-buildvcs=false`. Every harmless change whose reverse-dependency closure reaches `cmd/prettylog` fails.
2. **`anstyle` (10/20 false alarms + 2/20 undecided in both `tests_prototype` and `fix_prototype`) — Ambiguous Cargo `-p` package specification**:
   `cargo test --locked -p anstream ...` fails with `error: specification 'anstream' is ambiguous` (`anstream@0.3.2`, `anstream@0.6.21`, `anstream@1.0.1`) because older versions of `anstream` also appear in `Cargo.lock` as transitive dependencies. Passing bare `-p <name>` without `@<version>` fails whenever a workspace crate shares a name with a transitive dependency version. (The 2/20 undecided changes in `anstyle` touch `anstyle-termcolor`, which has 0 tests and is accurately reported as `not_run`.)
3. **`structlog` (4/20 false alarms + 1/20 undecided in `tests_prototype`; 0/20 in `fix_prototype`) — PID namespace / subset test sensitivity**:
   Subset `pytest` runs invoking `tests/processors/test_processors.py` inside `bwrap --unshare-pid` fail 15 callsite/process-name assertions (`'process': 2`, `'process_name': 'n/a'`). The 1/20 undecided change touches `src/structlog/twisted.py`, whose only test file skips without `twisted` installed (`0 ran -> not_run`).
4. **Baseline preflight did not fire on injected replay runners**:
   In `tests_prototype`, `baseSHA` is empty so `gitBaselineCheck` is not invoked. In `fix_prototype`, `affected_tests_gate_replay_test.go` injects a `RunVerificationCmd` bound to `fixDir`; `gitBaselineCheck` reuses that injected runner on `baseDir` (`/tmp/atg-round2/repos/<repo>`), causing `privateCopyVerifyRunner` to return `not_run` (`is outside the checkout`) rather than running on the unchanged tree.

---

## 6. Evaluation Against Pre-Stated Thresholds & Final Verdict

| Criterion (from `2026-12-29-affected-tests-gate-round2-addendum.md:L57-L62`) | Threshold | `tests_prototype` | `fix_prototype` | Result |
|---|---|---:|---:|---|
| Usability (broken undecided) | `<= 20%` | `0.0%` (0/110) | `0.9%` (1/110) | **PASS** |
| Usability (harmless undecided) | `<= 20%` | `3.0%` (3/100) | `2.0%` (2/100) | **PASS** |
| H1: Misses on broken mutants | `<= 5%` | `0.0%` `[0.0, 7.4]` (0/110) | `0.0%` `[0.0, 7.4]` (0/110) | **PASS** (point estimate; CI upper bound `7.4%` -> `unresolved`) |
| Reverts do not contradict | `<= 5%` misses | `0.0%` (0/35) | `0.0%` (0/35) | **PASS** |
| H2: False alarms on harmless changes | `<= 2%` | **`26.0%`** `[16.1, 35.4]` (26/100) | **`22.0%`** `[13.2, 31.6]` (22/100) | **FAIL (REFUTED)** |
| H3: Beats `package` baseline (`1.8%` misses, `0.77` share) | lower misses & share | `0.0%` misses, `0.68` share | `0.0%` misses, `0.75` share | **PASS (SUPPORTED)** |

### Decision: **`drop`**

Per `docs/research/2026-12-29-affected-tests-gate-round2-addendum.md:L62`, round 2 permits only **`adopt`** or **`drop`** (no second `iterate`). Because **H2 is decisively refuted** on the unseen corpus (`26.0%` false alarms on `tests_prototype` and `22.0%` on `fix_prototype`, vs. the `<= 2%` threshold, and `>= 12%` in every leave-one-out subset), the study closes with **`drop`**:

1. `docs/research/ledger.json` updates `affected-tests-gate` from `iterate` to **`drop`**.
2. The `MANVI_EXP_AFFECTED_TESTS_GATE` runtime flag is retired from production code so the dropped prototype cannot be enabled at runtime, while keeping the already-shipped private-copy bubblewrap runner (`defaultPRVerifyCmdRunnerForRoot`) and `--allow-verification-exec` boundary intact.
3. Frozen round-1 artifacts (`docs/research/affected-tests-gate.md`, `bench/affected_tests_gate/corpus.json`) remain untouched.
