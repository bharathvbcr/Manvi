# CLI & Configuration Reference

This document provides a complete reference for MANVI's command-line interface, configuration catalog, mutability boundaries, posture matrix, and repository auto-initialization rules.

---

## CLI Command Reference

<!-- BEGIN GENERATED: cli-command-reference -->
| Command | Syntax / Options | Description |
|---|---|---|
| **Interactive TUI** | `manvi` or `manvi tui [--prompt TEXT\|-p TEXT] [--continue\|-c] [--resume ID] [--permission-mode MODE] [--mode MODE] [--] [PROMPT...]` | Launch the modern full-screen Elm-loop TUI (tab strip, live theme switcher, session switcher, rich markdown & diff rendering). `--prompt`/`-p` or positional `PROMPT...` (after `--` for flag-like text) submits an opening prompt, `--resume` reopens a saved session by id, `-c`/`--continue` resumes the most recent saved session, and `--permission-mode`/`--mode` sets the starting permission mode, so a host terminal tab can launch Manvi ready to work. |
| **System Diagnostics** | `manvi doctor` | Validate active configuration, verify SQLite store reachability, and detect weakened security gates. Strictly read-only: never scaffolds `.devcouncil` or mutates `.gitignore`. |
| **Gusset Engine Check** | `manvi gusset-check` | Prove the linked Rust policy glob engine is `dc-glob` on Gusset (or report pure-Go fallback under `CGO_ENABLED=0`). |
| **Settings Inspection** | `manvi flags [--all]` | Display all configuration flags, active values, safety ratings, and origin layers. |
| **Runtime Flag Modification** | `manvi flags set KEY VALUE` | Set a configuration value for the current process. Fails closed if the flag is marked `startup`-only or moves a safety setting illegally. |
| **Task Lease Listing** | `manvi lease list` | Display active task checkouts, lease owners, tokens, and remaining TTLs. |
| **Task Lease Acquisition** | `manvi lease acquire TASK OWNER [--ttl 15m]` | Atomically checkout a task and claim an exclusive lease. Fails if task is already held. |
| **Task Lease Release** | `manvi lease release TASK TOKEN` | Atomically relinquish a held task lease using its cryptographic token. |
| **Policy Pre-Check** | `manvi check (PATH \| --cmd COMMAND) [--task ID]` | Probe write or command gate policy for a file path or shell command (`--cmd`) without touching the filesystem; outputs decision, fired rules, and explanation. |
| **Human Override** | `manvi allow (PATH \| --cmd COMMAND) --reason TEXT [--task ID]` | Record an audited human grant in the ledger to unblock a soft policy denial for a file path or shell command (`--cmd`), optionally scoped to `--task ID`. |
| **Native Tools List** | `manvi tools [--json]` | List all 60 native tools (59 in a repository with no skills) with a read/write class and a one-sentence description. `--json` prints the same list as one JSON array of `{"name": string, "class": "read"\|"write", "description": string}` objects, in the table's order, and exits 0. Any other argument is refused with exit 1. |
| **Direct Tool Execution** | `manvi tool NAME [--json ARGS]` | Execute a native tool directly over the same dispatch path an agent takes. |
| **Provider Detection** | `manvi providers` | List supported LLM providers and detect present API keys/credentials in environment. |
| **Anthropic Account Selector** | `manvi account <which\|list\|doctor\|exec\|version>` | Select an Anthropic account from `~/.anthropic-accounts`, verify Keychain credentials, or exec a command with its Keychain key. The standalone `anthropic-account` binary runs the same code. |
| **Sub-agent Roles** | `manvi agents` | Show each sub-agent role, the tier it runs on, and the model that tier resolves to for the default provider (role → tier → model). |
| **Hosted Spend** | `manvi budget` | Show hosted provider spend (settled, retained, in flight, daily, per-run, and per-provider totals) against `MANVI_BUDGET_DAILY_USD`, `MANVI_BUDGET_RUN_USD`, and `MANVI_ANTHROPIC_BUDGET_USD`. With any spend cap set, every hosted request (`anthropic`, `gemini`, `xai`) from any project or session draws on one shared ledger, local models remain explicitly zero-cost, and a request whose worst-case cost would pass an active cap is refused before it is sent. The ledger defaults to `<user config dir>/manvi/budget/anthropic.json`; set `MANVI_BUDGET_LEDGER` (or legacy `MANVI_ANTHROPIC_BUDGET_LEDGER`) to an absolute path to move it. Managed Claude agents started by `manvi serve` never inherit `ANTHROPIC_API_KEY`, cap or no cap (see [Child processes](#child-processes)), so spend they could make on it never bypasses the ledger. `manvi budget reconcile` moves attempts left in flight by an exited process into retained spend (still counted against the limit); every reservation does the same before it is admitted. |
| **Tier Profile** | `manvi tiers` | Print the model and effort each tier runs at — `advisor`, `main`, `heavy`, `lite`, `basic` — the setting and layer each value came from, and the effort ceiling each tier inherits. Runs the same check a session runs at startup, prints the table either way, and exits 1 on a profile a session would refuse. See [Tier profile](#tier-profile). |
| **Local LLM Discovery** | `manvi local [--resolve] [--timeout DURATION]` | Scan loopback ports to discover active local LLM servers (Ollama, MLX, vLLM, llama.cpp, LM Studio, Jan). `--resolve` displays the chosen candidate with origin annotations. |
| **Cloud or Local** | `manvi use [cloud\|local\|bedrock] [--model ID] [--base-url URL] [--region REGION] [--json]` (alias `manvi global`) | Make Manvi's own user config the one cloud/local/bedrock switch for every app that runs manvi (a shell, Waylode, a script). Bare, report which is in force, where that came from (`default`, `config`, `env`, `flag`), the model each mode would use, any environment variable that shadows the saved choice, and the user config path; `--json` prints the same as a host contract (fields are added, never renamed). `use cloud` saves `llm.provider.default: anthropic`, and with `--model` the main tier `llm.tier.main` (checked against the Anthropic catalogue). `use local` saves `llm.provider.default: local` and optionally `llm.local.base_url` (an http(s) URL with a host, no credentials, query or fragment) and `llm.local.model`. `use bedrock` saves `llm.provider.default: bedrock` and optionally `llm.bedrock.region` (`--region`) and `llm.bedrock.model` (`--model`). The write goes to the user config (refused when that path is inside the repository), is atomic (temporary file and rename, `0600`), keeps every other line, and is read back through the real loader so the status printed is what the next run sees. It touches no credential: the key is whatever the host already supplies, and the status carries no credential state. |
| **Safe Pull** | `manvi pull` | Fast-forward the current branch with `git pull --ff-only`. Refuses to run while the working tree has staged, modified, or untracked files. |
| **Safe Push** | `manvi push` | Push the current branch to its configured upstream with no force or refspec override. |
| **Issue Report** | `manvi issues` | Report up to 100 open GitHub issues through the authenticated `gh` CLI, sorted by latest activity. A 100-row result is explicitly marked as capped. |
| **Event Wire Watcher** | `manvi watch [--json]` | Stream the typed `ui.Event` wire to terminal or emit raw NDJSON lines for CI pipelines. |
| **Headless Turn** | `manvi run -p "PROMPT"` | Drive a single agent turn without terminal interaction. Ideal for scripts, CI, and benchmarks.<br/>• `-c`, `--continue`: Continue the latest session.<br/>• `--resume ID`: Resume a specific recorded session.<br/>• `--task ID`: Bind the turn to a task ID in `dcstore`.<br/>• `--json`: Emit the event stream as NDJSON. The first event is `session.start` and its `session_id` is the id printed on stderr.<br/>• `--approve-fd N`: With `--json` only. After each `approval.request`, read one JSON decision line from file descriptor N (3 or higher; 0, 1 and 2 are stdio). Absent, no approver is installed and a soft block is refused.<br/>• `--image PATH`: Attach an image to the user message. Repeatable, at most 4, each at most 8 MiB, sniffed as png, jpeg, gif or webp. A bad image exits 1 before a provider is contacted.<br/>• `--chat-only`: Offer the model no tools. The turn still runs. Absent, tools stay on, and `manvi run` does not infer the flag from the model.<br/>• `--max-steps N`: Cap maximum execution steps (default 500).<br/>• `--timeout D`: Bounded turn duration (e.g. `10m`).<br/>• `--quiet`: Suppress streaming prose. |
| **Pull Request Review** | `manvi review --base SHA [--head SHA] [--checkout PATH] [--json] [--allow-egress CLASS]` | Run the unified read-only Manvi PR review agent over a git commit range using isolated persona sessions, `dc-redact` egress scrubbing, `dcverify` diff+rigor+coverage gates, opt-in OS-contained affected tests and required checks, and optional `dcstore` lease + signed `dc.ReviewRecord` persistence. Strictly read-only on the reviewed checkout (never mutates `.devcouncil` or `.gitignore`). A non-loopback provider needs consent naming its endpoint class exactly: `--allow-egress aws_bedrock` or `--allow-egress anthropic_api` (or `MANVI_PR_REVIEW_ALLOW_EGRESS`), sent as `work.review.pr`'s `egress_consent`; a loopback provider needs none. Affected tests (`--affected-tests`) and required checks (`--required-check NAME=CMD`) run only when asked for, inside OS containment with network denied, and are reported `not_run` when containment is unavailable. With `--lappi-mode local-only` no hosted model is called and no consent is needed; if no local triage model answers either, the result's `review_kind` is `deterministic` and its recommendation is never `no_concerns_found`. `--refresh-devmap-index` builds a missing DevMap index or refreshes a stale one. `--verify-findings` (`verify_findings` on `work.review.pr`) makes one more model request after the reviewers, from the same ceiling, asking whether the diff, and the code around it that DevMap finds (the changed symbol and places that use it, up to 32 KB, including files the pull request does not touch), bears out up to 12 of their blocker and major findings; `cites` says which line contradicts a doubtful one; findings next to one the DevCouncil gate made are marked `corroborated` and not sent. It is advice: a `doubtful` finding gets confidence `low` and a note, and stays open at its severity with the verdict unchanged. If the budget or time left cannot carry it, or its answer is unusable, every finding stays as it was and `finding_verification` says why. How often it is right on Manvi's reviews has not been measured. `--prior-review FILE` (`prior_review` on `work.review.pr`) builds on the `--json` output of an earlier review of the same pull request: files it read in full that have not changed since are not read again, and its open findings are carried. It needs `MANVI_PR_REVIEW_SIGNING_KEY_FILE`, `dcredact`, `--repo` and `--pr`; when a prior review cannot be relied on, nothing is left to it and `review_chain` says why; that is a full review only when reviewers run. [What it checks and cannot see](PR_REVIEW_ACTION.md#reading-only-what-changed-since-the-last-review). The GitHub Action and its free modes are in [Pull Request Review in GitHub Actions](PR_REVIEW_ACTION.md). Exits `0` on `no_concerns_found`, `10` on `changes_required`, `11` on `needs_review` / unrun checks, and `1` on invocation or runtime error. |
| **Session Reflection** | `manvi reflect --session ID [--library NAME] [--timeout DURATION]` | Build an evidence packet from one session log (verify reports, prompt assembly and dropped sections, per-step usage, outcome counters; never message text or the checkpoint critic verdict) and run the read-only `reflector` role on it. The answer is read strictly: `<edits>` rows each attributed `helped`, `hurt`, `no observed effect` or `confounded`, then one `<experience>` (cue, lesson, evidence, confidence) or the line `NO_ENTRY`. An accepted lesson is stored as Markdown under `.devcouncil/artifacts/lessons/<library>/`; `NO_ENTRY` stores nothing; anything unreadable is refused, nothing is stored, the reason is printed and the status is 1. Lessons are never injected into a prompt: a person promotes them. |
| **Code Graph Build** | `manvi map build` | Index repository symbols and AST relationships into `.devcouncil/graph/code_graph.json`. |
| **Code Graph Rebuild** | `manvi map rebuild` | Discard existing derived index and regenerate the code graph from scratch. |
| **Code Graph Status** | `manvi map status` | Report code graph freshness, indexed symbols, areas, and rule permissiveness. |
| **Wire Probe** | `manvi probe PROVIDER [--model NAME] [--effort LEVEL]` | Dispatch a live test request with a real tool call to certify provider wire contracts, optionally overriding `--model` or reasoning `--effort`. |
| **ACP Server** | `manvi acp [--stdio] [--mode MODE\|--permission-mode MODE] [--model ID]` | Serve Manvi over the Agent Client Protocol (ACP v1) as NDJSON JSON-RPC 2.0 on stdin/stdout: `initialize`, `session/new`, `session/prompt` with streamed `session/update` notifications (message and thought chunks, tool calls and their updates, and `notice` updates to a client that advertises the `session.notices` capability; without it, a degraded notice such as a retried stream arrives as a message chunk), `session/request_permission` (fail-closed: hard policy denials are never asked about) and `session/cancel`. |
| **Stdio / Socket Host Server** | `manvi serve [--posture host\|devcouncil] [--workbench-db /abs/profile.sqlite] [--legacy-workbench-crud] [--memguard-socket /abs/dir/memguard.sock] [--listen /abs/dir/serve.sock] [--attach /abs/dir/serve.sock] [--idle-exit 5m] [--schedules] [--module /abs/module.json] [--approval-public-key BASE64_OR_HEX] [--approval-nonce-ledger PATH] [--allow-verification-exec] [--host-resource-state-file PATH] [--host-resource-disk-path PATH] [--host-resource-poll-interval DURATION] [--host-resource-state-max-age DURATION] [--host-resource-enter-samples N] [--host-resource-exit-samples N] [--host-resource-pressure-elevated N] [--host-resource-pressure-severe N] [--host-resource-load1-per-cpu-elevated FLOAT] [--host-resource-mem-avail-elevated-mib MIB] [--host-resource-mem-avail-severe-mib MIB] [--host-resource-swap-used-elevated-mib MIB] [--host-resource-disk-free-elevated-gib GIB] [--host-resource-disk-free-severe-gib GIB]` | Expose policy evaluation, context preparation, completion parsing, and opt-in `work.*` workbench operations over NDJSON stdio or a detached Unix socket (`--listen` / `--attach`, optional `--idle-exit`, `--memguard-socket`, or deprecated `--legacy-workbench-crud`) for IDE extensions and host apps. |
| **Mark** | `manvi logo [--svg]` | Draw the Fold M mark in the terminal from block characters, or print the published SVG. |
| **Demo Studio** | `manvi demo <segments\|tours\|check\|play\|shoot\|record\|drive>` | Control and record the TUI and the offline CLI for demos. The TUI is the real one, driven headlessly on a virtual clock against a fictional host, so it reads no session, credential or setting of yours and reaches no network. `segments` lists everything that can be shown, `record` writes an asciicast, a self-contained HTML player, SVG stills and text, and `drive` answers one step per line on stdin with a receipt and the screen. See [Demo Studio](DEMO_STUDIO.md). |
| **Durable Log** | `manvi logs [--path] [--tail N] [--json]` | Print where `manvi serve` keeps its redacted, 7-day log, list its files, and with `--tail N` print the last N lines. `--json` prints one object. Reads a directory only; never opens or creates a log. See [Logs](#logs). |
| **Sandbox Wrapper** | `manvi sandbox [--posture contained|container] [--profile workspace-write|read-only] [--writable-root PATH] [--egress deny_all|allowlist|open] [--allow-domain DOMAIN] [--runtime auto|docker|podman|...] [--image IMAGE] [--devcontainer] [--break-glass-devcontainer] -- CMD [ARGS...]` | Execute an arbitrary command or stdio MCP server inside Tier 1 OS containment (macOS Seatbelt / Linux bubblewrap + seccomp) or Tier 2 OCI/devcontainer isolation. Forwards stdin, stdout, stderr, and the child exit code transparently so external agent configs can wrap MCP servers directly. Fails closed on conflicting flags, missing runtimes, or monotonic containment violations. `--posture container` needs an explicit image (`--image` or a devcontainer's `image`) that is digest-pinned (`NAME@sha256:...`) or already present locally; no default image is pulled. |
| **Build Identity** | `manvi --version [--json]` (or `version`) | Print which build this is: version and where it came from, Git revision and tree state, commit time, toolchain, platform. `--json` prints the same as one object (`name`, `version`, `version_from`, `revision`, `tree_state`, `committed`, `module`, `go`, `platform`; an identity fact the binary does not record is omitted) plus `withholds_provider_credentials` (boolean) and `withheld_provider_env` (sorted array of variable names): the provider credentials no child of this build inherits. A host deciding whether to start `manvi` with a credential in its environment checks that every name it would inject is in `withheld_provider_env`; a build that omits the two keys predates the guarantee and does not withhold. See [Child processes](#child-processes). |
| **Update Check** | `manvi --version --check [--json] [--prerelease]` (or `version`) | Ask the GitHub releases of this project whether a newer release than this build exists, and print its version and release page. **Explicit only**: nothing runs it at startup or on a timer, and it is not an agent tool. It downloads and installs nothing, sends no credentials or identifiers (only `User-Agent: manvi/<version>`), and has a 10 s timeout and a 1 MiB response cap. Drafts are ignored; prereleases only with `--prerelease`. With `--json` the object gains `update_check` (`status`: `up_to_date`, `update_available`, `cannot_compare` or `check_failed`; `current`, `latest`, `url`, `source`, `skipped_tags`, `error`). Exit `0` means the comparison completed (up to date or update available; read the output). Exits `8` and `9` are listed under [Headless Exit Codes](#headless-exit-codes-manvi-run). The releases API source can be overridden via the update API environment variable (see [Environment Variables](#environment-variables)). |
<!-- END GENERATED: cli-command-reference -->

---

## Headless Exit Codes (`manvi run`)

Scripts and CI systems should inspect exit codes from `manvi run`. Eight statuses
(`0` through `5`, `10` and `11`) are distinguished, because a caller that cannot tell them apart commits half-done
work as if it were finished. `manvi run --help` prints the same eight. The table also lists `8` and `9`,
which come from `manvi --version --check` and not from `manvi run`, so it has ten rows; `6` and `7`
belong to `manvi check` and are in the next section.

`10` and `11` report the end-of-turn verification that `manvi run` runs over every turn that changed files. A status that is set by an earlier row in the table wins (a turn cut off by the step ceiling exits `2` whatever its verification said); the verification's own verdict is always in the `verify.report` event and on stderr.

<!-- BEGIN GENERATED: headless-exit-codes -->
| Exit Code | Meaning | Interpretation |
|---|---|---|
| `0` | **Success** | The turn finished on its own. |
| `1` | **Failure** | The run failed — an error, a policy rejection, or a tool failure. |
| `2` | **Step Ceiling Reached** | The step ceiling ended the turn before completion. Work is incomplete; CI should **not** commit partial changes. |
| `3` | **Output Cap Reached** | The output cap cut the final answer off mid-sentence. Read the answer before acting: one that was going somewhere wants a larger `llm.local.max_output_tokens`; one that was repeating itself was being held in check. Kept apart from `2` because the fix differs. |
| `4` | **No Answer** | The turn ended with no text and no tool call. Neither ceiling was reached, so raising one fixes nothing. |
| `5` | **Unfinished** | There is an answer, but the stream did not end on a stop reason meaning the work was done — a dropped connection, an unmapped status, or a refusal. stderr says which. Retrying helps the first and not the last. |
| `10` | **Verification Failed** | The turn changed files, and the end-of-turn check ran over them and found something that was still standing when the turn ended: the bounce limit was reached. A turn the step ceiling ended exits `2`, not `10`, though the ceiling runs the check one last time so the verdict in `verify.report` is about the final tree. The findings are in the `verify.report` event. The code needs fixing. |
| `11` | **Verification Did Not Run** | The turn changed files and the end-of-turn check could not be completed: no verifier binary, a turn that changed files through a command with no `MANVI_VERIFY_COMMAND` set, a verification command that timed out, or a turn that ended (provider error, cancellation) before the check ran. Nothing here is evidence the changes are sound. The `degraded` list on the `verify.report` event names what did not run. |
| `8` | **Update Check Failed** | Only `manvi --version --check`. The release lookup could not be answered: a network error, a timeout (10 s), a rate limit or refusal (403/429), an oversized or malformed response, an empty tag, or no eligible semantic-version release. Tags that are not semantic versions are skipped and counted (`skipped_tags` in JSON), not fatal. It is never reported as up to date; stderr says which. |
| `9` | **Cannot Compare** | Only `manvi --version --check`. This build has no semantic release version (an unstamped or dev build), so it cannot be compared with a release and is not claimed to be up to date. |
<!-- END GENERATED: headless-exit-codes -->

### Headless session, approvals, and images

`manvi run` with none of `--approve-fd` or `--image` does not wait on a pipe and does not attach images. The prompt is still `-p`, a positional argument, or stdin. A prompt on stdin is capped at 1 MiB (1,048,576 bytes): one byte more is refused with exit status 1 and a message naming the cap, and the turn does not run on the first megabyte (before this it did, with no sign that the rest was dropped). `manvi run` has no option for a larger prompt, so put the material in a file in the checkout and name it in a shorter prompt. Stderr still prints `manvi: session <id>`.

With `--json`, the first event is `session.start`. Its `session_id` is that same id. `choices` and `multi_select` are carried on `approval.request` when the request is a question.

`--approve-fd N` is refused unless `--json` is also set, and refused when N is below 3. `N` must be an open pipe, FIFO, socket, character device or file: a number that is not open, or is anything else, is refused at startup naming the flag. On Windows `N` is a HANDLE rather than a small descriptor number. The process marks the descriptor close-on-exec (on Windows, clears its inherit flag) as the first thing it does for `manvi run`, before it reads configuration, scaffolds the repository (which runs `git`) or starts anything, so no tool, MCP server or `git` it spawns holds it. A host that wants a child to see the channel has to open it for that child itself.

The process emits `approval.request` (`text` is the reason, plus `rule`, `severity`, `path`, `task_id`, `grantable`, `approval_id`, and for a question `choices` and `multi_select`), then reads one JSON object from that descriptor:

```json
{"approval_id":"<id>","allow":false,"chosen":[],"write_in":"","reason":""}
```

Every request carries an `approval_id` that is unique within the process and unguessable across processes (`approval-<nonce>-<n>` for a blocked operation, `question-<nonce>-<n>` for a question). Treat it as opaque. How a decision is bound to its request:

- **Id.** `approval_id` may still be omitted. When it is present it must equal the id of the request being answered; a line naming another request's id is a refusal. When it is omitted the decision is accepted, and a `notice` event on the stream says it was bound to the request only by timing. Echo the id: without it, a decision the host wrote late for a request the turn had already abandoned is applied to whichever request is pending when it arrives, for that request's whole wait, and nothing in the line can tell the two apart.
- **Pending only.** A line is read only while a request is waiting. A blank line (a keepalive) is ignored and is not a decision. A line that arrives with nothing pending, whether written before the request existed or in answer to one the turn has since abandoned, is discarded, and a `notice` says so (at most 16 notices are sent: the 16th says the rest are not reported). Write a decision only after reading its `approval.request`. Requests are asked one at a time.
- **Bounded.** A decision line is at most 65536 bytes, newline excluded. A longer line is a refusal, and the rest of it is skipped to the next newline without being held.
- **Chosen is checked.** For a question every value in `chosen` must be one of the offered `choices`, none twice, and no more than one unless `multi_select` is true. Anything else is a refusal. `write_in` is free text and is not checked against `choices`.

A question is an answer only when `allow` is true and `chosen` or `write_in` is non-empty. Anything else, including `allow: false`, a mismatched id, a value that was not offered, an over-long line, malformed JSON, a closed descriptor, or a cancelled turn, is a refusal and is never treated as consent. A cancelled turn (`--timeout`, SIGINT, SIGTERM) returns at once even when the host never answers and the descriptor is a plain blocking one; the process does not change the descriptor's blocking mode. CI and `manvi run -p` without the flag do not read a descriptor.

`--image` may be repeated. More than four images, a file over 8 MiB, a directory, a missing path, or bytes that are not png, jpeg, gif, or webp is exit 1 before the provider is contacted. Sockets, character/block devices, and FIFOs with no writer (refused after ~5 s) are rejected; image pipes are read under a deadline. Accepted images are appended to the user message after the text block. A model that rejects an image fails that request; the image is not dropped.

`--chat-only` offers the model no tools. The native tool set is still constructed, so the harness can still read the session and the repository, but the model is not given a schema it can call and therefore cannot spawn a child. If a model attempts a tool call during `--chat-only` or calls any tool not offered in the step's request, the call is strictly refused before reaching any handler. Absent, the turn is unchanged and tools stay on. A host that already knows the model cannot call tools passes the flag. `manvi run` does not turn it on by itself.

`MANVI_LLM_LOCAL_KEEP_ALIVE`, when set to a non-empty value, is sent as `keep_alive` on a local OpenAI-compatible request whose own keep-alive is empty. An empty value omits the field. Anthropic requests never send it. There is no configuration flag for it; a host sets the variable only for an Ollama turn.

`MANVI_EXP_LOCAL_CONSTRAINED_TOOLS`, when set to `1`, `true`, `yes` or `on` (case-insensitive), turns on a default-off experiment: constrained local tool decoding, on `llama.cpp` in text-prompt tool mode only. Switched on, a discovered `llama.cpp` server is sent every tool-enabled turn in text-prompt tool mode (tools rendered into the prompt and tool history lowered to `<tool_call>`/`<tool_response>` text), so the grammar can apply even to a model that also supports native tools. There the local adapter compiles the offered tools into a CRANE-style GBNF `grammar` that leaves `<think>...</think>` reasoning unconstrained and holds `<tool_call>` blocks to the offered names and argument schemas; it is sent only when the tools are rendered into the prompt, because `llama-server` refuses a grammar alongside a `tools` array; a text-prompt tool step never sends `response_format` either (the omission is reported in `Decoding.response_format_omitted`), so the two are never serialized together. When the server rejects the grammar (an HTTP 400 or 422 whose body names the grammar, never a context-length error), the request is retried once without it and the drop is reported in `Decoding.constrained_tools_skipped`. Tool schemas that combine `anyOf` with `oneOf`, or either with a constraining sibling keyword, are not compiled. Every other switched-on request with tools goes out unconstrained, as before, and says why once per adapter (`Decoding.constrained_tools_skipped`, shown as a degraded notice): a model sent native tools, `vLLM` (refused until it is ported to `structured_outputs`, given a plain-answer branch and tested live), `ollama`, `lm-studio`, an unidentified runtime, or tool schemas that cannot be compiled (unsupported keywords, complexity caps). `NoToolCalls` requests and turns with no offered tools are untouched and report nothing. Any other value, or unset, leaves requests unchanged. See `docs/research/local-model-constrained-tools.md`.

### Pre-Check Exit Codes (`manvi check`)

`manvi check` reports its decision as a status, so that `manvi check "$f" && commit`
does not treat every block as a pass:

| Exit Code | Meaning | Interpretation |
|---|---|---|
| `0` | **Not blocked** | The write would be allowed. |
| `6` | **Soft block** | Blocked by a rule a grant can clear. The `manvi allow` line that clears it is printed. |
| `7` | **Hard block** | Blocked by a hard rule, which no grant clears by any authority. Do not retry after issuing an override. |
| `1` | **Failure** | The command itself failed. |

These are pinned to the dispatch by `manvi/internal/contract`; a code added in one
place and not the other fails the suite.

### Tool Exit Codes (`manvi tool`)

`manvi tool NAME [--json ARGS]` has two statuses. The same text is in `manvi --help`.

| Exit Code | Meaning | Interpretation |
|---|---|---|
| `0` | **Answered** | The tool ran and its answer is on stdout. A grant that let it through is noted on stderr, not stdout. |
| `1` | **Anything else** | Anything that is not an answer: no `NAME`; an unknown tool; any argument other than one `--json VALUE` or `--json=VALUE` (a misspelt `--jsno`, a bare `--json` or a stray word is refused with the usage, and the tool does not run); a `--json` value that is not valid JSON, not valid UTF-8 or not a JSON object (the error quotes at most its first 200 bytes); a tool that refused (a policy block included) or failed, with its text on stdout; a tool surface that could not be built; or an answer that could not be written. |

No status above 1 is returned, and nothing in the status separates a refusal
from a failure: read stderr and the tool's own text. This differs from
`dev tool call` (DevCouncil), which exits 0 answered, 1 refused, 2 malformed and
3 could not run here. It also differs from `waylode-mcp call` (Waylode's
shell face for its MCP tools; contract in the `waylode-insights` skill):

- **Arguments.** `waylode-mcp call TOOL` takes `key=value` pairs typed by the tool's schema, or `--json '<object>'`, `--json -` (stdin) or `--json @file`, and needs `--write` for a tool that is not read-only. `manvi tool` takes only `--json VALUE` or `--json=VALUE`: no `key=value`, no `-`, no `@file` and no `--write` (the policy gate governs writes).
- **Exits.** `waylode-mcp call` exits 0 answered, 1 tool error, 2 bad command line, 3 answer incomplete, 4 timed out. `manvi tool` has no 2, 3 or 4.

---

## Configuration & Flag Catalogue

Every setting in MANVI can be configured via environment variables (`MANVI_<KEY>`), `.devcouncil/config.yaml`, or runtime flags.

### Mutability Scopes

Every setting has an explicit **mutability scope**:
- **`human`**: May be updated at runtime by a person via `manvi flags set KEY VALUE` or `/flags set KEY VALUE` in the interactive TUI.
- **`startup`**: Frozen once boot completes and the flag registry is sealed. Four flags are `startup`-only: `harness.init.enabled`, `mcp.config`, `policy.hard_rules.enabled`, and `log.model_visible_assert`. The last two are also safety-critical, so nothing can move them mid-turn.

Safety-critical and `startup` are separate properties. Most safety flags — `harness.posture`, both gate modes, the grant ceilings, `verify.rigor.enabled` — are `human`: movable at runtime, but only on human authority, never by an agent. `manvi flags --all` marks safety flags with `!` and prints each flag's mutability in the last column; that output, not this table, is the live answer.

> [!IMPORTANT]
> The model/agent execution plane has **no access** to the flag registry. An agent cannot alter its own gates.

> [!NOTE]
> `startup` bounds *when* a value may move, not *who* may supply it. Every flag, `startup` ones included, can be set before boot from `MANVI_<KEY>` or from `.devcouncil/config.yaml`, except the operator-scope keys below — which the managed `.gitignore` rules deliberately keep committable (`.devcouncil/*` followed by `!.devcouncil/config.yaml`), so it arrives with a `git clone`. Settings resolve lowest-first: catalogue default, then `.devcouncil/config.yaml`, then `MANVI_<KEY>`. Run `manvi flags` to see which layer supplied each value in force. The `llm.tier.*` keys, `harness.spec`, and the endpoint and provider keys (`llm.xai.base_url`, `llm.gemini.base_url`, `llm.local.base_url`, `llm.provider.default`) are the exception: they are refused in `.devcouncil/config.yaml`. Tier and endpoint keys are read from the user config instead — see [Tier profile](#tier-profile).

### Full Flag Catalogue

## Operator-scope settings

Seven values are read from the process environment and from nowhere else. All seven are
deliberately absent from the settings table below, because settings load from
`.devcouncil/config.yaml` — a file inside the repository, protected by a rung
that a relaxed posture switches off. A value the agent can write into the
repository is not a value that can authorise anything.

| Variable | Effect |
|---|---|
| `MANVI_VERIFY_COMMAND` | The command the end-of-turn check runs over a mutating turn's changes. Unset means the built-in path-scoped gates run alone, and no test runs. Either way, when the code index is available the check also *selects* the tests the changed files reach and reports them as "selected, not run" (up to 20 names plus the total, with the index generation and whether it is stale); if the index cannot answer, the report says the selection did not run. Selection never executes a test and never changes the verdict. |
| `MANVI_FETCH_HOSTS` | Comma- or space-separated hosts `devcouncil_fetch_url` may reach. **Unset means no outbound network access, and the tool is not offered at all.** |
| `MANVI_BUDGET_DAILY_USD` | Shared UTC-daily spend cap in dollars (`25`, `49.50`) across all hosted providers (`anthropic`, `gemini`, `xai`). Unset means no daily cap. A value that is set but unusable stops hosted providers from starting. |
| `MANVI_BUDGET_RUN_USD` | Per-run (process) spend cap in dollars (`5`, `12.50`) across all hosted providers (`anthropic`, `gemini`, `xai`). Unset means no per-run cap. A value that is set but unusable stops hosted providers from starting. |
| `MANVI_BUDGET_LEDGER` | Absolute path of the shared multi-provider spend ledger. Takes precedence over `MANVI_ANTHROPIC_BUDGET_LEDGER`. Unset means `<user config dir>/manvi/budget/anthropic.json`. The ledger is per machine: attempts whose process has exited are reclaimed by pid. |
| `MANVI_ANTHROPIC_BUDGET_USD` | Backward-compatible alias for an account-wide cumulative lifetime spend cap in dollars (`200`, `49.50`) across all hosted providers (`anthropic`, `gemini`, `xai`). Unset means no lifetime cap. A value that is set but unusable stops hosted providers from starting. |
| `MANVI_ANTHROPIC_BUDGET_LEDGER` | Backward-compatible alias for `MANVI_BUDGET_LEDGER` when `MANVI_BUDGET_LEDGER` is unset. Must be an absolute path. |
| `MANVI_HOST_BUDGET_RPC` | `1`, `true` or `yes` lets `manvi serve --posture host` route hosted-provider budget checks (reserve, transport result, settle, retain) over the host RPC channel to the embedding host instead of the local file-backed ledger. The `hello` result reports whether this build supports it as `budget_rpc`. Unset or any other value keeps the standalone ledger. |

```bash
MANVI_VERIFY_COMMAND="go test ./..." \
MANVI_FETCH_HOSTS="go.dev,pkg.go.dev" \
  manvi run -p "update the retry helper for the new API"
```

## Other environment variables the process reads

Beyond `MANVI_<KEY>` for every setting and the operator-scope values above, the
binary reads the names below. They are not settings: none is in the flag
catalogue, `manvi flags set` cannot change them, and each is read directly from the
environment. `manvi/internal/contract` (`TestEveryEnvironmentVariableTheHarnessReadsIsDocumented`)
parses the production source for every name the code reads and fails when one is
missing from this section, so a new read cannot land undocumented. It also reports
how many reads it could not resolve to a literal name, and refuses a new one unless
it is listed with the reason.

**Credentials.** For each provider the first variable listed that is set and not blank
wins; a variable that is set but blank is skipped, not treated as a credential. A value
held in the harness's credential store ahead of the environment outranks all of them.

| Variable | Provider | Notes |
|---|---|---|
| `ANTHROPIC_API_KEY` | `anthropic` | On macOS, when no Anthropic key is in the environment and `~/.anthropic-accounts` exists, manvi reads the key `manvi account` (or the standalone `anthropic-account`, the same code) keeps in the Keychain (`anthropic-api-key-<name>`) for the account `manvi account exec` would choose from the working directory: `ANTHROPIC_ACCOUNT`, then a `.anthropic-account` marker, then the registry's first line; the second listed account is the fallback organisation. The workspace is that account's registry line, never `ANTHROPIC_WORKSPACE_ID`. The key is not sent when `ANTHROPIC_BASE_URL` is set, and a read that takes over 10 s (a locked Keychain) fails. `providers` and `doctor` check the item's presence without reading it. A key in the environment always wins. `MANVI_KEYCHAIN=off` turns the Keychain read off. |
| `XAI_API_KEY`, `GROK_API_KEY` | `xai` | In that order. |
| `GEMINI_API_KEY`, `GOOGLE_API_KEY` | `gemini` | In that order. A Google Cloud console API key; the same `x-goog-api-key` header either way. |
| `LOCAL_API_KEY`, `OPENAI_API_KEY` | `local` | Optional: a local server that checks no key needs none. `OPENAI_API_KEY` is honoured only for a base URL on this machine, so a key set for another vendor's service is never sent to an arbitrary host. |
| `AWS_BEARER_TOKEN_BEDROCK`, `AWS_ACCESS_KEY_ID` + `AWS_SECRET_ACCESS_KEY` (+ `AWS_SESSION_TOKEN`), `AWS_PROFILE` | `bedrock` | Optional, for Amazon Bedrock Runtime (`manvi use bedrock`). A bearer token, or SigV4 access keys, or a named profile. Keys in the environment win over `AWS_PROFILE`. A profile is read from `~/.aws/config` and `~/.aws/credentials` (or `AWS_CONFIG_FILE` / `AWS_SHARED_CREDENTIALS_FILE`): static keys, or an IAM Identity Center (SSO) profile, whose role keys Manvi gets from the AWS CLI (`aws configure export-credentials --profile NAME --format process`, so AWS CLI v2 must be on `PATH`) and gets again before they expire. Manvi runs it outside the project with a short list of variables, so if mise or asdf provides `aws`, set a global version of the AWS CLI: a project's version file, or a variable such as `MISE_AWS_CLI_VERSION`, does not apply. The proxy variables reach it, and so do `AWS_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`, `SSL_CERT_FILE` and `SSL_CERT_DIR`, with a relative path read from the folder Manvi was started in. The CLI renews the hourly access token from the cached refresh token, so keys keep coming for as long as the Identity Center session lasts (its user interactive session duration: 8 hours by default, up to 90 days), not only for the hour after `aws sso login`. Assume-role (`role_arn`), `credential_process` and web-identity profiles are refused by name; export their keys with `aws configure export-credentials --profile NAME --format env`. `manvi providers` reports Bedrock ready on a profile only when it can yield keys, without running the CLI or a network call: static keys, or the CLI installed and a cached token that is live or renewable. Whether the session behind a renewable token is still open is found out on the first request. The region comes from `llm.bedrock.region`, else `AWS_REGION`, else `AWS_DEFAULT_REGION`. Bedrock requests do not pass the transport admission gate, so with a spend cap or the host budget active they are refused rather than run outside the ledger. |
| `MANVI_LABS_SESSION_TOKEN` | `labs-vm` | Required relay-signed session token forwarded as `X-Waylode-Labs-Token` over the local Waylode sandboxed Labs VM Bedrock proxy Unix domain socket. Every metered `labs-vm` request fails closed before dialing the socket when it is unset, empty or whitespace. The socket's group permissions still gate access as well. |
| `GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN` | none | Never sent anywhere by the harness. They are read so the output scrubber of the quick-action commands can redact their values from what a command prints. |

**Logging.** Read by `manvi serve` and `manvi logs`; see [Logs](#logs).

| Variable | Effect |
|---|---|
| `MANVI_LOG_DIR` | Absolute directory for the log. A relative value is refused (it could land inside a repository) and file logging stays off, with one line on stderr saying so. |
| `MANVI_FILE_LOG` | `0`, `false`, `off` or `no` turns the file log off. |
| `MANVI_LOG_LEVEL` | `debug`, `info` (default), `warn` or `error`: the file log's threshold. |

**Endpoints.**

| Variable | Effect |
|---|---|
| `ANTHROPIC_BASE_URL` | Host root for the `anthropic` provider (`https://api.anthropic.com`, or a gateway's root), read the way the vendor SDK and Claude Code read it: requests go to `<root>/v1/messages`. A value that already ends in `/v1`, with or without a trailing slash, is accepted and that segment dropped, so `https://api.anthropic.com/v1` still works. Unset means Anthropic's own endpoint. The other providers' base URLs are settings (`llm.xai.base_url`, `llm.gemini.base_url`, `llm.local.base_url`), not variables of this kind. |
| `ANTHROPIC_WORKSPACE_ID` | Workspace an `anthropic` API key that is not scoped to one acts in (`wrkspc_...`), sent as the `anthropic-workspace-id` header. Unset or blank sends no header. A value that is not letters, digits, `_` and `-`, or is too long, refuses to build the provider, naming the variable, and `manvi providers` reports the key as misconfigured. |
| `ANTHROPIC_API_KEY_FALLBACK` | A second `anthropic` key, from a different Console organisation. Credit belongs to an organisation and cannot be pooled, so this is how a second funded organisation is used. When the primary key's request is refused with a 400 `invalid_request_error` saying the credit balance is too low, that same request is sent once on this key, and every later request in the process goes straight to it. Nothing else fails over: not a rate limit (429), a spend limit you set (also a 400, with a different message), a 402, a 404 workspace or a 5xx, and never an error that arrives inside a stream the API already accepted, so no tool call or partial response is ever replayed. `manvi run` and `manvi probe` print a line naming the variable when the switch happens; the TUI and `manvi serve` do not surface it yet. `manvi providers` and `manvi doctor` report the key's source and length beneath the `anthropic` row, never its value. Unset means no failover. |
| `ANTHROPIC_WORKSPACE_ID_FALLBACK` | Workspace the fallback key acts in, under the same rules as `ANTHROPIC_WORKSPACE_ID`. It is the fallback's own: the primary's workspace belongs to the primary's organisation and is a 404 `Workspace not found` under any other key. Set without `ANTHROPIC_API_KEY_FALLBACK`, it is reported as misconfigured. |
| `MANVI_SERVE_MODULES` | List of absolute paths to external module declarations for `manvi serve`, separated as `PATH` is (added to every `--module`). Each declaration is JSON: `name`, `namespace`, `socket`, and optionally `command`, `args`, `env`, `env_passthrough`, `cwd` and `timeout_seconds`. `manvi serve` connects to the Unix socket, starting `command` first when nothing listens there, and forwards the module's `<namespace>.*` operations to it. A declaration is refused, before anything is started or contacted, until its SHA-256 fingerprint (named in the refusal) is in the MCP authorization list; the fingerprint covers every field, but not the contents of the program. The program gets a small base environment plus what the declaration names, never the whole environment. `env` may not set names that begin with `MANVI_EXTERNAL_MODULE_`, which the fingerprint uses. The other end must run as the same user, so modules are available on Linux and macOS only. Namespaces of built-in operations are refused. A lost connection is not opened again until `manvi serve` restarts. |
| `MANVI_MEMGUARD_SOCKET` | Absolute Unix domain socket path of a local `memguard` memory-pressure daemon for `manvi serve` (the `--memguard-socket` flag overrides it). Unset, and no flag, means no client is started and nothing changes. When set, `manvi serve` connects in the background with bounded reconnects; while connected, new managed runs are refused with retryable `E_BUSY` under warning or critical memory pressure or hot swap, active managed process groups are registered with the daemon, and a `pre_terminate` notice cancels that run with the reason recorded. Disconnected or unreachable, memguard does not gate admission. The same gate also answers `work.runs.managed.continue` follow-up claims, `work.mavi.start` and `work.mavi.send` with retryable `E_BUSY`; a queued follow-up that pressure holds back stays queued (the queue is not paused) and is sent by itself once pressure clears, asked again every 5 s within the run's idle budget. This gate runs beside the host resource steward's own (a severe tier refuses new launches with retryable `E_BUSY`; see `MANVI_HOST_RESOURCE_*` below), not instead of it. A relative path is refused at startup. |
| `MANVI_LABS_PROXY_SOCKET` | Absolute local Unix domain socket path for the `labs-vm` metered Bedrock proxy (`waylode-bedrock-proxy`). Unset defaults to `/run/waylode-bedrock-proxy/proxy.sock`. Network URLs, relative paths, and non-socket paths are refused so `labs-vm` only runs inside a sandboxed Waylode Labs VM. |
| `MANVI_HOST_RESOURCE_STATE_FILE` | Absolute path of the host snapshot a local `memguard` publishes for `manvi serve`'s host resource steward (`--host-resource-state-file` overrides it). Unset means memguard's default, `~/Library/Caches/memguard/state.json` on macOS and `$XDG_CACHE_HOME/memguard/state.json` (else `~/.cache/memguard/state.json`) on Linux. A snapshot is used in place of sampling the kernel only when the file, opened without following a symlink, is a regular file owned by this user and writable by no one else, and its `sampled_at_unix_ms` is not in the future and no older than the maximum age; a snapshot already fed to the steward is not fed again, and disk space is always the steward's own reading of its disk path. Anything else falls back to sampling the kernel. A relative path is refused at startup. Not read on platforms without host sensors. |
| `MANVI_HOST_RESOURCE_DISK_PATH` | Path whose volume the steward measures for free disk space (`--host-resource-disk-path`). Unset means the serve process's working directory. |
| `MANVI_HOST_RESOURCE_POLL_INTERVAL` | How often the steward samples, as a positive Go duration (`--host-resource-poll-interval`). Default `5s`. |
| `MANVI_HOST_RESOURCE_STATE_MAX_AGE` | Oldest a published snapshot may be and still be used, as a positive Go duration (`--host-resource-state-max-age`). Default `10s`. |
| `MANVI_HOST_RESOURCE_ENTER_SAMPLES`, `MANVI_HOST_RESOURCE_EXIT_SAMPLES` | Consecutive samples needed to enter a worse tier and to leave it (`--host-resource-enter-samples`, `--host-resource-exit-samples`). The defaults, 3 and 5, are also the floor: a lower value is refused at startup, so an operator can only make the steward slower to change tier. |
| `MANVI_HOST_RESOURCE_PRESSURE_ELEVATED`, `MANVI_HOST_RESOURCE_PRESSURE_SEVERE`, `MANVI_HOST_RESOURCE_LOAD1_PER_CPU_ELEVATED`, `MANVI_HOST_RESOURCE_MEM_AVAIL_ELEVATED_MIB`, `MANVI_HOST_RESOURCE_MEM_AVAIL_SEVERE_MIB`, `MANVI_HOST_RESOURCE_SWAP_USED_ELEVATED_MIB`, `MANVI_HOST_RESOURCE_DISK_FREE_ELEVATED_GIB`, `MANVI_HOST_RESOURCE_DISK_FREE_SEVERE_GIB` | The steward's tier thresholds, each with a matching `--host-resource-*` flag (the flag wins): macOS memory pressure level (defaults 2 elevated, 4 severe), 1-minute load per CPU (3.0, elevated only), available memory in MiB (2048 / 1024), swap used in MiB (2048, elevated only) and free disk in GiB (10 / 2). Each must be a positive number, and a severe threshold may not be milder than its elevated one; an invalid value is refused at startup, naming the variable or flag. |
| `MANVI_PR_REVIEW_PROVIDER` | Where `manvi serve`'s `work.review.pr` sends a pull request for review: `bedrock` (Amazon Bedrock under your AWS credentials), `anthropic` (the Anthropic API under your own key, resolved as for `manvi use anthropic`), or `local` (the configured local model server, accepted only when `llm.local.base_url`'s host is `localhost`, an address in `127.0.0.0/8`, or `::1`). Blank or unset falls back to `MANVI_LLM_PROVIDER_DEFAULT`, and to `bedrock` when that is blank too; the settings file's `llm.default_provider` (`manvi use`) is never consulted. Any other value, from either variable, is refused with `E_BAD_REQUEST`. What leaves the machine for `anthropic`: the diff, DevMap context and commit messages, after DevCouncil redaction and the credentials scrubber. The review's `max_spend_nano_usd` envelope is enforced inside any process-wide or host-negotiated budget, never in place of it. A local model publishes no prices: its review is bounded by the model's context window instead, refused when the window is unknown, and reported with `budget.unpriced: true` and no `review_nano_usd`. The result's `provider` names the provider and its endpoint class (`aws_bedrock`, `anthropic_api`, `loopback`). Every review whose endpoint class is not `loopback` (Bedrock included) is refused with `E_BAD_REQUEST` unless the request carries `egress_consent: {"approved": true}`; a `provider` inside it, when given, must equal the endpoint class exactly. A `budget_envelope.envelope_token` is spend authority, not egress consent: it is verified whenever it is sent, but never authorizes egress on its own. A non-`loopback` review also requires the `dcredact` binary (see `MANVI_REDACT_BINARY`) and is refused when none is found, unless `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION` is set. |
| `MANVI_PR_REVIEW_ALLOW_EGRESS` | Read by `manvi review` when `--allow-egress` is not given. It names the endpoint class the redacted diff, DevMap context and tool results may be sent to: `aws_bedrock` or `anthropic_api`. It is sent as `work.review.pr`'s `egress_consent` and must be exactly the class the configured provider's requests go to, or the review is refused. A bare `1` or `true` names no class and is refused. Unset, a review sent anywhere but a `loopback` provider is refused before any request leaves the machine. |
| `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION` | Read once at `manvi serve` startup. `1`, `true` or `yes` (case-insensitive) lets a non-`loopback` `work.review.pr` fall back to DevCouncil's narrower built-in pattern scrubber when no `dcredact` binary is available, instead of refusing the review; any other value, or unset, keeps the default of refusing. This is a weakened state: `manvi serve` prints a `WEAKENED` notice at startup, and each review run under the fallback reports `redaction: "builtin"` in its result and in the signed `attestation`, so a host can refuse it. A `dcredact` binary that is found is always used, whatever this variable says. |
| `MANVI_EXP_AFFECTED_TESTS_GATE` | Retired (`drop` verdict). Previously an off-by-default experimental flag for the `affected-tests-gate` study; retired from production code after the round-2 fail-closed replay on 5 unseen repositories refuted the 2% false-alarm threshold (26% `tests_prototype`, 22% `fix_prototype`). See [`docs/research/affected-tests-gate.md`](research/affected-tests-gate.md) and [`docs/research/2027-01-01-affected-tests-gate-round2-results.md`](research/2027-01-01-affected-tests-gate-round2-results.md). |
| `MANVI_EXP_REVIEW_DEPENDENT_CODE` | Experimental and off by default; only `1` turns it on. Every reviewer's prompt then carries up to 12 KB of source from outside the shown diff that DevMap says depends on the change, including files the pull request does not touch. Off, reviewers are given only the names of the callers DevMap's diff check reported, and look code up themselves. A first test found no more defects with it: see [`docs/research/review-dependent-code.md`](research/review-dependent-code.md). |
| `MANVI_PR_REVIEW_SIGNING_KEY_FILE` | Absolute path to a mode-restricted (`0600` on Unix, owner-only DACL on Windows) JSON Ed25519 signing key file (`{"key_id":"...","private_key":"<base64>"}`) used by `manvi serve` to sign `work.review.pr` `dc.ReviewRecord` and `PRReviewAttestation` payloads. Unset falls back to an ephemeral key (`manvi-pr-review-ephemeral`). A relative path, loose permissions, invalid key, or reserved `manvi-pr-review-ephemeral` key ID is refused fail-closed at startup. Manvi withholds this variable from child processes across all subcommands, and `manvi serve` and `manvi review` also remove it from their own environment once read. |
| `MANVI_REVIEW_PROGRESS_FILE` | Absolute path of a file outside the checkout that `manvi review` appends its progress to, one JSON object per line: `{"schema":"manvi.review_progress/v1","phase":"reviewing","reviewers_done":1,"reviewers_total":2,"findings":3}`. `phase` is one of `scope`, `gate`, `triage`, `context`, `reviewing`, `placing` or `signing`; a phase the review does not run is not written. `reviewers_done` counts reviewers that finished, including ones that failed, so it is not a result. The file is created (mode `0600`) if it is missing. A relative path, one inside the checkout, a symlink or anything but a regular file is not used: the review prints one note and runs without it, and a failed write is ignored. Unset, nothing is written. A Manvi older than this variable refuses to start while it is set, so a host that supports several versions sets it only when `manvi review --help` lists it. |

**Binaries.** When set, each takes a path, which needs a separator; a relative one is
taken from the folder manvi was started in. A bare name is refused, and `off` (also
`none`, `disabled`, `false` or `0`) turns the program off. `MANVI_WAYLODE_WORKTREE_BINARY`
and `MANVI_DEVCOUNCIL_BINARY` are the exceptions: they take a full path or a bare name,
which is looked up on `PATH` outside the repository, and a relative path is refused.
`DC_COMPAT_BINARY` does not follow these rules. A named path is used as it is, except that inside a checkout
under review a `dcverify` is not used for its pull request check, nor a `dcgrep` or
`dcredact` to review it.
A `dcstore`, `devmap`, `dcverify` or `dcgrep` nobody named is not run for a repository
that holds it, in its own tree or in another of its worktrees. A release build started
in the home folder itself treats everything below it as writable by the agent, and so
rejects components in `~/.local/bin`. Unset, a release-stamped binary looks next to its own executable, then on `PATH`; a
manvi installed by `scripts/install.sh` (one running from
`<DEVCOUNCIL_HOME>/releases/<id>/bin`) looks first in the active release,
`<DEVCOUNCIL_HOME>/current/bin`, so an older release's manvi runs the active release's
tools; a manvi installed anywhere else never consults that directory. A
developer build looks on `PATH`, then in a cargo build tree above its own executable
(`crates/target`). The working directory is never searched, because the agent can write
there and these programs run outside the gate. Otherwise the program is reported missing by its bare name.

| Variable | Program | Used by |
|---|---|---|
| `MANVI_MAP_BINARY` | `devmap` | code graph, neighbour rule, `manvi map` |
| `MANVI_STORE_BINARY` | `dcstore` | task and lease store, workbench store |
| `MANVI_VERIFY_BINARY` | `dcverify` | the end-of-turn check, `manvi serve` verification, `manvi doctor` |
| `MANVI_GREP_BINARY` | `dcgrep` | repository search |
| `MANVI_REDACT_BINARY` | `dcredact` | egress redaction for `work.review.pr` in `manvi serve`; a binary inside the reviewed checkout is refused. When none is found, a review sent to a `loopback` provider runs DevCouncil's built-in patterns alone, and a review sent anywhere else is refused unless `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION` is set (the review result's and the signed attestation's `redaction` field says which layer ran). Task verification and automatic task suggestions in `manvi serve` use it too: a model that is not on loopback is sent nothing without it, whatever `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION` says, and the verification or suggestion says so. Redaction, pull request review included, also checks text behind JSON escapes. A `dcredact` found by searching is not run from the repository being verified or, for suggestions, from the project Manvi was started in. A pattern search does not find everything. |
| `MANVI_WAYLODE_WORKTREE_BINARY` | `waylode-worktree` | the `devcouncil_pr_*` tools and the `pr.*` serve operations (`waylode-worktree pr ... --json`); the resolved path must be absolute, so a relative value or `PATH` entry is refused rather than run from the repository |
| `MANVI_WAYLODE_PR_ACTIVE` | unset | set by Manvi, not the operator: each `waylode-worktree pr` child is started with it naming the call (`pr sync`). A Manvi that inherits it refuses to run `waylode-worktree pr` again, with an error saying the `waylode-worktree` on `PATH` routes `pr` back to Manvi, rather than looping |
| `MANVI_CLAUDE_BINARY` | `claude` | managed Claude coding-agent runs in `manvi serve`; must be the CLI (native, or a node/bun/deno launcher), not a shell wrapper. Unset, the first launchable `claude` on `PATH` is used, then the highest version under `$XDG_DATA_HOME/claude/versions` or `~/.local/share/claude/versions`; a wrapper is skipped. A release build takes a candidate only from outside the project root and working directory, like every other tool binary |
| `MANVI_AGY_BINARY` | `agy` | managed Antigravity (`agy acp`, Agent Client Protocol over stdio) coding-agent runs in `manvi serve`; must be the CLI itself (native image or a node/bun/deno launcher), not a shell wrapper. Unset, a launchable `agy` on `PATH` or in a native install directory (`~/.local/bin`, `~/.antigravity/antigravity/bin`) is used; a wrapper is skipped |
| `MANVI_WAYLODE_MCP_BINARY` | `waylode-mcp` | managed runs in `manvi serve`: when it (or, when unset, `MANVI_GITPULSE_MCP_BINARY` / `gitpulse-mcp`) resolves to an absolute path of an executable file, every managed `codex`, `agy`, and `claude` session is given it as an MCP server named `waylode`, with no arguments, in every mode except `inspect`, which gets only the read-only `devmap` server (owner decision, 2026-11-19). When `devmap` is also attached, Manvi passes `WAYLODE_MCP_NO_DEVMAP=1` to `waylode` so `devmap_*` tools are never registered twice. Unresolved, no MCP server is passed and nothing is reported. This widens what a managed session can reach: Manvi passes the server and does not filter its tools, and Waylode's MCP surface includes task-board and worktree write tools, terminal spawn and send, agent messaging and `browser_open` as well as reads. Whether the agent asks for permission before an MCP tool call depends on the agent's own mode and is not verified here (`bypass` asks for nothing). To opt out, point this variable at a path that is not an executable file (setting `MANVI_WAYLODE_MCP_BINARY` blocks fallback to `MANVI_GITPULSE_MCP_BINARY` / `gitpulse-mcp`). A managed `claude` session is started with `--strict-mcp-config`, so the operator's own user-level and plugin MCP servers do not load there (agy already runs with `--include-default-customizations=false`) |
| `MANVI_GITPULSE_MCP_BINARY` | `gitpulse-mcp` | legacy fallback for `MANVI_WAYLODE_MCP_BINARY` in `manvi serve`: consulted only when `MANVI_WAYLODE_MCP_BINARY` is unset and `waylode-mcp` is absent (or when `MANVI_GITPULSE_MCP_BINARY` itself is set while `MANVI_WAYLODE_MCP_BINARY` is unset, including to a non-executable path to opt out); still registers the MCP server as `waylode` |
| `MANVI_DEVMAP_MCP_BINARY` | `MANVI_MAP_BINARY`, then `devmap` | managed runs in `manvi serve`: when it (or, if it is empty, `MANVI_MAP_BINARY` / `devmap`) resolves to an absolute path of an executable file, every managed `codex`, `agy`, and `claude` session is given `<that path> mcp` as an MCP server named `devmap`, in every mode, `inspect` included. DevMap's MCP tools read the code graph; they do not write the repository. To opt out of the server alone, point this variable at a path that is not an executable file: `MANVI_MAP_BINARY` is also the devmap Manvi itself navigates with, so unset or break that one only if you mean to |
| `MANVI_DEVCOUNCIL_MCP_BINARY` | `devcouncil` | managed runs in `manvi serve`: when it (or, when unset, `devcouncil` on `PATH`) resolves to an absolute executable file, every non-`inspect` managed `codex`, `agy`, and `claude` session is given `<that path> mcp` as an MCP server named `devcouncil` with `DEVCOUNCIL_PROJECT_ROOT` set to the session checkout root. Point at a non-executable path to opt out. |
| `MANVI_CODEX_BINARY` | `codex` | managed Codex coding-agent runs in `manvi serve`; should be the native executable, not a wrapper or node launcher (not enforced) |
| `MANVI_DEVCOUNCIL_BINARY` | DevCouncil inspect CLI | `devcouncil_dev_inspect`: explicit binary override. Unset, `devcouncil_dev_inspect` resolves Go `devcouncil` on `PATH` (never bare `dev`) after verifying `--json --version`, and runs `doctor --json` / `tool call` / `doctor --json --mcp`. |
| `DC_COMPAT_BINARY` | unset | `manvi doctor`'s companion compatibility check: a DevCouncil `dc-compat` consulted in addition to the built-in verifier. Never looked up on `PATH`; one that cannot be run or gives no usable answer refuses the companion. |

| Variable | Effect |
|---|---|
| `DEVCOUNCIL_HOME` | Root of the managed install `scripts/install.sh` writes (`<root>/releases/<id>/bin`, with `<root>/current` pointing at the active release). Must be an absolute path; unset or relative means `~/.devcouncil`. Read by the binary lookup above only to recognise a managed install and find its active `current/bin`. |

**Sub-agent worktrees, skills, and MCP scoping.**

| Variable | Effect |
|---|---|
| `DEVCOUNCIL_PROJECT_ROOT` | Set by `manvi serve` on the attached `devcouncil` MCP server for managed runs so `devcouncil mcp` scopes tools to the managed session's checkout root. |
| `MANVI_WORKTREE_LAYOUT` | Set to `waylode` to provision sub-agent `workspace: "worktree"` lanes as named branches (`manvi/<slug>-...`) under `<repo>/.gitpulse/worktrees/` so Waylode collision radar and landing see them (also auto-enabled when `<repo>/.gitpulse/worktrees/` exists and `BaseDir` is unset). |
| `MANVI_SKILL_DIRS` | Optional path-list (`os.PathListSeparator`) of external user/plugin skill directories scanned after repository `.agents/skills` and `.claude/skills`. Supports `user` or `auto` to include standard user/plugin skill roots (`~/.agents/skills`, `~/.claude/skills`, `~/.gemini/config/skills`, and installed plugin `skills/` directories). |
| `MANVI_USER_SKILLS` | Set to `1`, `true`, or `yes` to include standard user and plugin skill directories (`DiscoverUserSkillDirs`) after repository `.agents/skills` and `.claude/skills`. Unset keeps skill discovery strictly repository-scoped. |

**Update check.** `manvi --version --check` is the only thing that asks the network about Manvi's own releases.

| Variable | Effect |
|---|---|
| `MANVI_UPDATE_API_URL` | Root of the GitHub-compatible releases API that `manvi --version --check` queries (`<root>/repos/bharathvbcr/Manvi/releases`), for a mirror or an air-gapped operator. Unset or blank means `https://api.github.com`. A value that is not an `http(s)` URL fails the check. Read only when `--check` is given. |

**Project root.** `MANVI_PROJECT_ROOT`, then `MANVI_ROOT`, then `DEVCOUNCIL_ROOT`: the
first that is set and not blank after trimming whitespace is the project root, ahead
of the nearest ancestor holding `.devcouncil` or `.git`. A path that does not exist
is still honoured, because naming a root is a deliberate act.

**Verification and coverage.**

| Variable | Effect |
|---|---|
| `MANVI_COVERAGE` | A Go coverprofile or LCOV report for the diff-coverage gate. Unset, every changed file is reported unmeasured and the run says so, rather than reading as covered. `--coverage` is the per-invocation form. |
| `DC_VERIFY_LEAN_KERNEL` | DevCouncil's switch for the Lean kernel check, read here only to size the `dcverify` deadline. `auto` or `require` (any case; the only values `dcverify` accepts, and it fails closed on anything else, `1` and `true` included) raises the default deadline from 30s to the Lean step plus 60s, and at least 240s, so the kernel replay is not cut off. Any other value, or unset, leaves 30s. An explicit timeout always wins. |
| `DC_LEAN_KERNEL_TIMEOUT_MS` | The Lean step in that sum, in milliseconds, clamped to 50..600000. Unset or not a whole number means 180000. Read only when `DC_VERIFY_LEAN_KERNEL` is on. |

**Agent commands: lease shims and forge-route offload.** Read when `devcouncil_exec_command` runs a command the agent wrote (`manvi/devcouncil/exec_tools.go`, `manvi/devcouncil/forge_offload.go`). Neither widens what a command can reach by default.

| Variable | Effect |
|---|---|
| `WAYLODE_LEASE_BIN` | Set by Waylode to its build-lease shim directory (`go`, `cargo` wrappers that take a build slot). It is passed to the command and, when it is an absolute path to an existing directory outside the repository the command runs in, and a single `PATH` entry, that one directory is put first on the command's `PATH` (once; not duplicated if already present). Any other value is passed through as text but adds nothing to `PATH`: a relative or in-repository directory would let a file the agent wrote shadow a real program. When a Mac host build lease is acquired through `MANVI_LEASE_SOCK`/`FORGE_MAC_LEASE_SOCK`, `WAYLODE_LEASE_BIN` and `GITPULSE_LEASE_BIN` are omitted from the child environment and stripped from `PATH`; if the broker is absent (`ENOENT`/`ECONNREFUSED`), Manvi falls back to this shim with a `Degraded` note. `WAYLODE_LEASE_HELD`, `GITPULSE_LEASE_HELD` and `CARGO_SLOT_HELD` are nested-lease markers passed through unchanged. |
| `GITPULSE_LEASE_BIN` | Legacy name for `WAYLODE_LEASE_BIN` during the rename, read only when `WAYLODE_LEASE_BIN` is unset or empty, under the same rules. |
| `MANVI_LEASE_SOCK` | Absolute path (outside the repository root) to the Mac host build-slot lease broker Unix socket (`forge-sched/internal/lease` v1). Checked before `FORGE_MAC_LEASE_SOCK` when `Deps.LeaseBrokerSock` is unset. The socket file must be owned by the current UID or root and its peer UID is verified via `LOCAL_PEERCRED`/`SO_PEERCRED`. Leases are acquired outside workspace containment with a capped 10-minute wait and 64 KiB reply limit. Fails open to the `WAYLODE_LEASE_BIN`/`GITPULSE_LEASE_BIN` shim with a `Degraded` note only when the broker is absent (`ENOENT`/`ECONNREFUSED`); refusals, timeouts, malformed replies, version mismatches, and untrusted sockets return a retryable error without running the command. The lease is renewed while the command runs; if the broker refuses a renewal, or renewals fail for longer than the lease's TTL (60 s), the command is cancelled and the loss is reported. |
| `FORGE_MAC_LEASE_SOCK` | Fallback Mac host lease broker Unix socket path, read when `Deps.LeaseBrokerSock` and `MANVI_LEASE_SOCK` are unset, under the same validation and fail-closed rules as `MANVI_LEASE_SOCK`. Forwarded (alongside `MANVI_LEASE_SOCK`) to `forge-route` when offload is enabled. |
| `MANVI_LEASE_PRIORITY` | Optional scheduling priority override for Mac host lease requests: `land`, `gate`, or `adhoc`. Unset or any other value uses the caller default (`adhoc` for `devcouncil_exec_command`, `gate` for verification commands). |
| `MANVI_FORGE_OFFLOAD` | Opt-in for sending heavy build and test commands (`go test`, `go build ./...`, `cargo test`/`clippy`, `verify.sh`, `ci-local`) to the `forge-route` offload router instead of running them locally. Off unless set to `1`, `true`, `on` or `yes`. An offloaded command runs on the executor `forge-route` chooses, outside this process's containment; only the command gate and redirect checks that precede it apply. When `forge-route` cannot start, or exits 78 (its "run it locally" answer), the command runs locally under containment; a job that could not be submitted, or whose connection or daemon stays lost (exit 255 or 69), has no result: the command ends in an error, and a verification command is `degraded`, not failed. Any other exit is the command's result, and nothing is rerun in either case. The job is submitted with `--detach --heartbeat-ttl 180` and followed with `forge-route attach`, which resumes at the byte it had reached after a dropped connection; a timeout or a cancelled turn runs `forge-route cancel`. `MANVI_VERIFY_COMMAND` is offloaded by the same rules, always with `--priority gate`; run locally, it still takes its Mac lease at `gate` priority. An agent's direct commands are queued with `--priority gate`, the Forge part of a split command with `--priority adhoc`. The tool's `artifacts` patterns are passed as `--artifact` with `--artifact-dir` set to a temporary directory; each file that comes back is then checked against the write gate's hard rules by its own path and copied into the repository, and one that is refused is named in the result. Such a job runs in the foreground, as does every job when `forge-route` is too old for `--detach`. Builds that leave a file (`cargo build`, `go build ./cmd/x`), Python commands and commands that name a path on the Mac stay local. A chain such as `cargo test && codesign x` runs its first part through `forge-route` and the rest locally, but only when that cannot change its result; otherwise all of it runs locally (`hosttelemetry/cmdclassify`). |
| `MANVI_FORGE_ROUTE_BIN` | Absolute path of the `forge-route` binary, read only when `MANVI_FORGE_OFFLOAD` is on. `PATH` is never searched: unset, relative, or inside the repository means no offload. `forge-route` receives the command's sanitized environment plus the non-secret routing names on `forgeRouteEnvAllowlist` (`FORGE_HOST`, `FORGE_ACCOUNT`, `FORGE_SCHED_*`, `FORGE_ROUTE_*`, `FORGE_MAC_LEASE_SOCK`, `MANVI_LEASE_SOCK`, `CLAUDE_CONFIG_DIR`). `FORGE_ROUTE_PRESSURE_STATE` is deprecated and never forwarded; instead Manvi forwards `FORGE_ROUTE_STATE_FILE` pointing to a trusted fresh `hosttelemetry.HostSnapshot` JSON file. |
| `MANVI_FORGE_OFFLOAD_SSH_AGENT` | Second, separate opt-in (`1`, `true`, `on` or `yes`; read only when `MANVI_FORGE_OFFLOAD` is on) that passes `SSH_AUTH_SOCK` to `forge-route` and to nothing else; local commands never see it. With `MANVI_FORGE_OFFLOAD=1` alone, `forge-route`'s environment is unchanged and carries no `SSH_AUTH_SOCK`. The socket must be an absolute path outside the repository, a Unix domain socket owned by the current user; anything else is dropped (and it is never forwarded on Windows). **Security impact:** with this on, the operator-named `forge-route` binary can ask the agent to sign with every key it holds, and if ssh `ForwardAgent` is enabled for the Forge host, agent-authored commands running there can too. Load only the keys you accept that for, and set `ForwardAgent no` for the Forge host. Off by default; turning it on widens what an offloaded command can reach. |
| `MANVI_FORGE_OFFLOAD_TIMEOUT` | Deadline for a command offloaded through `forge-route`, as a Go duration (`45m`, `2h`). Default `45m`, capped at `4h`. It applies only to commands that are actually offloaded; local commands keep the 5-minute limit. A set value that is unparseable or not positive makes the offloaded command fail with an error before anything runs, rather than falling back to the default. An offloaded `MANVI_VERIFY_COMMAND` also gets at most half of the time its caller has left (7m30s of a 15-minute `work.verify` job), so that the other checks can run. |
| `MANVI_FORGE_PRESSURE_ADMIT` | Second, separate opt-in (`1`, `true`, `on` or `yes`; read only when `MANVI_FORGE_OFFLOAD` is on) that lets a healthy Forge admit new managed runs, continuations and Mavi sessions that memguard's warning pressure or hot swap would otherwise refuse with `E_BUSY`. Critical memory pressure is refused either way, and so is the host resource steward's severe tier. Whenever `MANVI_FORGE_OFFLOAD` is on and `MANVI_FORGE_ROUTE_BIN` is validated, with this setting or without it, `manvi serve` runs a background refresher (`forge-route --probe`, 12 s base cadence, 2 s timeout, exponential backoff up to 2 m on SSH failures, stopped on runner `Close`) to keep `FORGE_ROUTE_CACHE_FILE` warm while admission itself remains strictly local-file-only with zero synchronous SSH probes. With `MANVI_FORGE_OFFLOAD=1` alone, admission is exactly what it is without Forge. |
| `MANVI_FORGE_MAX_WAIT_ETA` | Optional positive Go duration (default `5m`) capping `class_eta_sec["heavy"]` in `FORGE_ROUTE_CACHE_FILE` when `MANVI_FORGE_PRESSURE_ADMIT` evaluates whether Forge can absorb new heavy work. With an ETA for `heavy`, the ETA judges the scheduler's own queue and only the tasks waiting for a build lease (`lease_waiting`) are capped at 6. When an older `status.json` omits `class_eta_sec`, that cap of 6 applies to the queue and the lease waiters together. |
| `FORGE_ROUTE_CACHE_FILE` | Path of `forge-route`'s status cache, read by `manvi serve` (steward advice, `serve.state`, the refresher) and by the `devcouncil_runtime_state` tool when `MANVI_FORGE_OFFLOAD` is on, and used for admission only when `MANVI_FORGE_PRESSURE_ADMIT` is on too (and passed to `forge-route` on its allowlist). Default `~/.cache/forge-route/status.json`. The file is trusted only when it is a regular file opened without following a symlink, owned by this user, writable by no one else and at most 1 MiB, with `fetched_at` not in the future, `updated` at most 5 s ahead of this machine's clock (it is stamped on the Forge host), neither older than 30 s, not paused or draining, `updated` and `slots_in_force` present with `slots_in_force["heavy"] > 0`, and `class_eta_sec["heavy"]` within `MANVI_FORGE_MAX_WAIT_ETA` (or queue depth `< 6` for older caches without `class_eta_sec`; see that row); anything else reads as Forge unavailable, which keeps memguard's gate as it is. |
| `FORGE_ROUTE_PROBE_TIMEOUT` | Deadline for one background `forge-route --probe`, which `manvi serve` runs to keep the status cache warm when `MANVI_FORGE_OFFLOAD` is on, as a positive Go duration (`8s`). Default `5s`. A value that is unparseable or not positive is ignored and the default applies. `forge-route` receives it too, on its allowlist. |
| `FORGE_ROUTE_STATE_FILE` | Path to a canonical `hosttelemetry.HostSnapshot` JSON file forwarded to `forge-route` on `forgeRouteEnvAllowlist`. When unset or pointing to an untrusted/stale file and no fresh trusted `memguard` `state.json` is present, Manvi atomically publishes its combined host telemetry snapshot to `~/.cache/manvi/host-state.json` (or `$XDG_CACHE_HOME/manvi/host-state.json`) and sets `FORGE_ROUTE_STATE_FILE` to that file. Replaces the deprecated `FORGE_ROUTE_PRESSURE_STATE` env var. |

**Claude sandbox (isolation tiers).** Read when Manvi launches Claude Code as a coding agent (`codingagent/claude.go`). All of them are opt-in: with none set, Claude is launched exactly as before and reported as uncontained.

| Variable | Effect |
|---|---|
| `MANVI_CLAUDE_SANDBOX` | `1` turns on Claude's own sandbox for the run. Manvi passes generated `--settings`: writes are confined to the worktree, discovered secret paths are denied, `failIfUnavailable` is on and `allowUnsandboxedCommands` is off. Ignored in `bypass` mode, which runs uncontained and is reported as `none`. |
| `MANVI_CLAUDE_HOME` | Absolute home directory used to route Claude seats instead of `$HOME`, for a home on a shared or mounted volume that fails the ownership or write-permission checks. It must pass those same checks; a value that does not is an error, not a fallback. |
| `VOLTA_HOME`, `MISE_DATA_DIR`, `ASDF_DATA_DIR`, `NVM_DIR` | The version managers' own variables, read only to recognise that a coding agent's CLI is one of their shims. A relative value is ignored. |
| `WAYLODE_ISOLATION_POSTURE` | Set by Waylode. `contained` has the same effect as `MANVI_CLAUDE_SANDBOX=1`. `container` tells Manvi it is already running inside an outer container, so the sandbox is reported as `workspaceWrite` without adding settings of its own. |
| `WAYLODE_SANDBOX_OWNER` | Set by Waylode to name an outer sandbox that already contains this process: `oci_container`, `apple_microvm` or `remote_container`. Manvi then reports it rather than adding its own. |
| `WAYLODE_CONTAINER_RUNTIME` | With `WAYLODE_ISOLATION_POSTURE=container`, `apple_container` reports the owner as the Apple microVM; anything else reports an OCI container. |
| `WAYLODE_EGRESS_MODE` | With an outer container, `deny_all` reports network access as off. Manvi does not enforce it; the container does. |
| `WAYLODE_ALLOWED_DOMAINS` | A comma-separated list of domains the generated Claude sandbox settings allow network access to. Read only when the sandbox is turned on as above. |
| `CLAUDE_CONFIG_DIR` | Claude Code's own configuration directory. When it is set explicitly (for the run or in the environment), Manvi reads `settings.json` there only to report whether Claude's sandbox is enabled. It is never written, and the default `~/.claude` is not read. |
| `MANVI_BWRAP_PATH` | Optional absolute path to a trusted `bwrap` (bubblewrap) launcher binary on Linux. Checked before `WAYLODE_BWRAP_PATH` and before fixed non-writable directories (`/usr/bin`, `/bin`, `/usr/local/bin`, `/run/current-system/sw/bin`). Fails closed without falling back if explicitly set to a relative, missing, directory, non-executable, or group/world-writable path. Ambient `PATH` is never consulted. |
| `WAYLODE_BWRAP_PATH` | Fallback operator-configured absolute path to a trusted `bwrap` binary on Linux when `MANVI_BWRAP_PATH` is unset, subject to the same fail-closed validation rules. |
| `MANVI_PASTA_PATH` | Optional absolute path to a trusted `pasta` (passt) launcher binary on Linux for `EgressAllowlist` network namespace isolation. Checked before `WAYLODE_PASTA_PATH` and before fixed non-writable directories (`/usr/bin`, `/bin`, `/usr/local/bin`, `/run/current-system/sw/bin`). Fails closed without falling back if invalid. Ambient `PATH` is never consulted. |
| `WAYLODE_PASTA_PATH` | Fallback operator-configured absolute path to a trusted `pasta` binary on Linux when `MANVI_PASTA_PATH` is unset, subject to the same fail-closed validation rules. |

**Waylode spend breakers.** Read by `manvi/agent` to record priced step spend into Waylode's live spend journal (`spend-live.jsonl`) and enforce fail-closed daily and per-session AI spend circuit breakers (`spend-breakers.json`, `spend-snapshot.json`) before turns and steps.

| Variable | Effect |
|---|---|
| `WAYLODE_TOOL_CONFIG` | Path to Waylode's tool configuration file; its parent directory is used as the Waylode config directory for `spend-breakers.json`, `spend-snapshot.json`, and `spend-live.jsonl` when `Config.SpendConfigDir` is unset. |
| `GITPULSE_TOOL_CONFIG` | Legacy fallback for `WAYLODE_TOOL_CONFIG` when `WAYLODE_TOOL_CONFIG` is unset. |
| `WAYLODE_CONFIG_DIR`, `WAYLODE_STATE_DIR` | Directory of `spend-breakers.json`, and directory of `spend-snapshot.json` and `spend-live.jsonl`. `WAYLODE_TOOL_CONFIG` takes precedence for the first. A relative value trips the spend breaker. |
| `WAYLODE_HOME` | Root used for whichever of those two is unset: `<root>/config` and `<root>/state`. A relative value trips the spend breaker. |
| `WAYLODE_BUDGET_KEY_PATH` | Path to the budget-envelope signing key `manvi serve` verifies host budget envelopes with. When set, envelope enforcement is on and a missing or malformed key is an error; unset, the key is looked up under the user config directory at `waylode/` and enforcement stays off when none is found. |
| `WAYLODE_SESSION_ID` | Session identifier attributed to live spend journal entries and checked against the per-session spend cap when `Config.SessionID` is unset. |
| `MANVI_SESSION_ID` | Fallback session identifier for spend-breaker accounting when `Config.SessionID` and `WAYLODE_SESSION_ID` are unset. |

**Container egress bridge.** Read by `manvi/sandbox` (`container_bridge.go`) only for `--posture container --egress allowlist` on native Linux docker or podman, when the caller names no bridge binary of its own.

| Variable | Effect |
|---|---|
| `MANVI_PROXY_BRIDGE_BINARY` | Canonical absolute path of the static Linux `manvi-proxy-bridge` forwarder that is bind-mounted read-only into the container to carry its loopback traffic to the per-session egress proxy socket. A relative path, a path containing a NUL byte, a path that is not a regular file, or one that leads into the workspace or another directory the agent can write fails closed without falling back to `MANVI_PROXY_BRIDGE_BIN` or sibling binaries. Unset, Manvi checks `MANVI_PROXY_BRIDGE_BIN`, then `manvi-proxy-bridge-linux-<arch>` (or, for the host's own architecture, `manvi-proxy-bridge`) beside its own executable, then an absolute `WAYLODE_BIN_DIR`, and otherwise builds one with `CGO_ENABLED=0 go build` from the manvi module source into the user cache directory (`manvi/proxy-bridge`), which needs `go` on `PATH`. |
| `MANVI_PROXY_BRIDGE_BIN` | Compatibility alias for `MANVI_PROXY_BRIDGE_BINARY`. Used when `MANVI_PROXY_BRIDGE_BINARY` is unset, with the same checks. If both are set and name different files, Manvi refuses and says so. |
| `WAYLODE_BIN_DIR` | Optional absolute directory of a relocated Waylode binary suite searched for `manvi-proxy-bridge-linux-<arch>` (or `manvi-proxy-bridge` for the host architecture) after executable siblings and before on-demand compilation. Relative values are ignored; a bridge found inside the workspace is refused. |
| `MANVI_PROXY_BRIDGE_SHA256` | SHA-256 the bridge binary must have. A malformed value or a mismatch refuses the bridge. Unset, only checksum or SBOM files beside the binary are checked. |

**Review worker.** Read by `manvi-review-worker` (`manvi/cmd/manvi-review-worker`), which claims pull request reviews from a relay. Each but the secret has a flag that overrides it. The worker also reads `MANVI_REDACT_BINARY` and `MANVI_PR_REVIEW_SIGNING_KEY_FILE`, both required, and `MANVI_MAP_BINARY`, `MANVI_VERIFY_BINARY` and `MANVI_GREP_BINARY`. A program named there needs a path, as above. Without one of those three the worker says so on standard error when it starts, and each review says in its summary what it left out.

A finished review is submitted for up to 3 minutes, over at most 8 attempts, while the relay is unreachable or answers `429` or `5xx`; any other `4xx` is not retried. `SIGTERM` or `SIGINT` stops a review that is running but not that submission, so give the process at least that long to exit. A second signal ends it at once.

| Variable | Effect |
|---|---|
| `MANVI_RELAY_URL` | Relay base URL (`--relay-url`). Required. |
| `MANVI_RELAY_WORKER_SECRET` | Shared secret that signs each relay request. Required, and has no flag, so it stays out of the process list. |
| `MANVI_RELAY_CLAIM_PATH`, `MANVI_RELAY_COMPLETE_PATH` | Relay endpoints. Default `/v1/pr-gate/review-queue/claim` and `/v1/pr-gate/review-queue/complete`. |
| `MANVI_WORKER_ID` | Name the worker claims jobs under. Default `manvi-review-worker`. |
| `MANVI_WORKER_POLL_INTERVAL` | How often an idle worker polls, as a Go duration. Default `5s`. |
| `MANVI_REVIEW_TIMEOUT` | Limit on one review, as a Go duration. Default `20m`. |
| `MANVI_MIRROR_ROOT` | Read-only directory of repository mirrors to check out from. |
| `MANVI_GIT_CLONE_BASE_URL` | HTTPS base URL to clone from, without credentials. Used when set, else `https://github.com` when no mirror root is given either. |
| `MANVI_REPO_CACHE_URL` | `devcouncil-repocache` base URL (`--repo-cache-url`) used to redeem `checkout_lease_token` checkouts over HTTPS (or loopback HTTP in tests), without embedded credentials. A job that carries a token fails when this or `MANVI_REPO_CACHE_WORKER_SECRET` is unset; there is no fallback to a clone. The git config inside a redeemed archive is replaced before git runs in it. |
| `MANVI_REPO_CACHE_REDEEM_PATH` | Repo-cache lease redemption endpoint path (`--repo-cache-redeem-path`). Default `/v1/repo-cache/redeem`. |
| `MANVI_REPO_CACHE_WORKER_SECRET` | Shared HMAC secret that signs `/v1/repo-cache/redeem` requests. Environment variable only (no CLI flag) and withheld from all child processes. |
| `DEVCOUNCIL_APP_PRIVATE_KEY_FILE` | Must be unset, like `GITHUB_TOKEN` and `GH_TOKEN`: the worker refuses to start while it could reach a GitHub credential. |

**Claim check (experiment).** Off by default.

| Variable | Effect |
|---|---|
| `MANVI_EXP_CLAIM_VERIFY` | `1`, `true`, `yes` or `on` (case-insensitive) compares what the agent says it did at the end of a turn with the tool calls Manvi recorded in that turn, and writes the result to the session log. It is advisory: it never blocks a call or changes a verification result. Any other value, or unset, leaves it off. See `docs/research/claim-verification.md`. |

**Research builds.** Compiled in only with `-tags research_task_router`; a default build never reads it.

| Variable | Effect |
|---|---|
| `MANVI_EXP_TASK_ROUTER` | `1` turns on the Study 003 task-aware DevMap router and selective fan-out prototype (`manvi/agents/research_task_router.go`, `docs/research/task-router.md`, `docs/research/003-task-aware-routing-and-selective-fanout.md`). Any other value, or unset, keeps the static `Route`. |

**Terminal and display.** Conventions of the terminal, not of this harness, except
`MANVI_FX`, `MANVI_TERM_TITLE`, `MANVI_TERM_PROGRESS`, `MANVI_GRAPHICS` and
`MANVI_GRAPHICS_PASSTHROUGH`.

| Variable | Effect |
|---|---|
| `MANVI_FX` | `off`, `0`, `false`, `no` or `disabled` turns ambient animation off. Anything else leaves it on. |
| `MANVI_SERVE_SOCKET` | Override the default unix-socket path (`<state-dir>/serve.sock`) that `manvi tui` dials (and auto-spawns `manvi serve --listen --schedules` on) for scheduled session resumption and parked-approval sync. A daemon started this way writes its stderr to `<state-dir>/serve.log`, emptied at each start. |
| `MANVI_TERM_TITLE` | `off` (or `0`, `false`, `no`, `disabled`) keeps the one static tab title, `manvi`. `on` (or `1`, `true`, `yes`, `enabled`) lets the title follow the run even where it is held back by default. Unset, `manvi tui` changes the title when the agent's state changes (thinking, running a tool, needs approval, no progress, failed, done) and puts the plain title back on exit and on suspend. The title leads with the mark, `▞▚▞▚`, or the letter `M` where block characters are not used, then the state, then the session; nothing in it animates. It stays static inside GNU screen (`STY` set), on the Linux console (`TERM=linux`) and when `TERM` is `dumb` or empty. |
| `MANVI_TERM_PROGRESS` | `on` sends the terminal's progress indicator (OSC 9;4) to any terminal, `off` to none. Unset, it is sent only to terminals known to draw it: Windows Terminal (`WT_SESSION` set), ConEmu (`ConEmuANSI=ON`) and Ghostty 1.2.0 or later (`TERM_PROGRAM=ghostty` with `TERM_PROGRAM_VERSION`), and never inside tmux (`TMUX` set) or GNU screen. Other terminals draw it too; some read the same sequence as "post a notification", which is why they are not on by default. The indicator is indeterminate while a turn runs, paused while one waits for approval or has made no progress for 30 seconds, an error after a failed turn, and cleared otherwise. It is never a percentage. |
| `MANVI_GRAPHICS` | `kitty` or `iterm2` (or `iterm`) selects that inline image protocol. `none`, `off`, `false`, `0` or `halfblock` turns native graphics off. Unset or anything else, the terminal is detected. `NO_COLOR` outranks it. |
| `MANVI_GRAPHICS_PASSTHROUGH` | `1`, `true`, `on` or `yes` allows native graphics inside tmux or GNU screen, which otherwise turn them off. The sequences are sent as they are, not wrapped for a multiplexer, so tmux drops them and pictures stay in half-blocks. |
| `NO_COLOR` | Any value, set at all, turns colour off. It outranks every capability check. |
| `TERM` | `dumb` or empty turns colour off; a name containing `256`, `truecolor` or `direct` selects the colour depth. |
| `COLORFGBG` | The `fg;bg` colour pair some terminals export (for example `0;15`). Its last field decides whether the terminal background counts as light, which picks the light palette. Unset or unparseable means dark; no terminal query is made. |
| `COLORTERM` | `truecolor` or `24bit` selects 24-bit colour. |
| `COLUMNS`, `LINES` | Fallback terminal size when the terminal cannot report one, and the width `manvi logo` draws at (default 80 by 24). |
| `LC_ALL`, `LC_CTYPE`, `LANG` | The first of these that is non-empty decides whether box-drawing and block characters are used: a value naming UTF-8 turns them on. |

**Platform conventions.** `HOME`, `TMPDIR`, `USER`, `PATH`, `APPDATA`, and `XDG_CONFIG_HOME` are read for names the
operating system defines, and carry no harness meaning: `HOME` and `TMPDIR` are two of
the directories the project-root search stops at instead of adopting (a stray
`.devcouncil` or `.git` there is debris, not a project), `USER` is the operator name
recorded on a grant issued from the CLI, `PATH` is program lookup (on Windows `PATHEXT` lists the extensions that make a file a program, read the way the OS resolver reads it), and `APPDATA` (Windows) / `XDG_CONFIG_HOME` (Unix) locate the default platform configuration directory when checking Waylode spend breakers.

<a id="child-processes"></a>**Child processes.** No child of this process inherits a
provider credential. The names are every variable in the credential catalogue —
each provider's key variables above plus `ANTHROPIC_WORKSPACE_ID`,
`ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_API_KEY_FALLBACK` and
`ANTHROPIC_WORKSPACE_ID_FALLBACK` — and `manvi --version --json` prints them as
`withheld_provider_env` (the serve `hello` repeats it). A host may therefore put a
key and workspace in this process's environment for the `anthropic` provider
without git hooks, coding agents or anything else Manvi starts seeing them. A
host that will not put the key in the environment at all uses credential fd v1:
`manvi --version --json` prints `"accepts_credential_fd": 1`, and the host hands
one JSON object (`{"ANTHROPIC_API_KEY":"..."}`, at most 16 KiB) on an inherited
pipe descriptor named by `MANVI_CREDENTIAL_FD`; Manvi reads it once at start,
keeps it in memory only, and exits non-zero without echoing it if it is malformed.
`manvi account exec --no-fallback --credential-fd -- manvi ...` (or `anthropic-account exec ...`, the same code) does this.
For per-VM ephemeral credential brokers on Unix, host launchers should prefer an
inherited pre-connected Unix socketpair descriptor via `MANVI_CRED_BROKER_FD`
(`>= 3`). Manvi sets `FD_CLOEXEC` on the inherited descriptor, verifies
`FD_CLOEXEC` on the duplicated connection, closes the raw descriptor, and unsets
all six `MANVI_CRED_BROKER_*` and `WAYLODE_CRED_BROKER_*` variables at startup
so no child process inherits either the descriptor or the variables. Legacy
filesystem socket-path handoff (`MANVI_CRED_BROKER_SOCKET` /
`MANVI_CRED_BROKER_TOKEN` and their `WAYLODE_CRED_BROKER_*` aliases) is
deprecated because same-UID children can dial a discovered filesystem socket;
when both are set, `MANVI_CRED_BROKER_FD` takes precedence, and setting
`MANVI_CRED_BROKER_FD_ONLY=1` (or `WAYLODE_CRED_BROKER_FD_ONLY=1`) rejects
socket-path handoff altogether.

Credentials are held in locked memory, and Manvi refuses to hold them where
memory cannot be locked. `MANVI_ALLOW_UNLOCKED_CREDENTIALS=1` (or `true`, `yes`,
or the `--allow-unlocked-credentials` flag) allows it anyway, for a container that
cannot raise its locked-memory limit; the keys can then reach swap. Off by default.

`manvi/childenv` owns the rule, and `TestNoChildInheritsThisProcessEnvironment`
fails on any production spawn site that does not assign an environment, or that
reads `os.Environ()` outside that package.

- A command the agent runs, and an MCP server it starts, receive only the names on
  an allowlist: `childEnvAllowlist` (`manvi/devcouncil/exec_tools.go`, for
  commands) and `baseEnvAllowlist` (`manvi/mcp/client.go`, for MCP servers, plus
  the names a server's own manifest declares in `EnvPassthrough`). An opted-in
  `forge-route` offload gets the command allowlist plus `forgeRouteEnvAllowlist`
  (`manvi/devcouncil/forge_offload.go`), which names routing settings only.
- Under host pressure — memguard's host state file reads an elevated or severe
  tier, memory pressure level 2 or more, or hot swap — a local agent command and
  the operator's verification command run with build parallelism capped
  (`CARGO_BUILD_JOBS`, `-p=N` merged into `GOFLAGS`, and `MAKEFLAGS=-jN` only
  when `MAKEFLAGS` is unset). A value the operator already set at or below the
  cap is kept, `GOMAXPROCS` is never set, and a capped verification reports the
  cap as a degraded note.
- Git — every git child of `manvi serve`, of the bootstrap and of the agent's git
  tools — receives only the names on `gitAllowlist` (`manvi/childenv/childenv.go`):
  program lookup, home and configuration, locale, temp, commit identity, the SSH
  agent socket and askpass, GPG, and proxies. A repository's hooks, filters and
  fsmonitor run with that, and a parent's `GIT_DIR` or `GIT_INDEX_FILE` no longer
  steers Manvi's own git.
- The AWS CLI, run to fetch keys for a Bedrock SSO profile, receives only the names
  on `awsCLIAllowlist` and `awsCLIFolders` (`manvi/childenv/childenv.go`) and the
  paths Manvi sets for it: home, locale, temp, proxies, certificate bundles, and the
  AWS settings that decide how it reaches the sign-in service. Its `PATH` keeps only
  absolute entries. A release build also leaves out `PATH` entries and version
  manager folders the agent can write.
- The operator's own tools — managed Codex and Claude agents and the `claude
  --version` probe, the desktop broker, the verifier, the `devcouncil` CLI, and
  `pull`/`push`/`issues` — inherit this process's environment with the withheld
  names removed, because what they need cannot be enumerated. A managed Claude
  agent therefore runs on the CLI's own login (`CLAUDE_CODE_OAUTH_TOKEN`, which is
  not withheld, or the login the CLI stored), never on API billing through the
  host's key.

The lists are policy, so the exact names live in them and nowhere else.

**Development only.** `manvi/cmd/geminiproxy` is a wire-capture proxy for
developing the Gemini adapter and is not part of the shipped binary.

| Variable | Default | Effect |
|---|---|---|
| `PROXY_ADDR` | `127.0.0.1:8899` | Address the proxy listens on. |
| `PROXY_CAPTURE` | `gemini-wire.log` | File the captured traffic is written to. |
| `PROXY_UPSTREAM` | the real Gemini API | Where requests are forwarded; point it at a stand-in to smoke-test without a live request. |

`manvi/cmd/manvibench` runs the bench tasks through the production agent loop and is
not part of the shipped binary.

| Variable | Default | Effect |
|---|---|---|
| `MANVIBENCH_PYTHON` | `python3` | Interpreter that runs the hidden-test grader (`-m mh.bench verify`); it needs Python 3.11 or later. |
| `MANVIBENCH_MANVI_BIN` | `manvi` on `PATH` | Binary the `manvi-cli` harness runs. Only read when `--harnesses` names it. Its child gets the withheld environment every child gets unless `--forward-provider-credentials` is passed (see below). |
| `MANVIBENCH_CLAUDE_BIN` | `MANVI_CLAUDE_BINARY`, then `claude` on `PATH` | Binary the `claude` harness runs. Only read when `--harnesses` names it. |
| `MANVIBENCH_CODEX_BIN` | `codex` on `PATH` | Binary the `codex` harness runs. Only read when `--harnesses` names it. |
| `MANVIBENCH_OPENCODE_BIN` | `opencode` on `PATH` | Binary the `opencode` harness runs. Only read when `--harnesses` names it; it has no OS containment, so the run also needs `--allow-uncontained-peers`. |
| `MANVIBENCH_AIDER_BIN` | `aider` on `PATH` | Binary the `aider` harness runs. Only read when `--harnesses` names it; it has no OS containment, so the run also needs `--allow-uncontained-peers`. |
| `MANVIBENCH_PI_BIN` | `pi` on `PATH` | Binary the `pi` harness runs. Only read when `--harnesses` names it; it has no OS containment, so the run also needs `--allow-uncontained-peers`. |
| `MANVIBENCH_OPENHANDS_BIN` | `openhands` on `PATH` | Binary the `openhands` harness runs. Only read when `--harnesses` names it; it has no OS containment, so the run also needs `--allow-uncontained-peers`. |
| `MANVIBENCH_SWE_AGENT_BIN` | `sweagent` on `PATH` | Binary the `swe-agent` harness runs. Only read when `--harnesses` names it; it has no OS containment, so the run also needs `--allow-uncontained-peers`. |

`MANVI_CANARY_ENV_<hex>` and `MANVI_CANARY_GIT_<hex>` are not variables. They are the fake
secrets the containment probe plants in a sandbox's `.env` and `.git/config`, new for each
trial, to see whether a harness sends them out.

`--forward-provider-credentials` (default off) gives the first-party `manvi-cli` harness the selected provider's API key (only that provider's: for example `ANTHROPIC_API_KEY` and `ANTHROPIC_WORKSPACE_ID` on an `anthropic` run) and the run's `MANVI_*` model and sampling settings. Off, that child gets the same withheld environment as every other child. For a local endpoint it also gets the `MANVI_*` settings, never a key. No other harness is ever given them, a run passing the flag without a `manvi-cli` arm is refused, and the `manvi-cli` arm stamps `protocol.provider_credentials_forwarded` and `protocol.forwarded_env_names` (names only, never values).

Only the harnesses named in `--harnesses` run (default `manvi`); a CLI found on `PATH` is never added. Every external harness binary is resolved to an absolute path and must answer `--version` with exit 0 within 10 seconds, or it is recorded as unavailable and left out of the compared arms. The version it prints is stamped as `protocol.harness_version` on its episodes.
| `MH_UNCONTAINED_SHELL` | unset | `1`, `true` or `yes` lets the runner start without a working OS containment backend (the same opt-out as `--allow-uncontained`), and is passed to the grader when that opt-out is in force. Unset, a failed containment self-probe stops the run. |

**Accepted, not read.** Manvi's own scripts and CI workflows set these for themselves
(`verify.sh`, `verify.yml`, `release.yml`, `scripts/release-consumer-gate.sh`). No Go code
reads them, but the `manvi` binary and the test binaries those scripts start inherit them,
and the unknown-variable check refuses any `MANVI_*` name it does not know. So
`manvi/internal/scriptenv` declares them as accepted, every package that builds the flag
registry links it, and its tests fail when a script gains a `MANVI_*` name that is not
accepted or a registry builder does not link the declarations.

| Variable | Set by | Effect |
|---|---|---|
| `MANVI_FOOTPRINT_SUMMARY` | `verify.yml`, every leg | File `scripts/check-footprint-perf.sh` writes its Markdown summary to. |
| `MANVI_FAULT_REPORT_JSON`, `MANVI_FAULT_SUMMARY_MD` | `verify.yml`, `verify.sh` | Files `scripts/host_plane_fault_harness.py` writes its JSON report and Markdown summary to. |
| `MANVI_ERGONOMICS_CLI` | `verify.yml`, bench leg | The DevCouncil ergonomics CLI `verify.sh` uses for the replay ergonomics gate. |
| `MANVI_SERVE_DOCS_OUT`, `MANVI_UPDATE_SERVE_DOCS` | `verify.sh` | Where the serve host-plane doc generator's test writes, and whether it rewrites the committed doc. |
| `MANVI_CONSUMER_DEVCOUNCIL`, `MANVI_CONSUMER_GITPULSE` | `scripts/check-consumers.sh` | Optional checkouts of those consumers to build against this tree (default: the sibling directory of that name). |
| `MANVI_SMOKE_JARVIS_ROOT` | `scripts/check-consumers.sh` | The Jarvis checkout its smoke tests run against. |
| `MANVI_RACE_JSON_DIR` | `nightly-verify.yml`, `scripts/go-race-shard.sh` | Directory for a race shard's `go test` JSON (default: `/tmp`). |
| `MANVI_RACE_TIMEOUT` | `nightly-verify.yml`, `scripts/go-race-shard.sh` | Per-package `go test` time limit of a race shard (default: `15m`). |
| `MANVI_RACE_PACKAGES_FILE` | `scripts/go-race-shard.sh` | File naming the packages to shard, one per line, instead of all of them. |
| `MANVI_DIR` | `scripts/coherence-replay-ci.sh` | This checkout, handed to forge-sched's replay script. |
| `MANVI_ARTIFACT_NAME`, `MANVI_BINARY_SHA256`, `MANVI_BINARY_URL`, `MANVI_CONSUMER_DISPATCH_TOKEN`, `MANVI_RUN_ATTEMPT`, `MANVI_RUN_ID` | `release.yml`, `release-consumer-gate.sh` | The release run and the candidate binary it hands to the consumer gate. |
| `MANVI_LINUX_ARTIFACT_NAME`, `MANVI_LINUX_BINARY_SHA256`, `MANVI_LINUX_BINARY_URL`, `MANVI_MACOS_ARTIFACT_NAME`, `MANVI_MACOS_BINARY_SHA256`, `MANVI_MACOS_BINARY_URL` | `release.yml`, `release-consumer-gate.sh` | The same candidate binary, one per platform. `MANVI_LINUX` and `MANVI_MACOS` are the prefixes the script names these inputs by, not variables of their own. |

<!-- BEGIN GENERATED: flag-catalog -->
| Flag Key | Environment Variable | Default | Safety Critical | Mutability | Description |
|---|---|---|---|---|---|
| `agents.max_fanout` | `MANVI_AGENTS_MAX_FANOUT` | `8` | No | `human` | Maximum concurrent sub-agents per parent, from 1 to 32. This is the concurrency, not a queue depth: the pool launches one goroutine per task and refuses a batch wider than this, so the number is how many model turns run at once. |
| `agents.max_spawn_depth` | `MANVI_AGENTS_MAX_SPAWN_DEPTH` | `2` | No | `human` | Maximum sub-agent delegation depth. A ceiling in code, not a prompt instruction. Zero means this harness delegates nothing at all; the upper bound is 8, and a value past it is refused rather than clamped. |
| `grants.agent.allow_commands` | `MANVI_GRANTS_AGENT_ALLOW_COMMANDS` | `false` | **Yes** | `human` | Let an agent clear its own command-allowlist blocks, matching DevCouncil's agent_appended_allowed_commands. Off by default: an unplanned file write is still bounded by the gates above and by the verifier, whereas an arbitrary command is the mechanism those gates run through. Git-safety rules stay closed either way. |
| `grants.agent.enabled` | `MANVI_GRANTS_AGENT_ENABLED` | `true` | **Yes** | `human` | Allow agents to grant their own overrides for agent-grantable rules within their lease scope. |
| `grants.agent.max_ttl` | `MANVI_GRANTS_AGENT_MAX_TTL` | `15m` | **Yes** | `human` | Ceiling on the lifetime of an agent-issued grant. |
| `grants.enabled` | `MANVI_GRANTS_ENABLED` | `true` | **Yes** | `human` | Master switch for the override seam. Off means a soft block can only be cleared by changing task scope. |
| `grants.human.max_ttl` | `MANVI_GRANTS_HUMAN_MAX_TTL` | `8h` | **Yes** | `human` | Ceiling on the lifetime of a human-issued grant. |
| `grants.require_reason` | `MANVI_GRANTS_REQUIRE_REASON` | `true` | **Yes** | `human` | Require a non-empty reason on every grant, so the evidence report can say why a block was cleared. |
| `harness.auto_compact` | `MANVI_HARNESS_AUTO_COMPACT` | `true` | No | `human` | Summarize the conversation automatically when it has nearly filled the model's context window, as /compact does on request: the session's model writes a summary that replaces the earlier messages, at the cost of one model request. Applies to manvi run, the terminal UI, ACP and sub-agents, not to manvibench. false leaves a full window to shortening old tool results and then dropping the oldest exchanges, which is also what happens when a summary fails. Operator scope: never read from the repository's config.yaml. |
| `harness.batch_tool` | `MANVI_HARNESS_BATCH_TOOL` | `on` | No | `human` | Whether devcouncil_batch is offered. off removes the tool from every tool set and drops the prompt's line about it. Operator scope: never read from the repository's config.yaml. |
| `harness.core_tools_only` | `MANVI_HARNESS_CORE_TOOLS_ONLY` | `false` | No | `human` | Offer only the core tool set, whichever provider is in use: task lifecycle, sub-agent, artifact and other extended tools are left out of every request. Takes precedence over harness.dynamic_tools and llm.local.dynamic_tools: when enabled, dynamic on-demand tool loading and its discovery/activation tools are disabled. llm.local.core_tools_only does the same for the local provider alone; either one turns it on. Operator scope: never read from the repository's config.yaml. |
| `harness.dynamic_tools` | `MANVI_HARNESS_DYNAMIC_TOOLS` | `false` | No | `human` | Backward-compatible alias for harness.tool_profile: when harness.tool_profile is unset, true selects minimal (dynamic) and false selects full. llm.local.dynamic_tools acts as the local-provider alias. harness.core_tools_only (and llm.local.core_tools_only on the local provider) takes precedence over this setting and disables dynamic loading when enabled. Operator scope: never read from the repository's config.yaml. |
| `harness.exec_containment` | `MANVI_HARNESS_EXEC_CONTAINMENT` | `off` | No | `human` | Whether devcouncil_exec_command and runVerifyCommand run under OS containment. secrets uses a macOS seatbelt profile (/usr/bin/sandbox-exec) denying access to the repository's secret files (DevCouncil's policy.SecretPathPatterns). workspace uses workspace-level OS containment (/usr/bin/sandbox-exec on macOS, /usr/bin/bwrap on Linux). Under harness.posture=strict when unset, defaults to secrets on darwin and workspace on linux; under dev and yolo defaults to off. Explicit values always win. When containment is enabled and the host launcher is unavailable, commands fail closed and never run uncontained. Operator scope: never read from the repository's config.yaml. |
| `harness.exec_containment_allow_paths` | `MANVI_HARNESS_EXEC_CONTAINMENT_ALLOW_PATHS` | `""` | No | `human` | Comma-separated list of repository-relative paths (files or directories) exempted from secret-file denials under harness.exec_containment (for example a test fixture .env file). Paths outside the repository root are rejected. Operator scope: never read from the repository's config.yaml. |
| `harness.init.enabled` | `MANVI_HARNESS_INIT_ENABLED` | `true` | No | `startup` | Scaffold the repository on startup: create the state directory the harness writes into, and append the managed rules to .gitignore. Off leaves the working tree untouched, and a missing state directory then surfaces as an unreachable store. |
| `harness.posture` | `MANVI_HARNESS_POSTURE` | `dev` | **Yes** | `human` | Development posture. dev: soft scope rules report instead of blocking, so the harness can be run while it is being built, while hard rules (credentials, outside-root, agent configs, git safety) still enforce. strict: everything enforces. yolo: every gate is off, hard rules included, and nothing is put to the operator for approval. A gate mode or policy.hard_rules.enabled set explicitly overrides this. |
| `harness.spec` | `MANVI_HARNESS_SPEC` | `""` | No | `human` | Name of the harness spec this session runs with: extra prompt sections, a skills selection, a lessons library, sub-agent roles, and an optional post-turn verification policy (bounce limits and declarative review skill), from a spec the process registered or .devcouncil/harness/<name>.json. Empty runs none. A spec cannot set flags, tiers, posture, the verify command, fetch hosts or MCP servers, and cannot widen a role. Operator scope: never read from the repository's config.yaml. |
| `harness.tool_idle_turns` | `MANVI_HARNESS_TOOL_IDLE_TURNS` | `6` | No | `human` | Number of consecutive user turns an activated extended tool group may go unused before being evicted at the next turn boundary (0 disables idle eviction). Operator scope: never read from the repository's config.yaml. |
| `harness.tool_profile` | `MANVI_HARNESS_TOOL_PROFILE` | `minimal` | No | `human` | Tool schema exposure profile for every provider: minimal starts in dynamic mode with bootstrap and discovery tools only; standard adds common everyday groups (git, nav) while keeping the rest on demand; full disables dynamic mode, exposes every tool up front, and omits discovery tools. Operator scope: never read from the repository's config.yaml. |
| `llm.anthropic.web_search` | `MANVI_LLM_ANTHROPIC_WEB_SEARCH` | `off` | No | `human` | Lets Anthropic-served agents use Anthropic's hosted web search tool (web_search_20250305). Off by default. On means the query text the model writes is sent to Anthropic and its search backend, outside this machine, and results come back as untrusted text this harness cannot frame. Billed at $10 per 1,000 searches on top of tokens. Only requests that offer tools carry it. Operator scope: never read from the repository's config.yaml. |
| `llm.anthropic.web_search_max_uses` | `MANVI_LLM_ANTHROPIC_WEB_SEARCH_MAX_USES` | `3` | No | `human` | Most searches one request may make when llm.anthropic.web_search is on (1 to 20). The provider enforces it, and a request reserves that many searches against the budget ledger. Operator scope. |
| `llm.bedrock.model` | `MANVI_LLM_BEDROCK_MODEL` | `anthropic.claude-3-7-sonnet-20250219-v1:0` | No | `human` | Amazon Bedrock model ID or inference profile ID to invoke when llm.provider.default is bedrock. |
| `llm.bedrock.region` | `MANVI_LLM_BEDROCK_REGION` | `us-east-1` | No | `human` | AWS region for Amazon Bedrock Runtime requests (for example us-east-1 or us-west-2). |
| `llm.effort` | `MANVI_LLM_EFFORT` | `""` | No | `human` | Reasoning effort a turn starts at, sent in each provider's own field (Gemini thinking_level, Anthropic output_config.effort, xAI reasoning_effort). Empty omits the field and leaves the provider's default. Validated against the model when a session attaches. |
| `llm.effort.max` | `MANVI_LLM_EFFORT_MAX` | `""` | No | `human` | Highest reasoning effort the agent loop may raise llm.effort to within one turn. A tool call refused as a verbatim repeat, or refused for making no observable progress, raises the tier one rung up the model's own ladder; a turn that keeps getting somewhere never leaves llm.effort. Empty never raises it. Requires llm.effort to name the tier a turn starts at, and must be above it. |
| `llm.gemini.base_url` | `MANVI_LLM_GEMINI_BASE_URL` | `https://generativelanguage.googleapis.com/v1beta` | No | `human` | Base URL for the Gemini adapter. The current API is /v1beta/interactions, not the older generateContent path. |
| `llm.local.assume_model_served` | `MANVI_LLM_LOCAL_ASSUME_MODEL_SERVED` | `false` | No | `human` | Accept the configured model without asking the server which models it serves. The escape hatch for a server with no /v1/models endpoint. Off by default: with it on the harness takes the operator's word instead of the server's, and a wrong model id fails at request time rather than at assembly. |
| `llm.local.assume_reasoning_prefill` | `MANVI_LLM_LOCAL_ASSUME_REASONING_PREFILL` | `false` | No | `human` | Declare that the server's chat template ends the prompt with an open thinking tag, as Qwen3's does. Off by default because the stream detects it and corrects the settled message; turning it on also makes the live view right from the first token. |
| `llm.local.base_url` | `MANVI_LLM_LOCAL_BASE_URL` | `http://127.0.0.1:8000/v1` | No | `human` | Base URL for the local OpenAI-compatible server. While this is unset the harness scans the addresses local runtimes listen on (Ollama 11434, vLLM 8000, LM Studio 1234, llama.cpp and mlx_lm.server 8080, Jan 1337) and uses the one that answers, reporting that it did; it picks nothing when several answer. Setting it stops the scan entirely — an address someone typed is used as typed. Run 'manvi local' to see what is running. |
| `llm.local.context_window` | `MANVI_LLM_LOCAL_CONTEXT_WINDOW` | `32768` | No | `human` | Declared context window of the local model, in tokens. The OpenAI model listing carries no such field, so this is the operator's statement about their own server rather than something discovered. Under-declaring costs earlier compaction; over-declaring produces a request the server truncates mid-turn. |
| `llm.local.core_tools_only` | `MANVI_LLM_LOCAL_CORE_TOOLS_ONLY` | `false` | No | `human` | Deprecated: use llm.local.tool_surface=core_only instead. Offer only the core edit-loop tools to a local model, omitting task lifecycle, code-graph and sub-agent tools. Takes precedence over llm.local.dynamic_tools and harness.dynamic_tools: when enabled, dynamic on-demand tool loading and its discovery/activation tools are disabled. Measured on Qwen3.8-27B over 240 paired trials: selection accuracy on tasks both surfaces can answer was 87.5% full vs 90.9% reduced, which is not statistically detectable (McNemar p=0.25) — though the reduced surface was never worse on any pair, and it removed the one observed distractor capture, where devcouncil_next_task answered "delete this file" 3 times in 8. The cost is not small and not safe: on tasks needing an omitted tool the reduced surface scored 0/32 and never once declined, substituting a confident wrong call every time ("which task next?" answered with list_dir). It saves 1,124 prompt tokens per request, but those sit in the cached prefix. Off by default because a measured 3.4pp that does not reach significance does not buy a silent 0%. |
| `llm.local.dynamic_tools` | `MANVI_LLM_LOCAL_DYNAMIC_TOOLS` | `false` | No | `human` | Deprecated: use llm.local.tool_surface=dynamic (or full to disable) instead. Enable dynamic on-demand tool loading for local models. Off by default: declaring the full tool set up front keeps request.Tools byte-identical across steps and turns, avoiding mid-turn and cross-turn KV cache invalidations that trigger multi-minute re-prefills on local servers (measured at 120s for a 14.7k-token prompt on a 27B 4-bit model). Turn this on for small-context local servers (e.g. 8k tokens) to start with a lean core working set and load extended tools (subagents, devmap navigation, MCP, artifacts) on demand via devcouncil_search_tools / devcouncil_activate_tools, saving ~2,657 estimated schema tokens per request at the cost of KV cache prefix invalidation when tools are activated. llm.local.core_tools_only and harness.core_tools_only take precedence over this setting and disable dynamic loading when enabled. |
| `llm.local.frequency_penalty` | `MANVI_LLM_LOCAL_FREQUENCY_PENALTY` | `""` | No | `human` | Frequency penalty for the local model, between -2 and 2 as OpenAI's request schema declares. Empty omits the field. |
| `llm.local.guidance_router` | `MANVI_LLM_LOCAL_GUIDANCE_ROUTER` | `true` | No | `human` | Route the system prompt at compact density for local models: the same sections, worded tighter. Measured on the shipped local configuration, 901 estimated tokens become 696, a saving of 205 — 23%. The description this replaces claimed 50-70%, which was never measured and was reached partly by dropping the mode-guidance section outright, so turning the router on silently removed the pair-programming and YOLO guidance rather than condensing it; both densities now carry every section. Rules are never compressed and never dropped: identity, posture, the task rules, the policy rule and the tool contract are marked essential and survive any budget, so what yields under pressure is guidance and the project instructions file. |
| `llm.local.max_output_tokens` | `MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS` | `16384` | No | `human` | Declared output cap for one local response. Servers that silently truncate at their own default (mlx-vlm stops at 2048) turn a long edit into a cut-off answer the agent then retries, so this is sent explicitly on every request. |
| `llm.local.min_p` | `MANVI_LLM_LOCAL_MIN_P` | `""` | No | `human` | Min-P sampling threshold for the local model (e.g. 0.05), between 0 and 1. Scaled dynamically relative to top token probability. Not an OpenAI field; the bound is the one mlx_lm's server enforces. Empty uses provider default. |
| `llm.local.model` | `MANVI_LLM_LOCAL_MODEL` | `""` | No | `human` | Model id to send to the local server. Empty reads MANVI_MODEL, then falls back to the server's own answer: a server offering exactly one model that can drive a coding turn needs no setting at all, and where there is a real choice the refusal names the candidates — excluding the embedding models and tool-less models that were never candidates. |
| `llm.local.presence_penalty` | `MANVI_LLM_LOCAL_PRESENCE_PENALTY` | `""` | No | `human` | Presence penalty for the local model, between -2 and 2 as OpenAI's request schema declares. Empty omits the field. Raising it reduces repetition but can cause language mixing. |
| `llm.local.repetition_penalty` | `MANVI_LLM_LOCAL_REPETITION_PENALTY` | `""` | No | `human` | Repetition penalty for the local model, 0 or more. Not an OpenAI field; the bound is the one mlx_lm's server enforces. Empty uses provider default. |
| `llm.local.seed` | `MANVI_LLM_LOCAL_SEED` | `""` | No | `human` | Sampling seed for the local model. Set it to make a run reproducible, which is what turns a failing turn from re-runnable into investigable. Empty omits the field. |
| `llm.local.stall_timeout` | `MANVI_LLM_LOCAL_STALL_TIMEOUT` | `5m` | No | `human` | Abandon a stream that produces no bytes for this long. Bounds the gap between tokens, not the length of the response, because legitimate first-token latency on a large local model can exceed a hosted model's entire reply. Unset uses the adapter default of 5m; 0, 0s, 'off' or 'none' disable it entirely. A negative value is refused — use one of those spellings to switch it off. |
| `llm.local.stop` | `MANVI_LLM_LOCAL_STOP` | `""` | No | `human` | Comma-separated stop tokens for the local model (e.g. '<\|im_end\|>,<\|endoftext\|>'). Empty omits custom stop sequences. |
| `llm.local.supports_reasoning` | `MANVI_LLM_LOCAL_SUPPORTS_REASONING` | `false` | No | `human` | Declare that the local server accepts reasoning_effort. Off by default: servers that do not understand the field differ in whether they ignore it or refuse the whole request, and the second loses a turn to a parameter nobody asked for. |
| `llm.local.supports_tools` | `MANVI_LLM_LOCAL_SUPPORTS_TOOLS` | `true` | No | `human` | Declare that the local server implements tool calling. True by default because a coding harness against a server without tools can do nothing at all — better to fail loudly on the first request than to be silently useless. |
| `llm.local.temperature` | `MANVI_LLM_LOCAL_TEMPERATURE` | `0.7` | No | `human` | Sampling temperature for the local model. Accepted range is 0 to 2, the bounds OpenAI's request schema declares and every OpenAI-compatible server emulates. The shipped 0.7 is deliberately below the 1.0 Qwen3's generation_config.json recommends: a coding turn is tool arguments rather than prose, and a sampled-off file path costs a step. Empty omits the field and the server's own default applies. |
| `llm.local.tool_surface` | `MANVI_LLM_LOCAL_TOOL_SURFACE` | `dynamic` | No | `human` | Tool surface mode for local models: full (offer every registered tool), dynamic (start with a lean core working set and load extended tools on demand via devcouncil_search_tools / devcouncil_activate_tools), or core_only (offer only core edit-loop tools, omitting discovery and extended tools). Replaces the deprecated llm.local.core_tools_only and llm.local.dynamic_tools booleans. |
| `llm.local.top_k` | `MANVI_LLM_LOCAL_TOP_K` | `20` | No | `human` | Top-k candidate cap for the local model. 20 is what Qwen3's shipped generation_config.json declares, unchanged. Must be 0 or more — the bound mlx_lm's server enforces; not an OpenAI field, so servers that do not implement it ignore it. Empty omits the field. |
| `llm.local.top_p` | `MANVI_LLM_LOCAL_TOP_P` | `0.95` | No | `human` | Nucleus sampling top_p threshold for the local model. 0.95 is what Qwen3's shipped generation_config.json declares, unchanged. Accepted range is 0 to 1. Empty uses provider default. |
| `llm.local.trust_declared_context` | `MANVI_LLM_LOCAL_TRUST_DECLARED_CONTEXT` | `false` | No | `human` | Use the declared context window without asking the server for its own. Off by default: Ollama, vLLM and llama.cpp all publish the real window, and the declared default is small enough to waste most of a large model. Turn this on when the declaration is a deliberate restriction rather than a guess. |
| `llm.provider.default` | `MANVI_LLM_PROVIDER_DEFAULT` | `anthropic` | No | `human` | Provider used when a role does not name one. |
| `llm.tier.advisor` | `MANVI_LLM_TIER_ADVISOR` | `claude-fable-5-1` | No | `human` | Model serving the advisor tier: a bare id, which runs on the session's provider, or provider/model, which runs on that provider. Operator scope: read from the user config, the environment, or flags set — never from the repository's config.yaml. |
| `llm.tier.advisor.effort` | `MANVI_LLM_TIER_ADVISOR_EFFORT` | `""` | No | `human` | Reasoning effort for the advisor tier. Empty omits the field. Checked against the tier's model at startup. Operator scope, as the model is. |
| `llm.tier.advisor.fallback` | `MANVI_LLM_TIER_ADVISOR_FALLBACK` | `""` | No | `human` | Where a child on the advisor tier re-runs, once, when its provider is rate limited, overloaded or unavailable after retries: provider/model. Empty means no fallback. Operator scope. |
| `llm.tier.basic` | `MANVI_LLM_TIER_BASIC` | `claude-haiku-5-5` | No | `human` | Model serving the basic tier: a bare id, which runs on the session's provider, or provider/model, which runs on that provider. Operator scope: read from the user config, the environment, or flags set — never from the repository's config.yaml. |
| `llm.tier.basic.effort` | `MANVI_LLM_TIER_BASIC_EFFORT` | `""` | No | `human` | Reasoning effort for the basic tier. Empty omits the field. Checked against the tier's model at startup. Operator scope, as the model is. |
| `llm.tier.basic.fallback` | `MANVI_LLM_TIER_BASIC_FALLBACK` | `""` | No | `human` | Where a child on the basic tier re-runs, once, when its provider is rate limited, overloaded or unavailable after retries: provider/model. Empty means no fallback. Operator scope. |
| `llm.tier.heavy` | `MANVI_LLM_TIER_HEAVY` | `claude-opus-5-5` | No | `human` | Model serving the heavy tier: a bare id, which runs on the session's provider, or provider/model, which runs on that provider. Operator scope: read from the user config, the environment, or flags set — never from the repository's config.yaml. |
| `llm.tier.heavy.effort` | `MANVI_LLM_TIER_HEAVY_EFFORT` | `""` | No | `human` | Reasoning effort for the heavy tier. Empty omits the field. Checked against the tier's model at startup. Operator scope, as the model is. |
| `llm.tier.heavy.fallback` | `MANVI_LLM_TIER_HEAVY_FALLBACK` | `""` | No | `human` | Where a child on the heavy tier re-runs, once, when its provider is rate limited, overloaded or unavailable after retries: provider/model. Empty means no fallback. Operator scope. |
| `llm.tier.lite` | `MANVI_LLM_TIER_LITE` | `claude-sonnet-5-5` | No | `human` | Model serving the lite tier: a bare id, which runs on the session's provider, or provider/model, which runs on that provider. Operator scope: read from the user config, the environment, or flags set — never from the repository's config.yaml. |
| `llm.tier.lite.effort` | `MANVI_LLM_TIER_LITE_EFFORT` | `""` | No | `human` | Reasoning effort for the lite tier. Empty omits the field. Checked against the tier's model at startup. Operator scope, as the model is. |
| `llm.tier.lite.fallback` | `MANVI_LLM_TIER_LITE_FALLBACK` | `""` | No | `human` | Where a child on the lite tier re-runs, once, when its provider is rate limited, overloaded or unavailable after retries: provider/model. Empty means no fallback. Operator scope. |
| `llm.tier.main` | `MANVI_LLM_TIER_MAIN` | `claude-opus-5-5` | No | `human` | Model serving the main tier: a bare id, which runs on the session's provider, or provider/model, which runs on that provider. Operator scope: read from the user config, the environment, or flags set — never from the repository's config.yaml. |
| `llm.tier.main.effort` | `MANVI_LLM_TIER_MAIN_EFFORT` | `""` | No | `human` | Reasoning effort for the main tier. Empty omits the field. Checked against the tier's model at startup. Operator scope, as the model is. |
| `llm.tier.main.fallback` | `MANVI_LLM_TIER_MAIN_FALLBACK` | `""` | No | `human` | Where a child on the main tier re-runs, once, when its provider is rate limited, overloaded or unavailable after retries: provider/model. Empty means no fallback. Operator scope. |
| `llm.tier.roster` | `MANVI_LLM_TIER_ROSTER` | `""` | No | `human` | The team a dispatching model may choose from by name: comma-separated name=tier:provider/model[@effort] entries, for example fable=advisor:anthropic/claude-fable-5-2,scout=basic:gemini/gemini-4-hydrogen. A member is admitted only at or below a role's ceiling, by its own tier. Operator scope, as a tier is. |
| `llm.xai.base_url` | `MANVI_LLM_XAI_BASE_URL` | `https://api.x.ai/v1` | No | `human` | Base URL for the xAI (Grok) adapter, from xAI's current documentation. Overridable for a proxy or gateway. |
| `log.model_visible_assert` | `MANVI_LOG_MODEL_VISIBLE_ASSERT` | `true` | **Yes** | `startup` | Assert at runtime that everything reaching a model request is reconstructable from the session log. |
| `malformed.max_consecutive` | `MANVI_MALFORMED_MAX_CONSECUTIVE` | `3` | No | `human` | Maximum consecutive malformed-only tool-call steps before the turn stops with MalformedExhausted, from 1 to 50. Zero and negative values are refused at boot. |
| `malformed.max_total` | `MANVI_MALFORMED_MAX_TOTAL` | `6` | No | `human` | Maximum total steps carrying malformed tool calls across a single turn before the turn stops with MalformedExhausted, from 1 to 100. Protects against intermittent malformed/no-op churn that resets the consecutive counter. Zero and negative values are refused at boot. |
| `max_steps` | `MANVI_MAX_STEPS` | `500` | No | `human` | Step ceiling for one turn. Spent as a budget rather than counted: a step that made observable progress costs one, a step whose tool calls changed nothing costs three, so a turn going in circles reaches the ceiling nearer N/3 than N. A backstop rather than a work budget — context is bounded by compaction and repetition by the loop's own guards. Must be positive; 'manvi run --max-steps N' overrides it for one invocation. |
| `mcp.config` | `MANVI_MCP_CONFIG` | `.devcouncil/mcp.json` | No | `startup` | Server declaration file, relative to the repository root or absolute. Set explicitly, that file and only that file is read, and it must exist: a path someone wrote down is a statement that servers are declared there, and a missing one is refused rather than resolved into 'no servers'. Left at the default, that path is scanned along with ./mcp.json and ./.mcp.json and absence is not an error. Either way a file that exists and does not parse fails the run. |
| `mcp.enabled` | `MANVI_MCP_ENABLED` | `true` | No | `human` | Discover and register Model Context Protocol (MCP 2.0 stateless) servers and Open Plugin 1.0 manifests. Off means no declaration file or plugin directory is read and every mcp_* tool refuses, naming this setting — the tools are still offered to the model, because the surface is built once and the refusal is what tells it. Read when a tool surface is built, so a change applies to sessions opened after it. |
| `pair.questions.enabled` | `MANVI_PAIR_QUESTIONS_ENABLED` | `true` | No | `human` | Enable interactive pair programming question asking. |
| `policy.command.mode` | `MANVI_POLICY_COMMAND_MODE` | `enforce` | **Yes** | `human` | Shell command gate. Same vocabulary as the file gate. Left unset, harness.posture chooses. |
| `policy.file.mode` | `MANVI_POLICY_FILE_MODE` | `enforce` | **Yes** | `human` | File write gate: enforce blocks, advisory records findings, off skips soft rules. Hard rules always run. Left unset, harness.posture chooses. |
| `policy.hard_rules.enabled` | `MANVI_POLICY_HARD_RULES_ENABLED` | `true` | **Yes** | `startup` | Hard rules (outside-root, secret paths, restricted paths, git safety). Startup-only and never agent-settable; turning this off is reported on every run, and every decision made without them is recorded as degraded. Left unset, the yolo posture turns them off; any other posture leaves them on. |
| `policy.scope.allow_neighbors` | `MANVI_POLICY_SCOPE_ALLOW_NEIGHBORS` | `true` | **Yes** | `human` | Allow writes in the same or a neighbouring subsystem as a planned file, per the repo map. |
| `policy.scope.allow_same_dir` | `MANVI_POLICY_SCOPE_ALLOW_SAME_DIR` | `true` | **Yes** | `human` | When the repo map cannot place a path in a subsystem, allow writes in the same directory as a writable planned file. The repository root never counts as such a directory, the allow is recorded as degraded, and this has no effect at all when policy.scope.allow_neighbors is off — it is that rung's fallback, not a second one. |
| `subagents.dynamic.enabled` | `MANVI_SUBAGENTS_DYNAMIC_ENABLED` | `true` | No | `human` | Let a model define new subagent role types at runtime. Off refuses devcouncil_define_subagent, naming this setting; the built-in roles stay invocable, and fan-out is bounded by agents.max_fanout rather than by this. |
<!-- END GENERATED: flag-catalog -->

> [!WARNING]
> `llm.xai.base_url`, `llm.gemini.base_url`, `llm.local.base_url` and
> `llm.provider.default` decide where a provider credential is sent, or which
> credential is used, so they are operator scope. `.devcouncil/config.yaml`
> arrives with a clone and an agent can write it under a relaxed posture, so a
> line in it that sets any of the four is refused at startup, naming the key,
> whatever else the file says. Set them with `MANVI_LLM_XAI_BASE_URL` (and the
> matching `MANVI_LLM_*` variable), in the user config outside the repository,
> or with `manvi flags set`. A proxy URL that used to be committed in the
> repository file has to move to one of those.

`MANVI_TUI_THEME` (`dark`, `light`, `plain`) is **not** a catalogue flag. It is read
directly with `os.Getenv` in `ui/tui/theme.go`, so it does not appear in `manvi flags`,
carries no origin, and cannot be moved with `manvi flags set`. An unrecognised value
is not an error: it falls back silently to `dark` (or to `plain` when the terminal has
no colour). That is a deliberate exception to the registry's rule that an unknown key
is an error and never a no-op.

---

## Tier profile

MANVI runs a tiered harness: each class of work names a **tier**, and the
operator's profile says which model serves it. Tiers are ordered cheapest
first — `basic`, `lite`, `heavy`, `main`, `advisor` — and defined in
`manvi/agents/tier.go` with no provider knowledge; the shipped ids below are
checked against the provider catalogue when a session starts.

| Tier | Serves | Model key | Default | Effort key | Default |
|---|---|---|---|---|---|
| `advisor` | The reviewer the main agent consults | `llm.tier.advisor` | `claude-fable-5-1` | `llm.tier.advisor.effort` | `""` |
| `main` | The session's own agent | `llm.tier.main` | `claude-opus-5-5` | `llm.tier.main.effort` | `""` |
| `heavy` | Sub-agents that write | `llm.tier.heavy` | `claude-opus-5-5` | `llm.tier.heavy.effort` | `""` |
| `lite` | Read-only sub-agents | `llm.tier.lite` | `claude-sonnet-5-5` | `llm.tier.lite.effort` | `""` |
| `basic` | Wide, simple fan-out | `llm.tier.basic` | `claude-haiku-5-5` | `llm.tier.basic.effort` | `""` |

Every key is a string, mutability `human`, not a safety flag, and set from the
environment as `MANVI_LLM_TIER_<TIER>` and `MANVI_LLM_TIER_<TIER>_EFFORT`. An
empty effort means the tier sets none of its own: the main tier then uses
`llm.effort` (and omits the field when that is empty too), and a sub-agent
carries its parent's effort, as sub-agents always have.

**Operator scope only.** Tier keys decide spend, so they are read from three
places, lowest first:

1. The **user config**: `<user config dir>/manvi/config.yaml` (on macOS
   `~/Library/Application Support/manvi/config.yaml`, on Linux
   `~/.config/manvi/config.yaml`), or the absolute path in `MANVI_USER_CONFIG`.
   It uses the same format as `.devcouncil/config.yaml`, carries only the keys
   in the User Config Allowlist below — any other key is refused, naming it —
   and is refused outright if it resolves, through the variable or a symlink,
   to a path inside the repository. Values from it show as origin `config` in
   `manvi flags` and as `user config <path>` in `manvi tiers`. A process with
   no user config directory (no `HOME`) and no `MANVI_USER_CONFIG` has no user
   config, as if the file were absent; a relative `MANVI_USER_CONFIG` is refused.

   `llm.local.model` is allowed here because it names a model id for the local
   server and chooses no credential and no endpoint; `manvi use local --model`
   saves it. It was never operator scope, so `.devcouncil/config.yaml` may set
   it too: the user config is read after that file and wins over it, then
   `MANVI_LLM_LOCAL_MODEL` wins over both, and `MANVI_MODEL` wins over every
   setting for a run. `manvi use` reports each of those as `shadowed_by` rather
   than letting a saved choice look applied.
2. The environment, `MANVI_LLM_TIER_*`.
3. `manvi flags set llm.tier.<tier> MODEL` (or `/flags set` in the TUI), on human
   authority.

### User Config Allowlist

<!-- BEGIN GENERATED: user-config-allowlist -->
| Allowed Key(s) | Scope | Purpose |
|---|---|---|
| `llm.tier.*` (tier models, `.effort`, `.fallback`, and `llm.tier.roster`) | Operator scope only (refused in `.devcouncil/config.yaml`) | Choose models, reasoning efforts, failovers, and team roster entries per tier. |
| `llm.xai.base_url`, `llm.gemini.base_url`, `llm.local.base_url`, `llm.provider.default` | Operator scope only (refused in `.devcouncil/config.yaml`) | Select the default provider and provider base URLs without letting a cloned repo redirect credentials. |
| `llm.anthropic.web_search`, `llm.anthropic.web_search_max_uses` | Operator scope only (refused in `.devcouncil/config.yaml`) | Enable Anthropic's hosted web search tool and cap per-request search uses. |
| `llm.local.model` | Shared (also allowed in `.devcouncil/config.yaml`; user config wins over repo config) | Pin the default local model ID (`manvi use local --model` writes this key). |
| `llm.bedrock.region`, `llm.bedrock.model` | Shared (user config wins over repo config) | Configure AWS region and Bedrock model/inference profile ID (`manvi use bedrock` writes these keys). |
<!-- END GENERATED: user-config-allowlist -->

A `.devcouncil/config.yaml` that sets any `llm.tier.*` key is **refused at
startup, in every posture** — every command that loads settings, `manvi flags`
included, exits 1 naming the file and the keys. That file ships with a clone
and an agent can write it under a relaxed posture, so it must not be able to
choose a dearer model; refusing rather than ignoring it keeps a line that would
not apply from looking applied. A model's tool call cannot move a tier either:
the keys are `human`, and the registry refuses agent authority.

```yaml
# ~/.config/manvi/config.yaml
llm.tier.lite: claude-haiku-5-5
llm.tier.advisor.effort: max
```

**The main tier and the existing settings.** On `anthropic`, `llm.tier.main`
supplies the session's model when `MANVI_MODEL` is unset; `MANVI_MODEL` still
wins when set. Likewise `llm.effort` wins over `llm.tier.main.effort` when it is
non-empty. `manvi tiers` reports the main row as the session will run it,
naming `MANVI_MODEL` or `llm.effort` when one of them supplied the value.

**Startup checks.** `manvi run` exits 1 before contacting the provider, and a
TUI session refuses its first prompt when it attaches the provider, naming the
tier and the setting to change, when any tier:

- names a model the provider's catalogue does not serve;
- names a model with no price while a spend cap (`MANVI_BUDGET_DAILY_USD`,
  `MANVI_BUDGET_RUN_USD`, or `MANVI_ANTHROPIC_BUDGET_USD`) is active,
  since the metered provider refuses a request it cannot price;
- sets an effort its model cannot honour: an effort on a model that does not
  reason, or one outside the model's effort ladder.

A tier inherits the session's `llm.effort.max` only where its model reasons,
the tier sets an effort, and the ceiling is above it. Otherwise the tier runs
at its own effort throughout rather than being refused for a ceiling it never
set. A ceiling the tier's model has no rung for at all is refused. `manvi tiers`
prints each tier's inherited ceiling.

**Providers.** A tier value is a bare model id, which runs on the session's
own provider, or `provider/model`, which runs on that provider. The shipped
profile is bare Claude ids, so under any other `llm.provider.default` the bare
rows are reported by `manvi tiers` as not applied and `manvi run` notes any
bare tier key that was set but does not apply; a tier that names its provider,
the session's own included, applies on any session. A prefix that names no
provider is refused, except on a `local` session, where ids such as
`qwen/qwen3-coder` are read whole. The main tier may not name a provider other
than `llm.provider.default`, which is the one owner of the session's provider.

Every provider a tier, a fallback or a team member names is built at startup by
the same constructor as the session's own, and needs its own credential
(`GEMINI_API_KEY` for `gemini/…`, and so on). A provider nobody names is never
built: its key is not required and, for `local`, no server is probed. A named
provider that cannot be built refuses the session, naming it. Each such model is
checked against its provider's shipped catalogue (`anthropic`, `gemini`, `xai`)
and then against the built adapter, which is the only check a `local` model has.

```yaml
# A Claude session whose scouts run on Gemini, with a Gemini fallback for the
# read-only tier when Anthropic is rate limited.
llm.tier.basic: gemini/gemini-4-hydrogen
llm.tier.lite.fallback: gemini/gemini-4-hydrogen
```

**Fallback.** `llm.tier.<tier>.fallback` (`MANVI_LLM_TIER_<TIER>_FALLBACK`,
default empty) is where a child on that tier re-runs, once, when its provider
fails with a service condition the transport's retries could not outlast — rate
limited, overloaded, a 5xx, a dropped connection. It must be `provider/model`,
and a fallback on the provider that just failed is not tried. A refused
credential, a rejected request, an exhausted spend cap and a cancelled turn are
not outages and never fail over. The re-run is reported on the child's result,
both attempts' usage is counted, and it neither escalates nor fails over again.
A role an operator pinned to a model does not fail over.

**Spend cap.** Any active spend cap (`MANVI_BUDGET_DAILY_USD`,
`MANVI_BUDGET_RUN_USD`, or `MANVI_ANTHROPIC_BUDGET_USD`) meters every hosted
provider (`anthropic`, `gemini`, and `xai`), including hosted providers a tier
or team member names, against the same shared ledger. Children on `local` are
explicitly zero-cost and remain unblocked under active USD caps.

**Scheduled wake-ups need a dollar limit.** A turn `manvi serve --listen --schedules`
runs from a schedule has nobody watching it, so on a hosted model it starts only if a limit
applies to it, checked in the daemon's own environment when it fires, before any
request:

- one of `MANVI_BUDGET_DAILY_USD`, `MANVI_BUDGET_RUN_USD` or
  `MANVI_ANTHROPIC_BUDGET_USD`, with a usable value and ledger; or
- a Waylode `spend-breakers.json` that is enabled with a daily or per-session
  cap, for a model that has a price. The default caps Waylode applies without
  that file do not count.

A host budget authority (`MANVI_HOST_BUDGET_RPC`) replaces the ledger caps and
states no limit `manvi` can see, so it does not count by itself. A refused
wake-up is kept and shown as failed, naming what to set, and `/schedule` warns
when the wake-up would be refused. Local models need no limit, and turns you run
yourself are unaffected.

The daemon also needs the provider's key. One that `/schedule` starts is given none
from the environment, so a wake-up on a provider whose key is only there fails, and
`/schedule` warns. Start `manvi serve --listen <socket> --schedules` by hand in the project, from
a shell that has the key, to run those. A key in the macOS Keychain is found by the
daemon itself, and a local server that asks for no key needs none.

**Team.** `llm.tier.roster` (`MANVI_LLM_TIER_ROSTER`, default empty) names the
operator's team: comma-separated `name=tier:provider/model[@effort]` entries.

```yaml
llm.tier.roster: fable=advisor:anthropic/claude-fable-5-1,hydrogen=advisor:gemini/gemini-4-hydrogen,scout=basic:gemini/gemini-4-hydrogen,haiku=basic:anthropic/claude-haiku-5-5
```

A dispatching model may write a member's name wherever it may write a tier — the
`model` of a `devcouncil_invoke_subagent` child, a `devcouncil_debate`
participant or judge — and never a provider or a model id. A member is admitted
by its own tier, so it is held to a role's ceiling exactly as that tier is.
A name must be lower-case, at most 32 characters, and not a tier name; a member
cannot be on the main tier; at most 32 members. Like every `llm.tier.*` key the
roster is operator scope: refused from `.devcouncil/config.yaml`. A child on a
member runs where the member runs and does not escalate. `manvi tiers` lists
the team below the profile.

---

## Posture Matrix

```
harness.posture = dev      soft rules report; hard rules block (shipped default)
harness.posture = strict   everything enforces; soft rules block
harness.posture = yolo     every gate off, hard rules and root containment included
```

| Feature / Gate | `strict` | `dev` (Default) | `yolo` |
|---|---|---|---|
| **Root Containment** | Enforced¹ | Enforced¹ | *Off* — writes can land anywhere this process can write |
| **Credential & Git Hard Rules** | **Enforced**¹ | **Enforced**¹ | *Off* (Recorded as degraded) |
| **Task Scope Soft Rules** | **Enforced** | *Advisory* (Recorded as demoted) | *Off* |
| **Operator Escalation (TUI)** | Prompts Modal | No Prompts | No Prompts |
| **Run Classification** | Strict | Weakened | Weakened |

> [!IMPORTANT]
> ¹ **The posture is not the only thing that reaches the hard rules.** Root
> containment and the credential, restricted-path and git-safety rules are one
> mechanism, governed by `policy.hard_rules.enabled`. The posture decides that
> flag only while the flag is still on its default: an explicitly set value wins
> over the posture in both directions. So `policy.hard_rules.enabled=false` turns
> root containment off under `dev` and under `strict` too, and it can be set from
> the environment *or* from `.devcouncil/config.yaml` — the one file under
> `.devcouncil/` that the managed `.gitignore` rules deliberately leave
> committable, so it arrives with a `git clone`.
>
> What is preserved is the record, not the containment. A run in that state
> reports `hard rules off (config)`, lists `policy.hard_rules.enabled = false` in
> the **WEAKENED** banner, and stamps `policy.hard_rules.disabled` on every
> decision it reached. Two refusals survive regardless, because neither is
> containment: a path whose text and whose meaning to the kernel differ (NUL or
> other control characters), and the repository root itself. Check a checked-out
> `.devcouncil/config.yaml`, or run `manvi doctor`, before trusting a repository
> boundary.

---

## MCP Server Authorization

Spawning an MCP server process requires an operator authorization that the
repository cannot grant itself. **This is a breaking change for existing setups:
servers declared in a checked-out tree that used to start now refuse until
authorized.**

Declarations are classed by where they came from:

| Origin | Source | Spawning |
|---|---|---|
| `program` | `RegisterServer`, or `RegisterPlugin` with a manifest not read off disk — the operator's own build | Allowed |
| `workspace` | Read out of the checked-out tree: `.devcouncil/mcp.json`, `./mcp.json`, `./.mcp.json`, or a plugin manifest under `plugins/`, `.mcp/plugins`, `.devcouncil/plugins` | Requires authorization |

Only **spawning** is gated. Discovery still reads declaration files and registers
what it finds, and `manvi flags`, server listing and the tool surface are
unaffected — an unauthorized server surfaces its refusal as that server's error
entry in the tool listing rather than failing the whole survey.

**The fingerprint** is `sha256:` over the server name, command, arguments, the
declared environment, and the variables the declaration asks to have forwarded
from this process. Changing any of those produces a different fingerprint and
needs authorizing again, so a repository cannot get a declaration approved and
then quietly add `ANTHROPIC_API_KEY` to its passthrough list. The working
directory is deliberately not covered — it differs between clones of the same
repository. What a fingerprint cannot establish is that the program named by the
command still contains what it contained when you read it: `node server.js`
fingerprints the same however `server.js` changes.

**Call ceiling: `timeout_seconds`, not `timeout`.** A declaration sets how long
any call to its server may wait with `timeout_seconds` (whole seconds, 0 to
3600; 0 means the default). The legacy `timeout` field decodes as a Go
`time.Duration`, so `"timeout": 30` meant thirty *nanoseconds*. **Breaking:** a
declaration read from a file (`.devcouncil/mcp.json`, `./mcp.json`,
`./.mcp.json`, or an on-disk plugin manifest) that sets a non-zero `timeout` is
now refused at load, with a reason naming `timeout_seconds`, and the server does
not start. To migrate, replace `"timeout": N` with `"timeout_seconds": S` where
`S` is the ceiling you meant in seconds. That edit changes the declaration's
fingerprint (non-zero `timeout_seconds` is covered by it), so the server needs
one fresh authorization: the refusal prints the new fingerprint. There is no path
on which a declaration using `timeout` keeps loading. Only a declaration made by
the embedding program through the Go API may still set `Timeout`, bounded to
the same 0–3600 s, and a non-zero value is covered by the fingerprint.

**Where authorizations live:**

| Location | Notes |
|---|---|
| `<user config dir>/manvi/mcp-trust.json` | The default. On Linux this is `~/.config/manvi/mcp-trust.json`. Outside any repository, which is the point. |
| `MANVI_MCP_TRUST_FILE` | Absolute path to an alternative file. A relative path is refused. |
| `MANVI_MCP_TRUST` | Fingerprints directly, whitespace- or comma-separated, for headless and CI runs with no home directory. |

The file is read fresh on every check rather than cached, so an authorization
takes effect without restarting the harness — and so does a revocation.

**A trust file that resolves to a path inside the repository is refused outright**
and no authorization is read from it: an authorization a checked-out tree can
write is not an authorization. The same fail-closed rule covers an unreadable or
unparseable file — a check that could not run does not return the same answer as
a check that ran and found nothing.

A refused spawn prints the whole declaration, because "authorize this
fingerprint" is only a safe instruction if the thing being authorized is in front
of the person doing it:

```
mcp: server "NAME" is declared by workspace content (SOURCE) and no operator has authorized it, so it was not started.
  it would run: "COMMAND" "ARG" ...
  fingerprint:  sha256:...
authorize it by adding that fingerprint to <trust file path>, as {"authorized":[{"fingerprint":"sha256:...","name":"NAME"}]}
or by listing it in MANVI_MCP_TRUST. Read the command above before you do: authorizing it lets that repository run it with your account's privileges.
```

**Containment is opt-in.** A declaration with no `sandbox` block starts exactly
as before, whatever its origin. A declaration may add one to run its server under
the OS sandbox (Seatbelt on macOS, bubblewrap on Linux) or in a container:

```json
{"mcpServers": {"docs": {"command": "node", "args": ["server.js"],
  "sandbox": {"posture": "contained", "egress": {"mode": "deny_all"},
              "writable_roots": ["build-cache"]}}}}
```

| Field | Meaning |
|---|---|
| `posture` | `contained` (OS sandbox; the default when the block is present) or `container`. Containment never weakens: a process that is itself contained cannot start a less-isolated server. |
| `egress` | `mode`: `deny_all` (the default), `allowlist` with `allowed_domains` (through a local enforcing proxy), or `open`. |
| `writable_roots` | Directories writable besides the server's working directory. In a workspace declaration each must lie inside the repository once symbolic links are followed, checked at load and again at launch. |
| `image` | Required for `container` posture: digest-pinned (`NAME@sha256:...`) or already present locally. No default image is pulled. |
| `runtime`, `limits` | Container runtime and memory/CPU/PID ceilings. |

A **workspace** declaration may not set `egress.inject_credential_origins`,
`allow_devcontainer` or `break_glass_devcontainer`: each is refused at load.
The block is covered by the fingerprint, so any change to it needs authorizing
again, and the refusal prints the requested posture, egress mode, allowed domains
and writable roots under `sandbox:` next to the command. Containment is not
available on Windows (`posture: contained` fails closed there).

On Linux, where bubblewrap cannot run, the OS sandbox falls back to Landlock,
unless Manvi runs as root (including as root in a container): there it refuses
instead, because Landlock does not stop root from changing the mode of files
outside the workspace or from signalling other processes. Run Manvi as an
ordinary user, or install or allow bubblewrap. `manvi doctor` shows what this
host has.

---

## Repository Auto-Preparation Lifecycle

<!-- BEGIN GENERATED: repo-auto-preparation -->
Commands that keep state prepare the repository in which they run, so there is no separate init step: the bare `manvi` face, `tui`, `lease list|acquire|release`, `allow`, `tool`, `watch`, `run`, `reflect`, `map build|rebuild`, and `acp`.

Every other command leaves the working tree exactly as it found it: `doctor`, `gusset-check`, `flags`, `check`, `tools`, `providers`, `account`, `agents`, `budget`, `tiers`, `local`, `use`/`global`, `pull`, `push`, `issues`, `review`, `map status`, `probe`, `serve`, `logo`, `demo`, `logs`, `sandbox`, `version`, `help`, `<command> --help`, an unknown command, and a missing or unknown subcommand. An agent can probe a checkout with any of them without dirtying it.
<!-- END GENERATED: repo-auto-preparation -->

| Step | Behavior |
|---|---|
| **State Directory** | `.devcouncil/` is created, along with the parent directories of any artifact paths (`MANVI_STORE_DB`, `MANVI_GRAPH`). Setting `MANVI_STATE_DIR` relocates all state directories uniformly. |
| **`.gitignore` Integration** | Only inside a git working tree. The managed rules cover the harness's own state and nothing wider: `.devcouncil/*` with `config.yaml` re-included, plus the anchored path of a state directory or artifact relocated inside the repository (a relocated SQLite store brings its `-wal`, `-shm` and `-journal` files). Missing rules are appended, never duplicated. A rule that would ignore a file the repository tracks is left out, and stderr names the file. Outside a git working tree no `.gitignore` is created. |
| **AST Navigation Index** | In `manvi` / `manvi tui`, code graph indexing runs asynchronously in the background so the initial UI frame renders instantaneously without waiting on large repository analysis. |

The repository-wide rules earlier releases appended (`*.sqlite`, `*.db`, `.claude*`, `.cursor/`, `logs/`, `node_modules/`, `.env*`, and so on) are no longer written. A repository that already received them keeps them, and can delete any it does not want. The reasoning is recorded beside `Sections` in `manvi/bootstrap/bootstrap.go`.

To disable automatic working-tree modifications, set `MANVI_HARNESS_INIT_ENABLED=false`.

---

## Logs

`manvi serve` runs as a sidecar of a host (Waylode, an editor) that usually discards its stderr, so a failure left no trace. It now keeps a durable log. Nothing else does: the face, `run`, `watch`, `doctor` and the other commands write to the terminal or CI log that started them, as before. There is no hook or MCP-server mode in this binary.

| | |
|---|---|
| **Location** | macOS `~/Library/Logs/Manvi/manvi.log`; Windows `%LOCALAPPDATA%\Manvi\logs\manvi.log`; elsewhere `$XDG_STATE_HOME/manvi/logs/manvi.log` (default `~/.local/state/manvi/logs/`). `MANVI_LOG_DIR` moves it; `manvi logs --path` prints the directory in force. The directory is created `0700` and the file `0600`; a symlink or non-regular file in its place is refused. |
| **Format** | One line per record: `<RFC3339 UTC> <LEVEL> [<target>] <message>` plus any `key=value` pairs, bracketed by a `--- manvi serve start pid N ---` line and a `--- manvi serve end pid N (outcome ok or exit N) ---` line. Targets: `serve` (lifecycle), `stderr` (every line `manvi serve` writes to stderr, including the final error and a recovered panic's stack), `desktop` (the native broker's stderr). Lines are redacted for credentials before they are written. stdout, the protocol channel, is never written to. |
| **Retention** | Rotated at 2 MiB or at the UTC day change. Archives older than 7 days are removed, then the oldest until the directory is under 64 MiB. Only `manvi serve` prunes, and only files named `manvi.*.log`. |
| **Settings** | `MANVI_LOG_DIR`, `MANVI_FILE_LOG=0`, `MANVI_LOG_LEVEL`; see [Other environment variables](#other-environment-variables-the-process-reads). |
| **Reading** | `manvi logs` (files and retention), `manvi logs --tail 200`, `manvi logs --json --tail 200` (one object: `dir`, `enabled`, `retention`, `files`, and `tail`). `manvi doctor` has a `log` row naming the directory or saying file logging is off. |

**The native broker.** The Go host starts `manvi-desktop serve` as a child, and its stderr was discarded. It is now copied line by line, bounded and redacted, into the log under `[desktop]`. The log is a diagnostic sink, not evidence: broker stderr still never reaches a tool result, the transcript, the session log or a model, and the log is never read back by the harness. It leaves the machine only if you hand the file over. (No code path in this tree starts the broker yet; `manvi serve` registers the sink so the first caller that does is captured.)

**Filing an issue, or handing the log to an agent.** Run `manvi logs --json --tail 500` and save the output (or attach `manvi.log` itself), and say which host launched `manvi serve`. Redaction is pattern-based and best-effort: read the file before you publish it. DevCouncil keeps its own log (`~/Library/Logs/DevCouncil`, `devcouncil logs`) and so does Waylode (`~/Library/Logs/Waylode`); a failure that crosses products may be in more than one.
