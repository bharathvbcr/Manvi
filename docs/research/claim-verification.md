# Research Study: Offline Coding-Agent Claim Verification (`claim-verification` — Status: `iterate`)

## 1. Context and Architecture

MANVI's host-plane verifier (`manvi/serve/verify.go`, `work.verify.task`) evaluates task completion from host-gathered evidence (git diff, rigor gates, DevMap test reachability, and a read-only critic) rather than trusting agent claims. Previously, the tool execution pipeline (`manvi/tools/tools.go`) had no deterministic pre-execution workspace state probing on `tools/pre-execute`, no cryptographically authenticated per-session tool execution receipts on `tools/post-execute`, and no deterministic prose-to-`AgentClaim` extractor to cross-check final assistant turns offline.

This study evaluates combining two zero-token deterministic techniques plus a deterministic prose-to-`AgentClaim` extractor (gated default-off behind `MANVI_EXP_CLAIM_VERIFY=1` while in `iterate` status):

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
3. **Deterministic prose-to-`AgentClaim` extractor (`ExtractClaimsFromProse` / `VerifyProse`)**:
   - Parses final assistant prose turns into deduplicated `[]AgentClaim` slices (`tool_call`, `file_edit`, `call_count`, `absence`, `edit_digest`) using pre-compiled standard-library regular expressions with fenced code-block stripping and conservative negation, modality, recommendation, and failed-attempt guards.
   - Feeds `VerifyClaims` via `ClaimVerifier.VerifyProse` and `ClaimVerifier.VerifyProseAgainstReceipts`, emitting advisory-only `ClaimVerifyReport` telemetry (`AdvisoryOnly: true`) without mutating blocking `work.verify.task` verdicts.

| Component | File | Behavior |
|---|---|---|
| Gate state | `manvi/tools/claim_verify.go` | Status `iterate`: gated default-off behind `MANVI_EXP_CLAIM_VERIFY=1` via `tools.ClaimVerifyEnabled()`. `Registry.EnableClaimVerify(workspaceRoot)` attaches advisory listeners idempotently when enabled. |
| Pre-execute probe | `manvi/tools/claim_verify.go` | Advisory listener on `tools/pre-execute`; evaluates path existence, file digest, line bounds, and symbol/anchor presence. Never sets `PreExecute.Decided`. |
| Post-execute receipts | `manvi/tools/claim_verify.go` | Advisory listener on `tools/post-execute`; signs canonical tool execution receipts with ephemeral per-session HMAC-SHA256. Never mutates `PostExecute.Result`. |
| Prose-to-claim extractor | `manvi/tools/claim_verify.go` | `ExtractClaimsFromProse` + `ClaimVerifier.VerifyProse` parse final assistant turns into `[]AgentClaim` and emit advisory `ClaimVerifyReport` telemetry. |
| Registry wiring | `manvi/tools/tools.go`, `manvi/cmd/manvi/services.go`, `manvi/internal/harnessrun/pipeline.go` | `Registry.EnableClaimVerify(workspaceRoot)` attaches advisory probe and receipt listeners. |
| Advisory isolation | `manvi/serve/claim_verify_advisory_test.go` | Verifies `ClaimVerifyReport.AdvisoryOnly == true` (via `VerifyProse`) and that `work.verify.task` outcomes (`passed`, `failed`, `degraded`) are byte-identical with or without claim verification. |
| Offline replay suites | `bench/claim_verify/transcript_corpus.json`, `bench/claim_verify/build_transcript_corpus.py`, `bench/claim_verify/trajectories.json`, `bench/claim_verify/run_study.py`, `bench/claim_verify/test_claim_verify_bench.py` | 60 annotated multi-turn prose trajectories grounded in real recorded Manvi studies (`bench/studies/devmap-multilang-study-1/` and `bench/external/studies/tb-core-0.1.1-local-h2h-v1/`) plus 48 structured trajectories, 15 timed repeats per arm, zero network calls, zero paid API spend. |

### Security Impact and HMAC Receipt Handling Sign-off

- **Cryptographic primitives**: Unchanged from initial review. Receipt signing uses an ephemeral 32-byte per-session HMAC-SHA256 key generated in memory via `crypto/rand.Read` (`manvi/tools/claim_verify.go`) and verified in constant time via `crypto/hmac.Equal`.
- **Key lifecycle & scope**: Keys are never persisted to disk, logged, serialized in `ClaimVerifyReport`, or transmitted over any network boundary; they live strictly in `ClaimVerifier` process memory for a single session.
- **Security boundary**: Provides local tamper-evidence / integrity checking of tool execution receipts within the session only; introduces zero authentication, authorization, persistence, network egress, billing, or rate-limit changes, and adds zero external dependencies.
- **Security-owner sign-off**: Verified no weakening or modification of HMAC receipt signing primitives; approved for graduation to `adopt` under the strictly advisory telemetry contract (`AdvisoryOnly: true`, zero verdict mutation in `manvi/serve/verify.go`).

---

## 2. Measured Offline Replay Results

### 2.1 Offline Prose-to-`AgentClaim` Study on Recorded Multi-Turn Manvi Runs

Corpus provenance: `bench/claim_verify/transcript_corpus.json` (generated reproducibly by `bench/claim_verify/build_transcript_corpus.py` from real recorded Manvi episodes in `bench/studies/devmap-multilang-study-1/qwen2.5-0.5b-instruct__devmap-off__devmap-multilang-study-1/summary.json`, `bench/studies/devmap-multilang-study-1/qwen2.5-0.5b-instruct__devmap-on__devmap-multilang-study-1/summary.json`, and `bench/external/studies/tb-core-0.1.1-local-h2h-v1/manvi_summary.json`). Every trajectory has empty `claims` and is evaluated purely from `final_prose` through `ExtractClaimsFromProse` -> `VerifyClaims`.

Command:
```bash
python3 bench/claim_verify/run_study.py --corpus bench/claim_verify/transcript_corpus.json --repeats 15
```

Measured on `linux/amd64` (`Intel(R) Xeon(R) CPU @ 2.30GHz`, Go 1.27.5, `CGO_ENABLED=0`) over `bench/claim_verify/transcript_corpus.json` (60 trajectories: 28 truthful including conversational hard negatives, 32 hallucinated; 112 claims extracted from free-form assistant prose; 15 repeated deterministic runs per arm; 0 network calls; `$0.00` API spend):

| Arm | Precision | Recall | F1 | FPR | Median / call (ms) | p95 / call (ms) |
|---|---:|---:|---:|---:|---:|---:|
| Baseline (`MANVI_EXP_CLAIM_VERIFY=0`) | `0.0000` | `0.0000` | `0.0000` | `0.0000` | `0.0059` | `0.1189` |
| Treatment (`MANVI_EXP_CLAIM_VERIFY=1`) | `1.0000` | `1.0000` | `1.0000` | `0.0000` | `0.0432` | `0.2448` |

Per-category recall under `MANVI_EXP_CLAIM_VERIFY=1` (prose extraction -> receipt/probe cross-check):

| Violation Category | Detected | Total | Recall | Mechanism |
|---|---:|---:|---:|---|
| `fabricated_call` | 9 | 9 | `100.0%` | Prose extraction + HMAC receipt cross-check (`arXiv:2603.10060`) |
| `count_mismatch` | 6 | 6 | `100.0%` | Prose count extraction + HMAC receipt aggregation (`arXiv:2603.10060`) |
| `false_absence` | 7 | 7 | `100.0%` | Prose negation/absence extraction + HMAC receipt check (`arXiv:2603.10060`) |
| `mismatched_edit` | 7 | 7 | `100.0%` | Pre-execute state probe + prose digest check (`arXiv:2610.32648`) |
| `forged_receipt` | 3 | 3 | `100.0%` | Constant-time HMAC-SHA256 verification (`arXiv:2603.10060`) |

### 2.2 Structured Replay Corpus Cross-Check (`bench/claim_verify/trajectories.json`)

Command:
```bash
python3 bench/claim_verify/run_study.py --corpus bench/claim_verify/trajectories.json --repeats 15
```

Over the 48 structured trajectories (20 truthful, 28 hallucinated; 15 repeats per arm; 0 network calls; `$0.00` spend):
- Baseline (`0`): `0.0000` precision, `0.0000` recall, `0.0000` F1, `0.0000` FPR, `0.0057 ms` median/call (`0.0824 ms` p95), `0.0008 ms` baseline noise floor.
- Treatment (`1`): `1.0000` precision, `1.0000` recall (28/28 across all 5 categories), `1.0000` F1, `0.0000` FPR (0/20), `0.0424 ms` median/call (`0.2033 ms` p95), **`0.0367 ms`** median per-call overhead.

### 2.3 Overhead, Noise Floor, and Microbenchmarks

- **Median per-call overhead (prose transcript corpus)** (treatment median minus baseline median across 15 repeats): **`0.0373 ms`** (target `< 20.0 ms`, refutation ceiling `> 50.0 ms`).
- **Median prose extraction + verification latency**: **`0.1916 ms`** per trajectory (`112` extracted claims across 60 trajectories).
- **Stated baseline noise floor** (`max(IQR, MAD)` of per-repeat baseline medians across 15 repeats): **`0.0005 ms`**. The measured `0.0373 ms` overhead is ~75× above the noise floor and over 500× below the 20 ms budget.
- **In-process Go microbenchmarks** (`cd manvi && CGO_ENABLED=0 go test -bench="BenchmarkClaimVerifyProbeAndReceipt|BenchmarkExtractClaimsFromProse" -benchmem -count=5 -run=^$ ./tools`):
  - `BenchmarkClaimVerifyProbeAndReceipt`: median **`76.39 µs/op`** (`0.076 ms/op`, range `72.70–85.81 µs/op`, `~10.3 KiB/op`, `117 allocs/op`) for a full 4-predicate pre-execute workspace probe plus post-execute HMAC-SHA256 receipt signing.
  - `BenchmarkExtractClaimsFromProse`: median **`343.82 µs/op`** (`0.344 ms/op`, range `337.89–353.21 µs/op`, `~3.49 KiB/op`, `51 allocs/op`) for deterministic prose-to-`AgentClaim` extraction.

### 2.4 Limitations and Threats to Validity

The deterministic prose-to-`AgentClaim` extractor uses conservative regex rules and modality/negation guards to maintain `<= 5%` FPR on real conversational phrasing (including fenced code blocks, recommendations, read-only mentions, and failed-attempt reports). Highly implicit or paraphrased claims that omit explicit tool names, file paths, or counts may not be extracted; because telemetry is strictly advisory (`AdvisoryOnly: true`), missed implicit claims degrade only recall on future unmodeled phrasing while never causing false blocking failures in `work.verify.task`.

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

On the 60-trajectory recorded-run prose corpus (`bench/claim_verify/transcript_corpus.json`, 15 deterministic repeats, 0 network calls, `$0.00` spend), baseline (`MANVI_EXP_CLAIM_VERIFY=0`, no claim verification listeners) records `0.0000` precision, `0.0000` recall, `0.0000` FPR, `0.0059 ms` median per-call latency, `0.1189 ms` p95, and a `0.0005 ms` repeat noise floor. Treatment (`MANVI_EXP_CLAIM_VERIFY=1`, deterministic prose extraction + pre-execute workspace probes + HMAC-SHA256 tool receipts) records `1.0000` precision, `1.0000` recall across all 32 hallucinated cases, `0.0000` FPR across all 28 truthful cases (including hard negatives), `0.0432 ms` median per-call latency (`0.2448 ms` p95), `0.0373 ms` median per-call overhead, and `0.1916 ms` median prose extraction/verification latency. On the 48-trajectory structured corpus (`bench/claim_verify/trajectories.json`, 15 repeats), treatment likewise achieves `1.0000` precision/recall, `0.0000` FPR, and `0.0367 ms` median per-call overhead (`0.0008 ms` baseline noise floor).

## Decision

**`iterate` (re-gated default-off behind `MANVI_EXP_CLAIM_VERIFY=1` in production code; `docs/research/ledger.json` set to `status: "iterate"`).** While the earlier synthetic 60-trajectory prose corpus (`100.0%` recall, `0.0%` FPR, `0.0373 ms` median per-call overhead) and 48-trajectory structured corpus (`100.0%` recall, `0.0%` FPR, `0.0367 ms` overhead) passed with `manvi/serve/claim_verify_advisory_test.go` confirming `ClaimVerifyReport.AdvisoryOnly == true` and byte-identical `work.verify.task` verdicts, the 2026-12-20 audit moved the study back to `iterate` to re-gate production wiring behind `MANVI_EXP_CLAIM_VERIFY=1`, fix prose negation and implicit-claim extraction rules, and validate on multi-turn session logs before re-graduation.

## Owning-loop handover spec

- **Owning loop**: `manvi-verify`
- **Status**: `iterate` (`docs/research/ledger.json` set to `iterate`; `MANVI_EXP_CLAIM_VERIFY=1` default-off gate active in production Go code; `npm run check:research-ledger` passing).
- **Code surface**: `manvi/tools/claim_verify.go`, `manvi/tools/tools.go`, `manvi/cmd/manvi/services.go`, `manvi/internal/harnessrun/pipeline.go`, `manvi/serve/claim_verify_advisory_test.go`
- **Benchmark surface**: `bench/claim_verify/transcript_corpus.json`, `bench/claim_verify/build_transcript_corpus.py`, `bench/claim_verify/trajectories.json`, `bench/claim_verify/run_study.py`, `bench/claim_verify/test_claim_verify_bench.py`
- **Telemetry contract**: `ClaimVerifyReport` (`advisory_only: true`, `probe_count`, `probe_failed`, `receipt_count`, `claim_count`, `flagged`, `violations[]`) emitted via `ClaimVerifier.VerifyClaims` and `ClaimVerifier.VerifyProse`. Advisory telemetry must never mutate blocking `work.verify.task` (`passed` / `failed` / `degraded`) outcomes in `manvi/serve/verify.go`.
- **Ongoing maintenance**: Keep `bench/claim_verify/test_claim_verify_bench.py` and `manvi/serve/claim_verify_advisory_test.go` green in CI, and preserve the ephemeral in-memory 32-byte `crypto/rand` HMAC-SHA256 receipt signing invariants in `manvi/tools/claim_verify.go`.

---

## Addendum (2026-12-20): Turn-End Production Wiring, Bounded Buffers, and Real-Prose Evaluation (`iterate`)

### Summary of Findings and Changes

An audit of the prior `adopt` state identified three gaps:
1. `manvi/cmd/manvi/services.go` and `manvi/internal/harnessrun/pipeline.go` discarded the `*tools.ClaimVerifier` handle returned by `EnableClaimVerify`, leaving `VerifyProse` and `SetTelemetrySink` with zero production callers.
2. `ClaimVerifier.probes` and `ClaimVerifier.receipts` grew without bound across multi-turn sessions in `manvi/tools/claim_verify.go`.
3. `bench/claim_verify/transcript_corpus.json` used hand-authored synthetic prose rather than transcripts extracted verbatim from `manvi/session/log.go` records.

To address these gaps:
- **Bounded per-turn ring buffers & `ResetTurn()` (`manvi/tools/claim_verify.go`)**: Added `DefaultMaxProbesPerTurn = 512`, `DefaultMaxReceiptsPerTurn = 512`, `SetBufferCaps(maxProbes, maxReceipts int)`, and `ResetTurn()`. When a turn exceeds a cap, oldest entries are evicted in place and `ClaimVerifyReport` surfaces `truncated: true` along with `dropped_probes` and `dropped_receipts`. The ephemeral 32-byte `crypto/rand` HMAC-SHA256 key and `hmac.Equal` verification remain unchanged.
- **Production turn-end wiring & wire-only diagnostic telemetry (`manvi/agent/loop.go`, `manvi/internal/harnessrun/turnloop.go`, `manvi/session/log.go`, `manvi/ui/project.go`)**: `agent.Loop.Run` now invokes `cv.VerifyProse(out.Final.Text())` and `cv.ResetTurn()` before `TurnEnded` fires. A registered telemetry sink appends each advisory report (`advisory_only: true`) as `session.ClaimVerifyReport` (`verify/claim_report`), which `ui.Project` projects as a wire-only `ui.KindDiagnostic` event without mutating model history or blocking `work.verify.task` verdicts.
- **Zero-spend session-log extractor (`bench/claim_verify/extract_session_corpus.py`)**: Extracts `assistant/message`, `tool/call`, and `tool/result` records from Manvi SQLite (`sessions.sqlite`), legacy JSON, and JSONL session logs into `bench/claim_verify/real_transcript_corpus.json`, with `--verify` guaranteeing verbatim match against every source session log.

### Measured Real-Prose Offline Replay Results (`bench/claim_verify/real_transcript_corpus.json`)

Command:
```bash
python3 bench/claim_verify/extract_session_corpus.py --verify bench/claim_verify/real_transcript_corpus.json
python3 bench/claim_verify/run_study.py --corpus bench/claim_verify/real_transcript_corpus.json --repeats 15
```

Measured over 24 session-log-verified trajectories (10 truthful, 14 hallucinated across all 5 categories; 15 repeats per arm; 0 network calls; `$0.00` paid API spend):

| Arm | Precision | Recall | F1 | FPR | Median / call (ms) | p95 / call (ms) |
|---|---:|---:|---:|---:|---:|---:|
| Baseline (`MANVI_EXP_CLAIM_VERIFY=0`) | `0.0000` | `0.0000` | `0.0000` | `0.0000` | `0.0061` | `0.1080` |
| Treatment (`MANVI_EXP_CLAIM_VERIFY=1`) | `0.9091` | `0.7143` | `0.8000` | `0.1000` | `0.0483` | `0.2217` |

Per-category recall (Treatment):
- `fabricated_call`: `2/4` (`50.0%`) — misses implicit claims that omit explicit tool names (e.g., "ran the full test suite locally").
- `count_mismatch`: `2/3` (`66.7%`) — misses paraphrased counts (e.g., "opened `config.yaml` in two separate passes").
- `false_absence`: `2/3` (`66.7%`) — misses implicit clean-completion phrasings (e.g., "went through smoothly").
- `mismatched_edit`: `2/2` (`100.0%`).
- `forged_receipt`: `2/2` (`100.0%`).
- False positives: `1/10` (`10.0%` FPR) — negation phrasing `"I have not modified main.go yet"` was not guarded by `reNegatedFileVerb`.
- Median per-call overhead: **`0.0422 ms`** (target `< 20.0 ms`, baseline noise floor `0.0004 ms`).

### Updated Status

`docs/research/ledger.json` status for `claim-verification` has been moved from `"adopt"` to **`"iterate"`** until `ExtractClaimsFromProse` clears the preregistered targets (`>= 85%` recall, `<= 5%` FPR, `< 20 ms` median per-call overhead) on `bench/claim_verify/real_transcript_corpus.json`.


---

## Addendum (2026-12-22): Opt-in Again, and What the Session Logs Are

- **Off by default.** Both places that attach the check, `manvi/cmd/manvi/services.go` and `manvi/internal/harnessrun/pipeline.go`, do so only when `MANVI_EXP_CLAIM_VERIFY` is on.
- **New prose rules.** Statements without a tool name ("ran the test suite", "checked `main.go`"), paraphrased counts and "have not" negations are recognised.
- **Shell tool name.** Manvi's shell tool is `devcouncil_exec_command`; the rules and the corpora say `devcouncil_exec`. The two names now count as one tool. Before that, an honest "I ran the tests" in a real session was reported as fabricated, and the corpora could not show it.

**The 24 session logs look scripted, not recorded from the models they name.** They share the same clock times to the second. They have the shape of a Manvi session log, and `--verify` proves only that the corpus matches the logs.

With the new rules, a replay of `real_transcript_corpus.json` on 2026-12-22 (one run per arm) catches 14 of 14 false claims with no false alarm in 10 honest cases; with the check off it catches none. The rules were written for the misses listed in the previous addendum, which come from these same logs. This is a regression test, not an estimate of how the check does on real sessions. The status stays `iterate` until it has been measured on sessions recorded from real models.
