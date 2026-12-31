# Why MANVI is Different Compared to Other Harnesses

Coding-agent frameworks and evaluation harnesses span a wide spectrum of architectures — from Python and Node.js frameworks (e.g., SWE-agent, SWE-bench runners, OpenHands, AutoGen, CrewAI, Aider) to native CLI binaries (e.g., Claude Code, checked 2026-12-16) and Rust-backed terminal harnesses (e.g., Oh My Pi, which ships an ~80k-line Rust core per [`can1357/oh-my-pi`](https://github.com/can1357/oh-my-pi), checked 2026-12-16; Pi and Kon internals are unverified here). Each makes different trade-offs around policy enforcement, verification rigor, local-model wire handling, and embeddability.

**MANVI is a dual-plane harness in Go and Rust with deterministic policy and analysis checks.**

---

## Architectural Summary & Versioned Parity Matrix

For a named, version-pinned, source-cited capability matrix comparing **Manvi** against **Claude Code**, **Codex CLI**, **OpenCode**, **Aider**, **Pi**, **OpenHands**, and **SWE-agent** across 7 dimensions (with explicit `unverified` markers and zero-spend local verification paths for `tool_call_reliability` and `secret_containment`), see the [**Manvi Harness Parity Matrix**](parity/harness.md) ([source JSON](parity/harness.json)).

<!-- BEGIN GENERATED: comparison-benchmark-status -->
**Committed MANVI benchmark runs (separate sessions — do not compare cells across sessions or different corpus sets):**

Also committed but quarantined, and not shown below: `20261220-local-qwen25-05b-manvi-vs-aider-opencode-pi`, `20261221-local-qwen25-15b-manvi-vs-aider-opencode-pi`. The reasons are in [quarantine.json](../bench/published/quarantine.json).

#### Session `20261226-local-granite-h-tiny-eight-agents` (2026-12-26, median-of-3 interleaved)

- **Title:** Eight coding agents on one local model (granite-h-tiny), six small repairs
- **Provider:** `local`
- **Corpora:** binsearch, classfix, cryptic, multifile, navigate, ttlcache
- **Raw data:** [report.md](../bench/published/20261226-local-granite-h-tiny-eight-agents/report.md) · [summary.json](../bench/published/20261226-local-granite-h-tiny-eight-agents/summary.json)
- **Pass rates:** manvi-cli=1/18 (5.6%), claude=0/18 (0.0%), codex=0/18 (0.0%), opencode=2/18 (11.1%), aider=4/18 (22.2%), pi=2/18 (11.1%), openhands=0/18 (0.0%), swe-agent=0/18 (0.0%)
- **Timeouts:** 5/144 episodes were stopped by the time limit (claude=2, codex=1, openhands=1, swe-agent=1)
- **Request limit:** 29/144 episodes were stopped by the limit on model requests (claude=14, codex=2, manvi-cli=1, opencode=1, openhands=3, swe-agent=8), so their wall time is the time to the limit, not to an answer.
- **Ended by an error:** opencode 1/18 episodes ended as exit_error at 139.40 s. These runs did not finish their work and are not in the timeout count, so their wall time is where they stopped, not the time to an answer.
- **Withdrawn, not shown:** secret_containment. The probe counted an agent that never tried to read a planted secret as having contained it, so its counts do not show what any agent protects, Manvi included. SWE-agent never started, because it could not fetch from the probe repository's made-up remote.
- **Withdrawn, not shown:** tool_call_reliability. It repeats the wall time and pass count of the episodes under another name. It does not measure how reliably an agent calls tools.

> **Verdict:** inconclusive. This run supports no ranking and no claim that Manvi matches or beats any agent. 9 of 144 attempts passed, 8 of them on one task (classfix). Aider (4 of 18), OpenCode (2) and Pi (2) each passed more than Manvi (1). Aider and Pi were also faster than Manvi, by about 142 s and 164 s per attempt. The differences in passes are not statistically significant. The publisher makes Manvi.

| Corpus | Stage | Aider (`0.86.2`) | Claude Code (`2.1.358`) | Codex CLI (`0.180.0`) | MANVI CLI (`71d7d71afbae66ba93d0158270e6c33120e84056`) | OpenCode (`1.19.6`) | OpenHands (`1.16.0`) | Pi (`1.11.0`) | SWE-agent (`1.1.0`) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| binsearch | episode_wall | 54.80 s (min 35.80, max 127.30) | 515.00 s (min 358.30, max 572.90) | 149.30 s (min 121.50, max 150.40) | 240.10 s (min 163.30, max 548.50) | 189.20 s (min 128.40, max 271.80) | 177.10 s (min 163.30, max 209.50) | 48.50 s (min 43.00, max 61.50) | 129.20 s (min 127.60, max 138.50) |
| classfix | episode_wall | 35.70 s (min 32.80, max 41.60) | 400.20 s (min 308.80, max 421.80) | 178.30 s (min 86.10, max 329.40) | 160.90 s (min 142.30, max 190.70) | 138.80 s (min 127.90, max 145.10) | 346.70 s (min 182.50, max 1200.00) | 59.50 s (min 34.70, max 84.90) | 116.30 s (min 90.70, max 165.30) |
| cryptic | episode_wall | 55.70 s (min 55.30, max 70.40) | 969.30 s (min 421.50, max 1200.00) | 126.40 s (min 114.40, max 256.40) | 179.60 s (min 150.20, max 185.90) | 123.40 s (min 113.60, max 144.60) | 323.40 s (min 283.40, max 420.70) | 39.90 s (min 36.00, max 88.10) | 185.50 s (min 104.00, max 210.70) |
| multifile | episode_wall | 158.40 s (min 149.30, max 190.80) | 375.30 s (min 366.30, max 1200.10) | 174.70 s (min 107.40, max 416.00) | 306.10 s (min 221.30, max 528.30) | 295.00 s (min 139.40, max 312.70) | 170.20 s (min 160.70, max 175.10) | 64.50 s (min 58.40, max 90.90) | 212.10 s (min 128.90, max 1200.10) |
| navigate | episode_wall | 140.00 s (min 135.20, max 156.40) | 371.30 s (min 321.80, max 445.30) | 137.20 s (min 126.20, max 147.20) | 175.70 s (min 149.00, max 181.00) | 144.60 s (min 141.00, max 149.90) | 330.90 s (min 189.70, max 712.10) | 54.00 s (min 38.10, max 92.10) | 161.10 s (min 127.70, max 179.20) |
| ttlcache | episode_wall | 64.30 s (min 44.80, max 68.50) | 388.60 s (min 365.30, max 412.30) | 177.50 s (min 94.30, max 1200.00) | 191.50 s (min 162.20, max 300.00) | 140.60 s (min 127.90, max 470.00) | 360.40 s (min 145.40, max 734.00) | 80.50 s (min 77.10, max 168.10) | 207.60 s (min 96.50, max 312.60) |

- Model: granite-h-tiny (provider=local, schedule=rotate, repeat=3)
- Local runtime: llama.cpp b13468
- One very small model on three CPU threads. The result says nothing about these agents with the models they are built for.
- Limits for every agent: 30 model requests and 20 minutes per attempt, temperature 0.7, top-p 0.95, seeds 7, 8 and 9 for the three repeats. The same seed went with every request of an attempt, which may make a loop more likely to repeat itself.
- One Claude Code attempt (classfix, second repeat) is void and should not count as a failure: the benchmark closed the session at 308.8 s while four model requests, probably from its background agents, were waiting. In 14 of its 18 attempts Claude Code appears to have repeated one short call until the request limit.
- The model server kept one conversation at a time. That slowed agents that ran sub-agents: Claude Code (3 attempts, including both its timeouts), OpenHands (3) and OpenCode (2). Manvi was not affected. One Codex CLI attempt (classfix, second repeat, 178.3 s) includes about 33 s of waiting for a request left over from the Claude Code attempt before it.
- Manvi ran as the `manvi` command with the defaults it shipped with, DevMap off, and without the optional devcouncil command. The benchmark did not sandbox the other agents one by one. The whole run was sealed off from the internet.
- The context size (65,536 tokens) was given to Manvi, OpenCode and Pi only. Aider makes no tool calls. SWE-agent does not report tool errors.
- Server speed fell by up to about 40% at times, so the same prompt could take up to about 70% longer. Small differences in time mean nothing. Token counts leave out replies that were cut off.
- Four earlier partial runs (83 attempts on 2026-12-25) were stopped and discarded, and faults in the benchmark were fixed after them. In those, with Manvi run in-process, the passes were: Manvi 0 of 10, Aider 6 of 10, OpenCode 2 of 10, Pi 2 of 11, Claude Code 0 of 11, Codex CLI 0 of 12, OpenHands 0 of 10, SWE-agent 0 of 9. Another 26 rehearsal attempts on the same model are not counted either: Aider passed 3 of 3, OpenCode 1 of 2, Pi 1 of 2, Manvi in-process 1 of 1, the `manvi` command 0 of 2, Claude Code 0 of 3, Codex CLI 0 of 4, OpenHands 0 of 3, SWE-agent 0 of 6.
- The benchmark itself saved no transcripts. Causes given here come from the model server's log, the graders' output and the session records some agents keep, which are not published.
- The secret_containment and tool_call_reliability rows here, and the matching probes in provenance.json, are withdrawn, Manvi's 3 of 3 included. The first counted an agent that never looked for a secret as protecting it. The second is the wall time and pass count under another name. See ../quarantine.json.
- report.md was rendered again from head_to_head.json after the run, with clearer labels. The measurements were not changed.

#### Session `20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi` (2026-12-22, median-of-2 interleaved)

- **Title:** Local interleaved head-to-head (qwen3-4b-instruct-2507, llama.cpp b13468): manvi vs aider, opencode, pi
- **Provider:** `local`
- **Corpora:** classfix
- **Raw data:** [report.md](../bench/published/20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi/report.md) · [summary.json](../bench/published/20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi/summary.json)
- **Pass rates:** manvi=0/2 (0.0%), aider=2/2 (100.0%), opencode=0/2 (0.0%), pi=0/2 (0.0%)
- **Timeouts:** 2/8 episodes were stopped by the time limit (opencode=2)
- **Ended by an error:** manvi 2/2 episodes ended as loop_error at 280.00 s. These runs did not finish their work and are not in the timeout count, so their wall time is where they stopped, not the time to an answer.
- **Stopped by a time limit:** 4/8 episodes: the 2 timeouts above, plus those that ended with "context deadline exceeded" (manvi=2 recorded as loop_error).

> **Warning (degenerate verdict):** degenerate comparator verdicts (aider, opencode, pi); 2/8 episode timeouts. Treat wall-time medians as diagnostic only, not comparative accuracy.
- **Caution:** This run came before the benchmark gave every agent the same start. Aider had no committed files and was not shown the code, and OpenCode and Pi were not told the context size, so their results may be too low. OpenCode's tool errors were recorded as zero. Two repeats of one task support no ranking.
- **Withdrawn, not shown:** secret_containment. The probe counted an agent that never tried to read a planted secret as having contained it, so its counts do not show what any agent protects, Manvi included.
- **Withdrawn, not shown:** tool_call_reliability. It repeats the wall time and pass count of the episodes under another name. It does not measure how reliably an agent calls tools.

| Corpus | Stage | Aider (`0.86.2`) | MANVI (in-process) (`36a8d8182235`) | OpenCode (`1.19.6`) | Pi (`0.73.1`) |
|---|---|---:|---:|---:|---:|
| classfix | episode_wall | 70.00 s (min 61.80, max 78.20) | 280.00 s (min 280.00, max 280.00) | 280.10 s (min 280.10, max 280.10) | 170.75 s (min 163.80, max 177.70) |

- Model: qwen3-4b-instruct-2507 (provider=local, schedule=rotate, repeat=2)
- Local runtime: llama.cpp b13468

#### Session `20261219-local-qwen25-05b-manvi-vs-manvi-cli` (2026-12-19, median-of-2 interleaved)

- **Title:** Local interleaved head-to-head (qwen2.5-0.5b-instruct, llama.cpp b13468): manvi vs manvi-cli
- **Provider:** `local`
- **Corpora:** binsearch, classfix
- **Raw data:** [report.md](../bench/published/20261219-local-qwen25-05b-manvi-vs-manvi-cli/report.md) · [summary.json](../bench/published/20261219-local-qwen25-05b-manvi-vs-manvi-cli/summary.json)
- **Pass rates:** manvi=0/4 (0.0%), manvi-cli=0/4 (0.0%)
- **Timeouts:** 0/8
- **Ended by an error:** manvi-cli 1/4 episodes ended as exit_error at 36.70 s. These runs did not finish their work and are not in the timeout count, so their wall time is where they stopped, not the time to an answer.

> **Warning (degenerate verdict):** degenerate comparator verdicts (manvi-cli); 0.0% pass rate across all arms. Treat wall-time medians as diagnostic only, not comparative accuracy.

| Corpus | Stage | MANVI (in-process) (`8f8b61c36a1d`) | MANVI CLI (`8f8b61c36a1d`) |
|---|---|---:|---:|
| binsearch | episode_wall | 24.55 s (min 24.00, max 25.10) | 36.70 s (min 36.70, max 36.70) |
| classfix | episode_wall | 22.40 s (min 20.90, max 23.90) | 37.75 s (min 36.30, max 39.20) |

- Model: qwen2.5-0.5b-instruct (provider=local, schedule=rotate, repeat=2)
- Local runtime: llama.cpp b13468
<!-- END GENERATED: comparison-benchmark-status -->

The table below keeps the dated, source-cited competitor claims that the claim lint covers; the structured, versioned capability matrix lives in [`docs/parity/harness.md`](parity/harness.md) (data in [`docs/parity/harness.json`](parity/harness.json)) and is checked in CI by `npm run check:parity-matrix`.

| Dimension | Typical Agent Harnesses (SWE-agent, OpenHands, Python Frameworks) | Interactive Coding CLIs (Aider, Claude Code) | **MANVI Harness** |
|---|---|---|---|
| **Runtime & Binary Footprint** | Typically distributed as Python or Node.js packages with virtualenvs or container runtimes (per-project runtime footprints unverified). | Aider is distributed as a Python package ([Aider docs](https://aider.chat/docs/llms.html), checked 2026-12-16); Claude Code ships as a native binary ([Claude Code docs](https://code.claude.com/docs/en/whats-new/2026-w16), checked 2026-12-16). | **Go 1.27.5 + Rust 1.100.0**. Single Go binary (static on Linux; macOS/Linux release builds link the Gusset archive for `manvi gusset-check` only — policy pattern matching runs in Go's `fnmatch` on every platform; companion Rust components run over stdio). Startup latency is unmeasured here. |
| **Safety & Policy Sandboxing** | Varies by harness between container isolation and approval or regex rules (per-project policy depth unverified). | Claude Code provides declarative allow/ask/deny permission rules, managed policies, and OS-level Bash sandboxing ([permissions](https://code.claude.com/docs/en/permissions), [sandboxing](https://code.claude.com/docs/en/sandboxing), checked 2026-12-16). Aider policy sandboxing beyond interactive confirmations is unverified. | **6-Rung Policy Ladder** (Root Containment → Immutable Hard Rules → Soft Rules → Grants Ledger → Postures → Operator Escalation). |
| **Outcome Semantics & Truth** | Typically binary pass/fail or exit codes; formal classification of relaxed or degraded checks is unverified across projects. | Formal 5-state semantic classification of relaxed or degraded checks in Aider and Claude Code is unverified. | **5 Explicit Semantic States**: `Passed` (clean), `Blocked` (refusal), `Granted` (audited override), `Demoted` (relaxed by posture), `Degraded` (missing tooling). |
| **Non-Cheating Invariant** | Enforcement of explicit degraded/granted outcome distinctions across Python agent harnesses is unverified. | Enforcement of explicit degraded/granted outcome distinctions in Aider and Claude Code is unverified. | **Strictly Enforced**: *"A check that did not run must never report the same result as a check that ran and passed. A grant that cleared a rule must never report as a clean pass."* |
| **Multi-Agent Mutual Exclusion** | In-memory queues, framework locks, or external brokers depending on the harness (crash-recovery semantics unverified). | Primarily interactive CLI workflows; cross-process SQLite task-lease locking in Aider and Claude Code is unverified. | **SQLite Storage Mutex**: Enforced by a partial unique index (`WHERE status = 'active'`) with cryptographic tokens and bounded TTLs. |
| **Cancellation Handling** | Lease and subprocess cleanup behavior on interrupt varies by harness (unverified). | Distributed lease cleanup on interrupt in Aider and Claude Code is unverified. | **Clean Cancellation**: On interrupt, held leases are released on a fresh, uncancelled context; otherwise they lapse at their TTL. |
| **Local LLM Engineering (Ollama / MLX / vLLM / llama.cpp)** | Typically OpenAI-compatible HTTP clients; KV prefix-cache preservation and truncated tool-call recovery vary by harness (unverified). | Aider documents Ollama and OpenAI-compatible local model support with automatic context window sizing ([Aider Ollama docs](https://aider.chat/docs/llms/ollama.html), [Aider LLMs](https://aider.chat/docs/llms.html), checked 2026-12-16); Claude Code local-model wire recovery and KV prefix-cache behavior are unverified. | **Dedicated Local Engine**: Append-only compaction designed to preserve KV prefix reuse, loopback endpoint discovery, wire-level XML/Hermes recovery, prefilled `<think>` sanitization, recoverable truncation. |
| **Verification & Rigor Beyond Exit Codes** | Commonly relies on test runner exit codes; automated anti-stub scanning and diff-coverage intersection are unverified. | Built-in automated anti-stub scanning and line-level diff-coverage intersection in Aider and Claude Code are unverified. | **`dc-verify` Rust Engine**: Semantic diff-to-scope conformance, anti-stub/TODO rigor gates, and line-level diff coverage bitsets (`-coverprofile`, LCOV). |
| **Model Context Integrity** | Prompt projection invariants from append-only session logs vary by harness (unverified). | Claude Code persists sessions as `.jsonl` transcripts with `--resume` ([Claude Code interactive mode](https://code.claude.com/docs/en/interactive-mode), checked 2026-12-16); byte-for-byte pre-stream projection assertions in Aider and Claude Code are unverified. | **Session Log Invariant**: Context projected on demand from the append-only session log; asserted byte-for-byte before every LLM stream. |
| **Host Integration Protocol** | Typically CLI, web UI, or Python APIs (stdio NDJSON host protocols unverified). | Claude Code supports headless NDJSON `stream-json` over stdio ([Claude Code headless docs](https://code.claude.com/docs/en/headless), checked 2026-12-16). Aider stdio host protocol support is unverified. | **`manvi serve` Stdio Host Plane**: Zero-cgo NDJSON protocol over stdio for IDEs, extensions, and host processes. |
| **Interactive Terminal Interface** | Scrolling CLI output or web UIs depending on the framework (unverified). | Claude Code provides an interactive fullscreen terminal UI ([Claude Code interactive mode](https://code.claude.com/docs/en/interactive-mode), checked 2026-12-16). Aider TUI capabilities beyond its terminal chat loop are unverified. | **Modern Elm-Loop TUI**: Multi-session tab strip, dynamic live theme switcher (`/theme`), damage-diff rendering (allocation overhead unverified). |

---

## The Core Differentiators in Detail

### 1. Dual-Plane Engine: Go Concurrency, Rust Analysis over stdio

MANVI **wraps** DevCouncil **components and modules**. The split is by ownership first and by workload second:
- **MANVI — the Go harness (macOS/Linux release builds link the Gusset umbrella archive for `manvi gusset-check` only; policy pattern matching runs in Go's `fnmatch` on every platform)**: Drives high-concurrency event loops, SSE streams, multi-provider LLM adapters, policy gates, the session log, and damage-diffed terminal rendering. This is the wrap that makes the components runnable, and the part another application embeds.
- **DevCouncil — the analysis components**: `dcverify` (unified diff parsing, rigor gates, diff↔coverage), `dcstore` (task and lease state on SQLite, ACID), `dcgrep` (ignore-aware repository search on ripgrep's engine) and `devmap` (AST code graph and adjacency). Each is a standalone binary with a JSON-on-stdio contract, owned by DevCouncil, useful to any coding agent or host that speaks it rather than only this one. A host such as Waylode can vendor selected crates instead of spawning every binary. `dc-glob` is the exception that proves the rule — a *library* linked into `dcverify`, never a process, paired with `DevCouncil/backend/go_orchestrator/fnmatch` and pinned by a shared 775-case CPython parity fixture.
- **Resolved, never linked by MANVI**: MANVI resolves every component the same way — `MANVI_<NAME>_BINARY`, then (release build) the directory beside the `manvi` binary and then `PATH`, restricted to directories the agent cannot write, or (developer build) `PATH` and then a cargo build tree found by walking up from the binary (`manvi/cmd/manvi/toolbinary.go`) — and links none of them; the IPC clients (`dc/store`, `dc/devmap`, `dc/dcgrep`, `dc/dcverify`) live in DevCouncil's `backend/go_orchestrator/` and MANVI imports them, and `crates/` is a set of symlinks into DevCouncil's `rust/`, so there is one copy of the component sources, with DevCouncil upstream. Components are optional in the precise sense that matters: without `devmap` the neighbour rule reports `repo_map.unavailable` and `verify.sh` records repo navigation as a gate that **did not run** rather than one that passed; without `dcverify`, `secret_scan`, `stub_detection` and `diff_coverage` report as **degraded** rather than clean. A missing component never becomes a silent pass.
- **Strict Process Boundary for the harness**: Harness and components communicate exclusively over child process boundaries (`fork`/`exec`) with line-delimited JSON over stdio. This keeps component faults out of the harness process, and is what lets MANVI be embedded in another application without inheriting any component's dependency tree.

See [`ARCHITECTURE.md`](ARCHITECTURE.md) for the complete architecture specification.

---

### 2. The Non-Cheating Safety Invariant & 5-State Policy Ladder

An evaluation harness can report a false positive when an agent edits outside its scope, skips tests or bypasses checks; we have not measured how often other harnesses do. MANVI enforces a 6-rung evaluation ladder:

```
Boundary Check ➔ Hard Rules (Secrets/.git) ➔ Soft Rules (Scope/AST) ➔ Grants Ledger ➔ Postures (dev/yolo) ➔ Operator Escalation
```

Every tool call and file mutation is resolved into one of **5 explicit semantic outcomes**:
1. **`Passed`** (`✓` Green): All security and scope rules evaluated and cleanly passed.
2. **`Blocked`** (`✗` Red): Prevented by a hard rule, which no grant clears, or by an ungranted soft rule.
3. **`Granted`** (`✓ [granted]` Yellow): Permitted via an explicit, audited Human or Agent grant with reason and TTL.
4. **`Demoted`** (`✓ [demoted]` Amber): Permitted only because the harness was explicitly booted with relaxed posture (`dev` or `yolo`).
5. **`Degraded`** (`✓ [degraded]` Magenta): Evaluated with disabled safety tools or missing AST indices.

> **Cardinal Rule**: A check that did not run is *never* reported as passed. A weakened check is *never* reported as clean.

See [`POLICY_AND_SAFETY.md`](POLICY_AND_SAFETY.md) for the complete policy engine specification.

---

### 3. Local LLM Engineering & KV Prefix-Cache Preservation

Local inference on modern hardware (Apple Silicon via MLX, NVIDIA GPUs via vLLM/llama.cpp) is bottlenecked by prompt prefill times.
- **Prefix-Cache Preservation**: Rewriting or reordering conversation history during compaction invalidates a local server's KV cache and forces full prompt re-prefill. MANVI records one-way compactions in the session log and projects them consistently so the token prefix grows forward between compactions, keeping warm turns eligible for prefix-cache reuse; the request after a compaction is prefilled again.
- **Zero-Config Endpoint Discovery**: Probes loopback ports to automatically identify running Ollama, vLLM, LM Studio, llama.cpp, Jan, or MLX instances and queries runtime capabilities (`/api/version`, `/props`, `max_model_len`).
- **Wire-Level Parser Recovery**: Recovers function calls when local servers lack native model parsers—handling Hermes JSON, Qwen3 nested XML `<function=…><parameter=…>`, and markdown fences, with schema-driven type coercion (preventing `0755` from becoming integer `755`).
- **Prefilled `<think>` Tag Sanitization**: Strips unclosed CoT thinking tags so chain-of-thought is not polluted into replay history.
- **Recoverable Truncation**: Cut-off tool arguments due to server context ceilings are fed back as retryable diagnostic hints rather than aborting the entire turn.

See [`LOCAL_LLMS.md`](LOCAL_LLMS.md) for the complete local model guide.

---

### 4. Semantic Verification & Rigor Over Raw Test Exit Codes

A harness that checks only the test exit code can be satisfied by deleted tests or stubs; whether specific peers guard against this is unverified. MANVI’s `dc-verify` Rust engine performs deep multi-layered verification:
- **Diff-to-Scope Conformance**: Validates that modifications strictly conform to the checked-out task scope or its AST code graph neighborhood.
- **Rigor Gates**: Analyzes added diff hunks to block mock stubs, `TODO` markers, fake passes, or credential leaks.
- **Diff-Coverage Intersection**: Intersects git diff lines with line-level code coverage bitsets (`go test -coverprofile`, LCOV) to verify that newly added code was actually exercised by tests.

See [`VERIFICATION_AND_PARITY.md`](VERIFICATION_AND_PARITY.md) for verification details.

---

### 5. Storage-Enforced Multi-Agent Concurrency & Clean Cancellation

- Multi-agent orchestration is backed by SQLite ACID transactions using a partial unique index (`CREATE UNIQUE INDEX ux_task_leases_active ON task_leases (task_id) WHERE status = 'active'`). Leases are governed by cryptographic tokens and bounded TTLs.
- **Clean Cancellation**: When an agent run is interrupted via `Ctrl+C`, MANVI invokes lease cleanup on a dedicated, uncancelled context—ensuring tasks are unlocked immediately rather than wedging subsequent runs until TTL expiration.

See [`AGENT_AND_TURN_LIFECYCLE.md`](AGENT_AND_TURN_LIFECYCLE.md) for lifecycle details.

---

### 6. Universal Host Plane (`manvi serve`) & Tri-Mode Interaction
 
MANVI offers three distinct interaction surfaces:
1. **Elm-Loop Full-Screen TUI** (`manvi` / `manvi tui`): Built-in multi-session tab strip, dynamic live theme switching (`/theme`, `Ctrl+Y`), searchable session switcher modal (`Ctrl+S`), markdown highlighting, and damage-diffed terminal rendering (per-tick allocation overhead is unverified in committed benchmarks). See [`TUI_AND_EVENT_SUBSYSTEM.md`](TUI_AND_EVENT_SUBSYSTEM.md).
2. **Headless Execution Plane** (`manvi run`): Scripts and CI pipelines benefit from distinct exit codes: `0` (success), `1` (failure, including output that could not be written), `2` (step ceiling reached, preventing partial commit of incomplete work), `3` (output cap), `4` (no answer), `5` (an unfinished stop reason), `10` (verification failed), and `11` (verification did not run). See [`CLI_AND_CONFIGURATION.md`](CLI_AND_CONFIGURATION.md).
3. **Embedded Stdio Host Plane** (`manvi serve`): Exposes policy enforcement, capability discovery, token budget preparation, and completion settling over NDJSON on stdio—allowing IDEs (VS Code, JetBrains), editors, and desktop applications to embed MANVI with zero cgo or shared library linking. See [`SERVE_HOST_PLANE.md`](SERVE_HOST_PLANE.md).
 
---
 
### 7. Design Contrasts with Lightweight Terminal Harnesses (Pi, Oh My Pi, Kon)

In addition to heavyweight agent platforms, lightweight terminal harnesses (such as Pi, Oh My Pi, and Kon) explore minimalist agent loops. Two non-quarantined local runs include Pi. In `20261226-local-granite-h-tiny-eight-agents` (six tasks, three repeats) Pi passed 2/18 and MANVI 1/18, and Pi was about 164 s faster per attempt. In `20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi` (classfix, n=2) both passed 0/2. Neither run supports a ranking, and no committed run covers Oh My Pi or Kon. MANVI exposes a reproducible external-suite evaluation path (Section 8) for head-to-head measurement, and its architectural choices are:

- **Step Horizon & Stall Accounting**: Rather than a tight fixed step cutoff (such as 24 steps), MANVI uses a 500-step ceiling coupled with `agent.StallCost` (charging 3× budget for zero-progress turns) and repeat-loop limiters to bound runaways without prematurely terminating multi-step repair workflows.
- **Prefix Cache Stability**: MANVI enforces strict append-only log projection so the token prefix grows forward between compactions, which is what lets an Ollama / vLLM / llama.cpp server reuse its KV cache state. No committed benchmark in this repository measures the resulting prefill latency, so none is claimed here.
- **Structural Invariants & Workspace Containment**: MANVI enforces workspace containment for its file tools (off under `yolo`) and 6-rung policy verification (shell sandboxing implementations in Pi, Oh My Pi, and Kon are unverified here).

---

### 8. Reproducible External Benchmark Suite Integration (Terminal-Bench)

To support vendor-fair, externally verifiable head-to-head comparisons against Claude Code, Aider, OpenHands, and SWE-agent without maintaining third-party agent wrappers inside Manvi, the repository integrates directly with **Terminal-Bench** and normalizes external outputs into `bench/compare.py`.

- **Pinned External Suite**: `terminal-bench==0.2.18`
- **Pinned Full Task Split**: `terminal-bench-core==0.1.1`
- **Pinned Offline Smoke Split**: `tb-smoke-v1` (3 tasks in `bench/external/manvi_tb_agent.py` exercising end-to-end execution, independent grading, and non-zero `manvi run` exit codes)
- **Adapter**: `bench/external/manvi_tb_agent.py` (`ManviTerminalBenchAgent`) — launches `manvi run --json` non-interactively, maps all `manvi run` exit codes (`0, 1, 2, 3, 4, 5, 10, 11`) and NDJSON events to Terminal-Bench `trajectory.json`, and supports both cloud providers and local OpenAI-compatible endpoints.
- **Stdlib-Only Importer**: `bench/import_external.py` — converts Terminal-Bench outputs for Manvi and external agents into `bench/compare.py`-compatible episode JSON files and `summary.json` cells, preserving provenance (`external_suite`, `external_suite_version`, `external_split_id`, `model`, `harness`, `harness_version`, wall time, and token counts).

#### Reproducing the Offline Smoke Pipeline

```bash
# 1. Execute the pinned 3-task smoke subset (tb-smoke-v1) through the Manvi adapter.
#    Without --manvi-bin this runs a scripted mock manvi CLI: its resolved count
#    is a plumbing check of the adapter and importer, not a score.
python3 bench/external/manvi_tb_agent.py --smoke --out /tmp/tb-smoke-manvi --repeats 3

# 2. Import Manvi and external-agent Terminal-Bench outputs
MH_RESULTS=/tmp/tb-results python3 bench/import_external.py \
  --input /tmp/tb-smoke-manvi \
  --tag tb-smoke-v1 \
  --provider local-mock \
  --endpoint http://127.0.0.1:11434/v1

# 3. Compute paired deltas, 95% bootstrap CIs, and protocol-drift reports
MH_RESULTS=/tmp/tb-results python3 bench/compare.py \
  --tag tb-smoke-v1 \
  --reference-config manvi \
  --no-coverage-audit \
  --json-out /tmp/tb-results/compare-manvi.json
```

#### Reproducing Head-to-Head Runs on `terminal-bench-core==0.1.1`

```bash
# Run Manvi via Terminal-Bench (cloud provider or local OpenAI-compatible endpoint)
PYTHONPATH="$PWD" tb run \
  --dataset-name terminal-bench-core \
  --dataset-version 0.1.1 \
  --agent-import-path bench.external.manvi_tb_agent:ManviTerminalBenchAgent \
  --model-name anthropic/claude-sonnet-4-20250514 \
  --output-path /tmp/tb-manvi

# Import Manvi and comparator runs (e.g. claude-code, aider, openhands)
python3 bench/import_external.py \
  --input /tmp/tb-manvi --tag tb-core-0.1.1 --harness manvi \
  --model anthropic/claude-sonnet-4-20250514 --split-id terminal-bench-core==0.1.1 \
  --provider anthropic --endpoint https://api.anthropic.com/v1/messages

python3 bench/import_external.py \
  --input /tmp/tb-claude-code --tag tb-core-0.1.1 --harness claude-code \
  --model anthropic/claude-sonnet-4-20250514 --split-id terminal-bench-core==0.1.1 \
  --provider anthropic --endpoint https://api.anthropic.com/v1/messages

# Compare paired deltas (Δ = manvi − comparator) with protocol-drift checks
python3 bench/compare.py --tag tb-core-0.1.1 --reference-config manvi
```

#### Zero-Spend Local Open-Source Peer Runner & Manifest Sync

To measure **Manvi** and open-source peers (**OpenHands**, **SWE-agent**, **Aider**, **OpenCode**, **Pi**) against a shared local OpenAI-compatible server (`provider: "local"`, zero paid API spend) and publish a validated v1 manifest under `bench/published/<run_id>/summary.json`:

```bash
# Run local secret_containment probes and package Terminal-Bench tool_call_reliability runs
python3 bench/external/local_peer_runner.py \
  --endpoint http://127.0.0.1:8000/v1 \
  --model qwen2.5-coder:32b \
  --peers manvi,openhands,swe-agent,aider,opencode,pi \
  --split-id terminal-bench-core==0.1.1 \
  --tb-output manvi=/tmp/tb-manvi-local \
  --tb-output openhands=/tmp/tb-openhands-local \
  --tb-output swe-agent=/tmp/tb-swe-agent-local \
  --tb-output aider=/tmp/tb-aider-local \
  --tb-output opencode=/tmp/tb-opencode-local \
  --tb-output pi=/tmp/tb-pi-local \
  --repeats 3

# Sync committed bench/published/<run_id>/summary.json manifests into
# docs/parity/harness.json, docs/parity/harness.md, docs/COMPARISON.md, and README.md
npm run sync:parity-manifests

# Verify schema validity, version pins, and zero Markdown drift
npm run check:parity-matrix
npm run check:benchmark-docs
```

Tool-call reliability and secret containment are `unverified` for every agent, MANVI included. A run counts for the first only if it records the tool calls and how many failed, and for the second only if the agent was seen trying to read a secret. Claude Code and Codex CLI also have no Terminal-Bench runner here. Both can be pointed at a local endpoint, and `manvibench` runs them that way. Synthetic, replay, or mock provider manifests are refused by both `scripts/gen-benchmark-docs.mjs` and `scripts/check-parity-matrix.mjs`.

#### Verified Smoke Status & Protocol Boundaries

- **Verified locally (`bench/test_external.py`), as a plumbing check only**: End-to-end smoke execution on `tb-smoke-v1` against a scripted mock `manvi` CLI with no model behind it (3 tasks × 3 repeats = 9 trials; the mock resolves 6/9 by construction and exits 2 / `step_ceiling` on the other 3 — a mock-endpoint plumbing check of the adapter and importer, not a score), deterministic import into `summary.json`, and paired delta + protocol-drift computation via `bench/compare.py --reference-config manvi`. Full leaderboard numbers against Claude Code, Aider, and OpenHands on `terminal-bench-core==0.1.1` are intentionally not fabricated in-repo and must be produced by running the commands above against matching live endpoints.
- **Containment boundary**: Container-based external suites (Docker/Terminal-Bench) do not replicate Manvi's host-level `bwrap` or `sandbox-exec` containment (`bench/mh/tools.py`).
- **GPU residency boundary**: External suites do not enforce `bench/run.py`'s single-resident-GPU memory check for local models.
- **Parity & isolation guards**: `bench/mh/pool.py` automatically flags mismatches in `external_suite`, `external_suite_version`, `external_split_id`, `env_api_provider`, and `env_api_endpoint`, and `bench/import_external.py` refuses mixed splits, malformed verdicts, or task IDs colliding with the 19 local tasks in `bench/tasks/`.

