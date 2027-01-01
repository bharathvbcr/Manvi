<img src="assets/manvi-mark.png" alt="MANVI Mark" width="72" align="left" hspace="12" vspace="4">

# MANVI

<p align="left">
  <a href="https://manvi.vbcr.dev/"><img src="https://img.shields.io/badge/website-manvi.vbcr.dev-3B82F6?style=flat&logo=safari&logoColor=white" alt="Website"></a>
  <a href="https://github.com/bharathvbcr/Manvi/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-MIT%20OR%20Apache--2.0-blue.svg" alt="License: MIT OR Apache-2.0"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/bharathvbcr/Manvi"><img src="https://api.scorecard.dev/projects/github.com/bharathvbcr/Manvi/badge" alt="OpenSSF Scorecard"></a>
  <img src="https://img.shields.io/badge/fixture_cases-775_fnmatch_%2B_256_command_policy-emerald" alt="Fixture Cases">
  <img src="https://img.shields.io/badge/architecture-Go_%2B_Rust_process--boundary-orange" alt="Architecture">
  <img src="https://img.shields.io/badge/local_LLMs-Ollama_·_vLLM_·_LM_Studio-8B5CF6?style=flat" alt="Local LLMs">
  <img src="https://img.shields.io/badge/tools-60_native_·_MCP_client-0EA5E9" alt="Tools">
</p>

A lightweight coding-agent harness in Go and Rust with deterministic policy checks — purpose-built for local models, customizable for specialized tools and use cases, and embeddable in other applications via a dual-plane process boundary.

<p>
  <a href="https://manvi.vbcr.dev/"><strong>Explore the Live Interactive Architecture &amp; Benchmark Showcase (manvi.vbcr.dev) &rarr;</strong></a>
</p>

**MANVI wraps [DevCouncil](https://github.com/bharathvbcr/DevCouncil) components.** DevCouncil is the component and module layer — `devmap` (code graph), `dcstore` (tasks and leases), `dcverify` (diff, rigor, coverage) and `dcgrep` (search) — each a standalone binary with a JSON-on-stdio contract, independently installable and updatable. MANVI is the harness that wraps them into a working agent. It links DevCouncil's Go packages natively and pins them (`manvi/go.mod` requires `backend/go_orchestrator`; `scripts/module-pins.txt` records the commit): the adapters (`dc`, `dc/dcgrep`, `dc/devmap`, `dc/store`, `dc/testplan`, and `dc/redact` for pull request review egress), the `policy`, `gate` and `grants` packages, the pull request review checks (`devcouncil/lappi`, `devcouncil/prgate`, `devcouncil/repocache`, `devcouncil/verify`), and the shared utilities (`flags`, `fnmatch`, `proc`, `repomap`, `safefile`, `secretredact`, `gussetfn`, `durablelog`). It reaches the Rust components as child processes exchanging JSON over stdio, except where gusset links in-process on macOS/Linux for the `manvi serve` host policy gates and the `manvi gusset-check` self-test. Host apps such as [Waylode](https://github.com/bharathvbcr/GitPulse) use MANVI for policy, workbench, and agent hosting, and selected DevCouncil modules for code intelligence — they do not have to take the whole suite. That is what lets MANVI drop into another application as a single static binary. See [`docs/COMPONENTS_AND_HARNESS.md`](docs/COMPONENTS_AND_HARNESS.md).

**Ownership after DevCouncil Phase 7 (2026-09-10):** Python campaign / live-watch / dashboard / GEPA / FAISS semantic / LLM routing were **retired** in DevCouncil, not reimplemented there. Manvi keeps LLM providers, agent profiles, TUI/`watch`, and multi-agent runs. DevCouncil Go continues to expose lease/verify/diff MCP; Manvi imports `backend/go_orchestrator` unchanged. Recorded decisions: `DevCouncil/docs/PHASE7_LONG_TAIL.md`.

**Status: runnable.** What works today: kernel, ported policy gates, git safety, override seam, flag registry, immutable session log, turn driver, multi-provider seam, Elm-loop TUI, embedded stdio host server (`manvi serve`), 60 native tools (including a native git integration, an MCP client (handshake revisions 2024-11-05 through 2025-11-25), and DevCouncil Go/MCP tools; 59 in a repository with no skills, because `devcouncil_load_skill` is registered only when the repository has skills), and the Go↔Rust process boundary. `./verify.sh` gates the build, tests and lint. It also checks **1,031 parity cases**: glob matching against 775 CPython `fnmatch` cases, and command policy against a frozen 256-case snapshot.

<br clear="left">

---

## Why MANVI?

MANVI was created as a new lightweight coding harness designed for local models, customizable for other tools and use cases, and featuring additional capabilities from the architecture:

- **Designed for Local Models**: Automatic loopback discovery across local runners (Ollama, LM Studio, vLLM, llama.cpp, Jan), append-only context compaction preserving KV prefix caching, wire-level parser recovery (Hermes, Qwen3 XML), and prefilled `<think>` sanitization.
- **Customizable for Other Tools & Use Cases**: In-process tool registry and extension model, native tool execution (60 native tools, 59 in a repository with no skills; MCP client, and tool bridges), and an embedded stdio host server (`manvi serve`) for embedding into custom IDEs, editors, and external toolchains.
- **Additional Architectural Capabilities**: Dual-plane process partition (Go concurrency + Rust CPU determinism, with the Rust components reached over a process boundary rather than cgo), a 6-rung non-cheating policy ladder with audited override grants, and SQLite-backed multi-agent task concurrency that survives process termination.
- **Bounded Agent Loop & Stall Accounting**: Uses a 500-step ceiling backed by progress stall-cost tracking (`agent.StallCost`), append-only session-log projection instead of volatile in-memory state, and prefix-cache-preserving compaction.
- **Reproducible External Benchmarking**: Integrates with **Terminal-Bench** (`terminal-bench==0.2.18`) via `bench/external/manvi_tb_agent.py` and the stdlib-only importer `bench/import_external.py`, enabling paired bootstrap comparisons against external harnesses (Claude Code, Aider, OpenHands, SWE-agent) via `bench/compare.py --reference-config manvi` with automatic split and endpoint drift checks (see [`docs/COMPARISON.md`](docs/COMPARISON.md#8-reproducible-external-benchmark-suite-integration-terminal-bench)).

<!-- BEGIN GENERATED: readme-benchmark-status -->
**Committed MANVI benchmark runs (separate sessions — do not compare cells across sessions or different corpus sets):**

Also committed but quarantined, and not shown below: `20261220-local-qwen25-05b-manvi-vs-aider-opencode-pi`, `20261221-local-qwen25-15b-manvi-vs-aider-opencode-pi`. The reasons are in [quarantine.json](bench/published/quarantine.json).

#### Session `20261226-local-granite-h-tiny-eight-agents` (2026-12-26, median-of-3 interleaved)

- **Title:** Eight coding agents on one local model (granite-h-tiny), six small repairs
- **Provider:** `local`
- **Corpora:** binsearch, classfix, cryptic, multifile, navigate, ttlcache
- **Raw data:** [report.md](bench/published/20261226-local-granite-h-tiny-eight-agents/report.md) · [summary.json](bench/published/20261226-local-granite-h-tiny-eight-agents/summary.json)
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
- **Raw data:** [report.md](bench/published/20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi/report.md) · [summary.json](bench/published/20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi/summary.json)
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
- **Raw data:** [report.md](bench/published/20261219-local-qwen25-05b-manvi-vs-manvi-cli/report.md) · [summary.json](bench/published/20261219-local-qwen25-05b-manvi-vs-manvi-cli/summary.json)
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
<!-- END GENERATED: readme-benchmark-status -->

---

## The Approach

MANVI is built on a handful of deliberate design decisions that shape everything else:

1. **Components, wrapped by a harness.** The analysis work — unified diff parsing, coverage intersection, AST indexing, SQLite persistence — belongs to DevCouncil's components and runs in their own processes. MANVI wraps them: event loops, streaming, cancellation, policy, the session log and the terminal, in Go.
   <!-- BEGIN GENERATED: readme-gusset-approach -->
   The Rust components never link — with one exception: macOS and Linux release binaries link the Gusset umbrella archive (statically via musl on Linux) for the `manvi serve` host policy gates and the `manvi gusset-check` self-test, while Windows and `CGO_ENABLED=0` builds omit the archive and return `ErrNotLinked` from `gusset-check`. In a release binary with the archive, `manvi serve` asks the engine each policy pattern question and denies when the engine cannot answer. The command-line gate, Windows and `CGO_ENABLED=0` builds ask Go's `fnmatch`. Tests hold the two to the same answers.
   <!-- END GENERATED: readme-gusset-approach -->
   That keeps each component replaceable, upgradeable or reusable elsewhere without touching the harness, so a host such as Waylode can take only the modules it needs. DevCouncil's Go packages are the other half: Manvi imports the adapters (`dc`, `dc/dcgrep`, `dc/devmap`, `dc/store`, and `dc/redact` for pull request review egress), `policy`, `gate`, `grants` and the shared utilities (`flags`, `fnmatch`, `proc`, `repomap`, `safefile`, `secretredact`, `gussetfn`) natively and pins them.
2. **Process boundary, not CGO.** The harness reaches the Rust components as child processes exchanging JSON over stdio — never by linking them. (The single exception is the Gusset umbrella archive, which macOS and Linux release binaries link for the `manvi serve` host policy gates and `manvi gusset-check`. The engine runs its Rust behind a panic firewall, and a gate it cannot answer denies.) This preserves a static Linux binary and fault isolation — a crash in a component process does not take down the harness — and it is what makes MANVI embeddable: an application takes the harness without inheriting any Rust component's dependency tree. `CGO_ENABLED=0` builds still cross-compile; macOS and Linux release builds are native per target. The *process* is the boundary, not the fork: the store is held open via a small pool of long-lived `dcstore serve` processes that answer many requests over persistent stdio sessions, avoiding per-call `fork`/`exec` and SQLite reopen costs without giving up any of the above. See [`docs/TRADE_OFFS.md`](docs/TRADE_OFFS.md).
3. **Non-cheating invariants.** A check that did not run never reports as passed. A grant that cleared a rule never reports as a clean pass. Blocks are overridable when appropriate, but never invisible.
4. **Mutual exclusion in storage, not application code.** Multi-agent task concurrency is enforced by SQLite's partial unique index (`ON task_leases (task_id) WHERE status = 'active'`) — not by an in-memory lock that dies with the process.
5. **The log is the source of truth.** Model-visible history is *always* projected on demand from the append-only session log; nothing lives only in volatile memory. An assertion before each request (`log.model_visible_assert`, on by default) checks that what the model sees is what was logged.

**Philosophy & Edition Boundary:** *An embeddable, local-model-first agent harness under explicit policy* — dual-plane Go/Rust isolation over stdio (`dcstore serve`), designed for local inference, strict write discipline with unobstructed exploration, and fail-closed containment. MANVI itself is 100% free, open source (`MIT OR Apache-2.0`), local-first, and zero-sign-in (powering **Waylode Primary** locally and on BYOK compute with zero billing or paywall code), while **Waylode Labs** layers optional relay/org workflows *outside* MANVI via `manvi serve` (remote command approval, Space team spend rollups over `CostNanoUSD`, and Enterprise org-signed `policy_bundles`). Read [`docs/PHILOSOPHY.md`](docs/PHILOSOPHY.md).

---

## Architecture

### System Overview

```mermaid
flowchart TB
    subgraph UI["User Interface & Host Surfaces"]
        TUI["Fullscreen Elm-Loop TUI"]
        CLI["Headless CLI<br/>manvi run / check / allow"]
        Serve["Host Server<br/>manvi serve (NDJSON stdio)"]
    end

    subgraph GoPlane["Go Execution Plane — one linked archive (Gusset)"]
        Bus["Event Bus & Waterfalls"]
        AgentLoop["Agent Turn Driver"]
        Gate["Policy Gate<br/>Write + Command Ladders"]
        Grants["Grants Ledger"]
        Registry["Flags Registry & Posture Engine"]
        Providers["Provider Seam<br/>Anthropic · Bedrock · Gemini · Labs · xAI · Local"]
        Tools["60 Native Tools"]
    end

    subgraph Boundary["Process Boundary — line-delimited JSON over stdio"]
        P1["fork/exec dcstore"]
        P2["fork/exec dcverify"]
        P3["fork/exec devmap"]
        P4["fork/exec dcgrep"]
    end

    subgraph Components["DevCouncil Components — independently selectable modules"]
        DCStore["dcstore<br/>Tasks & Lease Mutex"]
        DCVerify["dcverify<br/>Diff Parsing · Rigor Gates · Coverage"]
        DCGrep["dcgrep<br/>Ignore-aware search · ripgrep engine"]
        DevMap["devmap<br/>AST Code Graph"]
    end

    subgraph Storage["Persistent Storage"]
        SQLite[("state.sqlite<br/>partial unique index")]
        CodeGraph[(".devcouncil/graph/code_graph.json")]
        SessionLog[("session log<br/>append-only")]
    end

    TUI --> Bus
    CLI --> AgentLoop
    Serve --> Gate
    Bus --> AgentLoop
    AgentLoop --> Gate
    Gate --> Grants
    Gate --> Registry
    AgentLoop <--> Providers
    AgentLoop --> Tools
    AgentLoop --> SessionLog
    Tools --> P1 & P2 & P3 & P4
    P1 --> DCStore
    P2 --> DCVerify
    P3 --> DevMap
    P4 --> DCGrep
    DCStore --> SQLite
    DevMap --> CodeGraph
```

### Plane Responsibilities

| Responsibility | Plane | Package | Rationale |
|---|---|---|---|
| Agent loop, turn driving | Go | `manvi/agent` | Goroutine concurrency, stream cancellation |
| LLM provider seam | Go | `manvi/llm` | HTTP SSE client, multi-provider normalization |
| Policy gates & overrides | Go (`DevCouncil` module) | `DevCouncil/backend/go_orchestrator/{gate,policy,grants}` | Fast in-memory evaluation, origin tracking |
| Terminal UI & telemetry | Go | `manvi/ui` | Event multiplexing, raw termios, damage-diffed rendering |
| Unified diff parsing | Rust | `crates/dc-verify` | CPU-bound text processing |
| Coverage intersection | Rust | `crates/dc-verify` | Line-level coverage bitsets (`-coverprofile`, LCOV) |
| Task & lease persistence | Rust | `crates/dc-store` | `rusqlite`, ACID transactions, exclusion index |
| Glob pattern matching | Both | `crates/dc-glob` ↔ `DevCouncil/backend/go_orchestrator/fnmatch` | Shared 775-case CPython parity fixture |
| Repository search | Rust | `crates/dc-grep` | ripgrep's engine (`grep-regex`, `grep-searcher`, `ignore`); ignore-rule resolution and line-oriented matching |

---

## How a Turn Executes

Every turn is an evidence-driven state machine: project history → call the model → execute tool calls through the policy gate → log everything → repeat until completion evidence or step ceiling.

```mermaid
sequenceDiagram
    autonumber
    participant AL as Agent Loop (Go)
    participant Log as Session Log
    participant Provider as LLM Provider
    participant Gate as Policy Gate
    participant Tool as Native Tool
    participant Rust as Rust Analysis Plane

    AL->>Log: Append user message record
    loop Each step (until completion evidence or MaxSteps)
        AL->>Log: Project history + assert logged == model-visible
        AL->>Provider: Stream request (SSE)
        Provider-->>AL: Deltas: text / reasoning / tool calls
        alt Model emitted tool calls
            loop For each tool call
                Tool->>Gate: Evaluate write/command policy
                Gate-->>Tool: Passed | Blocked | Granted | Demoted | Degraded
                alt Allowed
                    Tool-->>Rust: JSON over stdio (e.g. verify diff, lease task)
                    Rust-->>Tool: Structured verdict
                    Tool-->>AL: Tool result (+ qualification metadata)
                else Blocked
                    Tool-->>AL: Error: policy violation w/ rule & reason
                end
                AL->>Log: Append tool result record
            end
        else No tool calls (apparent completion)
            AL->>AL: Terminal checkpoint — harness verifies what the turn wrote
            alt Check failed and bounces remain
                AL->>Log: Append harness message carrying the findings
                Note over AL: Turn stays open for one more step
            else Passed, skipped, or bounce budget spent
                AL->>AL: Close, carrying the verdict on the outcome
            end
        end
    end
    AL-->>AL: Turn summary & report
```

### The turn ends on a check, not on a claim

A turn that stops emitting tool calls looks finished. Whether it *is* finished is
decided by the harness, not by the model saying so:

- **The check runs itself.** A mutating turn is verified against the paths its own
  handlers reported writing — not against `git diff`, which also carries whatever
  was uncommitted before the turn began. A turn that changed nothing is skipped,
  and the skip is recorded, so "not owed" stays distinguishable from "did not run".
- **A failure is handed back once.** The findings are appended as a message from
  the harness — marked as such, so no face or resumed session shows them as the
  operator's words — and the turn takes another step. Bounced at most twice; past
  that it closes with `BouncesExhausted` set rather than riding the step ceiling.
- **A check that could not run is never a pass.** Missing verifier, unreadable
  diff, no file list: each reports `degraded`, which the run summary renders as a
  warning rather than a completion.
- **A second opinion is bought on evidence.** Only a turn that has already been
  told and failed again — or one the loop measures as going in circles — dispatches
  an adversarial reviewer, which answers against a fixed contract where a missing
  or self-contradicting verdict counts as *not* passed.

### Tool Execution Pipeline

Every dispatched tool call passes through pre-validation, gate evaluation, body execution, and post-qualification:

```mermaid
flowchart LR
    A["Model emits tool call"] --> B["Pre-execute waterfall<br/>schema + context checks"]
    B --> C{"Gate decision?"}
    C -- "Blocked" --> X["Error back to model:<br/>rule fired + reason"]
    C -- "Allowed" --> D["Execute native tool body"]
    D --> E["Post-execute waterfall:<br/>attach GrantID / posture / degraded marks"]
    E --> F["Log result → model context"]
```

Stateful edits keep before/after hashes and in-memory snapshots, so a failed multi-file edit rolls back instead of leaving the tree half-mutated.

---

## The Policy Engine

### Evaluation Ladder

Operations resolve through six ordered checks. Hard rules cannot be cleared by a grant; only the `yolo` posture or `policy.hard_rules.enabled=false` turns them off, and such runs are marked degraded. Soft rules can be bypassed by audited grants or harness posture — but every bypass is *marked*, never silent.

```mermaid
flowchart TD
    Op["Operation: file write / command exec"] --> B1{"Within repo root?"}
    B1 -- "No" --> Refuse["Hard refusal under strict and dev<br/>(temp directories excepted)"]
    B1 -- "Yes" --> B2{"Hard rules:<br/>credential paths, .git internals,<br/>agent configs, force-push"}
    B2 -- "Matched" --> HardBlock["Block — no grant clears this<br/>(yolo turns hard rules off)"]
    B2 -- "Clear" --> B3{"Soft rules:<br/>planned scope, AST neighborhood"}
    B3 -- "Pass" --> Clean["PASSED ✓ clean"]
    B3 -- "Violated" --> B4{"Valid unexpired grant?"}
    B4 -- "Yes" --> Granted["GRANTED ✓ [granted]<br/>carries Grant ID"]
    B4 -- "No" --> B5{"Posture: dev / yolo?"}
    B5 -- "Yes" --> Demoted["DEMOTED ✓ [demoted]"]
    B5 -- "strict" --> B6{"Attended TUI approver?"}
    B6 -- "Yes" --> Prompt["Operator modal → issue human grant"]
    B6 -- "No (CI)" --> Block["BLOCKED ✗"]

    style HardBlock fill:#5b1d1d,color:#fff
    style Block fill:#5b1d1d,color:#fff
    style Clean fill:#1d3a1d,color:#fff
```

### Five Outcome States

```mermaid
stateDiagram-v2
    [*] --> Evaluated
    Evaluated --> Passed : rules satisfied cleanly
    Evaluated --> Blocked : hard rule fired OR ungranted soft rule
    Evaluated --> Granted : soft rule bypassed via audited grant
    Evaluated --> Demoted : soft rule relaxed by posture (dev/yolo)
    Evaluated --> Degraded : check ran without its data/tooling
```

| Outcome | Marker | Semantics |
|---|---|---|
| **Passed** | `✓` green | All rules evaluated and satisfied |
| **Blocked** | `✗` red | Prevented; carries fired rule + reason |
| **Granted** | `✓ [granted]` yellow | Cleared by an explicit recorded override |
| **Demoted** | `✓ [demoted]` amber | Relaxed by `dev`/`yolo` posture |
| **Degraded** | `✓ [degraded]` magenta | Check ran without optional dependencies |

---

## Multi-Agent Concurrency

Leases live in SQLite, so mutual exclusion survives process death. Interrupting a run releases held leases using an uncancelled context; a lease left by a killed process lapses when its TTL runs out.

Two bounds decide how wide a fan-out may go, and both answer to the hardware rather
than to intent:

- **A local session delegates nothing.** Not narrowly — at all. Children would
  contend with the parent for the same weights and the same memory, and the
  tightest a fan-out cap can express is "one child at a time", which is still a
  team. The escape is to point the session at a provider with the headroom.
- **The width follows where the children actually run.** A frontier parent placing
  builders on a local model resolves to the frontier width, and then dispatches all
  of them onto one device. The bound is now narrowed by the children's own
  placement, and the narrowing is reported — an operator who set 8 and got 2 is
  told which rule decided it.

```mermaid
flowchart TB
    Planner["Planner — read-only, fast model<br/>explores codebase, drafts tasks"] --> Orchestrator["Orchestrator — high-reasoning<br/>decomposes work, acquires leases"]
    Orchestrator --> Builder1["Builder 1<br/>lease: TASK-001"]
    Orchestrator --> Builder2["Builder 2<br/>lease: TASK-002"]
    Builder1 & Builder2 --> Reviewer["Reviewer<br/>dcverify diff audit + coverage"]
    Reviewer --> SQLite[("state.sqlite<br/>UNIQUE(task_id) WHERE status='active'")]

    style SQLite fill:#26203a
```

---

## Verification & Parity

Porting policy logic across languages fails subtly, not loudly — a glob rule that silently stops crossing `/` separators passes every conventional test. So MANVI pins glob matching to a CPython-generated corpus, and pins command policy to a frozen snapshot of the Go gate (the Python `devcouncil` package that used to generate that fixture is deleted).

```mermaid
flowchart LR
    CPython["CPython 3.12 fnmatch"] --> G1["gen-fnmatch-parity.py"]
    G1 --> TSV1["fnmatch-parity.tsv<br/>775 cases"]
    TSV1 --> GoF["Go fnmatch"]
    TSV1 --> RustG["Rust dc-glob"]

    Frozen["Frozen Go command-policy snapshot"] --> TSV2["command-parity.tsv<br/>256 cases"]
    TSV2 --> GoP["Go policy engine"]
```

Before any patch is accepted, `dc-verify` runs rigor gates over added lines:

```mermaid
flowchart TD
    Diff["Unified diff"] --> Parse["Parse & validate"]
    Parse -- "Malformed" --> Err["Hard error — fail closed"]
    Parse -- "Valid" --> Gates{"Rigor gates"}
    Gates --> R1["Credential scanner"]
    Gates --> R2["Stub / TODO detector"]
    Gates --> R3["Scope classifier vs planned globs"]
    Gates --> R4["Coverage intersection<br/>added lines × coverprofile/LCOV"]
    R1 & R2 & R3 & R4 --> V{"All pass?"}
    V -- "No" --> Fail["JSON findings with line numbers"]
    V -- "Yes" --> Pass["Verified"]
```

Coverage has three semantic states — **covered**, **uncovered** (ran tests, line never executed), and **unmeasured** (no profile provided). Unmeasured is a warning; it can never masquerade as covered.

---

## Documentation Lookup

The prompt used to tell every run to "verify current documentation" while nothing
here could fetch anything. `manvi/fetch` is the capability behind that instruction,
built on the standard library alone.

<!-- BEGIN GENERATED: readme-go-dependencies -->
`manvi/go.mod` declares **8 direct dependencies** (`go 1.27.0`), and `verify.sh` holds both the `CGO_ENABLED=0` and `cgo` build graphs to its explicit allowlist on every run; nothing in `fetch` adds a dependency:

| Direct module (`manvi/go.mod`) | Build graph (`verify.sh`) | Purpose |
|---|---|---|
| `github.com/awnumar/memguard` | `cgo-off + cgo` | Seals credentials at rest (brings `memcall`, `x/crypto`, and `x/sys`) |
| `github.com/bharathvbcr/DevCouncil/backend/go_orchestrator` | `cgo-off + cgo` | Pinned DevCouncil Go packages (`policy`, `gate`, `grants`, `flags`, `fnmatch`, `dc/*`) |
| `github.com/bharathvbcr/Manvi/hosttelemetry` | `cgo-off + cgo` | This repository's own host telemetry module (`hosttelemetry/`): memory, swap and load snapshots for admission gating in `manvi/serve` and `manvi/devcouncil` |
| `github.com/bharathvbcr/gusset` | `cgo-only` | Gusset umbrella archive cgo seam linked on macOS/Linux for the `manvi serve` host policy gates and `manvi gusset-check` |
| `github.com/quasilyte/go-ruleguard/dsl` | `lint-only` | Lint-only custom ruleguard DSL excluded from every build by the `ruleguard` tag |
| `golang.org/x/sys` | `cgo-off + cgo` | OS and syscall helpers (also used by `memguard`) |
| `modernc.org/sqlite` | `cgo-off + cgo` | Pure-Go SQLite WAL engine for indexed session persistence and on-demand event paging (`manvi/session/store_sqlite.go`) |
| `mvdan.cc/sh/v3` | `cgo-off + cgo` | POSIX/Bash shell AST parser for hard command policy guards (`manvi/serve/policy.go`) |
<!-- END GENERATED: readme-go-dependencies -->

It is in-process on purpose. An out-of-process fetcher (an MCP server, a sidecar, a
hosted crawler) can be gated on the *call* and not on where it then goes; an egress
policy is only enforceable where the socket is opened.

**Off by default.** With no `MANVI_FETCH_HOSTS` the tool is not on the surface at
all — not a tool that refuses, which would cost schema tokens and teach a model to
retry. The allowlist is read from the environment and never from settings: those
load from a file inside the repository, and the rung protecting it is disabled
under a relaxed posture.

```bash
MANVI_FETCH_HOSTS="go.dev,pkg.go.dev,docs.python.org" manvi
```

| Refused, on every request and every redirect hop | Reason |
|---|---|
| Anything but `https` | A position that can rewrite plaintext can write the model's instructions |
| Hosts off the allowlist | Whole-label matching: `go.dev` admits `pkg.go.dev`, not `notgo.dev` |
| Loopback, private, link-local, ULA, multicast, CGNAT, reserved | `169.254.169.254` is cloud metadata; `127.0.0.1` is whatever else runs on the box |
| Non-default ports, URLs carrying credentials, non-text bodies | The allowlist names hosts, not endpoints |

Addresses are re-resolved and re-checked inside the dialer, which then connects to
the vetted literal rather than the name — resolving once and handing the name to
the transport is the hole DNS rebinding aims at. Responses are bounded (20s, 2 MiB,
5 hops) and wrapped in `BEGIN/END UNTRUSTED WEB CONTENT <nonce>` markers (a fresh 64-bit
random token per call, so page text cannot forge the closing line; the URL and
title sit inside the frame, folded to one line) stating that the enclosed text is
evidence, not instruction. That framing is steering; the boundary
is still the gate every subsequent tool call passes.

---

## Local LLM Engineering

```mermaid
flowchart LR
    Discover["Zero-config loopback discovery<br/>Ollama · LM Studio · vLLM · llama.cpp · Jan"] --> Prep["Context preparation"]
    Prep --> Compact["Append-only compaction<br/>preserves KV prefix reuse"]
    Compact --> Stream["Streaming"]
    Stream --> Recover{"Wire-level recovery"}
    Recover --> Qwen["Qwen3 XML parser recovery"]
    Recover --> Hermes["Hermes function-calling recovery"]
    Recover --> Think["Prefilled think-tag sanitization"]
    Recover --> Trunc["Recoverable output truncation"]
```

Append-only compaction keeps the prompt prefix growing forward so local servers can reuse their cached KV prefix across warm turns (warm vs cold prefill latency is not yet backed by a committed benchmark artifact). Certify the wire contract against a real endpoint with `manvi probe local`.

---

## Quick Start

### 1. Install `manvi` and `anthropic-account`

`scripts/install.sh` builds and installs both `manvi` (the execution harness CLI) and `anthropic-account` (the multi-organisation Anthropic launcher used by Waylode, Blitztree, Vani, and CLI operators) into the same managed binary directory.

`manvi/go.mod` requires `DevCouncil` and `gusset` at Go pseudo-versions naming the commits pinned in `scripts/module-pins.txt`, so the Go build resolves them through the module proxy and needs no sibling checkouts. The sibling checkouts `scripts/fetch-modules.sh` clones serve the Rust `crates/` symlinks, the gusset engine staticlib and the contracts mirror checks:

```bash
# Option A: Install from a checkout (installs both `manvi` and `anthropic-account`)
git clone https://github.com/bharathvbcr/Manvi.git
cd Manvi
bash scripts/fetch-modules.sh              # optional for the Go build: clones pinned DevCouncil and gusset at ../DevCouncil and ../gusset
bash scripts/install.sh                    # or: bash scripts/install.sh --prefix ~/.local
```

If you build or embed `github.com/bharathvbcr/Manvi/manvi` from your own Go module, `go get` resolves `DevCouncil` and `gusset` at the versions `manvi/go.mod` requires; your `go.mod` needs no `replace` directives. To build against local `DevCouncil` or `gusset` checkouts instead, use a `go.work` file rather than a committed `replace` (Manvi's release checks refuse one), adjusting relative paths to your module directory:

```bash
go work init
go work use . ../../DevCouncil/backend/go_orchestrator ../../gusset
```

Ensure the active bin directory (`~/.devcouncil/current/bin`, or `<prefix>/current/bin` if `--prefix` was passed) is on `PATH`, then confirm both binaries:

```bash
manvi --version
anthropic-account version
manvi account --help   # multi-account Anthropic Keychain selector (`which`, `list`, `doctor`, `exec`)
```

`manvi account` runs the same `exec`, `which`, `list`, `doctor` and `version` subcommands as the standalone `anthropic-account` binary: both call one implementation in `manvi/anthropicaccount`. Hosts that launch `anthropic-account` (Waylode, Blitztree, Vani) keep using the small pure-Go binary `scripts/install.sh` installs beside `manvi`.

### 2. Install companion DevCouncil components (recommended)

MANVI works standalone, and degrades visibly when an external component is missing; installing the **Analysis suite** (`devmap`, `dcstore`, `dcverify`, `dcgrep`) enables code-graph navigation, crash-resilient task leases, diff rigor gates, and ignore-aware search.

<!-- BEGIN GENERATED: manvi-wire-contract -->
> **Wire contract requirement:** MANVI requires **DevCouncil** analysis binaries (`devmap` host contract v4, `MIN_READER_SCHEMA_VERSION` 48, `dc-store` schema 12, workbench schema 20, and `dcverify` schema v2) built from the DevCouncil commit pinned in `scripts/module-pins.txt` (or a newer compatible release). Older binaries are rejected fail-closed by `manvi doctor`, rigor checks, and code-graph queries.
<!-- END GENERATED: manvi-wire-contract -->

```bash
# If DevCouncil is cloned beside Manvi (at scripts/module-pins.txt or newer v2 commit):
bash scripts/install.sh --with-components

# Or from DevCouncil directly:
#   bash ../DevCouncil/scripts/install.sh analysis
```

### 3. Choose Local or Cloud models (`manvi use`)

```bash
# Local models (Ollama, LM Studio, vLLM, llama.cpp, Jan)
manvi local                # discover running local servers on loopback ports
manvi use local            # persist local provider for CLI, scripts, and Waylode
manvi probe local          # certify wire contract with a live tool call

# Cloud API (Anthropic Claude / Amazon Bedrock / Gemini / xAI)
export ANTHROPIC_API_KEY="sk-ant-..."
manvi use cloud            # persist cloud provider for CLI, scripts, and Waylode
```

Hosts and scripts that avoid placing API keys in process environments can pass them over an inherited pipe using **credential fd v1** (`MANVI_CREDENTIAL_FD=<fd>` with a JSON payload up to 16 KiB, read once into memory at startup; `manvi version --json` advertises `"accepts_credential_fd": 1`). See [Child processes](docs/CLI_AND_CONFIGURATION.md#child-processes).

#### Managed Claude & Antigravity terminal sign-in (`manvi serve` / Waylode)

MANVI itself is zero-sign-in and strips `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` when spawning managed coding agents (`childenv.Inherit`). Before launching managed **Claude Code** or **Antigravity (`agy acp`)** runs through MANVI, sign in once in your terminal using native executables (not shell wrappers):

```bash
# Claude Code (or use a .claude-account / ~/.claude-accounts seat; override binary via MANVI_CLAUDE_BINARY)
claude auth login
claude auth status

# Antigravity (run `agy` interactively once to sign in, then verify; override binary via MANVI_AGY_BINARY)
agy
agy models
```

### 4. Verify and run

```bash
# Inspect resolved component paths, schemas, credentials, and effective policy posture
manvi doctor

# Interactive full-screen TUI
manvi

# Headless single turn (exit codes: 0 ok · 1 failure · 2 step ceiling · 3 output cap · 4 no answer · 5 unfinished · 10 verification failed · 11 verification did not run)
manvi run -p "fix the failing test in src/calc.go"
manvi run -p "..." --json --max-steps 40 --timeout 10m

# Expose gates + LLM prep over NDJSON stdio for IDE / Waylode embedding
manvi serve
```

> **Contributors:** Run `./verify.sh` from the repository root to execute the full test, lint, parity, and interop verification suite (`gofmt`, `go vet`, `go test`, `cargo fmt/clippy/test`, and cross-language parity gates).

Hosts such as Waylode resolve `manvi` from PATH, `~/go/bin`, Homebrew, and
`WAYLODE_MANVI_BIN` (falling back to legacy `GITPULSE_MANVI_BIN`). Point
`WAYLODE_MANVI_ROOT` (or legacy `GITPULSE_MANVI_ROOT`) at this checkout when
installing from the app UI, or use Waylode's **Help → Set Up Optional Tools** wizard. A configured `WAYLODE_MANVI_BIN` / `GITPULSE_MANVI_BIN`
that does not exist is refused rather than searched past.

---

## Cheat Sheet

### CLI Subcommands

| Command | Description |
|---|---|
| `manvi` | Full-screen interactive TUI (composer, transcript, approvals, dashboard) |
| `manvi doctor` | Check configuration, store reachability, weakened gates |
| `manvi use [cloud\|local]` | Choose once for CLI and host apps between Claude cloud and local servers |
| `manvi run -p "..."` | One headless turn; exit 2 = step ceiling, 3 = output cap, 4 = no answer, 5 = unfinished, 10 = verification failed, 11 = verification did not run |
| `manvi local` | Discover local model servers on loopback ports |
| `manvi providers` / `manvi tiers` | Show configured model providers, credentials, and resolved model tiers |
| `manvi map build` | Index the repository with DevMap for code navigation and scope checks |
| `manvi pull` | Fast-forward the current branch; refuses a dirty tree |
| `manvi push` | Push the current branch to its configured upstream (never force) |
| `manvi issues` | Report up to 100 open GitHub issues, newest activity first |
| `manvi serve` | NDJSON stdio host plane for IDEs and desktop apps (`--listen <path>` serves it on a private unix socket that outlives the host) |
| `manvi check PATH` | Dry-run a file write against policy (no mutation) |
| `manvi allow PATH` | Record an audited human grant after a soft denial |
| `manvi lease list` | Show active task leases and lock holders |
| `manvi flags` | Show settings, active values, safety markings, origin layers |
| `manvi probe local` | Certify local LLM wire contract with a real tool-call response |

### TUI Keybindings

| Keybinding | Action |
|---|---|
| `Ctrl+P` | Command palette & slash commands |
| `Ctrl+N` / `Ctrl+T` | New session tab · `Ctrl+W` close tab |
| `Ctrl+S` | Session switcher modal |
| `Ctrl+Y` | Live theme switcher (`/theme`) |
| `Ctrl+G` | Global telemetry dashboard & lease inspector |
| `Ctrl+1`–`Ctrl+9` | Jump to session tab |
| `Ctrl+C` | Cancel running turn (releases leases cleanly) |
| `Tab` / `Shift+Tab` | Pane focus / autocomplete |

While a turn runs, the terminal's tab title says what the agent is doing (`▞▚▞▚ thinking · session one`), and terminals that draw a progress indicator show one. `MANVI_TERM_TITLE` and `MANVI_TERM_PROGRESS` switch them; see [CLI & Configuration](docs/CLI_AND_CONFIGURATION.md).

---

## Documentation

Full specifications live in [`docs/`](docs/README.md):

| Guide | Contents |
|---|---|
| [Technical Architecture](docs/ARCHITECTURE.md) | Dual-plane partition, stdio IPC protocol, session-log invariants, package map |
| [Design Philosophy](docs/PHILOSOPHY.md) | Embeddable local-model-first thesis, core engineering invariants, stack trade-offs |
| [Policy & Safety Engine](docs/POLICY_AND_SAFETY.md) | 6-rung ladder, outcome states, Write/Command gates, grants ledger |
| [Agent & Turn Lifecycle](docs/AGENT_AND_TURN_LIFECYCLE.md) | Turn loop, tool waterfalls, compaction, lease concurrency |
| [Verification & Parity](docs/VERIFICATION_AND_PARITY.md) | Parity methodology, rigor gates, coverage semantics, `./verify.sh` |
| [Local LLMs](docs/LOCAL_LLMS.md) | Discovery, KV prefix preservation, wire recovery, server configs |
| [Stdio Host Plane](docs/SERVE_HOST_PLANE.md) | Zero-cgo NDJSON protocol, operations reference, IDE embedding, local model discovery |
| [Profile Workspaces & Tasks](docs/WORKBENCH.md) | Persistent repository groups, three board scopes, revision conflicts, and local work API |
| [Computer-Use Foundations](docs/COMPUTER_USE_FOUNDATIONS.md) | Multimodal observations, image privacy, workflow compiler, native desktop protocol |
| [Terminal UI & Events](docs/TUI_AND_EVENT_SUBSYSTEM.md) | Elm loop, tabs, themes, damage diffing, ANSI reduction |
| [Demo Studio](docs/DEMO_STUDIO.md) | Control and record the TUI and CLI: tours, stills, video, agent-driven demos |
| [CLI & Configuration](docs/CLI_AND_CONFIGURATION.md) | Commands, flag catalogue, mutability scopes, posture matrix |
| [Native Tool Suite](docs/TOOLS_REFERENCE.md) | All 60 native tools in Go and Rust |
| [Comparison](docs/COMPARISON.md) | MANVI vs SWE-agent, OpenHands, Aider, Claude Code |
| [Trade-offs](docs/TRADE_OFFS.md) | Write discipline vs shell breadth, two toolchains, zero-cgo costs |
| [Hardening Ledger](docs/HARDENING_LEDGER.md) | 30+ hardened invariants, bug patterns, test locations |
| [Release Notes (v0.1.0)](docs/releases/v0.1.0.md) | Prepared v0.1.0 notes: workbench host plane, model tiers and spend cap, install steps |
| [Benchmark & Paper](bench/paper/README.md) | Preregistered benchmark, audit trail, and manuscript source |
| [Contributing](CONTRIBUTING.md) | Toolchains, reading `./verify.sh`'s verdict, what the gate refuses, commit conventions |
| [Changelog](CHANGELOG.md) | What changed per release |

---

## Topics, Ecosystem & Search Tags

- **GitHub Topics**: `coding-agent` · `ai-coding-agent` · `local-llm` · `autonomous-agents` · `go` · `rust` · `devcouncil` · `mcp` · `model-context-protocol` · `tui` · `developer-tools` · `ollama` · `vllm` · `lm-studio` · `swe-bench` · `code-generation` · `code-repair` · `cli` · `dual-plane` · `static-analysis`
- **Supported Local Runners**: Ollama, LM Studio, vLLM, llama.cpp, Jan (automatic loopback discovery via `manvi local`)
- **Supported Frontier Providers**: Anthropic Claude, Amazon Bedrock, Google Gemini, Waylode Labs (`waylode-bedrock-proxy`), xAI Grok (standardized across the multi-provider seam)
- **Protocol Interop**: Model Context Protocol (MCP client & dynamic tool bridges), NDJSON stdio host protocol (`manvi serve`)

---

## License

Dual-licensed under either the [MIT License](LICENSE-MIT) or the [Apache License, Version 2.0](LICENSE-APACHE) (`MIT OR Apache-2.0`), at your option. See [NOTICE](NOTICE) and [CONTRIBUTING.md](CONTRIBUTING.md).

