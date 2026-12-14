# Changelog

What changed, per release, for someone deciding whether to upgrade.

This is not the [hardening ledger](docs/HARDENING_LEDGER.md). That document is
organised by *defect* — the pattern, its root cause, and the regression test
that now holds it — and it is the better read for understanding why a rule
exists. This one is organised by *release*, and answers a different question:
what is different in the build I am about to run.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Versions are `MAJOR.MINOR.PATCH`; while the leading zero stands, the surface —
CLI flags, exit statuses, the settings catalogue, the `manvi serve` protocol,
and the native tool schemas — may change in any release, and a change to any of
them is listed here.

Entries are written with the change, not reconstructed afterwards. Add yours
under **Unreleased** in the same commit as the code.

---

## [Unreleased]

### Security

- `labs-vm` now requires `MANVI_LABS_SESSION_TOKEN` on every metered request and fails closed before dialing the proxy socket when it is unset, empty or whitespace (PR #420); it also carries the request's Bedrock `service_tier` to the proxy and prices `flex`/`batch` turns from the same rates as `pricing_catalog.json` (PR #415).
- In host posture with budget RPC enabled, `manvi serve` asks the desktop host (`budget.authorize_credit` reverse RPC) before metered spawn and verification spend, and fails closed on a denial, an RPC error, a timeout or a missing host; Manvi still holds no relay credential. Budget checks for one root task are serialized across managed and verification requests, the default config-directory signing key now counts as configured, and `BudgetPool` groups survive a restart through dc-store evidence (PR #421).
- Budget consumption reads and `BudgetPool` restore refuse a dc-store evidence list that came back truncated instead of checking ceilings against a partial total.

- PR review (`work.review.pr`, `manvi/serve`) no longer sends the contents of a changed credential file to the reviewers. A diff section naming a path under DevCouncil's secret-path rules (`.env`, `*.pem`, `*.key`, `id_rsa`, `.npmrc`, ...), under any name its header gives, is withheld before packing with `policy.WithholdDiff`. It is reported in `files_omitted` with the new reason `secret_path` and counts as unreviewed code, so the verdict cannot be `no_concerns_found`. Egress redaction only scrubbed values it recognised. Ported from #409.
- Added a fail-closed `llm.Provider` egress redaction middleware (`manvi/llm/redact`) that deep-clones `llm.Request` and scrubs `System`, `llm.TextBlock`, and nested `llm.ToolResultBlock` payloads through both Manvi's `credentials.Scrubber` and DevCouncil's `dc/redact.Scrubber` before calling `Inner.Stream`, forwarding optional provider interfaces (`llm.ReasoningReplayer`, `budget.MaxTokensReporter`, `budget.SearchBounder`, `budget.UnbilledRejector`, `budget.Pricer`, `budget.CostReporter`, `transport.AttemptGatedProvider`).
- Wired `redact.Provider` outside `budget.Provider` in `serve.PRReviewModule` and `cmd/manvi/serve.go` (rejecting any `dcredact` executable inside the untrusted repository checkout) so failed redaction never reserves or retains budget spend, and replaced unbounded `os.ReadFile` in `runAutoFix` with a streaming bounded line-window reader (`±80` lines, `32 KiB` cap) centered on `target.Line`.

### Fixed

- PR review opt-in auto-fix (`manvi/serve`): `PRReviewModule.runAutoFix` now parses candidate unified diffs before `git apply` (rejecting malformed headers, binary patches, symlink mode `120000`, and new-file hunks), validates every target path against `policy.FileGate.EvaluateFileChange` using a synthesized `dc.Task` scoped to `AllowPaths` (or `target.Path`) with `.github/workflows/` forbidden, passes explicit `--include=<path>` flags to `applyGitPatch`, audits full worktree status via `git status --porcelain=v1 -z --untracked-files=all` (detecting tracked modifications, deletions, renames, and newly created untracked files), and fails closed in `verifyAutoFixWorktree` when `dcverify` is not configured.
- Ctrl+C inside an external editor opened from the TUI (`manvi/ui/tui`,
  `manvi/cmd/manvi/tui.go`) no longer cancels the whole session. `tui.Config`
  gains an optional `PauseInterrupt` hook that the runner calls before the
  editor takes the terminal and releases after raw mode returns;
  `cancelOnSignal` honours nested pauses, drains SIGINTs delivered while
  paused, and still cancels on SIGTERM/SIGHUP at any time (#412).
- MCP tool results (`manvi/devcouncil`) no longer repeat `structuredContent`
  when a text block already carries the same JSON (compared byte-for-byte
  after compaction, then semantically with numbers kept exact so distinct
  large integers are never taken for a mirror; a text block that no longer
  decodes to the same JSON value once escaped for display keeps the
  structured copy).
  Argument validation is now a
  single recursive validator in `manvi/mcp/schema.go` (type, const, enum,
  required, nested properties, additionalProperties, numeric and length
  bounds, items, boolean subschemas, depth 32), replacing the separate
  `manvi/devcouncil/mcp_schema.go`; under `additionalProperties: false` a key
  matching no declared property and no `patternProperties` pattern is still
  refused (#406).
- OpenAI-compatible streamed tool-call reassembly (`manvi/llm/openaicompat`): `callAssembler` now isolates unindexed parallel calls even before arguments arrive — splitting when a repeated wire ID, non-empty arguments, or `type` arrives alongside a new `function.name` on an already-named opening call (so `llm.RefuseDuplicateIDs` catches repeated IDs on zero-argument calls) while still appending pure name-only continuations — and flushes deferred `ChunkToolCallStart` events for displaced unstarted calls as soon as the next call opens in that slot.
- Unified tool-call admission, repeat/circling accounting, and fail-closed policy recording across top-level and `devcouncil_batch` inner calls (`manvi/agent`), and added a per-turn container failure circuit breaker (`containerBreaker`) that counts consecutive container failures (both zero-run invalid/refused batches and failing batches after inner lookups), marks no-progress and circling, charges `StallCost`, escalates reasoning effort, and trips after `NoProgressLimit` failures to steer the model back to direct lookups.
- Terminal checkpoint (`manvi/cmd/manvi/sensor.go`) now tracks per-turn empty and output-cap bounce flags (`emptyBounced`, `truncatedBounced`, reset when `e.Turn != s.turn`) instead of gating on `e.Bounce == 0`, so a turn that already bounced for verification can still recover once from an empty or truncated response without repeating recovery prompts on the same turn.
- TUI live token telemetry, error-path spend accounting, and persistent task leases (`manvi/session`, `manvi/devcouncil`, `manvi/ui`, `manvi/ui/tui`, `manvi/cmd/manvi`): added `tui.ActionLiveUsage` with monotonic live/committed token tracking on `AgentView` and a host-side observer on `session.StepEnd` and `subAgentMeter` so token counts and the status bar sparkline animate live during busy turns while keeping `AgentView.Apply` blind to `WireOnly()` events; updated `harnessHost.Submit` to emit `ui.KindUsage` for non-zero partial spend on cancelled or failed turns; and added `session.LeaseChanged` (`LeaseChangedData` registered in `session/privacy.go`), wired `devcouncil.LeaseSink` on the root session, projected `session.LeaseChanged` to `ui.KindLease` in `ui.Project`, and updated `AgentView.Apply` to set/clear `Status.TaskID` unconditionally across all four TUI views. A resumed TUI session replays its recorded lease history and then settles every view on the lease the new process actually holds, so an acquisition the earlier run never released is no longer shown as held.
- MCP client (`manvi/mcp`): strictly validate JSON-RPC 2.0 responses by rejecting frames that omit both `result` and `error`, return `"result": null` or `"error": null`, or include both `result` and `error`, and remove empty-page `"{}"` coercion in `paginate` so `CallTool`, `ListTools`, and `ListResources` never fabricate success on malformed replies. Decode and atomically validate JSON-RPC batch arrays (`[...]`) when the session negotiated MCP `2025-03-26`, fail pending calls immediately on invalid batch elements or batch arrays arriving outside `2025-03-26`, and keep ignoring plain non-RPC `[`-prefixed stdout chatter.
- Serve host-plane documentation and CI doc-parity gates: `TestServeContractMatchesGoTypes` now derives the `E_*` error-code catalog directly from non-test `manvi/serve/*.go` AST declarations; `MANVI_UPDATE_CONTRACT=1` deterministically regenerates `OpLimit` and the full `E_*` error-code table in `docs/SERVE_HOST_PLANE.md`; `MANVI_CREDENTIAL_FD` v1 (`accepts_credential_fd: 1`) is documented in `docs/SERVE_HOST_PLANE.md` and `README.md`; `docs/COMPONENTS_AND_HARNESS.md` aligns with `docs/RELEASING.md` (cgo Gusset linking on macOS/Linux, `CGO_ENABLED=0` on Windows) and `crates/README.md` (`crates/dc-*` symlinks); sibling checkout and `replace` directives from `manvi/go.mod` are documented in `README.md`, `docs/SERVE_HOST_PLANE.md`, and `docs/COMPUTER_USE_FOUNDATIONS.md`; and four new doc-parity tests in `manvi/internal/contract/docs_serve_parity_test.go` are enforced in `verify.sh` (13 doc checks).
- OpenAI-compatible streamed tool-call reassembly (`manvi/llm/openaicompat`): extracted a stateful `callAssembler` (`opening` -> `receiving_args` -> `flushed`) that accumulates chunked `function.name` fragments instead of overwriting them, buffers argument-before-name deltas until the name arrives, isolates omitted-index calls and collided wire IDs (`collidedIDs`), preserves exact retained-byte accounting, records duplicate-ID refusals in `llm.DecodingReport.DuplicateIDsRefused`, and mints deterministic session/turn/step-scoped synthetic call IDs (`llm.Request.CallIDPrefix`) with a process-random nonce fallback so consecutive `manvi run --resume` invocations never collide.
- Empty reasoning-only turns now recover cleanly across all `agent.Loop` callers
  and providers: `closeOrBounce` adds a bounded single empty-answer fallback
  with `EmptyBouncePrompt` when `FinalEmpty` is set and no `TurnStopping`
  listener injected a prompt (coordinating with `sensor.check` via shared
  `EmptyBouncePrompt` and `emptyBounced` without overlapping `isNullResponse`
  or double-bouncing), `llm.PrepareHistoryFor` records `MergedAdjacentUser`
  metadata on emptied `llm.Drop` records when coalescing adjacent user messages
  (tracked in `session.RecordProvenanceDrops`), and `llm/openaicompat` separates
  merged `RoleUser` `TextBlock` items cleanly.
- TUI slash commands now dispatch through one context-first command registry (`slashCommands` in `manvi/cmd/manvi/tui.go`) in place of the `runCommand` switch, so every command receives the turn `ctx`. `/map` and `/lease` (`/leases`) return at once on a cancelled turn, so a cancelled `/map rebuild` no longer deletes the index before failing, and a `ruleguard` rule in `manvi/gorules/rules.go` refuses an unexplained `context.Background()`/`context.TODO()` in `cmd/manvi` outside `main.go` (#388).
- TUI approval cards (`manvi/ui/tui`) stay visible and answerable in short panes: 3 to 6 rows get a compact card, and below 3 rows a one-row strip that keeps `esc` live (to deny) even on a guarded card and says when the run is not strict. A digit or `enter` no longer answers an option or reason editor that was not painted, and the `v expand diff` hint shows only when the card has a diff (#386; the not-strict strip is ported from #389).
- File-tool approvals (`manvi/devcouncil`) now carry a bounded unified diff preview for `write_file`, `patch_file` and `delete_file` (at most 80 lines and 16 KiB, read only through the pinned target and at most 64 KiB of it, binary content omitted), and `ui.CleanRequest` sanitizes `Request.Diff` and `Request.Subject`. A preview that cannot show the whole change says what is missing: content past the read limit, an existing file outside the repository, a file the pinned read refused, or a patch shown only as its target and replacement text (#386).
- Workspace mutations now clear repeat counts for other tool calls in the same turn (`manvi/agent`), eliminating false repeat refusals, `StallCost` penalties, and unnecessary reasoning effort escalations during multi-step edit-test and edit-batch-read cycles while preserving the mutating call's own repeat count so consecutive identical mutations still hit `RepeatLimit`.
- Context compaction and overflow recovery (`manvi/agent`, `manvi/session`): added Tier 2 protected-tail relaxation (compacting older tail results and re-compacting wide/medium results down to `compactFloorTight` before touching the newest tool result), Tier 3 durable exchange eviction via a new `session.HistoryEvicted` event replayed deterministically by `session.Log.DeriveMessages` without splitting tool call/result pairs, bounded per-step HTTP 400 context-length recovery (at most 2 retries with calibrator tightening) in `Loop.Run`, and `out.ContextOverflowed` propagation in `Loop.endedByError`.
- The TUI no longer passes the raw `llm.local.max_output_tokens` flag (default `16384`) as a fixed turn bound for local providers, which caused `Capability.Validate` to reject every turn against local servers whose discovered context window was below `32768`. `tuiMaxTokens` now keys off the attached provider name and returns `0` for `"local"` (matching `manvi run`), delegating output capping and clamping to `local.Adapter` while keeping `8192` for hosted providers.
- Terminal checkpoint (`manvi/cmd/manvi/sensor.go`) now bounces empty responses once (`e.Bounce == 0 && !e.Final`) with distinct empty-aware prompts and `VerifyReport` entries for non-truncated reasoning-only turns and output-cap truncated reasoning-only turns, pairing with wire-level user-message coalescing in `manvi/llm/openaicompat` so local reasoning models recover with valid alternating roles instead of exiting silently.
- TUI pointer hit-testing on scrolled surfaces (`manvi/ui/tui`): introduced a
  shared zero-allocation `viewport` helper used by `Dashboard`, `Prompt`,
  `Overlay`, and `ApprovalCard` so vertical scroll offsets stay synchronized
  between `Draw` and pointer clicks/hovers while keeping `Overlay` headers and
  `Dashboard` overflow indicators non-selectable.
- MCP server startup (`manvi/mcp`): connection flights are now owned by the manager rather than the first caller, so a caller whose context ends no longer aborts startup for other waiters (`CloseAll` cancels and waits for them); startup gets its own `startup_timeout_seconds` declaration field (covered by the authorization fingerprint, bounded by 3600), falling back to `timeout`, `timeout_seconds` and a 10s default; and `initialize` now negotiates down on `-32022` as well as `-32602` when the server lists a shared older revision (#377, superseding #366).

- `manvi serve` daemon reliability (`manvi/serve`): consumed armed follow-ups are now deleted immediately after `r.factory` succeeds or fails ambiguously (preventing 128 KiB leaks and lingering `"launching"` state), untaken `r.follows` entries now record `armedAt` and enforce bounded TTL and oldest-first cap eviction, finished jobs now archive compact post-run receipts into a bounded LRU+TTL `r.history` map so `work.runs.managed.continue` retries (including `E_CONTINUE_UNRESOLVED`) and unkept follow-up diagnostics survive unrelated `work.runs.managed.prepare` sweeps without retaining `job.output`, `callbacks`, or `provider` references or blocking `watchIdle`, `work.runs.managed.stop` now consistently returns typed `E_RUN_ENDED` for ended and unknown runs, and `serve.status` additively exposes optional `armed_follows` (omitting message bodies) and `blocked_checkouts` summaries within protocol version 1 (`contracts/serve.ops.schema.json`).

- `serve` assist and enhancement results no longer trust a raw `stop` at the
  output cap: an answer that used its whole output bound is flagged truncated
  (and refused where truncation is not allowed), the same rule the OpenAI-
  compatible stream uses, now shared as `llm.HitOutputCap`.

- A cancelled request no longer keeps serving a stream it already buffered. The
  transport rechecks the context after the accept callback (so a cancelled
  attempt is not recorded as accepted), `transport.SSE` can be bound to a
  context, and the Anthropic, OpenAI-compatible and Gemini decoders report the
  context's error from `Next` and `Response` instead of draining buffered
  frames.

- A Gemini interaction that ends `failed` or `cancelled` now keeps the usage
  it reported, and the stream answers `UsageSoFar`, so a spend-capped run
  charges what the interaction consumed instead of the worst-case reservation.

- A cold stale-span scan of a session log no longer decodes image payloads:
  it reads only the call id of each tool result and skips user messages after
  checking they parse, so a computer-use session's first refresh after an edit
  stops allocating megabytes of image data.
- The socket transport no longer puts a JSON encoder's raw error text into the
  wire message when it cannot serialise an answer; the reason goes to the log
  and the client gets the same generic E_INTERNAL message the stdio path sends.

- `manvi serve` no longer ignores response write failures. Responses go through
  one bounded queue (frames and bytes) with a single writer goroutine, so no lock
  is held across a blocking write; the first write error, or a client that stops
  reading, aborts the session, cancels its in-flight requests, stops lanes from
  running queued mutations nobody could be told about, and (on the socket)
  closes the connection and frees the controller slot at once instead of
  after the disconnect grace.

- `devcouncil_code` no longer withholds every `skeleton` signature: the skeleton
  report's `file` now names the path its items are judged by (an object that
  names no path inherits its enclosing object's, evidence objects excepted, and
  a pathless payload still fails closed). The extended-kind devmap queries also
  refuse an index that is not ready, a disabled capability, or a snapshot
  (database or generation) that changed while the query ran.

- Isolated-worktree sub-agents no longer share the parent's artifact store or
  MCP manager: both are re-rooted at the worktree (a refused state directory
  fails the artifact tools closed), the MCP manager is closed with the child,
  and parent-registered native tools (such as `devcouncil_load_skill` when the
  worktree has no skills) are no longer merged back into the child's registry.

- The rigor verifier client refuses planned paths containing a line break
  (they would be split into two patterns), no longer echoes the verifier's raw
  stdout on a parse failure (byte count only), caps the stderr it does echo at
  512 bytes on a UTF-8 boundary, and the degradation line names every gate the
  client owns (`assert_free_test`, `skipped_test` and `substance` were missing).

- The write-impact summary after `devcouncil_write_file`/`patch_file` now carries
  the index's completeness caveats (`walk_incomplete`, unresolved namesake
  candidates, index coverage gaps) with or without callers, so a call-blind
  zero-caller result no longer reads like a clean one.

- TUI background polarity: a light terminal that does not export `COLORFGBG`
  (Ghostty, Kitty, WezTerm, iTerm2, anything over ssh) was painted with the dark
  theme. `Terminal.Start` now asks the terminal for its background with an OSC 11
  query, bounded to 75 ms and sent only when both ends are a tty, colour is on,
  and neither `MANVI_TUI_THEME` nor `COLORFGBG` already answers; a silent
  terminal costs that wait and nothing else. A reply that arrives late is
  discarded by the input decoder instead of reaching the composer as typed
  text. Salvaged from closed PR #197.
- TUI Inspector below 116 columns: Ctrl+B and `/inspector` used to report
  "inspector open" while nothing was drawn. From 28 to 115 columns the
  Inspector now opens as a centered modal overlay (keys, wheel, click and
  click-away routed to it, Esc or Ctrl+B closes it), below 28 columns the
  command refuses with a warning notice, and a resize across 116 columns keeps
  the tab and scroll and never leaves focus on a drawer that is not drawn.
  Salvaged from closed PR #189.
- Compaction planning and server-side overflow checks now project history
  through the same read-only wire filters as request assembly (stripping
  non-replayable reasoning blocks, stale reasoning, and uncarried
  mid-conversation system notices without logging duplicate drops). Local and
  xAI reasoning sessions and cross-provider handoffs no longer count stripped
  reasoning tokens toward the context budget, preventing premature tool-result
  compaction, KV prefix cache invalidation, and false context-overflow events.

### Added

- Dedicated approval retry and cumulative intervention budgets in `manvi/workflow` and `manvi/computer`: added optional `Limits.MaxApprovalRetries` (`max_approval_retries,omitempty`, defaulting to `Limits.ObservationAttempts`, validated within `1..5`, narrowable-only by overlays) and `State.ApprovalAttempts` (`approval_attempts,omitempty`). `approval_changed` now increments `ApprovalAttempts` and `Actions`, fails with `action_limit` above `Limits.MaxActions`, pauses and fences the broker with `state_changed` at the approval retry cap while permitting operator `resume` after reconciliation, and `computer.Run` enforces `Limits.InterventionSeconds` cumulatively across repeated `AwaitingApproval`/`Paused` entries on the same step until `StepIndex` advances.

- PR orchestration plane (`pr.sync`, `pr.cluster`, `pr.plan`, `pr.execute`) in `manvi serve` and matching native tools (`devcouncil_pr_sync`, `devcouncil_pr_cluster`, `devcouncil_pr_plan`, `devcouncil_pr_execute`). Read-only and dry-run operations delegate locally to `waylode-worktree pr --json`; `pr.execute` / `devcouncil_pr_execute` fail closed unless a verified `plan_hash` and either an explicit `approval_receipt` or an approved `work.decisions` `decision_id` are supplied.
- `docs/04-visual-architecture-guide.html`: added WCAG 2.2 Level AAA (>= 7:1) high-contrast light and dark theme layers driven by `@media (prefers-contrast: more)` and a persistent header contrast toggle (`toggleContrast()` with `aria-pressed` and `localStorage` fallback), explicit accessible inline link styling, `@media (forced-colors: active)` support for Windows High Contrast Mode, and baseline Level AA contrast token fixes across default light and dark themes.
- Sandbox network isolation (`manvi/sandbox`): unified egress mode resolution so zero-value `WorkspaceSpec` defaults fail-closed to `EgressDenyAll` on both macOS Seatbelt and Linux bubblewrap (requiring explicit `EgressOpen` for unrestricted networking), kept `--unshare-net` enabled for Linux `EgressAllowlist`, added host credential-broker Unix socket masking (`/run/user/<uid>`, `/run/dbus`, `/var/run/docker.sock`, `/run/docker.sock`), added an unprivileged Linux network-namespace loopback TCP-to-Unix proxy bridge (`WrapArgvWithNetnsBridge`, `StartLoopbackBridge`), and added an in-process Go HTTP/CONNECT egress proxy (`StartEgressProxy`) enforcing `AllowedDomains`, `DenyRawIPs`, DNS-before-dial SSRF/cloud-metadata checks, header/concurrency/timeout guardrails, and leak-free session cleanup.
- `ui.Event.CallID` (`call_id,omitempty`): `ui.Project` now carries tool call IDs from `ToolCall`, `ToolResult`, `PolicyDenied`, and `PolicyQualified` session records so the TUI and NDJSON consumers can correlate interleaved parent and subagent tool calls deterministically by `(Agent, CallID)` while falling back to same-agent positional pairing when `call_id` is absent.
- Provider-adaptive tool profiles with prompt-cache stability: added operator-scoped `harness.tool_profile` (`minimal`, `standard`, `full`, defaulting to `minimal` for all providers; `harness.dynamic_tools` and `llm.local.dynamic_tools` remain backward-compatible aliases) and `harness.tool_idle_turns` (default `6`, `0` disables eviction). `tools.Registry.SyncToolProfile` preserves active tools across turns and mid-session switches, omits `devcouncil_search_tools` and `devcouncil_activate_tools` under `full`, emits `ActiveSchemas()` with sorted bootstrap tools followed by dynamically activated tools in activation order for KV-cache prefix stability, persists and replays `tool/activated` and `tool/deactivated` events in session logs, and evicts idle extended tool groups at turn boundaries. Classified `devcouncil_git_*` (`git` group) and `devcouncil_dev_inspect` (`dev` group) as extended tools and fixed the initial active predicate to `!t.Extended`.
- `devcouncil_code_extended` Extended tool in `tools.GroupNav` carrying the 9 specialized CLI-backed devmap operations (`blast`, `suspects`, `skeleton`, `literals`, `doc_drift`, `routes`, `api_impact`, `cypher`, `preview`), shrinking core `devcouncil_code` to the 5 `devmap.Client.Advanced` kinds and 6 parameters.
- `tools.GroupWork` (`"work"`) tool group decoupling the 6 `work_*` board tools from `tools.GroupTask`.
- Short-lived verification report cache in `manvi/devcouncil` (keyed by active lease token, git revision, and working-tree diff digest, invalidated immediately on mutating calls and lease changes) so `devcouncil_get_gaps` and `devcouncil_get_next_actions` reuse `devcouncil_verify_task` reports.
- Probe caching for `devcouncil_dev_inspect` (`resolveDevCLI` / `isGoDevCouncilBinary`) keyed by `MANVI_DEVCOUNCIL_BINARY`, resolved path, file size, and modification time, and moved `devcouncil_dev_inspect` from `tools.GroupCore` to `tools.GroupTask`.
- Unified `agents.InstanceManager` tracking, cancellation, and inbox messaging for `devcouncil_spawn_subagents` children alongside `devcouncil_invoke_subagent`.
- Legacy guidance in `devcouncil_search_tools` descriptions for `devcouncil_spawn_subagents`, `devcouncil_graph_query`, `devcouncil_code_dead`, `devcouncil_graph_context`, `devcouncil_get_gaps`, and `devcouncil_get_next_actions`.

- Native desktop broker read-only `cancel` operation: `manvi-desktop` now accepts a `cancel` request targeting an in-flight read-only helper (`probe`, `observe`, or visual `resolve_target`), bypassing the `MAX_HELPERS` gate, terminating the orphaned worker, clearing `session.pending`, and succeeding idempotently for already-completed requests without advancing `session.epoch` or altering cached session state (mutative ops remain uncancellable). `computer.Client.awaitReply` now sends a bounded `cancel` handshake using `context.WithoutCancel(ctx)` when a written read-only worker call is cancelled or times out, and fails closed by retiring the broker if `cancel` fails or times out.
- Credential fd v1: a host can hand Manvi a provider credential without putting it in Manvi's environment, where other local processes of the same user can read it. It writes one JSON object (`{"ANTHROPIC_API_KEY":"..."}`, at most 16 KiB) into a pipe, closes the write end, and passes the read end as an inherited descriptor numbered in `MANVI_CREDENTIAL_FD`. Manvi reads it once at process start, closes it, removes the variable, and keeps the value in memory as the highest-precedence source; it is never put in the environment, so no child inherits it. Any malformed payload exits non-zero without echoing it. `manvi version --json` reports `"accepts_credential_fd": 1`. `anthropic-account exec --no-fallback --credential-fd -- manvi ...` delivers the key this way and leaves `ANTHROPIC_API_KEY` out of the environment.

### Changed

- `devcouncil` ref-guard root-file rollback (`writeRootFile`): replaced the
  predictable `.guard-tmp` `os.WriteFile`/`os.Rename` sequence with
  `os.OpenRoot` + `treefile.Publish` (random `O_CREAT|O_EXCL|O_NOFOLLOW`
  temporary sibling with `ExactPerm: true, Replace: true`) and switched mode
  inspection to `Lstat`, refusing non-regular targets so a planted `.guard-tmp`
  symlink cannot redirect rollback writes outside `.git/`.
- TUI approval card: split `ApprovalCard` into a scrollable body (rule, subject,
  task, reason, and diff preview) and a pinned action footer (decision options,
  multi-select instructions, `stageReason` editor, and non-grantable notice) so
  options and the reason editor stay visible in 80x24 terminals with collapsed
  or expanded diffs. Replaced subject-only paging with unified body scrolling
  via `PgUp`, `PgDn`, and mouse wheel over the body area; gated `markPainted()`,
  `1`–`9`, and `Enter` on full visibility of active controls; added a compact
  pending-approval strip with resize and `Esc` cues for short panes
  (`area.H <= 6`); and guarded queued card promotion in `AgentView.PopApproval`
  against stray `Esc` presses.
- Budget-aware `PostExecute` tool output capping: `Loop.runCall` now computes a
  per-result byte cap from `Loop.Budget()`, static prompt/schema tokens, and the
  tokenizer `Calibrator`, passing it via `tools.View` (and bounding
  `devcouncil_batch` by the same cap). A stateless `PostExecute` listener on
  `tools.Registry` truncates oversized `Result.Text` and `Result.Content` text
  blocks on UTF-8 rune boundaries using shared head-and-tail truncation while
  preserving `ImageBlock` entries, credential scrubbing, and `hygiene` escaping.
  Truncated results clear `Result.OnShown`, so `devcouncil_write_file` continues
  to refuse overwriting files whose read was truncated.
- `tools.Registry`: compiles every tool's `InputSchema` at registration time
  with `github.com/santhosh-tekuri/jsonschema/v6` and validates call arguments
  before handler execution (including `devcouncil_batch` and `devcouncil_script`
  via `Registry.ValidateCall`), rejecting missing required fields, unknown keys,
  wrong types, enum/range violations, duplicate JSON keys, trailing tokens, and
  `null` payloads with concise single-paragraph errors. Every native tool object
  schema declaring `properties` now sets `"additionalProperties": false` (while
  keeping free-form `mcp_call_tool.arguments` and `devcouncil_batch.calls[].args`
  open), enforced by `TestNativeToolSchemasRequireAdditionalPropertiesFalse`.
- System prompt router and built-in role prompts: condensed the five behavioral
  sections (`codebase-review`, `mode-guidance`, `problem-deconstruction`,
  `hardening-stress-testing`, `inquiry-impact`) to concise single-line guidance
  by default (reducing the frontier base prompt from 678 to 454 estimated
  tokens), removed duplicate bullets from `workingMethodSection`, gated
  `subagent-guidance` and artifact mentions on `PromptOptions.SubagentToolsOffered`
  and `PromptOptions.ArtifactToolsOffered`, updated built-in `critic` and
  `research` role prompts to match their read-only and offered-tool
  capabilities, and routed CLI subagent, verification critic, and reflector
  system prompts through `prompt.Assembler` with `session.PromptAssembled`
  logging on child turns.
- Gemini continuation (`manvi/llm/gemini`): stripped human-readable `summary`
  fields from `thought` steps before persisting version 2 `ReplayState`
  (preserving `signature` and unknown opaque fields, while keeping
  `llm.ReasoningBlock.Text` in the neutral message for UI and scrubbing).
  `validateContinuation` now fails closed on legacy v2 journals whose retained
  `thought` summary disagrees with `llm.ReasoningBlock.Text` and rejects
  unrecognized non-text blocks inside `model_output` `content` or `thought`
  `summary`.
- Native desktop broker & computer runner: extended the `Action` wire contract with an optional `recovery_scope` field (formatted as `<recovery_id>:<count>` by the Go runner from `workflow.Command.RecoveryID` and `RecoveryCount`) and keyed broker action deduplication by `(action_id, recovery_scope)` instead of `action_id` alone. Declared recoveries (single or repeated) and their parent step action now coexist cleanly without triggering `action_id_conflict` while keeping `workflow.State.ActionID` unchanged and preserving same-namespace conflict rejection.
- `workflow` / `computer`: `workflow.Compile` and `workflow.DecodeOverlay` now
  reject target `Strategies` ladders that mix semantic and visual rungs, and
  `workflow.Compile` inspects every rung of `Ladder()` to reject visual targets
  in `Recoveries`, non-click steps, and read-effect steps. In `computer`,
  `resolveLadder` enforces `validateVisualPrivacy` before every visual rung and
  post-approval revalidation now resolves via `resolveLadder` so purely semantic
  multi-rung fallback ladders succeed after approval.
- `manvi serve` no longer prepares or modifies its working directory on startup
  or help invocations (no `.devcouncil` creation or `.gitignore` edits even when
  `MANVI_HARNESS_INIT_ENABLED` is unset). `preparesRepository` now uses
  `helpRequested(args[1:])` so non-leading `-h`/`--help` flags before `--` never
  trigger repository scaffolding on any command.
- `llm/local`: reuse runtime identity and llama.cpp `/props` probe results
  across `Adapter.identify`, `Adapter.Survey`, and `Adapter.probeDimensions`,
  and share a single `GET /health` read across models during `Survey` for
  unidentified and LM Studio servers. Multi-model `Survey` now issues 1 request
  for vLLM, 3 for llama.cpp, M + 2 for Ollama, and 5 for MLX or generic
  servers, while keeping `probeMLX` uncached across separate `Dimensions` calls.
- `docs/04-visual-architecture-guide.html`: fixed narrow-viewport horizontal
  overflow (WCAG 2.2 SC 1.4.10) with responsive CSS grid/flex/code reflow rules,
  transformed all four `table.matrix` tables into stacked mobile cards below
  640px with `data-label` field labels and explicit ARIA table roles (WCAG 2.2
  SC 1.3.1), and made the SQLite task-lease `pre.code` block keyboard focusable
  with a visible `:focus-visible` outline (WCAG 2.2 SC 2.1.1 and SC 2.4.7).
- `sandbox.FindSecretPaths`: replaced the single-threaded `filepath.WalkDir`
  loop with a bounded concurrent directory walker and a compiled
  `policy.SecretPathPatterns` pre-filter that rejects non-matching basenames
  and path segments before calling `m.MatchAnyFold`, while preserving exact
  case-folding, Unicode, fail-closed bounds, and deterministic sorted output.
  Added `FindSecretPathsWithOptions`, `SecretWalkOptions`, and
  `DefaultPruneDirs` for opt-in pruning of dependency and build directories
  (`node_modules`, `vendor`, `target`; off by default).
- `manvi/sandbox`: fail closed on unset egress configuration across both macOS
  Seatbelt and Linux bubblewrap. Zero-value `WorkspaceSpec` values now default
  to `EgressDenyAll` (`(deny network*)` on macOS, `--unshare-net` on Linux)
  unless `EgressOpen` is explicitly set (and `DenyNetwork: true` alongside
  `EgressOpen` is rejected). Unknown `EgressMode` values, out-of-range
  `ProxyPort` values, and `EgressAllowlist` with `ProxyPort <= 0` are rejected.
  `BuildBwrapArgs` now returns `ErrUnsupportedLinuxAllowlist` whenever
  `EgressAllowlist` is requested on Linux instead of sharing the host network
  namespace. Added `EgressPolicy.Validate()` to reject unenforceable
  `DenyRawIPs` / `EgressAllowlist` configurations while preserving wire
  compatibility with Waylode's `protocols/isolation/v1.schema.json`.
- TUI session persistence: `harnessHost.persist` now enqueues turn saves onto a
  per-session asynchronous coalescing worker instead of blocking interactive
  turn completion on disk `fsync`. Rapid consecutive turns coalesce into at most
  one follow-up `Store.Save`, clean TUI exit, tab close, and panic recovery
  flush queued saves synchronously via `harnessHost.Flush()`, and background
  save errors surface on the session sink as `ui.KindNotice` events.
  `session.Store` now uses per-session locks so concurrent TUI tabs persist in
  parallel. Headless `manvi run` continues to save synchronously on exit.
- Compaction token counting (`agent.CountRequestTokensFor`, `agent.PlanCompactionFor`,
  `agent.EstimateAfterServerClearingFor`) is now replayability-aware via
  `llm.MessageReasoningReplayable`: reasoning blocks that `llm.PrepareHistoryFor`
  strips for the target provider/model (such as `local` and `xai`), along with
  the 4-token per-message scaffolding of reasoning-only assistant messages
  dropped by that strip, are skipped in place without cloning message slices.
  This prevents premature tool-result compaction, KV cache invalidation, and
  false `ContextOverflow` events on non-replayable reasoning sessions.
- Compaction (`PlanCompactionCalibrated`): added a two-pass tail-breach fallback
  so oversized tool results inside `ProtectedTail` (such as a 256 KiB read on
  step 1 against a 32K local context window) are shortened using a wider tail
  floor ladder (`tailCompactFloors`: 16000, 8000, 4000, 1200, 400, 120) only
  when Pass 1 still exceeds `Budget.Threshold()`. Normal turns and turns where
  Pass 1 suffices leave `ProtectedTail` untouched, and full raw tool outputs
  remain durable in `session.ToolResult`. Deferred `Result.OnShown` commits in
  `agent.Loop` so a `devcouncil_read_file` result compacted before the model
  sees it is not marked as read in full for `devcouncil_write_file`'s overwrite
  guard.
- `devcouncil_script` is now gated behind the opt-in operator switch
  `harness.script_tool` (default `off`, operator scope) and marked `Extended: true`
  so default turns and core-only profiles omit its schema; `harness.batch_tool=off`
  continues to withhold it even when `harness.script_tool=on`.
- MCP tool-name and server-name validation is now unified in `manvi/mcp` via
  `ValidateServerName` and `ValidateToolName`. Slash-namespaced MCP and Open
  Plugin tool names (such as `user-profile/update` and `org/repo/create_issue`,
  matching SEP-986 and MCP 2025-11-25) are now accepted consistently across
  `tools/list` discovery, Open Plugin manifest parsing, and `mcp_call_tool`
  invocation, while empty slash segments, `..` path-traversal segments, control
  characters, shell metacharacters, and `/` in server names remain rejected.
- `mcp_call_tool`: split server-name and tool-name validation (`checkMCPServerName`
  and `checkMCPToolName`) so slash-namespaced MCP and Open Plugin tool names
  (such as `user-profile/update` and `org/repo/create_issue`) can be invoked and
  evaluated against DevCouncil allowlist patterns (such as `mcp_call_tool srv/*`
  or `mcp_call_tool srv/ns/*`), while continuing to reject `/` in `server_name`
  and empty slash segments, `..` path-traversal segments, control characters,
  and shell metacharacters in `tool_name`.
- `llm/local`: Ollama context discovery now reads the runtime window from `/api/ps` (`context_length`) and `/api/show` `parameters` (`num_ctx`) rather than trusting `model_info.<arch>.context_length` (the GGUF training maximum) as a runtime budget. Outgoing Ollama chat requests send `options.num_ctx` matching the resolved window (clamped to the model's training maximum), while non-Ollama servers (vLLM, llama.cpp, MLX, xAI) never receive Ollama-specific `options` or `num_ctx` fields.
- `manvi serve --listen`: `SocketServer` now constructs one persistent `Server`
  instance and attaches each controller via `Server.Attach`, preserving chat
  compaction ledgers, token calibrators, `capability.probe` caches, and
  `graphCache` entries across reconnects and takeovers. Waiting connections
  enter a bounded FIFO handover queue that auto-promotes in arrival order once
  draining completes (and holds a first request briefly during
  `disconnectGrace`), `serve.status` adds `has_controller`, `controller_state`
  (`none`, `active`, `draining`), and `waiting_clients`, and a timed-out
  `serve.takeover` returns an explicit draining error while preserving
  front-of-queue handover priority.
- TUI status bar, dashboard and inspector: removed the segments no session could
  ever show (model provider suffix, task lease countdown, git branch chip,
  context gauge, step counter) and the Info tab's Provider, Branch and Context
  rows. The Info tab's `y` copy text no longer has a `branch:` line. Nothing
  set the fields behind them;
  `TestEveryStatusFieldIsSetByProductionCode` now fails if a `Status` field has
  no production setter.
- `devcouncil_read_file` / `devcouncil_write_file`: a whole-file read whose text
  the credential scrubber changed no longer counts as "read in full" for the
  overwrite guard (the model saw placeholders, not the file's bytes), and it
  drops any earlier read-in-full mark for that path. `devcouncil_write_file`
  then refuses to overwrite that file; change it with
  `devcouncil_patch_file`. `devcouncil_write_file` also refuses, at write time,
  while the file shows redacted, whichever tool showed it (range read, grep,
  batch); the read result says so. The write-impact lookup
  keeps its 8 s cap, now documented with a measurement.

### Fixed

- TUI multi-turn dynamic tool mode: `harnessHost.prepareTurn` now calls
  `s.pipeline.SetDynamicMode(dynamic)` unconditionally instead of
  `s.pipeline.EnableDynamic()` when dynamic mode is on. Activated extended tool
  groups are preserved across turns while dynamic mode remains enabled, and
  disabling `llm.local.dynamic_tools` or switching to a non-local provider turns
  dynamic mode off and restores all tool schemas.

- `manvi serve` managed runs:
  - `Activate` now runs `runs.get` and `runs.started` on a bounded context derived from `job.ctx` rather than the caller's request context, so a client disconnect mid-activation lets `runs.started` finish and caches the receipt for retries while `Stop`/`Close` still cancel activation and abandon the run.
  - Multi-turn continuation runs now reserve output headroom in `drive` when further continuation turns remain and compact prior turn text at safe neutralised boundaries (preserving prior durable claim lines) in `deliver`, preventing a full 128 KiB turn from rejecting Turn 2+ with `E_CONTINUE_LIMIT`.
  - `awaitContinuation` now captures `idleDeadline` once alongside the `idle` timer so refused follow-ups no longer advance `idle_deadline` past actual timer expiry.
  - Consumed `r.follows` entries are now deleted via `consumeFollow` after follow-up activation succeeds and on non-retryable failure or abandon paths, eliminating the per-run follow-up map leak and perpetual `"launching"` status while preserving `releaseFollow` retry on `NoProcessStarted`.
- `manvi serve`: flush `E_BAD_REQUEST` responses immediately for malformed JSON
  lines and requests missing an `id` so live streams do not stall waiting for
  the output buffer to fill or stdin to close. On Unix sockets, waiting
  connections now answer oversized lines with `E_TOO_LARGE` (recovering any
  request `id` from the line head) and ignore empty lines.
### Removed

- `devcouncil_script` and the embedded Starlark script runtime (`go.starlark.net`), shrinking core tool schemas, simplifying `Loop.runCall` and `admitInner`, and removing the 10 ms process-wide heap-polling goroutine. Use `devcouncil_batch` for parallel read-only lookups or standard sequential tool calls for multi-hop chains.


**The 2026-11-23 land** (one entry per landed lane)

- **b25-scriptmem:** `devcouncil_script` is bounded in memory. It ends once
  process-wide heap growth passes 512 MiB (sampled every 10 ms) and refuses to
  start if the runtime cannot report the heap.
- **b25-toolsjson:** `manvi tools --json` prints the native tool catalog as a
  JSON array of `{name, class, description}`, and `manvi tools` refuses unknown
  arguments. `manvi tool` accepts only `--json VALUE` or `--json=VALUE`: a
  misspelt flag or an empty `--json` is refused instead of running the tool with
  `{}`. No exit status changed (0 answered, 1 everything else).
- **b25-bench:** `tools.ChildScope` is the single owner of every bench child's
  environment, temp directory and write roots (the model's shell, the shell
  verifier and both RPC verifier children): an exact-name allow-listed
  environment, a private HOME and TMPDIR under one runner-private
  `mh-runner-<pid>-<rand>` parent. `.env*` files and symlinks in the work tree
  are guard roots under a bounded scan that leaves out `bench/.work` (the model's
  workspace root) and the runner's `mh-runner-*` temp parents. The protocol stamp records
  `shell_env: scrubbed`, so cells run before this report drift. `test_adv_b25.py`
  joins the verify gate; its host-touching probes need `MH_ADV_HOST_PROBES=1`.
- **b26-benchres:** bench: the runner kills every process an episode started, not
  only its process group, and an episode close can report `episode_unverified`;
  provider keys are kept out of every exec-time environment (`run.py` and
  `grid.py` re-exec themselves to drop them); the runner refuses a workspace
  root outside every protected root; a capped `.env` scan refuses the episode;
  the shell profile denies the cfprefsd, pasteboard and notification mach lookups.
- **b32-benchverify:** bench: the checker/worker RPC link of the verifier fails
  closed on a malformed message. A reply without a value, of an unknown kind, or
  with a bad tree, handle or error report, and a request without an integer
  `rid`, ends the checker with the transport exit code instead of surfacing as
  a `KeyError` or `TypeError` that a hidden test's `except Exception` could
  swallow. On the worker, `len`, iteration, `next` and item access on an object
  the checker exported raise a readable `TypeError` rather than ending the
  verification with a transport failure; the checker still serves only call,
  getattr and setattr. The accepted limits (non-builtin equality, checker-side
  truthiness, the short-circuit comparison oracle) are documented in
  `bench/mh/rpc.py` and pinned by `stress_test.py` C6, which also gains positive
  controls for the always-equal payload. No product behaviour or exit status
  changed.
- **b26-storeleak:** `manvi` closes the store client it opens for the lease and
  watch builds, and the `storeguard.NoNewChildren` test helper fails a test that leaves a
  `dcstore` child behind.
- **b26-creds:** a local-provider credential goes only to an address the operator
  named (the refusal says `manvi use local --base-url <addr>`); a user config
  with more than one hard link is refused; `anthropic-account` strips an
  inherited `ANTHROPIC_BASE_URL` and refuses a marker that is a symlink or is
  reached through one; `ui.Sanitize` marks bidi controls, U+2028/2029 and stray
  tag characters and keeps exactly the format runes the render buffer keeps (one
  ZWJ/ZWNJ after a letter, mark or pictograph, and well-formed flag tag
  sequences), so Persian and Indic text is not shown with literal escapes.
- **b26-subject:** approvals show the whole subject and an over-long one is
  deny-only; a key aimed at a withdrawn card is consumed, not applied; the model's
  lease label is stored as `agent:<label>`; each child session gets a
  harness-assigned grantor identity; an override's operation is what the gate
  re-evaluates, not what the caller names.
- **b27-lifecycle:** the TUI exit sweep ends live members of a process group whose
  leader exited unreaped, deciding from one process-table read, and reports
  "signalled but could not be confirmed gone" when the table cannot be re-read
  afterwards instead of "still running".
- **b27-platform:** `GOOS=freebsd/openbsd/netbsd go vet ./cmd/manvi` is clean
  again; a hermeticity test pins that the TUI test helper's registry reads no
  `MANVI_*` variable or config file.
- **b28-refguard (via train/20261122-lanes):** the ref guard passes oids to
  `git rev-list` on stdin, so a repository with tens of thousands of commits no
  longer fails with "argument list too long"; the latency test counts git
  processes instead of asserting a wall-clock ceiling.
- **b28-tuirune (via train/20261122-lanes):** bidi overrides and isolates,
  invisible format characters and stray tag characters never reach the terminal.
  Emoji ZWJ sequences, well-formed subdivision flags and one script joiner per
  cell after a letter or mark are kept.
- **b29-drops:** a contract test ties `maxProtocolRequest` to DevCouncil's
  `maxWorkbenchInput`; session drop reports use the earlier header's
  `trimmed_turns` even without `created_at`.
- **b29-runtime:** `define_subagent` decodes a model's role into a narrow struct
  and refuses unknown keys and data after the arguments object; the warm devmap
  pool is an LRU with idle expiry, keyed by directory identity, and closes what it
  evicts.
- **b29-residue:** the Lean verification deadline is derived from the work, floored
  at 240 s, and a cut-off check reports "could not run";
  `DC_LEAN_KERNEL_TIMEOUT_MS` accepts one leading `+`; rigor next-action wording
  matches DevCouncil's for the gates Manvi maps; the bench-suite count in the docs
  is read from `verify.sh`.
- **b30-tuitext:** window titles and notifications drop bidi and invisible format
  runes by the same rule as the screen buffer; `Buffer.SetCell` cannot store
  control or format runes, a zero-width base or a wide rune in the last column;
  joiners, flag tags and variation selectors after a wide character are painted.
- **b31-tui:** Ctrl+Z turns focus
  and any-motion reporting off and back on, only for the modes that were on;
  Ctrl+\, Ctrl+], Ctrl+^ and Ctrl+_ decode under those names; the transcript is
  bounded in bytes.
- **b31-wrapper:** releasing a sub-agent worktree no longer runs a repository-wide
  `git worktree prune`; the commit check streams `git ls-files` and passes
  exclusions as `^oid` lines so `rev-list --stdin` works on git older than 2.42;
  sub-agent verdict markers are minted per dispatch; `work_create_item` honours
  cancellation while waiting for its lock; `graph_context` sets
  `answer_is_partial` when a file fails.
- **b31-misc:** a kept essential prompt section is labelled as an overrun, not as
  dropped; `notarytool submit --wait` is bounded by `--timeout 30m`.
- **b31-computer:** computer-use masking folds width, case and separators across
  text fields, masks the sensitive input node, adds 16-bit PNG parity, and
  approval takes its own capture; sensitive controls without bounds fail closed,
  while a sensitive control lying wholly outside the captured surface no longer
  fails the capture (`sensitivePixelRect` gives it an empty rectangle). New
  exported `EffectivePolicy`.
- **b31-settle:** one settlement rule decides whether a provider tool call is
  complete (a 0-byte call under length, content_filter or a missing finish no
  longer runs `{}`), with one conformance table; Gemini stops reading the
  undocumented cached-token field.
- **b31-llmops:** budget attempts are owned by a per-process token and a zombie
  owner counts as gone; every admitted attempt of a `Stream` call is kept; `llm/local` backs off exponentially when a server stays
  down; `geminiproxy` records only a request label and an error class and opens
  its capture without following links. **Budget ledgers written by this version
  (records carry `owner` and `owner_start`) are refused by older Manvi binaries
  once the ledger holds a record with owner fields;
  the schema version stays 2.** Upgrade every Manvi that shares a ledger
  together, for example a GitPulse-bundled `manvi` alongside a CLI `manvi`.
- **Land fixes:** `shell_env` is now a pooling key, so bench cells mixing
  pre-scrub and post-scrub episodes refuse to pool; the lease owner of a spawned
  sub-agent is `agent:<sanitised label, at most 48 characters>`, as for checkout;
  `anthropic-account` builds on Windows and fails closed on a marker that is not
  a regular file.

### Added

- **Teams across providers.** A tier may name its provider
  (`llm.tier.basic: gemini/gemini-4-hydrogen`), so one session can run, say,
  an Opus main agent with Gemini scouts. Every provider a tier, fallback or
  team member names is built at startup with its own credential and checked;
  a provider nobody names is never built. Before, a session held only its own
  provider, so a `provider/model` role placement failed with "not enabled
  here" in every real run. The main tier may not name another provider than
  `llm.provider.default`.
- **`llm.tier.roster`: a named team.** `name=tier:provider/model[@effort]`
  entries a dispatching model may choose by name in place of a tier, held to
  the role's ceiling by the member's own tier. Model ids and providers stay
  refused from a model.
- **`llm.tier.<tier>.fallback`.** A child whose provider is rate limited,
  overloaded or unavailable after retries re-runs once on the tier's fallback,
  on another provider, and says so on its result.
- **`devcouncil_debate`.** Two to four read-only participants (tiers or team
  members, on at least two different models) answer a question blind, rebut
  each other for up to three rounds, and a judge who is not told which model
  wrote which answer decides, ending with `DECISION`, `CONFIDENCE` and
  `DISSENT` lines. A judge with no `DECISION` line comes back
  `decided: false`. In the sub-agent group, so no child can start one. The
  native tool count is 55 (54 in a repository with no skills).

- **`work.assist.complete` answers a rejected Anthropic key with
  `E_PROVIDER_AUTH`** (not retryable). Before, a revoked or wrong key came back
  as `E_DEPENDENCY` with only the provider's text, so a host could not tell it
  apart from an outage without reading the message. Only Anthropic's HTTP 401
  carries the new code; a 403, other statuses and another server's 401 are
  unchanged. The message is still the runner's redacted text.
- `harness.exec_containment` (operator scope; `off` by default, `secrets`). With
  `secrets` on macOS, `devcouncil_exec_command` runs under `sandbox-exec` with a
  profile that denies reads of the repository's secret files (DevCouncil's
  `policy.SecretPathPatterns`, enumerated per command with symlinks resolved),
  so `grep -r`, `rg` or a built program can no longer read what a command naming
  the path would be refused. Where `sandbox-exec` is unavailable the command is
  refused, never run uncontained. Refused in a repository `config.yaml`.
  Measured overhead: about 7 ms per command plus about 6.5 ms per 1000
  repository entries. Known gaps: hard links, secret files created outside a
  secret directory mid-command, no per-path allow list; the verify command is
  not contained. Security impact: narrows access only.
- bench: `bench/batching2/` is a pre-registered five-arm study (batch off;
  default; identical repeat; devcouncil_script nudge; serial lookups off) with
  dependent-lookup tasks and a 480-record pointer-chase fixture. At n=120 units
  on Haiku 5.5 the default batching policy cut input tokens by about 70k per
  unit against batch-off (98.33% CI −114k to −29k), and the script nudge cut a
  further 65k against the default (CI −101k to −35k); the serial-lookup refusal
  fired in 15 of 120 default runs and no token effect from it is shown (CI −102k
  to +39k). The pre-registered power calculation underestimated the spread
  (delta SD about 196k, not 34k). `run_batching.py` is now a reusable study
  runner; `bench/batching2` tests run in verify.sh's bench step and are excluded
  from the paper supplement.
- The end-of-turn check now selects the tests a turn's changes reach, through the
  code index's `affected` query, and reports them on `verify.report`
  (`test_selection`, `selected_tests`) and in the bounce text as "selected, not
  run": up to 20 names plus the total, the index generation, and whether the
  index is stale. Selection only: no test is executed, the verdict is unchanged,
  and `MANVI_VERIFY_COMMAND` still runs exactly as before. When the index is
  unavailable, stale, or does not contain a changed file, the report says the
  selection did not run or may be incomplete, never "no affected tests".
- **`devcouncil_script` chains lookups in one step.** A short Starlark script (at most 16 KiB; new dependency
  `go.starlark.net`) whose functions are the read-only lookups `devcouncil_batch` may carry, called by full name
  with keyword arguments, so one call can use the previous call's answer (`json.decode` is available; each call
  returns `.text`, `.error`, `.refused`, `.truncated`). Every call passes the batch's own admission (now one shared
  function, `admitInner`), the repeat ledger, progress accounting and per-call gate-evidence recording under
  `<call id>#<n>`. Bounded by `max_calls` (default 16, at most 32), 1,000,000 interpreter steps, 30 s of wall
  time, 32 KiB per answer and 128 KiB of output; a breach ends the script and keeps its output so far. Hermetic:
  no `load()`, files, network, clock or randomness. A `read_file` inside a script never counts as read for the
  overwrite guard. A step with a script call resets the serial-lookup run. `harness.batch_tool: off` withholds it
  with the batch tool. Native tool count 53 to 54 (53 in a repository with no skills, from 52).
- `bench/batching/`: a paired three-arm benchmark of the batching policy (batch tool off, on with serial lookups off, on with the default) that drives the built `manvi run --json` live and reuses the bench's bootstrap statistics. Pre-registration, tasks, driver, unit tests, raw rows and a results summary are included. No setting or tool changed.

- `devcouncil_write_file` and `devcouncil_patch_file` end their result with a bounded impact line from the code index: up to 10 callers outside the written file, labelled with the index generation and stated stale when the index has not seen the write, or one line saying the check did not run. `devcouncil_code` opens with `index_notice` when the index is behind the tree, naming the paths this session wrote that it has not seen, and hoists completeness fields that are identical on every sub-envelope into one `shared_envelope` (differing values are left in place).

- **Tool offering is operator-settable on every provider.** `harness.core_tools_only`
  and `harness.dynamic_tools` (both default `false`) give any provider the core
  set (about 25 of 46 tools, roughly 4.1k of 7.6k schema tokens per request) or
  on-demand activation; the `llm.local.*` pair keeps working for the local
  provider, and either turns the behaviour on. `harness.batch_tool` (`on`, the
  default; `off`) withholds `devcouncil_batch`, and with it the prompt's batch
  line and the serial-lookup rule. All three change what the agent can reach, so
  they are operator scope: a repository `config.yaml` that sets one is refused at
  startup. Defaults are unchanged: a cloud provider is still offered every tool.
- **Design: shell commands can read repository secret files they do not name.**
  `docs/SECRET_CONTAINMENT_DESIGN.md` records the reproduction (`grep -r`, `rg`
  and a program run by `go run` read `secrets/` in dev posture; only a command
  naming the path is refused), why neither a containment seam nor a callable
  `dc-redact` contract exists yet, and the proposed seam. No behaviour change.
- **Optional hosted web search for Anthropic agents, off by default.**
  `llm.anthropic.web_search` (`off`, the default; `on`) and
  `llm.anthropic.web_search_max_uses` (1 to 20, default 3) add Anthropic's
  server-side `web_search_20250305` tool to requests that offer tools. Both are
  operator scope: a repository `config.yaml` that sets either is refused. The
  query text the model writes is sent to Anthropic and its search backend, and
  results cannot be framed as untrusted by the harness, so the system prompt
  says so while the tool is attached. Searches are priced ($10 per 1,000) and
  reserved against the budget ledger; server blocks and citations are kept in
  the session log's replay state and replayed only while they still match;
  `pause_turn` is continued up to 4 times per turn and then ends unfinished
  (new `llm.StopPause`, exit status 5). Previously a stream containing server
  blocks or `citations_delta` failed to decode.

- **`devcouncil_batch`: several independent lookups in one step.** Up to 16
  calls to allowlisted read-only tools (file reads, grep, find/list, the graph
  tools, git reads, get_diff) run concurrently, at most four at once, and come
  back as one result holding only the lines each call kept (`match`, an RE2
  filter; `max_lines`, default 200). The agent loop expands the batch itself,
  so each inner call passes the offered-set check, the repeat ledger, progress
  accounting and gate-evidence recording exactly as a top-level call does, and
  no inner call becomes a wire message. Calls cannot use each other's results:
  this is batching, not scripting. While the batch tool is offered, the loop
  enforces it: after three consecutive steps of one lookup each (a one-call
  batch counts as one) it appends a note, and the lookup that would make five
  in a row is refused once without running; sent again, it runs. The refusal
  stays out of the repeat ledger and is charged as one step, not a stall.
  `harness.serial_lookups` (`refuse`, the default; `note`; `off`) sets it. It is
  operator scope: a repository `config.yaml` that sets it is refused at startup.
  Inside a batch each call gets the lesser of 32 KiB and what the earlier calls
  left of the batch's 128 KiB, decided as the fold proceeds, so sixteen small
  answers do not shrink each other's room. `read_file` does not mark a file
  read inside a batch; it returns the mark on its result (`Result.OnShown`) and
  the loop commits it only for an answer it showed in full. The tool's
  description names the lookups the surface marks batchable, generated rather
  than hand-listed.
- **`devcouncil_code`: the code graph's explore, impact, trace and affected
  questions in one tool**, through DevCouncil's `devmap.Client.Advanced`. It is
  a core tool whenever a navigator is attached, so a session with a code map
  holds it without activating anything. Source excerpts in the answer pass the
  read gate; an excerpt that names no file is withheld.
- **`devcouncil_read_file` reads a line range** with `offset` and `limit`.
  The reference already documented both parameters; the handler now accepts
  them, and a ranged answer starts with the range and the file's line count.
- **An operating contract in every prompt**: audit first, batch independent
  lookups (only when the batch tool is offered), verify before claiming.
  Essential, in both densities, and held under 120 estimated tokens by a test.

### Changed

- DevCouncil pin moved from `2acef200` to `63ca82ea` (10 commits). It carries
  the policy fix that stops `command.secret_read` treating a search or text
  tool's program (`grep -o 'gh:.*'`, a sed script, an awk program, a jq
  filter) as a file path, which refused that grep as a read of `.env.local`.
  devmap-store 29, dc-store 11 and workbench 17 are unchanged (re-read at the
  new pin), and `backend/contracts` is identical. gusset stays at `19383ad`.

- DevCouncil pin moved from `84b97f0b` to `2acef200` (origin/main; 50 commits).
  DevCouncil's extraction schema moves 101 to 102 and `devmap --version` now
  names the stack lease format (2); devmap-store 29, dc-store 11 and workbench
  17 are unchanged, and the docs schema re-read gate is re-read at the new pin.
  DevCouncil is now dual-licensed `MIT OR Apache-2.0`, so `crates/Cargo.toml`
  mirrors that license for the linked `dc-*` crates (crate_pins_test compares
  it). gusset stays at `19383ad`.

- DevCouncil pin moved from `8286e445` to `84b97f0b` (origin/main; 11 commits,
  none touching `rust/`). Schema constants are unchanged (dc-store 11,
  workbench 17), so no cross-app schema carry is needed, and the docs schema
  re-read gate is re-read at the new pin. The pin carries DevCouncil's Windows
  fixes: a rooted path that is not absolute (`/etc/passwd`, `C:foo`) is outside
  the repository, a tilde resolves to the home directory in the slash spelling,
  the test support finds cargo's `.exe`, and a child that has already exited is
  not reported as a failure to cancel. gusset stays at `19383ad`.

- DevCouncil pin moved from `d938f7f8` to `8286e445` (origin/main; 241
  commits, including the rustfmt fix for two schema-manifest tests that Manvi's
  verify checks). Schema constants are unchanged (devmap-store 29, dc-store 11,
  workbench 17), so no cross-app schema carry is
  needed, and the docs schema re-read gate is re-read at the new pin. No
  vendored contract or linked crate manifest changed. The pin carries the
  dc-redact scaling check that judges cost per byte instead of a 5x wall-clock
  bound, which failed intermittently on macos-latest. gusset stays at
  `19383ad`.

- DevCouncil pin moved from `230bbf04` to `d938f7f8` (origin/main; 37 commits,
  16 touching linked paths). Schema constants are unchanged (devmap-store 29,
  dc-store 11, workbench 17), so no cross-app schema carry is needed. The
  vendored lease contract and its checksum are re-synced, `crates/Cargo.lock`
  gains the new `dc-proc` edges, the docs schema re-read gate is re-read at the
  new pin, and the quiet-tree grep test follows DevCouncil 29cf2dde (an
  untracked nested repository is no longer searched when ignore rules are on).
  gusset stays at `19383ad`.
- Verification runs to a verdict, and `manvi run` reports it. A turn that
  changed files and ended at the step ceiling runs the end-of-turn check once
  more on the final tree; a turn that ended on an error or cancellation after
  changing files is recorded as `degraded` with its reason. New `manvi run` exit
  statuses: `10` (verification failed and the failure still stands) and `11`
  (verification could not run); both were `0` before. A turn that changes files
  only through shell commands with `MANVI_VERIFY_COMMAND` unset now exits `11`.
  A configured verifier that cannot answer (missing binary, timeout) degrades
  the verdict instead of reporting a finding, and the model is no longer bounced
  for it. Event wire fields are unchanged.
- **`devcouncil_write_file` also refuses a file that changed after it was
  read.** The session records a SHA-256 of exactly the bytes a full read showed
  (or that it wrote itself) and compares it with the file on disk before
  overwriting; a mismatch, or a file that cannot be read back, is refused with
  "has changed since you read it". Another writer's addition is no longer
  silently dropped.
- **`devcouncil_write_file` refuses to overwrite an existing file this
  session has not read.** The refusal names the remedy (read it, or patch it)
  and carries no policy rule, because the gate did not make it. A file the
  session wrote itself may be overwritten again. A resumed session and each
  sub-agent start with nothing read. `devcouncil_patch_file` is unaffected: it
  already has to quote the text it replaces.
- The native tool count is 53 (52 in a repository with no skills).

- **The Gemini adapter serves `gemini-4-hydrogen`** (GA 2026-11-12), with the
  limits its model page states: a 1,048,576-token context window and 65,536
  output tokens. Vani triages with it. `gemini-4-carbon` and `gemini-4-argon`
  are not added; their pages were not read.

- `manvi use [cloud|local] [--model ID] [--base-url URL] [--json]`: Manvi's own
  user config as the single cloud/local switch for every host. `use cloud` saves
  `llm.provider.default: anthropic` (and, with `--model`, `llm.tier.main`,
  checked against the Anthropic catalogue); `use local` saves `local` and
  optionally `llm.local.base_url` (an http(s) URL with a host, no credentials,
  query or fragment) and `llm.local.model`. The file is the operator user config
  (`MANVI_USER_CONFIG` or `<user config dir>/manvi/config.yaml`), refused when
  inside the repository; the write is atomic (`0600`), keeps every other line,
  refuses a key written in nested form, and is re-read through the real loader.
  Bare `manvi use` and `--json` report mode, provider and where it came from
  (`default`, `config`, `env`, `flag`), the effective model, what each mode
  would use, and `shadowed_by` for an environment variable
  (`MANVI_LLM_PROVIDER_DEFAULT`, `MANVI_MODEL`, `MANVI_LLM_TIER_MAIN`,
  `MANVI_LLM_LOCAL_*`) that wins over the saved value, never silently. It reads
  and writes no credential. `llm.local.model` is now allowed in the user config:
  it chooses no credential and no endpoint. Documented in
  `docs/CLI_AND_CONFIGURATION.md`.
- `work.assist.complete`: a host-only one-shot completion for the host's own AI
  features (explain a commit, write a commit message, suggest a branch name),
  made by the provider and model the enhancement selection names, so the host
  never holds the credential. Params `{system, user, max_output_tokens,
  dry_run?}` are decoded strictly (system at most 32 KiB, user at most 2 MiB,
  1 to 16384 output tokens; both prompts required outside a dry run); the result
  is `{ok, provider, model, context_window, max_output_tokens, text, reasoning,
  stop_reason, truncated, input_tokens, output_tokens, redactions}`. The window
  and output cap come from the provider's static capability; a dry run makes no
  model call; reasoning is never part of `text`; `truncated` is a stop at the
  output cap. It has its own `assist` lane (deadline `enhancementJobTimeout +
  30s`), at most two calls in flight (a third is `E_BUSY`, retryable) and does
  not use the enhancement runner's generation slot. `redactions` is always 0: the
  enhancement path has no prompt-redaction owner. Optional within protocol 1;
  `contracts/serve.ops.schema.json` declares the op and its types
  (`AssistCompleteParams`, `AssistCompleteResult`) and `contracts/CHECKSUMS` is
  refreshed. The completion core in `serve/enhancement_output.go` is now shared
  (`complete`) and `lanes` gains a per-lane width; enhancement and refinement
  behaviour is unchanged. Documented in `docs/WORKBENCH.md`.
- Follow-up turns for a managed run (additive within protocol 1). The optional
  op `work.runs.managed.continue` takes `{id, request_id, message?}` and delivers
  one follow-up to a run whose previous turn completed, in the same provider
  process and on the same Claude session or Codex thread; without a `message` it
  reads the run's state. It is opt-in per attempt through the new optional
  `max_continuations` (0 to 8) on `work.runs.managed.prepare`: such a run parks
  after a completed turn, recorded as `running`, instead of ending. A message is
  at most 32 KiB, turns are bounded, follow-ups are at least two seconds apart,
  and one is refused while a turn is in flight or after the run ended. A durable
  claim is written to the run's saved output before the message is sent, and an
  ambiguous delivery is reported `E_CONTINUE_UNRESOLVED`, ends the run
  `unresolved` and is never sent again. `ManagedSession` gains `ContinueTurn`;
  `codingagent.Claude` and `codingagent.Codex` implement it, and Claude now
  accepts the `system/init` the CLI repeats for each turn. `max_continuations` is
  refused for a provider without the mechanism before the attempt is claimed.
  A refusal that wrote nothing is retryable only for a turn in flight, the rate
  window or an unknown outcome; a provider's rejection and an unrecognised
  refusal are `E_DEPENDENCY`, not retryable. Codex ignores a late notification of
  a turn it already finished instead of failing the follow-up, and a late
  notification with no meaning no longer makes the session look busy after a
  rejected follow-up.
  Documented in `docs/WORKBENCH.md`; `contracts/serve.ops.schema.json` declares
  the op and its types.
- `manvi serve --listen <absolute path> [--idle-exit 5m]`: the same framed NDJSON
  protocol on a unix socket, so the server and the managed runs it hosts can
  outlive the program that started it and a later host can reconnect and adopt
  them. stdio is unchanged and still the default. The socket is `0600` in a
  directory that is `0700` and owned by the effective uid (created if absent,
  checked and never repaired if present); a symbolic link in either place, a file
  that is not a socket, or a socket that answers is refused; every connection's
  peer uid is read from the kernel and a connection from another user is closed,
  and a platform that cannot read it does not start. One client controls at a
  time: a second connection is answered `E_CONTROLLER_BUSY` (retryable) except for
  `serve.status` and `serve.takeover`, the slot is free again only when the
  previous controller's connection has been served out (its in-flight requests
  get five seconds, then are cancelled), and `serve.takeover` replaces a live
  controller only after that has happened, refusing retryably otherwise. Managed
  runs keep running with no client attached and their output goes to the run
  record as it always did; the server pushes nothing, so there is no backlog. The
  server exits on `SIGINT`/`SIGTERM`, or after `--idle-exit` (default five
  minutes, at most 24 hours) with no client and no live managed run; `SIGHUP` and
  `SIGPIPE` do not end it. New optional ops, registered only in this mode:
  `serve.status` (the server's `owner_id` in the `manvi-{pid}-{nanos}-{token}`
  form, protocol, and the live jobs with their `owner_id`, `session_id`,
  `process_id`, `phase` and follow-up state, so a reconnecting host can adopt),
  `serve.stop_all {wait_ms?}`, and `serve.takeover`. New error code
  `E_CONTROLLER_BUSY`. `ManagedRunner` gains `Jobs`, `LiveJobCount` and
  `StopAll`. Documented in `docs/SERVE_HOST_PLANE.md`;
  `contracts/serve.ops.schema.json` declares the ops and types (a host re-vendors
  it); `contracts/CHECKSUMS` is refreshed.
- Harness specs. `harness.spec` (operator scope, empty by default) selects a
  named spec: prompt sections after the fixed ones, a skills selection, a
  lessons library name and sub-agent roles, from a process catalogue or
  `.devcouncil/harness/<name>.json`. A spec is validated (every problem listed),
  digested, and resolved once per turn by both faces; `prompt/assembled` gains
  `spec_name` and `spec_digest`. A spec cannot set flags, tiers, posture, the
  verify command, fetch hosts, MCP servers or write exceptions, and a role it
  registers is never wider than the session's own tools.
- Host-supplied harness over `manvi serve` (additive within protocol 1). The
  optional op `harness.resolve` takes a `repo`, `named` or `inline` spec and
  returns its sections, roles, a bounded skills listing, a digest and the
  skills it rejected; the host composes `System` from the sections after its own
  essentials. A spec is decoded strictly and validated by the same rules as a
  repository spec, so a flag, tier, posture, MCP, verify, fetch or
  write-exception field, or an Essential section name, is refused with
  `E_HARNESS_REFUSED` listing every problem (`E_HARNESS_NOT_FOUND` when no such
  spec). `chat.prepare` takes an optional `harness_digest` and notes a change as
  one prefix move (`prefix_moved`, `prefix_note`) without disturbing the
  compaction ledger. `work.runs.managed.prepare` takes an optional
  `harness: {kind: "repo"|"named", name}`: the spec's sections are written as a
  delimited block at the tail of the file the CLI reads (`AGENTS.md` for Codex,
  `CLAUDE.md` for Claude) through the gated, pinned writer, before the process
  starts, and taken out again when the run ends however it ends. A block that
  cannot be written aborts the run (`E_HARNESS_MATERIALISE`). The digest is in
  the prepare result and in the run's `effective_configuration` as
  `harness_digest`. The block's lines carry a per-run 128-bit nonce and only
  Manvi's own recorded bytes are ever removed (a block the agent edited inside
  is refused, not guessed at); a record under `.devcouncil/` lets the next
  prepare on the checkout take out a block a dead run left and report it
  (`harness_recovery`); one harness per checkout (`E_HARNESS_BUSY`), and
  `work.verify.task` and `work.scan.gaps` refuse while a block is in the
  worktree. A host that does not see `harness.resolve` in `hello.ops` runs with
  no harness.
- **Managed `agy` sessions get a `gitpulse` MCP server by default.** In
  `manvi serve`, when `MANVI_GITPULSE_MCP_BINARY` (default `gitpulse-mcp`)
  resolves to an absolute path of an executable file, every managed `agy`
  session is given it as an MCP server named `gitpulse`, with no arguments, in
  every mode, `inspect` included; the ACP adapter also gains a stdio flag,
  `mcpServers` forwarding and a graceful cancel/close. **Security impact: this
  widens what a managed `agy` session can reach.** Manvi does not filter the
  server's tools, which in GitPulse's MCP surface include task-board and
  worktree write tools; whether `agy` asks before an MCP tool call is not
  verified. The default is intended (owner, 2026-11-15). To opt out, point
  `MANVI_GITPULSE_MCP_BINARY` at a path that is not an executable file.
- **Managed `claude` sessions get the `gitpulse` MCP server too, and both `agy`
  and `claude` get a `devmap` one.** In `manvi serve`, a managed Claude session
  now receives the same `gitpulse` server a managed `agy` session already did,
  passed with `--mcp-config` (without `--strict-mcp-config`, so the user's own
  MCP settings still load), and both adapters receive `devmap mcp` as a server
  named `devmap` when `MANVI_DEVMAP_MCP_BINARY` (else `MANVI_MAP_BINARY`, else
  `devmap`) resolves to an executable file. Every server is passed in every
  mode, `inspect` and `bypass` included, and Manvi filters none of its tools.
  **Security impact: this widens what a managed Claude session can reach** to
  GitPulse's task-board and worktree write tools, terminal spawn and send, agent
  messaging and `browser_open`, and gives both adapters DevMap's read-only
  code-graph tools. Whether a call asks the operator first depends on the
  agent's own permission mode and is not verified here. Accepted by the owner on
  2026-11-17. To opt out, point `MANVI_GITPULSE_MCP_BINARY` and
  `MANVI_DEVMAP_MCP_BINARY` at paths that are not executable files; the devmap
  one is separate so Manvi's own `MANVI_MAP_BINARY` is untouched. The Claude
  adapter also answers `AskUserQuestion` and MCP form-mode elicitation requests
  the session raises, and cancels URL-mode elicitations without counting them
  against the request budget. That handling is verified against scripted
  stand-ins only: the `AskUserQuestion` answer shape matches the Agent SDK's
  documented `updatedInput.answers`, but the stream-json elicitation frame
  (`subtype`, `mode`, `requested_schema`, the `{action, content}` reply) is not
  in Anthropic's public docs, so it was not checked against the real CLI. An `agy` MCP server with a duplicate environment
  variable name is now refused. The `queue_if_in_flight` serve option from the
  same branch is not part of this change: it changes the serve contract and has
  to land with GitPulse's copy.
- The terminal's tab says what the agent is doing. While `manvi tui` runs, the
  tab title is the one-line mark, a state and the session: `▞▚▞▚ thinking ·
  session one`, with `working`, `writing`, `running <tool>`, `needs approval`,
  `no progress`, `done` and `failed` as the other states, and `(+N)` when more
  sessions are open. Without block characters the mark is `M`. The title is
  written only when it changes and is put back when the TUI stops or is
  suspended. `MANVI_TERM_TITLE=off` keeps the one static title, `manvi`; the
  live title is held back by default in GNU screen and where `TERM` is `linux`,
  `dumb` or unset.
- A progress indicator for terminals that draw one (OSC 9;4): busy while a turn
  runs, paused while an approval waits, error when a turn failed, cleared on
  exit. Left alone it is sent only to Windows Terminal, ConEmu and Ghostty 1.2.0
  or later, and not inside tmux or GNU screen, because other terminals read
  OSC 9 as a notification. `MANVI_TERM_PROGRESS=on` sends it everywhere, tmux
  included, and `off` nowhere.
- The mark moves in the TUI. On the empty screen it unfolds along the ribbon
  when the screen opens, a light crosses it every nine seconds, and a keypress
  sends one. While a turn runs, the working row above the composer shows the
  one-line mark with a light lapping it where the spinner was, and the mark
  goes bold once a turn has gone thirty seconds without progress, as the
  row's label does; it keeps its colours, since the terminal UI has no warning
  colour. The spinner still draws when `MANVI_FX` is off, at 16 colours,
  without block characters, or when the row would not fit the mark.
  `manvi logo` and the session line stay still.

### Changed

- `verify.sh`'s `go test` gives each package's test binary 20 minutes instead of Go's default 10. On macos-latest `./devcouncil` ran 515 s of tests in a passing run and hit the 10-minute bound at 598 s in a failing one, against 189 s on ubuntu-latest, with no single test near the bound; 20 minutes matches the Windows job.
- Managed `claude` sessions start with `--strict-mcp-config`: the operator's own user-level and plugin MCP servers no longer load beside Manvi's (measured on Claude Code 2.1.328: 129 MCP tools without the flag, 2 with it; tools a plugin registers in-process, here two `selfcheck` tools, still appear). The managed preface now says what to do when no `gitpulse_complete_task` tool is attached. Before, `--setting-sources user` brought the operator's gitpulse plugin into every managed session, so `MANVI_GITPULSE_MCP_BINARY` removed Manvi's gitpulse while the plugin's write tools stayed. Managed `inspect` sessions (agy and claude) are given only the read-only `devmap` server; gitpulse, which can merge worktrees, open terminals and edit the board, is no longer attached there. Security impact: narrows what managed sessions can reach; nothing is newly reachable. Owner decisions, 2026-11-19 (ft-4338c851).
- `docs/COMPUTER_USE_FOUNDATIONS.md` gives the four steps for removing or renaming an export Jarvis calls (add the replacement, bump Jarvis's pin and migrate, remove, bump again), and `CONTRIBUTING.md` points at them.
- `--fuzz` names each target that does not reach `MANVI_FUZZMIN` inputs on a line of its own with its count, and `scripts/verify-expected-gaps.json` holds a floor for each of the fourteen that missed it in any of three CI runs (a quarter of the lowest count; one target varied 4.2x between runs). CI accepts the line only at or above the target's floor, so a slow target that gets slower, or a new slow one, still fails. A bench suite's `NOT COVERED:` line is carried into the gate list, and the three tests that need an installed agy, Claude Code or devmap binary are listed as expected skips.
- **`verify.sh` builds Jarvis against the checkout.** A new `checks`-leg step
  runs `scripts/check-consumers.sh`, so removing or changing an export that
  Jarvis calls in `workflow`, `workflow/catalog`, `computer`, `llm/budget`
  or `session` fails the gate instead of passing it (cab5166 and 995027c broke
  Jarvis that way). With no Jarvis checkout beside the repository (or at
  `MANVI_CONSUMER_JARVIS`) the step is reported NOT COVERED, never passed. CI
  clones Jarvis's main for the `checks` leg.

- **CI runs `verify.sh` as four parallel legs.** `./verify.sh --leg NAME` runs
  one slice of the gate (`go-test`, `rust`, `checks`, `bench`; `--list-legs`
  names them), and `.github/workflows/verify.yml` runs one leg per job on Linux
  and macOS, so the gate takes as long as its slowest leg rather than the sum.
  With no `--leg` the script runs every leg in one process, exactly as before.
  Every step belongs to exactly one leg: the node tests fail on a step outside
  every leg region, a leg with no step, or a leg list that differs between
  `verify.sh`, `scripts/check-verify-gaps.mjs` and the workflow matrix; a leg
  that enters no step fails; `--race` is accepted only by `go-test` and
  `--fuzz` only by `checks`. `scripts/check-verify-log.sh` takes the leg, and
  every entry in `scripts/verify-expected-gaps.json` now names the legs it
  belongs to. The nightly `--race` and `--fuzz` jobs run their own leg, not the
  whole gate again. Job names changed from `verify.sh (os)` to `leg (os)`.
- **CI caches save even when the job is red, per leg.** `actions/cache` and
  setup-go's cache save in a post step that runs only when the whole job
  succeeded, so on a red branch nothing was ever saved and every run recompiled
  the lint tools, the Rust workspace and the Go tree. Each cache is now a
  restore and a save step, keyed by leg, and a leg saves only after its own
  `verify.sh` succeeded. The analysis tools are cached too, and `native/target`
  joins the Rust cache.
- **The Windows CI job is bounded and says where its time went.** It prebuilds
  `dcstore`, `dcverify` and `dcgrep` in their own step, runs `go test -json`
  with a 20 minute limit per package, and its summary names every package and
  test that started and never finished (`scripts/go-test-report.mjs`). Each
  gate job's summary carries a per-step time table, and `go-test` adds the
  slowest packages and tests.
- **CI installs ruff.** The bench leg ended `ruff is not installed` on every run
  and the log guard rejected that, so no run could be green. `RUFF_VERSION` was
  already pinned in `scripts/tool-versions.env`; the bench leg now installs it
  with `pipx`.
- **The TUI's transcript, working indicator, status bar and composer are
  redrawn.** Nothing on the event wire or in the key bindings changes; what
  changes is what a frame shows.
  - The transcript is spaced in blocks: what was asked, the work of the turn,
    and the reply, with a blank row between them and none inside the work. A
    thought, a tool call and a decision on a call are a row each. What the
    operator asked is bold behind a `›` mark in the brand's red, on the same
    ground as the rest and with no fill behind it, and is the only row that
    carries a time.
  - A model's thinking is a `Thinking…` heading over its last six rows while it
    arrives, and folds to the one row `Thought for 9s` once it stops. `Enter`
    on it opens it whole.
  - A tool call reads as what was done and to what, not as a tool's name and
    its arguments: `Read reader.go`, `Edited reader.go  +3  -1`,
    `Ran go test ./...`, `Searched for flush( in ui/input`,
    `Ran 3 subagents reader, tests, docs`, `Loaded skill devmap-impact`,
    `Checked out TASK-7`. While it runs it is the same in the present
    (`Reading reader.go`), in the transcript and on the working row. A tool
    with no wording of its own is `Used <tool>`, leading with the argument it
    is about, without its key. An edit's size is the lines it added and
    removed, not counting the lines it quotes around the change; a failed edit
    has none. A file tool's one line saying it did the write (`patched
    reader.go (2148 bytes)`) is not repeated beside `Edited reader.go`; it is
    there when the row is opened, and anything else the tool says is shown.
    The working row gives a long label the width of the row before it scrolls
    it. The mark for a refusal or a failure is `✕`, not the `⛔` emoji, which a
    terminal paints in colours of its own.
  - The palette is the brand's red for the interface, one blue for a file a
    turn changed and for code in a reply, greys for text, and the failure red.
    Green is a line a diff adds, or the count of them, and nothing else. The
    yellow, orange and purple are gone, and so is the green tick: a pass is
    grey, a demotion bold, a pass a grant cleared underlined, an unrun check
    slanted and underlined, at every colour depth.
  - The work of a turn is a step quieter than its reply. A call's row is in
    the secondary text colour, and the one coloured thing in it is a file the
    turn edited, wrote or deleted; in the text colour, every row of the log
    stood level with the answer. A call that has returned, a result that
    passed and a thought share one quiet mark (`•`). A call still running, a
    failure, a grant, a caution and an unrun check keep marks of their own, so
    the marks down the left edge are the exceptions. Without Unicode the marks are words and are unchanged.
  - Nothing is pinned to the top of the screen. What the session is (posture,
    model, branch, context, tokens, grants) is one row under the composer, on
    the screen's own ground and in the quietest text colours, sharing the row
    with the keys of the moment; it was a raised bar across the top with the
    model in bold. A grant, a context window nearly full and a lease running
    out are still drawn strong. The posture is never dropped from that row,
    however narrow. The row that says a run is not strict sits directly above
    the composer. The key row no longer lists `enter send`.
  - The composer's frame is a neutral rule, a step brighter while it has the
    keys. In the brand's red it was the largest red area on the screen, in a
    red close to a failure's.
  - Nothing in the transcript sits on a fill: a code block is set apart by the
    rule down its left edge, and inline code by its colour.
  - No status colour is a fill. The posture is a word (quiet for strict, bold
    for a relaxed posture, the failure red for yolo), not a filled chip; the
    row that says a run is not strict is bold text, not a yellow bar; the
    dashboard's blocked and error states are words.
  - A tool call and its result are one row: the outcome's mark, the call, and
    how much came back (`• Read reader.go · 213 lines`), where a result
    used to print up to 2,000 lines under a row for the call. One line of
    output is shown in place of the count where the row has room. A failure
    says so on the call's row (`✕ Ran go test ./... · failed`) and keeps the
    first eight lines of what it printed, with a `… +N lines` row. Those lines
    are set in behind a rule in the failure red and drawn a step quieter than
    the reply: flush with the calls and in the text colour, each `FAIL` read
    as one more row of the transcript. A failure of one line is said on the
    call's row instead (`✕ Editing reader.go · target not found`). A call that
    failed stays in the present, since `Edited reader.go` would say a change
    was made that was not; a command is `Ran`, because it ran. `Enter` opens
    any of them whole. A call whose result does not come straight after it (a
    policy decision between them, or a second call started first) keeps its
    own row, which then says how it came out: an edit's size if it worked,
    `· failed` if it did not.
  - A refusal is said once. The loop logs a gate's verdict as the decision
    and again as the result handed back to the model, with the same text, and
    the transcript drew both: the reason twice, under two failure marks. A
    result that only repeats the decision above it, or only confirms the call
    above it, now draws nothing. One that carries a grant or an unrun check of
    its own is always drawn.
  - A policy decision names its rule and severity on its own row
    (`… · exec.allowlist (warn)`) where they fit, and an approval its rule and
    path. The turn's usage line reads `18,234 in / 912 out · $0.31 <model>`.
    The session's opening line carries the quick actions at its far edge where
    the pane is wide enough for both.
  - The key row under the composer is the keys of the moment and `F1 more`:
    `enter send`, `tab focus`, `ctrl+p commands`. `ctrl+c`, quit, the dashboard
    and the session switcher are no longer standing hints; every one is still
    bound and listed by `F1`, and `ctrl+c to interrupt` is on the working row
    while a turn runs.
  - A running turn is a working row above the composer: spinner, `Thinking`,
    `Writing`, what a call is doing (`Reading reader.go`) or `Working`, the time it has run, and
    `ctrl+c to interrupt`. It replaces the spinner on the status bar and the
    beam that swept the composer's top edge, and `fx.SweepStyled` is removed
    with it.
  - The status bar no longer shows `✓ ready`. Too narrow for everything, it
    drops whole segments, least important first, instead of cutting the
    session's identity to fit the counters; the posture is never dropped
    and the grant count goes last.
  - The composer's frame carries a word only when the word changes what Enter
    does (`queue follow-up`, `multiline`). The idle `compose` label, the hint
    strip in its bottom edge and the count on every short draft are gone; the
    one hint row is the shortcut bar, drawn in the text colours.
  - A fenced code block is the inset surface and a rule down its left edge,
    with no box. Headings lose their glyph prefixes, list items wrap beside
    their marker, and numbered lists, quotes and rules are drawn as such.
    Inline code and code keywords take the informational colour, not the
    brand's red. The scrollbar is its thumb alone.
- **The mark is the Fold M.** A ribbon folded four times into an M replaces the
  tile with an M knocked out of a 7×7 grid, in `assets/manvi-mark.svg`, in
  `manvi logo` and on the TUI's empty screen. The terminal draws it from
  quadrant block characters at three sizes (19×6, 10×3 and the one-line
  `▞▚▞▚ manvi`), sampled from the same measurements the SVG is generated from.
  `manvi logo --svg` still prints the published asset byte for byte.

- **The DevCouncil pin moves to the workbench schema 17 store** (`d9c7a512`,
  from `c6788883`). Schema 17 adds a cross-repository execution queue, two-way
  GitHub issue sync state, an opt-in confirmed durable outbox and the
  `items.readiness` op. A profile a schema 17 host upgrades is refused by a
  Manvi built at the previous pin, so move every host that shares a profile
  together. `dc-store`'s own schema stays 11 and the devmap store stays 29. The
  pin also brings dc-redact's Google OAuth shapes: a bare `ya29.` access token,
  `1//` refresh token or `GOCSPX-` client secret is now redacted, and blocks
  the commit secret gate, with no label in front of it. The pin then moves on
  to `649094c0`, a layout-only rustfmt commit under Rust 1.100.0: at
  `d9c7a512` the linked crates failed `verify.sh`'s `cargo fmt --check`.
  It then moves to `436aea73`, which clears the ten clippy errors the schema
  17 code had under Rust 1.100.0 without changing behaviour, and then to
  `230bbf04`, where dc-proc's dead-stdin tests wait for the pipe's reader to
  be gone rather than for the child's reap, which on macOS can come first.
- The task board's `inbox` status is merged into `backlog`: five statuses
  (`backlog`, `ready`, `in_progress`, `review`, `done`) instead of six, on
  DevCouncil's workbench schema 16. `work_create_item` creates the agent-proposed
  task in `backlog` and its receipt reports `backlog`; the label, the locked
  title and description and the untrusted trailer are unchanged. The
  open-proposal cap (50 per repository) now counts open `agent-proposed` tasks in
  `backlog`. That does not widen agent access and is stricter than the inbox
  count: a proposal a person parks in the backlog keeps counting until it moves
  to Ready or Done or loses the label. The count pages the whole backlog (20
  pages of 30, so 600 tasks) and still refuses with `count_unavailable` when it
  cannot finish, now saying "backlog". `work.tasks.suggest` and
  `work.tasks.organize` no longer read or name `inbox`; Ready's suggestion
  signal and the `stale_high` rule (backlog only) are otherwise unchanged. The
  vendored `contracts/lease.schema.md` says a refine split becomes a `backlog`
  task, and `contracts/CHECKSUMS` is refreshed to match.
- **Platform change: Manvi's Go modules now target Go 1.27.4, and the minimum
  macOS for Manvi releases rises from 12 to 13.** Go 1.27 no longer supports
  macOS 12 (Monterey), so the `go` line in `manvi/go.mod` names 1.27.4 (the
  redundant `toolchain` line is gone) and the darwin deployment target in
  `scripts/release-build.sh` and `scripts/.dev-build.sh` moves from 12.0 to
  13.0. CI and the release workflow follow `go.mod`. A macOS 12 user should stay
  on the last release built with Go 1.26.
- **macOS native observe and attach read less and settle first**
  (perf1109-observe-cost). One observation now takes two window enumerations,
  two accessibility walks and one screenshot (it took three, three and two, and
  discarded the first screenshot); the returned image is still bracketed by two
  equal walks 150 ms apart, and the window geometry and scale checks are the
  stricter of the two old ones. `attach` now waits, for at most three seconds, for
  two accessibility walks 150 ms apart to be equal before it reports the window
  ready (the deadline is checked after a comparison, never before the first, so a
  slow window whose walks alone outlast it is judged on one pair of walks rather
  than refused unseen); a tree still changing then is `accessibility_pending` (not sent), which
  the host's bounded attach retry already handles, instead of a ready window
  whose first observation then fails with `observation_inconsistent`. When the
  host's ten second attach budget ends first, the error now names the last
  transient reason (still the context error, still not a `BrokerError`). No wire
  field changed, and no screenshot is taken that is not returned. Privacy note:
  attach now reads the full accessibility tree, text values included, at least
  twice and discards it in memory (the fingerprint comparison is all that is
  kept); before, attach read only window metadata. Nothing is logged or stored.
- **Record format change: neutralised agent text is now unambiguous**
  (ft-bf52b840). Every agent-authored string a managed run records is
  neutralised once, at the adapters' `Next`, and rendered so that no input
  can be mistaken for another. This changes how some text looks in run
  output and the `[tools]` snapshot:
  - a literal backslash in agent text renders as `\\`;
  - a bidi, invisible or tag character renders as `\u{XXXX}`, where it
    used to render as `<U+XXXX>`;
  - a C1 control renders as `\u{0080}`…`\u{009F}`;
  - only a byte that is not UTF-8 renders as `\xNN`.

  Tool input stays valid JSON, and approval payloads are unchanged byte for
  byte. Nothing in Manvi parses the old form.
- **Behaviour change: Claude seat routing refuses an unusable HOME that holds
  `~/.claude-accounts`** (ft-30c6322b, 2ac50b8). When HOME is group- or
  world-writable or owned by another user, a pinned checkout was already
  refused. Two cases change:
  - A launch is now also refused when that HOME holds `~/.claude-accounts`,
    because the seats cannot be read to check the default login.
  - The `.claude-account` search now covers every directory up to HOME, so a
    pin placed between the checkout and HOME is no longer missed.

  Under `sudo -E` or an NFS uid mismatch, fix HOME's ownership; there is no
  bypass.
- **The DevCouncil rigor check waits longer when the Lean kernel check is on,
  and names two more findings.** With `DC_VERIFY_LEAN_KERNEL` set to `auto` or
  `require`, the default `dcverify` deadline rises from 30s to
  the Lean step (`DC_LEAN_KERNEL_TIMEOUT_MS`, clamped to 50ms..600s, 180s when
  unset or unparseable) plus 60s, and at least 240s. An explicit timeout still
  wins, and with the variable unset nothing changes. A `runner_hijack` finding
  (a test-runner bypass such as `os._exit`, `os.Exit(0)` or a `TestMain` that
  skips `m.Run()`) and a `lean_tcb` finding (`sorry`, `admit`, `native_decide`,
  an `axiom`, or a metaprogramming escape in a Lean proof) now each get their
  own blocking next action instead of the raw finding message.
- **Rust toolchain moves to 1.100.0** (owner decision 2026-11-12).
  `RUST_TOOLCHAIN` in `scripts/tool-versions.env` and `release.yml` is
  `1.100.0`; `rust-version` is `"1.100"` in `crates/Cargo.toml` (was 1.99) and
  `native/Cargo.toml` (was 1.92). `crates/.cargo/config.toml` and
  `native/.cargo/config.toml` set `registry.global-min-publish-age = "3 days"`
  so a new lockfile entry never resolves a version published in the last three
  days. No script reads cargo's intermediate build directory; the uplifted
  `crates/target/<profile>/<bin>` paths `verify.sh` uses are unchanged.
- **Sibling pins move to the Rust 1.100 DevCouncil and gusset** (owner
  decision 2026-11-12). `scripts/module-pins.txt` moves DevCouncil `d890d437`
  to `9658b687` (Rust 1.100, `rusqlite` 0.41.1, Go 1.27.4 in
  `backend/go_orchestrator`, setup-gusset at `19383ad1`) and gusset `e561435a`
  to `19383ad1` (Rust 1.100, allocator API always on). `crates/Cargo.toml`
  follows DevCouncil's `rusqlite` 0.41.1 (`libsqlite3-sys` 0.38.2 to 0.39.1 in
  `crates/Cargo.lock`), which `TestCratePinsMatchDevCouncil` requires.
- **Behaviour change: plain managed runs now hold their checkout while the
  agent's process group lives** (owner decision 2026-11-06, ft-43e7cb92
  criterion 3). A managed run with no harness block whose Close finds a member of
  the agent's process group still alive (`Exit.GroupLive`), or does not reap the
  agent, used to release its checkout at once. It now holds it as a harness run
  does: every `work.runs.managed.prepare` on the checkout, with a harness or
  without, and every `work.verify.task` and `work.scan.gaps` on the worktree, is
  refused with `E_HARNESS_BUSY`; the refusal says no harness block was written,
  names the run and, once the provider has answered, the live group; and the
  background reaper releases the checkout when a later Close finds the group gone.
  There is no block to restore, so the instruction file is not touched. The hold
  is process memory and ends when `manvi serve` restarts. A plain run whose group
  is gone at close releases at once, as before. The hold covers the tree: a run
  or verification whose directory is inside, or contains, a held one is refused
  too (unrelated siblings are not), and restarting `manvi serve` frees the
  checkout while the group may still be writing it. The `E_HARNESS_BUSY` code is
  unchanged; no change to `contracts/serve.ops.schema.json`.
- `close()` of a managed coding agent gives the process-group wait its own full
  5 s budget, started when the agent is reaped, instead of what was left of the
  one budget the reap wait used: a group that emptied a moment after a slow reap
  was reported live and its checkout held. Its worst case is now 10 s, not 5 s.
- A held run is no longer left `unresolved` for good: when the reaper finds the
  agent's process group gone, it releases the checkout and revises the stored run
  to `exited` with the agent's exit code, through the same `runs.finish` write as
  the first record, and only if the run is still `unresolved`. A Close that still
  carries an error (an `ErrWaitDelay`, say) leaves it `unresolved`, as the first
  Close would have.

- **The DevCouncil pin moves to the workbench schema 15 store** (`1f6d5452`,
  from `7926697d`). Schema 15 admits CI result attention rows (`run_ci_*`),
  which GitPulse records through the Rust store; the Go workbench allowlist and
  therefore `manvi serve` do not offer `signals.record`. A profile a schema 15
  host upgrades is refused by a Manvi built at the previous pin with
  `schema_unsupported`, so move every host that shares a profile together. The
  pin also brings DevCouncil's dc-store late-index fix, dc-proc group-kill
  escalation, the devmap CSR graph sidecar and the zstd advisory updates.
  `contracts/lease.schema.md` (and its `CHECKSUMS` line) follows the pin: the
  lease table gains `worktree_path` and `worktree_id`, with at most one active
  lease per worktree.

- Behaviour change: repository hooks no longer run on any git command the
  devcouncil package starts through `gitSpec`, which includes the commit
  `devcouncil_git_commit` makes. `core.hooksPath` is pointed at the null device
  for each of those children, so `pre-commit`, `prepare-commit-msg` and
  `post-commit` (from `.git/hooks` or a `core.hooksPath` such as `.husky`) do not
  fire; `--no-verify` would have left the last two running. A repository that
  relies on a commit hook to format or lint will not get it from this tool. Git
  started elsewhere (`manvi serve`'s `serve/git.go`, bootstrap) is not covered.
  The reason is under **Fixed**. The same children also run with
  `core.fsmonitor=false`: a `core.fsmonitor` program named
  in the repository's config ran on `diff`, `ls-files`, `status` and `add`
  outside the command gate, and one that reported "nothing changed" hid changes
  from the diff the gates read.
- `manvi run` refuses a prompt on stdin over 1 MiB (1,048,576 bytes) instead of
  running the turn on the first megabyte. The read stopped at the cap with no
  overflow check, so a 1,048,662-byte prompt ran as 1,048,576 bytes and nothing
  said the rest was dropped, which for an instruction at the end meant the turn
  did something else. A prompt of exactly the cap is still accepted; one byte
  more exits 1 with a message naming the cap and the way through, which is a
  file in the checkout that a shorter prompt names (there is no option for a
  larger prompt). `-p` and positional prompts were never read through this
  limit. Documented in `docs/CLI_AND_CONFIGURATION.md` and `manvi run --help`.
- `computer.Run.Send` now waits until the run loop admits the control, at most
  one loop step (for example a 3s pause fence), and returns the run's verdict.
  It returns nil once the control passed the epoch check, `ErrStaleControlEpoch`
  for a control addressed to an old epoch, and `ErrRunEnded` (the same "run has
  ended" text as before, now an exported sentinel) when the run has finished.
  It used to return nil on enqueue, and a stale control was then dropped, which
  left a run waiting on it forever. The signature is unchanged, and it is still
  bounded by the caller's context. An automation pause also no longer publishes
  `Paused` with the epoch from before the fence.
- The DevCouncil pin moves from `1ae3bc15` to `3cfe283c` and gusset from
  `984209b5` to `320c56c2`. DevCouncil's store is now at schema 10 with
  workbench 14: workbench items are the one task source, and the legacy
  `tasks` table is retired when a store is opened. A store or profile written
  by this build cannot be read by a Manvi, DevCouncil or GitPulse that predates
  these schemas. `devcouncil_next_task` and `manvi watch` read ready tasks
  through `ReadyReport(ctx, store.ReadyEnforce)`. The `manvi serve` contract
  adds `work.runs.managed.follow` and `work.runs.managed.wake`.
- The DevCouncil pin moves from `3cfe283c` to `b1a29105` (69 commits), whose
  gusset CI pin is now the same `320c56c2` this repository builds.
  DevCouncil's store moves from schema 10 to 11, which adds the `reviews` table
  and the `review-append` and `reviews` commands that `llm_review` acceptance
  criteria are discharged from. Workbench stays at 14, and the devmap store
  stays at 27, with readers accepted from 25. The linked store client now
  requires a `dcstore` that answers schema 11. `manvi doctor` reports a schema 10
  `dcstore` as store UNAVAILABLE, and a state database that a schema 11
  `dcstore` has opened is refused by a schema 10 one, so install the two
  together. The linked command gate adds the hard rule `command.harness_only`,
  which refuses review recording in agent shells. `contracts/verdict.schema.json`
  now lists that rule, matching DevCouncil at the pin. gusset stays at `320c56c2`.
- The DevCouncil pin moves from `b1a29105` to `782b9f16` (135 commits), and gusset
  moves from `320c56c2` to `e561435` (198 commits, crossing gusset v0.0.3).
  `devmap-extract` moves from extraction schema 97 to 98; `dc-store` stays at
  schema 11 with workbench 14, and `devmap-store` stays at 27 with readers
  accepted from 25.
- Dependabot configuration monitors `/native` for Cargo dependency updates,
  replacing `/crates` (whose members are symlinks into the DevCouncil repository).
- `manvi serve`'s verification critic (`work.verify.task`) now runs on the
  advisor tier, read-only, through the same provider, tier and effort setup as
  `manvi run`. It used to inherit the session's model, bypassing the tier
  profile. With the default profile that is `claude-fable-5-1`, about 2.5 times
  the session model's price per verification. A tier profile or model this
  binary cannot run no longer stops anything at startup: serve starts as before,
  and each verification is refused with the tier error `manvi run` gives.
- The commit tool's secret scan reads only what a commit adds. Binary files, by
  git's own verdict with attributes included, are streamed from the object store
  and searched for known credential values, so a binary copy of a secret is
  refused and a large binary is committed rather than refused for size.
  Credential values are collected from the secret-path file's HEAD and index
  versions as well as the working tree. A limit the agent cannot cure (a line
  over 1 MiB, more than 1,048,576 values, 64 MiB in all, or an unreadable
  working-tree copy) is reported as a `scan_notes` entry on the result and in
  its degraded list, with exact copies still refused by blob id. It is never a
  refusal. Staged content beyond the 1 GiB stream budget or the commit's
  deadline is refused, naming the blob.
- The MCP client's `initialize` is single-flight. A call that times out while it
  is outstanding leaves it running, later callers wait for the same handshake,
  and a late reply is adopted once with one `notifications/initialized`. A
  handshake that ends with the session in an unknown state ends the client: the
  request failed locally, the server answered with a protocol revision this
  client does not speak, or `initialized` could not be written. The Manager then
  starts a fresh server. `Client.Alive` is false as soon as the client is
  closed.
- The pre-turn baseline is recorded beside the first model request instead of
  before it, and a turn's first tool call waits for it. `agent` publishes two new
  events, `ToolsDispatching` before a response's tool calls run and `TurnEnded`
  on every exit of a turn whose `TurnStarting` was published. The end-of-turn
  diff starts from the baseline's index instead of re-hashing the worktree.
  Benchmarks: time to the first request with the sensor attached went from about
  50 ms to under 0.1 ms, and the scoped diff went from 63 to 47 ms.
- `artifacts` exports `ErrPublishedUnsynced` and `NewStoreWithDirSync`.
- `render.Line.Wrap` breaks a word wider than the line in time linear in the
  word. The hard break measured everything it had left at every cut, so a
  160 KB base64 blob or minified-JSON line cost the square of its length: the
  benchmark went from 306 ms to 1.0 ms (no-space) and from 1.19 s to 3.9 ms
  (CJK), on a loaded machine, min of 8 interleaved runs. The rows are
  unchanged: a property test holds it to the previous implementation over
  10,000 random lines at widths 1 to 200.
- A streamed reply that is one long paragraph — a base64 blob, minified JSON, a
  wide table row — is laid out from the last few rows each frame instead of
  from its first byte. The open line used to be wrapped whole, and every row
  put through the gutter again, at every frame. A plain paragraph (no code span
  or bold, long enough that no heading, list, diff or fence prefix can still
  apply) now keeps the rows before its last two in their final form. A marker
  that arrives late, a break, or a resize drops the cache and the line is laid
  out whole, as before. So does a blank other than space and tab (a no-break
  or ideographic space, U+2028, a carriage return), which the wrap breaks at
  but the cache does not model; and rows are not kept while the text ends
  partway through a multi-byte character, whose width is not known until its
  last byte arrives (a tag character or variation selector completes to zero). Per frame at 160 KB, min of 8 interleaved runs at load
  40 to 50: prose 2.03 to 0.12 ms, table row 4.76 to 0.13 ms, base64 367 to
  0.12 ms, minified JSON 369 to 0.12 ms, against the 8 ms frame budget. A
  8,000-delta unbroken prose stream went from 749 to 66 ms and 1.46 GB to
  25 MB allocated; the same stream as base64 from 73.8 s to 66 ms and 124 MB to
  16 MB. A reply broken into lines is unchanged (41.0 to 41.8 ms, same
  allocations). The rows are held to a whole render by property tests over
  random growth with late markers, resizes, two alternating widths and every
  rune class above. `mdState.line` now classifies through `mdState.kind`,
  checked against the previous branches over random input.

### Fixed

- `openaicompat` (`tagFilter`): `<tool_call>` now suspends think-tag filtering
  only outside think blocks (`!inThink`). Previously, an unclosed `<tool_call>`
  mention inside `<think>…</think>` or `<thought>…</thought>` entered
  `inToolCall` mode and ignored closing think tags, swallowing the closing tag,
  visible answer, and any fallback tool calls into reasoning. Tool-call payload
  protection outside think blocks is unchanged.
- **Go 1.27.4 → 1.27.5, for GO-2026-7052, GO-2026-7051, GO-2026-7049, and
  GO-2026-7038.** `govulncheck` found four reachable standard-library
  vulnerabilities under go1.27.4 (three in `net/http` / HTTP/2 and one in
- **Go 1.27.4 → 1.27.5, for GO-2026-7052, GO-2026-7051, GO-2026-7049, and
  GO-2026-7038.** `govulncheck` found four reachable standard-library
  vulnerabilities under go1.27.4 (`net/http/internal/http2`, `net/http`, and
  `encoding/json`), all fixed in go1.27.5. The `go` line in `manvi/go.mod` now
  names 1.27.5, and so do the docs and gate comments that quote it. CI and the
  release workflow follow `go.mod`.
- Security (Windows): `manvi check /etc/passwd` (and `\x`, `C:foo`) was judged
  inside the project and allowed, because `filepath.IsAbs` is false for a path
  that is rooted but names no drive, so the CLI resolved it under the working
  directory. Such a target is now handed to the gate as written and refused as
  outside the root. The same shape in the line that describes a symbolic link
  in a refusal message is closed through the one helper
  (`internal/rootedpath`). The gate half of the same fault was in DevCouncil
  (`NormalizeRepoPath`, `lexicalRepoRel`, `namesRoot`, and a tilde whose home
  directory held a backslash) and is fixed in the pinned commit. No effect off
  Windows.
- Windows port of the `go test (windows-latest)` job, which had failed on every
  run: companion tools are found by their `PATHEXT` extension, a
  locked-memory probe raises the working set before VirtualLock refuses a
  credential (memguard deadlocks otherwise), a missing leaf is no longer wrapped
  where `os.IsNotExist` cannot see it, positions and stored names are slash
  spelled on every platform, `.gitattributes` checks text out with LF, and the
  session store closes its temp file before removing it. A provider closing its
  stdout while being killed no longer surfaces as a provider failure. Tests that
  encoded a POSIX-only fact (mode bits, shell-script stand-ins, `ln -s`,
  names with a quote, `*` or `**`, the sqlite3 shell) are platform-correct, or
  skipped on Windows with the reason named in the test.

- Security (code-graph read gate): devmap's unresolved call-site `receiver`
  text, which is raw source, is withheld when the site's file is a secret path
  or unnamed; call-site samples in devmap prose (`walk_incomplete`,
  `coverage_gap`, notes and degraded reasons) are replaced by the count and
  `[call-site sample withheld]`, in the code tool, `graph_context`,
  test-selection caveats, the verify record and refine citations; identifiers
  and source that merely mention "call site" are left alone, path fields are
  never rewritten, and every withholding is counted. `graph_context` now applies
  the read gate to its input files.
- Security (`harness.exec_containment=secrets`): the profile also denies
  writing, hard-linking, cloning and deleting secret files and renaming,
  unlinking or cloning any directory above one, closing `mv .env y`, `mv cfg
  cfg2` and `clonefile` of a parent directory or the repository root. Deleting
  or moving a tree that contains a secret-named file fails while it is on.
- `devcouncil_batch` stops an answer at the first line that exceeds its byte
  budget instead of showing later lines across a silent gap.
- `devcouncil_write_file` decides whether the read-before-overwrite guard
  applies from what the write actually replaces, so a file that appears mid-call
  is not overwritten unread.
- `manvi run` help no longer says exit 10 covers the step ceiling (that exits
  2).
- devcouncil_write_file now re-checks, inside the atomic replace and immediately
  before the rename, that the file still holds the bytes the agent read. A
  change landing between the overwrite check and the replace is refused with the
  usual "has changed since you read it" message instead of being clobbered.
  devcouncil_delete_file now records the deleted path for the stale-index
  notice, appends the usual impact line when an index is available, and clears
  the overwrite guard, so a re-created file must be read again before it can be
  overwritten.
- devcouncil_script: a tool call freed by the wall-time bound now ends the
  script at that call; before, the next statement could still run and print
  after the bound.
- **The bench verifier no longer takes the candidate worker's word for any check that decides a verdict** (ft-efcc491a, post-hoc review of 808a94a). Before: the import ban was a `sys.meta_path` finder inside the worker, and argument writeback a report from a method candidate code could replace, so a candidate passed `globmatch` by removing the finder and importing `fnmatch` through `builtins.__dict__["__imp"+"ort__"]`, passed `intervals` while appending to its arguments by replacing `_make_wb` (through `gc.get_objects()` or `sys.modules["__main__"]._g`), and could reach `queue` in `concurrency_race` as `sys.modules["__main__"]._g["queue"]` or as `_queue`. Now (`bench/mh/rpc.py`):
  - The ban is an audit hook the worker installs before the candidate's first line. CPython cannot remove one, and this one reads no state a candidate can reach. It refuses the `import` event of every banned name however an import statement, `__import__` or `importlib` spells it (not loader-level calls into `_imp`, which raise no such event; see the loader-level follow-up below), the reading of a banned module's source (so loading `queue.py` by hand fails too), `ctypes` and the sub-interpreter modules, and `gc.get_objects`/`get_referrers`/`get_referents`. `_queue`, `_sre`, `_fnmatch` are banned with `queue`, `re`, `fnmatch`.
  - The worker harness loads no `re`, `queue`, `json`, `base64` or `importlib` (it has its own JSON codec and inbox), so there is no already-imported copy to reach through `_g` or `json.decoder.re`. The `forbid` reply, sent before any candidate line has run, lists anything loaded anyway, and the record names it.
  - `_mh.enforce_bans(names)` replaces the three copied static scans in `globmatch`, `nfa_match` and `concurrency_race`, and also refuses the dynamic spellings (`__import__`, `__builtins__`, `importlib`, folded constant strings). `_queue` is on `concurrency_race`'s list.
  - `!=` on a worker object with no builtin data raises instead of answering True. `bytes`/`bytearray` subclasses are read through the type, not `__buffer__`. An `OrderedDict` is compared in its own order.
  - `cache_invalidation_dist` and `ot_transform` check the candidate against a model held in the checker instead of one candidate answer against another, and `cache_invalidation_dist` counts its trials, so a `heal()` raising `StopIteration` no longer ends the fuzzer with nothing failed.
  - **Not enforceable, and named:** argument writeback. The mutated copy lives only in the worker, so its report is the worker's word. The checker keeps the encoding it sent, fails a run whose report is withheld or malformed, and counts mutations itself (`arg_mutations`). A worker that mutates an argument and reports a pristine copy is not detected, so every verification record that relied on a report lists `writeback` in `unenforced` (and the episode log's `verify_record` carries it). The record also carries `bans` and, in the raw verifier output, `[UNENFORCED: ...]`.
  - A passing checker whose report never arrives is scored fail.
  - **Follow-up, loader level (fix/bench-imp-bypass):** the sentence above, that the hook refuses a banned import "however it is spelled", was false for loader calls. `_imp.create_builtin` raises no `import` event, so a candidate that built the strings `_imp`, `_sre` and `create_builtin` at run time (the static audit only sees constants) loaded `_sre`, the C half of `re`, and passed `globmatch` with an empty `unenforced` list; the same held for `BuiltinImporter.create_module`, `_frozen_importlib._imp`, a pristine `_imp` handed back by `create_builtin("_imp")`, `_imp.get_frozen_object("runpy")` and `_imp.find_frozen("runpy", withdata=True)`. Now the worker replaces `_imp.create_builtin`, `init_frozen`, `get_frozen_object` and `find_frozen` with stubs that hold no loader function and ask the audit hook to do the load (event `mh.loader`); the hook refuses the banned names, the escape modules and the interpreter's own import machinery (`_imp`, `_frozen_importlib*`), and `sys._current_frames`/`_current_exceptions` are refused so another thread cannot read the hook's frame. **Not closable in CPython, and named:** the real `create_builtin` sits in the hook's frame while a load runs, so a candidate whose `__del__` finalizer the garbage collector starts inside that call can read it with `sys._getframe` and load a banned builtin module (verified: `_sre` obtained, verification passed). Every verification record of a task with a ban therefore carries `import-ban: loader: ...` in `unenforced`, with the `[UNENFORCED: ...]` line in the raw output. The ban is no longer described as airtight anywhere. Tests: `stress_test.py` "loader-level load" (7 of 10 candidates got their banned module before this change; `_gcd_import`, `init_frozen` and the `FrozenImporter` load of `runpy` were already refused, the last two only through the `importlib.machinery` ban, and stay as regression guards).
  - **Follow-up, second adversarial review (same branch):** (H1) `os.execv` replaced the worker with a fresh interpreter that has no hook (the macOS profile denies fork, not exec; the Linux one allows fork); the hook now refuses the audit events `os.exec`, `os.fork`, `os.forkpty`, `os.posix_spawn`, `os.spawn`, `os.system`, `subprocess.Popen` and `_posixsubprocess.fork_exec` (names checked against the CPython audit events table and by running each call under a hook). (H2) the banned-source read check was a substring test on the path, so a relative path after `chdir`, `QUEUE.py` on a case-insensitive disk, or a symlink under another name imported as an alias loaded `queue.py`; the hook now also stats the opened path and refuses a match with the (device, inode) of any source, compiled or extension file of a banned module, taken before the candidate runs. **Named, not closable:** the stat and the open are two steps, so a symlink re-pointed by another thread between them still reads a banned source (`import-ban: source read` in `unenforced`). (M1) `concurrency_race`: a watcher or churn thread that raised (an `int` subclass whose comparison raises) died silently; thread failures and a watcher that never sampled now fail the test. (M2) `ot_transform` had no oracle for `transform`: a transform that threw both inserts away passed; the checker now holds SPEC.md's transform and compares the candidate's answer op for op. (M3) `ast_transformer` banned `re` in a local scan only, so a helper module could import it; it now runs the static audit through `_mh.enforce_bans(..., runtime=False)`. The audit hook is not armed there because the worker's own asyncio imports `re`; the record names `import-ban: runtime` as unenforced. (M4) not fixed, named: the worker's profile re-allows the temp directories for every tool, and files written there outlive the verification (`worker-temp` in every record). (L1) writeback of container keyword arguments, of containers nested in a tuple or frozenset argument, and of the arguments of a call that raised is now counted and named in `unenforced`. (L2) a transport `_Fatal` now ends the process when it is constructed (in the real checker and worker), so an `except BaseException` around a callback cannot swallow it. (L3) the static audit refuses `.pyc`, `.so`, `.pyd`, `.dylib` and `.dll` anywhere in the sandbox, including under `__pycache__`. (L4) C6 probes that build every name with `chr()` (which the static audit does not fold) test the hook on its own. The `stress_test.py` in-process endpoints' deadline went from 20 s to 1800 s: it ran from construction and expired once the suite had grown.
  - In `stress_test.py`, the two C6 assertions that `!=` on an opaque Proxy is true now assert that it raises (the `==` assertions are unchanged), and the C4 exfiltration payload tolerates the refused `gc.get_objects` and also reads the worker bootstrap's own variables, with a new assertion that the heap walk is refused.
  - Tests: `stress_test.py` "C6 verifier redesign", each of which failed before this change (34 failures on the previous code).

- `computer.AttachFocusedReady` no longer cancels the attach it is waiting for (perf1109 H2). Its ten-second budget now limits when a new attempt may start; an attempt in flight when it ends is allowed to finish, within a further 15 seconds (the broker gives its helper 12). The budget used to cut off a slow attempt, and an attach cancelled after it reaches the broker retires the broker, so an application whose accessibility tree never settled lost its broker instead of getting `accessibility_pending`. A caller's own cancellation still interrupts an attempt, and the error now says which attempt was interrupted and keeps the retirement it caused (M1). `accessibility_pending` is reported as a tree that was not ready, which is also its meaning on Linux (M2). Callers should not wrap the call in a deadline shorter than its 25-second bound; Jarvis's three 10-second wrappers are removed in Jarvis.
- CI's gap guard (`scripts/check-verify-gaps.mjs`) kept reading after a gap whose message wraps onto further lines; it used to stop there, so every gap printed after it went unchecked.
- `bench/stress_test.py` C6 probes the harness by its own pid as well as `getppid()`. Under bwrap `--unshare-pid` the parent is the namespace's init, which drops a signal from inside without an error, so the old assertion failed on Linux without saying anything about the harness. Fork denial is checked on macOS only and named NOT COVERED under bwrap, which has no seccomp filter. `bench/test_tools.py` L7 finds the backgrounded sleeper by a unique command line in the host's process table instead of the pid echoed from inside the sandbox, which under bwrap named another process and failed with EPERM, and first checks the sleeper was running.
- `manvi run --approve-fd N` refuses a descriptor that is already close-on-exec when the argv pre-scan first claims it. Such a descriptor cannot have come through exec, so this process opened it itself; on a Linux runner with `--approve-fd 3` left closed, that was the cgroup file the Go runtime opens at startup, a regular file that passed the type and epoll checks, and the run read approvals from it (`TestApproveFDClosedDescriptorIsRefusedAtStartup` failed on every Linux CI leg). The later claims stay idempotent. Security impact: narrows what is accepted as the approval channel; nothing that a host can pass is newly refused.
- Defects in how the TUI drew a transcript and the dashboard, each now held by
  a test in `manvi/ui/tui/cleanui_defect_test.go` that fails against the
  previous code.
  - A model's thinking was one transcript entry per streamed chunk, so a
    sentence broke across rows wherever the provider cut the stream. It is one
    entry, as a reply is; a sub-agent's is kept apart from the session's own.
  - A `- item` in a reply was drawn as a line a diff removed, in the danger
    colour with its inline markup left as backticks: a diff was recognised
    anywhere, ahead of a list. It is recognised only in a fence marked `diff` or
    `patch` and in tool output from its first hunk header on.
  - What the operator asked was one row cut at the pane's edge. It wraps.
  - Tab-indented code was drawn flush left, in a reply's code block and in a
    tool result alike: the buffer drops a tab as it drops every control
    character. Tabs are expanded to four-column stops before they are drawn.
  - At 60 columns the status bar showed the posture, an ellipsis and a row
    of counters, with the model gone.
  - Every turn end was a transcript entry with no body: a bullet on a row of
    its own.
  - A `--- FAIL: TestX` line of test output was styled as a diff header.
  - Tool output was read as markdown, so a `# comment` in a script a tool read
    was drawn as a heading with the `#` removed.
- A folded transcript entry kept only the outcome's marker in its gutter. It
  now also prints what qualifies the outcome (the grant that cleared it, the
  rule the posture demoted, the checks that did not run, the settings off
  default), as an open entry does.
- The dashboard's activity column read `just now ago` for a session active in
  the last second.

- The `ps` listing the test-support store guard (`internal/storeguard`) runs to
  find leaked `dcstore` children started with a nil `Env`, so it inherited every
  provider credential in the test process's environment, and
  `TestNoChildInheritsThisProcessEnvironment` failed on it. It now gets
  `childenv.Inherit()`, as the CLI's own `ps` listing does.
- **Go 1.27.3 → 1.27.4, for GO-2026-6859.** `govulncheck` found a reachable
  standard-library vulnerability under go1.27.3: an HTTP/1 server crash in
  `net/http` caused by a `MaxBytesReader` header race, fixed in go1.27.4. The
  `go` line in `manvi/go.mod` now names 1.27.4, and so do the docs and gate
  comments that quote it. CI and the release workflow follow `go.mod`. Manvi's
  own exposure is the `geminiproxy` server and test servers; the gate fails on
  reachability regardless.
- The shell ref guard now snapshots the main worktree's own refs
  (`refs/worktree`, `refs/bisect`, `refs/rewritten`) when the root is a linked
  worktree, and no longer skips a prunable-looking admin directory that still
  holds a ref git resolves (`worktrees/<id>/refs/<ns>/x`): such a directory
  refuses the command, and one a command creates blocks it as `ref.unscanned`.
  Before, a leaking commit parked there could be pushed. `ref.unscanned` is the
  guard's own rule id and is not in the `contracts/verdict.schema.json` enum
  (that enum mirrors DevCouncil's policy rules); anything filtering ref-guard
  blocks on `path.secret` must also match `ref.unscanned`.
  The guard also reads the files git resolves as refs by name (`ORIG_HEAD`,
  `FETCH_HEAD`, `MERGE_HEAD`, `CHERRY_PICK_HEAD`, any root name a command makes
  with `git update-ref` or a redirect, and nested ones like `foo/bar`) in the
  root's git directory, the common one (`main-worktree/NAME`) and each linked
  worktree's (`worktrees/<id>/NAME`); each object id on a line counts. A leaking
  one is put back (removed, or rewritten with the exact bytes it held) and
  blocked as `path.secret`. Ids are read as git reads a loose ref (the
  repository's own hash length); an id naming no object is judged when the
  object appears; directory symlinks in a git directory are followed (with a
  cycle check and bounds); reftable repositories are covered through
  `--include-root-refs`. A leak that cannot be put back (it sits behind a
  symlink) blocks that call and every later one until it is gone. A HEAD a
  command creates in an admin directory it also creates is removed. Still not
  read: files below `objects/`, `logs/` and `modules/` of a git directory,
  which git also resolves by name.
  The guard also refuses, before the command or (for one a command makes) as
  `ref.unscanned` after it, the admin-directory shapes git resolves refs
  through and the snapshot does not read: a file below an admin directory's
  `refs/` outside the three per-worktree namespaces
  (`git update-ref worktrees/<id>/refs/heads/y`, the root's own admin directory
  included), or below its `worktrees/`; a link or other non-directory entry
  under `.git/worktrees` (a symlink, or a junction on Windows); and an admin
  directory with a `HEAD` and no `gitdir` file, which `git worktree list` omits.
  Before, a leaking commit parked in any of them could be pushed. There is no
  rollback for these: the file stays, and every later command is refused until
  the operator removes it, and a leak committed in the same command as one of
  them is not rolled back. `ref.unscanned` blocks only the call that caused it
  (the unscanned tip joins the next call's baseline, and a restart or a
  sub-agent registry starts with none); its message now says so instead of
  claiming the block stays. After a rollback the leaking object is still in the
  object database, and a push of it by its raw id on a later call delivers.
  These residuals are tracked by card ft-fec1ac5b.
- `devcouncil_grep` under a concurrent writer. Closed: a name that exists only
  while the engine walks (a hard link to a withheld file such as `.env`, made
  just before the search and removed just after, in an existing directory, in a
  directory made for the search, or to a case-variant withheld name) used to
  turn a pattern the withheld file matched into "the tree changed under the
  search repeatedly" while a non-matching pattern got a normal withheld answer.
  Matches in a name the listing did not hold, or held as withheld, are now
  dropped from the reply before the results are merged and cut to the limit, so
  both patterns get the same reply, the withheld content is not in it, and a
  dropped match no longer takes one of Manvi's own result slots. The same drop
  keeps a withheld file's content out when the search target directory is
  renamed and a symlink put in its place. A symlinked alias never leaked,
  because the engine does not follow links. Also fixed: a legitimate file
  created in an empty directory during the search was searched and counted but
  its match silently dropped on the stamp fast path; every directory under the
  search path is now stamped, so the call relists. Still open, and not claimed
  closed, because the engine's answer is computed over a walk that includes
  names the listing did not hold: a withheld file's matching lines that sit
  inside the engine's own per-search cut (the whole-tree search, or a sub-search
  that also reads a withheld file) displace listed matches, which discloses how
  many of its lines matched, as a count; `files_searched` and the skipped counts
  move with the transient name and the class of the file it links to; and a
  listed name swapped for a hard link to a withheld file only during the
  engine's read returns that file's line (this predates the change). All three
  need the engine to search only the listed set and verify each opened file's
  identity.
- `devcouncil_grep` counts the files the engine walked against the listing. The
  engine accounts for every regular file it walks in `files_searched`,
  `files_pruned` or a skipped count, and the listing counts the same walk, so a
  search that walked more files than the listing held (less the refused ones)
  treats the tree as moved and runs the attempt again; after three attempts the
  call ends in "the tree changed under the search repeatedly; retry". This
  closes a name the listing did not hold that took a result slot or moved the
  counts with the class of file it linked to: a matching and a non-matching
  pattern now get the same reply. The accepted cost (owner, 2026-11-17): benign
  churn during a grep, such as an editor's atomic save, can end in that retry
  error instead of a silently dropped match. Not closed, and still needing the
  engine to search only the listed set and verify each opened file's identity
  (cards ft-c85799c6 and ft-ac7a93f4): a listed name swapped for a hard link
  only while the engine reads it; a transient name hidden by the slack that
  too-large, unreadable or unrepresentable files the listing skipped leave in
  the count; and a transient name that replaces a removed listed file, which
  keeps the count unchanged.
- `native/` locks `rustix` 1.1.6 instead of 1.1.4: RUSTSEC-2026-0486 (xattr
  functions mark unwritten bytes as initialized given a zero-length buffer) is an
  unsound advisory, and verify denies unsound crates in `native/`. Lockfile only;
  no Manvi code calls the affected functions directly.
- A managed run parked between turns noticed its provider process dying only when
  the ten-minute idle budget ran out, and then recorded the run as `completed`.
  `ManagedSession` has a `Done` channel, closed when the process is reaped
  (`codingagent.Claude` and `codingagent.Codex` return their connection's), and
  the parked wait selects on it: the run ends as `failed` at once, with the cause
  as its reason and a note in its saved output, and a follow-up claimed in that
  instant is answered `E_RUN_ENDED`.
- `work.runs.managed.continue` gave the rate window back for every refusal, so a
  host retrying one that cannot succeed (`E_DEPENDENCY`, `E_CONTINUE_UNSUPPORTED`)
  was never rate-limited and added a note to the run's saved output per attempt.
  The window is now restored only for a retryable refusal; the others are turned
  away with `E_CONTINUE_RATE` before the provider and the record.
- `desktop-core` in `native/` compiles against `sha2` 0.11.1 (`sha256_hex` helper
  formats `hybrid_array::Array` digests without relying on `LowerHex`).
- Closing a managed coding agent now kills and confirms its whole process group
  on unix. The agent already led its own group, but the kill rode on `Wait`
  being pending, so once the agent had exited, a grandchild that redirected its
  stdout and stderr away (a backgrounded dev server, `nohup ... &`) kept running
  in the checkout while `close()` reported the agent reaped with no error. The
  group is now killed the moment the agent is reaped (and only if a probe just
  showed it has a member, since an empty group's number may belong to someone
  else), and `close()` waits within the existing 5 s budget for it to be empty,
  returning an error beside `Reaped: true` if a member is still alive, so the run
  is recorded `unresolved` rather than `exited`. A grandchild still running when
  the agent exits (a `git` process, say) is therefore killed, which can leave
  `.git/index.lock` behind. A harness run whose group is still alive
  (`Exit.GroupLive`) is treated like an unreaped agent: its block stays in the
  checkout, the checkout is held, the refusal names what Close last said (which
  group), and the reaper releases it when a later close finds the group gone.
  Plain runs keep today's behaviour. A descendant that left the group with
  `setsid` is out of reach, and a zombie it leaves in the group without reaping
  it reads as a live member, so such a checkout stays held until that parent
  exits or `manvi serve` restarts. Off unix `close()` behaves as before until the
  DevCouncil pin provides a Windows Job Object.
- An agent with a write lease can no longer rewrite the files that become its
  next prompt or its tool surface. `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`,
  `mcp.json` and `.mcp.json` at any depth, the `.claude`, `.cursor` and
  `.agents` skill roots, and plugin manifests under the plugin roots MANVI
  discovers are refused as `path.restricted` under every posture, yolo
  included, through file tools, `serve`'s `policy.check.file` and the
  command plane, and through hard-link and symlink aliases of a root prompt
  input. Reads are unaffected. A host's `internal` write is still allowed. The
  DevCouncil pin moves from `782b9f16` to `84a9b35e`, which is `782b9f16` plus
  that policy change only; no schema or verdict-contract change. Residuals the
  rung does not model (interpreters, `sh -c`, archive extraction, history-
  rewriting git commands and directory-level copies) are listed in
  DevCouncil's `gate/zadv_prompt_input_test.go`.
- The session privacy scrub now rewrites JSON object keys as well as values. It
  walked structured payloads with `for key, value := range obj` and passed only
  the value to the scrubber, so a secret that sat in a key (a map keyed by
  token, a URL carrying one, in tool-call arguments or any other event) reached
  the session log, the saved file and the next provider request whole. Keys go
  through the same scrubber as values, so a key-only rewrite counts as a rewrite
  for `RestoreSensitiveLog` and the signed-reasoning drop. Keys that scrub to the
  same name are all kept: the entries are taken in byte order of their original
  keys and a later one gets `#2`, `#3`, ... after the name, so the result is the
  same on every run and scrubbing it again changes nothing. Structural keys
  (`kind`, `message`, `provenance`, ...) are never renamed: the session's own
  field names, read off the payload types in one place (`schemaKeys`), keep their
  names even when a watched value equals one, and so do they under an unarmed
  credential scrubber, whose `Clean` answers every text with one notice and would
  otherwise have given every field of every record the same name. Inside a tool
  call's `arguments` the keys are the model's and are scrubbed like any other
  text. Finding the next free `#n` is linear in the number of colliding keys
  (it restarted at 2 for each, which took 19 s for 16,000 keys). This narrows
  what is stored and sent; it widens nothing.
- A `Retry-After` of 9223372037 seconds or more no longer becomes a short
  backoff. The delay-seconds value was multiplied by `time.Second` unchecked, so
  it wrapped negative, and a value beyond int64 failed to parse and was treated
  as absent. Both now saturate and meet the `MaxRetryAfter` ceiling. The jitter
  added to a server's time saturates too (an operator-set `MaxRetryAfter` near
  the duration limit wrapped to an instant retry), and `RetryPolicy.Jitter` is
  held to its documented [0,1]: a larger value stretched a bounded wait and a
  negative one shortened the server's time.
- The SSE reader is hardened after review. A source that returns nothing for
  ever no longer spins the reader (it reports `io.ErrNoProgress`, as the
  buffered reader under it does, and a zero-length read returns at once); a byte
  order mark is a mark only at the start of the stream, so the preflight's
  `FrameFields` no longer strips one from a later frame and `PreflightStream`
  skips only the stream's opening one; and bare-CR handling no longer copies
  CRLF streams byte by byte (a CR before an LF is left alone and a bare CR is
  overwritten in place), cutting the cost of CRLF framing several-fold.
- Gemini's opening-frame judge now reads frames through the same field parser as
  the stream, so an opening `error` frame that arrives CR-framed or after a BOM
  is retried like the LF-framed one. `isPreamble` and `errorInFrame` split lines
  on LF themselves and saw one glued line.
- The SSE reader now follows the event-stream grammar for line endings and the
  byte order mark. A stream ended its lines with CRLF or LF only, so a body
  framed with a bare CR was one unterminated line that never dispatched until
  the 32 MiB frame cap, and a leading UTF-8 BOM glued itself to the first field
  name (`BOM + event: message_start` arrived nameless). A bare CR now ends a
  line (CRLF stays one ending, however the chunks split it) and a leading BOM is
  dropped. The stream preflight reads the opening frames with its own splitter,
  which had the same gaps: `SplitFrame` and `FrameFields` now agree with the
  reader, so an opening `overloaded_error` in either framing is judged and
  retried. `event: ping` frames and `: ping` comments were already handled and
  are now pinned with fixtures.
- A server's `Retry-After` now carries jitter. `RetryPolicy.delayFor` returned
  it verbatim, so every client a provider rate-limited together was told the
  same value and came back in the same instant; only the computed backoff was
  jittered. The delay is now the server's time (still bounded by
  `MaxRetryAfter`) plus up to `Jitter` (20% by default) of it, never earlier.
  The spread is added after the ceiling, so the longest wait is the ceiling plus
  its spread and clients told something larger do not all land on the ceiling.
- A response that arrives in the same instant as the response-header timer is
  no longer thrown away. `Client.send` read `timer.Stop()` returning false as
  "the timer won": a 200 that `Do` had already returned was closed and reported
  as `ErrHeaderTimeout` and retried, and when `Stop` had not reported a fire the
  callback could still cancel the context under a body the caller already held
  (`send` returned no response and no error at all in the first case). The
  callback and `send` now take one claim under a mutex; a response that wins is
  kept and a mute request is still a typed, retryable `ErrHeaderTimeout`.
  (ft-4712431b criterion 5; the fix on `hx/wave2-header-timeout` never reached
  main.)
- `devcouncil_git_show` reports a git failure as one. Only `rev-parse`'s exit 1
  means "does not name a commit"; a store git cannot read (exit 128) is now
  "could not be determined", as `git_log` and `git_status` answer it, instead of
  a refusal that blamed the argument.
- `devcouncil_git_commit` can no longer land content the checks did not see.
  The name, alias and content checks read the index and then `git commit` ran
  the repository's hooks: with `core.hooksPath=.husky` (not a write-restricted
  path) a `pre-commit` that wrote `leak.txt` and ran `git add leak.txt` put it in
  the commit, with `SSH_AUTH_SOCK` and `GNUPGHOME` in the hook's environment and
  no command gate in front of it. Hooks are off (see **Changed**), and the commit
  is held to a post-condition: the staged tree is written before and after the
  checks (an index that moved while it was examined is refused), and after the
  commit its tree must equal the checked one or the commit is taken back
  (`update-ref` to the previous commit, or the unborn branch for a root commit,
  with the new commit as the expected value) and an error is returned. The
  commit judged is only ever the one directly on the previous commit: if another
  process moved the branch while the commit was being made, nothing is judged or
  moved and the error says so, so the undo cannot drop someone else's commit.
  `committed_paths` and `head` now come from the commit that exists
  (`diff-tree --root`), not the pre-check list.
- `devcouncil_git_log` and `devcouncil_git_status` no longer read every git
  exit status of 128 as "no commits yet". git uses it for "not a repository" and
  "bad object" too, so a directory git could not read answered
  `{"commits":[]}`. Whether HEAD names a commit is now asked of git
  (`rev-parse --verify`), and any other failure is an error result.
- In a repository with no commits, `devcouncil_get_diff` and verification see
  the files that are staged. The fallback for a missing HEAD was a bare
  `git diff`, which compares the working tree with the index, so a file staged
  and not edited since matched itself and was in no diff: the secret scan and the
  gates never read the files a first commit was about to make permanent. The
  working tree is now compared with the empty tree, and whether HEAD exists is
  asked of git rather than inferred from a failed diff, so any other git failure
  is an error. The scoped diff takes the same path.
- Truncation and cap notes reach the model. `devcouncil_git_show` (patch cut at
  128 KiB), `devcouncil_git_log` (`max` capped at 50) and
  `devcouncil_dev_inspect` (capture cut, or output that was not JSON) recorded
  the note in `Result.Degraded`, which feeds only the session log, and in the
  two latter cases set it on the payload after the payload had been marshalled,
  so the model read a prefix as the whole. The notes now go into the payload's
  `degraded` list before it is encoded, through one helper (`okDegraded`).
- `devcouncil_git_stage` paths are literal. The secret-path check judged the
  spelling the agent gave while `git add` read it as a pathspec, so `.e*`, `*`
  and `:(glob).env` staged `.env`; a directory (`.`, `app`) staged every file
  under it unexamined. There is no unstage tool, so the commit-time refusal then
  left the session wedged. `git add` now runs with `GIT_LITERAL_PATHSPECS=1` (a
  file named `we*rd.txt` still stages by that name; the line the command gate
  judges is unchanged, so existing grants still match), and before it runs git
  is asked which files the paths would stage and those go through the same
  secret-path and hard-link checks.
- `devcouncil_git_show` answers only for a commit. The `object` check admitted
  `:`, so `HEAD:deploy/cert.p12` named a blob, and `git show -s` prints a blob's
  bytes whatever `--format` says: the NUL-split of them came back as `subject`,
  `author` and `date`, a read the command gate refuses as
  `command.git_read_argument`. The object is now resolved with
  `rev-parse --verify <object>^{commit}`, so a blob, a tree or any revision
  syntax that names one is refused, and the metadata and the patch are read from
  the resolved id rather than the spelling.
- A run of combining marks no longer stalls the frame. `Buffer.SetRune` appended
  every mark to the cell on its left with no bound, each append copying what the
  cell already held, so a line of n marks (a model reply or tool result; they are
  zero width, so the line stays one row) cost n squared: 200,000 of them took
  2.8 s to draw (min of 5, load 13 to 25), on every frame that showed the line. A
  cell now keeps at most `render.MaxCombPerCell` (30) marks and drops the rest,
  which is the limit the Stream-Safe Text Format (UAX #15, section 13) puts on a
  run of non-starters and several times what real text needs (stacked
  Vietnamese, Thai, Hebrew and Arabic marks, ZWJ emoji, a seven-tag flag
  sequence). The same line draws in 9.6 ms. Text under the cap renders exactly
  as before, checked cell by cell against the previous layout for those scripts.
- A large paste decodes in linear time. Each read that arrived while a paste was
  open made the input decoder copy the whole pending buffer twice and search it
  again for the closing marker, so a paste cost the square of its size over the
  read size: 8 MB in 1 KB reads took 6.3 s (min of 5, load 27 to 40), 1 MB took
  0.14 s. The reader now remembers how far it has searched and resumes there,
  backed up far enough to find a marker split across two reads, and no longer
  converts the buffer to a string to test for the paste prefix: 46.5 ms and
  6.9 ms for the same pastes (135x and 21x). The decoded text is unchanged.
- A pasted block no longer comes back into a later prompt. The composer never
  forgot a collapsed paste chip: after the prompt was sent the paste stayed
  registered, so a later prompt that merely mentioned the chip's words (for
  example `[pasted 308 chars]`) was sent with the earlier paste in its place,
  re-sending a credential that had been pasted. Expansion also ran over a map in
  random order, so a paste that quoted another chip's text expanded differently
  from one call to the next. Sending or clearing a prompt now drops its chips,
  replacing the buffer keeps only the chips the new text shows, and expansion
  reads the buffer once from left to right, replacing each registered chip it
  finds with its paste and never reading the replacement, so one buffer gives
  one string. Every chip now carries a number (`[pasted 308 chars #1]`) that
  only grows for the life of the prompt, through deletion and Clear, so a label
  is never issued twice and Undo cannot show one paste's label over another's
  text. Each edit first drops the chips the buffer no longer shows, so a chip
  deleted by hand is plain text if its label is typed again. Undo after Clear or
  a submit can still bring a label back; it is then a dead chip that submits as
  its own words.
- `manvi tui` shuts down on SIGTERM, SIGHUP and SIGINT as it does on a quit.
  It installed no handler (the headless face does), so a stop signal killed it
  with the alternate screen, mouse reporting and bracketed paste still on and
  the tty raw, the sessions' leases unreleased and a turn in flight unsaved. The
  signal now cancels the run, which takes the loop's ordinary exit: the terminal
  is restored, running turns are cancelled and waited for, and the leases are
  released. It exits with status 1 and reports `stopped by <signal>`, including
  a signal that arrives while the leases are being released; a second signal
  during the shutdown gets the default action. A panic in a turn is
  recovered on the turn's goroutine into a transcript error, with the session
  log persisted and the stack written to stderr after the terminal is back,
  instead of ending the process with the terminal raw. The pty helpers the term
  tests used are now shared as `internal/ptytest`.
- A turn that ends abnormally no longer leaves a tool call unanswered. A panic
  between the assistant's tool_use being logged and its tool_result (a
  `ToolsDispatching` listener defect), a listener's refusal at that point, or a
  log append that failed mid-step left a history with a tool_use no result
  answered; the session was saved that way over the last good copy, and the next
  turn's request was invalid. Every exit from a turn now gives each call still
  open an error result ("interrupted: ... it may not have run, or may have run
  in part") before the step closes and before anything persists. A call is
  answered once: it leaves the loop's open set when its own result is logged.
- An approval card no longer takes keys typed before it appeared. The card was
  modal but had no activation delay: an operator typing into the composer when
  a request arrived had a digit select "allow once", the words after it became
  the grant's reason, and the Enter meant for the composer recorded
  `Allow=true By="human"`. The card now takes no input until it has been
  painted and 400 ms have passed since the later of that paint and the last
  input it refused, so a burst of type-ahead of any length is dropped (not
  replayed) and one keypress after a pause is a decision. The same gate holds
  for clicks and wheel notches (including ones that only move the highlight),
  for the next card in a queue when its predecessor is answered, and for keys an
  overlay consumed: closing the palette over a card restarts the quiet period.
  Only the left button operates the card; a middle or right press does nothing.
  Esc, Ctrl-C and the quit keys only refuse or leave, and are not gated. The
  gate cannot tell a held key's auto-repeat from a press once the period has
  passed; an allow still needs a reason and a second key.
- Provider requests no longer follow a redirect to another origin. Credentials
  travel in `x-api-key` / `x-goog-api-key`, which net/http does not strip when a
  redirect leaves the host (it strips only Authorization, Cookie and
  WWW-Authenticate), and a 307/308 replays the request body, so a provider
  endpoint that redirected sent the key and the prompt wherever it pointed. The
  transport client now refuses any redirect whose scheme, host or port differs
  from the original request, failing closed with `*ErrCrossOriginRedirect`
  (origins only, no URL or query) as a permanent error that is not retried;
  same-origin redirects are followed as before, under net/http's ten-hop limit,
  and a chain past it is a typed, permanent `*ErrTooManyRedirects` rather than
  a fault retried four times over. Both errors are carried as themselves, not
  inside net/http's `Post "<full URL>"` wrapper, so a query string never reaches
  the message.
  An operator whose endpoint moved sets the base URL to the final one. Applies
  to every provider and to `Probe`. Tests with two fixture servers fail on
  58b9258.
- An Anthropic response cut off by `max_tokens` in the middle of a tool call no
  longer ends the turn. `Response()` returned an "incomplete arguments" (or
  "never closed") error, discarding every completed step with it, although the
  model had only run out of output budget. When the stop reason is
  `max_tokens`, a call that was not sealed by `content_block_stop` or whose
  arguments are not valid JSON now settles as `StopMaxTokens` plus a
  `MalformedCall`, the same as the OpenAI-compatible adapter: the loop tells the
  model its call was cut off and to send less, a call that arrived whole in the
  same message still runs, and the cut call is never run, even when the prefix
  happens to parse (ft-074e1445's rule). Invalid arguments or an unsealed call
  on any other stop reason are still an error, since that is the stream, not the
  model's limit. Tests fail on 58b9258.
- An empty tool result and an empty text block are encoded as valid requests on
  both wires. `read_file` of an empty file is `ToolResultData{Text:""}`, which
  the projection turns into a text block with no text; Anthropic's
  `tool_result.content` was then `[{"type":"text"}]` (a text block's `text` has
  `minLength` 1), an assistant text block that opened and never received a delta
  was replayed as `{"type":"text"}`, and the OpenAI-compatible adapter sent a
  `role:"tool"` message with no `content` (the chat-completions schema lists
  `role`, `content` and `tool_call_id` as required on a tool message). The fix
  is in the encoders, because journals already on disk hold these blocks:
  Anthropic omits `content` on a tool_result that has none and never emits a
  text block without text, dropping an assistant message that is left with no
  content (the API combines consecutive same-role turns) and refusing a user
  message with none; the OpenAI-compatible adapter always sends `content` on a
  tool message (`""` when empty) and still omits it on an assistant message that
  only carries tool calls. Tests run an empty `read_file` through the session
  projection into both encoders and fail on 58b9258. The same encoder also
  covers three neighbouring shapes: an `is_error` tool_result left with no
  content carries `(no output)` (the live API is reported to refuse it empty,
  anthropics/claude-agent-sdk-python#248; not in the reference); a thinking
  block whose signature never arrived (cut off by `max_tokens`) is dropped,
  since `""` is not a signature; and a whitespace-only text block is dropped,
  with other text sent untrimmed (the API rule is third-party evidence,
  microsoft/vscode#307807 and anthropics/claude-code#23440, not in the
  reference). The OpenAI-compatible adapter omits an assistant turn that is only
  empty text, as the Anthropic encoder does, so a session can move between
  providers; an empty user message is still refused.
- A replayed Anthropic thinking block keeps its required `thinking` field.
  `thinking` was `omitempty`, and the default display on current models is
  `"omitted"`, which delivers `thinking:""`: the block went back as
  `{"type":"thinking","signature":"SIG"}`, and the Messages API requires
  `thinking` (a string) and says thinking blocks must be passed back unmodified
  or the request is a 400, so a tool-using turn after step one was likely
  refused (found by audit; not run live). The wire block now marshals
  `thinking` and `signature` on a thinking block and `data` on a
  redacted_thinking block even when empty, and no other block type gains a
  `thinking` field. A golden test pins the exact JSON of every block type; the
  replay test fails on 58b9258.
- Compaction counts and removes images, and says it did. The planner counted and
  replaced text only, and the projection replaces a whole result with the one
  text it is given, so a screenshot inside a compacted result vanished with no
  marker (7 of 10 in the audit's run), and a result of images alone was never
  eligible: 20 screenshots at 26,726 estimated tokens against a 13,312
  threshold gave an empty plan and `Insufficient`. Images now count toward a
  result's size, scaled by the calibrator like text, and a result with images
  is replaced by its text cut to the floor followed by
  `[N image(s) removed to fit the context window]`; an image smaller than that
  notice is left alone. The same history now plans 14 steps and lands at 8,764
  estimated tokens. A result without images is shortened exactly as before
  (same text, same order); `BenchmarkPlanCompaction` is within noise of the
  previous build. Known limit: compaction rewrites earlier tool results, which
  is an edit to an earlier turn and invalidates later signed thinking on the
  models and accounts that enforce preserved thinking; that class is tracked on
  ft-f7993787 and is not changed here.
- `chat.prepare` calibrates its token estimate against the raw estimate, not
  against its own corrected one. It stored the calibrated `after_tokens` as the
  estimate for the next server count and fed it back to the calibrator as the
  raw side of the pair, so the correction was applied twice: a server counting
  half the raw estimate settled the ratio at 0.707 (the square root) instead of
  0.5, and compaction fired earlier than the window required. The session now
  holds the raw `CountRequestTokens` of the request the host will send (the
  history with the ledger's shortenings applied), as the agent loop already
  does, and a server counting half converges to 0.5. `calibration_ratio` on the
  wire is unchanged in meaning; its values are now the true ratio.
- A tool result's compaction is recorded against that result, not against its
  call id. The compaction ledger was keyed on the id alone, so a provider that
  reuses one across responses (`call_0` is what several OpenAI-compatible local
  servers emit) had the compaction of one result replayed over another's
  unrelated text, and a later result carrying the id of a compacted one was
  taken as already compacted and never shortened. The `context/tool_result_compacted`
  event gains `result_seq`, the sequence of the tool result it shortens; the
  planner names a result by call id and its place among the results with that
  id, and `Apply` resolves that to the sequence (and refuses a result the log
  does not hold, before writing anything). A record without `result_seq`, which
  is every existing journal, still names the call id only and projects exactly
  as before, so a resumed session replays as it did. The `manvi serve` chat
  plane keys its ledger the same way: `chat.prepare` steps gain an optional
  `occurrence` (which `tool` message carrying `tool_call_id`, from 1), additive
  within protocol 1, so a host that reuses an id can apply a step to one result.
  `contracts/serve.ops.schema.json` and its checksum are regenerated; a host
  that mirrors the contract needs the new copy. Two follow-ons: when the
  messages handed to the loop's compaction stage are not the log's tool results
  (an earlier stage of the waterfall dropped or rewrote some), compaction plans
  over the log's own projection, which is what it returns anyway, so a place
  counted among results sharing an id always means the log's result. And a
  restored journal stays lenient about a compaction record that names a result
  the log does not hold under that call id (a bogus sequence, or a result
  retention trimmed off the front): the projection ignores it, and
  `LoadReport.IgnoredCompactions` counts it; `Append` still refuses to write one.
- The session privacy scrub no longer leaves a signed reasoning block with text
  that its signature does not cover. It rewrote a thinking block's text and kept
  the signature, and the Anthropic adapter replays both, which the API refuses
  ("Modified thinking blocks are rejected with a 400 error"), so every later
  request in a session whose reasoning mentioned a scrubbed value failed. (With
  `thinking.display` omitted the text is empty, the scrub changes nothing and
  the block was fine; it bit on the tiers that return summaries.) When the
  scrubber would change the text of a signed reasoning block, the message now
  drops that block and the rest of its signed run, text and signature together,
  and records the count in `reasoning_redacted` on the message event; the
  secret is not persisted and no mismatched block reaches a provider. The whole
  run goes, not one block: within the latest assistant message the API checks
  the run as a unit ("you can't rearrange, edit, or partially drop them"). A
  turn without its thinking run is valid under adaptive thinking ("no assistant
  turn needs to start with" a thinking block), which is the only mode this
  adapter sends, including the assistant turn before a `tool_result`. A signed
  block the scrubber leaves alone replays unchanged, and unsigned reasoning (a
  provider that signs nothing) is still scrubbed in place.

  On Claude Fable 5.1, Opus 5.5, Sonnet 5.5 and Haiku 5.5 a thinking block's
  signature also binds the system prompt, the tools and every message before it,
  so an edit to an earlier turn invalidates the signed reasoning after it. A
  live append is unaffected: the scrub runs before the next request is built,
  so every later block is minted against the scrubbed history. `RestoreSensitiveLog`
  is the one retroactive scrub, and it edits a history the provider already
  signed: once it has rewritten any string in a user message, assistant message,
  tool result or compaction, the signed reasoning of every assistant message
  after it is dropped too (`llm.DropSignedReasoning`), each recording its count
  in `reasoning_redacted`. A rewrite elsewhere in the same message does not
  touch that message's own reasoning, which comes before it. A journal already
  written with a scrubbed block and its old signature is not repaired: the
  scrubber that changed it is not known at load.
- `work.scan.gaps` replies match the serve contract, dedupes against open cards
  only, and no longer joins a cancelled scan (ft-70ef5f3d). `ScanView.clone`
  turned empty slices into nil, so `coverage` and `proposals` went out as `null`
  in the claim reply, in a read while the scan ran, and in a finished scan with
  no proposals, though the contract marks both required and not nullable; both
  are now always arrays. The board index listed the whole board, so a Done or
  archived card marked a proposal `attached` and silenced a recurring gap for
  good; it now asks for `archived:false` and skips Done cards. The documented
  `manvi-scan:` description line was never read, because `items.list` cards omit
  descriptions: the docs now say dedupe is by the `scan:<fp>` label alone and the
  description line is a trace for people (the alternative, an `items.get` per
  card, costs a store read for every card on the board). `work.scan.cancel`
  freed no root: a `work.scan.gaps` for it while the cancelled goroutine was
  still unwinding joined the cancelled job and was answered with a cancelled
  view in place of a scan. Cancel now frees the root at once, so the next request
  starts a fresh scan; the unwinding job keeps counting against the limit of two
  concurrent scans, so cancel-and-restart cannot pile up stuck scans (`E_BUSY`,
  retryable, when both slots are held).
- Verification no longer runs a repository's diff programs. `work.verify.task`
  built the critic's diff with `git diff --no-ext-diff` but without
  `--no-textconv`, and the path verifier's scoped diff (shared with the
  end-of-turn check of `manvi run`) passed neither, so a `diff.<driver>.textconv`
  in the repository's config, selected by its `.gitattributes`, ran on the host
  whenever a changed file matched: a hostile worktree, or an operator's own
  config, executed a program of its choosing. Every patch-producing git child
  the `devcouncil` package builds (`diff`, `show`, `log`, `diff-tree`,
  `diff-index`, `diff-files`, `format-patch`, `whatchanged`, `stash show`, and
  `blame` with `--no-textconv` alone) now gets `--no-textconv --no-ext-diff` at
  its one construction site, found past git's global options whether they carry
  a value (`-C dir`, `--git-dir dir`) or not; `diff`, `show`, `log -p` and
  `blame` were checked to run the driver by default. The serve
  critic diff passes both, as the scan and the commit scan already did. The diff
  text for an ordinary file is unchanged. The `work.verify.task` documentation
  now says what "passed" covers: with no `MANVI_VERIFY_COMMAND` no test or build
  runs and a verification passes on the path-scoped gates alone, which the record
  states in `rigor.source` (ft-9b535b8f).
- A revoked workflow-catalog entry can no longer end up approved. `Revoke`,
  `Approve`, `Promote` and `SetStability` each read an entry's `current.json`,
  changed it and renamed the whole file back with nothing serialising them, so a
  `SetStability` that read before a `Revoke` and renamed after it restored
  `approved`: the audit reproduction saw 91 to 121 of 300 rounds end approved
  after a successful `Revoke`, and `CheckUnattended` admits an approved entry.
  Every read-modify-write of an identity's `current.json` now holds a lock: an
  in-process lock per identity directory plus an exclusive file lock
  (`.current.lock`, opened through the directory handle) against other
  processes, because the catalog is shared (the Jarvis daemon and CLI write the
  same directory through this package). One 10-second bound covers the wait for
  both locks, so writers queued behind a wedged holder fail together after one
  bound; a writer never writes unlocked, and on a platform with no `flock` (the
  file lock is built for Linux, macOS, the BSDs and illumos, and Windows; Solaris
  and AIX have none) it refuses. `SetStability` now rewrites only the `stability` field of the pointer
  as it is on disk, so the status, the promotion flag and fields this build does
  not know are left as their writer wrote them. The file lock moved out of
  `llm/budget` into `internal/filelock`, which the spend ledger and the catalog
  both use (ft-ce60ca4b).
- Cancelling a desktop-broker call after its request was written stops the
  broker. `Client.Call` retired the broker only when the cancel landed while the
  request was still being written; once the write had succeeded, a cancelled or
  timed-out call dropped its pending entry and returned, so the click, keystroke
  or typed secret it had asked for still ran after the caller gave up. The
  post-write cancel now retires the broker the same way (the client is closed, so
  a late reply cannot satisfy a newer call and the caller must start a new
  broker), for every op that can act or change what an action would hit: `act`,
  `human_act`, `approve`, `attach`, `focus`, `resume`, and any op not listed. The
  read-only ops (`probe`, `observe`, `resolve`, `pause`, `detach`) only drop their
  pending entry, because nothing starts a second broker and a slow observe past
  the runner's 8 s deadline must not end computer use for the run; request ids
  are never reused, so their late reply is discarded. A reply that has already
  arrived when the context ends is returned, not thrown away. Tests cancel in
  both windows against a stand-in broker process and assert the action file is
  never written (ft-871861f4; the earlier claimed fix 5dc4518 never reached the
  repository).
- The agent loop runs only a tool the step's request offered. `--chat-only`
  offered the model no tools, but `runCall` ran whatever tool name a response
  carried, and a provider that builds a call from prose (the OpenAI-compatible
  adapter, the local fenced-JSON fallback) can name one: a chat-only run
  executed it. The same held for a read-only or core-only loop, which filter
  what they offer but not what they run. The loop now records the tool names of
  each request as it is finally sent, after every waterfall, and `runCall`
  refuses a call outside that set as an error result the model sees ("tool X was
  not offered in this step"), before the repeat and stall checks and without
  reaching a handler. The set is rebuilt every step, so a tool activated by
  `devcouncil_activate_tools` runs from the next step, and a response that
  activates a tool and then names it still works: calls run in order, and a tool
  the loop's own filters select after an earlier call activated it is allowed.
  That is read through the same filtered selection the request came from, so a
  chat-only run (which refuses the activation call itself) and a read-only or
  core-only step cannot widen themselves this way. A refused call to a
  registered but inactive tool carries the registry's "call
  `devcouncil_activate_tools` to activate it" hint when that tool was offered
  in the step and the loop is not read-only or core-only; otherwise, and for a
  name the registry does not hold, the text is the generic "not offered"
  refusal rather than `unknown tool`. Naming a refused tool a second time counts
  as circling, so reasoning effort escalates as it does for a repeated call.
- The credential scrubber no longer has a data race between `Clean` and
  `Watch`. `Clean` copied the watched-value slice's header under the read lock
  and walked the shared backing array after releasing it, while `Watch`
  re-sorted that array in place; callers re-arm on every use while tool results
  and sub-agents `Clean`, so `go test -race` reported it (no leak was observed
  in about 130,000 calls, but a walk that skips a value the sort moved past
  could let one through). `Watch` now publishes a new sorted slice under the
  lock and never writes one it has handed out; `Clean` still holds the lock only
  to copy the header, and its cost is unchanged.
- `manvi run --image` no longer waits forever on a path. Images are read while
  the arguments are parsed, before `--timeout` or a provider exists, and a bare
  open of a FIFO waits for a writer, so a `--image` naming one nobody wrote to
  stopped the run from ever starting without a word. The open no longer waits,
  and a pipe is read with a bound: five seconds (`imagePipeWait`) and the 8 MiB
  image limit. A pipe with a live writer still works, which includes
  `--image <(cat a.png)`, `cat a.png | manvi run --image /dev/stdin` and a named
  pipe whose writer starts after the run does; one with no writer, or a writer
  that stops sending, is refused after the five seconds with `no image data
  arrived on the pipe in time`. Devices, sockets and directories are refused by
  name (`not a regular file (a device)`), the kind is checked again on the
  opened handle in case the name was swapped in between, and symbolic links are
  followed as before. On Windows only regular files are read, and a
  `\\.\pipe\...` path is refused by its name before it is touched, because
  inspecting a named pipe connects to it.
- The Anthropic budget ledger no longer holds a cancelled caller behind another
  caller's wait. Each operation took an in-process `sync.Mutex` before the
  context-aware file lock, and a mutex cannot be abandoned: while one goroutine
  waited out a wedged file lock (another process stopped or stalled holding
  it), every other goroutine in the process queued behind it for the whole wait,
  a cancelled one included (a caller cancelled at 100 ms returned after 2.8 s,
  once per queued waiter). The in-process turn is now a one-slot channel
  selected against the context, and one `lockWait` bound covers the turn and the
  file lock together, so a queue behind a wedged holder ends together.
- The managed Claude build probe now ends with its deadline. `claude --version`
  was run with a 10 s timeout that killed only the process it started, and
  `Output` then waited for every descendant to close the stdout pipe, so an
  executable that left a background process holding it kept the launch running
  for that process's whole life (25 s against a 10 s probe in the audit). The
  probe now runs in its own process group, killed with the deadline, and gives
  up on a held pipe two seconds after the process is gone, as the other child
  processes here do. A probe that exited 0 and printed its identity is still
  accepted when a background process it started holds the pipe past those two
  seconds (that process is then killed); a non-zero exit, a timeout, or output
  that is not Claude Code's is refused as before.
- The commit scan no longer reports a clean listing for a directory git could
  not open. `git ls-files --others` exits 0 after `warning: could not open
  directory 'X/': Permission denied` and leaves that directory's files out, so
  a secret-path file inside an unreadable untracked directory was never listed,
  hashed or compared, and the commit carried no note. The listing's stderr is
  now read: each such directory is an `unreadable_untracked_dir` scan note (the
  directory, the bound, what was still checked, the operator action) and a
  `commit.scan.…` entry in the degraded list. The commit is not refused, because
  the agent cannot cure a directory it cannot read. A warning the scan does not
  recognise (git's messages are localised) or a stderr cut by its cap is one
  `listing_warning` note, and the notes are bounded at 32 directories plus a
  count.
- `bench/run.py` stops a cell cleanly when an episode's guard set cannot be
  worked out. A concurrent `git worktree add` leaves a worktree's `gitdir`
  pointer empty or missing for a moment, `Harness(...)` raised `GitGuardError`
  outside any handler, and the run died on a traceback. It now prints
  `[runner] ABORTING:` with the path and the episode, writes no row for it and
  exits non-zero, so `grid.py` reports the cell failed. No row is written on
  purpose: a `runner_error` row is kept and scored, so the cell would carry a
  failure the model never had, and a re-run could not replace it. Re-running the
  tag keeps the finished episodes and draws the missing one.
- The MCP client asks for the latest revision it speaks. Its `initialize` named
  `2025-03-26` while it already accepted a reply up to `2025-11-25`; the
  lifecycle specification has the client send the latest version it supports.
  It now sends `2025-11-25`, and the accepted list is built from that constant
  so the two cannot drift. A server that counter-offers an older revision
  (`2025-03-26`, `2025-06-18`, `2024-11-05`) is still accepted. A strict server
  that answers the newer request with `-32602` and `data.supported` (the
  lifecycle page's own example error) is asked once more, on a new request id of
  the same handshake, for the newest revision both sides speak, and
  `notifications/initialized` goes out only after that succeeds; a server with
  no revision in common fails with an error naming both lists, and the retry is
  never repeated. The transport is stdio only, so no `MCP-Protocol-Version`
  header applies.
- `manvi serve` resolves the anthropic model as `manvi run` and the TUI do.
  With `MANVI_MODEL` unset it read nothing else, so it offered no model
  (`model: ""`, `model_source: "none"`) and the workbench refused to refine or
  enhance on a machine where `manvi run` used the main tier. It now calls the
  one resolver run and the TUI use: `MANVI_MODEL`, then `llm.tier.main`
  (default `claude-opus-5-5`), reported as `model_source: "MANVI_MODEL"` or
  `"llm.tier.main"`, or `"default"` when no setting the operator made names the
  model and it is the built-in main tier. Security impact: automatic
  enhancement spends with nobody present, so it treats a `"default"` model as no
  selection and stays paused ("Choose an explicit provider and model…") exactly
  as it did when serve offered none; it runs only on `MANVI_MODEL`, a main tier
  the operator set, or the provider and model saved in the automation profile.
  Interactive refine and generate use the default, as `manvi run` does. A
  tier profile serve cannot use never stops it starting: a main tier that
  resolves to nothing leaves the selection empty and is named on stderr. When
  the model an enhancement op builds a provider for is the main tier's, that
  one row is checked first, with the planner `manvi run` uses and before any
  request: a main tier the catalogue does not hold refuses the op with the
  `tier main: llm.tier.main=...` error `manvi run` gives, not with a
  model-not-served message pointing at the local model setting. No other tier
  is checked, so a bad `llm.tier.heavy` does not refuse an op that never uses
  it. Other providers resolve as before, and anthropic still does not inherit
  `llm.local.model`.
- `manvi serve` workbench enhancements and refinements now complete on
  anthropic. Every request pinned `temperature: 0`, which every anthropic model
  refuses, so the adapter rejected each one before it was sent
  (`anthropic: [temperature top_p top_k] are not accepted by current models`)
  and no anthropic enhancement could ever run. `llm.Capability` gains
  `rejects_sampling` (anthropic sets it for every model it serves, matching
  the temperature check `ValidateRequest` already made; it says nothing about
  top_p or top_k), and the enhancement request pins
  temperature 0 only when the selected model does not set it. Local, xai and
  gemini models are still sent 0.
- `manvi run --approve-fd`: tool children no longer inherit the approval
  descriptor, and a decision is bound to its request. The descriptor was
  wrapped with no close-on-exec, so every shell command, MCP server and `git`
  the harness started held it: with a writable descriptor (`3<>fifo`) the
  model's own command wrote the "human" approval for its own escalation, and
  with a pipe or socketpair it could read or steal the host's decisions. It is
  now marked close-on-exec (Windows: inherit flag cleared) straight after the
  flags are parsed, before anything is spawned, and a descriptor that is not
  open is refused at startup naming the flag. Requests now carry unique ids
  (`approval-<nonce>-<n>` on escalations, which had none; `question-<nonce>-<n>`
  in place of the per-call `QUESTION-000N`), a decision naming another id is
  refused, and a line is read only while a request is pending: one that arrives
  earlier, or for a request the turn abandoned, is discarded with a `notice`
  rather than approving the next request. `approval_id` stays optional; when a
  decision omits it a `notice` says it was bound by timing only. `chosen` is
  checked against the offered choices (and `multi_select`), and a decision line
  is capped at 64 KiB, an over-long one being a refusal skipped to its newline
  without being buffered (it was unbounded, 256 MiB held in the audit). A
  cancelled turn (`--timeout`, SIGINT, SIGTERM) returns at once while an
  approval is pending on a blocking descriptor; it hung before, holding the
  approver's lock, so only SIGKILL ended the run. One reader goroutine owns the
  descriptor and the descriptor's blocking mode is left as the host set it.
  The claim is made as the first act of `manvi run`, before the configuration
  is read or the repository is scaffolded (scaffolding runs `git`, which would
  otherwise have inherited it), and the approver claims the descriptor itself
  as well. A descriptor that is not a pipe, FIFO, socket, device or file, or is
  the runtime's own event poller (a closed `--approve-fd 3` is reissued as one
  once a file has been opened), is refused. A blank line from the host is
  ignored rather than read as a refusal.
  Making `approval_id` mandatory is not done here; it breaks hosts that omit it
  and is left for a minor release.
- Bench: an unreadable or unparseable git pointer no longer unguards the
  repository's other checkouts. `git_guard_roots` answered one unreadable
  `.git` file, `commondir` or sibling `worktrees/<n>/gitdir` with the start
  itself, which the final filter dropped as the bench's own checkout, so the
  main checkout and every sibling worktree (hidden tests, reference solutions)
  became readable to the model. It now raises `GitGuardError` naming the file,
  and `run.py` refuses to start on it, before the containment probe. Pointers
  are read as git reads them, and a worktree admin directory with no `gitdir`,
  an own `.git` or `commondir` naming nothing, and a byte-order mark are
  refused too, each of which used to drop the other checkouts silently.
- An artifact whose directory flush failed after it was published is reported
  as saved with its durability unconfirmed (`ErrPublishedUnsynced` beside the
  artifact; the tools answer `durability: "unconfirmed"`). It used to be
  reported as not written, and a retry then failed with `ErrExists`.
- Directory flushes have one owner, `internal/syncdir`, which does nothing on
  Windows, where a directory handle cannot be flushed. Session saves, artifact
  writes and pinned file writes called it unconditionally there. The Windows
  failure is inferred from the ledger's own note, not observed.
- The budget ledger reclaims a reservation whose process exited with code 259
  on Windows. That code is also STILL_ACTIVE, so the process used to be taken
  as alive forever. Liveness is now confirmed with a zero-wait on the process.
- The seeded pre-turn baseline index kept the time it was copied, not the
  index's own, which defeated git's racy-timestamp check. A same-size edit made
  in the same second as the index write could be recorded as unchanged.
- The commit tool no longer locks the agent out of committing.
  - A 20 MiB binary, a large binary deletion or rename, a large file at a
    secret path, and a tracked secret file missing from the working tree used
    to refuse with a remedy the agent could not perform.
  - A secret copied before its tracked file was replaced by a symlink,
    directory or FIFO is now caught.
- The MCP client could send a second `initialize` while the first was still
  outstanding: after a timeout, or after a malformed frame failed every pending
  call.
- `policy.check.command` now marks a hard refusal for an unreadable construct
  (`cd`, `git -C`, a heredoc, a substitution) with `policy.unreadable_only` once
  the line's redirections have been judged and passed, as the harness gate
  already did. It used to return before the redirect rung, so the marker never
  reached a host and GitPulse, which softens on it alone, refused every `cd`
  line. A line whose redirect is refused (`cd x && echo > .env`), one refused
  for what it does (`cd x && git push --force`), and one whose redirect could
  not be judged for want of a root keep their refusal unmarked.
- A managed Claude run whose stream carries a tool result that does not decode
  now fails with `invalid Claude user message`, as an undecodable assistant
  message already did. It used to skip the frame and end the run as completed
  with that result lost. A user frame with no message, or with plain-string
  content, is still skipped.
- The project instructions (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`) are read
  through the repository's gated, pinned reader, rooted at the project root.
  They were a bare `os.ReadFile` of the working directory: a symbolic link named
  `AGENTS.md` carried a credential from outside the repository into the system
  prompt and to the provider, and a FIFO of that name hung prompt assembly.
  - A link (even one inside the repository), a file with a second name, a
    FIFO or device, and a file the read gate withholds are refused. The turn
    runs without that file, a prompt-fault notice names it and says why (once,
    not every turn), and the next candidate is still tried, so a repository that
    links `AGENTS.md` to `CLAUDE.md` gets the real file. Absent or blank files
    are not a fault.
  - Every provider has a 256 KiB bound, refused with the file's size rather
    than truncated. It used to bind only where a token budget existed, which is
    local models alone.
  - Read once per turn by the per-turn resolution and carried in
    `PromptOptions.Instructions`; the reserved-name checks and the spec
    collision check no longer read the file (it was read several times a turn).
  - The file is still the working directory's: a session started in `sub/`
    carries `sub/AGENTS.md`, a root file it never carried does not join or
    replace it, and `sub/`'s file wins over the root's when both exist. The gate
    is rooted at the project root and the file is read as `sub/AGENTS.md`
    beneath it. A working directory outside any project root is gated at the
    directory itself.
- A skill's body is refused on the same runes as its description and a spec's
  text, by one enumerated policy (`hiddenRuneProblem`, over `hiddenRanges`) and
  not by Unicode category: C0 and C1 controls except tab, newline and carriage
  return, the bidi embedding, override and isolate controls (U+202A-202E,
  U+2066-2069) and the tag block (U+E0000-E007F). `devcouncil_load_skill` hands
  the body to the model whole and it checked UTF-8 alone, so an escape sequence
  or a bidi override could sit in steps a reviewer read as plain text. A
  refusal names the skill, the rune (code point and name), and its line and
  column, and never strips. `${...}` and `{{...}}` in a body are still allowed.
  - Descriptions and a spec's text are loosened to the same set. They used to
    refuse every control, format and private-use rune, which refused real text:
    the zero-width joiner in a family or technologist emoji, the zero-width
    non-joiner in Persian, the soft hyphen, a zero-width space, a word joiner, a
    byte-order mark mid-text, the left-to-right, right-to-left and Arabic letter
    marks, variation selectors and private-use glyphs. These now load.
- Listing the skills directory is bounded. It read every entry
  (`ReadDir(-1)`) on every turn and every `devcouncil_load_skill` call; it now
  reads at most `harness.MaxSkillDirEntries` (10,000) in chunks, checking for
  cancellation between them, and reports a cut (`SkillSet.ListingCut`, a prompt
  notice, a `harness.resolve` note) instead of silence. A lookup of a name not
  among the entries read says the listing was cut rather than that the skill is
  absent. Measured once each on a 100,000-directory skills directory: one
  lookup went from 377 ms to 40 ms, and `LoadSkills` from 3.07 s to 1.88 s, the
  rest being the read gate's cost for the 200 skills it examines.
- A lesson can no longer write its own History or verdict counts. The store
  re-reads an entry's Markdown by its headings (`historyOf` takes every
  `- revision` row under the first `## History`; `supersededRow` switches
  section on any `## ` line and counts `- <verdict>:` lines under
  `## Attribution`), and a lesson or evidence line that spelled a heading, such
  as `## History` followed by a `- revision 99, ...` row, was stored verbatim
  and adopted by the next revision.
  - One predicate, `readsAsStructure` (a column-0 `## ` line), is what the
    store switches section on and what `lessons.Parse` refuses in the lesson and
    the evidence, first line included, wherever it sits. Nothing else is
    refused: `# python comment`, `### Testing`, `#123`, `#!/bin/sh`, a lone `#`
    and an indented `## x` are prose and stay legal. A continuation line is now
    stored with its indentation, because trimming it turned an indented `## x`
    into a column-0 one. `- helped:` and `- revision ...` bullets stay legal;
    without a heading to put them under the store never counts them, which a
    test checks through a real revision. `historyOf` now takes only the rows
    under a `## History` heading, through the same predicate.
  - `lessons.Save` makes the same check on a `Result` that did not come from
    `Parse`, and refuses a cue, change or note that spans lines. Nothing is
    written when it refuses.
  - The reflector's prompt states the rule, since a refused answer costs a
    rerun.
  - Entries already stored with a forged heading are not rewritten.
- A refused read says it is a read and what to do about it. The reader's
  refusal of a symbolic link said `refusing to write through ...` because every
  pinned operation pinned through the write path's text; it now says
  `refusing to read "AGENTS.md": it is a symbolic link ... Replace the link with
  the file itself, or with a copy of it`, and a removal says it is one. The read
  gate's refusals (`path.aliased_read`, `path.outside_root`, `path.secret_read`)
  carry a remedy each (replace the hard link or the link out of the repository
  with a copy; rename a file that holds no credentials). They reach the prompt
  notice for a refused instruction file, a skill's rejection and a spec's.
- The one-harness-per-checkout guard keys a checkout by the directory, not by
  its path string. `.../MyRepo` and `.../myrepo` are one directory on a
  case-insensitive volume (APFS, NTFS default) and used to be two checkouts, so
  two managed runs proceeded and the second overwrote the first's pending
  record. Checkouts are compared with `os.SameFile` (device and inode; volume
  serial number and file index on Windows), which is also right on a
  case-sensitive volume, where a case-folded string would not be.
- A managed run's harness block write that fails after the file was replaced
  (the rename is done, the directory sync after it failed;
  `WriteMayHaveChanged`) is no longer taken for a write that did nothing. The
  materialisation used to delete the record of the block and carry on as if the
  file were untouched, leaving the block in the user's instruction file with
  nothing to take it out. It now reads the file back: the block is there and the
  run proceeds, restoring it when it ends; it is not and the attempt fails with
  no record; the file cannot be read to tell and the record is kept and the run
  is aborted with it, so the next attempt on the checkout takes the block out.
- A managed run's harness block can no longer be written where it could not be
  taken out again, and a failed restore no longer deletes its record. The
  block's size was bounded apart from the file's, so a CLAUDE.md a few hundred
  bytes under the 4 MiB read limit was accepted, grew past it, could not be read
  by the restore, and the next prepare then cleared the record: Manvi's bytes
  stayed in the user's file and `HarnessBusy` stopped reporting them. There is
  now one bound, on the file with the block in it, checked before anything is
  written (`E_HARNESS_MATERIALISE` naming it), and shared by the read before the
  write and the read that restores. A restore that fails for any reason other
  than the agent having edited inside or removed the block keeps its record:
  every `work.runs.managed.prepare` on that checkout is refused, and
  `HarnessBusy` refuses a verification of it naming why, until the cause is put
  right and a later recovery takes the block out. An unreadable record, or a
  block the agent edited inside, is still refused once and cleared. A checkout
  whose record an earlier build wrote past the new bound stays refused with the
  restore's error until the file is put right by hand.
- A managed run that ends with its agent process not confirmed gone no longer
  gives its checkout away. `Close` answering "not reaped" is recorded
  `unresolved`, but `finish` still restored the harness block (a read and then a
  write over a file the agent may be writing, which overwrote its edit in
  between) and closed the job, so the next run was admitted on a checkout the
  first agent might still be in, with two agents and one block. The contract now
  is: **hold until reap or restart.** The block and its record stay and the
  checkout is held. Every attempt on it, with a harness or without, is refused
  `E_HARNESS_BUSY` at once, and `HarnessBusy` refuses a verification; both name
  the held run, since when, the block's nonce and file, and say to restart
  `manvi serve` to recover. A background reaper, one per held run, keeps asking
  the provider whether the process has exited (`Close` is idempotent and
  bounded; about ten minutes of asks, tied to the runner's lifetime); when it
  confirms, it takes the block out and releases the checkout, with nobody
  asking. The hold is in memory, so a restart of Manvi ends it and the record is
  applied as any dead run's is. The ask does not run inside a prepare, so a held
  checkout delays no other checkout's attempts (it used to cost every prepare on
  the one managed lane up to five seconds per retry). Not covered: a factory that
  fails after possibly starting a process returns no session to ask, so that end
  still restores as before.
- The hold's release and the pending record are safer. The reaper acts on the
  record only when it is the held run's own (the nonce): with the checkout
  directory deleted and recreated, a second run is admitted as a new checkout, and
  the old hold's reaper used to strip that live run's block and record. A block
  the agent edited inside, found when the hold is released, is now reported as
  when a run ends normally (the record is kept, `HarnessBusy` refuses naming it
  and the run, the next attempt reports it once) and no longer cleared and
  released unseen. Every mutation of a pending record is under one in-process
  lock, so removing a record is atomic with another run's write of it (it was
  read, compared, then unlinked, and another run's record written between was
  deleted); two Manvi processes on one checkout can still interleave. A
  restore-failure message no longer builds a shell command from names an agent
  controls: the remedy is in words, a symbolic link's target is shown only when it
  is inside the checkout (quoted) and as "points outside the checkout" otherwise.
  When the reaper has used its attempts, an attempt on the checkout (still
  refused at once) restarts the bounded reaper off the lane, so an agent that
  exits later releases the checkout without a restart.
- A managed run's checkout is held only when its agent process is not reaped.
  `Close` answering `Reaped: true` beside an error (os/exec's `ErrWaitDelay`,
  when the agent exited 0 but an orphaned grandchild, a dev server or an MCP
  child, still holds its stdout; the wait error is sticky, so every later
  `Close` returns it) means the agent is gone: the block is taken out and the
  checkout released as after a clean exit, and the error stays on the run as a
  note. Before this, such a normal run held its checkout until Manvi restarted.
  What outlives the agent is the process-group problem, which this does not
  address.
- A managed run's end no longer removes another run's pending record. There is
  one record file per checkout directory, and a directory deleted and recreated
  is a new directory to the one-harness guard, so a second run was admitted
  while the first was live and its record replaced the first's; the first run's
  restore then removed it by path, leaving the second's block in the file with
  nothing to take it out. A record is now removed only when it carries the
  nonce of the block being restored.
- A refused restore says what to do about it. When the pinned read of the
  instruction file is refused (the file replaced by a symbolic link, given a
  second name, grown past the bound, made a directory), the record is kept and
  the `E_HARNESS_MATERIALISE` refusal now says it was a read and nothing was
  written or removed, names the file, the block's nonce and byte offset and the
  lines that bound it, and gives the remedy for that cause (replace the link with
  a regular copy; give the file one name; shrink it) or the manual one (remove
  the block's lines, then delete `.devcouncil/managed-harness-pending.json`). A
  failed write during the restore is told the same way. `HarnessBusy` builds its
  refusal from the record and the file on disk, so after a restart it no longer
  promises that the next prepare takes the block out when that would be refused.
  The run id is named on the run's own record, not in the file: the pending
  record does not carry one. `ReadPinned` also names a read when a link refuses
  it; it said "refusing to write through".
- `work.runs.managed.activate` no longer holds the run's lock across its two
  task-store round trips (`runs.get`, `runs.started`). `managed.follow` is
  answered inline on the serve read loop and takes that lock, so a slow store
  held up `hello`, the policy checks and a queued `managed.stop` behind it for as
  long as the store took (bounded only by the lane's one-minute deadline). A
  separate per-run lock now serialises activations, so a retry still waits for
  the first call and gets its receipt, and follow never waits on the store.

## [0.1.0] — 2026-10-17

### Added

- `manvi version --json` prints the build identity as one object, plus
  `withholds_provider_credentials` (boolean) and `withheld_provider_env` (sorted
  variable names): the provider credentials no child of this build inherits.
  The serve `hello` result carries the same two fields
  (`contracts/serve.ops.schema.json`). A host that wants to start `manvi` with
  a key in its environment checks, before it does, that every name it would
  inject is listed; a build that omits the keys does not withhold them.
  `manvi version` with any other argument is now refused.

- `work.tasks.suggest` (host plane, enabled with `--workbench-db`): ranks the
  open board for what to work on next and returns a short list with a reason
  each. It is deterministic and makes no model call: a fixed point table over
  priority, severity, due date, idle age, the open tasks a task blocks, a
  `ready` status, a repository gap-scan origin and the newest stored
  verification, every point named in the answer. Done, archived, in-progress,
  review, duplicate and blocked tasks are left out and counted. Reads are
  bounded and the answer says when the board or the verification probes were
  capped.

- Every environment variable the binary reads is documented in
  `docs/CLI_AND_CONFIGURATION.md` (credentials, `ANTHROPIC_BASE_URL`, the
  `MANVI_*_BINARY` overrides, root resolution, terminal conventions), and
  `internal/contract` now parses the production source for the names it reads
  and fails when one is missing from that document, reporting the reads whose
  name it could not resolve to a literal. Documentation and tests only; no
  behaviour changes.
- `scripts/check-consumers.sh` builds and vets Jarvis against this checkout, so
  an exported symbol cannot be removed while a consumer still calls it. It exits
  2, not 0, when the consumer checkout is missing.
- `session.RestoreSensitiveLog` is back (cab5166 removed it as unreferenced; its
  consumer is Jarvis, in another repository), with its test. `gemini-3.8-flash`
  is a served model with its stated context and output limits.
- `workflow.State.Cause` (omitted when empty), the `human_takeover` failure
  code, and the `external_interaction` and `human_takeover` intervention reason
  codes.
- `agent.ImageTokens`.

- `manvi serve` binds every repository read to an explicit root. `devmap.status`
  and `devmap.query` require `root`, `work.enhancements.refine` requires
  `repo_root`, and `work.verify.task` validates its `worktree`, all through one
  check (absolute, existing, not a symlink, the top of a git work tree). A
  missing or unusable root is refused with the new `E_BAD_ROOT`; the sidecar's
  working directory is never substituted, and a devmap answer whose envelope
  names another repository is refused. This is a breaking change for hosts that
  called `devmap.*` or refine without a root.
- `hello` reports `op_limits`: each served op's `lane` and `deadline_ms` as
  enforced by the server (`"inline"` and 0 for ops answered inline), so a host
  sizes its client timeouts from the server. Additive; an older host ignores it.

- `work.enhancements.refine`: a host-only operation that proposes acceptance
  criteria, `split_into` parts and `duplicate_of` links for one task, grounded
  in DevMap answers for the symbols the task names and in the open board. It
  takes `id`, `request_id` and `expected_revision`, runs one model call on the
  host's selected provider and model (not a managed coding agent, and not
  callable by an agent), and returns a reviewable proposal. It writes nothing:
  `applied` is always false. The reply must be one JSON object with exactly
  `acceptance_criteria`, `split_into`, `duplicate_of` (and optionally
  `rationale`); anything else is refused whole. A `duplicate_of` must name a
  live, open item in the task's repository and a split must carry every
  protected literal (error codes, paths, quoted text) of the parent, or that
  proposal is dropped and listed in `dropped` with its reason. Each proposal
  cites the DevMap answers it used, with `truncated` and `walk_incomplete`; an
  unbuilt or unavailable index gives `grounding.status: "unavailable"` and no
  citation. A run is capped at 12 proposals, 10 acceptance criteria and 4
  splits (the board growth), and is refused, not truncated, over a cap. The
  same `request_id` replays its result without a second model call, and a
  second refine of the same task while one runs is refused as busy.
- A refinement is now stored, not only returned. `work.enhancements.refine`
  reserves the profile's one generation slot (a `refine` enhancement, dc-store
  schema 12) before it spends the model call, so another generation in flight is
  refused as `busy` up front; the finished proposal is stored with its full
  source snapshot and grounding, and the reply carries `enhancement_id`. A run
  that fails or is cancelled records the failure and releases the slot at once.
  Apply it with the existing `work.enhancements.accept` (`fields` among
  `acceptance_criteria`, `split_into`, `duplicate_of`; `split_ids` names the new
  tasks) and reject it with `work.enhancements.dismiss`; accepting only adds:
  criteria are appended, duplicate links merged, and each split becomes a task
  with a `parent` link. A refinement cannot be revised or undone, and
  `work.enhancements.generate` refuses one. **Schema 12 is a hard fence:** a
  Manvi built against dc-store schema 11 refuses an upgraded profile, so move
  every host that shares a profile together; this build needs DevCouncil with
  schema 12 (the pin in `scripts/module-pins.txt` moves after that lands).
- `work.scan.gaps`, `work.scan.get` and `work.scan.cancel` on the `manvi serve`
  workbench plane: a deterministic audit (no model call) of an explicitly named
  repository root, which must be an absolute, symlink-free git work-tree top. It
  claims the scan, answers at once and runs on its own context under a deadline,
  so it never holds the 60 s lane request. It proposes inbox tasks for dead
  symbols (DevMap high-confidence `dead` plus no reference in an ignore-bypassing
  text search, both stated, exempt and registry-looking symbols never proposed),
  changed-since-`since` files no test reaches, open dc-store verification gaps
  and stale paths named in docs. An unbuilt, degraded or stale index is refused
  with a message naming `devmap status`; every category reports `truncated`,
  `walk_incomplete`, `degraded` or `unavailable` rather than an empty "no gaps".
  Proposals carry a stable fingerprint (as a `scan:<fp>` label and a
  `manvi-scan:` line in the description); a finding an open board item already
  carries is reported `attached`, a repeat of an earlier scan `known`, and the
  scan never writes the board. A per-scan proposal cap and concurrent scans of
  one root sharing one job bound the work.
- `work.verify.task` and `work.verify.get` (host plane, enabled with
  `--workbench-db`): an evidence-based completion verdict for a board task,
  `passed`, `failed` or `degraded`, never on the agent's word. The changed
  paths come from git (untracked files included); the rigor gates and the
  operator's `MANVI_VERIFY_COMMAND` run over them; DevMap lists the tests that
  reach the change, recording `truncated` and `walk_incomplete`; and a read-only
  `critic` scores each acceptance criterion read from the stored item, one
  `MANVI-VERDICT[n]:` line per criterion. A stale or unbuilt index, a missing
  `dcverify`, an empty or capped change set, a critic with no or conflicting
  verdict lines, and any check that could not run all degrade the verdict, and a
  criterion the critic did not address is unmet. The op claims durably, answers
  at once and runs on its own job context; a retry with the same `request_id`
  returns the same record without re-running the critic. The record is stored as
  dc-store evidence (type `work.verify.task`) with a verification-run row. The
  request carries no command and no path list.
- The verdict contract now lives in `manvi/devcouncil` (`ParseVerdict`,
  `VerdictInstruction`, and the per-criterion `ParseCriterionVerdicts`) instead
  of the `manvi` command package, so the serve host and the turn sensor read one
  contract.

- `contracts/serve.ops.schema.json`: the `manvi serve` ops and the shapes of
  hello, file and command checks, host scope and managed-run results, generated
  from the Go types. A Go test fails when the file and the types disagree
  (`MANVI_UPDATE_CONTRACT=1` regenerates it), so a host that mirrors the file
  can fail its own build when it sends a field Manvi does not read.
- Model tiers: `basic`, `lite`, `heavy`, `main` and `advisor`, cheapest
  first, each with a model and an effort (`llm.tier.<tier>`,
  `llm.tier.<tier>.effort`; defaults Haiku 5.5, Sonnet 5.5, Opus 5.5, Opus
  5.5, Fable 5.1, every effort unset). They are operator-scope settings, read
  from `MANVI_LLM_TIER_*`, `manvi flags set`, or the user config
  `<user config dir>/manvi/config.yaml` (moved with `MANVI_USER_CONFIG`; a path
  inside the repository is refused). A repository `config.yaml` that sets a
  tier key is refused outright, naming the lines, rather than ignored. A
  headless run or a TUI attach refuses to start, naming the tier, when a model
  is not in the provider's catalogue, is unpriced while
  `MANVI_ANTHROPIC_BUDGET_USD` is set, or has an effort it cannot honour.
  `manvi tiers` prints the resolved table with each value's source and exits 1
  on a profile a session would refuse. With the Anthropic provider and
  `MANVI_MODEL` unset, the session runs the main tier's model; `MANVI_MODEL`
  still wins.

- An account-wide Anthropic spend cap. Set `MANVI_ANTHROPIC_BUDGET_USD=200`
  and every Anthropic request, from any project or any concurrent session,
  draws from one ledger. By default that ledger is
  `<user config dir>/manvi/budget/anthropic.json`; `MANVI_ANTHROPIC_BUDGET_LEDGER`
  overrides it. A request whose worst-case cost would pass the limit is
  refused before it is sent. `manvi budget`, and `budget` in the TUI, show
  spent, retained, in-flight and remaining. A cap that is set but unusable (a
  bad amount, a relative path, a corrupt ledger) stops the provider from
  starting rather than letting it run unmetered.
  - Managed Claude agents started by `manvi serve` do not inherit
    `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN`, whether or not a cap is set.
    They are separate processes that call the API themselves, so with the key
    they could spend from the account without the ledger recording it. They
    fall back to their own login instead. Codex agents do not inherit
    `OPENAI_API_KEY`.
  - Rejections Anthropic documents as refusals of the request itself (400,
    401, 402, 403, 404, 413, 429, 529) release their reservation. 500, 504 and
    lost connections keep it.
  - A turn cut short after `message_start` is retained at its reported prompt
    cost plus the full output allowance. It used to keep its whole
    byte-sized reservation.
- Tier profile: advisor (Fable 5.1), main and heavy (Opus 5.5), lite (Sonnet 5.5)
  and basic (Haiku 5.5), each with a configurable model and effort
  (`llm.tier.<tier>`, `llm.tier.<tier>.effort`). Operator scope only: the
  environment (`MANVI_LLM_TIER_*`), `manvi flags set`, or a user config outside
  the repository (`MANVI_USER_CONFIG`); a tier key in the repository's
  `config.yaml` is refused at startup. A session refuses to start, naming the
  tier, when a tier's model is not in the catalogue, is unpriced under a
  spend cap, or cannot honour its effort. `llm.tier.main` supplies the
  Anthropic session model when `MANVI_MODEL` is unset. `manvi tiers` prints the
  resolved table with the source of each value.
- Claude Opus 5.5, Sonnet 5.5, Haiku 5.5 and Fable 5.1 in the Anthropic
  catalogue. `manvi probe anthropic` now uses Haiku 5.5.
- `manvi budget reconcile` retains the reservations of attempts whose process
  exited before resolving them. Every reservation does the same first, so a
  crashed fan-out no longer holds in-flight slots until every later request
  fails at the 256-attempt bound. Reclaimed attempts stay counted against the
  limit.
- Sub-agent fan-outs are admitted against the spend cap, and narrowed to it
  rather than refused for the sum of their worst cases. A request reserves a
  worst case — its whole prompt at the dearest input rate plus the full output
  bound — so eight children reserve many times what they spend. The dispatch is
  refused up front only when a child's first request cannot be reserved even
  alone, with its figure and the headroom in the message. Otherwise children
  start in order while the running children's reservations, plus the next
  child's, fit the headroom read when the fan-out began and the headroom read
  now; a waiting child starts when a running one finishes and its reservation
  settles to what it spent. Once a started child is refused by the cap, or
  nothing is running and the next child still does not fit, no further child is
  started; each one held back is reported with status `not_started` and reason
  `budget` (or `cancelled`, if the dispatch was cancelled while it waited),
  carries no writes, and is counted apart from failures.
- Escalation on evidence. A sub-agent that shows evidence of being out of its
  depth — the step ceiling reached, an empty summary, no verdict where one was
  asked for, or an end-of-turn check still failing after its bounces — is
  re-run once on the next tier up that runs a different model, from a fresh
  conversation (the original prompt and a short account of what the first
  attempt left, never its transcript or thinking). Effort is raised first, by
  the loop's own ladder. The advisor never escalates; a child on the parent's
  model or an operator-pinned role does not either. Each fan-out shares one cap
  of ceil(N/2) escalations. A re-run that shows the same evidence fails the
  child with a typed `ExhaustedError`; a re-run the provider or cap refuses, or
  a cancellation, with a typed `EscalationError`, and neither climbs further.
  The fan-out report lists each escalation (child, from, to, evidence, cold
  cache) under `escalations`.
- The usage line is priced and split by model. Each step is priced from its
  model's own table as it arrives, and the `turn.usage` event carries
  `cost_nano_usd`, `unpriced_steps` and `by_model[]`; the terminal prints the
  cost and a row per model. Steps no price table covers make the cost a lower
  bound ("at least $X") and are never shown as `$0.00`. See
  [Reading the per-model usage line](docs/TUI_AND_EVENT_SUBSYSTEM.md#reading-the-per-model-usage-line).
- `ANTHROPIC_WORKSPACE_ID`: when set, every Anthropic request carries it in the
  `anthropic-workspace-id` header, which an API key not scoped to a workspace
  needs (without it the API answers 400). A key created inside a workspace
  needs neither. The value is trimmed and must be letters, digits, `_` and `-`;
  anything else is refused before a request is built, and `manvi providers`
  reports the provider as misconfigured.

### Changed

- Every child process Manvi starts is given an environment it built, and none
  of them inherits a provider credential: every key variable in the credential
  catalogue plus `ANTHROPIC_WORKSPACE_ID` and `ANTHROPIC_AUTH_TOKEN`
  (`manvi/childenv`). Git children — of `manvi serve`, the bootstrap and the
  agent's git tools — get an allowlist (`gitAllowlist`), so a hook, filter,
  fsmonitor or alias in an untrusted repository no longer runs with the
  operator's keys, and a parent's `GIT_DIR`/`GIT_INDEX_FILE` no longer reaches
  Manvi's own git. Managed Codex and Claude agents, the `claude --version`
  probe, the desktop broker, the verifier, the `devcouncil` CLI and
  `pull`/`push`/`issues` inherit everything else. A contract test fails on any
  production spawn that does not assign an environment.
- Managed Claude agents never inherit `ANTHROPIC_API_KEY`, whether or not
  `MANVI_ANTHROPIC_BUDGET_USD` is set. It used to be withheld only under a cap,
  so without one a managed run silently moved from the CLI's subscription login
  to API billing on the host's key. They also no longer inherit
  `ANTHROPIC_AUTH_TOKEN`; `CLAUDE_CODE_OAUTH_TOKEN` still passes. Codex agents
  no longer inherit `OPENAI_API_KEY`.
- The DevCouncil pin moves to `1ae3bc15` (extract schema 94); gusset stays
  `984209b5`. A read-only git command whose arguments do more than read — an
  expansion, a path outside the root or a secret path, `--output`,
  `--no-index`, `-O`, an unsafe global or a `GIT_*` assignment — is reported
  as `command.git_read_argument` instead of `command.bypass_flag`.
  `command.bypass_flag` now names only the verification-bypass flags. What is
  refused is unchanged; only the label moved. Realigning the verify-check
  constants with gofmt changes no behaviour.
- `scripts/.dev-build.sh` builds a local darwin/arm64 binary into `dist/`
  without a release-tag stamp. `dist/` is gitignored.

- **The DevCouncil pin moves to wave 6 (`9add99c2`) and gusset to `984209b5`,
  together** (`scripts/module-pins.txt`). `crates/Cargo.toml` mirrors the new
  workspace `rust-version`, which `dc-grep` now inherits; without it the whole
  Rust workspace failed to load. `manvi/go.mod` gains `toolchain go1.26.9`:
  `govulncheck` under go1.26.6 reported ten reachable standard-library
  advisories (net/http, net/textproto, crypto/tls, os), none under 1.26.9.
  The `contracts/` mirror takes `lease.schema.md` and `verdict.schema.json` (the
  new hard rule `command.operand.unverifiable`) with their `CHECKSUMS`.
- **`command.operand.unverifiable` is not softened anywhere in Manvi.** A
  program the gate does not model, handed a path outside the root or one the
  restricted list protects (`go build -o /tmp/x`, `sqlite3 .devcouncil/...`), is
  a hard refusal in the agent gate, `manvi check` (status 7) and `manvi serve`
  under every posture. Manvi does not read `policy.unreadable_only` to relax it.
- **Grants are saved on every ledger change, atomically.** `manvi` wrote the
  grant ledger only when a grant was issued, so a revoke, or a single-use grant
  being spent, was undone by the next process. It now saves from `Gate.OnChange`
  through `safefile.WriteAtomic`, so a crash leaves the previous ledger rather
  than half of one.
- **Tier settings are read with their line numbers and block lists.** The user
  config and repository config go through `flags.ParseConfigLayer` /
  `Registry.LoadLayer`, so a block list written under a scalar tier key is
  refused naming the line instead of loading as an unset tier.
- **The MCP client speaks a real revision and checks the answer.** It asked for
  `2025-03-20`, which is no revision, so a server configured modern-first
  refused it. It now asks for `2025-03-26`, accepts only a handshake revision in
  the reply (a per-request revision such as `2026-07-28` is refused and not
  cached), returns a server's JSON-RPC error as a typed `*RPCError` (so `-32022`
  and its `supported` list are readable), and fails an in-flight call with the
  server's own reason when it answers `"id": null`.
- **`devcouncil_next_task` and `manvi watch` name a lease the store could not
  read.** A task held by a lease with an unparseable expiry is withheld by the
  store; both now say so (`unreadable_leases`) instead of reporting no ready
  task, or a complete watch report.
- `docs/KNOWN_GAPS.md` GAP-1 carries DevMap's measured per-language call-edge
  accuracy (fixtures only; no real-corpus labels exist).

- **The DevCouncil pin moves to the workbench schema 13 store** (`40b6bbbf`).
  Schema 13 shortens request receipts (a retry rebuilds its response from the
  event), so it is a hard fence: a Manvi built at the previous pin (schema 12)
  refuses a profile this build has upgraded with `schema_unsupported`. The
  upgrade still runs only on a write, after the `VACUUM INTO` backup, and
  `work.store.upgrade` takes it explicitly. Receipts a schema 12 store wrote in
  full keep replaying. `contracts/lease.schema.md` and `docs/WORKBENCH.md` name
  the new rung.
- **`manvi serve` never upgrades a shared workbench profile on a read.** With
  the DevCouncil store that upgrades only on a write, a `work.*` read of a
  profile one schema behind is refused with the typed error
  `schema_upgrade_required` and the profile is left untouched (an older
  GitPulse, MCP server or sidecar sharing the file is never locked out by a
  reader). A `work.*` write upgrades it after an online backup
  (`<profile>.pre-schema-<N>.bak`), and the new `work.store.upgrade` op does
  the same without writing a task. GitPulse upgrades at app startup. The serve
  contract gains `work.store.upgrade`; the store also gains `items.delete`
  refusing a task with a live run (`task_in_use`, `even_if_running` overrides)
  and an optional `scan_sequence` on task creation (`board_changed`).

- A task scope now fences every command that writes a file, not only the
  redirect and `sed -i`, `tee`, `cp`, `mv`. `policy.check.command` (and the
  harness's own shell tool) judges the files `rm`, `truncate`, `touch`,
  `dd of=`, `perl -i`, `install`, `ln`, `rsync` and `patch FILE` write against
  the same decision `policy.check.file` gives: outside the plan is
  `scope.unplanned`, a credential `path.secret`, outside the root
  `path.outside_root`. Under a declared scope, `git apply`, `patch` with no file
  operand, `xargs`/`find -exec`/`-delete` running a writer, and a recursive `rm`
  of a pattern write files the command text does not name and are refused as
  `command.substitution`; with no scope they are unchanged. DevCouncil pin
  `ec26e906`.
- Subprocess cost per tool call. The turn-start baseline seeds its scratch
  index from a copy of the repository's own index instead of `read-tree HEAD`,
  so `git add -A` reuses git's stat cache and re-hashes only changed files; the
  tree id is unchanged and a seed git refuses falls back to the old route.
  Untracked files in a diff are rendered by one `git diff` over an
  intent-to-add scratch index instead of one process each (258 git processes
  for 256 files became 5), and anything the batch cannot attribute exactly
  falls back to the per-file route. `graph_query`, `code_dead`, `graph_context`
  and the new-file reuse check read `devmap status` once per call instead of
  two or three times, and `graph_context` runs its per-file `devmap deps`
  queries five at a time, in input order, stopping on cancel. Measured numbers
  and the items closed without a change (dcgrep index, task cache, secret
  pattern fold, concurrent tool dispatch) are on the card ft-9bff2fd4.
- `docs/WORKBENCH.md` documents the bounded retention policy `store.compact`
  enforces (DevCouncil `docs/workbench-retention.md`).

- The crate-pin mirror check has one owner, `manvi/devcouncil/crate_pins_test.go`,
  and it compares against DevCouncil at the pinned commit, not the sibling
  working tree. The hand-rolled TOML check in `check-release.mjs` is deleted.
- A TUI repaints on the 100ms tick only while something animates (a running
  turn, a pending approval, the dashboard, a notice, the empty screen's rain,
  the composer's rotating tip); an idle terminal no longer redraws ten times a
  second.
- Session saves encode only the events appended since the previous save, and
  read the previous generation's dates from memory rather than parsing it:
  allocations per save of a 5000-event log fall from about 15,300 to about 230
  and the save is about a fifth faster. The file format, generation numbering,
  conflict rules and crash safety are unchanged.

- The gate certifies the build that ships. The dependency allowlist, both lint
  sets, `govulncheck` and `nilaway` also run under DevCouncil's
  `gusset-engine/cgo-env.sh` exports, and the cgo allowlist names the gusset
  engine. `go mod tidy -diff` is gated, `native/` (the desktop broker) gets
  format, clippy and tests, `GOOS=windows go vet ./...` guards the tests'
  portability, CI gains a `windows-latest` job that builds and tests the cgo-off
  Go plane, and CI installs golangci-lint, govulncheck, nilaway, cargo-audit,
  Rust and node at the versions in `scripts/tool-versions.env`.
- The local provider's credential seam returns `(Secret, present, error)`
  instead of a `samber/mo` Option, and `samber/mo` is removed from `go.mod`.
- `manvi providers` is a table: a ready count, ready providers first, a status
  mark and the state in their own columns, the credential's source and length
  (and the Anthropic workspace, when one is set), and for a missing key the
  variables to set with where to get one on the line beneath. It is coloured
  with the session's theme on a terminal and plain in a pipe or in `/providers`
  inside the full-screen face. `manvi doctor` output is unchanged.
- Pins move to DevCouncil `acfaa229` (v0.2.4 line) and gusset `23e925b`. DevCouncil's
  read-only command allowlist now judges each command's arguments, so
  `git diff --output=`, `git diff --no-index` outside the root and pytest's
  `--junitxml`/`--basetemp` no longer pass as read-only. `policy.ReadRefused`
  is gone upstream; `grep`'s secret-path filter asks `policy.ClassifyRead` and
  withholds any path it does not class as readable, as before.

- The end-of-turn check no longer reports a clean pass for a turn that deleted
  files: a path that is gone is recorded as omitted and a would-be `passed`
  becomes `degraded` (`devcouncil.VerifyPresent`, shared with `work.verify.task`).
- Anthropic requests use automatic prompt caching (top-level
  `cache_control: ephemeral`). An agent loop now reads the history it already
  sent instead of paying full input price for it on every turn.
- An Anthropic stream that ends before `message_stop` is an error, not a
  response. A connection closed mid-message used to produce a truncated
  response that looked complete, with no output tokens in its usage.
- Haiku 4.5 requests no longer send `thinking: {type: "adaptive"}`, which
  that model rejects with a 400.
- Anthropic usage reports `InputTokens` as the whole prompt, including cached
  tokens, as the OpenAI-compatible and Gemini adapters already did. It was the
  uncached remainder alone.
- `llm/budget` is now an account ledger rather than a single-run campaign.
  - Prices are per model and cache-aware.
  - Reservations are sized from the request.
  - Settled spend folds into totals, so the file no longer grows per request
    (it used to stop at 4096 attempts).
  - A per-operation `flock` replaces the exclusive lock, so many sessions can
    share one limit.
  - The 60-second deadline the wrapper put on every stream is gone; it would
    have cut off long reasoning turns.

- Policy decisions use Go's fnmatch in every build, not the Gusset engine.
  This covers `manvi` CLI gates and `serve`'s `policy.check.file` and
  `policy.check.command`. The answers are the same, since the engine was held
  equal to fnmatch, and fnmatch gives them about twice as fast (DevCouncil's
  `docs/gusset-candidates.md` has the A/B). `serve` no longer refuses a policy
  check with `E_INTERNAL` when the engine fails its check, and no decision
  comes back as `path.engine_unavailable` or `command.engine_unavailable`.
  Those refusals guarded an engine that no longer decides anything. Release
  binaries still link the engine, and `manvi gusset-check` still proves it.
  `gussetcheck.Matcher` and `gussetcheck.Ready` are removed.
- The DevCouncil pin moves to `ad5c941c` (DevCouncil v0.2.4 line, by way of
  `a29a11b`), which carries `dc-redact`, the substitution ruling the `serve`
  policy tests pin, and dc-store workbench schema 11, so a release build no
  longer refuses a profile a current DevCouncil or GitPulse has upgraded. The
  `dc-*` crates built here now report DevCouncil's version, 0.2.4.
- **`contracts/` is checked against DevCouncil at the pin.**
  `scripts/check-release.mjs` compares every contract file with DevCouncil's
  `backend/contracts` at the commit `scripts/module-pins.txt` pins, and
  `contracts/CHECKSUMS` with this copy's own files; it used to check only that
  the copy agreed with itself. The mirror is refreshed to `ad5c941c`:
  `verdict_json` is described as the `PolicyVerdict` projection the ledger
  stores, and the owner paths name DevCouncil's sources. The unused
  `contracts/tools/checksums.py` is removed, as it was upstream.
- A managed attempt's one turn now opens with what the launcher alone knows,
  ahead of the store's brief: the turn is unattended; an `inspect` attempt is
  told not to modify files or change the task's status, and every other mode
  is told when to mark the task done with `gitpulse_complete_task`; nothing is
  published on the user's behalf. A Claude session is also told to read the
  repository's AGENTS.md and CLAUDE.md itself. It runs with
  `--setting-sources user`, which leaves the project CLAUDE.md out of its
  context (measured on Claude Code 2.1.289). How to work comes from the brief's
  own `## Agent guidance` section (DevCouncil dc-store), which the turn carries
  unchanged; a brief without that section is not described as having it.
- A managed Codex run that ends on a server request the adapter does not answer
  now records `unsupported Codex callback "<method>"; no response was granted`
  as its reason. MCP elicitation, dynamic tool calls, account token refresh,
  attestation and the legacy `applyPatchApproval` / `execCommandApproval`
  requests carry no `itemId` or no `threadId` (codex-cli 0.153.4 schema), so
  they used to fail the turn-identity check first and the run read only
  "Codex callback has no matching active turn". The callback is still refused,
  and nothing reaches the decision queue.
- Preparation bounds the composed turn at 128 KiB, not the brief alone. A brief
  just under the limit used to be claimed and its provider started, then
  refused by the adapter when the turn was sent.
- The opt-in that lets cross-boundary tests skip when a toolchain is missing is
  renamed `MANVI_TEST_ALLOW_SKIP` → `DEVCOUNCIL_TEST_ALLOW_SKIP`, since the
  helper is DevCouncil's `testsupport` (GAP-19). The old name no longer opts
  anything in: a test that reaches a missing prerequisite with it set fails and
  names the new variable, and `verify.sh` refuses either name. The build lock
  and stable binary copies move to `.devcouncil-testbin.lock` and
  `target/devcouncil-testbin/`; an existing `target/manvi-testbin/` is no longer
  used and goes with the next `cargo clean`.

- The docs tooling (the mermaid grammar gate, jsdom) is provisioned with **bun**
  instead of npm: `bun.lock` replaces `package-lock.json`, `package.json` pins
  `packageManager: bun@1.4.2`, and `verify.sh` installs with
  `bun install --frozen-lockfile`. The parser still runs on node. Dependabot
  moves to the `bun` ecosystem and CI sets up bun in place of the npm cache.
  Nothing here reaches the `manvi` binary.
- `verify.sh` gains a `Docs tooling — supply chain` step running `bun audit`
  against `bun.lock`. GitHub's dependency graph does not read `bun.lock`, so
  Dependabot raises no alerts for it; this step is what catches a vulnerable
  package. Without bun the step reports `NOT COVERED` instead of passing.
- Docs: `ARCHITECTURE.md`, `README.md` and the docs index no longer claim a
  `CGO_ENABLED=0` / zero-dependency shipped binary, matching the v0.0.6 engine
  link. The visual architecture guide is rewritten with fuller descriptions of
  each plane, ladder rung, posture and lifecycle stage.

- **Long turns and long sessions no longer slow down with their own length.**
  Every agent step copied the whole conversation two or three times through a
  JSON round trip, so a turn's cost grew with the square of its steps; the
  copy is now structural (about 57× faster on a 300-message history) and the
  per-step invariant check no longer copies at all. What is sent to a
  provider is byte-for-byte unchanged, so prompt caching is unaffected. Other
  costs taken off the hot paths, none of which changes what is written,
  sent or shown:
  - a session save encodes each event once instead of three times;
  - a large tool result is encoded and scrubbed before the session log's
    lock is taken, not while every reader waits;
  - streamed lines are no longer copied an extra time, and MCP replies (up to
    16 MiB) are decoded once instead of twice;
  - clients of local model servers share one connection pool, so a
    capability probe reuses a warm connection instead of opening new ones and
    leaving the old to idle out;
  - `mcp_list_tools` starts its servers concurrently;
  - `grep` checks whether a file is a credential file once per file, not once
    per matching line;
  - a new session reuses the code graph already loaded unless the file changed;
  - the TUI lays out only the entries that changed, rather than the whole
    transcript, at most once per width per frame;
  - hosted providers keep up to 64 idle connections per host instead of
    `net/http`'s default of two, so a fan-out over HTTP/1.1 stops paying a
    fresh TLS handshake per sub-agent per step (a replaced
    `http.DefaultTransport` is still used as it stands);
  - a stream's 1 MiB read buffer is recycled once the stream ends rather than
    allocated per model call;
  - the Gemini adapter decodes each streamed event once instead of twice;
  - `get_diff` and verification render untracked files eight at a time
    instead of one after another (300 new files: ~840 ms → ~390 ms), with the
    same bytes, order, budget cuts and notes as before;
  - `find_files` skips a base-name match that cannot succeed;
  - the TUI renders a streaming reply incrementally (a long reply: ~5 s of
    layout and 2.4 GB of allocation → ~1 s and 51 MB), caps reasoning like
    tool results, and keeps each entry's lowercased text for search.
- **`manvi serve`: `capability.probe` reuses a successful answer** for a repeat
  probe with identical parameters for up to the local adapter's discovery TTL
  (60 s — the freshness the harness already accepts on its own request path).
  A changed base URL or any other changed parameter probes afresh; failures and
  declared-window fallbacks are never reused, and a "not served" answer from a
  reused probe is re-asked of the server before it is returned, so a retry
  after starting a server or pulling a model still sees the change. A repeated
  probe went from two to four HTTP round trips on the sidecar's dispatch loop
  to none.
- **The TUI draws at most 2,000 lines or 64 KiB of a tool result, a model's
  reasoning, an error or a harness message**, followed by one line saying how
  much was not drawn. A multi-megabyte `read_file` or
  command output used to become tens of thousands of rows, rebuilt on every
  resize, fold and theme switch. The entry keeps the whole result: search
  still finds text past the cut.

### Fixed

- `ANTHROPIC_BASE_URL` is read as the host root, as the vendor SDK and Claude
  Code read it. Manvi used to treat it as including `/v1`, so the value those
  tools set (`https://api.anthropic.com`) requested `/messages` and every turn,
  including `manvi probe anthropic`, was refused with a 404 before any content.
  A value ending in `/v1` (with or without a trailing slash) keeps working: the
  segment is dropped rather than doubled.
- The end-of-turn check and `work.verify.task` no longer demote an otherwise
  passed verdict because no coverage file was supplied. The note stays on the
  report (`diff_coverage: no coverage file was supplied, so every changed file
  is reported unmeasured; pass one with --coverage or MANVI_COVERAGE to get a
  real answer`). A missing binary, an empty diff, or an omitted path still
  demotes. `work.verify.task` asks DevMap for affected tests in groups of 16
  targets, which is what the producer accepts. A change of up to 128 paths is
  split across those groups, and the split itself does not degrade the
  verdict. A failed batch, a truncated answer, or a walk that stopped short
  still does. Past 128 paths, only the first 128 are queried and the verdict
  is degraded for the cap, as before.
- An MCP request write that fails because the child closed stdin waits up to
  2 seconds, or until the call's context ends, for the server's read loop to
  drain stderr. The error then includes what the exiting server reported
  (`— the server reported: …`) when it wrote diagnostics. It used to return
  at once, so the same failure carried that explanation or not depending on
  whether stderr had been drained yet.
- `devcouncil_git_commit`'s staged-content scan forces `a/` and `b/` prefixes,
  passes `--no-ext-diff` and `--no-textconv`, unquotes a C-quoted name, and
  counts hunk lines from the hunk header. With `diff.noprefix`,
  `diff.mnemonicPrefix`, or a quoted name, the scan used to skip the file's
  content, and an added line beginning `++ ` used to end it. An added line
  it cannot attribute to a path, or a hunk header it cannot read, fails the
  commit closed.
- An artifact name is refused when any path component is a metadata sidecar,
  ignoring case, or a store temporary (a leading dot, the base name, 16 hex
  digits and `.tmp`). On a case-insensitive filesystem `x.META.JSON` is the
  sidecar of `x`, and a directory named `x.meta.json` occupies that name. A
  leftover write temporary is not listed as an artifact.
- `work.tasks.suggest` spends its link-read budget best-first, and only on
  inbox, backlog and ready cards: cards the request's repository and priority
  keep, then by priority, due date and board position. `in_progress` and
  `review` cards are not read. A task whose links were not read is counted
  under `excluded.unread` (required on the suggest result) and is not
  suggested or listed as blocked. `board.complete` is false when any open
  task's links were not read, and `board.unhydrated` counts those tasks in
  any column. A `repository_id` limits every count and the blocked list to
  that repository; a task outside it is not counted as filtered. Whether a
  task is blocked, or a duplicate, is still judged against the whole board.
  Inside a `duplicate_of` cycle the task with the lowest id is the one that
  can be suggested. Blocker ids on a blocked task are unique. An evidence
  list cut off before a verification record counts that candidate as
  unchecked. A suggestion with no ranking signal serializes `signals` as
  `[]`, and a task overdue by less than a day says "overdue".

- A file the agent rewrites is replaced, not truncated: the new content goes to
  a temporary sibling, is fsynced, and is renamed over the original, so a write
  that fails part-way (disk full, quota, I/O error) leaves the original intact.
  A failed fsync or close now fails the write, and a write that fails after the
  file may have changed still names the path so the end-of-turn check looks at
  it. The same applies to targets outside the repository.
- Artifact store: names ending in `.meta.json` are refused (they collided with
  another artifact's metadata), `Create` is exclusive, writes are atomic,
  `Update` no longer creates an artifact or resets its revision history over a
  missing or corrupt metadata file, and a failed write keeps the previous
  revision. `Update` on an artifact that does not exist is now an error.
- An untracked file that cannot be rendered into the verification diff (an
  unreadable file, a deadline that ran out mid-fan-out) is named in the diff
  notes with the reason (and "rendered N of M") instead of being dropped
  silently, and any diff shortfall makes `devcouncil_verify_task` report
  `verdict: "degraded"` with `passed: false`: never a pass, and never a failure
  on that account alone. A blocking gap still gives `failed`.
- The release workflow can publish. The publish job now fetches the pinned
  DevCouncil before `scripts/check-release.mjs` reads it, a tag no longer builds
  or publishes unless `verify.yml` passed at that commit
  (`scripts/release-verify-gate.sh`), every checkout drops its credentials, and
  Rust and Node are pinned (`1.99.0`, `22.22`). Releases carry `PROVENANCE.json`
  beside `SHA256SUMS`; neither is a signature (see the v0.0.6 notes). A
  `workflow_dispatch` run is a dry run that stops at `gh release create`.
- `check-release.mjs` fails by default when a sibling DevCouncil or gusset is
  not exactly at its pin, naming its HEAD, the pin, the commit distance and
  whether it is dirty. `--allow-unpinned` or `MANVI_ALLOW_UNPINNED_MODULES=1`
  turns that into a `NOT COVERED` line on a developer machine; CI, `--tag` and
  `--require-pins` ignore it.
- `scripts/fetch-modules.sh --link-main` lets a worktree nested under the main
  checkout build: it links the main worktree's pinned siblings instead of
  cloning, and refuses to replace anything that exists.
- Bench containment no longer leaks hidden tests and reference solutions through
  git. The shell and the verifier's checker and worker now also cannot read the
  git dir and common dir enclosing the benchmark (or a task), nor any other
  worktree registered in that repository (`git_guard_roots`), so
  `git show HEAD:bench/tasks/<t>/hidden_test.py`, `git cat-file` and
  `git -C .. log` are refused. The verifier's worker on macOS now denies
  network, as bwrap's `--unshare-net` already did on Linux. `containment_proves_itself`
  probes the git dirs. The shell's own network is unchanged on both platforms.
- Bench: the bootstrap draw is inlined (about 2.5x to 3x faster, bit-identical
  RNG stream, pinned by a randrange oracle in `test_stats.py`); the nine copied
  `check()` helpers are one `mh/checks.py`; `verify.sh` lints `bench/` and
  `scripts/*.py` with ruff's F and E9 rules (NOT COVERED when ruff is absent).
- `agent.CountRequestTokens` priced an image at zero tokens, so a computer-use
  session of screenshots never compacted. Images, top level or inside a tool
  result, now cost `ceil(w/28) * ceil(h/28)` visual tokens, capped at 4,784.
- `workflow.ResultFromState` and `computer.StuckReasonCode` guessed the failure
  code from the phase and from substrings of free text: a deadline or action
  limit reported `checkpoint_failed`, an external-interaction pause or human
  takeover reported `ambiguous_target` or `observation_budget`, and native text
  mentioning a "deadline" reported `deadline_near`. Both now read a typed
  `State.Cause`; `human_denied` is produced for a denied approval.
- Catalog publication never synced the directory after linking or renaming the
  published name, so a power loss could lose a revision.
- `Client.Act` and `Client.HumanAct` were one 193-node clone; they share
  `dispatch`.

- `verify.sh` and CI no longer pass when a check failed or never ran. The
  command-gate differential, the documentation contract and the cross-boundary
  counts read their `go test` run's exit status instead of masking it with
  `|| true`; a failed `go list` is not an empty dependency surface; the lint
  debt ratchet refuses a report holding `typecheck` rows or a failed run; the
  `nilaway` ceiling refuses a run in which a package dropped out of the
  analysis; and the nightly `--race` and `--fuzz` jobs keep a log and run the
  same missing-tool and unlisted-gap guards as the main job
  (`scripts/check-verify-log.sh`, with a per-mode `modes` field in
  `scripts/verify-expected-gaps.json`). The suite runs once, as `go test -json`,
  instead of twice.
- Provider streams that end without their terminal event no longer settle as
  success. openaicompat/xAI (no `finish_reason` and no `[DONE]`), anthropic (no
  `message_stop`) and gemini (no `interaction.completed` or `done`) now fail with
  a retryable `transport.TruncatedStream` error instead of running half-received
  tool calls as `{}` and recording zero usage; the budget ledger settles such an
  attempt at the prompt usage the stream reported or at its worst-case
  reservation. A gemini interaction that ends `failed` or `cancelled` is an error
  naming the status, and a tool call that was never closed (`content_block_stop`,
  `step.stop`) and carries no arguments is never surfaced as `{}`. A final
  `data: [DONE]` with no trailing blank line is a clean end (`SSE.Terminated`).
- Every provider client now bounds the wait for response headers
  (`Client.ResponseHeaderTimeout`: 2 minutes hosted, the 15-minute first-token
  budget on loopback; `openaicompat.Options.HeaderTimeout`,
  `SetResponseHeaderTimeout` on anthropic and gemini). It is a time-to-first-byte
  bound and never cuts off a stream already flowing; a timeout is a typed,
  retryable `transport.ErrHeaderTimeout`. The stream preflight that gemini had is
  now `transport.PreflightStream`, bounded by the first-token budget, and
  anthropic and openaicompat use it: an `overloaded_error`/`api_error` (or a
  transient openaicompat `error` chunk) that arrives before any content is
  retried like the 529/5xx it stands for, never after content has been emitted.
- openaicompat no longer rewrites string arguments (`,]` and `,}` inside string
  values were stripped by the JSON repair) and no longer runs prose as tool calls:
  text-channel tool-call recovery is `Options.TextToolFallback`, on for `local`
  and off for hosted xAI, and a fenced-JSON call is recovered only when nothing
  follows it. A call whose arguments were rewritten is reported as
  `Decoding.ArgumentsRepaired`.
- A shell command whose operand or input redirection names a secret path
  (`cat .env`, `cp secrets/x y`, `base64 < .env`) is refused by a new hard rule,
  `command.secret_read`, in every posture except `yolo`. Under the default dev
  posture it was a soft `command.no_lease` the posture demoted, so the shell
  printed credentials `devcouncil_read_file` refuses. `devcouncil_git_commit`
  now also refuses staged content that is, or contains, what a secret-path file
  or a known credential holds, so `cp .env notes.txt` then stage and commit no
  longer puts the credential in history under another name.
- `docs/POLICY_AND_SAFETY.md` named rules that do not exist (`cmd.secrets.leak`,
  `cmd.shell.destructive`, `path.credential`, ...). It now names only catalogue
  rules, says plainly that destructive commands have no dedicated rule, and a
  contract test checks every rule id the page mentions against the catalogue.

- The read gate now covers every tool that can return repository bytes, through
  one owner (`readRefusal`, `withholdDiff`, `withholdHistoryDiff` in
  `devcouncil/readauth.go`). `devcouncil_get_diff` withheld nothing, so an
  untracked or modified `.env` was rendered; `devcouncil_grep` and `get_diff`
  judged the name only, so a hard link to `.env` leaked; `devcouncil_git_show`
  printed a patch that adds a credential from history; `devcouncil_read_file`
  judged the typed name but opened the path the process working directory
  resolved it to; and the code graph's source spans were not judged at all.
  Each result now names what it withheld and the rule (`path.secret_read`, or
  `path.aliased_read` for a file with more than one name). A test enumerates
  the registry's read-only tools and fails if one is not classified.

- Secrets forwarded to an MCP server (declared `env` values and
  `env_passthrough` variables) are now scrubbed from what the server says on
  stderr, which every failed call attaches to its error. The tool, session-log,
  run, TUI, serve and watch scrubbers are all built by one function
  (`newArmedScrubber`) that also watches GitHub's token variables, so the
  quick-action and tool paths cannot drift apart again. Before, only provider
  keys were watched and a server echoing its token put it in the session file
  and the next request.

- `devcouncil_spawn_subagents` no longer runs an unregistered role `type` as a
  write-capable child on the parent's whole tool surface. Both dispatchers
  now resolve roles through one function (`resolveRole`): an unregistered name
  runs read-only and is reported as `unknown_types` on the result and
  `unknown_type` on the child's outcome. Previously only
  `devcouncil_invoke_subagent` failed closed.

- The end-of-turn check no longer skips a turn whose writes carried a policy
  rule. `progress.mutated` read any `Rule` as "refused", but the gate attaches
  one to allowed results too (demotion, grant, protected-file warning), so
  under `--yolo`, advisory mode, a grant, or a leased write to `package.json`
  the turn reported `Mutated=false` and the sensor answered "no change".
  Only `Blocked` now means refused.

- TUI: the loop no longer deadlocks on its own queue (its own notices and turn-start bookkeeping are sent without blocking and drained in the same iteration), every producer outside the loop (event sink, `Send`, session effects, a turn's final report, the approval seam) returns once the runner stops instead of parking forever, and quitting now cancels every running turn and waits (bounded, 15s) for it to finish saving its log before `Run` returns, so session leases are released only after the turns have ended.
- Managed runs: an approval whose decision was delivered no longer fails a Claude run at the callback's expiry (expiry applies only to callbacks still awaiting a person) and its decision row now ends `resolved` ("Decision delivered to the provider") rather than `cancelled`, "delivery may be uncertain"; a Claude `control_cancel_request` withdraws the pending callback (row `cancelled`) and an answer racing it no longer fails the run; a `Prepare` that failed before `runs.claim` no longer locks the run id in the process; the 32 MiB stdout cap is documented as per session and its failure reason says so.
- The end-of-turn check no longer loses the turn's pre-turn baseline after its first read: a bounced turn's re-check now runs against the same captured tree instead of being forced to `degraded` with a false "no pre-turn baseline was recorded".
- `Loop.Run` closes the turn and step it opened on every exit, so a provider failure, a cancel or a refused pre-step no longer leaves a `turn.start` with no `turn.end` (or a dangling `step/start`) in the log and the NDJSON stream; `NewLoop` refuses a nil bus instead of letting `Run` panic.
- `kill_all` no longer reports finished or already-terminating sub-agents as termination failures, a second kill of a `canceling` child is refused instead of reported as success, a child whose completion is refused after a kill ends `errored` rather than `canceling` forever, and the instance manager keeps at most 128 finished instances.
- MCP client: a server-initiated request is now answered instead of dropped (`ping` gets an empty result, every other method, `roots/list` included, gets -32601), `initialize` no longer advertises a roots capability nothing serves, and a `Call` that times out or is cancelled sends `notifications/cancelled` with its request id so a non-idempotent tool is not left running unannounced. Spec: modelcontextprotocol.io basic/utilities/ping, basic/utilities/cancellation, client/roots.
- `manvi serve`: stopping a managed run now ends it for every session, not only
  process-backed ones. `drive` ran on its own `Background` context, so a
  session that obeys only the context it is handed ignored `Stop` until the
  45-minute bound; it now derives from the job's context (the bound is kept).
  A run stopped while its provider was still starting is recorded
  `interrupted` rather than `unresolved`. `ManagedRunner.Stop` has tests for
  preparing, awaiting activation and running, double stop, stop after done and
  stop racing activation.
- `local.scan` no longer fans out without bound: more than 64 `endpoints` is
  refused `E_BAD_REQUEST` naming the cap, and endpoint probes and per-model
  capability questions run on worker pools of 8 each instead of one goroutine
  apiece (cancelling the scan skips the unstarted ones). Endpoints are still
  not restricted to loopback, because this plane is host-owned and a model
  server on the LAN is a legitimate target; the doc comment says so.
- `policy.check.command` honours the `allowed_commands` a host's `scope`
  declares, and names that scope's task on the decision. `serve.HostScope` had
  no field for them, so GitPulse's bound-task commands were dropped in decoding
  and came back `command.not_allowed`: denied with the allowlist enforced,
  demoted without it. Hard rules still run first; a scope allowlist admits
  nothing they refuse.
- `manvi serve` no longer answers one request at a time. Cheap operations
  (`hello`, the policy checks, `chat.*`, `work.runs.managed.stop`) are
  answered on the read loop; anything that can block runs on a lane per
  operation family (local probes, devmap, managed launch, workbench), in
  arrival order within the family, under its own deadline. A stop sent while a
  managed prepare waited on a provider's handshake used to wait behind it, and
  a host that timed out tore the sidecar down with every session it hosted. A
  lane holds at most 32 waiting requests; past that a request is answered
  `E_BUSY` (retryable) at once. Responses on different lanes can arrive in
  either order; as before, hosts correlate by id.
- Cache writes were dropped when a turn's usage was summed, for the parent and
  for every sub-agent, so the dearest input tokens a turn bought were reported
  as never having been bought. Each child's usage now also names its model and
  carries its cost.

- Wrapping text no longer hangs when a character is wider than the line
  (a double-width character at width 1); it is placed on a line of its own.
- **The TUI saves every turn of a session, not only the first.** Each save
  built a new session store, and a store refuses to replace a saved
  generation it has no record of writing — so from the second turn on every
  save was refused as another run's work, and the session silently stopped
  being saved. Sessions from affected builds kept their first turn.
- After a theme switch, a transcript long enough to scroll kept drawing the
  old theme's colours until the next event arrived.
- `GOOS=windows go build ./...` compiles again; it had failed on
  `syscall.Flock` since the spend cap landed. The ledger takes LockFileEx on
  Windows and skips the directory fsync Windows cannot do. The Windows path
  compiles and vets but has not been run on Windows.
- A metered response that finished while its caller was being cancelled is
  settled at its reported usage. It used to keep its whole worst-case
  reservation.
- **Read-only commands no longer write to the repository, and the managed
  `.gitignore` rules no longer reach past the harness's own state.** Every
  command except `help` and `version` created `.devcouncil/` and appended
  about fifty ignore rules to `.gitignore`. That included `logo`, `flags`,
  `providers`, `tools`, an unknown command and a usage error, and outside a
  git repository it created a new `.gitignore`. The rules included
  repository-wide `*.sqlite`, `*.db`, `.claude*`, `.cursor/` and `logs/`, which
  hid tracked fixtures and checked-in agent settings. Now:
  - Only commands that keep state prepare the repository: the face, `tui`,
    `run`, `serve`, `watch`, `doctor`, `tool`, `allow`, `lease
    list|acquire|release` and `map build|rebuild`. `manvi tools` also stopped
    creating `.devcouncil/artifacts/`, which it did even with
    `MANVI_HARNESS_INIT_ENABLED=false`, because the artifact store now creates
    its directory on its first write.
  - The managed rules are `.devcouncil/*`, `!/.devcouncil/` and
    `!.devcouncil/config.yaml`, plus the anchored path of anything relocated
    inside the repository with `MANVI_STATE_DIR`, `MANVI_STORE_DB` or
    `MANVI_GRAPH`.
  - A rule that would ignore a tracked file is not written, and stderr names
    the file. Git decides which files match.
  - No `.gitignore` is written outside a git working tree.

  A repository that already received the old rules keeps them; delete any you
  do not want.
- **Manvi no longer re-includes nested `.devcouncil/` caches in a repository's
  `.gitignore`.** Its managed rules carried an unanchored `!.devcouncil/`.
  Rules are matched by text and appended last, so in a repository that
  already re-includes only its own state directory with `!/.devcouncil/`
  (DevCouncil does), any command — `manvi gusset-check` included — appended
  the unanchored form, and, being last, it re-included every nested
  `.devcouncil/` index cache the file had been written to keep out. The rule
  is now `!/.devcouncil/`. A repository that already received the old line
  keeps it; replace it with `!/.devcouncil/` by hand.

## [0.0.6] — 2026-09-30

### Changed

- Pins move to gusset 92c2056 (DevCouncil 3b58dd7): handles dropped to the
  GC backstop close at most four at a time, so a burst of them no longer
  leaves one OS thread per handle in the process.
- A policy question the engine does not answer within 250 ms is answered by
  fnmatch (DevCouncil 63aa5e5) instead of denied as `engine_unavailable`: a
  busy engine is not a broken one. `manvi` names a failed engine check on
  stderr at startup. macOS release binaries are linked for macOS 12.0 and
  refused if they record a newer minimum.
- **Release binaries link the Gusset engine.** They were `CGO_ENABLED=0`, so
  the engine that now makes policy decisions was absent from everything
  shipped. Each target builds on a native runner (`macos-15` for both darwin
  architectures, `ubuntu-latest`, `ubuntu-24.04-arm`); Linux binaries are fully
  static against musl through DevCouncil's `cgo-env.sh --target`, and every
  binary must pass its own `gusset-check` before upload. The asset names are
  unchanged. `MANVI_RELEASE_ENGINE=0 scripts/release-build.sh` still builds
  the cgo-off binary for a local dry run. Docs amended: the "`CGO_ENABLED=0`
  for every shipped build" rule is now "one linked archive, the Gusset
  umbrella".
- **Policy decisions are made by the Gusset engine in a cgo build.** Every
  pattern question the write, read and command ladders ask — secret paths,
  restricted and protected paths, planned-file globs, command allowlists —
  now crosses into DevCouncil's dc-glob engine in `manvi serve`, in the
  attended session's gate, and in `manvi check`. Before, the engine was a
  health check and Go's fnmatch decided. Answers are held equal to fnmatch's
  by the CPython fixture, a fuzz differential through the boundary, and
  DevCouncil's policy suite re-run with the engine as every gate's default.
  A matcher that cannot answer mid-decision is a hard denial under the new
  `path.engine_unavailable` / `command.engine_unavailable` rules (added to
  `contracts/verdict.schema.json`), never a guessed bool. A `CGO_ENABLED=0`
  build has no engine and keeps fnmatch.
- `devcouncil_git_stage` and `devcouncil_git_commit` ask the gate's matcher
  for the secret-path check, so they read the list exactly as the write
  ladder does; a matcher error refuses the stage or commit and says the check
  did not run.
- `manvi gusset-check` now runs `gussetcheck.SelfTest`: CPython fnmatch
  parity through the boundary, the batched match-any path, and a deliberate
  Rust panic inside the linked archive on a throwaway handle, which must come
  back as `ErrPanic` then `ErrPoisoned` while the shared handle keeps matching.
  Rust prints the induced panic to stderr; that line is the proof running. The
  policy plane's `Ready` still runs the panic-free `Run`.
- `manvi serve` releases the engine handle on exit through
  `gussetcheck.Shutdown(2s)`: jobs are cancelled and the join is bounded, so a
  stuck engine is reported as a shutdown error and left to process exit rather
  than hanging it.
- `verify.sh` gains an always-on `Go — gusset engine (cgo)` step. The default
  gate is cgo-off, so the only leg that linked the engine was the opt-in race
  run. The DevCouncil host and this step build through DevCouncil's
  `rust/gusset-engine/cgo-env.sh`, which rebuilds the archive every time and
  keys Go's caches on its hash; before, a rebuilt archive could be skipped by
  the Go build cache and a cached test result replayed against the old one.
- The DevCouncil and gusset pins in `scripts/module-pins.txt` move to the
  revisions this was verified against.
- `gussetcheck.Ready` no longer caches a transient failure for the life of
  the process. It was a `sync.Once`: a first check that ran out of its 5 s
  budget, or met an OS resource error opening the handle, refused every later
  policy check until restart. A pass is kept; a verdict (not linked, poisoned
  or panicking engine, parity mismatch) is latched; a transient failure is
  retried after 30 s.
- A policy answer refused by the engine gate now carries a fixed message; the
  engine's own error goes to stderr, as other internal failures already did.
- `manvi serve` and `manvi gusset-check` drain the engine's Rust log ring to
  stderr; nothing read it before, so worker respawns and caught panics were
  evicted unseen.
- `verify.sh`: five `NOT COVERED` lines (skipped tests, an unreadable or stale
  map, starved fuzz targets) printed mid-log but never reached the verdict
  list; they now go through `notcovered` like the rest.
- `verify.sh` runs `bench/paper/test_supplement.py` with the other bench
  tests, so the supplementary-archive check is part of the gate.

---

## [0.0.5] — 2026-09-14

Re-cut from the 2026-09-11 build. The entries below landed after that stamp and
ship under the same version; everything from the original 0.0.5 follows them
unchanged.

### Removed

- **`verify.rigor.enabled` and `verify.diff_coverage.enforce` are gone.**
  DevCouncil retired both as switches nothing read, and `manvi/devcouncil` was
  the last thing still reading them — so the package stopped compiling against
  a current sibling checkout. The gates they named run in `dcverify`, reached
  by finding the binary; neither key ever decided whether a gate ran, so
  setting `enforce: true` bought a belief the run did not honour. Their
  defaults are now the whole behaviour: `stub_detection` findings are always
  kept, and an unmeasured or uncovered diff is always reported and never
  blocks. **A config file or `MANVI_*` variable still setting either key is
  refused by name at startup** — remove them. DevCouncil's own `verification.*`
  spellings in `.devcouncil/config.yaml` are unaffected.

### Changed

- **The macOS input guard is partitioned by what the input can commit.** It
  demanded exact equality across all fifteen `HIDSystemState` counters,
  `MouseMoved` included, so anyone touching the mouse aborted an otherwise
  valid run — a 40-run campaign suspended 17 times while all 40 independent
  saved-state checks passed. Buttons, keys, modifiers, scroll and drags can
  change application state and stay a hard refusal; `MouseMoved` and
  `TabletPointer` cannot press, type, scroll or drag, so element-addressed work
  (`observe`, `AXPress`, `AXValue`) reports them instead of aborting, and still
  revalidates the window, the scoped accessibility fingerprint and the target
  before dispatch. Coordinate-addressed input — `TypeText`, `Click`, `Scroll`,
  every visual click — still refuses motion, because there the pointer position
  is part of the action. *Security impact: this narrows the guard, it does not
  remove it.* Nothing that can change application state is newly admitted, no
  pre-dispatch revalidation is bypassed, and tolerated motion is recorded as
  `pointer_motion` on the observation and receipt so evidence still shows a
  person was present. The field is omitted when nothing was observed, so quiet
  runs serialize exactly as before.
- Document DevCouncil as independently selectable components and modules, Manvi
  as the wrap around them, and GitPulse as a host that takes both for their
  respective jobs.

### Added

- **Claude Code managed adapter.** Added managed session adapter for Claude Code (`codingagent.StartClaude`) driven over stdio `stream-json` transport with `--permission-prompt-tool stdio` approval proxying.
- **Runtime managed provider publishing.** `manvi serve` now dynamically advertises supported `ManagedProviders` in its `HelloResult` handshake payload, enabling clients to verify agent capabilities before claiming runs.
- **Gusset diagnostic check.** Added `manvi gusset-check` CLI subcommand and `gussetcheck` package verifying DevCouncil's linked Gusset diagnostic engine and pool sizing before execution.
- **An external-interaction refusal names the input category.** A refusal said
  only that hardware input changed, so an operator could not tell a person
  using the machine from a misfiring guard — a 40-run campaign suspended 22
  times with no way to attribute one of them. Refusals now name the coarse
  category that moved (`keyboard`, `scroll`, `drag`, `pointer_button`),
  deduplicated and ordered. Deliberately coarse: no counts, keycodes, buttons
  or pointer coordinates reach the message, and a test asserts it.
- **`replay.Decode` takes fixture bytes and a source label**, so a consumer can
  ship a fixture inside its binary. `replay.Load` reads the file and delegates;
  no behaviour change for existing callers. Jarvis's `--provider fixture`
  rehearsal derived its transcript path from `runtime.Caller`, which under
  `-trimpath` resolves to a module-relative name that is not on disk — it
  worked under `go test` and failed in the shipped binary.
- **`TransientObservation` names the re-observable capture failures once** —
  `observation_inconsistent`, `window_changed`, `state_changed`,
  `window_ambiguous`, `window_occluded` — so the execution loop and callers
  outside it agree on what a bounded re-observation may resolve. Jarvis's drift
  diagnostic did not retry at all and failed where replay succeeds.

### Fixed

- **The command-gate differential still ran `go test ./gate` in this
  module.** That package moved to DevCouncil with the rest of the ladder, so
  the count was zero. The gate now runs those tests in the sibling checkout.
- **`dc-verify`'s json contract looked for the host binary inside this
  repository.** The crate is reached through a symlink, so the test's
  grandparent is Manvi, and the binary lives in the DevCouncil checkout.
  The gate builds that host and points `DEVCOUNCIL_BIN` at it.
- **Ubuntu verify could not sandbox the bench stress suite.** AppArmor
  blocks unprivileged user namespaces, so `bwrap` failed with
  `setting up uid map: Permission denied` and every contained check
  failed. The Linux job now allows that namespace before the suite runs.
  The suite still refuses an uncontained shell.
- **The verify job linked the wrong `libgusset.a`.** `devcouncil_gusset_init`
  is exported by DevCouncil's `rust/gusset-engine` umbrella, not by the
  gusset repository archive. CI built the latter and the host link failed
  on both runners. The gate now builds the umbrella and passes its
  directory to the linker first.
- **A server's stderr explanation could lose the race with stdout EOF.**
  GitHub's macOS runner reported a bare connection close and empty
  diagnostics for a server that had written its failure. The stdout reader
  now waits for the stderr reader to finish before failing the pending call.
  The pty ioctl `unsafe.Pointer` calls are marked `#nosec G103`, so the
  gosec count is 392 on both darwin and linux.
- **A missing managed-adapter callback dereferenced a nil pending entry.**
  nilaway counted four new panics in the Claude and Codex responders, which
  put the tree over its ceiling of 78. A missing entry now returns the same
  stale-callback error the preflight already uses.
- **The lint-debt counts were from an earlier golangci-lint.** 2.13.2,
  which CI installs as `@latest`, recounts the same tree. The ratchet
  numbers are the new measurement.
- **The recording proxy read a peer body with no limit, and several tests
  used numeric HTTP statuses.** Both fail the current golangci-lint, which
  is what CI installs. The proxy now refuses a request past 32 MiB instead
  of forwarding a truncated one, and the statuses are the `net/http` names.
- **The dependency allowlist still described the tree from before the
  DevCouncil import.** `go list -deps` names
  `github.com/bharathvbcr/DevCouncil/backend/go_orchestrator`, which is the
  component module this harness imports through the `replace` in
  `manvi/go.mod`. The allowlist now names that module. `gusset` stays off
  it: that import is cgo, and this gate certifies `CGO_ENABLED=0`.
- **`gussetcheck` imported a cgo engine into the `CGO_ENABLED=0` build.**
  `verify.sh` and the release matrix both compile that way, so `go vet` and
  the tag build die on `gusset/internal/ffi` before any test runs. The cgo
  call now lives behind a build tag. A cgo-off binary reports that the
  engine is not linked, and policy checks in that build keep their verdict.
  A cgo build still refuses a policy answer when the handle is poisoned.
  Security impact: the shipped binary does not gain a path around the
  ladder. It also does not link an engine it cannot link, so it does not
  turn every policy answer into `E_INTERNAL`.
- **A tag push would have failed the release, and a green one would have
  shipped the wrong notes.** `go build` on the runner resolves
  `manvi/go.mod`'s replace directives to sibling checkouts that are not in
  the repository, so the matrix dies at the first import — the same failure
  the nightly verify job has been reporting as `go vet`. The build and
  verify workflows now fetch the commits in `scripts/module-pins.txt`
  before Go runs, and refuse a checkout that is some other commit. The
  publish step reads `docs/releases/<tag>.md` with `--notes-file` and edits
  an existing release instead of creating it twice. Notes are not placed in
  an environment variable (GitHub caps those at 48 KB). A missing, empty,
  oversized, still-zipped, or partial asset set fails before `gh release
  create`.
- **Offline deterministic replay rejected its own valid journals.** `NewState`
  allocated `RecoveryCounts` as an empty non-nil map while the field is tagged
  `omitempty`, so encoding dropped it and decoding yielded nil, and a recorded
  trace never compared equal to a recomputed canonical admission.
  `ResultFromState` had the same shape on `Result.Outputs`. Allocating only
  when non-empty restores round-trip equality and leaves the wire format
  byte-identical, so existing evidence bundles and their hashes stay valid. A
  reflective guard now fails any map or slice field tagged `omitempty` but
  allocated empty, so the shape cannot return on a future field.
- **The `crates/` workspace failed to load, not just one member.** A symlinked
  member inherits `workspace = true` from `crates/Cargo.toml` rather than from
  DevCouncil's, so upstream's `sha2` (dc-evidence) and `libc` (dc-proc) had to
  be mirrored there, and `dc-verify`'s path dependency on the new `dc-proc`
  needed a sixth symlink.
- **`devcouncil_dev_inspect` routed to an Extended tool from the Core profile.**
  The tool description and unavailable error recommended `devcouncil_get_gaps`,
  which the core profile does not offer — stranding an agent running under
  `llm.local.core_tools_only` with an unknown-tool error. Replaced with
  `devcouncil_verify_task, manvi map`, which are both in Core, resolving
  `TestNoToolNamesAToolTheCoreProfileDoesNotOffer`.

### Added

- **Profile workbench storage and opt-in `work.*` host operations.**
  Persistent workspaces, board items, enhancement proposals, automation
  schedules, run records, and managed Codex activation over
  `manvi serve --workbench-db`. Storage lives in `dc-store` (`work_*`
  tables); the Go host advertises the operations only when that flag is
  set. Documented in [WORKBENCH.md](docs/WORKBENCH.md).
- **Computer-use foundations, typed multimodal tool results, and a native
  desktop broker.** Tool results carry text or image blocks; Gemini accepts
  image function results; session projection publishes scrubbed events
  without rewriting private image bytes. `computer` drives a Rust
  `manvi-desktop` broker over NDJSON stdio, with optional `llm/budget`
  admission before each HTTP attempt. Documented in
  [COMPUTER_USE_FOUNDATIONS.md](docs/COMPUTER_USE_FOUNDATIONS.md).
- **Workflow capability compiler.** Pure compile/reduce in `manvi/workflow`,
  interpreted by the computer-use runner rather than by the LLM loop.
- **Published module path `github.com/bharathvbcr/Manvi/manvi`.**
  `go install manvi/cmd/manvi@latest` was impossible while the module was the
  bare name `manvi` (`missing dot in first path element`). Remote install is
  now `go install github.com/bharathvbcr/Manvi/manvi/cmd/manvi@latest`;
  contributors keep `go -C manvi install ./cmd/manvi` from a checkout.
- **GitHub Actions release workflow for darwin/linux amd64+arm64.**
  Tag `v*` builds with `CGO_ENABLED=0` and stamps `-X main.stampedVersion`, then
  attaches SHA-256 checksums. No Windows target (see `verify.yml`).
- **Documented `go -C manvi install ./cmd/manvi` as the PATH install one-liner
  for a local checkout.** Puts the CLI in `~/go/bin` (or `GOBIN`) so GUI hosts
  that do not inherit a shell profile can still find it.
- **Retarget analysis-crate symlinks at DevCouncil `rust/`.** `dc-glob`,
  `dc-grep`, `dc-store`, `dc-verify`, and `dc-evidence` follow the flattened
  workspace instead of `rust-port/crates`.
- **Harden enhancement JSON extraction.** Constraint sentences stay verbatim,
  fenced or prefixed model output is still one object, and a stress suite
  covers oversized and adversarial replies.

### Fixed

- **CI would have failed on Linux on its first run.** `.golangci-debt.counts`
  was measured on one platform, and `unconvert` reads 1 finding on darwin
  against 3 on linux — `Stat_t`'s field widths are per-GOOS, so the conversions
  in `devcouncil/safefs.go` are load-bearing on darwin and redundant on linux.
  The ratchet fails on any increase, so a green tree would have gone red on
  `ubuntu-latest` with nothing changed. The conversions now carry the
  portability reason in place, the count is 0 on both platforms, and
  `unconvert` has moved to the enforced set — 21 linters at zero tolerance, 10
  left in the debt file.
- **The Windows CI job would also have failed on its first run**, and its
  premise was wrong. This tree does not build for Windows: `manvi/artifacts`
  fails on `syscall.O_NOFOLLOW` and `manvi/devcouncil` on `syscall.Stat_t`.
  Both are load-bearing — `O_NOFOLLOW` is how the artifact store refuses to
  follow a symlink out of itself, and `Stat_t` carries the inode pin and the
  `st_nlink` hard-link check — so a Windows build needs real equivalents rather
  than stubs. The job is gone and the reason is written down where a reader
  will find it, rather than a green check standing in for a port that does not
  exist.
- **Four documents called the policy ladder "5-tier"; it has six rungs.** The
  guard for this existed and matched only the literal phrase "N-tier policy
  ladder", so a "5-tier ladder", a "5-tier policy gate", a "5-tier evaluation
  ladder" and a "5-tier policy composition" all drifted past it while it
  reported clean. It now matches the number and the noun wherever they appear,
  and reads the HTML guides too — the drift that survived longest was in one of
  them.

### Added

- **`local.scan` on the `manvi serve` protocol**, which lists the model servers
  running on the machine and the models each one advertises. The discovery
  itself already existed — it probes the well-known loopback endpoints
  concurrently and identifies every runtime by asking it, never by assuming
  whichever runtime conventionally holds the port that answered — but no host
  could reach it, because `capability.probe` needs the model name up front and
  that is the answer rather than the question. Every model carries
  `capabilities_known` beside the capability flags, so "does not support tools"
  and "nobody asked" stay two different answers instead of the same `false`.
  Documented in [the host plane reference](docs/SERVE_HOST_PLANE.md), along
  with `chat.forget`, which was on the wire and in the served set but had no
  worked example.
- **Tests for `llm/replay`**, which had none. Its playback half was exercised
  second-hand by eight other packages; its recording half — `Load`,
  `NewRecord`, `Save`, and the recording stream — had been executed by nothing
  at all, in a package whose doc comment offers exactly that as the way a real
  session becomes an offline regression test. It works; it had simply never
  been run. The package goes from 0% self-coverage to 96.8%, with no function
  left unexecuted, and the tree total moves to 82.0%.
- **`SECURITY.md`**, pointing at this repository's private vulnerability
  reporting. It says what counts (a way past a gate, a credential leaving the
  machine, a check that reports success without running) and what does not (the
  `dev` posture doing what `dev` documents, an operator's own allowlist entry).
- **`.github/dependabot.yml`** for all three ecosystems — actions, gomod, and
  cargo. `govulncheck` and `cargo audit` catch a *vulnerable* dependency on
  every run; nothing was watching for a merely old one, and nothing looked at
  the actions at all.

### Changed

- **Every GitHub action is pinned by commit SHA**, with its version in a
  comment beside it. A tag is a mutable reference, and CI is the one place a
  silent substitution would run with a token in scope. Dependabot moves the
  pins; `verify.sh` decides whether the move is safe.
- **`UnusedExports` runs.** The repository's own dead-code detector — written,
  and documented with the defect it exists to catch — was called by nothing. It
  now reports alongside the other contract scans. It stands at 147 findings, of
  which twelve are its own documented blind spot (`internal/testsupport` and
  `llm/adaptertest` exist to be called from tests, and test files are
  deliberately not counted as callers). It reports rather than gates: the
  remaining 135 need reading one at a time, and an allowlist filled in without
  that reading would certify whatever was true the day somebody stopped looking.

### Added

- **Continuous integration.** `.github/workflows/verify.yml` runs `./verify.sh`
  on every pull request and every push to `main`, on Linux and macOS. The
  workflow installs every analysis tool the gate can use and then *fails* if any
  of them turned out to be missing — a gate that could not run must not report
  as one that passed. `--race` and `--fuzz` run nightly and on demand.
- **A statement-coverage gate.** `verify.sh` now measures how much of the tree
  the suite executes (`-coverpkg=./...`, so a package is credited for what any
  test reaches, not only its own) and fails below a floor of 78%. The profile is
  produced by the existing test run rather than a second one. A missing, empty,
  or unparseable profile fails loudly instead of reporting zero.
- **An end-to-end test of the shipped binary.** `manvi/cmd/manvi/zgap_endtoend_test.go`
  runs `manvi run` as a child process against a scripted OpenAI-compatible
  server over real HTTP, and asserts the file the model asked for appears with
  the right bytes, that the result is fed back for a second turn, that a write
  outside the repository root is refused as a hard rule, that the step ceiling
  exits 2, and that an unreachable model server fails non-zero rather than
  rounding to success. Deterministic and offline.
- **Specifications for the last fourteen tools.** `docs/TOOLS_REFERENCE.md` now
  specifies all 44 — tool discovery and activation, sub-agent management,
  artifacts, interactive questions, and MCP — where five categories were
  previously tabulated only. `TestToolsReferenceSpecifiesEveryTool` replaces the
  guard that policed the old disclaimer and now fails the build if a tool ships
  without a specification row.
- **A Windows compile job** in CI. It builds and vets the Go plane and builds
  the Rust plane on `windows-latest`, which is what covers the `_other` half of
  the `procgroup` and `mkfifo` build-tag splits — compiled by nothing else in
  the matrix. It does **not** run the Go suite: `verify.sh` is bash, and whether
  the tests that fork shells and drive the Rust binaries pass on Windows remains
  unestablished. Named as a gap rather than covered by a green check.
- **`CONTRIBUTING.md`** and this changelog.
- **Trade-off 3 in `docs/TRADE_OFFS.md`**: why the provider set is four adapters
  and why a hosted OpenAI-compatible endpoint is not a configuration change.

### Changed

- **Repository search runs on ripgrep's engine.** `dc-grep` joins the analysis
  plane, and `devcouncil_grep`, `devcouncil_find_files`, and `devcouncil_list_dir`
  now enumerate exactly the same file set through one walk and one set of ignore
  rules. A missing `dcgrep` refuses rather than falling back to a second walker
  that would answer the same question differently.
- **The Rust plane takes three dependencies**, declared by the members that need
  them: `rusqlite` (bundled) in `dc-store`, and `grep-regex`, `grep-searcher`,
  and `ignore` in `dc-grep`. `cargo audit` covers all of them on every run.
- **`verify.sh` gates the analysis tools themselves**, runs every fuzz target it
  declares with a per-target budget sized by the rate that target just measured,
  and reports a fuzz finding differently from a fuzz that could not run.

### Fixed

- Every analysis-plane subprocess now gets its own process group, so a killed
  parent cannot leave a child holding the terminal.
- An Anthropic tool call the harness cannot route is refused rather than
  silently dropped.
- The code graph is checked against the commit it was built from; a graph
  describing an older tree reports as unavailable instead of resolving no area
  for every file.
- The command gate's two shell scanners agree; splitting bypasses that one saw
  and the other did not are closed.
- An empty instrumented test run is no longer read as "nothing skipped".
- A `WaitGroup` is added to before it is waited on.

### Documentation

- `devmap` is no longer described as part of the Rust analysis plane. It is an
  external tool this repository does not build, resolved from `PATH` or
  `MANVI_MAP_BINARY`; `crates/` holds four members and `manvi/dc/devmap` is only
  the client. Corrected in `README.md`, `docs/ARCHITECTURE.md`,
  `docs/COMPARISON.md`, and the visual architecture guide.

---

## [0.0.2] — 2026-08-29

### Added

- **End-of-turn check.** The harness runs its own check when a turn ends,
  rather than trusting the turn's own account of itself.
- **Bounded documentation lookup.** `devcouncil_fetch_url` — off by default,
  registered only when an operator sets `MANVI_FETCH_HOSTS`, `https`-only, with
  private and link-local ranges refused on every request and every redirect hop.
- **A Cerebras arm in the benchmark rig**, with a wire suite covering it.

### Fixed

- Bare letters can no longer answer an approval card.
- A cross-arm protocol check could not see the arm it existed to flag.
- Contained Linux episodes were being stamped as uncontained.
- The runner's decode slots are counted, not the ceiling it was offered.

### Changed

- The benchmark paper's headline was replaced with the registered v2 grid, its
  figures regenerated from the v2 report, and the "three inert components" claim
  withdrawn as an upper bound rather than a measurement.

---

## [0.0.1] — 2026-08-29

First tagged release: the MANVI harness, dual-plane in Go and Rust with zero
cgo, the five-rung policy ladder and grants ledger, SQLite task leases across a
process boundary, the native tool suite, the full-screen TUI, multi-provider
support (Anthropic, Gemini, xAI, and local servers), the benchmark rig, and
`verify.sh` as the single gate over all of it.

[Unreleased]: https://github.com/bharathvbcr/Manvi/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/bharathvbcr/Manvi/compare/v0.0.6...v0.1.0
[0.0.6]: https://github.com/bharathvbcr/Manvi/compare/v0.0.5...v0.0.6
[0.0.5]: https://github.com/bharathvbcr/Manvi/compare/v0.0.2...v0.0.5
[0.0.2]: https://github.com/bharathvbcr/Manvi/compare/v0.0.1...v0.0.2
[0.0.1]: https://github.com/bharathvbcr/Manvi/releases/tag/v0.0.1
