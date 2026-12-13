# CLI & Configuration Reference

This document provides a complete reference for MANVI's command-line interface, configuration catalog, mutability boundaries, posture matrix, and repository auto-initialization rules.

---

## CLI Command Reference

| Command | Syntax / Options | Description |
|---|---|---|
| **Interactive TUI** | `manvi` or `manvi tui [--prompt TEXT\|-p TEXT] [--resume ID] [--permission-mode MODE\|--mode MODE]` | Launch the modern full-screen Elm-loop TUI (tab strip, live theme switcher, session switcher, rich markdown & diff rendering). `--prompt` submits an opening prompt, `--resume` reopens a saved session by id, and `--permission-mode` sets the starting permission mode, so a host terminal tab can launch Manvi ready to work. |
| **ACP Server** | `manvi acp [--stdio] [--mode MODE] [--model ID]` | Serve Manvi over the Agent Client Protocol (ACP v1) as NDJSON JSON-RPC 2.0 on stdin/stdout: `initialize`, `session/new`, `session/prompt` with streamed `session/update` notifications (message and thought chunks, tool calls and their updates), `session/request_permission` (fail-closed: hard policy denials are never asked about) and `session/cancel`. |
| **Build Identity** | `manvi --version [--json]` (or `version`) | Print which build this is: version and where it came from, Git revision and tree state, commit time, toolchain, platform. `--json` prints the same as one object (`name`, `version`, `version_from`, `revision`, `tree_state`, `committed`, `module`, `go`, `platform`; an identity fact the binary does not record is omitted) plus `withholds_provider_credentials` (boolean) and `withheld_provider_env` (sorted array of variable names): the provider credentials no child of this build inherits. A host deciding whether to start `manvi` with a credential in its environment checks that every name it would inject is in `withheld_provider_env`; a build that omits the two keys predates the guarantee and does not withhold. See [Child processes](#child-processes). |
| **Update Check** | `manvi --version --check [--json] [--prerelease]` (or `version`) | Ask the GitHub releases of this project whether a newer release than this build exists, and print its version and release page. **Explicit only**: nothing runs it at startup or on a timer, and it is not an agent tool. It downloads and installs nothing, sends no credentials or identifiers (only `User-Agent: manvi/<version>`), and has a 10 s timeout and a 1 MiB response cap. Drafts are ignored; prereleases only with `--prerelease`. With `--json` the object gains `update_check` (`status`: `up_to_date`, `update_available`, `cannot_compare` or `check_failed`; `current`, `latest`, `url`, `source`, `skipped_tags`, `error`). Exit `0` means the comparison completed (up to date or update available; read the output). Exits `8` and `9` are listed under [Headless Exit Codes](#headless-exit-codes-manvi-run). The source can be overridden with `MANVI_UPDATE_API_URL`. |
| **System Diagnostics** | `manvi doctor` | Validate active configuration, verify SQLite store reachability, and detect weakened security gates. |
| **Headless Turn** | `manvi run -p "PROMPT"` | Drive a single agent turn without terminal interaction. Ideal for scripts, CI, and benchmarks.<br/>• `-c`, `--continue`: Continue the latest session.<br/>• `--resume ID`: Resume a specific recorded session.<br/>• `--task ID`: Bind the turn to a task ID in `dcstore`.<br/>• `--json`: Emit the event stream as NDJSON. The first event is `session.start` and its `session_id` is the id printed on stderr.<br/>• `--approve-fd N`: With `--json` only. After each `approval.request`, read one JSON decision line from file descriptor N (3 or higher; 0, 1 and 2 are stdio). Absent, no approver is installed and a soft block is refused.<br/>• `--image PATH`: Attach an image to the user message. Repeatable, at most 4, each at most 8 MiB, sniffed as png, jpeg, gif or webp. A bad image exits 1 before a provider is contacted.<br/>• `--chat-only`: Offer the model no tools. The turn still runs. Absent, tools stay on, and `manvi run` does not infer the flag from the model.<br/>• `--max-steps N`: Cap maximum execution steps (default 500).<br/>• `--timeout D`: Bounded turn duration (e.g. `10m`).<br/>• `--quiet`: Suppress streaming prose. |
| **Settings Inspection** | `manvi flags [--all]` | Display all configuration flags, active values, safety ratings, and origin layers. |
| **Runtime Flag Modification** | `manvi flags set KEY VALUE` | Set a configuration value for the current process. Fails closed if the flag is marked `startup`-only or moves a safety setting illegally. |
| **Local LLM Discovery** | `manvi local [--resolve] [--timeout DURATION]` | Scan loopback ports to discover active local LLM servers (Ollama, MLX, vLLM, llama.cpp, LM Studio, Jan). `--resolve` displays the chosen candidate with origin annotations. |
| **Safe Pull** | `manvi pull` | Fast-forward the current branch with `git pull --ff-only`. Refuses to run while the working tree has staged, modified, or untracked files. |
| **Safe Push** | `manvi push` | Push the current branch to its configured upstream with no force or refspec override. |
| **Issue Report** | `manvi issues` | Report up to 100 open GitHub issues through the authenticated `gh` CLI, sorted by latest activity. A 100-row result is explicitly marked as capped. |
| **Stdio / Socket Host Server** | `manvi serve [--posture host\|devcouncil] [--workbench-db /abs/profile.sqlite] [--listen /abs/dir/serve.sock [--idle-exit 5m]]` | Expose policy evaluation, context preparation, completion parsing, and opt-in `work.*` workbench operations over NDJSON stdio or a detached Unix socket for IDE extensions and host apps. |
| **Task Lease Listing** | `manvi lease list` | Display active task checkouts, lease owners, tokens, and remaining TTLs. |
| **Task Lease Acquisition** | `manvi lease acquire TASK OWNER [--ttl 15m]` | Atomically checkout a task and claim an exclusive lease. Fails if task is already held. |
| **Task Lease Release** | `manvi lease release TASK TOKEN` | Atomically relinquish a held task lease using its cryptographic token. |
| **Policy Pre-Check** | `manvi check PATH [--task ID]` | Probe write gate policy for a file path without touching the filesystem; outputs decision, fired rules, and explanation. |
| **Human Override** | `manvi allow PATH --reason TEXT` | Record an audited human grant in the ledger to unblock a soft policy denial. |
| **Native Tools List** | `manvi tools [--json]` | List all 58 native tools (57 in a repository with no skills) with a read/write class and a one-sentence description. `--json` prints the same list as one JSON array of `{"name": string, "class": "read"\|"write", "description": string}` objects, in the table's order, and exits 0. Any other argument is refused with exit 1. |
| **Direct Tool Execution** | `manvi tool NAME [--json ARGS]` | Execute a native tool directly over the same dispatch path an agent takes. |
| **Cloud or Local** | `manvi use [cloud\|local] [--model ID] [--base-url URL] [--json]` (alias `manvi global`) | Make Manvi's own user config the one cloud/local switch for every app that runs manvi (a shell, Waylode, a script). Bare, report which is in force, where that came from (`default`, `config`, `env`, `flag`), the model each mode would use, any environment variable that shadows the saved choice, and the user config path; `--json` prints the same as a host contract (fields are added, never renamed). `use cloud` saves `llm.provider.default: anthropic`, and with `--model` the main tier `llm.tier.main` (checked against the Anthropic catalogue). `use local` saves `llm.provider.default: local` and optionally `llm.local.base_url` (an http(s) URL with a host, no credentials, query or fragment) and `llm.local.model`. The write goes to the user config (refused when that path is inside the repository), is atomic (temporary file and rename, `0600`), keeps every other line, and is read back through the real loader so the status printed is what the next run sees. It touches no credential: the key is whatever the host already supplies, and the status carries no credential state. |
| **Provider Detection** | `manvi providers` | List supported LLM providers and detect present API keys/credentials in environment. |
| **Sub-agent Roles** | `manvi agents` | Show each sub-agent role, the tier it runs on, and the model that tier resolves to for the default provider (role → tier → model). |
| **Tier Profile** | `manvi tiers` | Print the model and effort each tier runs at — `advisor`, `main`, `heavy`, `lite`, `basic` — the setting and layer each value came from, and the effort ceiling each tier inherits. Runs the same check a session runs at startup, prints the table either way, and exits 1 on a profile a session would refuse. See [Tier profile](#tier-profile). |
| **Hosted Spend** | `manvi budget` | Show hosted provider spend (settled, retained, in flight, daily, per-run, and per-provider totals) against `MANVI_BUDGET_DAILY_USD`, `MANVI_BUDGET_RUN_USD`, and `MANVI_ANTHROPIC_BUDGET_USD`. With any spend cap set, every hosted request (`anthropic`, `gemini`, `xai`) from any project or session draws on one shared ledger, local models remain explicitly zero-cost, and a request whose worst-case cost would pass an active cap is refused before it is sent. The ledger defaults to `<user config dir>/manvi/budget/anthropic.json`; set `MANVI_BUDGET_LEDGER` (or legacy `MANVI_ANTHROPIC_BUDGET_LEDGER`) to an absolute path to move it. Managed Claude agents started by `manvi serve` never inherit `ANTHROPIC_API_KEY`, cap or no cap (see [Child processes](#child-processes)), so spend they could make on it never bypasses the ledger. `manvi budget reconcile` moves attempts left in flight by an exited process into retained spend (still counted against the limit); every reservation does the same before it is admitted. |
| **Event Wire Watcher** | `manvi watch [--json]` | Stream the typed `ui.Event` wire to terminal or emit raw NDJSON lines for CI pipelines. |
| **Session Reflection** | `manvi reflect --session ID [--library NAME]` | Build an evidence packet from one session log (verify reports, prompt assembly and dropped sections, per-step usage, outcome counters; never message text or the checkpoint critic verdict) and run the read-only `reflector` role on it. The answer is read strictly: `<edits>` rows each attributed `helped`, `hurt`, `no observed effect` or `confounded`, then one `<experience>` (cue, lesson, evidence, confidence) or the line `NO_ENTRY`. An accepted lesson is stored as Markdown under `.devcouncil/artifacts/lessons/<library>/`; `NO_ENTRY` stores nothing; anything unreadable is refused, nothing is stored, the reason is printed and the status is 1. Lessons are never injected into a prompt: a person promotes them. |
| **Code Graph Build** | `manvi map build` | Index repository symbols and AST relationships into `.devcouncil/code_graph.json`. |
| **Code Graph Rebuild** | `manvi map rebuild` | Discard existing derived index and regenerate the code graph from scratch. |
| **Code Graph Status** | `manvi map status` | Report code graph freshness, indexed symbols, areas, and rule permissiveness. |
| **Wire Probe** | `manvi probe PROVIDER` | Dispatch a live test request with a real tool call to certify provider wire contracts. |
| **Mark** | `manvi logo [--svg]` | Draw the Fold M mark in the terminal from block characters, or print the published SVG. |
| **Durable Log** | `manvi logs [--path] [--tail N] [--json]` | Print where `manvi serve` keeps its redacted, 7-day log, list its files, and with `--tail N` print the last N lines. `--json` prints one object. Reads a directory only; never opens or creates a log. See [Logs](#logs). |

---

## Headless Exit Codes (`manvi run`)

Scripts and CI systems should inspect exit codes from `manvi run`. Eight statuses
(`0` through `5`, `10` and `11`) are distinguished, because a caller that cannot tell them apart commits half-done
work as if it were finished. `manvi run --help` prints the same eight. The table also lists `8` and `9`,
which come from `manvi --version --check` and not from `manvi run`, so it has ten rows; `6` and `7`
belong to `manvi check` and are in the next section.

`10` and `11` report the end-of-turn verification that `manvi run` runs over every turn that changed files. A status that is set by an earlier row in the table wins (a turn cut off by the step ceiling exits `2` whatever its verification said); the verification's own verdict is always in the `verify.report` event and on stderr.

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
| `ANTHROPIC_API_KEY` | `anthropic` | On macOS, when no Anthropic key is in the environment and `~/.anthropic-accounts` exists, manvi reads the key `anthropic-account` keeps in the Keychain (`anthropic-api-key-<name>`) for the account `anthropic-account exec` would choose from the working directory: `ANTHROPIC_ACCOUNT`, then a `.anthropic-account` marker, then the registry's first line; the second listed account is the fallback organisation. The workspace is that account's registry line, never `ANTHROPIC_WORKSPACE_ID`. The key is not sent when `ANTHROPIC_BASE_URL` is set, and a read that takes over 10 s (a locked Keychain) fails. `providers` and `doctor` check the item's presence without reading it. A key in the environment always wins. `MANVI_KEYCHAIN=off` turns the Keychain read off. |
| `XAI_API_KEY`, `GROK_API_KEY` | `xai` | In that order. |
| `GEMINI_API_KEY`, `GOOGLE_API_KEY` | `gemini` | In that order. A Google Cloud console API key; the same `x-goog-api-key` header either way. |
| `LOCAL_API_KEY`, `OPENAI_API_KEY` | `local` | Optional: a local server that checks no key needs none. `OPENAI_API_KEY` is honoured only for a base URL on this machine, so a key set for another vendor's service is never sent to an arbitrary host. |
| `AWS_BEARER_TOKEN_BEDROCK`, `AWS_ACCESS_KEY_ID` + `AWS_SECRET_ACCESS_KEY` (+ `AWS_SESSION_TOKEN`), `AWS_PROFILE` | `bedrock` | Optional, for Amazon Bedrock Runtime (`manvi use bedrock`). A bearer token, or SigV4 access keys, or a named profile. The region comes from `llm.bedrock.region`, else `AWS_REGION`, else `AWS_DEFAULT_REGION`. Bedrock requests do not pass the transport admission gate, so with a spend cap or the host budget active they are refused rather than run outside the ledger. |
| `MANVI_LABS_SESSION_TOKEN` | `labs-vm` | Optional ephemeral session token forwarded as `X-Waylode-Labs-Token` over the local Waylode sandboxed Labs VM Bedrock proxy Unix domain socket. Access is still gated by socket group permissions even when unset. |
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
| `MANVI_LABS_PROXY_SOCKET` | Absolute local Unix domain socket path for the `labs-vm` metered Bedrock proxy (`waylode-bedrock-proxy`). Unset defaults to `/run/waylode-bedrock-proxy/proxy.sock`. Network URLs, relative paths, and non-socket paths are refused so `labs-vm` only runs inside a sandboxed Waylode Labs VM. |

**Binaries.** Each names a path and is used as given when set; it is never second-guessed.
Unset, a release-stamped binary looks next to its own executable, then on `PATH`; a
developer build looks on `PATH`, then in a cargo build tree above its own executable
(`crates/target`). The working directory is never searched, because the agent can write
there and these programs run outside the gate. Otherwise the program is reported missing by its bare name.

| Variable | Program | Used by |
|---|---|---|
| `MANVI_MAP_BINARY` | `devmap` | code graph, neighbour rule, `manvi map` |
| `MANVI_STORE_BINARY` | `dcstore` | task and lease store, workbench store |
| `MANVI_VERIFY_BINARY` | `dcverify` | the end-of-turn check, `manvi serve` verification, `manvi doctor` |
| `MANVI_GREP_BINARY` | `dcgrep` | repository search |
| `MANVI_WAYLODE_WORKTREE_BINARY` | `waylode-worktree` | the `devcouncil_pr_*` tools and the `pr.*` serve operations (`waylode-worktree pr ... --json`); the resolved path must be absolute, so a relative value or `PATH` entry is refused rather than run from the repository |
| `MANVI_CLAUDE_BINARY` | `claude` | managed Claude coding-agent runs in `manvi serve`; must be the CLI (native, or a node/bun/deno launcher), not a shell wrapper. Unset, the first launchable `claude` on `PATH` is used, then the highest version under `$XDG_DATA_HOME/claude/versions` or `~/.local/share/claude/versions`; a wrapper is skipped. A release build takes a candidate only from outside the project root and working directory, like every other tool binary |
| `MANVI_AGY_BINARY` | `agy` | managed Antigravity (`agy acp`, Agent Client Protocol over stdio) coding-agent runs in `manvi serve`; must be the CLI itself (native image or a node/bun/deno launcher), not a shell wrapper. Unset, a launchable `agy` on `PATH` or in a native install directory (`~/.local/bin`, `~/.antigravity/antigravity/bin`) is used; a wrapper is skipped |
| `MANVI_WAYLODE_MCP_BINARY` | `waylode-mcp` | managed runs in `manvi serve`: when it (or, when unset, `MANVI_GITPULSE_MCP_BINARY` / `gitpulse-mcp`) resolves to an absolute path of an executable file, every managed `codex`, `agy`, and `claude` session is given it as an MCP server named `waylode`, with no arguments, in every mode except `inspect`, which gets only the read-only `devmap` server (owner decision, 2026-11-19). When `devmap` is also attached, Manvi passes `WAYLODE_MCP_NO_DEVMAP=1` to `waylode` so `devmap_*` tools are never registered twice. Unresolved, no MCP server is passed and nothing is reported. This widens what a managed session can reach: Manvi passes the server and does not filter its tools, and Waylode's MCP surface includes task-board and worktree write tools, terminal spawn and send, agent messaging and `browser_open` as well as reads. Whether the agent asks for permission before an MCP tool call depends on the agent's own mode and is not verified here (`bypass` asks for nothing). To opt out, point this variable at a path that is not an executable file (setting `MANVI_WAYLODE_MCP_BINARY` blocks fallback to `MANVI_GITPULSE_MCP_BINARY` / `gitpulse-mcp`). A managed `claude` session is started with `--strict-mcp-config`, so the operator's own user-level and plugin MCP servers do not load there (agy already runs with `--include-default-customizations=false`) |
| `MANVI_GITPULSE_MCP_BINARY` | `gitpulse-mcp` | legacy fallback for `MANVI_WAYLODE_MCP_BINARY` in `manvi serve`: consulted only when `MANVI_WAYLODE_MCP_BINARY` is unset and `waylode-mcp` is absent (or when `MANVI_GITPULSE_MCP_BINARY` itself is set while `MANVI_WAYLODE_MCP_BINARY` is unset, including to a non-executable path to opt out); still registers the MCP server as `waylode` |
| `MANVI_DEVMAP_MCP_BINARY` | `MANVI_MAP_BINARY`, then `devmap` | managed runs in `manvi serve`: when it (or, if it is empty, `MANVI_MAP_BINARY` / `devmap`) resolves to an absolute path of an executable file, every managed `codex`, `agy`, and `claude` session is given `<that path> mcp` as an MCP server named `devmap`, in every mode, `inspect` included. DevMap's MCP tools read the code graph; they do not write the repository. To opt out of the server alone, point this variable at a path that is not an executable file: `MANVI_MAP_BINARY` is also the devmap Manvi itself navigates with, so unset or break that one only if you mean to |
| `MANVI_DEVCOUNCIL_MCP_BINARY` | `devcouncil` | managed runs in `manvi serve`: when it (or, when unset, `devcouncil` on `PATH`) resolves to an absolute executable file, every non-`inspect` managed `codex`, `agy`, and `claude` session is given `<that path> mcp` as an MCP server named `devcouncil` with `DEVCOUNCIL_PROJECT_ROOT` set to the session checkout root. Point at a non-executable path to opt out. |
| `MANVI_CODEX_BINARY` | `codex` | managed Codex coding-agent runs in `manvi serve`; should be the native executable, not a wrapper or node launcher (not enforced) |
| `MANVI_BIN` | `manvi` | managed native local-LLM `manvi` coding-agent runs in `manvi serve` (resolved via `toolBinary` for managed adapter uniformity; execution runs in-process against discovered local LLM endpoints) |
| `MANVI_DEVCOUNCIL_BINARY` | DevCouncil inspect CLI | `devcouncil_dev_inspect`: explicit binary override. Unset, `devcouncil_dev_inspect` resolves Go `devcouncil` on `PATH` (never bare `dev`) after verifying `--json --version`, and runs `doctor --json` / `tool call` / `doctor --json --mcp`. |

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

**Claude sandbox (isolation tiers).** Read when Manvi launches Claude Code as a coding agent (`codingagent/claude.go`). All of them are opt-in: with none set, Claude is launched exactly as before and reported as uncontained.

| Variable | Effect |
|---|---|
| `MANVI_CLAUDE_SANDBOX` | `1` turns on Claude's own sandbox for the run. Manvi passes generated `--settings`: writes are confined to the worktree, discovered secret paths are denied, `failIfUnavailable` is on and `allowUnsandboxedCommands` is off. Ignored in `bypass` mode, which runs uncontained and is reported as `none`. |
| `WAYLODE_ISOLATION_POSTURE` | Set by Waylode. `contained` has the same effect as `MANVI_CLAUDE_SANDBOX=1`. `container` tells Manvi it is already running inside an outer container, so the sandbox is reported as `workspaceWrite` without adding settings of its own. |
| `WAYLODE_SANDBOX_OWNER` | Set by Waylode to name an outer sandbox that already contains this process: `oci_container`, `apple_microvm` or `remote_container`. Manvi then reports it rather than adding its own. |
| `WAYLODE_CONTAINER_RUNTIME` | With `WAYLODE_ISOLATION_POSTURE=container`, `apple_container` reports the owner as the Apple microVM; anything else reports an OCI container. |
| `WAYLODE_EGRESS_MODE` | With an outer container, `deny_all` reports network access as off. Manvi does not enforce it; the container does. |
| `WAYLODE_ALLOWED_DOMAINS` | A comma-separated list of domains the generated Claude sandbox settings allow network access to. Read only when the sandbox is turned on as above. |
| `CLAUDE_CONFIG_DIR` | Claude Code's own configuration directory. When it is set explicitly (for the run or in the environment), Manvi reads `settings.json` there only to report whether Claude's sandbox is enabled. It is never written, and the default `~/.claude` is not read. |

**Waylode spend breakers.** Read by `manvi/agent` to record priced step spend into Waylode's live spend journal (`spend-live.jsonl`) and enforce fail-closed daily and per-session AI spend circuit breakers (`spend-breakers.json`, `spend-snapshot.json`) before turns and steps.

| Variable | Effect |
|---|---|
| `WAYLODE_TOOL_CONFIG` | Path to Waylode's tool configuration file; its parent directory is used as the Waylode config directory for `spend-breakers.json`, `spend-snapshot.json`, and `spend-live.jsonl` when `Config.SpendConfigDir` is unset. |
| `GITPULSE_TOOL_CONFIG` | Legacy fallback for `WAYLODE_TOOL_CONFIG` when `WAYLODE_TOOL_CONFIG` is unset. |
| `WAYLODE_BUDGET_KEY_PATH` | Path to the budget-envelope signing key `manvi serve` verifies host budget envelopes with. When set, envelope enforcement is on and a missing or malformed key is an error; unset, the key is looked up under the user config directory at `waylode/` and enforcement stays off when none is found. |
| `WAYLODE_SESSION_ID` | Session identifier attributed to live spend journal entries and checked against the per-session spend cap when `Config.SessionID` is unset. |
| `MANVI_SESSION_ID` | Fallback session identifier for spend-breaker accounting when `Config.SessionID` and `WAYLODE_SESSION_ID` are unset. |

**Terminal and display.** Conventions of the terminal, not of this harness, except
`MANVI_FX`, `MANVI_TERM_TITLE` and `MANVI_TERM_PROGRESS`.

| Variable | Effect |
|---|---|
| `MANVI_FX` | `off`, `0`, `false`, `no` or `disabled` turns ambient animation off. Anything else leaves it on. |
| `MANVI_TERM_TITLE` | `off` (or `0`, `false`, `no`, `disabled`) keeps the one static tab title, `manvi`. `on` (or `1`, `true`, `yes`, `enabled`) lets the title follow the run even where it is held back by default. Unset, `manvi tui` changes the title when the agent's state changes (thinking, running a tool, needs approval, no progress, failed, done) and puts the plain title back on exit and on suspend. The title leads with the mark, `▞▚▞▚`, or the letter `M` where block characters are not used, then the state, then the session; nothing in it animates. It stays static inside GNU screen (`STY` set), on the Linux console (`TERM=linux`) and when `TERM` is `dumb` or empty. |
| `MANVI_TERM_PROGRESS` | `on` sends the terminal's progress indicator (OSC 9;4) to any terminal, `off` to none. Unset, it is sent only to terminals known to draw it: Windows Terminal (`WT_SESSION` set), ConEmu (`ConEmuANSI=ON`) and Ghostty 1.2.0 or later (`TERM_PROGRAM=ghostty` with `TERM_PROGRAM_VERSION`), and never inside tmux (`TMUX` set) or GNU screen. Other terminals draw it too; some read the same sequence as "post a notification", which is why they are not on by default. The indicator is indeterminate while a turn runs, paused while one waits for approval or has made no progress for 30 seconds, an error after a failed turn, and cleared otherwise. It is never a percentage. |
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
`anthropic-account exec --no-fallback --credential-fd -- manvi ...` does this.
`manvi/childenv` owns the rule, and `TestNoChildInheritsThisProcessEnvironment`
fails on any production spawn site that does not assign an environment, or that
reads `os.Environ()` outside that package.

- A command the agent runs, and an MCP server it starts, receive only the names on
  an allowlist: `childEnvAllowlist` (`manvi/devcouncil/exec_tools.go`, for
  commands) and `baseEnvAllowlist` (`manvi/mcp/client.go`, for MCP servers, plus
  the names a server's own manifest declares in `EnvPassthrough`).
- Git — every git child of `manvi serve`, of the bootstrap and of the agent's git
  tools — receives only the names on `gitAllowlist` (`manvi/childenv/childenv.go`):
  program lookup, home and configuration, locale, temp, commit identity, the SSH
  agent socket and askpass, GPG, and proxies. A repository's hooks, filters and
  fsmonitor run with that, and a parent's `GIT_DIR` or `GIT_INDEX_FILE` no longer
  steers Manvi's own git.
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

| Flag Key | Environment Variable | Default | Safety Critical | Mutability | Description |
|---|---|---|---|---|---|
| `harness.posture` | `MANVI_HARNESS_POSTURE` | `dev` | **Yes** | `human` | Security posture: `dev` (advisory scope), `strict` (enforce all), `yolo` (all gates off). |
| `harness.init.enabled` | `MANVI_HARNESS_INIT_ENABLED` | `true` | No | `startup` | Auto-create the state directory and its `.gitignore` rules before commands that keep state. |
| `harness.spec` | `MANVI_HARNESS_SPEC` | `""` | No | `human` | Name of the harness spec the session runs with: extra prompt sections (never Essential, ordered after the fixed ones), a skills selection, a lessons library name and sub-agent roles no wider than the session, from a spec the process registered or `.devcouncil/harness/<name>.json`. Empty runs none. A spec cannot set flags, tiers, posture, the verify command, fetch hosts or MCP servers, and `write_exceptions` in one is refused. Operator scope: a `.devcouncil/config.yaml` that sets it is refused at startup (a case-variant spelling of the key, such as `HARNESS.SPEC`, is ignored by the shared flags loader rather than refused, so it selects nothing). An unknown or invalid name is a prompt fault and the turn runs without the spec; `prompt/assembled` records `spec_name` and `spec_digest`. |
| `harness.core_tools_only` | `MANVI_HARNESS_CORE_TOOLS_ONLY` | `false` | No | `human` | Offer only the core tool set on any provider (about 25 of 46 tools, roughly 4.1k of 7.6k schema tokens per request); task lifecycle, sub-agent and artifact tools are left out. `llm.local.core_tools_only` does the same for the local provider only; either turns it on. Operator scope: a repository `config.yaml` that sets it is refused at startup. |
| `harness.dynamic_tools` | `MANVI_HARNESS_DYNAMIC_TOOLS` | `false` | No | `human` | Start any provider from the core set and let the model load the rest with `devcouncil_search_tools` / `devcouncil_activate_tools`. `llm.local.dynamic_tools` does the same for the local provider only (default `true` there); either turns it on. Operator scope: refused in a repository `config.yaml`. |
| `harness.batch_tool` | `MANVI_HARNESS_BATCH_TOOL` | `on` | No | `human` | `off` withholds `devcouncil_batch` from every tool set, and drops the prompt's batch line. Operator scope: refused in a repository `config.yaml`. |
| `harness.exec_containment` | `MANVI_HARNESS_EXEC_CONTAINMENT` | `off` | No | `human` | `secrets` runs `devcouncil_exec_command` under macOS `sandbox-exec` with a seatbelt profile that denies reading the repository's secret files (DevCouncil's `policy.SecretPathPatterns`, enumerated at each call, symlinks resolved), so `grep -r`, `rg` or a program the agent builds cannot read what a command naming the path would be refused. Secret directories are denied as subtrees. The same profile denies writing, hard-linking, cloning (`clonefile`) and deleting each secret file, and renaming or cloning any directory above one (up to the repository root and its parents), so `mv .env y`, `mv cfg cfg2`, `ln .env y` and `cp -c -R cfg cfgc` fail with EPERM; ordinary files elsewhere stay writable. Deleting or moving a directory tree that contains a secret-named file (`node_modules` holding a `*.pem`) fails while it is on. Not contained: a secret-named file created outside a secret directory while the command runs (its name is not in the profile), the verify command, and any macOS release that drops the deprecated `sandbox-exec`. Tooling that legitimately reads a matching file (`.env` loaders, TLS test keys) fails with EPERM while it is on. Where `sandbox-exec` is unavailable (non-macOS, missing, or this process already sandboxed) the command is refused, never run uncontained. The verify command is not contained. Operator scope: refused in a repository `config.yaml`. |
| `llm.anthropic.web_search` | `MANVI_LLM_ANTHROPIC_WEB_SEARCH` | `off` | No | `human` | Lets Anthropic-served agents use Anthropic's hosted web search tool (`web_search_20250305`). **Off by default; operator scope.** `on` sends the query text the model writes to Anthropic and its search backend, outside this machine, so a query can carry repository content to a third party; results come back as untrusted text the harness cannot frame (the system prompt says so). Billed at $10 per 1,000 searches on top of tokens and metered against the budget ledger. Rides only on requests that offer tools; a model not listed as supporting it is refused, not silently sent without. A `.devcouncil/config.yaml` that sets it is refused at startup. |
| `llm.anthropic.web_search_max_uses` | `MANVI_LLM_ANTHROPIC_WEB_SEARCH_MAX_USES` | `3` | No | `human` | Most searches one request may make when `llm.anthropic.web_search` is `on`, 1 to 20 (out of range is refused, not clamped). Sent as the tool's `max_uses`; a request reserves that many searches against the budget ledger. A turn the provider pauses inside a search is continued at most 4 times, then ends marked unfinished. Operator scope. |
| `policy.file.mode` | `MANVI_POLICY_FILE_MODE` | `enforce` | **Yes** | `human` | File write gate mode (`enforce`, `advisory`, `off`). |
| `policy.command.mode` | `MANVI_POLICY_COMMAND_MODE` | `enforce` | **Yes** | `human` | Shell command gate mode (`enforce`, `advisory`, `off`). |
| `policy.hard_rules.enabled` | `MANVI_POLICY_HARD_RULES_ENABLED` | `true` | **Yes** | `startup` | Hard safety rules (outside-root, secret paths, restricted paths, git safety). Off under `yolo`, and off under **any** posture when this flag is set to `false` explicitly — from the environment or from a committed `.devcouncil/config.yaml`. See the note under the posture matrix. |
| `policy.scope.allow_neighbors`| `MANVI_POLICY_SCOPE_ALLOW_NEIGHBORS`| `true` | No | `human` | Allow writes to adjacent subsystems per AST code graph. |
| `policy.scope.allow_same_dir` | `MANVI_POLICY_SCOPE_ALLOW_SAME_DIR` | `true` | No | `human` | Fallback: allow writes in the same directory as a planned file (recorded as degraded). |
| `grants.enabled` | `MANVI_GRANTS_ENABLED` | `true` | No | `human` | Master switch for human and agent override seam. |
| `grants.agent.enabled` | `MANVI_GRANTS_AGENT_ENABLED` | `true` | **Yes** | `human` | Permit sub-agents to issue short-lived overrides within scope. |
| `grants.agent.max_ttl` | `MANVI_GRANTS_AGENT_MAX_TTL` | `15m` | **Yes** | `human` | Maximum duration for agent-issued overrides. |
| `grants.human.max_ttl` | `MANVI_GRANTS_HUMAN_MAX_TTL` | `8h` | No | `human` | Maximum duration for human-issued overrides. |
| `grants.require_reason` | `MANVI_GRANTS_REQUIRE_REASON` | `true` | **Yes** | `human` | Require a non-empty reason on every grant, so the evidence report can say why a block was cleared. Movable at runtime by a person via `manvi flags set`. |
| `grants.agent.allow_commands` | `MANVI_GRANTS_AGENT_ALLOW_COMMANDS`| `false` | **Yes** | `human` | Permit agent overrides on command allowlist blocks. |
| `verify.diff_coverage.enforce`| `MANVI_VERIFY_DIFF_COVERAGE_ENFORCE`| `false` | No | `human` | Treat unexercised diff lines as blocking verification gaps. |
| `verify.rigor.enabled` | `MANVI_VERIFY_RIGOR_ENABLED` | `true` | **Yes** | `human` | Detect stubs, TODOs, and unimplemented markers in added diff lines. |
| `log.model_visible_assert` | `MANVI_LOG_MODEL_VISIBLE_ASSERT` | `true` | **Yes** | `startup` | Assert model-visible context matches append-only session log before LLM calls. |
| `llm.provider.default` | `MANVI_LLM_PROVIDER_DEFAULT` | `anthropic`| No | `human` | Default LLM provider (`anthropic`, `bedrock`, `gemini`, `xai`, `local`). |
| `llm.bedrock.region` | `MANVI_LLM_BEDROCK_REGION` | `us-east-1` | No | `human` | AWS region for Amazon Bedrock Runtime requests. |
| `llm.bedrock.model` | `MANVI_LLM_BEDROCK_MODEL` | `anthropic.claude-3-7-sonnet-20250219-v1:0` | No | `human` | Amazon Bedrock model ID or inference profile ID used when `llm.provider.default` is `bedrock`. |
| `llm.effort` | `MANVI_LLM_EFFORT` | `""` | No | `human` | Reasoning effort level passed to provider (`low`, `medium`, `high`). On `anthropic`, when empty, the main tier's effort (`llm.tier.main.effort`) applies instead. |
| `llm.local.base_url` | `MANVI_LLM_LOCAL_BASE_URL` | `http://127.0.0.1:8000/v1` | No | `human` | Local OpenAI-compatible server URL. |
| `llm.local.model` | `MANVI_LLM_LOCAL_MODEL` | `""` | No | `human` | Local model ID. If empty, falls back to `MANVI_MODEL`. |
| `llm.local.context_window` | `MANVI_LLM_LOCAL_CONTEXT_WINDOW` | `32768` | No | `human` | Fallback token budget when server publishes no runtime window. On Ollama, enforced via `options.num_ctx` (clamped to the model's GGUF training maximum); changing `num_ctx` reloads the model and reallocates KV-cache VRAM, which can OOM if larger than GPU memory. |
| `llm.local.max_output_tokens` | `MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS`| `16384` | No | `human` | Output token ceiling per request to prevent truncation. |
| `llm.local.temperature` | `MANVI_LLM_LOCAL_TEMPERATURE` | `0.7` | No | `human` | Sampling temperature for local model completions, 0 to 2. Deliberately below the `1.0` Qwen3's `generation_config.json` recommends, and above the `0.1` this once shipped: near-greedy decoding is a documented cause of repetition loops. Empty omits the field. |
| `llm.local.top_p` | `MANVI_LLM_LOCAL_TOP_P` | `0.95` | No | `human` | Nucleus sampling probability threshold. |
| `llm.local.top_k` | `MANVI_LLM_LOCAL_TOP_K` | `20` | No | `human` | Top-K candidate cap, as Qwen3's shipped `generation_config.json` declares. Must be 0 or more. Not an OpenAI field, so servers that do not implement it ignore it. Empty omits the field. |
| `llm.local.min_p` | `MANVI_LLM_LOCAL_MIN_P` | `""` | No | `human` | Min-P dynamic probability sampling threshold (e.g. `0.05`), 0 to 1. Unset by default: the field is omitted and the server's own default applies. |
| `llm.local.repetition_penalty`| `MANVI_LLM_LOCAL_REPETITION_PENALTY`| `""` | No | `human` | Repetition penalty factor, 0 or more. Unset by default: the field is omitted and the server's own default applies. |
| `llm.local.presence_penalty` | `MANVI_LLM_LOCAL_PRESENCE_PENALTY` | `""` | No | `human` | Presence penalty, -2 to 2. Unset by default: the field is omitted and the server's own default applies. |
| `llm.local.frequency_penalty`| `MANVI_LLM_LOCAL_FREQUENCY_PENALTY`| `""` | No | `human` | Frequency penalty, -2 to 2. Unset by default: the field is omitted and the server's own default applies. |
| `llm.local.seed` | `MANVI_LLM_LOCAL_SEED` | `""` | No | `human` | Deterministic sampling seed. Unset by default: the field is omitted, and runs are not reproducible until one is set. |
| `llm.local.stop` | `MANVI_LLM_LOCAL_STOP` | `""` | No | `human` | Comma-separated custom stop tokens. |
| `llm.local.stall_timeout` | `MANVI_LLM_LOCAL_STALL_TIMEOUT` | `5m` | No | `human` | Abandon a stream that produces no bytes for this long. Bounds the gap between tokens, not the length of the response: first-token latency on a large local model can exceed a hosted model's entire reply. `0`, `0s`, `off` or `none` disable it; a negative value is refused. |
| `llm.local.supports_tools` | `MANVI_LLM_LOCAL_SUPPORTS_TOOLS` | `true` | No | `human` | Declares whether local model endpoint supports function/tool calling. |
| `llm.local.supports_reasoning`| `MANVI_LLM_LOCAL_SUPPORTS_REASONING`| `false`| No | `human` | Declares whether local server accepts `reasoning_effort`. |
| `llm.local.assume_reasoning_prefill`| `MANVI_LLM_LOCAL_ASSUME_REASONING_PREFILL`| `false`| No | `human` | Reclassify unclosed thinking blocks assuming template prefilled `<think>`. |
| `llm.local.core_tools_only` | `MANVI_LLM_LOCAL_CORE_TOOLS_ONLY` | `false` | No | `human` | Narrow offered tools to core set for smaller local models. |
| `llm.local.trust_declared_context`| `MANVI_LLM_LOCAL_TRUST_DECLARED_CONTEXT`| `false`| No | `human` | Trust configured context window over server-published dimensions. |
| `llm.local.assume_model_served`| `MANVI_LLM_LOCAL_ASSUME_MODEL_SERVED`| `false`| No | `human` | Skip `/v1/models` discovery for servers missing the endpoint. |
| `agents.max_spawn_depth` | `MANVI_AGENTS_MAX_SPAWN_DEPTH` | `2` | No | `human` | Maximum sub-agent delegation depth. A ceiling in code, not a prompt instruction. **Forced to `0` when the default provider is `local`**, whatever this is set to: children there contend with the parent for one device's weights and memory, so a local session delegates nothing. The refusal names that reason rather than this setting. |
| `agents.max_fanout` | `MANVI_AGENTS_MAX_FANOUT` | `8` | No | `human` | Maximum concurrent sub-agents per parent. A fan-out request above it is refused, never silently trimmed. Narrowed further when any child is *placed* on `local` — the pool has one concurrency limit, and a frontier parent dispatching local builders would otherwise run the frontier width against one device. The narrowing is reported in the dispatch result. |
| `subagents.dynamic.enabled` | `MANVI_SUBAGENTS_DYNAMIC_ENABLED` | `true` | No | `human` | Let a model define new subagent role types at runtime. Off refuses `devcouncil_define_subagent`, naming this setting; the built-in roles stay invocable. |
| `pair.questions.enabled` | `MANVI_PAIR_QUESTIONS_ENABLED` | `true` | No | `human` | Enable interactive pair-programming question asking. |
| `mcp.enabled` | `MANVI_MCP_ENABLED` | `true` | No | `human` | Discover and register MCP 2.0 servers and Open Plugin 1.0 manifests. Off means no declaration file or plugin directory is read and every `mcp_*` tool refuses, naming this setting. Read when a tool surface is built, so a change applies to sessions opened after it. |
| `mcp.config` | `MANVI_MCP_CONFIG` | `.devcouncil/mcp.json` | No | `startup` | Server declaration file, relative to the repository root or absolute. Set explicitly, that file and only that file is read and it must exist. Left at the default, `./mcp.json` and `./.mcp.json` are scanned too and absence is not an error. A file that exists and does not parse fails the run. |
| `max_steps` | `MANVI_MAX_STEPS` | `500` | No | `human` | Step ceiling for one turn. Undotted and top-level so that the long-standing `MANVI_MAX_STEPS` keeps applying. Spent as a budget: a step that made observable progress costs one, a step whose tool calls changed nothing costs three. `manvi run --max-steps N` overrides it for one invocation. |
| `llm.effort.max` | `MANVI_LLM_EFFORT_MAX` | `""` | No | `human` | Highest reasoning effort the agent loop may raise `llm.effort` to within one turn. A tool call refused as a verbatim repeat, or for making no observable progress, raises the tier one rung. Empty never raises it. Requires `llm.effort` to be set, and must be above it. |
| `llm.xai.base_url` | `MANVI_LLM_XAI_BASE_URL` | `https://api.x.ai/v1` | No | `human` | Base URL for the xAI (Grok) adapter. Overridable for a proxy or gateway — see the warning below. |
| `llm.gemini.base_url` | `MANVI_LLM_GEMINI_BASE_URL` | `https://generativelanguage.googleapis.com/v1beta` | No | `human` | Base URL for the Gemini adapter. Overridable for a proxy or gateway — see the warning below. |
| `llm.local.dynamic_tools` | `MANVI_LLM_LOCAL_DYNAMIC_TOOLS` | `true` | No | `human` | On-demand tool loading for local models: start from a lean core set and load extended tools via `devcouncil_search_tools` / `devcouncil_activate_tools`. On the shipped registry that was 51 tools reduced to 25 and ~2,688 estimated schema tokens (the six `work_*` board tools are Extended, so the 25 is unchanged; the full set was ~5,345 estimated tokens at 45 tools). At 53 tools the core set also holds `devcouncil_batch`, and `devcouncil_code` whenever a code map is attached; neither figure has been re-measured since. Unlike `core_tools_only` this is a floor rather than a ceiling — an omitted tool can still be fetched. |
| `llm.local.guidance_router` | `MANVI_LLM_LOCAL_GUIDANCE_ROUTER` | `true` | No | `human` | Route the system prompt at compact density for local models: the same sections, worded tighter. Measured at ~901 estimated tokens down to ~696. Rules are never compressed or dropped — identity, posture, task rules, the policy rule and the tool contract survive any budget. |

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
   It uses the same format as `.devcouncil/config.yaml`, carries `llm.tier.*`
   keys, the four endpoint and provider keys, and `llm.local.model` only — any other key is refused, naming it — and is refused outright if
   it resolves, through the variable or a symlink, to a path inside the
   repository. Values from it show as origin `config` in `manvi flags` and as
   `user config <path>` in `manvi tiers`. A process with no user config
   directory (no `HOME`) and no `MANVI_USER_CONFIG` has no user config, as if
   the file were absent; a relative `MANVI_USER_CONFIG` is refused.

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

---

## Repository Auto-Preparation Lifecycle

Commands that keep state prepare the repository in which they run, so there is no separate init step: the bare `manvi` face, `tui`, `run`, `reflect`, `watch`, `tool`, `allow`, `lease list|acquire|release`, and `map build|rebuild`.

Every other command leaves the working tree exactly as it found it: `help`, `version`, `serve`, `doctor`, `flags`, `logo`, `logs`, `providers`, `tools`, `local`, `probe`, `check`, `map status`, `pull`/`push`/`issues`, `gusset-check`, `<command> --help`, an unknown command, and a missing or unknown subcommand. An agent can probe a checkout with any of them without dirtying it.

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

---

## Unified PR Review App (`manvi-pr-app`) Environment Variables

`manvi/cmd/manvi-pr-app` hosts the unified Go GitHub App server combining DevCouncil Stage 1 deterministic checks with Manvi Stage 2 multi-persona AWS Bedrock reviews and opt-in verified auto-fix commits. Untrusted git and analysis children receive only the minimal host variables listed in `prreview.subprocessEnvAllowlist` (`PATH`, `LANG`, `LC_ALL`, `LC_CTYPE`, `TZ`).

| Variable | Purpose |
|---|---|
| `DEVCOUNCIL_WEBHOOK_SECRET` | GitHub App webhook HMAC-SHA256 secret (required; server fails closed if unset). |
| `DEVCOUNCIL_APP_ID` | GitHub App ID (`--app-id`). |
| `DEVCOUNCIL_APP_PRIVATE_KEY_FILE` | Path to the GitHub App RSA private key PEM file (`--private-key-file`). |
| `DEVCOUNCIL_APP_LISTEN` | HTTP listen address for `manvi-pr-app` (`--listen`, default `127.0.0.1:8080`). |
| `DEVCOUNCIL_GITHUB_API_BASE` | GitHub REST API base URL override (`--github-api-base`). |
| `DEVCOUNCIL_RELAY_URL` | GitPulse Relay base URL for private-repo and metered entitlement verification (`--relay-url`). |
| `GITPULSE_PR_GATE_APP_SECRET` | Shared HMAC secret authenticating `manvi-pr-app` to GitPulse Relay. |
| `DEVCOUNCIL_RELAY_TOKEN` | Legacy fallback alias for `GITPULSE_PR_GATE_APP_SECRET`. |
| `DEVCOUNCIL_BIN` | Path to pinned `devcouncil` binary for Stage 1 deterministic `pr-gate` runs (`--devcouncil-bin`). |
| `DEVMAP_BIN` | Path to pinned `devmap` binary for blast-radius slicing and auto-fix verification (`--devmap-bin`). |
| `DCVERIFY_BIN` | Path to pinned `dcverify` binary for Stage 1 rigor and auto-fix verification (`--dcverify-bin`). |
| `DCREDACT_BIN` | Optional path to pinned `dcredact` binary for egress scrubbing (`--dcredact-bin`). |
| `MANVI_PR_SIGNING_KEY_FILE` | Path to mode-`0600` Ed25519 review signing key JSON file for signing `dc.ReviewRecord` (`--signing-key-file`). |
| `MANVI_PR_LEDGER_PATH` | Absolute path to the `manvi/llm/budget` ledger file enforcing per-PR and daily spend caps (`--ledger-path`). |
| `MANVI_PR_BEDROCK_TIER` | AWS Bedrock cost-tiered inference mode (`flex` or `batch`, default `flex`, `--bedrock-tier`). |
| `MANVI_PR_BEDROCK_MODEL` | AWS Bedrock Claude model ID for reviewer personas (`--bedrock-model`). |
| `MANVI_PR_AUTOFIX_ENABLED` | Set to `true` to enable opt-in verified auto-fix commits on entitled non-fork PRs (`--auto-fix`). |

