# MANVI Documentation Hub

Welcome to the MANVI technical documentation. MANVI (*of Manu*) is a coding-agent harness built in Go and Rust with native tool execution and dual-plane determinism. It ships as one binary with no interpreter or runtime to install; the only linked native code is the Gusset policy engine.

**Start here if you are new:** MANVI *wraps* DevCouncil **components and modules**. DevCouncil owns `devmap`, `dcstore`, `dcverify` and `dcgrep` — standalone binaries with a JSON-on-stdio contract — and MANVI is the harness that turns them into a runnable agent while linking none of them. Host apps such as Waylode use MANVI and selected DevCouncil modules independently, and can update one without taking the rest. That boundary is what makes MANVI embeddable. See [**Components and Harness**](COMPONENTS_AND_HARNESS.md).

---

## Documentation Index by Topic & Search Tags

| Topic Domain | Key Concepts & Tags | Essential Guides |
|---|---|---|
| **Local LLMs & Fast Inference** | `local-llm`, `ollama`, `vllm`, `lm-studio`, `kv-prefix-cache`, `wire-recovery`, `think-sanitization` | [Local LLMs](LOCAL_LLMS.md) · [Stdio Host Plane](SERVE_HOST_PLANE.md) |
| **Policy & Safety Invariants** | `policy-ladder`, `6-rung-ladder`, `5-outcome-states`, `grants-ledger`, `write-gate`, `command-gate` | [Policy & Safety](POLICY_AND_SAFETY.md) · [Hardening Ledger](HARDENING_LEDGER.md) · [Trade-offs](TRADE_OFFS.md) |
| **Core Architecture & Planes** | `dual-plane`, `go-rust-partition`, `stdio-ipc`, `devcouncil-components`, `zero-cgo`, `gusset` | [Philosophy](PHILOSOPHY.md) · [Architecture](ARCHITECTURE.md) · [Components & Harness](COMPONENTS_AND_HARNESS.md) · [Visual Guide](04-visual-architecture-guide.html) · [Language Decision](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/01-language-decision.html) |
| **Agent Loop & Task Leases** | `turn-loop`, `waterfalls`, `sqlite-leases`, `context-compaction`, `concurrency`, `workbench` | [Agent & Turn Lifecycle](AGENT_AND_TURN_LIFECYCLE.md) · [Workbench](WORKBENCH.md) |
| **Native Tools, MCP & Desktop** | `native-tools`, `59-tools`, `mcp-client`, `mcp-2.0`, `computer-use`, `tool-discovery` | [Tools Reference](TOOLS_REFERENCE.md) · [Computer-Use Foundations](COMPUTER_USE_FOUNDATIONS.md) |
| **Terminal & Developer UI** | `tui`, `elm-loop`, `damage-diffing`, `themes`, `cli`, `exit-codes`, `flag-registry` | [TUI & Events](TUI_AND_EVENT_SUBSYSTEM.md) · [CLI & Configuration](CLI_AND_CONFIGURATION.md) · [Demo Studio](DEMO_STUDIO.md) |
| **Verification & Benchmarks** | `parity-fixtures`, `1031-cases`, `rigor-gates`, `diff-coverage`, `swe-bench`, `paper` | [Verification & Parity](VERIFICATION_AND_PARITY.md) · [Benchmark Paper](../bench/paper/README.md) · [v0.0.6 Release](releases/v0.0.6.md) |


---

## Interactive Visual Guides

| Document | Format | Description |
|---|---|---|
| [**Interactive Visual Architecture Guide**](04-visual-architecture-guide.html) | HTML | Start here for a visual tour: dual-plane map, the six-rung policy ladder, outcome states, posture matrix, a live write-gate simulator, the turn lifecycle, and task leases. |
| [**Language & Runtime Partition Decision**](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/01-language-decision.html) | HTML | Go vs Rust evaluation, memory safety, and dual-plane partition rationale. |
| [**Build Plan & Seam Specifications**](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/02-build-plan.html) | HTML | The seven architectural seams, plugin tiers, and multi-provider replay state. |
| [**DevCouncil Harness Strategy**](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/03-devcouncil-harness-strategy.html) | HTML | Original Go+Rust strategy, native integration, and phase milestones. |

---

## Core Architecture & Engine Specifications

- [**Components and Harness**](COMPONENTS_AND_HARNESS.md)  
  **Start here.** How MANVI and DevCouncil relate: DevCouncil is the component
  and module layer (building blocks with a JSON-on-stdio contract, usable by any
  coding agent or host), MANVI wraps them, and Waylode selects both for their
  respective jobs. Defines the contract a component satisfies, the inventory, how
  each binary is resolved, which language each remaining component belongs in,
  where a given change belongs, the checklist a newly ported one must meet, and
  how to work across the two repositories.
- [**DevCouncil Port Roadmap**](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/DEVCOUNCIL_PORT_ROADMAP.md)  
  What is ported, what is left, in what order, and the open decisions.
- [**Known Gaps Registry**](gaps.md) ([`gaps.yaml`](gaps.yaml), [`gaps.schema.json`](gaps.schema.json))  
  Live machine-readable registry of open, parked, and recently closed MANVI
  defects and expected CI gate gaps, validated offline in `./verify.sh` and
  reported daily against linked GitHub issues. The frozen earlier ledger,
  including the 28 Python baseline defects a porter must not reproduce, is
  archived at [`archive/KNOWN_GAPS.md`](archive/KNOWN_GAPS.md).
- [**Port Work Packages**](https://github.com/bharathvbcr/Manvi/blob/7aed735d1335c97c3981c8844d851f1a0934275b/docs/PORTING_TASKS.md)  
  **For anyone assigned a piece of the port.** Goals, ground rules, the cautions
  earned from real defects, the mandatory testing protocol, a definition of done,
  and the tasks themselves in dependency order.
- [**Why MANVI is Different (Comparative Analysis)**](COMPARISON.md)  
  Architectural summary and deep-dive comparison, paired with the versioned, source-cited [**Manvi Harness Parity Matrix**](parity/harness.md) ([`parity/harness.json`](parity/harness.json)) covering Claude Code, Codex CLI, OpenCode, Aider, Pi, OpenHands, and SWE-agent.
- [**Technical Architecture Specification**](ARCHITECTURE.md)  
  Dual-plane partition (Go IO/concurrency vs Rust CPU/determinism), stdio JSON IPC protocol, session log invariants, and complete package map.
- [**Policy & Safety Engine Specification**](POLICY_AND_SAFETY.md)  
  6-rung policy ladder, 5 outcome states (`Passed`, `Blocked`, `Granted`, `Demoted`, `Degraded`), Write Gate, Command Gate, and Grants Ledger.
- [**Agent & Turn Lifecycle Specification**](AGENT_AND_TURN_LIFECYCLE.md)  
  Turn execution loop, tool waterfalls (`pre-execute`, `post-execute`), append-only context compaction, SQLite task leases, and clean cancellation.
- [**Architectural Trade-offs**](TRADE_OFFS.md)  
  Explicit rationale for strict posture write discipline vs command allowlists, two toolchains (Go + Rust) with one linked archive (the Gusset policy engine), and why the provider set is four adapters rather than every OpenAI-compatible endpoint.

---

## Subsystem & Integration Guides

- [**Installation**](INSTALLATION.md)  
  Installing `manvi` and `anthropic-account`, the DevCouncil components, building from your own Go module, signing in for managed agents, and how host apps find the binary.
- [**Running Against Local LLMs**](LOCAL_LLMS.md)  
  Zero-config local endpoint discovery, append-only KV prefix-cache preservation (discovery and prefill latencies are unverified in committed benchmarks), wire-level parser recovery (Hermes, Qwen3 XML), `<think>` tag sanitization, and recoverable truncation.
- [**Embedded Stdio Host Plane (`manvi serve`)**](SERVE_HOST_PLANE.md)  
  Zero-cgo line-delimited JSON protocol over stdio for embedding MANVI inside IDE extensions (VS Code, JetBrains), editors, and host desktop applications, including `local.scan` for model-server discovery.
- [**Profile Workspaces, Tasks and Enhancement Proposals**](WORKBENCH.md)
  Persistent repository groups, three board scopes, revision conflicts, durable events, asynchronous provider generation and the opt-in local `work.*` host API.
- [**Computer-Use Foundations**](COMPUTER_USE_FOUNDATIONS.md)  
  Typed multimodal tool observations, session privacy for image bytes, HTTP
  attempt admission, the workflow capability compiler, and the native
  `manvi-desktop` broker protocol.
- [**Terminal UI & Event Subsystem**](TUI_AND_EVENT_SUBSYSTEM.md)  
  Modern full-screen Elm-loop TUI, multi-session tab strip, dynamic live theme switcher (`/theme`, `Ctrl+Y`), session modal (`Ctrl+S`), syntax highlighting, damage-diffed painter (per-tick allocation overhead is unverified in committed benchmarks), and keybindings.
- [**Pull Request Review in GitHub Actions**](PR_REVIEW_ACTION.md)  
  Running `manvi review` on pull requests with no model, a local model or your own key, what each is worth, and what still needs a release.
- [**CLI & Configuration Reference**](CLI_AND_CONFIGURATION.md)  
  Complete CLI subcommand reference, exit codes (`0` through `5`, `10` and `11` for `manvi run`, `6`/`7` for `manvi check`, `8`/`9` for `manvi --version --check`), full flag catalogue, mutability scopes (`human` vs `startup`), `.devcouncil/config.yaml` schema, and posture matrix.
- [**DevCouncil Native Tool Suite Reference**](TOOLS_REFERENCE.md)  
  Category summary of all 59 native tools (58 in a repository with no skills), with detailed parameter and permission specifications for Task Lifecycle, Guarded Mutation, Multi-Agent, Override Seam, Verification, Code Graph Navigation, Git Integration, and the External CLI Bridge. The dynamically activated groups (tool discovery, sub-agents, artifacts, questions, MCP) are specified alongside the rest.

---

## Quality, Parity & Hardening

- [**Verification & Parity Specification**](VERIFICATION_AND_PARITY.md)  
  Cross-language testing methodology, 1,031 parity fixtures (`fnmatch-parity.tsv`, `command-parity.tsv`), diff-coverage intersection, anti-stub rigor gates, and the master `./verify.sh` gate.
- [**Hardening Ledger & Defect Catalogue**](HARDENING_LEDGER.md)  
  Complete catalogue of 30+ hardened invariants, defect patterns, failure modes, and automated regression tests.
- [**Research Ledger**](research/README.md)  
  Cross-repo research prototype registry (`docs/research/ledger.json`), reserved `MANVI_EXP_*` / Cargo `exp-*` flag namespaces, and required study sections.

---

## Working on MANVI

- [**Specifications**](../specs/README.md)  
  7-layer engineering specifications (`001` agent harness & `manvi serve` host plane; `002` policy enforcement, hardening & computer-use privacy) and cross-repo stack boundaries.
- [**Contributing Guide**](../CONTRIBUTING.md)  
  What to install, how to read `./verify.sh`'s verdict, what the gate refuses, how the parity fixtures are regenerated, and the commit conventions.
- [**Changelog**](../CHANGELOG.md)  
  What changed per release. Organised by version; the hardening ledger above is organised by defect.
- [**Release Notes**](releases/v0.1.0.md)  
  Per-release notes with install and verification steps (local tag: v0.1.0; origin's newest published tag is v0.0.5). Earlier notes: [v0.0.6](releases/v0.0.6.md) (local tag), [v0.0.5](releases/v0.0.5.md), [v0.0.4](releases/v0.0.4.md).
- [**Releasing**](RELEASING.md)  
  What a release contains, the SBOM, macOS signing secrets, the Windows build and the rollback workflow.
- [**Benchmark & Paper**](../bench/paper/README.md)  
  The preregistered benchmark, its deviations and audit trail, and the manuscript source.
