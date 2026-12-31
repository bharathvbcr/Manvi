# Study Addendum: `affected-tests-gate` Round-2 Security Impact Brief & Preregistration (`MANVI_EXP_AFFECTED_TESTS_GATE`)

- **Study ID**: `affected-tests-gate`
- **Parent record (frozen, unmodified)**: [`docs/research/affected-tests-gate.md`](affected-tests-gate.md) (2026-12-25 held-out replay)
- **Flag**: `MANVI_EXP_AFFECTED_TESTS_GATE` (remains off by default)
- **Ledger status**: `iterate` (pending owner security sign-off and round-2 replay execution on a `bwrap`-enabled host)
- **Owning loop**: `manvi-verify`

This addendum records the security impact brief for owner sign-off and preregisters the round-2 replay protocol on unseen held-out repositories. The frozen 2026-12-25 results in `docs/research/affected-tests-gate.md` are left untouched.

---

## 1. Security Impact Brief (For Owner Review)

All shipped and prototype verification commands continue to enforce:
- **Network egress denied** (`EgressDenyAll`, `DenyRawIPs: true`).
- **Unix sockets denied** (host broker sockets masked under `/run/user/<uid>`, `/run/dbus`, `/var/run/docker.sock`, `/run/docker.sock`).
- **Host checkout paths read-only** (no write ever reaches the host checkout or auto-fix worktree).
- **Relay review workers fail-closed** (`manvi-review-worker` and `relayworker.NewWorker` hardcode `AllowVerificationExec: false`).

Three security boundaries require explicit owner awareness and sign-off:

### 1.1 In-Memory Write Limits (`--tmpfs` Private Copy)
- **Change**: Both `defaultPRVerifyCmdRunnerForRoot` (when bubblewrap is available) and `affectedTestsGateRunner` copy tracked/untracked non-secret files into a private `--tmpfs` mount at the checkout path and place `CARGO_TARGET_DIR` inside that private copy (`<checkout>/target`), with `GOCACHE` and `TMPDIR` in the sandbox's private `/tmp`. Git-ignored generated output directories (`book`, `dist`, `build`, `out`, `target`, `coverage`, etc.) are omitted from read-only `Keep` mounts so tests can create/replace them in memory; installed dependency directories (`deps`, `vendor`, `venv`, `node_modules`) remain read-only (`Keep`/`Aside`).
- **Risk**: By default, Linux `tmpfs` mounts are capped at 50% of host RAM. A malicious or runaway build/test could allocate large artifacts in memory until the kernel cap or OOM killer intervenes.
- **Mitigations**: `CARGO_INCREMENTAL=0` and `CARGO_PROFILE_DEV_DEBUG=0` reduce artifact size; execution is bounded by `maxPRVerifyCheckTimeout` (5 minutes) and `proc.ConfigureGroup` process-group cleanup.
- **Owner decision**: Confirm whether kernel default `--tmpfs` sizing is acceptable for local/operator-opted-in `manvi review` / `manvi serve`, or whether `sandbox/policy.go` should pass an explicit `--size` cap on `--tmpfs` mounts.

### 1.2 `AllowVerificationExec` Operator Opt-In Boundary
- **Change**: `manvi serve` now accepts an explicit `--allow-verification-exec` flag (default `false`). When disabled, `work.review.pr` refuses auto-fix + affected tests upfront (before any LLM spend) with `VerifySummary: "affected_tests:not_run"` and an explicit opt-in diagnostic reason. When enabled, `manvi serve` logs an explicit startup notice on `stderr`.
- **Invariant preserved**: `manvi/cmd/manvi-review-worker/main.go` and `manvi/relayworker/worker.go` continue to hardcode and enforce `AllowVerificationExec: false` so untrusted relay review jobs never execute repository code.
- **Owner decision**: Confirm that explicit CLI opt-in (`--allow-verification-exec`, default `false`) satisfies the operator trust model for `manvi serve`.

### 1.3 Tracked `*.pem` and `*.key` Test Fixtures (`sandbox.FindSecretPaths`)
- **Finding**: `sandbox.FindSecretPaths` (`manvi/sandbox/secret_cache.go`) masks all files matching `policy.SecretPathPatterns`, including git-tracked test fixtures such as `echo`'s `_fixture/certs/*.pem` (19/20 false alarms in round 1) and `chi`'s tracked HTTPS test certificate.
- **Current behavior (unchanged)**: Secret masking is **not weakened**. With the new clean-tree baseline preflight check, unchanged-tree failures caused by withheld TLS fixtures now report `PRCheckNotRun` (undecided) rather than `PRCheckFailed` (false alarm), preventing false alarms while keeping secret masking fail-closed.
- **Trade-off**: Keeping `*.pem`/`*.key` masked leaves repositories whose suites depend on tracked TLS fixtures undecided (`not_run`), which may push undecided rates above the 20% usability limit on TLS-heavy Go repositories.
- **Options for owner sign-off**:
  1. **Option A (Keep fail-closed — current default)**: Never unmask `*.pem`/`*.key`; accept `not_run` via baseline preflight on suites requiring tracked TLS fixtures.
  2. **Option B (Explicit allowlist / git-tracked non-secret test fixture exception)**: Allow a narrowly scoped, owner-approved rule (e.g., only git-tracked self-signed test certificates under explicit fixture paths such as `testdata/` or `_fixture/` after content inspection confirming test/snakeoil certs, never untracked or private production keys).
- **Guardrail**: No weakening of `sandbox.FindSecretPaths` or `policy.SecretPathPatterns` is implemented in this change; any change to Option B awaits explicit owner sign-off.

---

## 2. Round-2 Preregistration Addendum

### 2.1 Changes Under Test (Compared to Frozen Round 1)
1. Shipped runner (`defaultPRVerifyCmdRunnerForRoot`) now runs on a private in-memory copy under bubblewrap, preserves `cargo -> rustup` symlink names, returns `PRCheckNotRun` on missing dependencies/sandbox setup errors, and retains output tails.
2. `affectedTestsGateBuildEnv` places `CARGO_TARGET_DIR` inside the private checkout copy (`<workDir>/target`), and `planPrivateCopy` omits git-ignored output directories (`book/`, `dist/`, `build/`, `out/`, etc.) from read-only `Keep`.
3. Clean-tree baseline preflight (`runAffectedTestsGateWithBaseline`) re-runs failed prototype commands on the unchanged baseline commit (`BaseSHA`) and converts unchanged-tree reds to `PRCheckNotRun` with an explicit diagnostic reason.
4. Tracked `*.pem`/`*.key` masking follows the owner's decision from Section 1.3 (default Option A unless owner approves Option B).

### 2.2 Unseen Held-Out Repository Requirements
Because all five round-1 held-out repositories (`mdbook`, `snapbox`, `hyperfine`, `jinja`, `echo`) have been scored and diagnosed, round 2 **must** be evaluated on unseen held-out repositories pinned before any round-2 gate runs:
- At least 5 unseen external repositories spanning Rust (workspace + binary), Go (standard + TLS-free and/or TLS-using depending on Section 1.3 sign-off), and Python, none overlapping with round-1 tuning or held-out sets.
- Zero paid model or API spend: deterministic local test suite replay only (`bench/affected_tests_gate/replay.py` + `analyze.py`).
- Same pre-stated decision thresholds as round 1:
  - Usability: undecided on at most 20% of broken changes and at most 20% of harmless changes.
  - H1: misses at most 5% of broken changes.
  - H2: false alarms on at most 2% of harmless changes.
  - H3: beats the `package` baseline on misses and tests run.
- Final verdict: record **`adopt`** or **`drop`** in `docs/research/ledger.json` (no second `iterate`).

### 2.3 Execution Status
- **Status**: Preregistered; awaiting (1) owner security sign-off on Section 1.3 (`*.pem`/`*.key` fixture policy) and (2) execution of the deterministic replay on a `bwrap`-capable host with the unseen held-out corpus.
- `docs/research/ledger.json` intentionally remains `iterate` until those round-2 replay results are recorded.
