<img src="assets/manvi-mark.png" alt="MANVI Mark" width="72" align="left" hspace="12" vspace="4">

# MANVI

<p align="left">
  <a href="https://manvi.vbcr.dev/"><img src="https://img.shields.io/badge/website-manvi.vbcr.dev-3B82F6?style=flat&logo=safari&logoColor=white" alt="Website"></a>
  <a href="https://github.com/bharathvbcr/Manvi/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-MIT%20OR%20Apache--2.0-blue.svg" alt="License: MIT OR Apache-2.0"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/bharathvbcr/Manvi"><img src="https://api.scorecard.dev/projects/github.com/bharathvbcr/Manvi/badge" alt="OpenSSF Scorecard"></a>
  <img src="https://img.shields.io/badge/fixture_cases-775_fnmatch_%2B_256_command_policy-emerald" alt="Fixture Cases">
  <img src="https://img.shields.io/badge/architecture-Go_%2B_Rust_process--boundary-orange" alt="Architecture">
  <img src="https://img.shields.io/badge/local_LLMs-Ollama_·_vLLM_·_LM_Studio-8B5CF6?style=flat" alt="Local LLMs">
  <img src="https://img.shields.io/badge/tools-59_native_·_MCP_client-0EA5E9" alt="Tools">
</p>

A lightweight coding-agent harness in Go and Rust. It is built for local models, puts every write and command through deterministic policy checks, and embeds in other applications as a single binary.

<br clear="left">

- **Local models first.** Finds Ollama, LM Studio, vLLM, llama.cpp and Jan on loopback, keeps the prompt prefix stable so servers can reuse their KV cache, and recovers malformed tool calls. Anthropic Claude, Google Gemini and xAI Grok work through the same provider seam.
- **Policy you can audit.** A 6-rung ladder decides each operation. A check that did not run never reports as passed, and an override is always marked and recorded.
- **Turns end on a check, not a claim.** When the model says it is finished, the harness verifies the files the turn wrote before closing it.
- **Embeddable.** `manvi serve` exposes policy, context preparation and agent hosting to IDEs and desktop apps as JSON lines over stdio.
- **Safe with several agents.** Task leases are enforced by SQLite, so mutual exclusion survives a killed process.

It ships 59 native tools (including a native git integration and an MCP client; 58 in a repository with no skills). MANVI is free, open source and needs no sign-in.

[Website](https://manvi.vbcr.dev/) · [Documentation](docs/README.md) · [Installation](docs/INSTALLATION.md) · [Changelog](CHANGELOG.md)

## Quick start

You need the Go toolchain named in [`manvi/go.mod`](manvi/go.mod).

```bash
git clone https://github.com/bharathvbcr/Manvi.git
cd Manvi
bash scripts/install.sh
export PATH="$HOME/.devcouncil/current/bin:$PATH"
```

Choose a model:

```bash
manvi local                # list the local model servers that are running
manvi use local            # use one of them from now on

# or a hosted model
export ANTHROPIC_API_KEY="sk-ant-..."
manvi use cloud
```

Check the setup, then run:

```bash
manvi doctor               # configuration, components, credentials, weakened gates
manvi                      # full-screen terminal UI
manvi run -p "fix the failing test in src/calc.go"
```

`manvi run` exits 0 only when the turn finished; [the other codes](docs/CLI_AND_CONFIGURATION.md#headless-exit-codes-manvi-run) say why it did not.

### Recommended: the DevCouncil components

Code navigation, task leases, diff verification and search come from [DevCouncil](https://github.com/bharathvbcr/DevCouncil) binaries. Without them MANVI still runs and reports what is missing. To install them too:

```bash
bash scripts/fetch-modules.sh              # clones the pinned DevCouncil and gusset beside this checkout
bash scripts/install.sh --with-components
```

<!-- BEGIN GENERATED: manvi-wire-contract -->
> **Wire contract requirement:** MANVI requires **DevCouncil** analysis binaries (`devmap` host contract v4, `MIN_READER_SCHEMA_VERSION` 30, `dc-store` schema 12, workbench schema 20, and `dcverify` schema v2) built from the DevCouncil commit pinned in `scripts/module-pins.txt` (or a newer compatible release). Older binaries are rejected fail-closed by `manvi doctor`, rigor checks, and code-graph queries.
<!-- END GENERATED: manvi-wire-contract -->

[Installation](docs/INSTALLATION.md) covers other prefixes, managed Claude Code and Antigravity sign-in, and how host apps find the binary.

## Common commands

| Command | What it does |
|---|---|
| `manvi` | Open the terminal UI (`Ctrl+P` for commands, `F1` for keys) |
| `manvi run -p "..."` | Run one turn without a terminal; add `--json` for an event stream |
| `manvi use [cloud\|local\|bedrock]` | Show or switch the model provider for the CLI and host apps |
| `manvi probe local` | Test a local model server with a real tool call |
| `manvi check PATH` | Ask whether policy would allow a write, without writing |
| `manvi allow PATH --reason "..."` | Record a human override after a soft denial |
| `manvi map build` | Index the repository for code navigation and scope checks |
| `manvi serve` | Start the host server for an IDE or desktop app |

The [CLI reference](docs/CLI_AND_CONFIGURATION.md) has every command and setting, and the [terminal UI guide](docs/TUI_AND_EVENT_SUBSYSTEM.md#complete-keyboard-shortcuts-reference) has every key.

## How it works

```mermaid
flowchart TB
    Faces["Terminal UI · manvi run · manvi serve"] --> Loop

    subgraph Go["MANVI harness (Go)"]
        Loop["Agent loop"] <--> Providers["Model providers<br/>local · Anthropic · Gemini · xAI"]
        Loop --> Tools["59 Native Tools"]
        Tools --> Gate["Policy gate and grants"]
        Loop --> Log[("Append-only session log")]
    end

    Tools -- "JSON over stdio" --> Components

    subgraph Components["DevCouncil components (Rust, separate processes)"]
        DevMap["devmap<br/>code graph"]
        Store["dcstore<br/>tasks and leases"]
        Verify["dcverify<br/>diff and coverage checks"]
        Grep["dcgrep<br/>search"]
    end
```

- **Two planes.** Go runs the agent loop, streaming, policy and the terminal. Rust runs the parsing, search and storage in child processes, so a crash there does not take the harness down. MANVI links DevCouncil's Go packages but none of its Rust components; the one Rust library in macOS and Linux release builds is gusset, used only by the `manvi gusset-check` self-test. See [Components and Harness](docs/COMPONENTS_AND_HARNESS.md) and [Architecture](docs/ARCHITECTURE.md).
- **Policy.** Hard rules cover credential paths, `.git` internals and force-pushes, and no grant clears them. Soft rules, such as a write outside the task's planned files, can be granted. The default `dev` posture reports soft violations and lets them through; `strict` blocks them; `yolo` turns the rules off and marks the run as degraded. See [Policy and Safety](docs/POLICY_AND_SAFETY.md).
- **The log is the source of truth.** What the model sees is always rebuilt from the session log and checked against it before each request. See [Agent and Turn Lifecycle](docs/AGENT_AND_TURN_LIFECYCLE.md).
- **Verification.** Go and Rust glob matching and the command policy are held to **1,031 parity cases**, and `./verify.sh` runs the whole gate. See [Verification and Parity](docs/VERIFICATION_AND_PARITY.md).

## Embedding

Run `manvi serve` as a child process and exchange JSON lines with it; [Waylode](https://github.com/bharathvbcr/GitPulse) does this. The [host plane guide](docs/SERVE_HOST_PLANE.md) documents the protocol.

- **API keys:** a host can pass them over an inherited pipe with `MANVI_CREDENTIAL_FD` instead of the environment. `manvi version --json` reports `accepts_credential_fd` when the build supports it.
- **Go modules:** `go get github.com/bharathvbcr/Manvi/manvi` needs no `replace` directives. To build against local DevCouncil or gusset checkouts, [use a `go.work` file](docs/INSTALLATION.md#build-from-your-own-go-module).

## Benchmarks

<!-- BEGIN GENERATED: readme-benchmark-status -->
Committed runs, newest first. Each is a separate session, so do not compare one run with another. Timings, limits and withdrawn measurements are in the [full results](docs/COMPARISON.md#architectural-summary--versioned-parity-matrix).

- **Eight coding agents on one local model (granite-h-tiny), six small repairs** (2026-12-26, [report](bench/published/20261226-local-granite-h-tiny-eight-agents/report.md)). **Pass rates:** manvi-cli=1/18 (5.6%), claude=0/18 (0.0%), codex=0/18 (0.0%), opencode=2/18 (11.1%), aider=4/18 (22.2%), pi=2/18 (11.1%), openhands=0/18 (0.0%), swe-agent=0/18 (0.0%). **Verdict:** inconclusive. This run supports no ranking and no claim that Manvi matches or beats any agent. 9 of 144 attempts passed, 8 of them on one task (classfix). Aider (4 of 18), OpenCode (2) and Pi (2) each passed more than Manvi (1). Aider and Pi were also faster than Manvi, by about 142 s and 164 s per attempt. The differences in passes are not statistically significant. The publisher makes Manvi.
- **Local interleaved head-to-head (qwen3-4b-instruct-2507, llama.cpp b13468): manvi vs aider, opencode, pi** (2026-12-22, [report](bench/published/20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi/report.md)). **Pass rates:** manvi=0/2 (0.0%), aider=2/2 (100.0%), opencode=0/2 (0.0%), pi=0/2 (0.0%). **Caution:** This run came before the benchmark gave every agent the same start. Aider had no committed files and was not shown the code, and OpenCode and Pi were not told the context size, so their results may be too low. OpenCode's tool errors were recorded as zero. Two repeats of one task support no ranking.
- **Local interleaved head-to-head (qwen2.5-0.5b-instruct, llama.cpp b13468): manvi vs manvi-cli** (2026-12-19, [report](bench/published/20261219-local-qwen25-05b-manvi-vs-manvi-cli/report.md)). **Pass rates:** manvi=0/4 (0.0%), manvi-cli=0/4 (0.0%). **Warning (degenerate verdict):** 0.0% pass rate across all arms. Treat wall-time medians as diagnostic only, not comparative accuracy.

Quarantined and not shown: 2 more, with [the reasons](bench/published/quarantine.json).
<!-- END GENERATED: readme-benchmark-status -->

## Documentation

| Guide | Contents |
|---|---|
| [Installation](docs/INSTALLATION.md) | Install options, components, sign-in for managed agents, host apps |
| [CLI and Configuration](docs/CLI_AND_CONFIGURATION.md) | Commands, exit codes, settings, postures |
| [Local LLMs](docs/LOCAL_LLMS.md) | Server discovery, prefix caching, tool-call recovery |
| [Terminal UI](docs/TUI_AND_EVENT_SUBSYSTEM.md) | Tabs, themes, keys, events |
| [Native Tools](docs/TOOLS_REFERENCE.md) | All 59 native tools in Go and Rust |
| [Policy and Safety](docs/POLICY_AND_SAFETY.md) | The ladder, outcome states, grants, postures |
| [Architecture](docs/ARCHITECTURE.md) | Planes, process protocol, dependencies, package map |
| [Host Plane](docs/SERVE_HOST_PLANE.md) | The `manvi serve` protocol |
| [Comparison](docs/COMPARISON.md) | Other coding agents, benchmark results, Terminal-Bench |
| [Philosophy](docs/PHILOSOPHY.md) and [Trade-offs](docs/TRADE_OFFS.md) | Why it is built this way, and what that costs |

The [documentation index](docs/README.md) lists the rest, including workspaces and tasks, pull request review, computer use, Demo Studio and the hardening ledger.

## Contributing

Run `./verify.sh` before opening a pull request. [CONTRIBUTING.md](CONTRIBUTING.md) lists the toolchains and explains what the gate refuses. For questions see [SUPPORT.md](SUPPORT.md), and report vulnerabilities as [SECURITY.md](SECURITY.md) describes.

## License

[MIT](LICENSE-MIT) or [Apache 2.0](LICENSE-APACHE), at your option. See [NOTICE](NOTICE).
