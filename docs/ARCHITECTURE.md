# MANVI Technical Architecture Specification

This document provides a comprehensive architectural reference for **MANVI** (*of Manu*), a self-hosted, dual-plane coding-agent harness built in pure Go and Rust.

---

## 1. High-Level Architectural Vision

**MANVI wraps DevCouncil components. DevCouncil is the components and modules.**

DevCouncil owns the components. Four are already Rust and ship as standalone binaries with a JSON-on-stdio contract: the code-intelligence graph (`devmap`), the task and lease store (`dcstore`), the deterministic verifier (`dcverify`), and the repository searcher (`dcgrep`). Each is useful on its own and to any coding agent or host that speaks the contract, not only this one. A host can update one module, or take only a subset.

MANVI is the harness that wraps them into a working coding agent: it drives the turn loop, the provider seam, the policy ladder, the session log and the terminal, and it reaches every component across that one boundary. It is not a rewrite of DevCouncil and does not replace it; it is what turns a set of components into something an operator or another application can run. Waylode uses that wrap for policy, workbench, and agent hosting, and selected DevCouncil crates for code intelligence.

**That makes MANVI embeddable.** Because the harness is a single Go binary (static on Linux) whose only external contract is `fork`/`exec` plus line-delimited JSON, it drops into other applications without dragging an interpreter, a shared library, or a package manager behind it. macOS and Linux release builds link exactly one Rust archive, the Gusset umbrella archive (for `manvi gusset-check` and the host policy gates of `manvi serve`; Go's `fnmatch` runs every other policy pattern decision); no DevCouncil component is ever linked. `manvi serve` exposes the whole harness — policy enforcement, capability discovery, token budgeting, completion settling — over NDJSON on stdio, which is what an IDE, an editor extension, or a host process integrates against. See [`SERVE_HOST_PLANE.md`](SERVE_HOST_PLANE.md).

The host plane is assembled from immutable per-server modules. Built-in policy,
local-model, and chat handlers use the same router as optional services; the
stock command adds deep devmap status and bounded graph queries through the
existing `dc/devmap` client (DevCouncil's `backend/go_orchestrator/dc/devmap`). Hosts negotiate the final operation set in
`hello.ops`, and Go embedders can add or explicitly replace one handler through
`serve.Options.Modules` without editing the dispatch loop. The router is frozen
before input is read, so the negotiated contract cannot drift mid-run.

An explicit `--workbench-db` enables profile task and workspace storage through
`serve.WorkbenchModule`. The Go client reuses the bounded persistent `dcstore`
transport; the canonical SQLite transactions and queries live in DevCouncil's
`dc-store` Rust crate (symlinked via `crates/dc-store`). Profile `work_*` records are separate from repository execution tasks and
leases. Native Rust hosts can call that same crate without a second query engine.
Schema four retains version-bound enhancement proposals, field locks,
transactional selected acceptance/undo and generation ownership, and adds
transactional on-save scheduling with versioned automation settings.
The optional `serve.EnhancementRunner` claims attempts before using the CLI's
existing provider factory asynchronously. Cancellation requires actual worker
acknowledgement; expired unresolved work is never an automatic retry. Storage
CRUD does not start model calls. Hosts can read provider/model selection through
`work.enhancements.configuration` without opening storage or resolving a provider.
Waylode exposes proposal review, edits preserving original model output, and
selected acceptance/undo. Automatic preparation shares the existing proposal
slot and quota; disabling automation cancels pending/running automatic work
through the same lifecycle. A coalescing coordinator wakes after committed text
saves, resumes prepared work after restart, and pauses uncertain claimed attempts.
Waylode exposes profile settings and worker status with one shared visible-board
timer; a failed wake cannot invalidate a committed save. Managed Codex supervision
is implemented by the separate provider protocol described below.
Schema five adds durable terminal attempt records and one immutable canonical
brief per attempt. A launch claim is consumable once, including across host
restart; exact claim replay returns `claim_consumed`. Recorded process outcomes
never accept tasks. Waylode validates actual checkout/branch observations at
preparation and claim time. Process launch, provider permissions and termination
proof remain host integration work, not properties of these storage records.
Schema six records private activity entries transactionally with run/enhancement
outcomes. Schema seven adds opt-in notification preferences, scoped mutes, local
quiet hours and delivery records. A unique claim records uncertainty before the
host's OS side effect; a missing callback never authorizes another submission.
Saved activation and acknowledgment remain separate from task/proposal acceptance.
Manvi owns these store contracts; Waylode owns OS authorization, delivery and
activation callbacks. Store tests do not prove that an OS displayed a banner.
Schema eight binds permission requests/questions to an immutable run, task,
repository, payload digest and callback identity. Human decisions, one-use
delivery claims and provider resolution are separate states of progress. The
Go client hashes captured/retained payloads; the Rust store validates revisions,
expiry and ownership. Waylode exposes review controls while reserving capture,
claim and resolution for the owning host.
Schema nine distinguishes managed and terminal run claims. `codingagent` owns
Codex's bounded stdio protocol, effective-setting verification and one-use callback
responses. Schema ten makes `serve.ManagedRunner` claim and spawn first; Waylode
records native process identity before Manvi initializes an ephemeral thread,
verifies its effective settings and sends one model turn. Known pre-spawn failures
release their claim; uncertain starts retain it. Failed initialization preserves
the process receipt and records provider failure without fabricating thread data.
Provider completion, process reaping and task acceptance remain separate. The real
read-only native/provider path, managed Claude and Antigravity ACP adapters
(`manvi/codingagent`), detached socket-served `manvi serve --listen`, and process-group
reaping are landed on `main`; real-account approval variants, installed notification
qualification, and code-review/sync workflows remain open.
Schema eleven separates the archive from Done: `archived` is a task flag
independent of status, with a store-maintained `completed_at`, checklists,
typed task links and `items.restore` for deleted tasks. Its upgrade archives
every Done task, and hosts on schema ten refuse the upgraded profile; Manvi's
DevCouncil pin (`scripts/module-pins.txt`) carries workbench schema twenty (`CHANGELOG.md`).
See [Workbench](WORKBENCH.md) for supported operations, bounds and remaining
product integration work.

The internal split is then a second, orthogonal decision: two planes divided strictly on **IO-bound concurrency vs CPU-bound determinism**.

```mermaid
flowchart TB
    subgraph UserInterface["User Interface & Telemetry"]
        TUI["Fullscreen Elm-Loop TUI (manvi tui)"]
        CLI["CLI Commands (manvi check / lease / allow)"]
        Stream["NDJSON CI Event Sink (manvi watch --json)"]
    end

    subgraph GoPlane["Go Execution Plane (links one archive: Gusset engine)"]
        Bus["Event Bus & Sinks (ui.Event)"]
        AgentLoop["Agent Turn Driver & Waterfalls"]
        Registry["Flags Registry & Posture Engine"]
        Gate["Policy Gate (Write & Command Gates)"]
        Grants["Grants Ledger (Human & Agent Overrides)"]
        Providers["Provider Seam (Anthropic, Bedrock, Gemini, Labs, xAI, Local)"]
        Tools["DevCouncil Native Tool Suite"]
    end

    subgraph ProcessBoundary["Process Boundary (JSON over stdio)"]
        IPC1["fork/exec dcstore"]
        IPC2["fork/exec dcverify"]
        IPC3["fork/exec devmap"]
        IPC4["fork/exec dcgrep"]
    end

    subgraph Components["DevCouncil Components (resolved from PATH; MANVI links none of them)"]
        DCStore["dcstore (Tasks & Lease Mutex)"]
        DCVerify["dcverify (Diff Parsing, Rigor Gates, Coverage)"]
        DCGrep["dcgrep (Ignore-aware repository search, ripgrep engine)"]
        DevMap["devmap (AST Code Graph & Adjacency)"]
    end

    subgraph Storage["Persistent Storage"]
        SQLite[("state.sqlite (partial unique index)")]
        CodeGraph[(".devcouncil/graph/code_graph.json")]
        SessionLog[("session log (append-only)")]
    end

    UserInterface --> Bus
    Bus --> AgentLoop
    AgentLoop --> Gate
    Gate --> Grants
    Gate --> Registry
    AgentLoop --> Providers
    AgentLoop --> Tools
    Tools --> IPC1 & IPC2 & IPC3 & IPC4
    IPC1 --> DCStore
    IPC2 --> DCVerify
    IPC3 --> DevMap
    IPC4 --> DCGrep
    DCStore --> SQLite
    DevMap --> CodeGraph
    AgentLoop --> SessionLog
```

### Architectural Axioms

1. **Process Boundary, Not CGO**: Go and Rust communicate strictly over child process boundaries, exchanging JSON objects over `stdin`/`stdout`. Linking components via `cgo` would sacrifice instantaneous cross-compilation, static binary portability, and process isolation. The one exception is the **Gusset umbrella archive**: macOS and Linux release binaries link that single Rust archive for the `manvi gusset-check` boundary self-test (Linux releases stay static against musl), and for the host policy gates of `manvi serve`, while every other gate matches patterns with Go's `fnmatch` (Windows and `CGO_ENABLED=0` builds omit the archive and return `ErrNotLinked` from `gusset-check`). What the axiom fixes is the *process*, not a fork per call: `dcstore` is additionally reachable as a `serve` session that answers many requests over one process, holding one SQLite connection across them, and gives up none of the four.
2. **Mutual Exclusion in Storage, Not Application Code**: Multi-agent task concurrency is guaranteed by SQLite's partial unique index (`ON task_leases (task_id) WHERE status = 'active'`), not by an in-memory lock in Go.
3. **Session Log Invariant**: The history provided to LLMs is *always* projected on demand from the append-only session log, never accumulated in volatile local memory.
4. **Restricted Third-Party Dependencies in Go**: The Go execution plane uses standard library `syscall` termios, pure Unicode width routines and custom damage-diffed terminal painting. The only non-standard-library packages are the allowlisted direct dependencies listed in [section 7](#7-restricted-dependency-design) (`manvi/go.mod`, enforced by `verify.sh`).

---

## 2. Dual-Plane Responsibilities

| Responsibility Area | Plane | Implementation | Rationale |
|---|---|---|---|
| **Agent Loop & Turn Driving** | Go | `manvi/agent` | Goroutine concurrency, IO multiplexing, stream cancellation |
| **LLM Provider Seam** | Go | `manvi/llm` | HTTP SSE client, streaming parser, multi-provider normalization |
| **Policy & Overrides** | Go (`DevCouncil` module) | `DevCouncil/backend/go_orchestrator/{gate,policy}` | Fast in-memory evaluation, origin tracking, grant ledger (imported via `manvi/go.mod`) |
| **Terminal UI & Telemetry** | Go | `manvi/ui` | Event multiplexing, raw terminal IO, damage-diffed rendering |
| **Diff & Scope Parsing** | DevCouncil component | `dcverify` (DevCouncil `rust/dc-verify`) | CPU-bound text processing, unified diff parsing, regex matching |
| **Test Coverage Intersection** | DevCouncil component | `dcverify` (DevCouncil `rust/dc-verify`) | Fast line-level coverage bitsets (Go `-coverprofile`, LCOV) |
| **Task & Lease Persistence** | DevCouncil component | `dcstore` (DevCouncil `rust/dc-store`) | `rusqlite` SQLite binding, ACID transactions, exclusion index |
| **Code Graph & Adjacency** | DevCouncil component | `devmap` (DevCouncil `rust/`) | Tree-sitter extraction, resolution, dead-code and impact analysis |
| **Repository Search** | DevCouncil component | `dcgrep` (DevCouncil `rust/dc-grep`) | ripgrep's own `grep-regex`, `grep-searcher` and `ignore` crates; ignore-rule resolution and line-oriented matching |
| **Glob Pattern Matching** | Both sides | `dc-glob` (linked into `dcverify`), `DevCouncil/backend/go_orchestrator/fnmatch` | The one rule both planes must agree on, so it is implemented twice and pinned by a shared 775-case CPython `fnmatch` parity fixture. `dc-glob` is a *library*, never a process — it has no binary and is not on the boundary diagram. |

---

## 3. The Go Execution Plane

```mermaid
classDiagram
    class Registry {
        +Define(defs ...Def) error
        +Get(key string) (Value, error)
        +Set(authority Authority, key string, val any) error
        +EffectiveGateMode(gate string) (string, Origin, error)
    }

    class Gate {
        +CheckWrite(ctx, path, taskID) Decision
        +CheckCommand(ctx, cmd, taskID) Decision
        +RequestOverride(req) (Grant, error)
    }

    class Loop {
        +Run(ctx context.Context, prompt string) error
        -step(ctx context.Context) error
    }

    class Provider {
        <<interface>>
        +Stream(ctx, req) (Stream, error)
    }

    class ToolRegistry {
        +Register(tool Tool) error
        +Execute(ctx, name, args) Result
    }

    class SessionLog {
        +Append(event Record) error
        +Project(model string) []Message
        +AssertModelVisible() error
    }

    Loop --> Provider : calls
    Loop --> ToolRegistry : executes
    Loop --> SessionLog : projects & appends
    ToolRegistry --> Gate : consults
    Gate --> Registry : queries settings
```

### Component Breakdown

- **`manvi/core/plugin`**: Minimalist service container implementing topological dependency resolution and LIFO shutdown for modular harness extensions.
- **`manvi/core/bus`**: Typed asynchronous and synchronous publish-subscribe event bus.
- **`DevCouncil/backend/go_orchestrator/flags`** *(imported via `manvi/go.mod`)*: Typed, origin-tracked configuration catalog (`Default`, `Config`, `Env`, `Override`, `Runtime`) with safety flags and posture resolution.
- **`DevCouncil/backend/go_orchestrator/gate`** *(imported via `manvi/go.mod`)*: Unified evaluation point combining policy ladders, active grants, posture demotions, and TUI approval callbacks.
- **`DevCouncil/backend/go_orchestrator/policy`** *(imported via `manvi/go.mod`)*: Pure rule definitions for file write and command execution gates.
- **`DevCouncil/backend/go_orchestrator/grants`** *(imported via `manvi/go.mod`)*: In-memory and persisted override ledger with expiration and authority scoping.
- **`manvi/llm`**: Normalized interface for Anthropic, Amazon Bedrock, Google Gemini, Waylode Labs (`waylode-bedrock-proxy`), xAI Grok, and local models (`manvi/internal/harnessrun/providers.go`), with `AssistantProvenance.ReplayState` tracking, `llm/budget`, `llm/openaicompat`, `llm/redact` (fail-closed egress redaction including JSON-escape inspection), `llm/replay`, and `llm/transport`.
- **`manvi/sandbox`**: OS containment launchers (Linux bubblewrap with non-root Landlock + seccomp-bpf fallback; `ErrLandlockAsRoot` refuses Landlock as root).
- **`manvi/internal/winpath`**: Cross-platform Windows path-alias checks, UNC/device guards (reserved DOS device names refused on Windows only), and NTFS reparse-point resolution.
- **`manvi/tools`**: Guarded tool execution pipeline with pre-execution validation and post-execution qualification.
- **`manvi/session`**: Append-only session event store with verification that all model-visible context is persisted. Records who authored each model-visible message, so a verdict the harness handed back is never rendered as the operator's words.
- **`manvi/fetch`**: The only outbound network path. Standard library only; refuses plaintext, unlisted hosts and every private address range, re-checking on each redirect hop and pinning the vetted address into the dialer against DNS rebinding. Off unless an operator sets an allowlist.
- **`manvi/ui`**: Damage-diffed terminal painter, Unicode width calculation, raw mode handling, and Elm-loop TUI.

---

## 4. The Analysis Components (DevCouncil)

These are **DevCouncil components**, not MANVI internals. The diagram below is
the internal structure of the binaries the harness execs; MANVI never calls any
of these functions directly, and never links the crates that contain them. The
crate paths shown are DevCouncil's, reached through MANVI's `crates/`
symlinks into the sibling checkout (`../DevCouncil/rust/`, pinned in
`scripts/module-pins.txt`), which the harness build and tests need — see
[`COMPONENTS_AND_HARNESS.md`](COMPONENTS_AND_HARNESS.md) §7.


```mermaid
flowchart LR
    subgraph dc_glob["crates/dc-glob"]
        GlobMatch["fn glob_match(pattern, text) -> bool"]
    end

    subgraph dc_verify["crates/dc-verify"]
        DiffParser["parse_unified_diff(diff_str)"]
        ScopeCheck["classify_scope(diff, planned_globs)"]
        CoverageCheck["intersect_coverage(diff, coverage_file)"]
        RigorCheck["scan_rigor_gates(diff)"]
    end

    subgraph dc_store["crates/dc-store"]
        StoreAcquire["acquire_lease(task, owner, ttl)"]
        StoreRenew["renew_lease(task, token, ttl)"]
        StoreRelease["release_lease(task, token)"]
        StoreList["list_active_leases()"]
    end

    DiffParser --> ScopeCheck & CoverageCheck & RigorCheck
    ScopeCheck --> GlobMatch
```

### Crate Structure

1. **`dc-glob`**: Zero-dependency implementation of CPython's `fnmatch` glob semantics, ensuring `*` crosses directory separators and character classes `[a-z]` behave identically in Go and Rust.
2. **`dc-store`**: Direct wrapper around SQLite via `rusqlite`. Manages task metadata, leases, active ownership, and heartbeat extensions.
3. **`dc-verify`**: Unified diff parser and verification engine:
   - Computes added line ranges per file.
   - Cross-references changes against task planned scopes.
   - Detects hard-coded secrets, syntax errors, and stub markers (`TODO`, `unimplemented!`, `panic!`).
   - Intersects added lines with Go `-coverprofile` or LCOV coverage maps.

---

## 5. Process Boundary & IPC Protocol

The interface between Go and the DevCouncil components avoids CGO by invoking command-line tools with structured JSON stdio. (The Gusset umbrella archive is the single linked exception on macOS/Linux for `manvi gusset-check`, not a DevCouncil component; where it is linked, the host policy gates of `manvi serve` match patterns with it, and every other gate uses Go's `fnmatch`.)

```mermaid
sequenceDiagram
    autonumber
    participant Go as Go Plane (manvi)
    participant Sub as Rust Subprocess (dcstore / dcverify)
    participant DB as SQLite (state.sqlite)

    Go->>Sub: exec.CommandContext(ctx, "dcstore", "--db", path, "acquire", ...)<br/>Pass JSON or CLI args
    activate Sub
    Sub->>DB: BEGIN IMMEDIATE
    Sub->>DB: INSERT INTO task_leases ...
    alt Index Unique Violation
        DB-->>Sub: SQLITE_CONSTRAINT (Active lease exists)
        Sub-->>Go: {"ok":false, "error":"task held by builder-2"} (stdout JSON)
    else Success
        DB-->>Sub: Row inserted
        Sub->>DB: COMMIT
        Sub-->>Go: {"ok":true, "lease":{"token":"...", "expires_at":"..."}} (stdout JSON)
    end
    deactivate Sub
```

### IPC Safety Guarantees

- **Process-Group Scoped Deadlines**: Every `exec.CommandContext` isolates the child in a process group and terminates the entire process tree on timeout, preventing orphaned background workers from holding stdout open.
- **Strict Payload Validation**: Go decodes response JSON into strongly typed structs and verifies non-empty identifiers before accepting success.
- **Fail Closed**: Any exit code other than 0 or unparseable output results in a hard failure rather than a silent empty pass.

---

## 6. The Session Log & Invariant Engine

The session log is the immutable ledger of an agent's lifecycle. On disk it is one
checksummed JSON document per generation — `<id>.<generation>.json` under the
sessions directory — not a single appended `.jsonl` stream: a generation is
written whole and linked into place atomically, which is what lets a corrupt
write be refused rather than half-read.

```mermaid
flowchart TD
    TurnStart["Agent Turn Invoked"] --> ReadLog["Project History from the session log"]
    ReadLog --> InvariantCheck{"Assert: Model-Visible == Logged?"}
    InvariantCheck -- Invariant Violated --> Halt["Panic / Abort Turn"]
    InvariantCheck -- Valid --> Assemble["Build LLM Request Payload"]
    Assemble --> Stream["Stream from Provider"]
    Stream --> RecordDelta["Log Delta & Replay State"]
    RecordDelta --> ToolRun["Execute Tools"]
    ToolRun --> RecordTool["Log Tool Result to the session log"]
    RecordTool --> TurnEnd["Step Completed"]
```

### The Invariant Contract

Before any request is transmitted to an LLM provider, `session.AssertModelVisible(history, log)` verifies:
- Every message in `history` originates from a validated log record.
- No synthetic text or tool response exists in the context window without a corresponding disk record.
- Replay state (`AssistantProvenance.ReplayState`) matches provider-specific cached tokens for deterministic replay.

---

## 7. Restricted-Dependency Design

MANVI restricts external dependencies across both planes, and the restriction is
a gate rather than a habit: `verify.sh` walks `go list -deps ./...` and fails on
any package outside the allowlist below, so a dependency cannot arrive without
the allowlist being edited and reviewed alongside it.

<!-- BEGIN GENERATED: architecture-go-dependencies -->
### Go Module Direct Dependencies (`manvi/go.mod`, `go 1.27.0`)

`manvi/go.mod` declares **8 direct dependencies** checked against `allowed_nocgo` and `allowed_cgo` in `verify.sh`:

| Module | Build graph | Rationale |
|---|---|---|
| `github.com/awnumar/memguard` | `cgo-off + cgo` | Seals credentials at rest (brings `memcall`, `x/crypto`, and `x/sys`) |
| `github.com/bharathvbcr/DevCouncil/backend/go_orchestrator` | `cgo-off + cgo` | Pinned DevCouncil Go packages (`policy`, `gate`, `grants`, `flags`, `fnmatch`, `dc/*`) |
| `github.com/bharathvbcr/Manvi/hosttelemetry` | `cgo-off + cgo` | This repository's own host telemetry module (`hosttelemetry/`): memory, swap and load snapshots for admission gating in `manvi/serve` and `manvi/devcouncil` |
| `github.com/bharathvbcr/gusset` | `cgo-only` | Gusset umbrella archive cgo seam linked on macOS/Linux for `manvi gusset-check` and `manvi serve`'s host policy gates |
| `github.com/quasilyte/go-ruleguard/dsl` | `lint-only` | Lint-only custom ruleguard DSL excluded from every build by the `ruleguard` tag |
| `golang.org/x/sys` | `cgo-off + cgo` | OS and syscall helpers (also used by `memguard`) |
| `modernc.org/sqlite` | `cgo-off + cgo` | Pure-Go SQLite WAL engine for indexed session persistence and on-demand event paging (`manvi/session/store_sqlite.go`) |
| `mvdan.cc/sh/v3` | `cgo-off + cgo` | POSIX/Bash shell AST parser for hard command policy guards (`manvi/serve/policy.go`) |

**Policy matching & Gusset linking:** Go's `fnmatch` (`DevCouncil/backend/go_orchestrator/fnmatch`) decides every policy pattern question, except those of `manvi serve`'s host policy gates in a build that links the Gusset umbrella archive. macOS and Linux release binaries link it, for those gates and for `manvi gusset-check`. An engine that panics, is poisoned or does not answer makes the gate refuse; it never falls back to a permit. Both matchers must agree, which `manvi/serve/gusset_policy_test.go` checks. Windows and `CGO_ENABLED=0` builds omit the archive and return `ErrNotLinked` from `gusset-check`. Everything else in the Go plane uses the standard library.
<!-- END GENERATED: architecture-go-dependencies -->

### Rust Workspace Dependencies (`crates/Cargo.toml`)

| Plane | Direct dependencies | Rationale |
|---|---|---|
| **Rust (`crates/Cargo.toml`)** | `rusqlite` (with `bundled`), `sha2`, `libc`, `tree-sitter` (+ 7 language grammars), and ripgrep's engine (`grep-regex`, `grep-searcher`, `ignore`) | `dc-store` compiles SQLite from source so the partial unique index does not depend on host `libsqlite3`; `dc-evidence` uses `sha2`; `dc-proc` uses `libc`; `dc-verify` uses `tree-sitter` for AST-aware stub and rigor detection; `dc-grep` embeds ripgrep's ignore-rule resolution and regex engine. `dc-glob` has no external dependencies. `cargo audit` checks `crates/` and `native/` on every run, with no exceptions. |

`valyala/fastjson` was measured for this list and refused; see the hardening
ledger for the numbers and the benchmark that was measuring the wrong condition.

---

## 8. Directory & Package Map

```
Manvi/
├── manvi/                     # Go Execution Plane
│   ├── agent/                 # Turn loop, step state machine, auto-summarization & compaction
│   ├── agents/                # 7 shipped agent roles, tier routing & subagent fan-out pool
│   ├── anthropicaccount/      # Multi-account Anthropic Keychain launcher (shared with cmd/anthropic-account)
│   ├── artifacts/             # Artifact CAS store, containment, and limits
│   ├── batch/                 # Batch execution helpers (batch/bedrock)
│   ├── bootstrap/             # Repo bootstrap & configuration scaffolding
│   ├── childenv/              # Withheld-credential child environment filter
│   ├── cmd/manvi/             # Main executable CLI subcommands (plus anthropic-account, docgen, clidocgen, manvibench, manvi-review-worker, sbomgen, geminiproxy)
│   ├── codingagent/           # Managed agent adapters (Codex, Claude, Antigravity ACP) & procgroup reaping
│   ├── computer/              # Desktop broker client & runner
│   ├── core/
│   │   ├── bus/               # Event bus
│   │   └── plugin/            # Topological plugin container
│   ├── credentials/           # Credential detection & terminal scrubber
│   ├── demo/                  # Demo Studio headless TUI stage, CLI runner & exporters (spec, studio, shell, export)
│   ├── devcouncil/            # Native tool implementations, containment, refguard & TUI escalation
│   ├── fetch/                 # Bounded https documentation lookup & egress policy
│   ├── gitversion/            # Git commit/version inspection helpers
│   ├── gorules/               # Ruleguard custom static invariants
│   ├── gussetcheck/           # Gusset engine availability & cgo verification
│   ├── harness/               # Harness spec validation & role limits
│   ├── internal/
│   │   ├── childgroup/        # Subprocess group management
│   │   ├── clidocs/           # CLI documentation metadata
│   │   ├── contract/          # Documentation, pin, env & CLI parity contract tests
│   │   ├── dcredacttest/      # Test helpers for dcredact
│   │   ├── devmapext/         # Extended DevMap CLI query helpers
│   │   ├── execfile/          # Executable resolution helpers
│   │   ├── filelock/          # In-process & cross-process file locks
│   │   ├── harnessrun/        # Shared provider builder (6 adapters) & turn-loop setup
│   │   ├── hostprogram/       # Trusted host companion-binary resolution
│   │   ├── hygiene/           # Input/path hygiene helpers
│   │   ├── ipfilter/          # IP/loopback filtering
│   │   ├── prreview/          # Pull request review helpers
│   │   ├── proctree/          # Child processes that end with everything they started
│   │   ├── ptytest/           # Shared PTY test fixtures
│   │   ├── rootedpath/        # OS-rooted workspace path handles
│   │   ├── schemaval/         # JSON Schema validation
│   │   ├── scriptenv/         # Script/experimental environment variable guards
│   │   ├── storeguard/        # Single-owner SQLite profile/workbench process guard
│   │   ├── syncdir/           # Single owner of platform directory flushes
│   │   ├── treefile/          # Safe directory-tree file operations
│   │   ├── unixpeer/          # Unix domain socket peer UID verification
│   │   ├── waylodepr/         # Waylode PR orchestration helpers
│   │   └── winpath/           # Cross-platform Windows path-alias, UNC/device & reparse guards
│   ├── lessons/               # Lessons store & structure protection
│   ├── llm/                   # Multi-provider LLM seam & streaming codecs
│   │   ├── adaptertest/       # Shared provider adapter conformance tests
│   │   ├── anthropic/         # Anthropic Claude adapter
│   │   ├── bedrock/           # Amazon Bedrock adapter
│   │   ├── budget/            # Attempt gating, reservations & pricing ledger
│   │   ├── gemini/            # Google Gemini adapter
│   │   ├── labs/              # Waylode Labs proxy adapter (waylode-bedrock-proxy Unix socket)
│   │   ├── local/             # Zero-config loopback discovery & local runtime engine
│   │   ├── openaicompat/      # OpenAI-compatible streaming & parser recovery
│   │   ├── redact/            # Fail-closed egress redaction decorator (incl. JSON-escape inspection)
│   │   ├── replay/            # Strict provider-response fixture replay
│   │   ├── transport/         # SSE streaming client & redirect isolation
│   │   └── xai/               # xAI Grok adapter
│   ├── mcp/                   # MCP client & server integration
│   ├── prompt/                # System prompts & template renderer
│   ├── relayworker/           # Hosted pull-request review worker checkout/runner
│   ├── sandbox/               # OS command containment (Linux bubblewrap + non-root Landlock/seccomp)
│   ├── serve/                 # Embedded stdio & Unix-socket host plane (NDJSON)
│   ├── session/               # Append-only log, SQLite persistence & invariant checks
│   ├── tools/                 # Tool registry & execution pipeline
│   ├── ui/                    # Terminal renderers & full Elm-loop TUI
│   │   ├── brand/             # Dark-red palette ramp
│   │   ├── fx/                # Visual motion/effects helpers
│   │   ├── input/             # Raw termios & escape sequence decoder
│   │   ├── logo/              # Fold M mark: SVG generator & block-character renderer
│   │   ├── render/            # Damage-diffed cell painter
│   │   ├── term/              # Terminal control & raw mode
│   │   └── tui/               # Elm-style full-screen interactive UI
│   └── workflow/              # Workflow definitions & catalog store
│
├── hosttelemetry/             # Host memory/swap/load snapshot module (Go submodule)
├── contracts/                 # Mirrored JSON Schemas & golden vectors (serve.ops.schema.json, devmap.mcp.schema.json, verdict.schema.json, etc.)
├── packages/shared-contracts/ # Pinned @bharathvbcr/shared-contracts package
├── protocols/                 # Version manifests (schema-versions/v1.json, release-train/v1.json, sidecar-manifest/)
├── specs/                     # 7-layer engineering specifications (001, 002, 003)
│
├── ../DevCouncil/backend/go_orchestrator/  # SIBLING checkout (not in this repo): Go packages imported via manvi/go.mod
│   ├── dc/                    # Domain types & IPC clients (dcgrep, dcverify, devmap, store, testplan)
│   ├── devcouncil/            # Pull request gate (prgate, prgateapp), repocache, lappi, dc/redact, verify
│   ├── durablelog/            # Redacted, bounded, 7-day file log for `manvi serve` (see `manvi logs`)
│   ├── flags/                 # Settings catalog, origin tracking & postures
│   ├── fnmatch/               # Go fnmatch glob engine
│   ├── gate/                  # Composite policy & override gate
│   ├── grants/                # Human & agent grant ledger
│   ├── gussetfn/              # In-process Rust call seam (gusset)
│   ├── policy/                # Pure write gate & command gate ladders
│   ├── proc/                  # Process group supervision for child commands
│   ├── repomap/               # Code graph adjacency engine
│   ├── safefile/              # Contained file reads and writes
│   ├── secretredact/          # Credential patterns applied to workflow script records
│   └── testsupport/           # Test-only helpers that build the Rust binaries on demand
│
├── native/                    # Native desktop broker workspace (Rust, edition 2024: desktop-core/macos/windows/linux, manvi-desktop)
├── crates/                    # Symlinks to DevCouncil's Rust components (../DevCouncil/rust/, edition 2021, resolver 3)
│   ├── dc-evidence/           # Structured verification & check evidence schema
│   ├── dc-glob/               # Zero-dependency glob engine (library, linked into dc-verify)
│   ├── dc-grep/               # Ignore-aware repository search (ripgrep engine)
│   ├── dc-parse-repair/       # Structured output/parse repair helpers
│   ├── dc-proc/               # Process group supervision & bounded child runner
│   ├── dc-redact/             # Secret & token redaction engine
│   ├── dc-store/              # SQLite lease mutex, schema 12 / workbench schema 20 & task persistence
│   └── dc-verify/             # Diff parser, AST rigor gates & coverage mapper
│
├── testdata/                  # Shared cross-language test fixtures
│   ├── fnmatch-parity.tsv     # 775 glob test cases
│   └── command-parity.tsv     # 256 command policy test cases
│
├── docs/                      # Technical Documentation & Strategy Artifacts
├── assets/                    # Static assets (manvi-mark.svg)
└── verify.sh                  # Comprehensive cross-plane verification gate
```

`crates/` holds eight members (`dc-glob`, `dc-grep`, `dc-store`, `dc-verify`, `dc-evidence`, `dc-proc`, `dc-redact`, `dc-parse-repair`), each a symlink into DevCouncil's `rust/`, and no more. `devmap` is deliberately absent from
that list: it is a separate tool this repository does not build, resolved at run
time from `PATH` or `MANVI_MAP_BINARY`, and DevCouncil's `dc/devmap` is only the client
that execs it. `devmap --version` reports the workspace version alongside its schema
and format versions (`store schema`, `code graph schema`, `extract schema`,
`stack lease format`, `resolution reuse epoch`, and `build`), and `devmap version --json`
emits machine-readable JSON (`ok`, `id`, `component`, `version`, `store_schema`, `code_graph_schema`, `build`),
which `dc-parity` verifies against DevCouncil's compiled constants. Its absence is still
not fatal: without `devmap`, the neighbour rule reports `repo_map.unavailable`, and
`verify.sh` records repo navigation as a gate that did not run rather than one that passed.

---

## 9. Related Documentation

- [Documentation Index](README.md)
- [Why MANVI is Different (Comparison)](COMPARISON.md)
- [Policy & Safety Engine Specification](POLICY_AND_SAFETY.md)
- [Agent & Turn Lifecycle Specification](AGENT_AND_TURN_LIFECYCLE.md)
- [Running Against Local LLMs](LOCAL_LLMS.md)
- [Embedded Stdio Host Plane (`manvi serve`)](SERVE_HOST_PLANE.md)
- [Terminal UI & Event Subsystem](TUI_AND_EVENT_SUBSYSTEM.md)
- [CLI & Configuration Reference](CLI_AND_CONFIGURATION.md)
- [DevCouncil Native Tool Suite](TOOLS_REFERENCE.md)
- [Hardening Ledger & Defects](HARDENING_LEDGER.md)
- [Architectural Trade-offs](TRADE_OFFS.md)
- [Verification & Parity Specification](VERIFICATION_AND_PARITY.md)
