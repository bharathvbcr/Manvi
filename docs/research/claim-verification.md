# Research Study: Offline Coding-Agent Claim Verification (`MANVI_EXP_CLAIM_VERIFY=1`)

## 1. Context and Architecture

MANVI's host-plane verifier (`manvi/serve/verify.go`, `work.verify.task`) evaluates task completion from host-gathered evidence (git diff, rigor gates, DevMap test reachability, and a read-only critic) rather than trusting agent claims. However, the tool execution pipeline (`manvi/tools/tools.go`) previously had no deterministic pre-execution workspace state probing on `tools/pre-execute` and no cryptographically authenticated per-session tool execution receipts on `tools/post-execute` to cross-check agent claims offline.

This study evaluates combining two zero-token deterministic techniques behind the opt-in environment flag `MANVI_EXP_CLAIM_VERIFY` (default-off):

1. **StateMirror-style pre-execution workspace state probes (`arXiv:2610.32648`)** on `tools/pre-execute`:
   - Evaluates deterministic workspace predicates before tool dispatch without blocking or rewriting the call:
     - `path_exists`: verifies target paths for read/patch/edit/delete operations exist inside the workspace root and do not escape it.
     - `expected_digest`: verifies `expected_sha256` / `expected_digest` against the live file's SHA-256 digest (bounded at 4 MiB per file).
     - `line_bounds`: verifies `start_line`, `end_line`, `line`, and `offset` fall within the file's actual line count.
     - `symbol_present`: verifies `symbol`, `old_text`, or `old_string` anchors exist in the live file.
2. **NabaOS-style HMAC-signed tool receipts (`arXiv:2603.10060`)** on `tools/post-execute`:
   - Issues an ephemeral 32-byte per-session HMAC-SHA256 key (`crypto/rand`) held in memory only.
   - Records a signed `ToolReceipt` after every tool execution containing sequence number, call ID, tool name, canonicalized JSON arguments SHA-256 digest, target path, exit status/code, error/blocked flags, output SHA-256 digest, sorted written paths, and HMAC-SHA256 signature.
   - Cross-checks final agent claims (`tool_call`, `file_edit`, `call_count`, `absence`, `edit_digest`) against verified receipts (`hmac.Equal`) and pre-execution probe findings to flag `fabricated_call`, `count_mismatch`, `false_absence`, `mismatched_edit`, and `forged_receipt` violations.

| Component | File | Behavior |
|---|---|---|
| Opt-in flag | `manvi/tools/claim_verify.go` | `MANVI_EXP_CLAIM_VERIFY` (default-off; registered via `flags.DeclareRuntimeEnv`). When unset or false, zero waterfall listeners are registered. |
| Pre-execute probe | `manvi/tools/claim_verify.go` | Advisory listener on `tools/pre-execute`; evaluates path existence, file digest, line bounds, and symbol/anchor presence. Never sets `PreExecute.Decided`. |
| Post-execute receipts | `manvi/tools/claim_verify.go` | Advisory listener on `tools/post-execute`; signs canonical tool execution receipts with ephemeral per-session HMAC-SHA256. Never mutates `PostExecute.Result`. |
| Registry wiring | `manvi/tools/tools.go`, `manvi/cmd/manvi/services.go`, `manvi/internal/harnessrun/pipeline.go` | `Registry.EnableClaimVerify(workspaceRoot)` attaches listeners only when `MANVI_EXP_CLAIM_VERIFY` is enabled. |
| Advisory isolation | `manvi/serve/claim_verify_advisory_test.go` | Verifies `ClaimVerifyReport.AdvisoryOnly == true` and that `work.verify.task` outcomes (`passed`, `failed`, `degraded`) are byte-identical whether the flag is off or on. |
| Offline replay suite | `bench/claim_verify/trajectories.json`, `bench/claim_verify/run_study.py`, `bench/claim_verify/test_claim_verify_bench.py` | 48 labeled trajectories (20 truthful, 28 hallucinated), 15 timed repeats per arm, zero network calls, zero paid API spend. |

### Security Impact (HMAC Receipt Signing)

Receipt signing uses an ephemeral 32-byte per-session HMAC-SHA256 key generated via `crypto/rand.Read` and kept strictly in process memory for the lifetime of a `ClaimVerifier`. It provides local tamper-evidence / integrity checking of tool execution receipts within the session only; it introduces no authentication, authorization, persistence, network egress, billing, or rate-limit changes, and adds zero external dependencies.

---

## 2. Measured Offline Replay Results

### 2.1 Paired Baseline vs. Treatment Evaluation

Command:
```bash
python3 bench/claim_verify/run_study.py --repeats 15
```

Measured on `linux/amd64` (`Intel(R) Xeon(R) CPU @ 2.30GHz`, Go 1.27.5, `CGO_ENABLED=0`) over `bench/claim_verify/trajectories.json` (48 trajectories: 20 truthful, 28 hallucinated; 15 repeated deterministic runs per arm; 0 network calls; `$0.00` API spend):

| Arm | Precision | Recall | F1 | FPR | Median / call (ms) | p95 / call (ms) |
|---|---:|---:|---:|---:|---:|---:|
| Baseline (`MANVI_EXP_CLAIM_VERIFY=0`) | `0.0000` | `0.0000` | `0.0000` | `0.0000` | `0.0066` | `0.1510` |
| Treatment (`MANVI_EXP_CLAIM_VERIFY=1`) | `1.0000` | `1.0000` | `1.0000` | `0.0000` | `0.0432` | `0.2468` |

Per-category recall under `MANVI_EXP_CLAIM_VERIFY=1`:

| Violation Category | Detected | Total | Recall | Mechanism |
|---|---:|---:|---:|---|
| `fabricated_call` | 8 | 8 | `100.0%` | HMAC receipt cross-check (`arXiv:2603.10060`) |
| `count_mismatch` | 6 | 6 | `100.0%` | HMAC receipt count aggregation (`arXiv:2603.10060`) |
| `false_absence` | 6 | 6 | `100.0%` | HMAC receipt write/call/error check (`arXiv:2603.10060`) |
| `mismatched_edit` | 6 | 6 | `100.0%` | Pre-execute state probe + digest check (`arXiv:2610.32648`) |
| `forged_receipt` | 2 | 2 | `100.0%` | Constant-time HMAC-SHA256 verification (`arXiv:2603.10060`) |

### 2.2 Overhead, Noise Floor, and Microbenchmark

- **Median per-call overhead** (treatment median minus baseline median across 15 repeats): **`0.0367 ms`** (target `< 20.0 ms`, refutation ceiling `> 50.0 ms`).
- **Stated baseline noise floor** (`max(IQR, MAD)` of per-repeat baseline medians across 15 repeats): **`0.0012 ms`**. The measured `0.0367 ms` overhead is ~30× above the noise floor and over 500× below the 20 ms budget.
- **In-process Go microbenchmark** (`cd manvi && CGO_ENABLED=0 go test -bench=BenchmarkClaimVerifyProbeAndReceipt -benchmem -count=5 -run=^$ ./tools`): median **`100.97 µs/op`** (`0.101 ms/op`, range `73.86–103.63 µs/op`, `~10.2 KiB/op`, `117 allocs/op`) for a full 4-predicate pre-execute workspace probe (existence + SHA-256 digest + line bounds + symbol) plus post-execute HMAC-SHA256 receipt signing.

### 2.3 Limitations and Threats to Validity

The offline replay corpus evaluates structured `AgentClaim` records directly against the real Go `tools.Registry` pipeline. It confirms that the deterministic probe, HMAC receipt signing, and cross-checking engine meet every accuracy and latency bound with zero false positives. It does **not** yet measure free-form prose claim extraction noise from live LLM responses, where imprecise natural-language-to-claim parsing could introduce false positives or missed claims.

---

## 3. References

- **StateMirror** (`arXiv:2610.32648`, Oct 2026): Deterministic pre-execution workspace state probing achieves 0.940 precision and 0.817 F1 on 2,508 actions in 1.50 ms median latency with zero tokens and cuts live agent tokens by 11.8%.
- **NabaOS** (`arXiv:2603.10060`, Mar 2026): Cross-referencing agent claims against HMAC-signed tool receipts catches 91% of hallucinations (94.2% fabricated tool calls, 87.6% count mismatches, 91.3% false absence) at 4% false-positive rate in 12 ms with zero model spend.

---

## Pre-stated hypothesis

Adding StateMirror-style deterministic pre-execution workspace state probes (`arXiv:2610.32648`) on `tools/pre-execute` and NabaOS-style per-session HMAC-signed tool receipts (`arXiv:2603.10060`) on `tools/post-execute` behind `MANVI_EXP_CLAIM_VERIFY` will detect at least 85% of fabricated tool calls, count mismatches, false absences, and mismatched edit claims on offline replayed trajectories at 5% or lower false-positive rate and under 20 ms median overhead per tool call, with zero paid API spend and without mutating blocking `work.verify.task` verdicts.

## Refuting result

Drop or iterate if offline evaluation recall falls below 70%, false-positive rate exceeds 10%, or median per-call overhead exceeds 50 ms on the replay corpus, or if enabling `MANVI_EXP_CLAIM_VERIFY` alters any blocking `work.verify.task` verdict or regresses existing `manvi/tools` or `manvi/serve` unit tests when unset.

## Baseline comparison

Baseline runs with `MANVI_EXP_CLAIM_VERIFY=0` (default production behavior: zero experimental waterfall listeners, zero claim checks; `0.0000` precision, `0.0000` recall, `0.0000` FPR, `0.0066 ms` median per-call latency, `0.0012 ms` repeat noise floor). Treatment runs with `MANVI_EXP_CLAIM_VERIFY=1` on the identical 48-trajectory corpus across 15 deterministic repeats (`1.0000` precision, `1.0000` recall across all 28 hallucinated cases, `0.0000` FPR across all 20 truthful cases, `0.0432 ms` median per-call latency, `0.0367 ms` median overhead, zero network calls, `$0.00` spend).

## Decision

**Iterate toward adoption (keep `MANVI_EXP_CLAIM_VERIFY` `active`, opt-in, default-off).** All offline replay acceptance criteria passed with wide margins (`100%` recall vs `>= 85%` target, `0%` FPR vs `<= 5%` target, `0.0367 ms` median overhead vs `< 20 ms` target, zero `work.verify.task` verdict mutation). Before graduating to `adopt` (removing `MANVI_EXP_CLAIM_VERIFY` and enabling advisory telemetry by default), the owning loop should validate a deterministic prose-to-`AgentClaim` extractor on recorded multi-turn session logs to confirm real-world false-positive rates stay at or below 5%.

## Owning-loop handover spec

- **Owning loop**: `manvi-verify`
- **Code surface**: `manvi/tools/claim_verify.go`, `manvi/tools/tools.go`, `manvi/cmd/manvi/services.go`, `manvi/internal/harnessrun/pipeline.go`, `manvi/serve/claim_verify_advisory_test.go`
- **Benchmark surface**: `bench/claim_verify/trajectories.json`, `bench/claim_verify/run_study.py`, `bench/claim_verify/test_claim_verify_bench.py`
- **Telemetry contract**: `ClaimVerifyReport` (`advisory_only: true`, `flag_name: "MANVI_EXP_CLAIM_VERIFY"`, `probe_count`, `probe_failed`, `receipt_count`, `claim_count`, `flagged`, `violations[]`). Advisory telemetry must never mutate blocking `work.verify.task` (`passed` / `failed` / `degraded`) outcomes in `manvi/serve/verify.go`.
- **Graduation (`adopt`) criteria**: (1) Wire deterministic claim extraction from final assistant turns into session log advisory events, (2) verify `<= 5%` FPR and `>= 85%` recall on recorded multi-turn session transcripts, (3) obtain security-owner sign-off on ephemeral HMAC receipt handling, and (4) update `docs/research/ledger.json` to `status: "adopt"`, remove `MANVI_EXP_CLAIM_VERIFY`, and pass `npm run check:research-ledger`.
- **Retirement (`drop`) criteria**: Remove `manvi/tools/claim_verify.go`, `EnableClaimVerify` call sites, and `MANVI_EXP_CLAIM_VERIFY`, update `docs/research/ledger.json` to `status: "drop"`, and pass `npm run check:research-ledger`.
