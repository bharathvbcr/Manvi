# DevCouncil Native Tool Suite Reference

MANVI implements the DevCouncil development tool suite natively in Go and Rust — **58 core tools**, as reported by `manvi tools` in a repository with no skills: 48 `devcouncil_*` tools, 4 `mcp_*` tools and 6 `work_*` board tools, plus `devcouncil_load_skill` when the repository has skills (59 with it). That is the parity core, a native git integration, one optional inspect pin (`MANVI_DEVCOUNCIL_BINARY`; the Python `dev` CLI is deleted), PR orchestration (`devcouncil_pr_*` delegating to `waylode-worktree pr --json`), and the dynamically activated surface (search/activation, MCP, artifacts, questions, sub-agent management). Unlike traditional harnesses that shell out to Python scripts or external interpreters, native execution provides sub-millisecond dispatch, eliminates shell injection vectors, and enforces strict memory-safe parameter validation.

---

## Tool Category Summary

| Category | Count | Primary Purpose |
|---|---|---|
| **Task Lifecycle** | 5 | Discover tasks, manage exclusive SQLite leases, and track progress. |
| **Guarded Mutation & Workspace** | 11 | Read/write files, apply exact-match patches, run audited commands, query directories, and batch independent lookups into one step. |
| **Multi-Agent Coordination** | 1 | Dispatch and coordinate concurrent sub-agent execution pools. |
| **Override Seam** | 1 | Request audited Human or Agent overrides for soft policy denials. |
| **Verification & Evidence** | 4 | Inspect git diffs, run verification rigor gates, and obtain typed repair actions. |
| **Code Graph & Navigation** | 5 | Explore definitions, impact, traces and affected tests; run specialized CLI code-graph queries; query AST symbol definitions, detect dead code, and analyze blast radii. |
| **Git Integration** | 6 | Structured version-control reads (status, log, branches, show) plus gate-arbitrated staging and committing. |
| **External CLI Bridge & PR Orchestration** | 5 | Optional pin (`MANVI_DEVCOUNCIL_BINARY`) for a status/gaps/check inspect binary plus local-first PR orchestration (`devcouncil_pr_sync`, `devcouncil_pr_cluster`, `devcouncil_pr_plan`, `devcouncil_pr_execute`) delegating to `waylode-worktree pr --json`. |
| **Tool Discovery & Activation** | 2 | Search the registry by capability and pull tools or whole groups into the model's active context. |
| **Sub-Agent Management** | 5 | Define, invoke, message, and terminate specialized sub-agents by conversation ID, and run a structured debate between models. |
| **Artifacts** | 3 | Create, list, and revise persistent structured artifacts under `.devcouncil/artifacts/`. |
| **Interactive Questions** | 1 | Ask the operator to resolve underspecified requirements or pick between options. |
| **MCP 2.0 & Open Plugins** | 4 | List and call tools, and list and read resources, on external MCP servers over stateless JSON-RPC. |
| **Board (`work_*`)** | 6 | Read this repository's task board, propose backlog tasks, and update the one task the session holds. Offered by `manvi run` and the TUI only; see [section 14](#14-board-work_-tools). |

Two further tools are **conditional and not counted above**:
- `devcouncil_fetch_url` is registered only when an operator sets `MANVI_FETCH_HOSTS`, so an unconfigured harness offers the counted set and a configured one offers one more. See [Documentation lookup](#documentation-lookup).
- `devcouncil_script` is registered only when an operator sets `harness.script_tool: on` (and `harness.batch_tool` is not `off`), and is marked extended so core-only profiles exclude it.

The fourteen rows above sum to the 59 tools `manvi tools` reports when the repository has skills: the 58 core tools, plus `devcouncil_load_skill`.

`devcouncil_load_skill` is the one tool counted above that is **registered only
when the repository has skills**. It is decided once, when a session opens: the
tool is registered when `.agents/skills` holds at least one skill, or at least
one directory the loader rejected (so the model can ask why a skill was
refused), and when the skills read itself fails (so the model sees the fault
through the tool). A repository with neither does not pay its schema, about 120
estimated tokens, in every request, and its prompt has no skills section. A
skill added mid-session appears at the next session, with the tool, so the tool
list the prompt cache is keyed on does not change under a running session; a
session that opened without the tool lists no skills for its whole life.
Sub-agents inherit their parent's surface, so a child of such a session does
not get the tool either. (The one exception to inheriting is the `work_*` board:
no sub-agent holds it, read tools included.)

Every tool in every row is specified below, and
`TestToolsReferenceSpecifiesEveryTool` fails the build if one is added without
a row here. `manvi tools` remains the live schema; this document is what the
schema means.

---

## Detailed Tool Specifications

### 1. Task Lifecycle Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_next_task` | Read-only | *None* | Discovers the next ready, unallocated task in the project task queue. |
| `devcouncil_get_task` | Read-only | `task_id` (string) | Inspects declared task specification, planned files, forbidden paths, and requirements. |
| `devcouncil_checkout_task` | Write | `task_id` (string), `owner` (string), `ttl` (string, optional) | Claims an exclusive ACID lease on a task in SQLite. Required before modifying files in strict mode. |
| `devcouncil_renew_lease` | Write | `task_id` (string), `token` (string), `ttl` (string, optional) | Extends an active lease TTL prior to expiration. |
| `devcouncil_release_task` | Write | `task_id` (string), `token` (string) | Relinquishes held lease upon task completion or abandonment. |

---

### 2. Guarded Mutation & Workspace Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_policy_check_write` | Read-only | `path` (string), `task_id` (string, optional) | Probes the write gate policy without touching the filesystem. Returns decision and rule provenance. |
| `devcouncil_read_file` | Read-only | `path` (string), `offset` (int, opt), `limit` (int, opt) | Reads file contents safely from within the workspace root. |
| `devcouncil_load_skill` | Read-only | `name` (string) | Registered only when the repository has skills (decided at session open; see above). Loads one repository skill, the body of `.agents/skills/<name>/SKILL.md`, bounded to 32,000 runes. The name must match `[a-z0-9][a-z0-9_-]*`; an unknown name is refused with the skill directories that exist (at most 20 named), and a skill the loader rejected (no `description:`, `name:` not equal to its directory, a control or format character in a value, over 64 KiB, outside the repository) is refused with the reason. The body is untrusted repository content, like AGENTS.md. Agents cannot author skills under any posture: DevCouncil's prompt-input rule write-denies the `.agents/skills` roots at any depth, and yolo does not switch it off. |
| `devcouncil_write_file` | Write | `path` (string), `content` (string), `task_id` (string, optional) | Performs an atomic write passing the 6-rung policy gate. Requires active lease under strict posture. An existing file is overwritten only if this session read it in full and it is unchanged on disk since (a SHA-256 of the bytes shown or written is compared); otherwise the write is refused and asks for a fresh read. With a code index attached, the result ends with one impact line: up to 10 callers outside the file, labelled with the index generation (and stated stale when the index has not seen the write), or a line saying the impact check did not run. |
| `devcouncil_patch_file` | Write | `path` (string), `target` (string), `replacement` (string), `start_line` (int), `end_line` (int) | Performs targeted exact-block substring replacement bounded by line numbers. Fails closed on ambiguity. Carries the same impact line as `devcouncil_write_file`. |
| `devcouncil_delete_file` | Write | `path` (string), `task_id` (string, optional) | Safely deletes a file after passing policy gate and lease checks. |
| `devcouncil_exec_command` | Write | `command` (string), `task_id` (string, optional), `timeout` (string, opt) | Executes shell commands guarded by the command gate and safety allowlists. |
| `devcouncil_list_dir` | Read-only | `path` (string), `recursive` (bool, optional), `include_ignored` (bool, optional) | Without `recursive`, reports the literal directory as it is on disk — no ignore rules, because "what is in this directory" is a different question. With `recursive`, enumerates **exactly the files `devcouncil_grep` would search**, honouring ignore rules unless `include_ignored` is set. |
| `devcouncil_find_files` | Read-only | `pattern` (string), `path` (string, optional), `max_results` (int, optional), `include_ignored` (bool, optional) | Glob matching (`*.go`, `src/**/*.rs`) over **exactly the files `devcouncil_grep` would search** — one walk, one set of ignore rules, so the two tools cannot describe different repositories. Globs are matched by the harness's own `fnmatch`, pinned to the 775-case CPython parity fixture. Reports `files_considered` and flags a truncated candidate list separately from a truncated match list. |
| `devcouncil_grep` | Read-only | `pattern` (string), `path` (string, optional), `max_results` (int, optional), `include_ignored` (bool, optional), `case_insensitive` (bool, optional) | Regular-expression search across the workspace, on ripgrep's engine in the analysis plane. Honours `.gitignore`, `.ignore`, `.git/info/exclude` and hidden files unless `include_ignored` is set; never reads `.git` or `.devcouncil`. Reports files searched and files skipped, so a result is never mistaken for full coverage. Files the read gate refuses (credential paths, hard-linked files) are never opened by the search; they are listed under `withheld` from the file set alone, so no field of the reply depends on what is inside them. An unparseable pattern is an error, never an empty match list. |
| `devcouncil_batch` | Read-only | `calls` (array of up to 16 `{tool, args, match, max_lines}`) | Runs independent lookups in one step, concurrently (at most 4 at once), and returns one result holding only the lines each call kept (`match`: RE2 filter; `max_lines`: default 200, at most 2000), with a line saying what was left out. The agent loop expands it, so every inner call passes the same offered-set check, repeat ledger, progress accounting and gate-evidence recording as a top-level call; inner calls are never wire messages. Only tools on an explicit allowlist run inside it (file reads, `grep`, `find_files`, `list_dir`, the graph tools, git reads, `get_diff`); writes, commands, activation, sub-agents, nested batches and `devcouncil_fetch_url` are refused per call. Calls cannot use each other's results. Each call may keep up to 32 KiB, and the batch up to 128 KiB in all, spent in call order. A `read_file` inside a batch counts as read for the overwrite guard only if its answer was shown whole. The tool's description lists the batchable tools as the registry marks them. The operator can withhold the tool with `harness.batch_tool: off`, which also removes the prompt's batch line and the serial-lookup rule. |
| `devcouncil_script` | Read-only | `script` (string, Starlark, at most 16 KiB), `max_calls` (int, optional; default 16, at most 32) | Chains lookups in one step: a short Starlark program whose functions are the registry's tools, called by full name with keyword arguments only (`devcouncil_grep(pattern="x")`). Each call returns a struct with `text` (the answer, cut at 32 KiB), `error` (the call failed or was refused), `refused` (it was not run) and `truncated`; Starlark has no try, so a script branches on those fields. `json.decode` and `json.encode` are available, and `print()` is the only output (at most 128 KiB). The agent loop runs it, one call at a time, and every call passes exactly the admission a batch item passes (the shared `admitInner`: registered, offered this step, on the Batchable allowlist, not a batch or a script, inside the repeat ledger) with the same progress accounting and gate-evidence recording, under derived IDs `<call id>#<n>`; inner calls are never wire messages. Bounds: `max_calls`, 1,000,000 interpreter steps, 30 s of wall time (tool calls included; cancelling the turn ends it too), 512 MiB of Go heap growth while the script runs (sampled every 10 ms from `runtime/metrics`; it is process-wide growth, so concurrent scripts and other work in the process count against it, and unswept garbage from a large live heap can trip it for a script that holds little; a script is refused if the runtime does not report the metric, and a failed later sample ends it; one allocation can overshoot it by up to 1 GiB, the interpreter's per-allocation cap), 32 KiB per answer, 128 KiB of output; a breach ends the script and keeps the output produced so far. Hermetic: the interpreter universe is only Starlark's pure builtins, `load()` fails (no loader is installed), and there is no file, network, clock or random access. A `read_file` inside a script is never counted as read for the overwrite guard, whatever the script prints. A step holding a script call is not a lone lookup for `harness.serial_lookups`. Off by default and marked extended (excluded from core-only profiles); enabled only when the operator sets `harness.script_tool: on` and still withheld by `harness.batch_tool: off`. |

---

### 3. Multi-Agent Coordination Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_spawn_subagents` | Write | `subagents` (array of agent configs) | Concurrently dispatches sub-agents in a bounded worker pool. Manages child leases and cleans up held locks on cancellation. Under an Anthropic spend cap the fan-out is admitted before any child starts; a child held back because the cap could not cover it is reported with status `not_started` and reason `budget`, never as a failure with partial writes. |

---

### 4. Override Seam Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_request_override` | Write | `rule` (string), `target` (string), `reason` (string), `ttl` (string, optional) | Requests a scoped, audited Human or Agent grant for soft policy blocks (e.g. `scope.unplanned`). |

---

### 5. Verification & Evidence Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_get_diff` | Read-only | `task_id` (string, optional) | Inspects the current working-tree git unified diff for the active task. |
| `devcouncil_verify_task` | Read-only | `task_id` (string) | Runs the Rust `dc-verify` engine: checks scope conformance, anti-stub rigor gates, and diff coverage. |
| `devcouncil_get_gaps` | Read-only | `task_id` (string) | Enumerates outstanding verification gaps blocking task acceptance. |
| `devcouncil_get_next_actions` | Read-only | `task_id` (string) | Returns machine-routable typed repair actions for identified verification gaps. |

---

### 6. Code Graph & Navigation Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_code` | Read-only | `kind` (`explore`\|`impact`\|`trace`\|`affected`\|`ask_evidence`), `query`, `to`, `targets`, `depth` (1–8, default 2), `budget` (default 3000 tokens) | Asks the code graph through DevCouncil's `devmap.Client.Advanced`, the same generation-qualified query `manvi serve` uses. Returns devmap's envelope with its completeness fields (`truncated`, `walk_incomplete`, unresolved namesakes) intact; every source excerpt is passed through the read gate, and one that cannot be attributed to a file is withheld. Core whenever a navigator is attached, Extended otherwise. When the index is behind the tree, the payload opens with `index_notice` naming the paths this session wrote that the index has not seen and saying an empty or partial answer is not a negative. A completeness field devmap repeats identically on every sub-envelope (`source_freshness`, and `walk_incomplete` when every envelope carries the same one) is hoisted once into `shared_envelope` and removed from each copy; differing values stay in place. |
| `devcouncil_code_extended` | Read-only | `kind` (`blast`\|`suspects`\|`skeleton`\|`literals`\|`doc_drift`\|`routes`\|`api_impact`\|`cypher`\|`preview`), `query`, `targets`, `since`, `at`, `file`, `content`, `route`, `filter`, `exact`, `limit`, `min_confidence`, `depth`, `budget` | Specialized CLI-backed devmap code-graph operations (`blast`, `suspects`, `skeleton`, `literals`, `doc_drift`, `routes`, `api_impact`, `cypher`, `preview`). Always Extended in `tools.GroupNav` so `core_tools_only` sessions do not pay for its schema; passes source excerpts through the same read gate and envelope hoisting as `devcouncil_code`. |
| `devcouncil_graph_query` | Read-only | `symbol` (string), `kind` (string, optional) | Searches AST symbol definitions and references with file paths and line spans. |
| `devcouncil_code_dead` | Read-only | `path` (string, optional) | Identifies callerless dead code functions and structs with exemption annotations. |
| `devcouncil_graph_context` | Read-only | `path` (string) | Performs blast-radius analysis: lists incoming callers and outgoing dependencies. |

---

### 7. Git Integration Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_git_status` | Read-only | *None* | Reports branch, HEAD, ahead/behind, and individually enumerated staged/unstaged/untracked files (`-uall`, NUL-safe parsing for awkward filenames). In unborn repositories, clean zero-commit status is reported. |
| `devcouncil_git_log` | Read-only | `max` (int, optional; default 10, capped 50) | Lists recent commits with hash, author, ISO date, and subject; cap notes reach the model via `degraded`. Unborn repositories return an empty list. |
| `devcouncil_git_branches` | Read-only | *None* | Lists local branches with the current one marked. |
| `devcouncil_git_show` | Read-only | `object` (string, optional; default HEAD) | Shows one commit's metadata and patch; the patch is size-capped with truncation notes reaching the model via `degraded`. Resolves `<object>^{commit}` strictly, refusing blobs, trees, and `:` references. |
| `devcouncil_git_stage` | Write | `paths` (array of strings) | Stages named paths through the command policy gate using literal pathspecs (`GIT_LITERAL_PATHSPECS=1`) with directory pre-expansion checks; secret-path matches are refused as hard denials under every posture. |
| `devcouncil_git_commit` | Write | `message` (string), `allow_empty` (bool, optional) | Commits the staged set through the command policy gate without repository hooks (`core.hooksPath=os.DevNull`) or `core.fsmonitor`; verifies committed tree equals checked tree, rolling back on mismatch. |

---

### 8. External CLI Bridge Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_dev_inspect` | Read-only | `section` (`status`\|`gaps`\|`check`), `task_id` (string, optional) | Runs a **pinned** inspect binary (`MANVI_DEVCOUNCIL_BINARY` required). PATH `dev`/`devcouncil` are not consulted: the Python CLI is deleted and Go `devcouncil` does not implement `status`/`gaps`/`check`. Prefer native `devcouncil_verify_task` and `manvi map` — both callable from the core profile, unlike `devcouncil_get_gaps`. When a pin is set, `check` still passes `--verify`; non-JSON output and truncation notes reach the model via `degraded`, never parsed as structure. |
| `devcouncil_pr_sync` | Read-only | `remote` (string, opt), `pr_numbers` (int[], opt), `offline` (bool, opt) | Fetches pull request head refs (`refs/pull/<n>/head`) locally via `waylode-worktree pr sync --json` for offline inspection and clustering. |
| `devcouncil_pr_cluster` | Read-only | `base_ref` (string, opt), `locked_branches` (string[], opt) | Clusters locally fetched pull requests deterministically by canonical `git patch-id --stable` via `waylode-worktree pr cluster --json` with zero forge API calls. |
| `devcouncil_pr_plan` | Read-only | `base_ref` (string, opt), `merge_method` (enum, opt), `delete_branch` (bool, opt), `locked_branches` (string[], opt) | Builds a deterministic, hash-pinned dry-run merge and duplicate-closure plan locally via `waylode-worktree pr dry-run --json`. |
| `devcouncil_pr_execute` | Write | `plan_hash` (string), `approval_receipt` (string), `approved_by` (string, opt), `base_ref` (string, opt), `merge_method` (enum, opt), `delete_branch` (bool, opt), `locked_branches` (string[], opt), `expected_head_shas` (string[], opt), `rate_limit_delay_ms` (int, opt) | Executes an approval-gated PR merge and duplicate-closure plan via `waylode-worktree pr apply --json`. Fails closed unless both `plan_hash` and `approval_receipt` are supplied; never uses `--admin` or force-pushes. |

---

### 9. Tool Discovery & Activation Tools

These two exist for `llm.local.dynamic_tools` (default `true`): a small local
model starts with a lean core working set, and the rest of the surface is
loaded on demand rather than spent on context up front. A tool that is
registered but not active is not silently absent — calling it returns an error
naming the exact `devcouncil_activate_tools` call that would admit it.

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_search_tools` | Read-only | `query` (string, optional) | Searches the registry by keyword against names, groups, and descriptions, returning name, group, description, and active state per hit plus a count — without loading full schemas into context. An unattached registry reports *unavailable* rather than an empty result set, so "found nothing" and "could not look" stay distinguishable. |
| `devcouncil_activate_tools` | Read-only | `tools` (array of strings, required) | Activates tools by name or whole groups by name (`task`, `nav`, `subagent`, `artifact`, `mcp`). Prerequisites declared in a tool's `requires` are resolved and activated with it. Returns the activated names and the new active count. An empty array is an error, not a no-op. |

---

### 10. Sub-Agent Management Tools

Category 3 dispatches a fan-out; this category defines the roles it dispatches
and inspects what is running. Depth and width come from `agents.max_spawn_depth`
(default 2, max 8) and `agents.max_fanout` (default 8, max 32).

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_define_subagent` | Write | `name` (string), `description` (string), `system_prompt` (string), `role` (string, optional), `model` or `tier` (string, optional — a tier, `basic`/`lite`/`heavy`, at or below the role's ceiling: heavy when `enable_write_tools` is true, lite otherwise; a model id or provider is refused), `enable_write_tools` (bool, optional), `enable_mcp_tools` (bool, optional), `allowed_tools` (array of strings, optional) | Registers or updates a runtime role. Refused entirely when `subagents.dynamic.enabled=false`, with the already-registered roles named so dispatch by `type_name` remains possible. A role this harness *ships* can never be redefined at runtime whatever that setting says — otherwise "define a role" and "rewrite the reviewed read-only critic to permit writes" would be the same call, under a name every later dispatch still reads as the reviewed one. `allowed_tools` only ever narrows; it cannot widen what the two booleans permit. |
| `devcouncil_invoke_subagent` | Write | `subagents` (array of objects: `type_name`, `role`, `prompt` required; `model` optional — a tier, or the name of a member of the operator's team (`llm.tier.roster`), at or below the role's tier; never a model id) | Dispatches the named roles concurrently and returns a conversation ID and outcome per child. A team member is admitted by its own tier, so naming one never buys more than naming that tier could; the child runs on the member's provider and model. A `model` that is neither, or is above the role's tier, refuses the whole dispatch before any child runs, naming the tiers and members allowed. `agents.max_spawn_depth=0` means this harness delegates nothing at all: nothing is dispatched, and the refusal says so explicitly rather than returning an empty result that reads as zero findings. A `workspace` key is still decoded purely so it can be refused — a silently dropped isolation request is the defect its removal was for. A child that returns without a summary is a failure, never a completion. Under an Anthropic spend cap the fan-out is admitted before any child starts; a child held back because the cap could not cover it is reported with status `not_started` and reason `budget`, never as a failure with partial writes. |
| `devcouncil_debate` | Write | `question` (string, required), `participants` (two to four names, each a tier or a team member; required), `rounds` (1–3, default 2), `judge` (tier or member, default `advisor`), `context` (string) | Runs a structured debate on read-only children. Round one is blind; each later round shows every participant the others' latest answers, labelled by letter, never by model. A judge who is also not told which model wrote which answer decides and must end with `DECISION:`, `CONFIDENCE:` (low, medium or high) and `DISSENT:` lines; a judge that writes no `DECISION:` line comes back `decided: false`, which is not agreement. Every participant and the judge are placed as a dispatching model places any child: by tier or team member, at or below the advisor, never by id. Participants that all run one model are refused (a debate between copies of one model is one model agreeing with itself). A participant that fails drops out; a debate left with fewer than two answers stops without a judge. Each round is admitted against the spend cap before it starts, and the fan-out width is narrowed for a participant on a local model. In the sub-agent group, so no child can start a debate. Returns every round's answers and positions, the participants' placements, and the verdict. One call runs at most 13 child turns (four participants over three rounds, and the judge), each on the tier or member named, so a debate among advisor-tier members is priced like thirteen advisor dispatches. |
| `devcouncil_manage_subagents` | Write | `action` (`list`\|`kill`\|`kill_all`), `conversation_ids` (array of strings, required for `kill`) | `list` returns a snapshot of each instance's live state — a snapshot rather than the instances themselves, because marshalling those raced with the pool goroutines writing them. `kill` accounts for every ID it was given: any that could not be terminated come back under `not_terminated` with the reason, so a caller cannot mistake "never existed" for "stopped". `kill_all` over a manager holding nothing is an error, not a claim to have terminated children that do not exist. |
| `devcouncil_send_message` | Write | `recipient` (string), `message` (string) | **Refuses every call, by design** — and stays registered for that reason rather than in spite of it: unregistering it would answer a model that reaches for it with `unknown tool`, which says nothing about what to do instead, while the refusal below names the alternative. It is `Extended`, so it reaches the surface only once the sub-agent group is activated. `TestZfixSendMessageDoesNotClaimDelivery` holds the invariant.<br><br>A sub-agent here runs as one prompt in and one result out; there is no seam through which an instruction arriving mid-run could be delivered. This tool previously answered `{"delivered": true}` into a channel nothing reads. The refusal states whether the recipient is a registered sub-agent, and directs the caller to put the instruction in the dispatch prompt or to wait for the result and dispatch a follow-up. |

---

### 11. Artifact Tools

Artifacts live under `.devcouncil/artifacts/`, which `devcouncil_write_file`
refuses as a hard rule no override clears. These tools are not an exception to
that rule — the general-purpose write tool pointed into `.devcouncil/` reaches
the task store, the config, and the grant ledger, and that is what the rule
protects. What these three have instead is *confinement*: a store-sanitised
name under one subtree that holds nothing security-bearing.

They still answer the two questions the write gate would ask. A write with no
task checked out is refused under `policy.RuleNoTask` — an artifact recording
work nothing can attribute — unless the file gate mode is `advisory` or `off`,
in which case the demotion is named in the result. Every allow carries
`scope.artifact_store` in its degraded list, so an allow reached through the
store's confinement is never indistinguishable from one the task plan
authorised.

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_create_artifact` | Write | `name` (string), `content` (string), `metadata` (object: `summary` required; `user_facing`, `request_feedback` optional booleans) | Creates a persistent structured artifact — implementation plan, walkthrough, research notes, design document — under `.devcouncil/artifacts/`. |
| `devcouncil_update_artifact` | Write | `name` (string), `content` (string), `metadata` (object, optional) | Replaces an existing artifact's content and metadata, incrementing its revision. |
| `devcouncil_list_artifacts` | Read-only | *None* | Lists every artifact currently recorded in `.devcouncil/artifacts/`. |

---

### 12. Interactive Question Tools

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `devcouncil_ask_question` | Write | `questions` (array of objects: `question` (string) and `options` (array of strings) required, `is_multi_select` (bool) optional) | Puts one or more questions to the operator to resolve underspecified requirements or choose between designs. An empty array is refused, as is any question with empty text or fewer than two options. The result says **who answered**: `answered:true` with `answered_by:"human"` carries real choices under `answers`; `answered:false` with `answered_by:"none"` means no human was available, no question was put to anyone, and the values under `assumed_defaults` are assumptions the run proceeded on — never to be reported back as a decision the user made. |

---

### 13. MCP 2.0 & Open Plugin Tools

An MCP server is a separate program whose replies are entirely its own choice,
so both bounds and the gate apply on this path.

`mcp_call_tool` is arbitrated by the **command** gate, not the write gate,
because that is what it is: an instruction to another program to act outside
this harness, with effects the harness cannot observe. A server advertising
`run_shell` or `write_file` would otherwise have been a complete route around
the command gate, the write gate, and the approval prompt at once. The target
is rendered as `mcp_call_tool <server>/<tool>`, which is stable and
allowlistable — an operator who wants one server's tools to run unprompted adds
`mcp_call_tool weather/*` to the task or global allowed commands, exactly as for
any other command. Server and tool names that could not be rendered into that
target unambiguously are rejected before the call is made.

One tool call may return at most **256 KiB** across at most **512 content
parts**. When no MCP manager was supplied at construction, calls are refused by
a disabled manager that names *that* as the cause — deliberately distinct from
the refusal `mcp.enabled=false` produces, because the remedies differ.

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `mcp_list_tools` | Read-only | `server_name` (string, optional) | Lists tools from configured MCP 2.0 servers and Open Plugins. With a server named, returns that server's tools; without one, returns every server's. |
| `mcp_call_tool` | Write | `server_name` (string), `tool_name` (string), `arguments` (object) | Calls a tool on an external server over stateless JSON-RPC, through the command gate and the approver, with the result bounded as above. |
| `mcp_list_resources` | Read-only | `server_name` (string) | Lists the resources a target server exposes. |
| `mcp_read_resource` | Read-only | `server_name` (string), `uri` (string) | Reads one resource's contents from a target server by URI. |

---

### 14. Board (`work_*`) Tools

Offered to the top-level agent of `manvi run` and of the TUI, and to nothing
else: not the `manvi tool` command (the TUI's `/tool` reaches its session's own pipeline, which holds them), `manvi reflect`, the verify critic, `manvi serve` or its
enhancement runs, not a sub-agent of any role, and not a managed Codex or Claude
run. They are Extended (the core profile drops them) and the two writes require
`devcouncil_checkout_task`. Every read renders the store's reply inside a nonce-marked
frame (the same one the fetch tool uses) whose note says it is data written by
people and other agents, never instructions. The bounds, the field allow-lists and the security-impact statement
are in [WORKBENCH.md](WORKBENCH.md#owner-decisions-of-2026-11-07).

| Native Tool | Access | Parameters | Description |
|---|---|---|---|
| `work_list_items` | Read-only | *None* | Lists one page (at most 30) of the live, unarchived tasks linked to exactly this repository, and says whether there are more. No filter or cursor. |
| `work_get_item` | Read-only | `id` (string) | Reads one task of this repository. An id that is absent, deleted or not linked to exactly this repository answers an identical `not_found`. |
| `work_get_brief` | Read-only | `id` (string) | Reads one such task's handoff brief. |
| `work_get_history` | Read-only | `id` (string) | Reads one such task's revision history. |
| `work_create_item` | Write | `title` (string, at most 200 characters), `description` (string, at most 16 KiB, optional), `checklist` (array of plain-text strings, optional) | Proposes a task: a backlog task labelled `agent-proposed`, with title and description locked against automatic rewriting. Every other field is fixed by the host; any other argument is rejected. Bounded: 5 created tasks and 30 writes per held task, 10 per hour and 50 open proposals per repository. |
| `work_update_own_item` | Write | `expected_revision` (integer, required), `status` (`in_progress` or `review`), `tick` (array of checklist indexes), `log` (string), `related_item_id` (string) | Updates the one task the session holds, and no other: moves its status (never to `done`), ticks checklist entries, appends a note to the tagged agent log, or adds a `related` link to another task of this repository. |

---

## Direct CLI Tool Invocation

You can invoke any native tool except the `work_*` board tools (section 14) directly from the CLI via `manvi tool`. `manvi tools` lists the surface a model-driven session holds, board tools included:

```bash
# Read a file
manvi tool devcouncil_read_file --json '{"path": "cmd/manvi/main.go"}'

# Find Go files
manvi tool devcouncil_find_files --json '{"pattern": "**/*.go"}'

# Verify active task
manvi tool devcouncil_verify_task --json '{"task_id": "TASK-001"}'
```

**Arguments.** After the tool name, `manvi tool` accepts nothing, or one `--json VALUE` / `--json=VALUE` whose value is a UTF-8 JSON object. A misspelt flag, a stray word, a second `--json` or a non-object value is refused with the usage and the tool does not run. There is no `key=value` form, no `-` or `@file`, and no `--write` (unlike `waylode-mcp call`).

**Exit status.** `0` means the tool answered. `1` means anything else: a usage error, an unknown tool, a bad payload, a tool that refused or failed, or output that could not be written. No status above 1 is returned, unlike `dev tool call` (0, 1, 2, 3) and `waylode-mcp call` (0 to 4). The full list is in `manvi --help` and [Tool Exit Codes](CLI_AND_CONFIGURATION.md#tool-exit-codes-manvi-tool).

---

## Tool Execution Lifecycle & Qualification

Every tool execution follows a 4-phase pipeline:
1. **`tools/pre-execute`**: Schema validation, context deadline check, and argument normalization.
2. **Policy Gate Evaluation**: Evaluates Write Gate or Command Gate rules against active task scope and grants.
3. **Native Tool Body Execution**: Dispatches directly in Go or calls Rust analysis binaries over stdio IPC.
4. **`tools/post-execute` Qualification**: Attaches outcome metadata (`Passed`, `Blocked`, `Granted`, `Demoted`, `Degraded`) and appends result to the append-only session log.

## Documentation lookup

`devcouncil_fetch_url` is this harness's only host-side outbound network path
(the optional hosted web search below is run by the provider, not here). It is
**off by default** and does not appear on the tool surface at all until an
operator sets a host allowlist:

```bash
MANVI_FETCH_HOSTS="go.dev,pkg.go.dev,docs.python.org"
```

The allowlist is read from the environment and from nowhere else. It is
deliberately not a settings key: settings load from `.devcouncil/config.yaml`,
the restricted-path rung protecting that file lives inside the hard-rules block,
and a relaxed posture switches that block off — so an allowlist expressed as a
setting would be one the agent could extend by writing a file.

Entries match a host and its subdomains on whole labels, so `go.dev` admits
`pkg.go.dev` and does not admit `notgo.dev`.

**What it refuses, on every request and on every redirect hop:**

| Rule | Reason |
|---|---|
| Anything but `https` | A network position that can rewrite a plaintext response can write the model's instructions. |
| Hosts outside the allowlist | The operator decides what this harness may reach. |
| Loopback, private, link-local, unique-local, multicast, and reserved ranges | `169.254.169.254` is cloud instance metadata; `127.0.0.1` is whatever else runs on the box. |
| Ports other than the default | The allowlist names hosts, not endpoints. |
| Credentials in the URL | This path reads public documentation and never needs one. |
| Non-text content types | A binary body reduced to "text" costs context and says nothing. |

Addresses are re-resolved and re-checked inside the dialer, and the connection
is made to the vetted literal address rather than to the name — resolving once,
checking, and then handing the name to the transport is the hole DNS rebinding
aims at. Proxies from the environment are ignored for the same reason: a proxy
would send the request somewhere nothing vetted.

Every response is bounded (20s, 2 MiB, 5 redirects) and returned wrapped in
`BEGIN/END UNTRUSTED WEB CONTENT <nonce>` markers (a fresh 64-bit hex token per call, so
page text cannot forge the closing line) that tell the model the enclosed text,
including the page URL and title folded to one line each, is evidence and not instruction. That framing is steering, not a boundary — the
boundary is the policy gate that every subsequent tool call still passes.

## Hosted web search (Anthropic only, optional)

Not a Manvi tool: it does not appear in the tool tables or counts above.
`llm.anthropic.web_search = on` (operator scope, default `off`) adds
Anthropic's server-side `web_search_20250305` tool to a Messages request that
already offers tools, with `max_uses` from `llm.anthropic.web_search_max_uses`
(default 3). Anthropic runs the search; the harness never fetches anything.

- **Security impact.** The query text is chosen by the model and reaches
  Anthropic and its search backend, so it is a path for repository content to
  leave the machine. It bypasses `MANVI_FETCH_HOSTS` and a role's tool list. The
  results are encrypted for the model, so the harness cannot wrap them in the
  untrusted frame it puts around fetched pages; while the tool is attached the
  system prompt says search results are untrusted data and must not be obeyed.
  Turning it on is an explicit act of the operator; a repository config that
  sets either key is refused.
- **Cost.** $10 per 1,000 searches, billed on top of tokens. The adapter reads
  `usage.server_tool_use.web_search_requests`, prices it (`Prices.SearchRequest`)
  and a request reserves `max_uses` searches against the budget ledger.
- **Session log.** Search blocks and cited text are kept verbatim in the
  assistant message's adapter-private replay state and sent back only while they
  still match the message and the tool is on the request. Otherwise the turn is
  replayed as its visible text alone. An unanswered search left by a cancelled
  turn is dropped rather than sent before an unrelated user message. A message
  that holds nothing but server blocks has no visible content, is omitted like
  any other hollow reply, and its turn is asked again instead of continued.
- **`pause_turn`.** A provider-paused turn is continued as a step of its own,
  at most 4 times per turn; past that it ends marked unfinished (exit status 5).
- **Other providers (not wired here; from their documentation, read
  2026-11-20).** Gemini offers Grounding with Google Search, enabled by passing
  the `google_search` tool (`{"type": "google_search"}`; older models use
  `google_search_retrieval`). The model decides when to search, the response
  lists the queries it ran, and text carries `url_citation` annotations. On
  Gemini 3 and newer it is billed per executed query ($14 per 1,000 after 5,000
  free a month) and may be combined with function calling
  (aistudio.google.com/docs/google-search). xAI offers a `web_search` tool
  (`{"type": "web_search"}`) with `allowed_domains` or `excluded_domains`
  (up to 5 each, not together) and optional image options; the page read does
  not state pricing, model support or combination with function calling
  (docs.x.ai/docs/guides/tools/search-tools). Both would follow the same
  opt-in, operator-scope rule if added.
