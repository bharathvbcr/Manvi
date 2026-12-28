# Components and Harness: how MANVI and DevCouncil relate

Two repositories, two jobs, one boundary between them.

**DevCouncil is the component and module layer.** Each capability ships as a
module with a process contract (a binary that answers one JSON object on stdout,
or an MCP server) and, for some hosts, as a selectable crate. DevCouncil is a set
of building blocks usable by *any* coding agent — Claude Code, Cursor, Codex, or
MANVI — and by host apps that want only some of the blocks. It is not an
application anyone must run end to end.

**MANVI wraps those components.** It is the harness that turns them into a
working agent: the turn loop, the LLM provider seam, the policy ladder, the
session log, the TUI, and `manvi serve` for embedding into other applications. It
supplies what a component cannot — judgement, conversation, model calls, and the
decision about *when* to invoke which block.

**Waylode uses both for their respective jobs.** It wraps MANVI for policy,
workbench, and agent hosting, and it vendors selected DevCouncil crates (`devmap-*`)
plus the `devmap` CLI for code intelligence. An app can update one module, or take
only the subset it needs.

```mermaid
flowchart TB
    subgraph Apps["Host applications"]
        Waylode["Waylode (selects modules)"]
        IDE["IDEs / editors"]
        Other["Other apps embedding the harness"]
        Term["Terminal (manvi tui / run)"]
    end

    subgraph Harness["MANVI — wraps the components (Go)"]
        Loop["Agent turn loop"]
        LLM["LLM provider seam"]
        Gate["Policy ladder, grants, postures"]
        Session["Append-only session log"]
        Serve["manvi serve (NDJSON stdio)"]
        MCPClient["MCP client"]
    end

    subgraph Boundary["Process boundary — JSON over stdio"]
        Exec["JSON over stdio<br/>one call per process, or a serve session"]
    end

    subgraph Components["DevCouncil — components and modules (Rust/Go)"]
        DevMap["devmap — AST code graph"]
        Store["dcstore — tasks, leases"]
        Verify["dcverify — diff, scope, rigor, coverage"]
        Grep["dcgrep — ignore-aware search"]
        Council["council — plan / critique / arbitrate"]
        MCPServer["MCP server — devcouncil_* tools"]
    end

    Apps --> Harness
    Loop --> Gate
    Loop --> LLM
    Loop --> Session
    Harness --> Exec
    Exec --> DevMap & Store & Verify & Grep & Council
    MCPClient -.consumes.-> MCPServer
    OtherAgents["Other coding agents<br/>(Claude Code, Cursor, …)"] -.consumes.-> MCPServer
```

The direction of dependency is one-way and must stay that way: **the harness
knows about the components; no component knows about the harness.** A component
that needed MANVI to run would stop being a building block.

---

## 1. The division

| | DevCouncil | MANVI | Waylode |
|---|---|---|
| **Is** | A set of components and modules, each answering one question well | The harness that wraps them into a working agent | A host that selects Manvi and DevCouncil modules for their jobs |
| **Ships** | Standalone binaries and crates, one contract each | One self-contained Go binary (macOS/Linux releases link Gusset via cgo, static via musl on Linux; Windows builds `CGO_ENABLED=0` without Gusset), plus `manvi serve` | Desktop app that vendors selected crates and runs `manvi serve` |
| **Owns** | Code intelligence, task/lease state, verification, search — and the planning council as it lands | Turn loop, provider seam, policy ladder, grants, session log, TUI, tool suite | Git UI, ledger, worktrees, and the surfaces that present Manvi/DevCouncil results |
| **Consumed by** | MANVI, Waylode, and anything else that speaks JSON on stdio or links a crate | IDEs, editors, host applications, CI | Operators of the desktop app |
| **Depends on** | Nothing in MANVI | DevCouncil's pure-Go `backend/go_orchestrator` module (`policy`, `gate`, `grants`, `flags`, `fnmatch`, `repomap`, `dc/*` clients), the Gusset umbrella archive (on macOS/Linux releases for `manvi gusset-check`), and every Rust DevCouncil component over the JSON/stdio process boundary | Selected modules only — not the whole suite |

That one-way dependency is what keeps the components reusable: a component that
had to be told about the harness would be a harness feature wearing a
component's name.

**What MANVI links.** `manvi/go.mod` requires `backend/go_orchestrator`, pinned to the commit in `scripts/module-pins.txt`, and links these of its Go packages: the adapters (`dc`, `dc/dcgrep`, `dc/dcverify`, `dc/devmap`, `dc/store`, `dc/testplan`, and `dc/redact` for pull request review egress), the `policy`, `gate` and `grants` packages, the pull request review checks (`devcouncil/lappi`, `devcouncil/prgate`, `devcouncil/repocache`, `devcouncil/verify`), and the shared utilities (`flags`, `fnmatch`, `proc`, `repomap`, `safefile`, `gussetfn`, `durablelog`). The Rust components are never linked. The one Rust archive in macOS and Linux release builds is the Gusset umbrella archive, for `manvi gusset-check`.

### Waylode Primary (Free) & Waylode Labs Integration

MANVI is 100% free, open source (`MIT OR Apache-2.0`), local-first, and requires no sign-in. Its local turn loop, policy enforcement + Gusset, local JSON audit export, solo AI spend accounting (`CostNanoUSD`, `StallCost`), and `manvi serve` host plane contain zero billing or paywall logic and power **Waylode Primary (Free)** directly (including BYOK SSH runners, cloud VMs, and user model keys).

**Waylode Labs** (the optional paid ecosystem subscription backed by `gitpulse-relay`) layers hosted team and org capabilities *outside* MANVI's core through typed host seams: remote mobile/web approval of blocked commands over `manvi serve` (`Labs Geek` / `Labs Geek Squad`), Space-level team spend rollups aggregating MANVI's cost metrics (`Labs Geek Squad` / `Enterprise`), and org-signed `policy_bundles` enforced locally by `manvi serve` and Gusset (`Enterprise`).

---

## 2. The contract a component satisfies

Every DevCouncil component, current or future, meets all of these. They are what
make a component consumable by an agent that is not MANVI.

1. **A process for every Rust component, a Go module for shared policy/clients.**
   MANVI imports DevCouncil's pure-Go module
   (`github.com/bharathvbcr/DevCouncil/backend/go_orchestrator` — `policy`,
   `gate`, `grants`, `flags`, `repomap`, and the typed `dc/*` IPC clients) and
   links the Gusset umbrella archive on macOS/Linux (statically on Linux) for
   `manvi gusset-check`, while running all policy pattern matching in Go's
   `fnmatch` and reaching every
   Rust DevCouncil component (`devmap`, `dcstore`, `dcverify`, `dcgrep`) strictly
   as JSON on stdio — one call per process, or a warm `serve`/`mcp` session
   answering many over one. MANVI never links Rust DevCouncil crates directly;
   other hosts such as Waylode may vendor a selected crate (`devmap-query`)
   in-process. Both seams are valid; neither requires taking every module.
2. **Every outcome is JSON on stdout, including failures.** A caller never parses
   prose or infers from an exit code alone. The exit code is a coarse duplicate.
3. **A contended or negative result is a normal answer, not an error.** `dcstore
   acquire` on a held task exits 0 with `{"ok":false,"code":"lease_held_by_other"}`,
   because contention is expected when two builders run, and a caller forced to
   distinguish "busy" from "broken" by reading stderr will eventually get it wrong.
4. **A check that could not run never reports what a check that ran and passed
   reports.** The cardinal rule. A malformed diff is an error, never an empty
   finding list; an unbuilt index is unavailable, never a confident zero.
5. **An identity a caller can assert.** `health` names the component and its
   schema version, so a caller can tell it is talking to the real thing and not
   to some other program that prints JSON.
6. **Bounded.** Every call has a timeout, every payload a ceiling, every
   subprocess its own process group so a cancelled turn does not leak children.

Points 3–5 are why these are components rather than scripts. They are what let a
consumer be written once against the contract instead of against a build.

---

## 3. Why MANVI is embeddable, and what that costs the design

MANVI's reason to exist is that a set of good components is not a thing you can
run. Somebody has to drive a turn, decide whether a write is allowed, keep the
model's view of history honest, and hand results back. That is the harness, and
because it is a self-contained Go binary (macOS and Linux release binaries link the Gusset umbrella archive via cgo for `manvi gusset-check`, statically via musl on Linux; only the Windows release binary and the `verify.sh` pure-Go check build with `CGO_ENABLED=0`, while Go's `fnmatch` runs all policy pattern matching on every platform) whose only external
contract is `fork`/`exec` plus line-delimited JSON, it embeds into other
applications without dragging an interpreter, a shared library, or a package
manager behind it.

`manvi serve` is the surface for that: policy enforcement, capability discovery,
token budget preparation and completion settling, over NDJSON on stdio. See
[`SERVE_HOST_PLANE.md`](SERVE_HOST_PLANE.md).

The cost is a rule that has to hold everywhere: **MANVI never links Rust
DevCouncil components (`devmap`, `dcstore`, `dcverify`, `dcgrep`) or a Python
runtime.** Shared Go packages (`policy`, `gate`, `grants`, `flags`, `repomap`,
`dc/*`) come through the Go module graph, and Gusset provides the optional
native policy matcher archive; every Rust DevCouncil data/analysis plane stays
behind the process boundary so the harness remains a self-contained Go binary
with clean process isolation and independent component upgrades.

---

## 4. How the harness consumes them

**Verified** (`cmd/manvi/toolbinary.go`): MANVI resolves each component as an
executable and links none of them. Resolution is explicit-beats-sibling-beats-PATH for a release-stamped binary
(`-X main.stampedVersion`), and explicit-beats-PATH-beats-build-tree for a
developer build:

1. an environment variable, because an operator who named a path meant it;
2. release only: the directory holding the `manvi` binary, where an installer puts the companions;
3. `PATH`, which is the installed case (the agent's shell cannot change the PATH of the running harness);
4. developer builds only: a cargo build tree (`crates/target`, `rust/target`,
   `DevCouncil/rust/target`) found by walking up from the `manvi` executable's own directory.

A release is a binary with the `-X main.stampedVersion` stamp or a real
main-module version (`go install module@vX`), the same test `manvi version`
uses. In a release, the executable's directory and `PATH` candidates are
skipped when they resolve inside the project root or the working directory,
and a relative env value is made absolute against the working directory at
launch. The working directory and the project root are never searched. They are where
the agent can write, and these binaries run on the host outside the gate.

| Component | Env override | Go client (in `DevCouncil/backend/go_orchestrator/`) |
|---|---|---|
| `devmap` | `MANVI_MAP_BINARY` | `dc/devmap` |
| `dcstore` | `MANVI_STORE_BINARY` | `dc/store` |
| `dcverify` | `MANVI_VERIFY_BINARY` | — (invoked from `devcouncil/verify.go`) |
| `dcgrep` | `MANVI_GREP_BINARY` | `dc/dcgrep` |
| Optional inspect pin | `MANVI_DEVCOUNCIL_BINARY` | `manvi/devcouncil/devbridge.go` (never PATH `dev`) |

The Go clients transport answers; they do not compute them and must never cache
one. Everything deciding whether work may proceed — mutual exclusion, expiry,
ownership — lives in the component, where the schema's partial unique index
enforces it. A cached lease is a lease that has already expired somewhere else.

**A missing component degrades visibly, never silently.** Without `devmap` the
neighbour rule reports `repo_map.unavailable` and `verify.sh` records repository
navigation as a gate that *did not run*, rather than one that passed.

### The inspect bridge is pinned, and it is read-only

`devcouncil/devbridge.go` used to shell out to DevCouncil's Python `dev` CLI
for project-level status/gaps/check. That package is deleted. The Go
`devcouncil` binary still exists, but those subcommands are not on it (`mcp`,
`integrate`, `skills`, `verify`, `map`). Native tools own the live views:
`devcouncil_verify_task`, `manvi map`. Both the tool description and the
unavailable error route through those two names only, because every name they
carry has to be callable from the *core* profile — `devcouncil_get_gaps` is
Extended, and `devcouncil_verify_task` already returns the blocking gaps.

The handler therefore requires `MANVI_DEVCOUNCIL_BINARY`. An unpinned call is
unavailable and names the native replacements — it does **not** LookPath
`dev` or `devcouncil`, because `dev` is a common unrelated name and the Go
binary would be invoked with argv it rejects. It still does not fall back to
reading `state.sqlite` itself.

---


### The resolution ladder

One rule, identical for every component, implemented in
`manvi/cmd/manvi/toolbinary.go`:

1. `MANVI_<NAME>_BINARY`, if set. An explicit path always wins.
2. `PATH`. This is the normal case for an installed DevCouncil. A release
   build looks in the directory holding the `manvi` binary first, and takes a
   `PATH` entry only when its resolved path is outside the project root and
   the working directory.
3. Developer builds only: a cargo build tree (`crates/target`, `rust/target`,
   `DevCouncil/rust/target`) found by walking up from the binary's own
   directory, release before debug. A development convenience, not the
   intended deployment.
4. The bare name, so the failure is a clear `exec` error rather than a silent
   skip.

```bash
# Point the harness at a specific build of a component.
MANVI_MAP_BINARY=/path/to/DevCouncil/rust/target/release/devmap manvi doctor
```

The environment variables are `MANVI_MAP_BINARY`, `MANVI_STORE_BINARY`,
`MANVI_VERIFY_BINARY` and `MANVI_GREP_BINARY`.

`manvi doctor` prints which binary each one resolved to and whether it answered,
so "which component am I actually running" is never a guess. A real run, showing
three components resolved from three different rungs of the ladder:

```
  verifier        /Users/…/.local/bin/dcverify
                  reachable — secret_scan, stub_detection, diff_coverage will run
  searcher        /Users/…/crates/target/debug/dcgrep
                  reachable — devcouncil_grep will search, honouring ignore rules
  store           /Users/…/.local/bin/dcstore -> …/.devcouncil/state.sqlite
                  UNAVAILABLE: … did not report its lease exclusion index as
                  "verified" — without the partial unique index on task_id, two
                  builders racing for one task both win
                  lease checks cannot run; writes that need one will be refused
  devmap          index holds no symbols — run `manvi map build`
                  no …/code_graph.json — the scope rung will record repo_map.unavailable
```

Two things worth reading off that output. The verifier came from an installed
component and the searcher from a local build, which is the ladder working as
intended. And the store is an **installed component older than its contract** —
it predates the exclusion-index assertion, so it cannot make the claim the
harness requires. The harness does not shrug and continue: it refuses the writes
that would need a lease. That is the version-skew hazard of §10, caught by the
component's own health check rather than by a corrupted run.

### A missing component degrades loudly, and never silently passes

This is the rule the whole arrangement rests on. When a component cannot be
reached, the gate that needed it reports **`degraded`** — a distinct outcome from
`passed`, rendered differently, and never collapsed into it. `verify.sh` records
such a gate as one that *did not run*, not one that ran and was clean.

Concretely: without `devmap`, the neighbour rule reports `repo_map.unavailable`
and repository navigation is recorded as an unrun gate. Without `dcverify`,
`secret_scan`, `stub_detection` and `diff_coverage` report as degraded rather
than as clean. A check that could not run must never report what a check that
ran and passed reports.

---

## 5. Component inventory

**Ported (Rust/Go), verified building and tested in DevCouncil:**

| Component | Home | Answers |
|---|---|---|
| `devmap` | `rust/` (49,675 lines) | What does this code mean — AST graph, callers, impact, dead code |
| `dcstore` | `rust/dc-store` | Which task, held by whom, until when |
| `dcverify` | `rust/dc-verify` | Does this diff match its scope, and was it exercised |
| `dcgrep` | `rust/dc-grep` | What is in this repository (ripgrep's engine, linked) |
| `dc-glob` | `rust/dc-glob` | CPython `fnmatch` semantics — a library, not a binary; the one exception, shared by source between the components |

**The Python is gone.** DevCouncil's Python package was deleted in Phase 7, and
the port's status is a per-row decision table in
[`DEVCOUNCIL_PORT_ROADMAP.md`](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/DEVCOUNCIL_PORT_ROADMAP.md), measured against
`DevCouncil/docs/PHASE7_LONG_TAIL.md`. The three things that once mattered
most have different outcomes: the MCP server is the Go host's 8 tools plus
MANVI's native registry as the thick surface; DevCouncil's `planning/` and
`council/` were hard-cut while MANVI later added `devcouncil_debate`
(`manvi/devcouncil/debate.go`); and verification's AST stub detection landed in
`dc-verify`. The campaign runner, live watch, dashboard, GEPA, FAISS semantic
search and LLM routing were retired rather than reimplemented: MANVI keeps the
LLM providers, agent profiles, TUI, `manvi watch` and multi-agent runs, and
DevCouncil's Go host keeps the lease, verify and diff MCP tools.

---


`dc-glob` is deliberately absent: it is a *library* linked into `dcverify`, has
no binary, and never appears on the boundary. Its Go counterpart is
`DevCouncil/backend/go_orchestrator/fnmatch` (imported by `manvi/go.mod`), and the two are pinned to each other by a shared
775-case CPython `fnmatch` parity fixture — the one rule both sides must agree
on, so it is implemented twice on purpose and checked against a third party.

**Historical note (pre-Phase 7):** Until Phase 7 deleted DevCouncil's Python
tree, the deeper verification gates and integrations were still in Python and
MANVI deliberately kept no Python fallback path, because a fallback is what lets
a broken primary path go unnoticed. That invariant still holds: until a
capability has a ported component contract, MANVI does not shim it.

**Requirements substrate.** The task model carries `requirement_ids` and
`acceptance_criterion_ids` across the boundary, and `Requirement` /
`AcceptanceCriterion` in `DevCouncil/backend/go_orchestrator/dc/requirement.go`
mirror DevCouncil's model field for field.

---

## 6. Which language each component belongs in

**The contract in §2 is what makes this a real question.** Every component is a
process exchanging JSON on stdio, so nothing links and no consumer knows or cares
what a component is written in. Language is therefore a **per-component decision
with no coupling cost** — chosen on the component's own merits, never for
uniformity. Two toolchains are already paid for; a third component in the wrong
one costs more than the split does.

### The decision rule

Ask in order. The first *yes* decides it.

1. **Does it parse untrusted or complex input at volume?** → **Rust.** Source
   files, diffs, coverage profiles. A parser is where a memory bug becomes a
   security bug and where throughput actually matters.
2. **Does it hold a large structure in memory where per-item cost multiplies?**
   → **Rust.** Graphs, indices, bitsets. Go's GC and interface boxing are a real
   cost at hundreds of thousands of nodes; deterministic memory is worth more
   than it looks.
3. **Would writing it here duplicate an engine that already exists in Rust?**
   → **Rust.** Reimplementing ripgrep's ignore resolution or tree-sitter's
   grammars in Go means keeping a second engine in step with the first, forever.
   This is the reason `dc-grep` links ripgrep's crates instead of shelling out to
   `rg`.
4. **Otherwise** → **Go.** IO-bound work, process orchestration, RPC protocols,
   templating, reporting, model calls, anything with a concurrency story.

**Tiebreaker: build and iteration cost.** A full Rust build with tree-sitter
grammars takes minutes; the Go module builds in seconds. A component that changes
weekly and does no heavy lifting belongs in Go even when Rust would work.

**Constraint on the Go side: one archive.** Shipped macOS and Linux release builds link
exactly one Rust staticlib via cgo, the Gusset umbrella archive, for the
`manvi gusset-check` boundary self-test (policy pattern matching itself moved
back to Go's `fnmatch` on 2026-10-08 and runs in Go on every platform; no policy
gate calls the Gusset engine). Linux releases stay a single static binary by
linking against musl; the Windows release binary builds with `CGO_ENABLED=0` and
no Gusset archive (see [`RELEASING.md`](RELEASING.md)). Cross-compilation is
gone for cgo targets, so each target builds on its own runner. The Go module
itself is still gated `CGO_ENABLED=0` in `verify.sh` with a strict dependency
allowlist. A Go component needing SQLite would therefore need a pure-Go driver,
which is a large third-party dependency outside that allowlist. That pushes
anything touching the store to Rust, on dependency grounds rather than speed.

### Already ported — was the choice right?

| Component | Language | Verdict |
|---|---|---|
| `devmap` | **Rust** | **Vital, and measured.** 12,821 files → 116,418 symbols and 853,421 edges in 70 s at 3.00 GiB peak, with memory linear in edges at ~410 B/edge (`DevCouncil/docs/devmap/STATUS.md`, SC29). Rules 1, 2 and 3 all fire: it parses arbitrary source through 32 tree-sitter grammars, holds the whole graph, and the grammars are Rust. This is the clearest Rust case in the system. |
| `dcgrep` | **Rust** | **Effectively forced** by rule 3. The value *is* ripgrep's `grep-regex` / `grep-searcher` / `ignore` crates. A Go rewrite would be a second search engine to keep in step. |
| `dcverify` | **Rust** | **Right, by rule 1** — it parses diffs and coverage profiles, both untrusted, both adversarial. Note the subsystem it comes from does not port wholly; see the split below. |
| `dcstore` | **Rust** | **Right, for the dependency reason rather than the speed one.** It is IO-bound, so rules 1–3 do not fire on their own. What decides it is `CGO_ENABLED=0`: `rusqlite` bundled compiles SQLite into the binary and keeps the store independent of the host's `libsqlite3`. Being honest about *why* matters — quoting speed here would set a bad precedent for the next component. |
| `dc-glob` | **Both, deliberately** | Rust `rust/dc-glob` **and** Go `DevCouncil/backend/go_orchestrator/fnmatch`, held together by a shared 775-case CPython parity fixture. The right answer for a small, pure, hot-path function both planes need: duplication is cheaper than a process call, and the fixture is what makes it safe. |

### Not yet ported — the recommendation

Confidence is **high** where the rule fires cleanly, **medium** where judgement is
doing the work.

| Subsystem | Python LOC | Language | Why | Confidence |
|---|---|---|---|---|
| `integrations` (MCP server) | 11,284 | **Go** | Rule 4, decisively. JSON-RPC over stdio with 29 handlers (the Python server's count; the Go host now serves 8 and MANVI's native registry the rest) and concurrent tool calls is goroutine work; there is no CPU-bound step anywhere in it. Rust would buy nothing and cost an async runtime. MANVI's 4,492-line MCP **client** is also the closest existing reference for the wire format. | High |
| `council` + `planning` | 1,470 | **Go** | Rule 4. Streaming HTTP, retries, schema-validated round trips. Per D2 the prompts and schemas are data that lives in DevCouncil; the execution is harness-side. | High |
| `storage` (14 remaining tables) | 1,574 | **Rust** | Extends `dcstore`, same file, same schema, same connection. Splitting one SQLite database across two languages means two writers with different assumptions — which this system's own docs name as how "compatible" drifts apart. | High |
| `verification` | 9,800 | **Split — see below** | The one subsystem that genuinely divides. | High |
| `gating` (component-side write gate) | 692 | **Go** | Rule 4. In-memory policy evaluation with no heavy input. MANVI's own gate is Go (`gate` + `policy` = 8,496 lines) and is the natural shape to follow. | High |
| `knowledge` | 2,338 | **Go** | Rule 4. Document store, wiki generation, templating. | High |
| `reporting` | 1,947 | **Go** | Rule 4. HTML and bundle generation; Go's stdlib templating is the right tool. | High |
| `campaign` | 1,700 | **Go** | Rule 4. Multi-task orchestration is concurrency and process supervision. | High |
| `live` | 1,212 | **Go** | Rule 4. Review cards and repair prompts; model-adjacent, IO-bound. | High |
| `optimization` | 998 | **Go** | Rule 4. GEPA / SkillOpt are rollout→reflect→propose loops around model calls, not computation. | High |
| `telemetry` | 918 | **Go** | Rule 4. Counters and events. | High |
| `repo` | 870 | **Go** | Rule 4. CI scaffolding, gitignore, SCA — file IO and process spawning. | High |
| `app` | 1,472 | **Go** | Rule 4. Config and bootstrap. | Medium — audit first; MANVI's `flags`/`bootstrap` may already cover most of it. |
| `skills` | 487 | **Go** (mostly assets) | Rule 4. Largely markdown that needs a loader, not a port. | Medium |
| `executors` | 3,765 | **Go**, if any survives | Rule 4 — process spawning. But most of this likely disappears: under this architecture other agents consume DevCouncil's MCP server rather than being driven by it. **Confirm before deleting**; inverting a dependency is not removing a feature. | Medium |
| `cli` | 16,547 | **Per component** | Not one decision. Each component's CLI is written in that component's language; commands that were only application glue are dropped rather than ported. | High |
| `domain` | 305 | **Both, with parity gates** | These are the wire contract, so they exist wherever they are consumed — already Go (`dc.Requirement`) and Rust (`dcstore`). See the note below. | High |

### The one subsystem that splits: `verification`

Three parts, three answers, and the middle one is the interesting call.

- **Diff, scope, coverage, secrets → Rust**, extending `dcverify`. Rule 1: these
  parse untrusted input. Already largely done.
- **Test execution, sandboxing, coverage instrumentation → Go.** `command_runner`,
  `sandbox` and `coverage_measurement` spawn processes, bound timeouts, stream
  output and clean up process groups. Rule 4, and MANVI's `internal/proc` already
  does exactly this shape of work.
- **AST-based stub detection → Rust.** This was written as a recommendation to
  build it inside `devmap`; it landed instead in `dc-verify`
  (`rust/dc-verify/src/stub_ast.rs`, DevCouncil `c6b48a28`, with Java and C# in
  `9b0b9e5c`), which parses the changed file with the same tree-sitter grammars
  `devmap-extract` builds. A file that does not parse falls back to the older
  per-line substring gate, whose findings are labelled `Derived` rather than
  `Proven`. `tests/false_accept.rs` pins false accepts and false positives at
  zero. **Verified** by reading the source and the commit ancestry at the pin;
  the tests were not re-run for this edit.

### Shared schemas need a parity gate, not a language

`domain` types cross the wire, so each consumer implements them and the risk is
silent divergence. Two patterns in this system already solve that and should be
the standard for every shared schema:

- **A generated fixture both sides read.** `dc-glob` and `DevCouncil/backend/go_orchestrator/fnmatch`
  share a 775-case CPython-generated `fnmatch` table; if they drift, one fails.
- **A test that interrogates the other implementation directly.** Historically
  `dc/requirement_interop_test.go` read `Literal` members out of DevCouncil's
  Python types. That package is deleted; do not restore a Python import. Shared
  schemas now need a fixture or a Go/Rust interop test against the live
  component, not `src/devcouncil/`.

Adding a schema to two languages without one of these is how the contract rots.

### What this means for the schedule

**The Rust surface is nearly complete; the remaining port is overwhelmingly Go.**
(The Python-line counts below are a 2026-09-01 snapshot of the deleted
`src/devcouncil/` tree, kept as schedule history, not a live inventory.)

Measured then (`wc -l` over `src/devcouncil/`): **96,174** lines of Python total.
**26,473** of it — `indexing` + `codeintel` — is already done as `devmap`, and it
was the single hardest, most memory-sensitive part. **64,828** remain.

Of that remainder, the Rust work is small and bounded: `storage`'s 14 outstanding
tables (**1,574**) extending `dcstore`, plus targeted extensions to `dcverify`
and `devmap` — call it **3,000–4,500** lines of Python's worth, most of it
already scoped. **Everything else is Go**: the MCP server (11,284), the council,
knowledge, reporting, campaign, live, telemetry, repo, and whatever of `cli`
survives as component operations.

So the ratio for what is left is roughly **1 : 15 in Go's favour**. That is worth
knowing before planning: the slow-to-build, memory-sensitive, hard-to-get-right
half of DevCouncil is **already behind you**. What remains is mostly the kind of
work Go builds in seconds and iterates on quickly — which also means the
tiebreaker above (build cost) will keep pointing the same way.

---

## 7. Where a change belongs

Ask what the change is *about*, not which repository is convenient.

| The change is… | It belongs in |
|---|---|
| How a diff is parsed, what counts as a stub, how coverage intersects | DevCouncil (`dcverify`) |
| What the code graph contains, how symbols resolve | DevCouncil (`devmap`) |
| The task schema, the lease, mutual exclusion | DevCouncil (`dcstore`) |
| How search walks a tree or honours ignore rules | DevCouncil (`dcgrep`) |
| How a turn is driven, a stream cancelled, a tool dispatched | MANVI |
| Whether a write is allowed, how a grant is recorded | MANVI (`gate`, `policy`, `grants`) |
| How a result is rendered, logged, or replayed | MANVI (`ui`, `session`) |
| What the harness *asks* a component for | DevCouncil's Go client (`DevCouncil/backend/go_orchestrator/dc/...`), which MANVI imports |

The last row is the one that is easy to get wrong. `dc/store`,
`dc/devmap`, `dc/dcgrep` and `dc/dcverify` (in `DevCouncil/backend/go_orchestrator/`) are **clients** — they transport
answers, they do not compute them. A client that started deciding whether a
lease is valid, or caching one, would be re-implementing the component badly and
on the wrong side of the boundary. A cached lease is a lease that has already
expired somewhere else.

---

## 8. What this means for work in progress

Three consequences worth stating plainly, because each reverses an earlier
assumption in this repository's own docs.

**DevCouncil is not being retired.** An earlier draft of the roadmap described
moving DevCouncil's capabilities *into* MANVI and deleting the Python. That is
wrong. DevCouncil's capabilities stay **inside DevCouncil** as components. MANVI
wraps them; it gains no subsystem it does not already own.

**The `dc-*` crates are DevCouncil's, not MANVI's.** They were authored here and
ported there, but authorship is history, not ownership. Canonical sources live in
DevCouncil (`../DevCouncil/rust/dc-*`); MANVI's `crates/dc-*` entries are
**symlinks** into that sibling checkout (see [`crates/README.md`](../crates/README.md)),
not duplicated source files. Nothing in MANVI links Rust DevCouncil crates (only
the Gusset archive is linked into macOS and Linux releases), so the deployed
arrangement is already correct: one set of component binaries, one harness wrapping
them. Waylode vendors selected crates directly from DevCouncil rather than through
these symlinks.

**MANVI's `mcp/` being a client is correct, not a gap.** An earlier assessment
called it a structural problem that MANVI has no MCP *server*. Under this
architecture that is exactly right: DevCouncil is the server, MANVI is a client,
and the same server serves every other coding agent too.

---

## 9. Porting a component: the checklist

> Assigned a task? [`PORTING_TASKS.md`](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/PORTING_TASKS.md) carries this checklist
> plus the testing protocol and the cautions. This section is the short form.

When a DevCouncil subsystem lands in Rust/Go, it is done when:

- [ ] It is a binary (or MCP tool) with the §2 contract. MANVI does not link it.
      A different host may still vendor the crate; that is a second seam, not a
      reason for the harness to link.
- [ ] `health` names it and its schema version; a caller can assert identity.
- [ ] Every failure path emits JSON on stdout; nothing panics to stderr with an
      empty stdout.
- [ ] A negative or contended result is a normal answer with a `code`, not an error.
- [ ] A check that could not run is distinguishable, by the caller, from one that
      ran and passed — with a test proving it.
- [ ] Every call is bounded: timeout, payload ceiling, own process group.
- [ ] Cross-language interop is tested against the incumbent while both exist, and
      the test **fails** rather than skips when it cannot run
      (the pattern is an explicit opt-in that turns a skip into a failure; the
      one that existed for `dc-store` is retired, see `PORTING_TASKS.md` C1).
- [ ] MANVI resolves it through `toolBinary` with an env override, and degrades
      visibly when it is absent.
- [ ] It does not import, reference, or assume MANVI.

DevCouncil is mid-port. Each subsystem that crosses from Python to Rust/Go
becomes another binary on the same boundary, and MANVI's shape does not change
when it does. A component is ready to be depended on when all of these hold:

1. **One JSON object on stdout, including on failure.** A caller must never have
   to parse prose or infer from an exit code alone. The exit code is a coarse
   duplicate, for shell use.
2. **Expected outcomes are not errors.** Contention, a missing task, an unknown
   id — these exit 0 with a code in the payload. A caller that has to
   distinguish "busy" from "broken" by reading stderr will eventually get it
   wrong.
3. **A check that could not run is distinguishable from one that ran clean.**
   Empty results and unavailability must not share a representation.
4. **A `health` subcommand that asserts identity**, so a caller can confirm it is
   talking to this component and not to some other program that prints JSON.
5. **Bounded everything** — payload size, nesting depth, timeouts — since input
   crosses a trust boundary.
6. **A live-contract test on the MANVI side** that drives the real binary rather
   than a fake. A fake asserts only that the test and the code were written by
   the same hand; the field names are a contract with a producer built from
   another repository. `DevCouncil/backend/go_orchestrator/dc/devmap`'s `TestTheLive*` tests are the pattern:
   they skip visibly when the binary is absent, and a skip must never read as a
   pass.
7. **Resolution wired into `toolBinary`** with a `MANVI_<NAME>_BINARY` override,
   and the degraded path proven — the gate must report `degraded`, not `passed`,
   when the binary is removed.

Point 6 has teeth: verify it by removing the binary from `PATH` and confirming
the test reports `SKIP` rather than `PASS`. A live test that passes without the
producer is not testing the producer.

### Command-policy fixture after Python deletion

Some of MANVI's Go is a *port* of DevCouncil Python rather than a client of a
component. The Python `devcouncil` package has been deleted. The fixtures:

| Fixture | Cases | Generated from | Status |
|---|---|---|---|
| `testdata/command-parity.tsv` | 256 | Was `scripts/gen-command-parity.py` importing `devcouncil.execution.policy_engine` | **Frozen.** The generator refuses to import Python and exits 2. Named divergences stay in the TSV header. The live gate is DevCouncil Go policy. |
| `testdata/fnmatch-parity.tsv` | 775 | `scripts/gen-fnmatch-parity.py`, which imports **CPython's** `fnmatch` | Unchanged — CPython is not being ported |

Do not set `DEVCOUNCIL_SRC`, `uv run` a `devcouncil` module, or regenerate the
command TSV from a deleted tree. The command-parity test (TestCommandParityWithPythonEngine in
`DevCouncil/backend/go_orchestrator/policy/command_test.go`) reads the
committed TSV as the Go gate's expected answers, including the documented
divergences. That is a snapshot of policy, not a claim that Python still runs.

---

## 10. Working across the two repositories

The components and the harness are separate repositories with no build-time
relationship, which is the intended coupling — but it means nothing fails when
they drift.

- **Edit a component in DevCouncil.** Build it, put it on `PATH` (or point
  `MANVI_<NAME>_BINARY` at it), then run MANVI's live-contract tests for that
  component. Those tests are the only thing that will notice a contract change.
- **A contract change is a breaking change** for every consumer, not only MANVI.
  Version the payload — `dcverify` carries `schema_version`, `devmap` a store
  `user_version` — and fail closed on an unknown one rather than guessing.
- **The `crates/dc-*` entries are symlinks into DevCouncil, not copies.**
  DevCouncil (`../DevCouncil/rust/dc-*`) is the sole canonical home of the
  `dc-*` crate sources. MANVI's `crates/` workspace symlinks each member into
  the sibling DevCouncil checkout so `cargo build --manifest-path crates/Cargo.toml`
  and `./verify.sh` work in a sibling checkout without duplicating or mirroring
  crate sources (see [`crates/README.md`](../crates/README.md)). Only workspace-level
  metadata in `crates/Cargo.toml` is maintained here and verified against the
  pinned DevCouncil commit by `TestCratePinsMatchDevCouncil`. Edit crate sources
  in DevCouncil, never by committing copies on the Manvi side.
