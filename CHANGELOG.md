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

### Breaking Changes

- [waylode, jarvis, cli, serve] Budget ledger schema version bumped from 2 to 3 to cover per-process attempt ownership (`owner`, `owner_start`), durable remote job reservations (`durable`, `remote_job_id`, `service_tier`), and daily/run/provider spend buckets. Version 2 ledgers are automatically backed up to `<ledger>.pre-schema-3.bak` before upgrade; schema versions above 3 and unknown JSON fields are strictly rejected.
  - Migration: Upgrade every Manvi binary and host sharing a budget ledger file together; older binaries reject version 3 ledgers.
  - Migration: Verify `<ledger>.pre-schema-3.bak` was created if you need to roll back a shared version 2 ledger.
- [cli] End-of-turn verification failures now exit with status `10` (`verify_failed`) and incomplete or skipped verifications exit with status `11` (`verify_not_run`) instead of exiting `0`.
  - Migration: Update CI scripts and benchmarks that invoke `manvi run` to handle exit codes `10` (verification failed) and `11` (verification not run) distinctly from exit `0` and general error `1`.
- [waylode, cli, serve] Removed `devcouncil_script` and the embedded Starlark script runtime (`go.starlark.net`), shrinking core tool schemas, simplifying `Loop.runCall` and `admitInner`, and removing the 10 ms process-wide heap-polling goroutine.
  - Migration: Replace any workflows or prompts referencing `devcouncil_script` with `devcouncil_batch` for parallel read-only lookups or standard sequential tool calls.
- [cli, serve] `labs-vm` now requires `MANVI_LABS_SESSION_TOKEN` on every metered request and fails closed before dialing the proxy socket when it is unset, empty or whitespace; it also carries the request's Bedrock `service_tier` to the proxy and prices `flex`/`batch` turns from the same rates as `pricing_catalog.json`. (#420, #415)
  - Migration: Set `MANVI_LABS_SESSION_TOKEN` (non-empty) in the environment of every process that makes metered `labs-vm` requests; without it those requests now fail closed before the proxy socket is dialed.
- [waylode, cli, serve] DevCouncil `cc203919b` tightens the command gate, and Manvi follows it: `git commit --no-verify` / `-n`, `core.hooksPath` and `GIT_CONFIG_*` overrides, `git config` writes, `env -i git` and raw plumbing (`update-ref`, `commit-tree`, `send-pack`, `fast-import`) are hard `command.bypass_flag` refusals (reversing the 2026-10-24 `--no-verify` allowance), non-dry-run `git push` is a soft `command.remote_push`, and `gh pr merge|close|reopen` plus mutating `gh api` pull-request calls (a PATCH of the title included) are hard `command.remote_pr_mutation` refusals that no allowlist entry or posture clears. In `manvi serve`, `policy.check.command` therefore refuses an allowlisted `gh pr merge` that it used to allow; Manvi's own guard still keeps the forms DevCouncil does not parse hard. The new shared `devcouncil_policy_check_command` tool (extended profile) previews `devcouncil_exec_command`'s gate decision against the session's task, without `task_id`, `repo_path` or `root` arguments. `contracts/serve.ops.schema.json` gains DevCouncil's additive verify fields (`affected_subsystems`, `breaking`, completeness tiers); re-vendor it into Waylode. (#455)
  - Migration: Hosts that relied on `allowed_commands` to authorise `gh pr merge` / `gh pr close` through `policy.check.command` must run those outside the gate: no Manvi path carries the signed approval ticket DevCouncil now requires.
  - Migration: Agents and scripts that committed with `--no-verify` or through `commit-tree` + `update-ref` inside `devcouncil_exec_command` are now refused before the shell runs.
  - Migration: Re-vendor `contracts/serve.ops.schema.json` into Waylode and run `check:schema-parity`.
- [waylode, jarvis, vani, serve] `manvi serve` no longer puts lowercase workbench store codes on the wire: every Go-owned workbench, verification, board, enhancement and budget-envelope refusal now answers with the canonical uppercase `E_*` code (with explicit retryability: only `E_BUSY` and `E_UNAVAILABLE` are retryable), and a store code outside the table answers `E_INTERNAL` instead of passing through. There is no alias field. The deprecated, off-by-default dc-store CRUD passthrough (`WorkbenchModule.LegacyCRUDProxy`) keeps the raw dc-store codes for protocol 1. Protocol stays 1; `contracts/serve.ops.schema.json` documents the codes. Wire fixtures (`manvi/serve/testdata/wire`) and `scripts/smoke-serve-wire.mjs` now pin them. Waylode accepts both spellings since GitPulse PR #1912; Jarvis and Vani do not branch on these codes. (#479)
  - Migration: Hosts that branch on `error.code` from `work.*` operations: match the new codes. Old → new: `invalid_input` → `E_BAD_REQUEST`, `busy` → `E_BUSY`, `closed` → `E_CLOSED`, `not_found` → `E_NOT_FOUND`, `request_conflict` → `E_REQUEST_CONFLICT`, `revision_conflict` → `E_REVISION_CONFLICT`, `unavailable` → `E_UNAVAILABLE`, `unreadable_remainder` → `E_UNREADABLE_REMAINDER`, `budget_exceeded` → `E_BUDGET_EXCEEDED`, `budget_refused` → `E_BUDGET_REFUSED`, `store_error` → `E_STORE_ERROR`; any other store code → `E_INTERNAL`.
  - Migration: Hosts that read `retryable` keep doing so: it is set from the same table (`E_BUSY` and `E_UNAVAILABLE` true, the rest false).
  - Migration: Hosts still calling the legacy dc-store CRUD passthrough see unchanged raw codes until that passthrough is removed.
- [waylode, jarvis, cli, serve] An MCP server declaration read from a file (`.devcouncil/mcp.json`, `./mcp.json`, `./.mcp.json`, or an on-disk plugin manifest) that sets the legacy `timeout` field is now refused at load. `timeout` decodes as nanoseconds, so `"timeout": 30` meant thirty nanoseconds; the refusal names `timeout_seconds`. Declarations made through the Go API may still set `Timeout`, bounded to 0-3600 s and covered by the authorization fingerprint. (#494)
  - Migration: Replace `"timeout": N` with `"timeout_seconds": S` (whole seconds, 0 to 3600) in every MCP declaration file.
  - Migration: Authorize the server again: a non-zero `timeout_seconds` is covered by the fingerprint, so the edited declaration has a new fingerprint, which the refusal prints.
- [waylode, serve] `work.review.pr` now requires explicit egress consent for every review whose endpoint class is not `loopback`, Amazon Bedrock included: the request must carry `egress_consent: {"approved": true}`, or it is refused with `E_BAD_REQUEST` before any provider call. A `budget_envelope.envelope_token` is spend authority, not egress consent: it is still verified whenever it is sent (a malformed or expired token, or a `max_spend_nano_usd` above its ceiling, is refused for every provider), but it no longer authorizes egress on its own. `egress_consent.provider`, when given, must equal the endpoint class exactly (`aws_bedrock`, `anthropic_api` or `loopback`); a provider's own name is not accepted. A non-`loopback` review also requires the `dcredact` binary and is refused when none is found, unless the operator sets `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION=1`, which falls back to DevCouncil's built-in patterns, prints a `WEAKENED` notice at startup and records `redaction: "builtin"` in the result and in the signed attestation. DevMap slices whose path matches DevCouncil's secret-path rules are withheld from reviewer prompts and listed as omitted. `VerifyPRReviewAttestation` now rejects an attestation signed with the ephemeral key (`manvi-pr-review-ephemeral`) or one with no `redaction` layer; `VerifyPRReviewAttestationWithOptions{AllowEphemeralKey: true}` is the explicit opt-in for local tests. Security impact: this narrows access; nothing is widened. No landed consumer calls `work.review.pr` in the local Waylode or DevCouncil checkouts; DevCouncil #505 and #552 must send the field. Protocol stays 1; the schema change is additive (`egress_consent`, attestation `redaction`). (#529)
  - Migration: Hosts calling `work.review.pr` against Bedrock or the Anthropic API: add `"egress_consent": {"approved": true}` to the params once the operator has agreed that the redacted diff, DevMap context, commit messages and pull request text may leave the machine. Optionally scope it with `"provider": "aws_bedrock"` or `"anthropic_api"` (the exact endpoint class, as reported in the result's `provider.endpoint_class`).
  - Migration: Hosts that relied on a valid `budget_envelope.envelope_token` alone to authorize egress: keep sending the token for spend authority and add `egress_consent` as above.
  - Migration: Operators running `manvi serve` for non-local reviews: install DevCouncil's `dcredact` where `manvi serve` resolves tool binaries (or set `MANVI_REDACT_BINARY`). Only if that is impossible, set `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION=1`, and have hosts refuse or flag attestations with `redaction: "builtin"`.
  - Migration: Hosts that verify attestations with `VerifyPRReviewAttestation`: configure `MANVI_PR_REVIEW_SIGNING_KEY_FILE` so reviews are signed with a pinned key; an ephemeral-key attestation is now rejected.
- [waylode, jarvis, serve] Each `work.review.pr` reviewer now runs in Manvi's read-only `agent.Loop` with its own session log and, when `dcgrep` (`MANVI_GREP_BINARY`) or DevMap is configured, the read-only tools `review_grep`, `review_devmap_outline` and `review_devmap_impact`, for up to 6 steps (12 at most) instead of one single-message request. Defaults that changed: a reviewer with tools may make up to six provider requests plus #518's single JSON repair; the diff is fitted so that six times each reviewer's first request fits its equal share of the ceiling, so a ceiling that covered a whole diff before may now cut it (named in `files_omitted`) or refuse the review with `E_BUDGET_EXCEEDED`; and each reviewer now spends from its own share, so one that runs past its share is refused at that step rather than spending what the others left. Tool results leave the machine in the reviewer's next request: grep matches in secret-path files are dropped, DevMap answers are filtered by the same secret-path rule, and every tool result passes `dcredact` and the credential scrubber before the shared egress redaction. The signed isolation probe now attributes every provider request to its reviewer's session and fails when a reviewer made none or more than its step bound, when a request was sent in another reviewer's session, when any history carries another reviewer's reply or was rewritten, or when a tool outside the read-only allowlist was offered. Security impact: no new host access. Repository text sent to the provider can now include grep matches and DevMap answers, under the same egress consent and redaction as the diff; no tool can write, and pull-request code is never executed by `manvi serve`. (#536)
  - Migration: Hosts that size `budget_envelope.max_spend_nano_usd` for one request per reviewer: allow about six times as much per reviewer, or expect a fitted (partly omitted) diff or `E_BUDGET_EXCEEDED`. `manvi serve` always wires DevMap, so its reviewers always have the DevMap tools and the six-step bound.
- [jarvis, cli, serve] Desktop observations carry a tagged `surface` (`os_window`, `dom_frame` or `script_context`), nodes carry a tagged `handle` instead of `native_path`, and `screenshot` is absent when nothing was captured. In Go, `computer.Observation.Window` is now `Surface`, `computer.Node.NativePath` is now `Handle`, and `Observation.Screenshot` is a pointer. Desktop windows still need a screenshot for every bracketed observation. A client accepts a broker from before the change, and the broker still sends `window` for older clients. (#991)
  - Migration: Replace `Window: w` in a `computer.Observation` with `Surface: computer.OSWindowSurface(w)`, and read a window back with `Surface.OSWindow()`.
  - Migration: Replace `NativePath: []uint32{0, 1}` in a `computer.Node` with `Handle: computer.OSPathHandle(0, 1)`, and read `Handle.Path` when `Handle.Kind` is `os_path`.
  - Migration: Check `Observation.Screenshot` for nil, and set it to a pointer.

### Migration

- [waylode, serve] DevCouncil pin advances through one-way workbench schema 15, 16, and 17 upgrades (cross-repository execution queue, two-way task links, CI attention rows, `items.readiness`), `dc-store` schema 11, and `devmap-store` schema 29 (extraction schema 102).
  - Migration: Upgrade every host sharing a workbench profile together; a profile upgraded to workbench schema 17 is refused by older builds with `schema_unsupported`.
  - Migration: Rebuild code-graph indexes after updating `devmap` so stored extraction payloads match extraction schema 102.
- [waylode, jarvis, cli, serve] DevCouncil pin advances to `1d82b1cf` and gusset to `4bf426ae`: workbench schema 18 (`dc-store` 11), `devmap` host contract 2 (status `source_freshness` is now a four-field object) checked by exact equality, and `dcverify` schema 2 (structured `binary_scan_degraded` entries; health replies no longer carry `capabilities`), both enforced fail-closed. The Rust crates move to `tree-sitter` 0.26 and add `tree-sitter-javascript` 0.23. `llm.local.tool_surface` (`full`, `dynamic`, `core_only`) now decides the local tool surface when set, ahead of the deprecated `llm.local.core_tools_only` / `llm.local.dynamic_tools`. The serve contract gains the optional, additive `unscanned_paths` field on PR-gate results from DevCouncil `prgate` (`contracts/serve.ops.schema.json`; protocol stays 1). `access`/`writers` code queries consult `status.capabilities` before probing `--help`, and fall back to a per-binary probe cache. (#407, #447)
  - Migration: Install `devmap`, `dcverify`, `dcstore` and `dcgrep` built from DevCouncil `1d82b1cf` or later together with this Manvi; an older `devmap` (host contract 1) or `dcverify` (schema 1) is refused rather than read.
  - Migration: Upgrade every host sharing a workbench profile together; a profile upgraded to workbench schema 18 is refused by older builds.
- [waylode, jarvis, cli, serve] DevCouncil pin advances from `1d82b1cf` to `cc203919b`: workbench schema 18 -> 19 (adds atomic store-native `agent.propose_item` and `agent.update_item` RPCs; `dc-store` stays 11), `devmap-store` `CURRENT_SCHEMA_VERSION` 34 -> 39 (`MIN_READER` stays 30, `HOST_CONTRACT_VERSION` stays 2), `devmap` MCP schema drops the legacy `root` alias in favor of required `repo_path`, `devmap.Client.Dead` / `ScanDevmap.Dead` returns `devmap.DeadResult`, and live contract tests cover all 12 `devcouncil_code_extended` kinds (`access`, `writers`, `clones`, etc.) with schema enum parity. (#455)
  - Migration: Cutover (workbench 18 -> 19): Stop all writers sharing a workbench profile before the first schema-19 write or explicit `work.store.upgrade`, install `devmap`, `dcverify`, `dcstore`, and `dcgrep` built from the pinned DevCouncil commit, and upgrade every host sharing the profile together. Older schema-18 builds refuse an upgraded schema-19 profile with `schema_unsupported`.
  - Migration: Rollback (workbench 19 -> 18): A binary-only downgrade cannot reopen a schema-19 profile. Before reopening writes, verify `<profile>.pre-schema-18.bak` was written by `dc-store`; to roll back, stop all writers, confirm `<profile>.pre-schema-18.bak` opens cleanly with the schema-18 `dcstore`, replace the profile with that backup (removing stale `-wal`/`-shm` sidecars), and reconcile any tasks, leases, or outbox deliveries acknowledged after cutover.
  - Migration: Update direct `devmap` MCP callers to pass `repo_path` instead of `root`, and update Go callers of `ScanDevmap.Dead` / `devmap.Client.Dead` to handle `devmap.DeadResult`.
  - Migration: Consumer pass: Reinstall `devmap`/`dcstore`, re-vendor Waylode, update the Jarvis pin, and run `check:schema-parity`.
- [waylode, serve] `manvi serve` host budget authority is now sticky for the life of the process: once started with `MANVI_HOST_BUDGET_RPC=1` or once any `hello` sends `budget_authority: true`, a host disconnect or a later `hello` with the field false or omitted no longer lowers it, so spend stays host-brokered and is refused (`ErrHostUnavailable` while detached, an error or timeout while attached) rather than run unbrokered. The `hello` result gains `budget_authority_enforced` (protocol 1, additive), the effective state after the hello; `budget_rpc` is capability only. The `budget.*` reverse operations and `E_BUDGET_EXHAUSTED` are published under `reverse_operations` in `contracts/serve.ops.schema.json`. A reattached controller on a reused server can again complete reverse RPCs. (#470)
  - Migration: Hosts: read `budget_authority_enforced` from the `hello` result. When it is true, answer the `budget.*` reverse RPCs even if this connection did not send `budget_authority: true`, or every metered spend on this process is refused.
  - Migration: To run a `manvi serve` process without host budget brokering after a host has claimed it, restart the process.
- [waylode, serve] `work.mavi.poll` now reads from a bounded per-session ring buffer (1024 events, 8 MiB) instead of an unbounded queue, and pages its answer (256 events by default, `max_events` up to 1024, 2 MiB per page). The request gains optional `after_seq` and `max_events`; the result gains optional `next_seq`, `has_more` and `dropped_events` (protocol 1, additive). A caller that omits `after_seq` keeps the old drain-style behaviour through a per-session read cursor. `ended` (and `exit_error`) are reported only on the page that delivers a finished session's last buffered event, so a caller that stops polling on `ended` still receives the whole backlog. Finished sessions no longer count toward the 32-session limit; they stay pollable for 10 minutes (at most 64 are kept). `ManagedRunner.Close` now waits for Mavi sessions to exit, and standalone `manvi serve --listen` registers the `work.budget.*` operations it already advertised. (#481)
  - Migration: Hosts that poll a session with more than 256 queued events: pass `after_seq` (start at 0, then the previous `next_seq`) and keep polling while `has_more` is true; a retried poll with the same `after_seq` returns the same page.
  - Migration: Treat a non-zero `dropped_events` as a gap: events older than the ring buffer were discarded before this poll read them.
- [serve] `work.review.pr` now injects the resolved review rubric body into reviewer prompts (reading repository rubrics from merge-base or requiring an explicit `sha256` digest, enforcing secret-path exclusion, and wrapping the body in untrusted-text delimiters), preserves `quote`, `persona`, `category`, and `confidence` on findings and inline comments, fails closed on empty or unrecognized finding severities and invalid categories/confidences, deduplicates cross-persona findings by normalized `(anchored, path, line_window, category)` while preserving evidence binding, reports wall-clock `duration_ms` and `persona_latencies_ms`, and includes `auto_fix` spend in `budget.review_nano_usd` (protocol 1, additive). (#530)
  - Migration: Hosts that pass a custom `rubric.path` not committed at the pull request merge base must also supply its 64-hex `rubric.sha256` digest; otherwise `work.review.pr` fails closed so a pull request cannot rewrite its own rubric.
  - Migration: Custom reviewer system prompts must emit a recognized `severity` (`blocker`, `major`, or `nit`) and, when present, a recognized `confidence` (`high`, `medium`, or `low`) and control-character-free `category`; invalid values now fail the reviewer run instead of defaulting to `major`.
  - Migration: Downstream consumers decoding `work.review.pr` results can ignore or adopt the new optional `quote`, `category`, `confidence`, `duration_ms`, and `persona_latencies_ms` fields.
- [waylode, serve] Managed native `manvi` sessions in `manvi serve` now run in an isolated worker process (`manvi _local-worker`, internal and undocumented) with its own process group, so memguard can register, warn and reap each session separately; child process groups are registered under the same job, and every memguard unregister names both the job and the group. Serve resolves its own executable once and starts that as the worker; with no resolvable absolute executable the run fails closed instead of searching PATH. The worker refuses a terminal on stdin. memguard sockets served by a user other than root or the current user are refused, and `host.resources.status` gains an optional `memguard` object (`socket`, `connected`, `peer`: pending | verified | unverified | refused, `peer_detail`) so a refused or unverified memguard peer is visible to the host instead of reading as no gate. (#492)
  - Migration: `MANVI_BIN` is no longer read: the native `manvi` provider always re-executes the running `manvi serve` binary. Remove it from host environments.
  - Migration: Hosts that parse `host.resources.status` may read the new optional `memguard` object; it is absent when serve has no memguard socket.
- [waylode, serve] `work.review.pr` integrates the full DevMap query suite (per-row caller confidence, direct callees, call-graph traces, uncalled symbols in touched files, and regression suspects), honest coverage-gap reporting across impact and context sections, deterministic budget shedding, opt-in deadline-bounded per-worktree index refresh (`refresh_devmap_index`), and DevMap preview verification (`devmap_preview:passed` / `devmap_preview:not_run` / failure verdicts) in auto-fix verification. All new wire fields on `PRReviewParams`, `PRDevMapImpact`, `PRDevMapContext`, and `PRDevMapContextPart` are additive within protocol 1. (#537)
  - Migration: Update DevMap binary and pinned DevCouncil Go module to a build carrying per-row BlastImpact.Confidence, Result[T].Index, Seed, and BuildSeedFrom.
  - Migration: Opt in to per-worktree DevMap index refresh explicitly by setting `refresh_devmap_index: true` on `work.review.pr` requests when writing into the reviewed checkout is permitted.
- [waylode, jarvis, serve] `work.review.pr` gains optional request fields `coverage_path` (a coverage profile passed to `dcverify` diff coverage), `required_checks` (at most 8 `{name, command, work_dir, timeout_sec}`, `timeout_sec` at most 300, `command` at most 64 arguments) and `run_affected_tests` (absent means false), and optional result fields `session_ids`, `lease_id`, `store_review_id`, `coverage` and `verification` (`checks[]` with `kind` coverage | affected_tests | required_check | tool and `status` passed | failed | not_run). A required check whose `command[0]` does not resolve to an executable outside the checkout, or whose argv is empty or too long, is refused with `E_BAD_REQUEST`. `manvi serve` never executes affected tests or required checks: there is no host opt-in on the serve path, so every requested one is reported `not_run`, and a `not_run` or `failed` check raises the verdict to `needs_review` or `changes_required`. The signed `dc.ReviewRecord` keeps `harness: "manvi-serve"`. Protocol stays 1; every schema change is additive. (#536)
  - Migration: Hosts that parse `work.review.pr` results may read the new optional `verification` and `coverage` objects and `session_ids`; they are absent from older servers.
  - Migration: Hosts that send `required_checks`: name each check's program by an absolute path, or a bare name on `manvi serve`'s PATH, outside the reviewed checkout, or the request is refused with `E_BAD_REQUEST`; expect each to come back `not_run` from `manvi serve`, which raises the verdict to `needs_review`.
  - Migration: Upgrade `manvi serve` before sending `coverage_path`, `required_checks` or `run_affected_tests`: an older server refuses unknown params.
- [waylode, jarvis, serve] `work.review.pr` now emits `dc.ReviewRecord` schema v2 via `dc.NewReviewRecord`, computing `prVerdict` before signing and mapping it fail-closed to `review_record.verdict` (`passed` only when `verdict.recommendation == "no_concerns_found"` and no open blocker exists in `review_record.findings`; `failed` otherwise). `contracts/serve.ops.schema.json` adds `review_record.verdict` and the v2 optional `ReviewFinding` fields (`category`, `confidence`, `persona`, `quote`). Protocol stays 1; every schema change is additive.
  - Migration: Hosts that inspect `PRReviewResult.review_record` may read `verdict` (`passed` or `failed`) and the optional v2 finding fields (`category`, `confidence`, `persona`, `quote`); older servers omit them.
  - Migration: Update `DevCouncil` consumers reading persisted `dc.ReviewRecord` rows to schema v2 (requiring `verdict`).
- [waylode, serve] `work.mavi.start` gains an optional `model` request field (`string`, omitted when empty) that pins the local model of a supervised `manvi` provider session; surrounding whitespace is trimmed and a blank value keeps the provider's own discovery. A trimmed `model` longer than 256 bytes, starting with `-`, or containing a control character is refused with `E_BAD_REQUEST`. The `claude`, `codex` and `agy` adapters cannot honour it, so a non-blank `model` for them is refused with `E_BAD_REQUEST`. Protocol stays 1; the schema change is strictly additive.
  - Migration: Hosts that pass `model` to `work.mavi.start` should upgrade `manvi serve` first: an older server ignores the unknown field and runs its default model.
  - Migration: Send `model` only with `provider: "manvi"`; other providers refuse it.
- [waylode, jarvis, serve] Org policy bundles applied via `policy.bundle.verify_and_apply` are now strictly session-scoped: `manvi serve` clears the in-memory active bundle on controller attach and detach (after draining in-flight requests from the departing controller) so reconnecting or taking-over hosts on `--listen` sockets do not silently inherit a prior controller's fail-closed rules. `hello` and `governance.status` also gain an optional additive `active_policy_bundle` summary object (`space_id`, `version`, `bundle_id`, `bundle_name`, `bundle_version`, `signer_device_id`, `sha256`, `allowed_commands_count`, `forbidden_changes_count`) omitted when no bundle is active. Protocol stays 1. Security impact: clearing the bundle on detach drops its `forbidden_changes` and `allowed_commands` rules until a host re-applies it, so a controller that attaches without applying a bundle is checked only by the server's own posture and hard rules. This does not widen what a controller can do: the bundle is applied by the controller itself with a public key it supplies, so it never bound a controller that chose not to send it; what changes is that one controller's bundle no longer silently binds the next.
  - Migration: Hosts that connect to a persistent `manvi serve --listen` socket must re-apply their org policy bundle via `policy.bundle.verify_and_apply` after every reconnect or `serve.takeover`; active bundles no longer persist across controller sessions.
  - Migration: Hosts must read `active_policy_bundle` in `hello` after every attach and `serve.takeover`, and re-apply their bundle with `policy.bundle.verify_and_apply` when it is absent; older protocol 1 servers omit the field.
- [waylode, serve] Added optional `serve.state` and `work.runs.managed.queue` operations to `contracts/serve.ops.schema.json` alongside additive structured Forge occupancy fields (`updated_at`, `slots_in_force`, `queue_depth`, `running`). (#1010)
  - Migration: No action is needed to keep working: existing `serve.status`, `host.resources.status`, and `work.runs.managed.continue` contracts are unchanged. Re-vendor `contracts/serve.ops.schema.json` when adopting `serve.state` or `work.runs.managed.queue`.
- [cli, serve] The DevCouncil pin moves to `fa5d6b728a7d`, which is `14a8fe710f90` with the current serve contract. Nothing else in DevCouncil changes. Its `devmap doctor --json` reports the same contract digest as `manvi serve` again.
  - Migration: Reinstall `devmap` from the pinned commit.
- [waylode, serve] The serve contract now declares `PRReviewResult.review_record.verdict` optional (`required: false`). The field comes from DevCouncil's `dc.ReviewRecord`, which gained an explicit verdict after protocol 1 froze that shape, and the regenerated contract had made it required, which breaks protocol 1's additive-only rule (a protocol 1 host may be talking to a server from before the field existed). Manvi still writes `verdict` on every review record; only the contract's requirement changes. Protocol stays 1.
  - Migration: Hosts that vendor contracts/serve.ops.schema.json (Waylode): re-vendor it and its CHECKSUMS line. Read `review_record.verdict` when present; do not refuse a review record that lacks it.
- [waylode, serve] The serve contract gains an optional `PRReviewResult.pr_gate.blast.completeness_envelope` object (`required: false`, nullable). It comes from DevCouncil's DevMap blast result, which carries a shared completeness envelope (`complete`, `stale`, `truncated`, `walk_incomplete`, `degraded_reasons`, `unattributed`, `schema_version`) since the DevCouncil pin moved to a123c9ee. Additive only; protocol stays 1.
  - Migration: Hosts that vendor contracts/serve.ops.schema.json (Waylode): re-vendor it and its CHECKSUMS line. Read `pr_gate.blast.completeness_envelope` when present, treat `complete: false` or a non-empty `degraded_reasons` as a partial blast radius, and do not refuse a blast result that lacks the envelope.
- [waylode, cli, serve] The serve contract adds optional Lappi-PR first-pass gating fields to `PRReviewParams` (`disable_lappi`, `lappi_shadow`, `lappi_timeout_ms`), `PRReviewResult` (`lappi_first_pass`), and `PRReviewAttestation` (`lappi_first_pass_status`, `lappi_first_pass_sha256`), and `manvi review` gains `--no-lappi`, `--lappi-shadow`, and `--lappi-timeout` flags. Additive only; protocol stays 1.
  - Migration: Hosts that vendor contracts/serve.ops.schema.json (Waylode): re-vendor it and its CHECKSUMS line. Read `lappi_first_pass` when present to inspect Lappi-PR triage decision, escalation status, latency, and shadow miss-rate telemetry.
- [waylode, jarvis, cli, serve] Manvi builds against DevCouncil bbea940c (was 64529217), bringing the shared fail-closed `dc/redact` middleware (`ResolveStrict` and `ScrubStructured`, DevCouncil #729) and routing PR review egress (`Comments`, `Summary`, `ReviewRecord`, `Verification`, and `AutoFix.PatchDiff`) through it. The serve contract also gains an optional `PRReviewResult.pr_gate.checks` array (`required: false`, nullable) from DevCouncil's `prgate.Report`. Additive only; protocol stays 1. The workbench schema (19) and dc-store schema (11) are unchanged at the new pin. (#706)
  - Migration: Hosts that vendor contracts/serve.ops.schema.json (Waylode): re-vendor it and its CHECKSUMS line. Read `pr_gate.checks` when present; do not refuse a PR gate report that lacks it.
- [waylode, serve] The serve contract gains an optional `HelloResult.contract_digest` string (`required: false`) carrying the lowercase hex SHA-256 of `contracts/serve.ops.schema.json` embedded at build time. Additive only; protocol stays 1.
  - Migration: Hosts that vendor contracts/serve.ops.schema.json (Waylode): re-vendor it, embed its SHA-256 at build time, fail closed when a sidecar advertises a mismatched `HelloResult.contract_digest`, and warn gracefully when an older manvi omits `contract_digest`.
- [waylode, serve] The serve contract `HelloResult` gains optional `contract_package_version` and `contract_manifest_digest` strings populated from the pinned `@bharathvbcr/shared-contracts` bundle at build time. Additive only; protocol stays 1.
  - Migration: Pin `@bharathvbcr/shared-contracts` at the same version and SHA-256 digest across DevCouncil, Manvi, and Waylode.
  - Migration: Hosts (Waylode) validate `contract_package_version` and `contract_manifest_digest` from `hello`, rejecting mismatched contract bundles while emitting a compatibility warning for legacy builds that omit both fields.
- [waylode, serve] Syncs the DevCouncil pin to acefac118b49 (with go 1.27.0 language floor and toolchain go1.27.5) and adopts DevCouncil's v2 DevMapCompletenessEnvelope contract in PR review. `completeness_envelope.walk_incomplete` changes from `bool` to nullable `string`, `parsePRBlastExtras` fails closed on JSON decode errors, and walk-incomplete reasons are surfaced (secret-path sanitized) in `coverage_gaps`.
  - Migration: Hosts that vendor contracts/serve.ops.schema.json (Waylode): re-vendor serve.ops.schema.json and CHECKSUMS, and accept nullable string values for `completeness_envelope.walk_incomplete` (v2 schema).
- [cli, serve] The `work.review.pr` request schema adds optional `lappi_mode` (`off`, `shadow`, `enforce`, `local-only`) for the extracted policy-driven `PRTriageRouter`. Additive only; legacy `disable_lappi` and `lappi_shadow` fields remain supported.
  - Migration: Callers may pass `lappi_mode` (`off`, `shadow`, `enforce`, or `local-only`) on `work.review.pr` or `--lappi-mode` on `manvi review` (and `lappi-mode` on `action.yml`).
  - Migration: Existing callers using `disable_lappi` / `--no-lappi` or `lappi_shadow` / `--lappi-shadow` continue working without changes unless combined with a conflicting `lappi_mode`.
- [waylode, serve] The serve `Error` object gains optional `reason` (string) and `retry_after_ms` (integer) fields (`required: false`, `omitempty`), and local budget, closed-runner, capacity-cap, and paused-queue refusals now return canonical wire codes (`E_BUDGET_REFUSED`, `E_CLOSED`, `E_BUSY`) instead of `E_DEPENDENCY` or `E_BAD_REQUEST`. Additive only; protocol stays 1.
  - Migration: Hosts that branch on wire error codes: handle `E_BUDGET_REFUSED` (non-retryable) on `work.runs.managed.prepare`, `E_CLOSED` (non-retryable, `reason: "runner_closed"`) on closed managed/assist/scan runners, `E_BUSY` (`retryable: true`, `reason: "session_cap_reached"` / `"mavi_cap_reached"`, with `retry_after_ms`) on session caps, and `E_BUSY` (`retryable: false`, `reason: "queue_paused"`) on paused continuation queues.
  - Migration: Hosts that vendor `contracts/serve.ops.schema.json`: re-vendor the updated schema and checksum.
- [waylode, serve] Add structured `cause` field (`pressure`, `sensor_unavailable`, `mixed`) to `hosttelemetry.Observation`, `HostResourceStatusResult`, and `HostResourceDirectivesResult`, unify memguard/Forge admission formatting with sanitized cache errors, and add `pressure_held`, `hold_reason`, and `hold_deadline` with a bounded hold budget to `ManagedContinueResult`.
  - Migration: All new JSON fields (`cause`, `pressure_held`, `hold_reason`, `hold_deadline`) are additive and optional (`omitempty`); older clients ignoring unknown fields remain compatible.
  - Migration: Update any client parsing memguard E_BUSY refusal strings to expect `warning`/`critical` labels without raw `level=%d` and operation-specific wording for launches, continuations, and Mavi sessions.
- [waylode, jarvis, cli, serve] Manvi builds against DevCouncil 51ca5a0c (was 8c321804). It brings DevCouncil #880: the dc-store schema moves from 11 to 12 and the workbench schema from 19 to 20 for task symbol scopes (`planned_symbols`, `agent_appended_symbols`), and `manvi doctor` now expects a `dcstore` reporting 12 / 20. The DevMap store schema (45) is unchanged.
  - Migration: Upgrade every `dcstore` binary that shares a workbench profile with Manvi to the DevCouncil 51ca5a0c build; a `dcstore` reporting dc-store 11 / workbench 19 now fails `manvi doctor`, and a Manvi built before this pin refuses an upgraded profile.
- [waylode, cli, serve] Waylode can land branches, create worktrees, stash, undo and restore checkpoints again with Manvi installed. `policy.check.command` takes an optional `host_argv`: the exact words of a command the host built and runs itself, judged against a closed list. Path rules and allowlists still apply to it, and no agent route can send it. Separately, `git rm`, `checkout`, `restore`, `clean` and `mv` are now refused when a wildcard is aimed at a protected or credential path (`git rm -f -- '.e*'`), or when a broad pattern or a directory reaches one.
  - Migration: The serve contract digest changes, so upgrade Waylode and Manvi together: a mismatched pair refuses to start and says which side to upgrade.
  - Migration: Name the files where a wildcard is refused.
- [waylode, serve] The serve contract gains five optional operations, `session.schedule.create`, `session.schedule.list`, `session.schedule.cancel`, `session.approvals.list` and `session.approvals.decide`, and `serve.status` gains the optional `scheduled_sessions` and `pending_approvals` lists. Every change is an addition. The contract digest changes, and the shared-contracts package is now 1.2.0. (#912)
  - Migration: Hosts that keep a copy of the serve contract, or compare its digest: take shared-contracts 1.2.0 from the same Manvi version.
  - Migration: Hosts that do not schedule sessions need no other change: treat the new operations as optional, and ignore the new `serve.status` lists when they are absent.
- [waylode, jarvis, cli, serve] The DevCouncil pin moves to a build with DevMap extraction schema 148 and resolution epoch 43. `manvi doctor` reports an older `devmap` as incompatible. A merge queue edge in `manvi serve` can now carry `cycle_break_edge`.
  - Migration: Reinstall `devmap` and the other DevCouncil tools from the pinned commit, then rebuild each repository index with `devmap build --manifest`.
- [cli, serve] `manvi-review-worker` now redeems the `checkout_lease_token` on a review job instead of ignoring it. A job that carries one fails when `MANVI_REPO_CACHE_URL` or `MANVI_REPO_CACHE_WORKER_SECRET` is not set; it does not fall back to a clone. Jobs without a token are unchanged.
  - Migration: If the DevCouncil app that sends your review jobs has a repo cache configured, set `MANVI_REPO_CACHE_URL` and `MANVI_REPO_CACHE_WORKER_SECRET` on every review worker before upgrading it.
- [waylode, jarvis, cli, serve] The DevCouncil pin moves to a build with DevMap store schema 48, extraction schema 159 and resolution epoch 50. `manvi doctor` reports an older `devmap` as incompatible.
  - Migration: Reinstall `devmap` and the other DevCouncil tools from the pinned commit, then rebuild each repository index with `devmap build --manifest`.
- [waylode, serve] The serve contract gains optional `review_kind` on the `work.review.pr` result and its attestation, optional `source` on an inline comment, the omission reason `generated`, an optional `verify_findings` parameter and an optional `finding_verification` result, an optional `prior_review` parameter and an optional `review_chain` result, and optional `prior_record_signature`, `chain_depth` and `carried_findings` on the attestation. Every change is an addition. The contract digest changes; the shared-contracts package stays at the unreleased 1.2.0.
  - Migration: Hosts that keep a copy of the serve contract, or compare its digest: take shared-contracts from the same Manvi version.
  - Migration: Hosts that check `files_omitted` reasons against a fixed list: accept `generated`, and treat the file as not read.
  - Migration: Hosts that verify the attestation in their own code: include `review_kind`, `prior_record_signature`, `chain_depth` and `carried_findings` in the signed bytes when they are present.
  - Migration: Hosts that treat every attestation with `incremental_from_sha` as partial: one that also has `chain_depth` rests on the signed review of that commit. Treating it as partial stays safe.
  - Migration: Hosts that send `prior_review`: send the three parts as the earlier result gave them, from the same Manvi version. A member this version does not know is a bad request, as for any other parameter.
- [cli, serve] Include signed build, endpoint, and model provenance (`manvi_version`, `manvi_commit`, `provider_name`, `endpoint_class`, `resolved_endpoint`, `models_used`) in `work.review.pr` (`PRReviewResult`, `PRReviewProviderInfo`, and `PRReviewAttestation`).
  - Migration: No breaking wire change: all new provenance fields are additive with `omitempty` so older verifiers continue to parse and verify legacy attestations.
  - Migration: Benchmark harnesses and release reviewers should read provenance from `PRReviewAttestation` and verify the Ed25519 signature before trusting build, endpoint, or model metadata.
- [waylode, serve] Added `work.mavi.set_model` (`MaviSetModelParams`, `MaviSetModelResult`) to switch the local model of a running `"manvi"` Mavi session between turns. Other providers, invalid model names and a session with a turn in flight are refused. (#941)
  - Migration: No action is needed to keep working. Regenerate types from `contracts/serve.ops.schema.json` to call the new op.
- [waylode, cli, serve] Pull request reviews can carry a `suggested_patch` on an inline comment and a per-file `walkthrough`, auto-fix can address several findings in one patch, and `work.review.learnings.append` adds a dismissed-finding rule to `.devcouncil/review_learnings.yaml` without rewriting what a person wrote there. (#944)
  - Migration: No action is needed to keep working: the new result fields are optional. Regenerate types from `contracts/serve.ops.schema.json` to show them or to call the new op.
- [waylode, cli, serve] `manvi serve` accepts a signed, single-use human approval ticket for one `gh pr` write: `policy.check.command` takes an optional `approval_ticket`, checked against the Ed25519 keys given with `--approval-public-key`. Used tickets are recorded in `--approval-nonce-ledger`. Without a ticket, or with a replayed, expired, mismatched or unknown one, the write stays refused. (#946)
  - Migration: No action is needed to keep working. To use tickets, start `manvi serve` with `--approval-public-key` and either an absolute `--approval-nonce-ledger` path or an absolute `MANVI_STATE_DIR`; it refuses to start with a trusted key and nowhere to record used tickets.
  - Migration: For `gh pr` writes other than a merge, send the pull request's current head commit as `pr_head_oid`, a full SHA, on `policy.check.command`: a head that differs from the signed one is refused. Without it the signed head is not compared, the allow says so, and the host must compare it before running the command.
- [waylode, jarvis, cli, serve] The DevCouncil pin moves to `14a8fe710f90`: a DevMap store now refuses readers older than schema 48, and DevMap resolution is at epoch 51. The command gate asks for approval of `gh pr ready` as it does for `gh pr merge`. While a worktree record of the repository cannot be read, a helper program is taken only from a place the user cannot change. Its `devmap` no longer keeps wrong call edges, or loses right ones, after some small edits, and no longer links a Go import of an outside package to a folder of the same name.
  - Migration: Reinstall `devmap` and the other DevCouncil tools from the pinned commit, then rebuild each repository index with `devmap build --manifest`.
  - Migration: If helper programs are refused because the repository's worktrees could not be read, restore the record or run `git worktree repair`.
- [waylode, serve] `work.review.pr` results gain two optional fields, `budget.cache_read_tokens` and `budget.cache_write_tokens`. Both are absent when zero.
  - Migration: No action is needed to keep working: a host that ignores unknown fields reads the result as before. Regenerate types from `contracts/serve.ops.schema.json` to show prompt cache use.
- [waylode, cli, serve] `SessionApproval` in `session.approvals.list` and `serve.status` gains optional `choices` and `multi_select` fields so parked scheduled questions preserve their options and multi-select flag across daemon parking and TUI sync. Standard Allow/Deny approvals omit both fields; the serve contract digest updates.
  - Migration: Hosts that mirror `contracts/serve.ops.schema.json` or verify its digest: update to the matching `serve.ops.schema.json` and `manifest.json` from this Manvi revision.
  - Migration: Hosts that do not surface parked questions need no other change: treat `choices` and `multi_select` as optional fields on `SessionApproval`.

### Added

- [waylode, vani, serve] Added non-retryable `E_PROVIDER_AUTH` serve error code for rejected provider credentials (such as Anthropic HTTP 401), background caller-class rate and daily token budgets on `work.assist.complete`, optional `harness.resolve` op, and additive `armed_follows` and `blocked_checkouts` summaries on `serve.status` within protocol version 1 (`contracts/serve.ops.schema.json`).
- [waylode, cli, serve] Added provider-adaptive tool profiles (`harness.tool_profile`: `minimal`, `standard`, `full`, plus `harness.tool_idle_turns`) with KV-cache-stable `ActiveSchemas()` ordering, `tool/activated` and `tool/deactivated` session log replay, and strict `additionalProperties: false` JSON Schema validation for native tool inputs in `tools.Registry`.
- [cli] Added live terminal tab titles (`MANVI_TERM_TITLE`), OSC 9;4 progress indicators (`MANVI_TERM_PROGRESS`), animated TUI mark, bounded unified diff previews on file-tool approval cards (`write_file`, `patch_file`, `delete_file`), and compact/one-row approval strips for short panes. (#386)
- [waylode, jarvis, vani, cli, serve] Added machine-readable contract manifest `contracts/upgrade-surface.json` (verified against live budget `SchemaVersion`, CLI exit codes, and serve error codes), schema-validated `changelog.d/` fragments (`contracts/changelog-fragment.schema.json`), deterministic renderer `scripts/render-changelog.mjs`, and parity plus contract-diff gating in `scripts/check-release.mjs`.
- [waylode, serve] Added a fail-closed `llm.Provider` egress redaction middleware (`manvi/llm/redact`) that deep-clones `llm.Request` and scrubs `System`, `llm.TextBlock`, and nested `llm.ToolResultBlock` payloads through both Manvi's `credentials.Scrubber` and DevCouncil's `dc/redact.Scrubber` before calling `Inner.Stream`, forwarding optional provider interfaces (`llm.ReasoningReplayer`, `budget.MaxTokensReporter`, `budget.SearchBounder`, `budget.UnbilledRejector`, `budget.Pricer`, `budget.CostReporter`, `transport.AttemptGatedProvider`). (#429)
- [waylode, jarvis, vani, cli, serve] Multi-minor LTS release train (`N` and `N-1`) on protected `release/vX.Y` branches with backport labeling and CI on `release/v*`; a repository-wide one-minor deprecation policy for CLI flags, environment variables, `manvi serve` protocols and Go exports (fail-closed safety tombstones such as GAP-19 excepted); consumer regression fields, `regression`/`consumer-blocker`/`backport/vX.Y` labels and stale exemptions; rollbacks that require a reason, mark `[YANKED]` in the release and `CHANGELOG.md`, pin a notice issue and dispatch `manvi_release_rollback`; `manvi_release_published` `repository_dispatch` notifications to registered consumers via `scripts/release-notify-consumers.sh`; and `Affected Tags` / `Fixed In` columns in `docs/HARDENING_LEDGER.md` enforced by `scripts/check-hardening-ledger.mjs` in the `verify.sh` checks leg. (#444)
- [cli] Releases build, sign/notarize (macOS), SBOM (CycloneDX 1.5), checksum and publish `manvi-desktop` for all five platforms beside the `manvi` CLI; `PROVENANCE.json` records the Go compiler version from `manvi/go.mod` alongside Rust and Node, and `release.yml` is checked against `scripts/tool-versions.env`. (#447)
- [cli] `scripts/sync-devcouncil-pin.mjs` and the `Sync DevCouncil Pin` workflow read a published DevCouncil release's `release-compat.json`, validate its schema metadata and SHA-256 digests, move the DevCouncil pin in `scripts/module-pins.txt`, `manvi/go.mod`/`go.sum` and `DEVCOUNCIL_RELEASE_TAG` in `scripts/install.sh`, and open a reviewable pull request. `scripts/install.sh` no longer suggests unpinned `cargo install --git` against `main`; it pins to the release tag or the exact commit in `scripts/module-pins.txt`. (#439)
- [cli] Standard-library Go documentation generator `manvi/cmd/docgen` (`--check` / `--fix`) renders deterministic direct-dependency and Gusset linking blocks from `manvi/go.mod`, `verify.sh` and Go policy metadata into `README.md`, `CONTRIBUTING.md`, `docs/ARCHITECTURE.md` and `docs/04-visual-architecture-guide.html`; `docs/TRADE_OFFS.md`, `docs/PHILOSOPHY.md` and `docs/COMPONENTS_AND_HARNESS.md` now describe Go `fnmatch` as the only production policy matcher; `verify.sh` runs `docgen` in the `checks` leg (with `--fix` support), and `TestDocsContainNoStaleGussetPolicyClaims` in `manvi/internal/contract` guards free-form prose against retired Gusset policy claims. (#452)
- [cli] Structured CLI command registry and deterministic `go generate` documentation for `docs/CLI_AND_CONFIGURATION.md` (`manvi/internal/clidocs` and `manvi/cmd/clidocgen`): `manvi --help` usage, subcommand dispatch, `preparesRepository()`, Manvi-owned flag definitions and the user-config allowlist now come from one table, and five marked sections of `docs/CLI_AND_CONFIGURATION.md` (CLI Command Reference, Headless Exit Codes, Flag Catalog, User-level Configuration Allowlist, Repository Auto-preparation) are generated from it with freshness and determinism contract tests. `llm.local.tool_surface` precedence over the deprecated `llm.local.core_tools_only` / `llm.local.dynamic_tools` booleans, and their fallback when it is unset, are tested; `docs/LOCAL_LLMS.md`, `README.md`, `docs/ARCHITECTURE.md` and `docs/COMPARISON.md` drift is fixed. (#453)
- [cli, serve] Forge offload gains two settings. `MANVI_FORGE_OFFLOAD_SSH_AGENT=1`, a second opt-in beside `MANVI_FORGE_OFFLOAD=1`, forwards a validated `SSH_AUTH_SOCK` (absolute, outside the repository, a Unix socket owned by the current user) to forge-route only; with `MANVI_FORGE_OFFLOAD=1` alone the forge-route environment is unchanged. `MANVI_FORGE_OFFLOAD_TIMEOUT` sets the deadline for offloaded commands only (default 45m, capped at 4h); a set value that is not a positive duration makes the offloaded command fail with an error instead of falling back. Commands run locally keep the 5-minute limit. (#473)
- [waylode, jarvis, cli, serve] MCP server declarations can opt into containment with a `sandbox` block (`posture` contained or container, `egress`, `writable_roots`, `image`, `runtime`, `limits`); without one a server launches exactly as before, for every origin. A workspace declaration may not set `egress.inject_credential_origins`, `allow_devcontainer`, `break_glass_devcontainer`, or a writable root outside the repository. Container posture requires an explicit image, digest-pinned or already present locally; no default image is pulled. New `manvi sandbox [FLAGS] -- CMD` wraps any command or stdio MCP server in the same containment. The authorization refusal now prints the requested sandbox. (#496)
- [cli] Open gaps now live in the schema-validated `docs/gaps.yaml`, rendered deterministically to `docs/gaps.md` by `scripts/render-gaps.mjs` and checked offline by `./verify.sh` (a stale `last_verified` is a warning, never a failure). The frozen `docs/KNOWN_GAPS.md` moved to `docs/archive/KNOWN_GAPS.md` with an archive banner; its still-open items became MANVI-GAP-008 and MANVI-GAP-009. A scheduled `gaps-sync` workflow reports drift between the registry and linked GitHub issues read-only; posting reminder comments is a separate manual `workflow_dispatch` job (`post_comments`, default false) that only comments, deduplicated, at most 10 per run. (#498)
- [cli] `manvibench` records every pooling key `bench/mh/pool.py` compares (all 17 `PROTOCOL_KEYS`, with `env_client_node` as provenance only), pins a per-repeat seed (`--seed` base, repeat r uses seed + r) recorded in `seed_base` and each episode's `seed`, accepts `--temperature`, `--top-p`, `--num-ctx`, `--num-predict`, `--think` and `--base-url`, and meters sub-agent invocations, steps, tokens and cost into `SubAgents` telemetry. The sampling and seed flags apply only to `--provider local` and are refused for any other provider rather than recorded unapplied; `--base-url` is accepted for local, xai and gemini only. Local-adapter settings are now read by one implementation (`harnessrun.DefaultLocalConfig`) shared by `manvi` and `manvibench`. (#486)
- [cli] Terminal-Bench external-suite integration for the bench research tree: `bench/external/manvi_tb_agent.py` (agent adapter for an operator-installed `terminal-bench==0.2.18`, nothing added to repository dependencies) runs `manvi run --json` and routes it through `MANVI_LLM_PROVIDER_DEFAULT`, `MANVI_LLM_LOCAL_BASE_URL`, `MANVI_LLM_LOCAL_MODEL` and `MANVI_MODEL`; `bench/import_external.py` imports Terminal-Bench results with suite/split/model/harness provenance and refuses mixed splits and local-task collisions; `bench/compare.py --reference-config` (default `full`) pairs deltas against any reference config, with `external_suite`, `external_suite_version` and `external_split_id` added to the pooling protocol keys. The offline `tb-smoke-v1` run uses a scripted mock `manvi` CLI unless `--manvi-bin` is given; its resolved count is a plumbing check, not a score. (#482)
- [cli] `bench/compare.py --baseline` gains multi-metric regression thresholds (`--max-prompt-tokens-increase`, `--max-output-tokens-increase`, `--max-wall-s-increase` with `--max-wall-s-abs`, `--max-tool-errors-increase`) recorded per cell under `cell_metrics`, failing closed when an enabled metric is missing from the baseline. `manvibench --provider replay --replay-dir DIR` runs episodes from committed per-task replay fixtures with no network or credential, and `./verify.sh --leg bench` runs a 4-task x 2-repeat offline replay sweep gated against `bench/ci/replay-baseline.json`. No live-provider CI gate is wired. (#488)
- [waylode, cli, serve] Added opt-in Mac host build-slot lease broker integration for `devcouncil_exec_command` and verification commands via `MANVI_LEASE_SOCK`, `FORGE_MAC_LEASE_SOCK`, and `MANVI_LEASE_PRIORITY`. Leases are acquired outside OS containment (`BuildSeatbeltProfile` and `WrapWithBwrapExec` remain strictly closed) over a validated Unix socket (absolute, outside repository root, owned by current UID or root, verified by kernel peer UID) with 64 KiB reply bounds and a capped 10-minute acquire wait. When a lease is acquired, legacy `WAYLODE_LEASE_BIN`/`GITPULSE_LEASE_BIN` shims are stripped from child `PATH`; when the broker is absent (`ENOENT`/`ECONNREFUSED`), Manvi fails open with a `Degraded` note and falls back to the legacy shim, while refusals, timeouts, malformed replies, and protocol version mismatches return a retryable error without running the command. (#491)
- [cli, serve] `devcouncil_code`, `devcouncil_code_extended` and the navigation tools (`devcouncil_graph_context` and the other file-context answers) now carry a `completeness` object on any partial answer: `reasons` lists the canonical codes (`truncated`, `walk_incomplete`, `unrecorded_sites`, `stale_index`, `index_degraded`, `source_withheld`) and `index_degraded_reason` repeats the index's own degraded reason. A stale index, a degraded index, a `coverage_gap` and a non-zero `unrecorded_sites` anywhere in the answer now set `answer_is_partial`; before, only read-gate withholding did. Complete answers omit `completeness`, `answer_is_partial`, `degraded` and `stale` as before. (#528)
- [cli, serve] When a tool's JSON object answer is larger than the turn's output budget, the cap now trims whole items from its largest arrays (or the tail of its largest strings) instead of cutting the text mid-JSON, and adds `output_truncated: true`, `output_omitted_items`, `output_omitted_bytes` and, for `devcouncil_read_file`, `devcouncil_grep`, `devcouncil_find_files` and `devcouncil_list_dir`, an `output_truncation_hint` naming how to narrow the call. Completeness and metadata fields (`truncated`, `withheld`, `skipped`, `degraded`, `answer_is_partial`, `completeness`, `walk_incomplete`, `coverage_gap`, `unrecorded_sites` and the like) are never trimmed. Answers that are not JSON objects, or whose metadata alone does not fit, are capped head-and-tail as before. (#521)
- [waylode, jarvis, cli, serve] MCP servers can now ask for workspace roots: Manvi declares the `roots` capability (with `listChanged`) and answers `roots/list` with exactly one `file://` root, the session's repository root; a manager with no repository answers an empty list, and a root outside the repository is never listed (a request to set one is refused). Security impact: this is new disclosure, since every MCP server the session starts, including user-level ones that run outside the repository, can learn the repository's absolute path; it does not widen file access, which stays governed by each server's own launch and sandbox settings. `mcp_list_tools` takes `tool_name` (one tool with its full schema) and `cursor`, and pages instead of dropping tools past its byte budget (`total`, `next_cursor`); `mcp_list_resources` takes `cursor`; `mcp_read_resource` takes `offset` and `limit`, continues large text with `next_offset`, and reports a binary blob by its size instead of inlining it. (#532)
- [cli] `scripts/check-footprint-perf.sh` gates the stripped manvi binary size, cold startup (min of 5 `manvi version` runs), peak RSS and the allocs/op of 16 Go hot-path benchmarks against `scripts/footprint-budgets.env`, as a step of the verify.sh checks leg, and `scripts/release-build.sh` runs it on each release binary. A ceiling exists only for a platform where it was measured, with the value and date recorded beside it; today that is darwin/arm64 (measured 2026-12-15). Every other platform and every release binary reports `NOT COVERED` (exit 3, a named verify.sh gap) rather than a pass, until a measurement supplies a ceiling. (#510)
- [cli] `manvi doctor` now runs a bounded live probe of the OS containment launcher (`sandbox-exec` on macOS, `bwrap` on Linux) instead of only checking that the file is executable, and reports each companion tool (verifier, searcher, store, devmap) through one fail-closed probe framework with ready, DEGRADED and UNAVAILABLE verdicts. A dangling symbolic link above a probed path is refused rather than skipped. The probe child runs with a fixed minimal environment. (#500)
- [cli] manvibench writes raw per-episode NDJSON transcripts only with --transcripts: every line passes the episode's credential scrubber (an unarmed scrubber refuses the write), files are 0600 in a 0700 self-ignoring transcripts/ directory. bench/compare.py and bench/batching/run_batching.py share one optional ergonomics hook (bench/mh/ergonomics.py) whose CLI run is bounded by --ergonomics-timeout and fails on a timeout, non-zero exit or empty report. (#522)
- [cli] manvibench runs head-to-head cells across harness drivers named in --harnesses (manvi in-process, manvi-cli, claude and codex through codingagent, aider and pi as non-interactive CLIs); a CLI found on PATH is never added. Each external binary is resolved to an absolute path and must answer --version, or it is recorded as unavailable and left out of the compared arms in summary.json and report.md; the version is stamped as protocol.harness_version. opencode is always unavailable until its CLI flags are documented. aider and pi apply no OS containment, so a run naming them is refused without --allow-uncontained. Pinned repository tasks load only from --manifest, clone only with --allow-network-clone, need a full commit SHA that the checkout is verified against, and grade with their own verify_command only under --allow-uncontained. Rounds interleave per (task, rep) with --schedule=rotate|shuffle and --schedule-seed, and per-harness and per-task min-of-N wall time and spread are reported. (#513)
- [cli] manvibench and bench/run.py serve local cells from vLLM and LM Studio as well as Ollama (--runtime auto|ollama|vllm|lm-studio). A local server whose base URL is not loopback (127.0.0.0/8, ::1, localhost) is refused before it is contacted unless --allow-remote-base-url is given, because the residency and sole-tenant checks describe this machine. The resolved runtime, base URL and its class (local_base_url_class: loopback or remote) are stamped in the protocol block, so cells from different runtimes or hosts never pool. (#526)
- [cli] manvibench runs DevMap lift arms for the in-process manvi harness: --devmap-mode=off|on with --devmap-bin and a required --devmap-sha256 check, sandbox DevMap indexing for the on arm, control-arm isolation (workspace DevMap state stripped, host devmap binaries denied) for the off arm, and devmap_invocations / devmap_exercised telemetry. --devmap-mode=on with any other harness is refused. Task metadata gains language and regression_commands, which mh.bench verify runs after the hidden test; bench/tasks-devmap/ holds two in-tree Go and Python fixtures. bench/compare.py reports paired bootstrapped wall_s, token, cost and pass-rate ratios with an identical-repeat noise-floor gate (--fail-on-noise-floor). Replay-provider pipeline fixtures live under bench/testdata/devmap-agent-lift-pipeline/; they are not a study result. (#524)
- [cli] manvibench can arm the production end-of-turn verification sensor on the in-process manvi harness (--end-of-turn-check, --dcverify-gate with --dcverify-bin or MANVI_VERIFY_BINARY, --post-turn-max-bounces); --dcverify-gate fails at startup when the binary does not answer its health probe, and either flag with any other harness is refused. The sensor now lives in internal/harnessrun and cmd/manvi wraps it. Verification reports record per-gate finding counts (gate_findings) and episodes carry them in their loop telemetry. bench/tasks_verify_gate/ adds five Go, Python and Rust tasks. docs/research/verification-gate-lift.md reports a scripted-replay instrument check only; it measures no lift. (#531)
- [waylode, serve] `work.review.pr` accepts optional `acceptance_criterion_id`, `criterion_sha256` and `subject_hash`, so a review can discharge a DevCouncil acceptance criterion (`llm_review`) instead of always recording the fixed `pr-multi-persona-review` criterion and a head-commit subject. The criterion id and its digest are accepted only together. A caller-named `subject_hash` is never signed unchecked: the checkout must be at `head_sha` with no tracked edit, and DevCouncil's `verify.WorkingTreeSubject` for it must equal the value sent, or the review is refused with `E_BAD_REQUEST` before any provider call (also when the subject cannot be computed, for example in a sparse checkout). The signed attestation gains `acceptance_criterion_id`, `criterion_sha256` and `subject_hash` beside `head_sha`, and `ok` stays false whenever the isolation probe did not pass. Omitting all three fields keeps the previous record exactly. Protocol stays 1; the schema change is additive. Security impact: no access is widened; the change narrows what a caller can get signed. DevCouncil #546 retires the DevCouncil-side shim that this replaces. (#514)
- [waylode, serve] `work.review.pr` asks each reviewer for its reply under a strict JSON Schema (`llm.ResponseFormat`, sent as OpenAI-compatible `response_format` by `manvi/llm/openaicompat`; adapters without structured output ignore it), sizes reviews against every model's declared context window with a safety margin, and gives a reviewer whose reply ends normally but is not valid JSON one bounded repair request. The repair request carries only a fixed header and that reviewer's own reply (no repository text, no other reviewer's reply), passes the same egress redaction as the review request, and is reserved and settled inside the same budget envelope. The isolation probe now judges each reviewer on its own: at most one review request and one repair request per reviewer, the repair matching that shape exactly, so one reviewer making three calls fails it even when the total is within twice the reviewer count. When a local server rejects `response_format` (HTTP 400/422) and the request is sent again without it, `llm.Response.Decoding.response_format_dropped` is set and the review lists a `response_format_dropped` item per affected reviewer in the result's new `degraded` list, which is also signed in the attestation. Protocol stays 1; the schema change is additive. Security impact: no access is widened; the repair request is one more provider call per reviewer at most, under the same consent, redaction and spend ceiling. (#518)
- [waylode, serve] `work.review.pr` accepts `sarif_inputs` (at most 8 absolute paths to regular, non-symlink SARIF 2.1.0 files that resolve outside `checkout_path`; anything else is refused with `E_BAD_REQUEST` before the review starts) and merges their results into the deterministic gate as `external_sast` findings with a fixed message, secret-shaped paths withheld; a file that changes between its check and its read, or is malformed, oversize or another SARIF version, fails the gate closed (`outcome: error`). It also reads repository review learnings from `.devcouncil/review_learnings.yaml` **as committed at the merge base** (a regular blob of at most 64 KiB; never the pull request's own working tree, so a pull request cannot add or edit a learning to quiet its own review) and shows the in-scope ones to reviewers as untrusted advisory text; learnings that name `security_risk`, `runner_hijack` or `lean_tcb` are dropped, and no learning can remove a gate finding, lower a reviewer's severity or change the verdict. The file is JSON or a strict documented YAML subset (see `parsePRLearnings`); anything outside it is refused. A learnings file that cannot be read or parsed is reported as a `learnings_unreadable` item in the result's `degraded` list, signed in the attestation, instead of being skipped in silence. The attestation (one payload shared with the egress-consent and acceptance-criterion fields) carries `learnings_path` and `learnings_sha256`. Protocol stays 1; schema changes are additive. Security impact: no access is widened. SARIF files are read only from outside the checkout, by explicit caller-named path; learnings come from a commit the pull request did not write; neither reaches the provider except through the same egress redaction and consent as the rest of the review. (#502)
- [cli] Experiment, default-off: `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1` turns on constrained tool decoding for `llama.cpp` in text-prompt tool mode only. The offered tools are compiled into a CRANE-style GBNF `grammar` that leaves `<think>` reasoning free and holds `<tool_call>` blocks to the offered names and argument schemas; a `<` in free text can never begin an unchecked tag. The grammar is sent only when tools are rendered into the prompt, because `llama-server` refuses a grammar alongside a `tools` array. vLLM is refused: its request is sent as before, because the `guided_json` arm needs a `structured_outputs` port, a plain-answer branch and a live test first. Any switched-on request that goes out unconstrained (native tools, vLLM, Ollama, LM Studio, unidentified runtime, tool schemas that cannot be compiled) says why once per adapter in the new optional `Decoding.constrained_tools_skipped`, recorded in the `decoding_compensated` session event and shown as a degraded notice. Unset, requests are unchanged. (#519)
- [cli] New `manvi review --base SHA [--head SHA]` runs the same PR review engine as `manvi serve`'s `work.review.pr` over a local commit range and prints the verdict (or the full result with `--json`). It exits `0` on `no_concerns_found`, `10` on `changes_required`, `11` on `needs_review` (including unrun checks) and `1` on an invocation, consent or runtime error. `--base` and `--head` are resolved through serve's hardened git (no hooks, no fsmonitor, the ref behind `--end-of-options`); `--checkout` is resolved through its symlinks. `--allow-egress CLASS` (or `MANVI_PR_REVIEW_ALLOW_EGRESS=CLASS`, the flag winning) names the endpoint class the redacted review may be sent to, `aws_bedrock` or `anthropic_api`, and is sent as `egress_consent` with that class: the review is refused unless it is exactly the class the configured provider uses. A bare `1`/`true` or a provider's own name is refused; a `loopback` provider needs no consent. `--affected-tests` and `--required-check NAME=CMD` are the only ways the CLI executes repository code, and only inside OS containment with network denied. Reviewer session logs are kept under the user state directory, never in the reviewed checkout. Security impact: the command sends repository text to a third-party provider only under explicit, class-exact consent, and executes pull-request code only when asked to; with neither flag it reads the checkout and runs no repository code. It does not widen what `manvi serve` allows. (#536)
- [waylode, cli, serve] Added structured cached Forge occupancy fields (`slots_in_force`, `queue_depth`, `running` with redacted CI-versus-offload attribution and `updated_at`), a read-only `serve.state` RPC consolidating host resources, Forge occupancy, managed run queue summaries, scheduled approvals, and bounded live interactive prompts, a dedicated `work.runs.managed.queue` RPC supporting per-item `edit`, `delete`, exact-set `reorder`, and `clear`, and a read-only `devcouncil_runtime_state` core tool that answers from memguard's host state file and `forge-route`'s status cache in a CLI session. Existing `serve.status`, `host.resources.status`, and `work.runs.managed.continue` contracts remain unchanged. (#1010)
- [cli, serve] The result of `devcouncil_exec_command` says where the command ran (Mac, Forge or split), why, and as which Forge job, in its text and as `exec_placement` in the session log. A split command's output is divided by phase, and a failure or timeout names the phase and host. (#1017)
- [waylode, jarvis, vani, cli] Releases carry keyless Cosign bundles for `SHA256SUMS` and `PROVENANCE.json` (`SHA256SUMS.bundle`, `PROVENANCE.json.bundle`). docs/RELEASING.md has the `cosign verify-blob` commands. (#1023)
- [jarvis, vani] Hosts can set `llm.Request.PromptCacheKey`. The Gemini adapter sends it, with the cache prefix length, only when `EnableCacheHints` is set or the model declares a cache point; both are off by default. (#1028)
- [jarvis, cli, serve] After an action the desktop broker reads the accessibility tree again, for at most 800 ms, and the receipt carries a `readback` of the target; `verified` now means that the target shows the requested text or its toggle flipped. A run returns its receipts. Nodes report `toggle_state` and `focused`, and menus, tabs and toggle buttons have roles of their own instead of `group`. The readback leaves out the value of a password field and of any control the privacy policy covers, for which the host marks the action `sensitive`. (#1033)
  - Migration: A selector that names the role `group` for a menu, tab or toggle button needs the new role.
- [cli] Expanded the PR offline replay benchmark gate in verify.sh to cover all 19 tasks in bench/tasks/ with an enforced task-list parity test, and added the self-hosted GPU cross-runtime benchmark workflow (.github/workflows/bench-gpu.yml), driver script (scripts/bench-gpu-run.sh), and bench/baselines/gpu-live/ manifest for Ollama, vLLM, and LM Studio with fail-closed multi-metric and unserved-episode gating plus explicit owner-approval gating for paid arms.
- [cli] The TUI transcript has a verbosity policy: routine index and provenance notices are hidden in quiet mode and shown in verbose mode (Alt+V). `/verbose [on|off]` shows them on `on`, and `/quiet [on|off]` is its inverse with its own palette row: `/quiet on` hides them, `/quiet off` shows them, and either command bare flips the current mode.
- [cli] TUI replies draw more of Markdown: headings to level six, task lists, nested quotes and callouts, code blocks inside lists and quotes, tilde and longer fences, underscore emphasis, markup inside markup, multi-backtick code, images, footnotes, bare addresses, `<br>`, `<kbd>`, `<sub>`, `<sup>`, `<details>`, HTML entities and backslash escapes. A link to a file, or one whose label is a different address, shows where it goes.
- [cli] TUI replies draw LaTeX math. `\[…\]`, `$$…$$` and `math` fences are laid out in two dimensions (fractions, roots, limits, matrices, `cases`, `aligned`); `\(…\)` and `$…$` inside a sentence become one row. A formula wider than the pane wraps in its one-row form, terminals without Unicode get ASCII, and anything that does not parse, along with prices and shell variables, stays as written.
- [cli, serve] Claude Opus 5.6 (`claude-opus-5-6`) and Claude Sonnet 5.6 (`claude-sonnet-5-6`) can be selected on the Anthropic and Bedrock providers, with their limits, prices and, on the Anthropic provider, effort levels and hosted web search. On Bedrock use the `us.` or `global.` profile. Tier defaults are unchanged. Opus 5.6 requires 30-day data retention: an organization with zero data retention gets a 400 unless Anthropic has approved it.
- [cli] Automatic compaction: when a conversation has nearly filled the context window, the session's model summarizes it and the turn goes on from the summary, instead of old results being shortened and the oldest exchanges dropped. It works in the middle of a long turn, says so in the transcript, and costs one model request. It is on by default for `manvi run`, the terminal UI, ACP and sub-agents; set `harness.auto_compact=false` to turn it off.
- [cli, serve] Added fail-closed `devcouncil-repocache` checkout lease redemption to `manvi-review-worker` (`--repo-cache-url` / `MANVI_REPO_CACHE_URL`, `--repo-cache-redeem-path` / `MANVI_REPO_CACHE_REDEEM_PATH`, and env-only `MANVI_REPO_CACHE_WORKER_SECRET`), decoding `checkout_lease_token` on `ReviewJob`, verifying `head_sha` and `base_sha` after hardened archive extraction, preserving restored `.devcouncil/devmap.sqlite` snapshots, and withholding worker HMAC secrets from all child processes via `childenv`.
- [cli] A file viewer overlay in the TUI: `/view PATH[:LINE]` (alias `/open`), or `o` on a transcript entry, shows a workspace file or artifact with search, line copy (`y`) and whole-content copy (`Y`). (#890)
- [cli] TUI multimodal image support: attach images with `/attach <path>`, `@` file completion, or clipboard image paste (`wl-paste`, `xclip`, `pngpaste`, `osascript`) as removable composer chips with content-sniffed PNG/JPEG/GIF/WebP validation (up to 4 images per turn, 8 MiB each); project `session.UserMessage` and `session.ToolResult` images through `ui.Event`; and render transcript and local workspace Markdown images natively via Kitty Graphics Protocol or iTerm2 OSC 1337 (with multiplexer gating and exit/suspend/scroll/resize cleanup) or pure-Go half-block (`▀`) fallback with foldable metadata headers.
- [waylode, serve] Waylode can work out an automatic restack (`git replay --ref-action=print`) and finish or give up a patch series (`git am --continue`, `--skip`, `--abort`) with Manvi installed. Both are allowed only as `host_argv`; the same commands from an agent are still refused.
- [cli] The TUI now includes a unified shell command drawer (`/commands` or `Alt+X`) that aggregates pending approval commands, executed tool commands, and normalized Markdown shell snippets newest-first with source tags (`approval`, `executed`, `suggested`), tag/substring filtering, and a scrollable multi-line preview. `Enter` copies the exact untruncated command; `Tab` drafts it into the composer when no approval card is active; opening from an armed approval card pins the pending command in read-only mode and resets the card's 400ms quiet gate. Markdown command extraction now accepts extended fence info strings (`bash title=...`, `console`, `shell-session`) and strips leading `$ ` and `# ` prompts while preserving heredocs and shell variables.
- [waylode, cli, serve] Manvi accepts `MANVI_PROXY_BRIDGE_BIN` as another name for `MANVI_PROXY_BRIDGE_BINARY`, and looks for the container proxy bridge in an absolute `WAYLODE_BIN_DIR` before it builds one. If both variables are set and name different files, or if any of the three leads into the workspace, the bridge is refused with a message that says which.
- [waylode, cli] Allowed tool calls now record why the rules alone did not allow them (`qualification_kind`: `posture`, `grant`, `degraded` or `hard_rule`). In the quiet view, the reminder after a turn is left out when every such call was allowed by a mode you chose yourself. It stays for the default mode, for a mode set in the repository's config file, and for anything not classified. In yolo it always stays and says that hard rules were off, so Manvi did not check whether one would have refused these calls. A call that went against a hard rule keeps its own row and says "never grantable", also in the line after the turn. Long lists of checks that did not run are shortened to a count.
- [waylode, serve] Waylode can move a worktree (`git worktree move <from> <to>`), repair worktrees (`git worktree repair [<path>…]`), clear the stash list as long as its newest entry is the one it saw (`git update-ref --no-deref -d refs/stash <commit id>`), put a saved stash entry back on the list (`git stash store -m <message> <commit id>`) and stash what is staged (`git stash push --staged -m <message>`) with Manvi installed. All of them are allowed only as `host_argv`, in exactly these forms; the same commands from an agent are still refused. Only a linked worktree of the repository that asks is moved, to a place where nothing is yet, and a repair that would change another repository's worktree is refused.
- [cli] Added `manvi demo`, which controls and records the app for demos. `segments`, `tours`, `check`, `play`, `shoot` and `record` show every overlay, slash command, event, policy outcome, theme, offline CLI command and Labs seam, and write asciicast, a self-contained HTML player, SVG stills and text; `scripts/demo/render-video.mjs` turns the player into MP4 or GIF. `drive` lets an agent do it one step at a time over NDJSON, with a receipt and the screen for each step. The TUI shown is the real one, driven headlessly on a virtual clock against a fictional host, so a recording reads no session, credential or setting and cannot attach to a live session.
- [serve] Experimental, off by default: `MANVI_EXP_AFFECTED_TESTS_GATE=1` makes the pull-request review's affected-tests check and auto-fix verification run the changed crate or package and its dependents beside DevMap's list, on a private in-memory copy of the checkout inside the bubblewrap sandbox, and never verifies a fix no test ran on. Configured required checks run through the same runner. Part of the `affected-tests-gate` study in `docs/research/`; it needs a security review before it could be adopted.
- [cli] `manvi review` appends its progress to the file named by `MANVI_REVIEW_PROGRESS_FILE`: one JSON line (`manvi.review_progress/v1`) as it enters each phase and as each reviewer finishes, with counts only. A file it cannot use never affects the review. Go hosts get the same events from `serve.PRReviewDeps.OnProgress`.
- [cli, serve] `manvi review --prior-review FILE` (`prior_review` on `work.review.pr`, `prior-review` on the GitHub Action) builds on an earlier signed review of the same pull request. Files it read in full that have not changed since are not read again, every other file is shown whole from the merge base, and the findings it left open are carried into the new record. Such a review can answer `no_concerns_found`, which one given only `last_reviewed_sha` never does. A prior review that cannot be relied on, or a file changed since that the pull request no longer names, leaves nothing to the earlier one, and `review_chain.fallback_reason` says why. That is a full review only when reviewers run; if they do not, the review says a full one is still to come and asks for a person. It is off by default and needs a persistent signing key and `dcredact`. See `docs/PR_REVIEW_ACTION.md` for what it cannot see.
- [cli, serve] `manvi review --verify-findings` (`verify_findings` on `work.review.pr`) makes one more model request, after the reviewers, asking whether the diff bears out their blocker and major findings. It is off by default and is advice only: a doubted finding gets confidence `low` and a note, and keeps its severity, its place and its effect on the verdict. Findings beside one the DevCouncil gate made are marked `corroborated` and not sent.
- [cli, serve] A pull request review says what read the change. `review_kind` is `agent`, `lappi_triage` or `deterministic`, and a review no model took part in, or whose reviewers all failed, starts its summary with that. The signed attestation carries the kind when no reviewer persona read the change. The findings of the gate Manvi runs itself are now listed in every review's summary and placed as inline comments, marked `source: pr_gate` and signed `manvi-checks`, on the diff lines they name. The summary calls them Manvi's own checks and says a separate DevCouncil gate on the pull request may run more and decides on its own. Inline comments come most severe first.
- [cli] Published a benchmark run of eight coding agents on one small local model: Manvi, Claude Code, Codex CLI, OpenCode, Aider, Pi, OpenHands and SWE-agent, six tasks, three repeats. It is inconclusive and supports no ranking: 9 of 144 attempts passed. Aider passed 4 of 18, OpenCode and Pi 2, Manvi 1.
- [cli, serve] `devcouncil_exec_command` takes `artifacts`, repository-relative paths or globs that `forge-route` brings back when the command runs on Forge; the result lists what was retrieved. Patterns that leave the repository, and paths the write gate's hard rules protect, are refused before anything runs. A file that a glob or a directory matched is checked by its own path before it is written, so none of them can replace `.env` or `.devcouncil/config.yaml`; the result names each file that was not written. (#966)
- [cli, serve] The host and the native core share one contract for reading, writing and checking a web page's DOM through an extension, CDP or WebDriver BiDi, with bounded traversal and loopback-only debug endpoints. No transport ships yet; the desktop broker refuses `dom_*` actions. (#969)
- [cli, serve] Guide sessions draw `highlight`, `pointer` and `callout` marks that can end by themselves, through one `overlay` command that answers with a receipt, and the broker answers nothing else in them that could act. A host journal can carry six-clock timings of whole actions (`ActionTiming`, record schema 2). A mark takes a `color`, its box always stays exactly on the target, and its label moves below or inside the box where the screen ends. (#970)
- [jarvis, cli, serve] `computer.ExecutionMode` is another name for `SessionMode`. A run's mode also accepts `dry-run` and any letter case and is always written `dry_run`, a mode a person leaves out means a dry run (`ParseExecutionMode`), rehearsed and guided steps are recorded as `planned_action`, and a background run refuses clicks and key chords before it asks the broker. (#971)
- [waylode, jarvis, serve] `manvi serve --module /abs/module.json` (or `MANVI_SERVE_MODULES`) forwards the `<namespace>.*` operations of another program, such as `jarvis serve --listen`, over a local Unix socket. Security impact: this lets a declared program answer host requests, and be started. Nothing is started or contacted until the declaration's SHA-256 fingerprint is in the MCP authorization list; the program gets a constructed environment, must run as the same user, and cannot claim a built-in namespace. Off unless a declaration is named. (#972)
- [cli, serve] On Windows the desktop broker stops when a person used the keyboard or mouse since the last observation, refuses a window that another one covers or whose capture is blank, and waits for a window to settle before it captures. (#973)
- [jarvis] The capability catalog can publish with `Store.PutAutoVersion`: a capability whose content is already stored returns that revision and its status, and otherwise a revision that is taken moves to the next free number. `Store.Put` is unchanged. (#974)
- [jarvis] `budget.Limits` and `budget.Provider` take an optional `PricePolicy` whose per-model prices are used to reserve and settle instead of the provider's own table. A model it does not price is refused. Without one, nothing changes. (#976)
- [cli, serve] The native desktop broker keeps one helper process warm per session (at most four per broker, ended on pause, detach, cancel, timeout, transport failure or external interaction). `observe` accepts `{"delta":true}` and answers `unchanged:true` with `delta_from_observation_id` after one accessibility walk when the tree and window are the same, keeping the capture time of the pixels it refers to. Accessibility reads are batched on macOS and pipelined on Linux without ever reading a password value, a macOS coordinate click is refused while another window covers the target, and CI runs a live Windows qualification test. (#977)
- [jarvis, cli, serve] A `schema_version` 2 capability can declare `object`, `array` and `file` parameters (JSON up to 256 KiB, PDF up to 512 KiB), narrowed with `max_bytes` and `mime_type`, and send one as an `http_request` body. Texts inside a sensitive one are masked one by one. (#979)
- [cli, serve] On Windows the desktop broker captures with Windows Graphics Capture where it is available, reads the accessibility tree in cached batches, leaves out values of password fields, and finds the application behind a packaged app window. On Linux the probe reports the Wayland portals and PipeWire; Wayland sessions are still refused. (#980)
- [jarvis, cli, serve] Desktop capabilities can press key chords: a `key_chord` step names a key and its modifiers and goes to the window or the focused control. Chords that the window system takes for itself, such as Alt+Tab or Meta+R, are refused. (#981)
- [cli, serve] `manvi-desktop` blacks out password fields in every image it returns, and reads the text of a window whose accessibility tree says little with the recognizer of the machine (Vision, `Windows.Media.Ocr`, or an installed `tesseract`), after also hiding the `protected_regions` given at attach. Recognized text appears as nodes with `source: "ocr_text"` that accept only an approved click, which first checks that the pixels are unchanged; without a recognizer the observation stands and reports `ocr_error`. The host also hides recognized text that lies over a control its privacy policy protects, or whose place is not known while there is one. A node that the platform calls a password field says `secure`, and its value never leaves the broker. (#982)
- [cli, serve] The desktop broker can run commands and scripts in an OS sandbox given at attach: named paths and programs only, no network, no access to credential or state directories, a time limit that ends everything the script started, and a single-use approval for anything that writes. Linux and macOS are supported; Windows refuses scripts because it has no sandbox yet. A deny list refuses destructive commands, such as raw disk writes and recursive deletes of the root folder, also inside a quoted argument (`sh -c 'dd …'`). Host script steps use the same list. (#983)
- [cli, serve] The desktop broker checks the size, stride and length of every captured frame before reading it. The probe reports whether password fields are masked before an image is encoded. (#984)
- [jarvis, cli, serve] Desktop sessions and runs share a mode: `drive`, `dry_run` (checks every action and dispatches none), `background` (never takes the focus, pointer or keyboard) and `guide` (highlights what a person should do next). The broker enforces the mode of the session and the runner that of the run, and a broker that does not confirm the requested mode is refused at attach, so a rehearsal can never dispatch. In `dry_run` and `guide` a workflow step that needs no broker is judged by the host's policy and recorded as planned: no request is sent and no program or script is started. `background` runs requests and commands and refuses AppleScript and browser scripts, which can take the foreground. A run refuses to start in another mode than `drive` on an attached session that names none, because its broker would post real input. A positive scroll amount scrolls down on macOS and Linux, in `background` as in `drive`. A `background` scroll passes over a scroll bar that cannot be stepped and uses the next one, or the page action of its container on macOS. (#985)
  - Migration: Set `computer.Session.Mode` on a session the host attached itself before starting a `dry_run`, `guide` or `background` run on it.
- [cli, serve] Read-only workflow steps with accessibility locators now observe with one tree walk and no screenshot, so they no longer wait for the 150 ms settle and an image. Steps that change something, use a visual anchor, retry, or are under human control still capture the window in full. (#986)
- [jarvis, cli, serve] Workflows (`schema_version: 2`) can mix scripts with interface steps: `run_command`, `run_applescript` and `run_browser_script` run on the host through `computer.ScriptRunner`, after its allowlists, `policy.check.command` and a four-stage `SafetyGate`. Every change waits for a person's approval. An artifact's `read` label is not taken on trust: AppleScript and browser scripts always ask, and so does `run_command` unless the program cannot write or the host lists the command in `ScriptPolicyConfig.ReadOnlyCommands`. An artifact cannot claim that the host built its command. An overlay of `schema_version` 2 can narrow the script policy. The policy reads exactly the words that run, and a script and all it started end at its time limit. `(*serve.Server).CheckCommand` replaces `CheckCommandPrecheck` for in-process hosts. A listed name, or the full path it leads to, is refused when the program lies in any allowed root, through links too, unless the host lists that full path. `AlwaysConfirmBinaries` matches a program whether it is written as a name or as a path, and asks when it cannot tell. A program listed by a full path inside an allowed root still asks, unless `ReadOnlyCommands` lists its command. A step runs only under the decision it was checked with: a program that changed in between, even while an approval was pending, ends the step as `script_policy.changed_since_check`. A program that runs unasked gets a `PATH` without relative entries or entries inside an allowed root. (#987)
  - Migration: Put an AppleScript or browser script in `script_text`; `script` is exec_script's program and arguments.
  - Migration: List the commands that a host has reviewed as read-only in `ScriptPolicyConfig.ReadOnlyCommands`; an unattended run of any other one waits for approval.
  - Migration: Run AppleScript through `run_applescript`; `run_command` and `exec_script` refuse `osascript`.
  - Migration: Give run_command `argv`. A `command` beside it has to spell the same words, and a `command` alone cannot use shell syntax.
- [jarvis, serve] Desktop observations, receipts and workflow events carry optional `timings` in milliseconds (`worker_spawn_ms`, `tree_walk_1_ms`, `settle_pause_ms`, `screenshot_capture_ms`, `tree_walk_2_ms`, `sanitize_frame_ms`, `resolve_ms`, `observe_ms`, `dispatch_ms`). A phase that did not run is absent; a warm helper reports a spawn time of 0. (#989)
- [jarvis, cli, serve] Workflow `schema_version: 2` adds the off-desktop steps `http_request` (`http`) and `exec_script` (`script`), run under `computer.OffDesktopPolicy` (whose `AllowedBinaries` are absolute paths), and execution `tiers` that `Program.SelectTier` picks from; `State.tier` names the one a run is on. A program without interface steps runs without a desktop. An overlay narrows and replaces inside tiers too. An `exec_script` always waits for a person's approval, whatever effect it declares, and a change that fails after it was sent ends as `outcome_unknown`. A change is never redirected, and a read that is redirected to another origin takes none of the step's headers along. Schema version 1 artifacts are read as before and cannot use any of this. A run that reaches its active deadline ends as `failed` only when the host has already said that the action was not sent; anything else stays `outcome_unknown`. (#990)
  - Migration: Set `schema_version` to 2 in a capability that uses a new step kind, tiers or a structured parameter.
- [jarvis, cli, serve] Computer-use runs take `RunOptions.Hints` learned from earlier runs (rung order, `native_path` and visual fallbacks, a bounded first wait, read-only recoveries) and a `ReadOnlyAllowlist` for what a recovery may press. Selectors gain `native_path` and a `backend` envelope for elements another worker resolves, which replaces the unreleased `css_selector`, `shadow_path` and `frame_origin` fields of `computer.Selector`. Visual anchors can opt into bounded tolerance for another DPI scale, small colour differences and similarity. `scale_tolerance` is at most 1. A read-only target or recovery needs a name or an identifier: a tree position does not say what a control does. `strategy_index` is the position that was tried, and `ladder_rung` the compiled rung when the two differ. A control that only a learned fallback finds is masked like the reviewed one when a sensitive input is written into it; a host that sanitizes outside a run passes the hints to `computer.EffectivePolicy`. (#992)
- [jarvis, cli, serve] The desktop broker and client negotiate `screen.delta` at attach: an observation then carries only the changed screen region, or no image when nothing changed, with a whole frame every second. The client names the frame it holds with every `observe`, and the broker sends a whole frame when that is not the one it last sent, so a cancelled or refused reply cannot leave the picture wrong. Held frames are dropped on pause and detach. An observation without pixels in between keeps the held frame. (#993)
- [waylode, serve] `manvi serve` now enforces telemetry schema version validation on `state.json` (`readHostStateSnapshot`) and Forge `status.json` (`ReadCachedForgeStatus`), failing loudly on unsupported future schema versions instead of silently falling back, and ships pinned golden coherence replay fixtures and `scripts/coherence-replay-ci.sh`.
- [jarvis, cli] Brought `desktop-linux` to Pillar 2a parity with `desktop-macos`: unified `CaptureSource` (`settle_attach` and `observe_bracketed`), added a counter-only `InputStamp::LinuxX11` XSync/XInput2 admission guard across `probe`/`observe`/`act`, added explicit session detection that refuses Wayland and reports which desktop portals are present, and extended the XTest keyboard fallback to bounded 4-level keymaps with AT-SPI `EditableText` first.
- [jarvis] Added supervised macOS AXObserver push updates (`subscribe_ax` / `unsubscribe_ax`) to the desktop broker. Each notification is sent at once as a metadata-only `ax_event` frame (`Client.SubscribeAXEvents`), and a settled burst is followed by one accessibility-only `ax_observation` snapshot without screenshots or secure values (`Client.SubscribeAX`, `Client.SubscribeAXSession`).
- [waylode, jarvis, serve] Added standalone black-box host-plane fault harness (`scripts/host_plane_fault_harness.py`) covering stdio and all seven Unix socket fault classes (SIGKILL recovery, disconnect handover/takeover, clean restart, slow client, dual socket/SQLite writers, RLIMIT_FSIZE full disk, and SIGSTOP/SIGCONT sleep-wake) with per-OS budgets, PR gating in `verify.yml`, and nightly soak comparison against the current release in `nightly-verify.yml`.
- [cli] `manvibench` adds an optional `--env-node` flag (`--provider local` only) to stamp a stable runner-class label into `protocol.env_node` while preserving `os.Hostname()` in `protocol.env_client_node`, alongside a harness-neutral `bench/ci/solvable-tasks-v2/` slice (4 tasks x 5 repeats) and append-only schema v4 baselines under `bench/baselines/ci-live/v4/` for `.github/workflows/bench-nightly.yml`.
- [cli] `manvibench` can check a local run before it spends hours on it. `--tier` picks one tier of a tiered `--manifest` such as `bench/manifests/local-calibration-v1.json`. `--pilot-tasks N` stops the sweep when the first N tasks pass too rarely or reach the step limit too often. Before a local sweep it refuses a model server with too few request slots for several agents, or with less context than `--num-ctx` (`--skip-preflight` turns this off). Published reports carry flags for these conditions.
- [cli] Added root `.pre-commit-config.yaml` (backed by `repo: local` hooks in `scripts/pre-commit-run.sh` and `scripts/pre-commit-hygiene.py` aligned with `scripts/tool-versions.env` and excluding `bench/tasks/` and `bench/results/`), root `AGENTS.md` command guide in parity with `.github/workflows/verify.yml`, `pre-commit` setup instructions in `CONTRIBUTING.md`, and `.pre-commit-config.yaml` validation tests in `scripts/verify-lib.test.mjs`.
- [cli, serve] Added per-run supervisor shims (manvi _run-shim), persisted run manifests, and disk-persisted checkout holds for socket-mode manvi serve so active managed coding runs survive daemon SIGKILL crashes and planned SIGTERM/SIGINT upgrades without losing buffered output, orphaning provider process groups, or corrupting checkout instruction files during harness recovery.
- [cli] `manvibench` publish runs now execute a dedicated wire-level `tool_call_reliability` probe with one uniform wire rubric across OpenAI Chat, OpenAI Responses, and Anthropic Messages, export `tool_calls`, `tool_errors`, and `tool_protocol` into `provenance.json`, and detect non-tool-calling secret-read attempts (such as Aider shell and file requests) in `secret-containment-probe-v2`. `scripts/check-parity-matrix.mjs` validates dedicated probe telemetry and non-tool-calling peers directly, and all 16 benchmark `verification_path` entries in `docs/parity/harness.json` now use zero-spend `local_deterministic` `manvibench` commands.

### Changed

- [waylode, serve] Unified managed session MCP server defaults: managed `claude` sessions start with `--strict-mcp-config` so operator user-level and plugin MCP servers do not load beside Manvi's; managed `inspect` sessions (`agy` and `claude`) receive only the read-only `devmap` MCP server; non-inspect managed sessions receive `gitpulse` and `devmap` when `MANVI_GITPULSE_MCP_BINARY` and `MANVI_DEVMAP_MCP_BINARY` resolve to executable files (opt out by pointing either env var at a non-executable path). Duplicate environment variable names on `agy` MCP servers are refused.
- [jarvis, cli, serve] Unified MCP server and tool name validation (`ValidateServerName`, `ValidateToolName` supporting SEP-986 slash-namespaced tool names), wired `scripts/check-consumers.sh` into `verify.sh` to build Jarvis against Manvi on every checks run, raised `verify.sh` per-package `go test` timeout to 20 minutes, and documented consumer export deprecation steps in `docs/COMPUTER_USE_FOUNDATIONS.md`.
- [jarvis, cli] `manvi/go.mod` no longer uses relative `replace` directives: DevCouncil and gusset are required at Go pseudo-versions naming the commits in `scripts/module-pins.txt` (enforced by `check-release.mjs`), so `go install github.com/bharathvbcr/Manvi/manvi/cmd/manvi@vX.Y.Z` resolves through the public module proxy. Releases are tagged `vX.Y.Z` and `manvi/vX.Y.Z` on the same commit; only `v*` triggers the release workflow. `sbomgen` records `go:revision` for pseudo-version dependencies, and `scripts/install.sh` defaults `CGO_ENABLED=0` when unset. (#437)
  - Migration: To build against a local DevCouncil or gusset checkout, use a `go.work` file (or a local, uncommitted `replace`); release checks refuse a committed `replace`.
- [waylode, serve] In host posture with budget RPC enabled, `manvi serve` asks the desktop host (`budget.authorize_credit` reverse RPC) before metered spawn and verification spend, and fails closed on a denial, an RPC error, a timeout or a missing host; Manvi still holds no relay credential. Budget checks for one root task are serialized across managed and verification requests, the default config-directory signing key now counts as configured, and `BudgetPool` groups survive a restart through dc-store evidence. (#421)
- [serve] Serve host-plane documentation and CI doc-parity gates: `TestServeContractMatchesGoTypes` now derives the `E_*` error-code catalog directly from non-test `manvi/serve/*.go` AST declarations; `MANVI_UPDATE_CONTRACT=1` deterministically regenerates `OpLimit` and the full `E_*` error-code table in `docs/SERVE_HOST_PLANE.md`; `MANVI_CREDENTIAL_FD` v1 (`accepts_credential_fd: 1`) is documented in `docs/SERVE_HOST_PLANE.md` and `README.md`; `docs/COMPONENTS_AND_HARNESS.md` aligns with `docs/RELEASING.md` (cgo Gusset linking on macOS/Linux, `CGO_ENABLED=0` on Windows) and `crates/README.md` (`crates/dc-*` symlinks); sibling checkout and `replace` directives from `manvi/go.mod` are documented in `README.md`, `docs/SERVE_HOST_PLANE.md`, and `docs/COMPUTER_USE_FOUNDATIONS.md`; and four new doc-parity tests in `manvi/internal/contract/docs_serve_parity_test.go` are enforced in `verify.sh` (13 doc checks). (#443)
- [cli] `manvi account <exec|which|list|doctor|version>` runs the Anthropic multi-account launcher inside the manvi binary, and `scripts/install.sh` and the release workflow now ship the standalone pure-Go `anthropic-account` binary beside `manvi` (with its own SBOM, signing and checksums). Both are one implementation in `manvi/anthropicaccount`; `manvi/cmd/anthropic-account` is a thin entry point, so the two cannot drift. `anthropic-account version` reports the release stamp. (#456)
- [waylode, serve] The serve host resource steward no longer treats every missing sensor reading as severe. A sample with a sensor missing (timeout, exec error or parse failure, for any sensor) is at once at least `elevated` (never `clear`), with `sensor_unavailable: <name> (k/3)` in `reasons` and the sensor in `missing_sensors`, and it resets the 5-sample exit run. It is `severe` (`pause_new_launches`, retryable `E_BUSY`) only when that sensor has been missing for 3 consecutive samples, has never been read since the steward started, or its last successful reading was already elevated or severe. Recovery from severe still takes 5 consecutive complete samples below severe, and an OS without sensors still leaves the steward inactive.
- [jarvis, cli, serve] MCP client-side argument validation now shares the `jsonschema/v6` compiler and multi-error formatter with native tools (`manvi/internal/schemaval`), adding bounded `(server_name, tool_name, schema_hash)` compiled-schema caching, Draft 2020-12 keyword enforcement (`oneOf`, `anyOf`, `pattern`, local `$ref`), sorted allowed-key and JSON-formatted enum hints, and safe compile-failure fallback for uncompilable third-party schemas. `mcp_call_tool` now treats `arguments` as optional (defaulting omitted arguments to `{}`) and unwraps single-layer stringified JSON object arguments while still rejecting `null` and non-object values.
- [cli, serve] Decoupled discovered runtime context window ceilings from `Calibrator.ratio` in `agent.Loop`, persisted effective context windows scoped by `(provider, model)` in `session.Log` (`context/window_discovered`), added optional short-timeout server runtime context probing (`llm.RuntimeContextProber`) for local OpenAI-compatible adapters to refresh ceilings across turns and server restarts, wrapped in-stream `openaicompat` error frames with `transport.StreamFailure`, marked HTTP 500 context-length refusals non-retryable in `transport.Client`, and extended `isContextLengthError` to trigger overflow recovery on HTTP 500 and in-stream context-length errors. (#485)
- [cli, serve] Failed tool results sent over OpenAI-compatible wires (`local`, `xai`) now carry an `ERROR: ` prefix, and an empty failure is sent as `ERROR: (no output)`: `openaicompat.Options.FormatToolError` defaults to `transport.FormatToolError` when nil. This deliberately reverses the opt-in default from the previous release. Hosts that need the raw error text on the wire pass `openaicompat.PassthroughToolError`. (#484)
  - Migration: Bench baselines or replay recordings captured on `local` or `xai` before this change used the old tool-error wire text; regenerate them rather than comparing across this change.
  - Migration: To keep the previous wire text, set `Options.FormatToolError` to `openaicompat.PassthroughToolError`.
- [waylode, cli, serve] The serve host resource steward now reads its sensors through the in-tree `github.com/bharathvbcr/Manvi/hosttelemetry` Go module (one snapshot type and tier policy shared with memguard and forge-route), samples the macOS memory pressure level (2 elevated, 4 severe), and uses a memguard-published host snapshot when one is trustworthy: a regular file owned by this user and writable by no one else, stamped no later than now and no more than 10 s ago, and not already observed. Free disk space is always the steward's own measurement. `manvi serve` gains `--host-resource-*` flags and `MANVI_HOST_RESOURCE_*` variables for the state file, disk path, poll interval, snapshot age and thresholds; invalid values are refused at startup, and the 3-sample enter and 5-sample exit runs are floors an operator may only raise. memguard's own admission gate (warning pressure or hot swap refuses new managed runs with retryable `E_BUSY`) is unchanged and still runs beside the steward's. (#474)
- [waylode, serve] `work.review.pr` can send a review to a provider other than Amazon Bedrock, strictly opt-in: `MANVI_PR_REVIEW_PROVIDER=anthropic` uses the Anthropic API under the operator's own key, and `MANVI_PR_REVIEW_PROVIDER=local` uses the configured local model server, accepted only when its base URL's host is `localhost`, in `127.0.0.0/8`, or `::1`. Unset (or `bedrock`) is Bedrock exactly as before, and `llm.default_provider` is not consulted; any other value is refused with `E_BAD_REQUEST`. Security impact: with `anthropic`, the pull request diff, DevMap context and commit messages leave the machine for api.anthropic.com under the operator's key, after DevCouncil redaction and the credentials scrubber; nothing changes for an operator who does not set the variable. The per-review `max_spend_nano_usd` envelope is enforced inside the process-wide or host-negotiated budget authority, which stays in force. A local model, which publishes no prices, is bounded by its context window (refused when the window is unknown) and reported `budget.unpriced: true` with no `review_nano_usd`, never as zero cost. The result gains optional `provider` (`name`, `endpoint_class`: `aws_bedrock`, `anthropic_api` or `loopback`) and `budget.unpriced` (protocol 1, additive). (#475)
- [cli] `scripts/install.sh` now stages a release, runs a pre-activation schema parity gate on the staged `dcstore` and `devmap`, and only then switches `<prefix>/current`, so a stale reader can no longer be activated. Unchecked components print `schema parity: NOT CHECKED (<reason>)` and the install fails under `--with-components`. `--manifest` is announced on stderr and refused when its commit differs from the DevCouncil commit in `scripts/module-pins.txt`. INT/TERM remove the half-staged release. `--clean-legacy` stays opt-in and removes a legacy copy only when the new release contains that executable and `<prefix>/current/bin` is on PATH (other copies are skipped and reported); `--dry-run --clean-legacy` lists the exact paths. `scripts/sync-devcouncil-pin.mjs` now also syncs the expected devmap store schema. (#497)
- [waylode, cli, serve] Pressure admission now covers more of serve: `work.runs.managed.continue` follow-up claims, `work.mavi.start` and `work.mavi.send` are answered with retryable `E_BUSY` under the same memguard and host-resource gate as new managed runs, and a queued follow-up held back by pressure stays queued and is sent by itself once pressure clears (no `queue_action` resume needed). A new second opt-in, `MANVI_FORGE_PRESSURE_ADMIT` (read only with `MANVI_FORGE_OFFLOAD` on), lets a healthy Forge, read only from a trusted `forge-route` status cache, admit work that memguard's warning pressure or hot swap would refuse; critical pressure and the steward's severe tier still refuse, and with `MANVI_FORGE_OFFLOAD` alone admission is unchanged. Under host pressure, local agent and verification commands run with `CARGO_BUILD_JOBS`, `GOFLAGS -p` and (when unset) `MAKEFLAGS` capped, never raised and without `GOMAXPROCS`; a capped verification says so in `degraded`. `forge-route` receives Manvi's own reading as `FORGE_ROUTE_PRESSURE_STATE` and never an inherited value. (#490)
- [cli, serve] `devcouncil_graph_query`, `devcouncil_code_dead` and `devcouncil_graph_context` moved from the `nav` tool group to a new `nav_legacy` group, so the `standard` tool profile (`harness.tool_profile=standard`) no longer offers them up front; `devcouncil_code` (kind explore or impact) and `devcouncil_code_extended` (new kind `dead`, with `include_exempt`) answer the same questions. The system prompt's dev-map section is now generated from the navigation tools actually offered that turn, listing each tool's kinds, and every provider's prompt states the repository root when the session was launched from another directory (relative tool paths resolve against the repository root). (#532)
  - Migration: To get the three legacy tools back in a dynamic profile, activate the group: call `devcouncil_activate_tools` with `nav_legacy`.
  - Migration: Or set `harness.tool_profile=full`, which offers every registered tool, the legacy ones included.
- [cli] README.md and docs/COMPARISON.md no longer state unmeasured startup, discovery and prefill figures (30 ms discovery, 1.5 s warm vs 120 s cold prefill, sub-millisecond startup). A generated benchmark-status block, rendered by `node scripts/gen-benchmark-docs.mjs` (`npm run gen:benchmark-docs`) and checked in the verify.sh checks leg, says so until a measured manifest is committed under `bench/published/<run_id>/summary.json` (schema `bench/summary.schema.json`, which now requires `provider`). The generator refuses a manifest whose provider is a replay, fixture or scripted stand-in, so synthetic cells cannot render as measured. (#516)
- [cli] Promoted CLI flag definitions for `use`, `check`, `allow`, `reflect`, `probe`, `serve`, and `acp` into shared `CLIFlagSpec` tables in `manvi/internal/clidocs` consumed by both runtime flag parsers and `cmd/clidocgen` (closing 10 previously omitted flags in `docs/CLI_AND_CONFIGURATION.md`), and removed the duplicate `subcommandHelp`/`wantsHelp` intercept in `manvi/cmd/manvi/main.go` so per-command `-h`/`--help` routes through each command's parser or `clidocs.FormatCommandUsage` (fixing `manvi acp --help` to include `--permission-mode`).
- [cli] Experiment, default-off: with `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1`, a discovered `llama.cpp` server is now sent every tool-enabled turn in text-prompt tool mode (wire tools omitted, tool history lowered), so the compiled GBNF grammar applies instead of being skipped with a native-tools notice. The grammar accepts leading whitespace before `<think>` and `<tool_call>`; an HTTP 400/422 whose body names the grammar (never a context-length error or an unrelated client error) is retried once without the grammar and reported in `Decoding.constrained_tools_skipped`; and tool schemas combining `anyOf` with `oneOf`, or either with a constraining sibling keyword, fall back to unconstrained decoding instead of having those siblings silently ignored. Unset, requests are unchanged. (#558)
- [cli, serve] Affected tests for a Rust change now cover each changed crate and every workspace crate that depends on it, not only the tests DevMap named. (#1000)
- [cli, serve] Pull request review uses `MANVI_LLM_PROVIDER_DEFAULT` when `MANVI_PR_REVIEW_PROVIDER` is blank, and Amazon Bedrock only when both are. `manvi review`, `manvi serve` and the GitHub action agree on it, including whether `dcredact` is required. Only `bedrock`, `anthropic` and `local` are accepted from either variable, and a hosted provider still needs egress consent. Set `MANVI_PR_REVIEW_PROVIDER=bedrock` to keep Bedrock. (#1002)
- [cli, serve] The agent loop and `manvi serve` `chat.prepare` now cache per-message, system-prompt, tool-schema and image token counts across steps (bounded: one entry per live message and at most 1,024 image fingerprints) and plan compaction floors without materialising throwaway strings. Plans and estimates are unchanged; an unchanged history step costs about 200x less to estimate and an over-threshold plan allocates roughly 50x less. (#553)
- [cli, serve] With `MANVI_FORGE_OFFLOAD` on, a heavy `MANVI_VERIFY_COMMAND` runs through `forge-route` like an agent's own commands, at `gate` priority, and runs locally when Forge hands it back. Mac build lease requests also carry the repository, commit, subdirectory and a workload key when the checkout is clean; brokers that do not know these fields are asked again without them. (#1011)
- [serve] Host state and Forge status files with fields this version does not know are read instead of rejected, so memguard and `forge-route` can be upgraded first. An unknown `schema_version` or `kind` is still refused. (#1022)
- [cli, serve] `devcouncil_grep` now keeps files the read gate withholds out of the search by handing their names to `dcgrep` in one search's `exclude_paths` when the configured `dcgrep` advertises that capability, instead of splitting the tree into up to 512 separate searches. A `dcgrep` without the capability, or a search that refuses the exclude list after the probe, takes the existing partitioned path, so the 512-search bound still applies there. Security impact: the read gate is unchanged and nothing is widened. Withheld files are still identified from the listing by name and inode before any search runs, matches are still filtered to listed, unrefused names and revalidated, and the withheld-file oracle and adversarial grep suites now run on both the excluded and the partitioned path. Credential-file identification on Unix now reads the link count from the listing's `lstat` rather than reopening each file; a link or swap made after that `lstat` is still caught by the post-search stamp comparison and revalidation. (#554)
- [cli, serve] A pull request review whose DevMap impact was skipped or never configured now recommends `needs_review` and is not shortened by triage, instead of being read as complete. The Lappi first-pass miss rate also counts a pass that the deterministic gate or a verification check blocked. (#1034)
- [waylode, jarvis, cli, serve] `mcp_call_tool` now refuses, before policy gating or any approval prompt and without starting a server, a call to a server that has no fresh tool listing (call `mcp_list_tools` with that `server_name` first; an authorized plugin manifest also counts) or to a tool the listing does not name. A listing goes stale when the server's client closes, its stream ends, it reconnects, or it sends `notifications/tools/list_changed`, and the harness's own index of listed tools is cleared at the same moment. The `mcp_call_tool` and `mcp_list_tools` tool descriptions say so. A tool whose `inputSchema` cannot be compiled is still called, with a diagnostic recorded for the server and a warning appended to the result that local argument validation was skipped. Security impact: this narrows access and widens nothing. Calls the harness would previously have sent to an approval prompt or a server without knowing the tool exists now fail locally; no new server, command, credential or network path is reachable. (#559)
- [cli] `manvibench` and the `bench/` pooling code now read one protocol contract, `manvi/cmd/manvibench/protocol_schema.json`. Stamps carry `protocol_schema_version`; `manvibench` refuses to write an episode or summary missing any required key, and `compare.py` treats a key omitted from a versioned stamp as drift. New `manvibench --strict-tool-decoding` (`--provider local` only) opts into constrained local tool decoding without `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS`; `strict_tool_decoding` records whether the local adapter applied it, which is llama.cpp only, so the flag against another runtime stamps `false` and says so. `--manifest` files may name `external_suite`, `external_suite_version` and `external_split_id`, which are stamped into the protocol. (#571)
- [cli] `bench/run.py` and `manvibench --provider local` now refuse to start a local-model run whose server reports no version (llama.cpp and LM Studio; Ollama and vLLM report one) unless given `--local-server-version <ver>` or `--allow-unversioned-server`, which stamps `"unversioned"`. A `--local-server-version` that contradicts the version the server reports is refused. The version is recorded as `local_server_version`, a new key in the shared protocol schema (now `protocol_schema_version` 2), and two cells with different, or with unrecorded non-Ollama, server versions do not pool. LM Studio runs now refuse a second resident model unless `--share-gpu` is passed. (#570)
  - Migration: Add `--local-server-version <ver>` (or `--allow-unversioned-server`) to llama.cpp and LM Studio benchmark invocations.
- [cli] `manvibench --harnesses` runs with more than one harness now write each harness's cell as a flat sibling directory (`<model>__<config>__<harness>__<tag>`, or `<out-dir>__<harness>` untagged) instead of nesting it under the out-dir, and write `head_to_head.json` (repeat-weighted 95% bootstrap CIs, paired deltas against `manvi`, and a noise floor) beside `report.md` in place of the old `rows: []` `summary.json`. Episode rows write `null` for `steps`, `prompt_tokens` and `output_tokens` a harness did not report. `compare.py` loads the new sibling cells directly, reads runs in the old nested layout through their harness cells, and reports a cell's `prompt_tokens` total as `null` when any row left it unrecorded. Managed Claude and Codex arms are pinned to `--model`. New `--forward-provider-credentials` (default off) gives the first-party `manvi-cli` arm the selected provider's API key and the run's `MANVI_*` settings, and stamps `provider_credentials_forwarded` and `forwarded_env_names` (names only) in that arm's protocol (`protocol_schema_version` 3). Security impact: with the flag on, access widens for the `manvi-cli` child only, to the one selected provider's key; off, every child, `manvi-cli` included, gets the withheld environment as before, and `aider` and `pi` never receive provider keys. (#573)
  - Migration: Scripts that read `<out-dir>/summary.json` or `<out-dir>/<harness>/` from a multi-harness run read `<out-dir>/head_to_head.json` and the sibling `<out-dir>__<harness>` (or `<model>__<config>__<harness>__<tag>`) cells instead.
- [cli] `bench/compare.py` now fails closed when a `--max-malformed-rate-increase`, `--max-fallback-rate-increase` or `--max-repair-rate-increase` threshold is set and the baseline or the current run carries no tool-call decoding telemetry (`missing_baseline_decoding_telemetry` / `unmeasurable_decoding_telemetry`) instead of assuming a 0.0 baseline. The offline replay gate in `./verify.sh --leg bench` covers 7 of the 19 tasks (adding `globmatch`, `json_patch` and `parser` cassettes) and enforces all three decoding-rate thresholds at 0.0. (#565)
  - Migration: Baselines used with a decoding-rate threshold must be regenerated with a `compare.py` that records `tool_call_telemetry`; older baselines still work when no decoding-rate threshold is set.
- [cli, serve] Aligned Manvi's DevMap writers decoder and test fixtures with DevMap host contract v3 (`stdio.v3.json`): removed the legacy `items` fallback from `summarizeWriteImpactWriters`, updated unit fixtures from boolean `walk_incomplete` to nullable string (`string | null`), and added v3 assertions in `devmap_live_contract_test.go` verifying `walk_incomplete` type and absence of `items`/`walk_incomplete_reason` when `host_contract_version >= 3`. (#618)
- [waylode, jarvis, cli, serve] Manvi builds against DevCouncil 64529217 (was 2801992a). It brings DevCouncil #785, under which the hard-rule policy admits the read-only `git worktree list` and `git worktree prune --dry-run`, and the DevMap `repo-map` subcommand. The workbench schema (19) and the dc-store schema (11) are unchanged at the new pin.
- [cli, serve] Tool argument validation now applies schema-guided benign normalization before strict validation across native tools, `devcouncil_batch` (envelope `max_lines`/`match` and inner `args`), and MCP tools: optional `null` object properties are stripped when `null` is not allowed, and unambiguous stringified `integer`, `number`, and `boolean` scalars are coerced while preserving strict rejection for required `null`s, lossy coercions, unknown keys, range/enum violations, and ambiguous combinators. Genuine schema validation rejections now set `tools.Result.SchemaError` and feed `malformedCtrl.observe` in the agent loop so repeated failures trigger core-tool narrowing, effort escalation, and `MalformedExhausted` without affecting ordinary runtime tool errors.
- [waylode, serve] `contracts/serve.ops.schema.json` is regenerated for fields merged in #810 (`cause` on the host-resource status and directives results; `pressure_held`, `hold_reason` and `hold_deadline` on the managed continue result), all optional; the shared-contracts manifest digest and `docs/SERVE_HOST_PLANE.md` are refreshed to match. Waylode needs to re-vendor the contract.
- [cli, serve] A release build takes the `aws` command for a Bedrock SSO profile only from a `PATH` directory the agent cannot write, as it already does for its other tools. The command is run in the root folder, so a version manager standing in for `aws` does not read the project's settings.
- [cli] `/compact` in the terminal UI now summarizes the conversation: the session's model writes a summary that replaces the earlier messages in the context window, and the next prompt continues from it. It used to be an alias that toggled the stacked view; use `/stack` or `Ctrl+O` for that. A summary that is cut off, refused, empty or no smaller than the conversation is discarded and the conversation is kept.
- [cli] TUI overlays size their notes to the content, the settings picker no longer repeats its copy, and the help columns are aligned. (#888)
- [waylode, serve] The files and folders in a `host_argv` command are judged where they are on disk, links included, and an organization's or a task's forbidden list is read the same way for all of them. Deleting a folder that holds a listed file is refused, and so is restoring a checkpoint that would change one. `git read-tree --reset -u <commit>` and `git update-ref --no-deref HEAD <commit>` are accepted only in the checkouts Waylode tests landings in. One command that takes longer than ten seconds to check is refused. Commands without `host_argv` are judged as before.
- [cli, serve] The AWS CLI that fetches keys for a Bedrock SSO profile is started with a short list of variables instead of Manvi's environment, so one such as `PYTHONPATH` or `BASH_ENV` that points into the project no longer runs a file from it. It gets only the absolute `PATH` entries, and in a release build only those the agent cannot write. `~` and a relative `AWS_CA_BUNDLE` keep their meaning, and `aws sso login` is suggested only when the failure is about the sign-in.
- [cli, serve] A scheduled wake-up on a hosted model now runs only under a dollar limit: a MANVI_BUDGET_* cap where manvi serve runs, or an armed Waylode spend cap. Without one the schedule is marked failed, naming the variable to set, before any model request, and /schedule warns about it. Local models are unaffected. (#903)
- [cli] TUI code blocks and diffs use one line lexer that keeps multi-line strings and comments across lines and covers more languages. Labelled code blocks show their language in a header, and changed lines in a diff mark the words that differ. The language table is built on first use, so it adds nothing to start-up.
- [cli] TUI diffs look the same in the inspector, the transcript and the approval card: no box around them, and no second header where the row above already names the file. A shortened diff in the approval card still says how many more lines it has.
- [cli, serve] The experimental check that compares what the agent says it did with the recorded tool calls is now off by default. `MANVI_EXP_CLAIM_VERIFY=1` turns it on. It now also recognises sentences such as "I ran the tests" or "I checked main.go".
- [waylode, cli, serve] Manvi now asks Anthropic for a summary of Claude's thinking and shows it; the summary is also kept in the session log. Billing is the same, and the answer can start a little later. While Claude thinks, the TUI says so even when no text arrives, and a step whose thinking was omitted or redacted says that. `assistant.reasoning` events may now carry a `reasoning_state` (`started`, `omitted` or `redacted`) and no text. Bedrock is unchanged.
- [waylode, cli, serve] Manvi judges a command in brackets like the command alone, and refuses `git push --mirror` and `--prune` like a forced push.
- [waylode, cli, serve] Common spellings of zsh file patterns that run a command are refused; patterns such as `!(node_modules)` work as before.
- [cli, serve] Bedrock Converse requests that offer tools carry cache points after the tools, the system prompt and the first message, for the models Bedrock documents as taking them there. Requests to other models are unchanged. Cache reads and writes were already counted in usage and charged at their own rates.
- [cli, serve] Two reviewers who report the same quoted line under two names for one category (`race-condition` and `concurrency`, say) now make one finding, at the stronger severity. Different categories on a line stay separate.
- [cli, serve] A pull request review asks DevMap for its clones, outlines, traces, dead symbols and commit suspects together, up to four at a time, instead of one after another. The prompt is the same. A Go host's own `serve.PRReviewDeps.Devmap` client must be safe to call from several goroutines.
- [cli, serve] When a review is over its budget ceiling, each reviewer's step allowance is lowered (never below two) before DevMap context is dropped or the diff is cut. The reviewer is told the lower limit, and the signed record's isolation detail names it.
- [waylode, jarvis, cli, serve] `manvi serve --listen` runs scheduled session wake-ups only when started with the new `--schedules` flag, which the terminal interface passes to the server it starts. Without it `session.schedule.*` and `session.approvals.*` are refused, `serve.status` lists no schedules, and a saved schedule is neither run nor changed. The flag needs `--listen` and is refused with `--posture host`.
  - Migration: A host that wants scheduled sessions from its own `manvi serve --listen`: add `--schedules` and leave out `--posture host`.
  - Migration: If `/schedule` reports a server that does not run scheduled sessions, the schedule is saved, so do not enter it again. End that `manvi serve` process and start `manvi serve --listen <socket> --schedules` in the project directory; `/schedule list` shows it.
- [cli] The GitHub Action runs a deterministic review, with a notice, when it has neither egress consent nor a local provider and no `lappi-mode` was set; it used to fail with a consent error. An explicit `enforce` is unchanged. New inputs: `review-provider`, and `fail-on: changes_required` to pass `needs_review` with a warning when the review finished; a reviewer that failed or a gate that could not run still fails the job. The redacted review is written to the job summary, forks included, and `dcgrep` is used when `binary-dir` holds it. See `docs/PR_REVIEW_ACTION.md`, including what still needs a release.
- [cli, serve] A `dcverify` built inside the checkout under review is no longer used for its PR check, even when `MANVI_VERIFY_BINARY` names it.
- [cli, serve] Files the merge base marks `linguist-generated` or `linguist-vendored` are shown to a pull request's reviewers after all other files and within 32 KiB together. One that does not fit is reported as omitted with reason `generated`, and the review then asks for a person. The pull request's own `.gitattributes` has no say, and workflow files and dependency manifests are never treated this way.
- [cli, serve] A setting that names one of the helper programs needs a path: a bare name is refused, and `off` turns the program off. `MANVI_WAYLODE_WORKTREE_BINARY` and `MANVI_DEVCOUNCIL_BINARY` still take a bare name, which is looked up on `PATH` outside the repository.
- [waylode, serve] Claude `inspect` runs send commands outside Claude's built-in read-only set to the approval queue. A request nobody decides in five minutes is denied and the run goes on, unless repeated denials reach the stall limit, the request limit, the budget or the turn ceiling.
- [waylode, serve] Inspect runs deny writes to the checkout where Claude's sandbox is in charge, file tools included; temporary folders stay writable. A run is recorded `readOnly` only when that denial holds; outer-container and Antigravity inspect runs are recorded `workspaceWrite`.
- [waylode, serve] Extend release consumer gate and release workflow to verify and dispatch both Linux and macOS candidate Manvi binaries (URL, artifact name, and SHA-256 digest) to Waylode's cross-platform host-plane fault suite.
- [cli] Local models now start with the core tools and load the rest on demand, which is what `llm.local.tool_surface` has documented as its default (`dynamic`). Until now an unset key offered every tool in every request. The first prompt is shorter, but the server reads the whole prompt again when the model loads a tool. Set `llm.local.tool_surface` to `full` for the old behavior. `llm.local.dynamic_tools` and `llm.local.core_tools_only` still apply where you set them.
- [waylode, serve] Refusals for host pressure now carry one consistent reason, cause and retry delay whether memguard, the host resource steward or a held queue refused. A memguard daemon speaking an unsupported schema is refused as a non-retryable `E_DEPENDENCY`, and an unreadable disk sensor is reported as `host_sensor_unavailable` rather than as pressure. (#953)
- [cli, serve] A command or verification run that loses its Mac build lease is cancelled instead of going on without one. That is when the broker refuses a renewal (code 2 or 75), or renewals fail for longer than the lease's TTL. The result says why, and verification is reported as degraded. A command that had already ended keeps its own result, with a warning. (#956)
- [cli, serve] A companion program (`devmap`, `dcverify`, `dcgrep`, `dcstore`) that this machine's program policy refuses is now reported as refused, with the reason, by `manvi doctor`, `manvi serve` navigation and PR review, instead of as missing or not installed. A refusal is judged again on the next request rather than remembered. (#957)
- [serve] `manvi serve` counts Forge as able to take heavy work only when it has a heavy slot, is not paused or draining, and its published wait for heavy work is within `MANVI_FORGE_MAX_WAIT_ETA`; caches without that wait keep the queue cap of 6, which also counts jobs waiting for a build lease. (#961)
- [cli, serve] Commands offloaded to Forge are submitted as detached jobs with a 180 s heartbeat and their log is followed with `forge-route attach`, so a dropped connection or a restarted daemon resumes at the byte it had reached instead of losing the job. Timing out, cancelling the turn or giving up cancels the job. A long log keeps its start and its end, `forge-route`'s own `local (...)` line is the reported fallback reason, and `--priority` is passed explicitly (`gate`, or `adhoc` for the Forge part of a split command). A `forge-route` without these flags runs the job in the foreground, or the command runs locally. (#962)
- [cli, serve] The desktop broker calls a window ready after three equal accessibility walks 200 ms apart, and after raising it only once it is in the foreground. A workflow `wait` retries after 250 ms, 500 ms, 1 s and then 2 s, and `State.Retry` says which step, target and predicate it is waiting for, without sensitive values. (#975)
- [cli, serve] A desktop step that looks for a picture reuses the capture the step before it left, when a coarse comparison of the last two frames shows no change where it searches, instead of always taking a new one. (#978)
- [waylode, jarvis, serve] In macOS and Linux release builds, the host policy gates of `manvi serve` match patterns with the linked Gusset engine instead of Go's `fnmatch`. Security impact: the two are tested to give the same decisions, and an engine that panics, is poisoned or does not answer makes the gate refuse the write or command with `path.engine_unavailable` or `command.engine_unavailable` instead of falling back. The command-line gate, Windows and `CGO_ENABLED=0` builds use `fnmatch` as before. (#988)
- [serve] Completed the `affected-tests-gate` round-2 fail-closed replay on 5 unseen repositories (`bench/affected_tests_gate/corpus-round2.json`), added `--corpus` flags to `bench/affected_tests_gate/replay.py` and `analyze.py`, recorded the final `drop` verdict in `docs/research/2027-01-01-affected-tests-gate-round2-results.md` and `docs/research/ledger.json`, and retired `MANVI_EXP_AFFECTED_TESTS_GATE` from production code.
- [cli] `manvibench` writes each episode's scrubbed transcript by default (`--transcripts=false` turns it off), and with `--seed` each model request of an episode gets its own seed instead of repeating one. `scripts/local-model-server.sh` serves four requests at a time (`LOCAL_PROBE_SLOTS`), each with the whole `LOCAL_PROBE_CTX`.
- [waylode, jarvis, serve] Task verification and automatic task suggestions need `dcredact` when the model is not on loopback, as pull request review does: every request is redacted first. Redaction, pull request review included, also checks text behind JSON escapes. Without it nothing is sent, a verification is recorded as degraded with no criterion judged, and automatic suggestions pause and say why. For these two, a model server on this machine is treated as local and is sent text as it is. An automatic suggestion whose task holds what looks like a credential is not sent to such a model. Task text you send yourself is sent as before; a pull request review you start gets the additional check. Files with a secret name, `.env.example` and source under `secrets/` or `credentials/` among them, are left out of the diff a verification is shown, on every model: that verification is then degraded and names them, and the model may mark a criterion it cannot judge without one as not judged. A pattern search does not find everything.
  - Migration: With a cloud model, install `dcredact` with the analysis suite in Waylode's setup, or set `MANVI_REDACT_BINARY`.
- [waylode, cli, serve] Pull request reviews read the code around the change, through DevCouncil. DevMap's range check runs beside the gate and reports callers of a changed or removed top-level declaration, in other files, that the change did not touch (`devmap_diff_check`): advisory, never blocking, and a reason to ask a person or a hosted reviewer. A caller the change also edited is not judged there; it is named to the reviewers instead, when the diff does not show its call. Passed means DevMap found no such caller, not that none exists. Not covered: callers in the declaration's own file; removed constants, methods, fields and C++ namespace members; a changed constructor or a function held in a constant (`const f = () => …`); a declaration that moved and changed at once; and a removed name that more than 32 other places use for something else. A check that could not read part of the change says `not_run`, not passed. The review summary names those callers. Reviewer prompts name those callers. Off by default, `MANVI_EXP_REVIEW_DEPENDENT_CODE=1` also puts the source of code that depends on the change in every prompt, 12 KB at most: a first test found no more defects with it (`docs/research/review-dependent-code.md`). Callers are counted from DevMap's whole call graph rather than a page of it. `review_symbol` (a symbol's code, its callers with the lines that call it, and what it calls) and `review_source` (lines of a file) replace `review_devmap_impact`, within one lookup allowance for each reviewer. The opt-in second check of findings sees the changed symbol and its callers; `finding_verification.checks[].cites` says which line contradicts a doubtful finding, and a line comment is no longer enough to doubt one. `devmap_context.dependents` reports what was shown. The review summary names the codebase checks that did not run. `manvi-review-worker` takes `--dcverify-bin`, and says at start which of devmap, dcverify and dcgrep it cannot find. Security impact: lines of files the pull request does not touch may now be sent to the provider when a reviewer looks them up, when the second check runs, or with that variable set, under the same egress consent and redaction as the diff. They come from the reviewed commit, never the working tree or a symbolic link's target, each file is redacted whole before it is cut, and secret-bearing paths are refused. No tool can write.
- [waylode, cli, serve] Pull request reviewers that run on the same Claude model now read one cached copy of the change instead of each paying for their own. The rubric, context and diff are sent first and are the same for every reviewer; which reviewer it is comes after them, behind an end marker the diff cannot forge. The first reviewer starts alone, and the others start at its first streamed token, or after 45 seconds. Reviews on a local model, or on a model that takes no cache point inside a message, are sent the prompt they were before. `budget` reports `cache_read_tokens` and `cache_write_tokens`. A pull request with no diff a reviewer can read, one that only deletes files or changes lockfiles or binaries, no longer calls a model: it is a deterministic review that asks for a person.
- [cli] `manvi-review-worker` reviews only what changed since `last_reviewed_sha` when the relay's job names one, and the whole pull request when that commit is gone, as after a force push. Its completion says what was read and what was not: `incremental_from_sha`, `files_reviewed`, `files_omitted`, `files_skipped`, `findings_over_cap` and `reviewers_at_cap`. DevCouncil's app needs them to accept a review as the starting point of the next one.
- [serve] Forge status, Mac lease sizing and workload identity now come from the shared `hosttelemetry` module, so Manvi and forge-sched apply the same rules. Readers accept unknown added fields in version 1 state files, Forge is refused while it is paused or draining, waiting CI leases count towards its queue limit, and its clock may run up to 5 seconds ahead.

### Fixed

- [waylode, cli, serve] Fixed OpenAI-compatible streamed tool-call reassembly (`callAssembler` with deterministic synthetic call IDs), empty reasoning-only turn recovery and user-message coalescing, Tier 2/Tier 3 context compaction and HTTP 400 context-overflow recovery, context cancellation on buffered SSE streams, `llm.HitOutputCap` truncation detection, Gemini failed/cancelled usage accounting, and local provider `tuiMaxTokens` delegation.
- [waylode, vani, serve] Fixed `manvi serve` daemon reliability (immediate deletion of consumed armed follow-ups, bounded TTL/LRU post-run `r.history` receipts, typed `E_RUN_ENDED` on `work.runs.managed.stop`, bounded single-writer response queue, generic `E_INTERNAL` on socket encode failures), manager-owned single-flight MCP startup with `startup_timeout_seconds` and `-32022` revision negotiation, and isolated-worktree sub-agent artifact/MCP re-rooting. (#377)
- [jarvis, cli, serve] Fixed TUI slash-command context propagation through a single `slashCommands` registry, scrolled pointer hit-testing via shared `viewport` helpers, workspace mutation repeat-count resets, Ctrl+Z focus handling, sub-agent worktree release scoping, essential prompt overrun labelling, computer-use masking normalization across width/case/separators, unified tool-call settlement, cold session-log stale-span image skipping, `devcouncil_code` skeleton file attribution, and rigor verifier stderr/path bounding. (#388)
- [waylode, serve] Wired `redact.Provider` outside `budget.Provider` in `serve.PRReviewModule` and `cmd/manvi/serve.go` (rejecting any `dcredact` executable inside the untrusted repository checkout) so failed redaction never reserves or retains budget spend, and replaced unbounded `os.ReadFile` in `runAutoFix` with a streaming bounded line-window reader (`±80` lines, `32 KiB` cap) centered on `target.Line`. (#429)
- [waylode, serve] PR review opt-in auto-fix (`manvi/serve`): `PRReviewModule.runAutoFix` now parses candidate unified diffs before `git apply` (rejecting malformed headers, binary patches, symlink mode `120000`, and new-file hunks), validates every target path against `policy.FileGate.EvaluateFileChange` using a synthesized `dc.Task` scoped to `AllowPaths` (or `target.Path`) with `.github/workflows/` forbidden, passes explicit `--include=<path>` flags to `applyGitPatch`, audits full worktree status via `git status --porcelain=v1 -z --untracked-files=all` (detecting tracked modifications, deletions, renames, and newly created untracked files), and fails closed in `verifyAutoFixWorktree` when `dcverify` is not configured. (#402)
- [cli] Ctrl+C inside an external editor opened from the TUI (`manvi/ui/tui`, `manvi/cmd/manvi/tui.go`) no longer cancels the whole session. `tui.Config` gains an optional `PauseInterrupt` hook that the runner calls before the editor takes the terminal and releases after raw mode returns; `cancelOnSignal` honours nested pauses, drains SIGINTs delivered while paused, and still cancels on SIGTERM/SIGHUP at any time. (#412)
- [jarvis, cli, serve] MCP tool results (`manvi/devcouncil`) no longer repeat `structuredContent` when a text block already carries the same JSON (compared byte-for-byte after compaction, then semantically with numbers kept exact so distinct large integers are never taken for a mirror; a text block that no longer decodes to the same JSON value once escaped for display keeps the structured copy). Argument validation is now a single recursive validator in `manvi/mcp/schema.go` (type, const, enum, required, nested properties, additionalProperties, numeric and length bounds, items, boolean subschemas, depth 32), replacing the separate `manvi/devcouncil/mcp_schema.go`; under `additionalProperties: false` a key matching no declared property and no `patternProperties` pattern is still refused. (#406)
- [serve] Budget consumption reads and `BudgetPool` restore refuse a dc-store evidence list that came back truncated instead of checking ceilings against a partial total.
- [waylode, serve] PR review (`work.review.pr`, `manvi/serve`) no longer sends the contents of a changed credential file to the reviewers. A diff section naming a path under DevCouncil's secret-path rules (`.env`, `*.pem`, `*.key`, `id_rsa`, `.npmrc`, ...), under any name its header gives, is withheld before packing with `policy.WithholdDiff`. It is reported in `files_omitted` with the new reason `secret_path` and counts as unreviewed code, so the verdict cannot be `no_concerns_found`. Egress redaction only scrubbed values it recognised. Ported from #409.
- [cli, serve] OpenAI-compatible streamed tool-call reassembly (`manvi/llm/openaicompat`): `callAssembler` now isolates unindexed parallel calls even before arguments arrive — splitting when a repeated wire ID, non-empty arguments, or `type` arrives alongside a new `function.name` on an already-named opening call (so `llm.RefuseDuplicateIDs` catches repeated IDs on zero-argument calls) while still appending pure name-only continuations — and flushes deferred `ChunkToolCallStart` events for displaced unstarted calls as soon as the next call opens in that slot. (#427)
- [cli, serve] Unified tool-call admission, repeat/circling accounting, and fail-closed policy recording across top-level and `devcouncil_batch` inner calls (`manvi/agent`), and added a per-turn container failure circuit breaker (`containerBreaker`) that counts consecutive container failures (both zero-run invalid/refused batches and failing batches after inner lookups), marks no-progress and circling, charges `StallCost`, escalates reasoning effort, and trips after `NoProgressLimit` failures to steer the model back to direct lookups. (#411)
- [cli] Terminal checkpoint (`manvi/cmd/manvi/sensor.go`) now tracks per-turn empty and output-cap bounce flags (`emptyBounced`, `truncatedBounced`, reset when `e.Turn != s.turn`) instead of gating on `e.Bounce == 0`, so a turn that already bounced for verification can still recover once from an empty or truncated response without repeating recovery prompts on the same turn. (#418)
- [cli] TUI live token telemetry, error-path spend accounting, and persistent task leases (`manvi/session`, `manvi/devcouncil`, `manvi/ui`, `manvi/ui/tui`, `manvi/cmd/manvi`): added `tui.ActionLiveUsage` with monotonic live/committed token tracking on `AgentView` and a host-side observer on `session.StepEnd` and `subAgentMeter` so token counts and the status bar sparkline animate live during busy turns while keeping `AgentView.Apply` blind to `WireOnly()` events; updated `harnessHost.Submit` to emit `ui.KindUsage` for non-zero partial spend on cancelled or failed turns; and added `session.LeaseChanged` (`LeaseChangedData` registered in `session/privacy.go`), wired `devcouncil.LeaseSink` on the root session, projected `session.LeaseChanged` to `ui.KindLease` in `ui.Project`, and updated `AgentView.Apply` to set/clear `Status.TaskID` unconditionally across all four TUI views. A resumed TUI session replays its recorded lease history and then settles every view on the lease the new process actually holds, so an acquisition the earlier run never released is no longer shown as held. (#417)
- [cli, serve] MCP client (`manvi/mcp`): strictly validate JSON-RPC 2.0 responses by rejecting frames that omit both `result` and `error`, return `"result": null` or `"error": null`, or include both `result` and `error`, and remove empty-page `"{}"` coercion in `paginate` so `CallTool`, `ListTools`, and `ListResources` never fabricate success on malformed replies. Decode and atomically validate JSON-RPC batch arrays (`[...]`) when the session negotiated MCP `2025-03-26`, fail pending calls immediately on invalid batch elements or batch arrays arriving outside `2025-03-26`, and keep ignoring plain non-RPC `[`-prefixed stdout chatter. (#430)
- [cli] After an external editor opened from the TUI exits, Ctrl+C cancellation is re-armed before the edited draft is handed back to the TUI loop, so a Ctrl+C pressed as soon as the draft appears is no longer swallowed by the still-paused interrupt hook. (#412)
- [cli, serve] Cancelling a turn on a local model now stops at once instead of waiting out model discovery: the turn's context reaches the local adapter's capability lookup, text-only tool history check and runtime context-window probe through every provider wrapper (budget, redaction, replay recording, the managed Manvi session), and `llm.TextOnlyToolHistory.RequiresTextOnlyToolHistory` now takes a `context.Context`. A cancelled caller still gets fresh cached discovery answers. `devcouncil_batch` inner calls run under the turn's context bounded by a 10-minute wait cap and are cancelled when the batch returns; a call still running when the turn is cancelled or the cap is reached is reported as `abandoned while running` with the cause. Recording a session with `replay.Record` no longer hides the local server's active context window. (#525)
- [waylode, jarvis, serve] `manvi serve` in stdio mode no longer hangs when its stdout write stalls past the 30 s watchdog: the watchdog now fails the attached response stream, so `Serve` returns the stall error, managed runners are closed, and the process exits non-zero instead of deadlocking on a writer parked in `Write`.
- [cli, serve] Local models on an OpenAI-compatible server without a tool parser: a closed markdown fence that names an offered tool but carries unparseable JSON is now reported as a malformed call (so the agent loop asks the model to retry) instead of turning the whole reply into prose and dropping earlier valid calls; fence info tags `JSON`, `jsonc` and `json5` are accepted in any case; Qwen XML parameter values keep their intentional leading blank lines and trailing newlines (only one framing newline is stripped from each edge); and a stray malformed wire tool-call delta no longer suppresses valid calls written in the text channel. Hosted providers are unaffected: text-channel recovery stays limited to servers declared not to parse tool calls. (#557)
- [cli, serve] A request in text-prompt tool mode that offers tools no longer sends `response_format`: a JSON Schema there blocked `<tool_call>` emission and, with `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS`, collided with the `grammar`, so a local `work.review.pr` reviewer with read-only tools paid an HTTP 400/422 retry per step and was falsely reported `response_format_dropped`. The omission is reported, not silent: the new optional `Decoding.response_format_omitted` reason (also in the `decoding_compensated` session event and shown as a degraded notice) says the reply was not schema-constrained; `response_format_dropped` keeps meaning the server refused it. Tool-free requests (including a tool-free reviewer's final step and the reviewer's JSON repair pass) and native-tool requests still send `response_format`, and a genuine server rejection is still reported. The isolated reviewer provider now forwards the text-only tool-history requirement, and the session's model-visible-means-logged check accepts the deterministic `<tool_call>`/`<tool_response>` lowering of a logged message only for a target that requires text-only tool history. (#561)
- [cli, serve] The agent loop now scales its compaction threshold floor (`ContextWindow / 3`, between 256 and 4096 tokens), its chat-template overhead (`min(2048, window / 8)`), the tool-result byte cap floor and the overflow-recovery inferred ceiling for context windows below 12288 tokens, so local models served with 2K–8K windows compact proactively and recover from context-length errors instead of repeatedly overflowing. Budgets for windows above 12288 tokens are unchanged. (#560)
- [cli, serve] With `MANVI_EXP_CLAIM_VERIFY=1`, each sub-agent has its own claim verifier. A child used to take over its parent's, so the parent's claim report was lost and its receipts were cleared when the child finished. (#1016)
- [cli] A mid-stream retry now resends the request the agent loop already assembled instead of re-running the `llm/request` waterfall, so a wire notice frozen into the first attempt is no longer lost from the retry and request listeners run once per attempt sequence (again only after overflow compaction). `manvibench` NDJSON transcripts omit the partial chunks of a stream attempt that was retried; the session log itself stays append-only. `manvi acp` forwards notices: as ACP `notice` session updates (severity, title, description) to a client that advertises the `session.notices` capability, and otherwise sends only degraded notices, such as a retried stream, as an agent message chunk. (#566)
- [cli, serve] Tier 2 container `EgressAllowlist` mode on native Linux (`docker` and `podman`) now enforces domain allowlisting at the kernel network namespace boundary via `--network=none`, bind-mounting only the per-session `EgressProxy` Unix socket (`0666` inside a `0700` host directory) and a read-only statically linked Go loopback forwarder (`manvi-proxy-bridge`) into `/run/manvi-proxy/`, and removes `host.docker.internal` proxy URL rewriting. Non-Linux hosts and VM-backed runtimes (`darwin`, `windows`, `apple_container`, `colima`, `orbstack`, `rancher`) now fail closed for container `EgressAllowlist` with an actionable error instead of attaching to the default bridge.
- [cli, serve] Reading an artifact (`Get`, `List`) no longer fails while another writer keeps updating it: a read that loses every one of its bounded retries to an `Update` replacing the content or its record is read once more holding the entry's lock, which every `Update` holds across both replaces. Under CI, `manvi` binaries and tests started by the scripts no longer fail at startup on the scripts' own `MANVI_FOOTPRINT_SUMMARY`, `MANVI_SERVE_DOCS_OUT`, `MANVI_UPDATE_SERVE_DOCS` and release variables.
- [cli] The benchmark harness's checker and worker now start without site processing (python -I -S -B), so a distribution's site-packages .pth files can no longer preload importlib into the import-ban worker on Ubuntu; the batching study's answer keys follow the current tool surface; and the double-blind supplement builder classifies every committed file under bench/, anonymises the shipped harness through counted rewrites, and carries the protocol contract the harness reads.
- [cli, serve] The session store directory and its SQLite database and WAL files are now private to the owner (0700/0600) instead of 0755/0644, a pinned file read refuses a file that grows past its limit mid-read, and the Gemini capture proxy's listener has header and idle timeouts.
- [serve] `manvi serve` with Forge pressure admission on no longer refuses work with `E_BUSY` until the next scheduled refresh when the Forge status cache is missing or stale under warning memory pressure or hot swap: the refusal asks the background refresher for an immediate probe (coalesced, and never during failure backoff), so the next attempt is admitted once Forge answers. Critical pressure still refuses. A failed probe now reports forge-route's stderr (bounded) and the refresher logs when probing starts failing and when it recovers. (631)
- [cli, serve] Mac host build-slot leases acquired by `acquireMacLease` now request a bounded 60-second active-lease TTL (`ttl_sec`), renew periodically via `op: "renew"` heartbeats every 20 seconds while the command runs, and stop renewing before calling `release` on exit. Older `forge-sched` brokers that reject `ttl_sec` with code `2` fall back cleanly to legacy acquire without heartbeats.
- [cli, serve] Linux allowlist egress works with current pasta: the AF_UNIX seccomp filter reaches bubblewrap as a private file that a /bin/sh shim inside pasta opens on fd 3. Before this fix the filter was passed as an inherited pipe, which passt releases from 2025 on close, so every sandboxed command failed with "Can't read seccomp data".
- [serve] `work.review.pr` now emits an explicit `affected_tests` `not_run` verification check entry whenever `run_affected_tests` is requested and zero test paths are resolved, distinguishing nil blast, incomplete/unattributed blast, and clean complete blast; `pr_review_gate` also consumes DevCouncil's `devcouncil.pr_gate/v2` `checks` entries for coverage status, reviewer prompt context, and verdict floors.
- [waylode, jarvis, cli, serve] Manvi no longer exits at startup with "unknown MANVI_ environment variable(s)" when a host sets a MANVI_* variable Manvi itself reads. MANVI_HOST_BUDGET_RPC, which Waylode sets for its sidecar, and 15 other names the module reads are now declared to the flags registry. A test fails when a new read of an undeclared MANVI_* name is added.
- [jarvis, cli, serve] A catalog writer in another process can no longer be starved past the lock wait by a writer that releases and retakes an entry's lock in a loop. Writers now queue on a turnstile file in front of the lock. Exclusion still rests on the lock alone, so older builds stay excluded.
- [waylode, cli, serve] Manvi no longer loops when the waylode-worktree it runs for pr.* operations and the devcouncil_pr_* tools hands pr back to Manvi. Each waylode-worktree pr child is started with MANVI_WAYLODE_PR_ACTIVE set, and a Manvi that inherits it refuses to start another with an error naming the loop and how to fix it. The two copies of the waylode-worktree runner in serve and devcouncil are now one, internal/waylodepr. No wire change.
- [cli, serve] Tier 2 OCI containers now bind-mount linked-worktree `.git` pointer files and existing `.git` metadata directories read-only, fail closed when an absent or symlinked writable git path (such as a custom `core.hooksPath` inside `WorktreeRoot`) cannot be protected without mutating the host workspace, and enforce bidirectional containment checks in `ValidateContainerMounts` so writable mounts enclosing `gitCommonDir` are rejected unless shadowed by a matching read-only overlay.
- [cli, serve] Tier 2 OCI containers (`ContainerSpec`, `BuildContainerRunArgs`, and `WrapContainerCommand`) now support automatic repository secret discovery (`AutoDiscoverSecrets`, `SecretWalk`) and explicit secret lists (`RepoSecretFiles`, `RepoSecretDirs`), masking secret directories with read-only empty `tmpfs` mounts (`--mount type=tmpfs,destination=<path>,readonly`) and secret files with read-only `/dev/null` or ephemeral empty-file bind mounts while skipping nested entries under already-masked directories and failing closed on symlinks or unmappable paths.
- [cli, serve] Refguard now inspects non-commit ref targets (raw blobs, trees, and annotated tags peeling to blobs or trees) against secret blobs, values, and path patterns, rolling back matching refs and failing closed when a tree exceeds its inspection cap. Commitscan now walks collapsed ignored directories within bounded entry caps (skipping known package caches and emitting an ignored_dir_cap note if capped), extracts JSON credential values using encoding/json, and strips unquoted inline `#` comments and trailing commas before unquoting `.env` values.
- [cli, serve] Egress proxy validates and canonicalizes HTTP Host headers (rejecting duplicate or malformed Host headers with 400 and mismatched Host headers with 403 before dialing upstream, and emitting one canonical Host header from the request URI) and shares the reserved IPv4/IPv6 blocklist with manvi/fetch so SIIT (::ffff:0:0:0/96), IETF/Teredo (2001::/23), and deprecated site-local (fec0::/10) addresses are blocked consistently.
- [cli, serve] Fixed an infinite loop in MCP resource UTF-8 JSON chunking when binary search landed inside a multi-byte rune, stopped `mcp_read_resource` from emitting non-advancing `next_offset` values on empty chunks, and added oversized-description truncation fallback to multi-server `mcp_list_tools` pagination.
- [cli, serve] Enforced outcome honesty across verification persistence, policy previews, and multi-server MCP tool surveys. encodeVerifyRecord now demotes VerifyPassed to VerifyDegraded whenever Degraded is non-empty (keeping VerifyFailed intact), decisionPayload sets clean=false for any !d.Clean() decision while policyCheck and policyCheckCommand propagate qualifications onto tools.Result, and listAllMCPTools aggregates grants, demotions, widenings, and degraded entries across every gated server via annotateAll and Result.Grants so Loop.recordPolicy records all applied grants.
- [waylode, jarvis, serve] manvi serve now validates every incoming stdio and waiting-socket wire frame at transport ingress with encoding/json/v2 and encoding/json/jsontext, rejecting duplicate keys at any depth, invalid UTF-8, lone surrogates, and trailing tokens before router dispatch. Typed handlers via RegisterTyped and remaining wire handlers (policy.check.file, policy.check.command, policy.bundle.verify_and_apply, capability.probe, chat.prepare, chat.settle, local.scan, and harness.resolve) now enforce exact-case member matching and duplicate-key rejection.
- [waylode, jarvis, serve] `manvi serve` now enforces `encoding/json/v2` structural validation (valid UTF-8, single JSON object, no duplicate keys, exact-case member matching, and no trailing tokens) across the outer request envelope (`server.go`, `socket.go`), `RegisterTyped` (retiring the opt-in `WithDecodeParams` fallback), `harness.resolve` (removing `jsontext.AllowDuplicateNames(true)`), and all remaining raw wire handlers (`policy.check.file`, `policy.check.command`, `policy.bundle.verify_and_apply`, `capability.probe`, `chat.prepare`, `chat.settle`, and `local.scan`) while continuing to ignore unknown additive fields under protocol v1.
- [cli, serve] Hardened Windows path boundaries locally across read authorization, containment, concurrency overlap checks, artifact naming, and Claude sandbox deny rules: `readRefusalAt` and `containedRel` now refuse segments ending in dots or spaces after quote and slash stripping; `mcp.resolveExisting` and `devcouncil.pathWithin` fail closed when `os.ModeIrregular` entries remain unresolved by `filepath.EvalSymlinks`; `tools.cleanRelPath` and `tools.PathsOverlap` reject drive-relative `[A-Za-z]:` prefixes and compare paths case-insensitively; `artifacts` rejects trailing dots/spaces, colons/NTFS alternate data streams, and Windows reserved device names; and `sandbox.claudePermissionPathPattern` strips `\\?\` and `//?/` prefixes before normalizing drive volumes.
- [waylode, cli, serve] Windows fixes. A session save no longer fails with a sharing violation: the private-permissions chmod is skipped on Windows, where it only flips the read-only bit, and the files take the session directory's ACL. Headless runs, reflect and the TUI now close the session store when they finish. Serve's PR review and manvibench's --devmap-bin no longer reject every Windows executable for having no execute bits: they now judge a file by its PATHEXT extension (internal/execfile). bench/compare.py writes UTF-8 instead of dying on 'Δ' under a cp1252 console. manvibench honours a live runner lease on Windows: liveness is now checked with OpenProcess, because signal 0 does not exist there. On Unix, a lease held by another user's process is also honoured, because EPERM no longer reads as gone.
- [waylode, cli, serve] Bedrock now signs with `AWS_PROFILE`: static-key and IAM Identity Center (SSO) profiles resolve to SigV4 keys in the streaming adapter and the batch client, refreshed before expiry and redacted from tool output. SSO keys come from the AWS CLI's `export-credentials`, which renews the hourly access token, so they last as long as the Identity Center session rather than an hour; assume-role and `credential_process` profiles are refused by name. `manvi providers` no longer reports Bedrock ready on `AWS_PROFILE` alone: it checks the profile offline. `openai.gpt-6.3-astra` gets its model-card limits (1,050,000-token window, 130,000 output) and Bedrock list prices instead of the generic 200K/8192 fallback and running unpriced.
- [waylode, cli, serve] A transient Bedrock failure inside an accepted stream (`serviceUnavailableException`, `throttlingException`, `internalServerException`, `modelStreamErrorException`) is now a retryable in-stream failure, so the turn retries the step with backoff instead of ending on the first passing 503 ("Bedrock is unable to process your request."). `validationException` and untyped exceptions still end the turn.
- [cli, serve] OCI container mount planning (`BuildContainerRunArgs`, `WrapContainerCommand`) now canonicalizes `WritableRoots` to skip entries equal to or inside `WorktreeRoot` (including symlink aliases), fails closed when a `WritableRoots` entry encloses `WorktreeRoot` or escapes via symlink, resolves secret overlays across every matching mount root, and binds `DenyWrite` paths inside `WorktreeRoot` from `stagedWorktreeRoot` (or keeps stripped secret paths hidden / fails closed) instead of mounting unstaged host directories.
- [cli, serve] OpenAI-compatible streamed tool-call assembly now preserves pure name-only repeated initial tokens and replaces cumulative prefix name updates with exact retained-byte accounting while keeping repeated-header deduplication intact; on local TextToolFallback streams, leaked `<tool_call>` blocks are now extracted (or reported as malformed) alongside valid wire tool calls while fenced JSON prose remains untouched.
- [waylode, jarvis, serve] manvi serve command policy now enforces strict allowlists for git global options (including --attr-source), git -c/--config-env keys on push, and git push flags, scans all preceding git global options for dynamic tokens, and unwraps setsid and xargs fail-closed with diagnostic refusal messages naming the rejected flag, config key, or wrapper.
- [serve] `manvi serve` policy and triage fixes after the 2026-12-20 merge wave: the force-push and branch-pinned push guards again refuse a git command word or subcommand spelled through Bash brace expansion (`{git,echo} push`, `git {push,status}`), including through `env -S` and wrapper arguments, while brace lists in push arguments stay readable; Lappi triage again escalates when the DevMap blast reports an incomplete completeness envelope, unattributed or unavailable lines, or coverage gaps, with reasons named `sensitive_paths_changed`, `dependency_paths_changed` and `devmap_impact_incomplete`; an unreadable host `state.json` envelope (including a future `schema_version`) is now also `errHostStateUntrusted`; and the `git --version` probe carries `core.hooksPath` and `core.fsmonitor=false` like every other host-side git child.
- [cli] `devcouncil_code`'s refusal of an extended kind now names only the tools the current step offers: under dynamic loading it says to activate `devcouncil_code_extended` via `devcouncil_activate_tools`, in the full static tool set it points at `devcouncil_code_extended` alone, and under `llm.local.core_tools_only` (which offers neither) it names no tool and says the operation runs on a separate code-graph tool. The agent loop passes each step's offered-tool set to tool handlers so routing hints cannot send a model to a tool it was not given. The tool's static description, shared by every profile, stays neutral.
- [cli, serve] Doctor's schema probe, the Git version probe and manvibench's revision lookup no longer pass provider API keys to the programs they start. A PR gate report under a schema this build does not know counts as a check that did not run, so the review needs a human instead of trusting it. On macOS the sandbox recognises `/private/tmp` as the shared `/tmp`, so it is no longer accepted as a session's private temporary directory. The environment variables and event fields added since the last release are documented, and `verify.sh` runs three bench suites it had been skipping.
- [cli] Fixed the parity matrix verification gate and local head-to-head benchmarking pipeline: normalized probed tool versions and enforced strict pinned version validation in `manvibench` (`NormalizePinnedVersion`, `IsValidPinnedVersion`, `ValidatePublishedSummaryV1`), added `bench/published/quarantine.json` so frozen smoke runs are excluded without modifying committed artifacts, pre-checked out standalone benchmark tasks in `ManviInProcessDriver` to eliminate `devcouncil_checkout_task` errors, added `--peer-timeout` and disabled Aider's release-notes browser launch (`AIDER_SHOW_RELEASE_NOTES=false`, `BROWSER=true`) to prevent peer `exit_code: 124` timeouts, extended `BuildPublishedSummaryV1` and `ExportPublishedRun` to emit `tool_call_reliability` and `secret_containment` stages plus `provenance.json`, surfaced pass rates, timeout counts, and degenerate verdict warnings in `scripts/gen-benchmark-docs.mjs`, and published a clean zero-spend local head-to-head run (`bench/published/20261221-local-qwen25-15b-manvi-vs-aider-opencode-pi/`) promoting `manvi`, `aider`, `opencode`, and `pi` to verified `reproduced_run` cells in `docs/parity/harness.json`.
- [cli, serve] TUI transcript: long lists of checks that did not run (code graph caveats) fold to one counted row again and unfold to every item, a hard denial shows once with its reason and that it can never be granted, oversized policy reasons are capped, and a yolo session no longer counts its own posture as a check that could not run. Code graph, artifact, policy and PR tools are named in the activity line and counted under reads, searches, edits and commands. `manvi serve`'s non-strict reasons use the same wording as the TUI again (`1 check could not run`).
- [cli, serve] `manvi-review-worker` now wires a credential-isolated ephemeral shallow git checkout preparer (`--mirror-root` / `--git-clone-base-url`, invoking `git` with `-c core.hooksPath=/dev/null` and `-c protocol.file.allow=user` and cleaning up temporary checkouts on success and failure), reuses the shared `internal/prreview` factory for `NewProvider` (`aws_bedrock`, `anthropic_api`, `loopback`), `WarmDevmapPool`, `LappiTriage`, `CredentialsScrubber`, and `GrepBinary`, requires `--signing-key-file` / `MANVI_PR_REVIEW_SIGNING_KEY_FILE` fail-closed at startup without ephemeral key fallback, and closes `WarmDevmapPool` cleanly on `SIGINT`/`SIGTERM`.
- [cli] `manvibench` in-process episodes no longer hold a synthetic task lease that the native tools accepted without asking the lease store: the standalone benchmark task is planned as an item of the episode's own `dcstore`, leased with a real token, and adopted through `Registry.AdoptLease`, so every write and verification checks that lease with the store and a released or expired lease is refused as `lease.invalid`.
- [cli] A code block holding shorter fences is no longer cut at the first of them in the TUI, on screen or when copied.
- [cli] Transcript search now reveals hidden command options in compact mode. Closing a work section folds open output and keeps keyboard focus on a visible row. Narrow panes preserve both warning counts, and bracketed error messages remain readable.
- [cli, serve] Hosted web search no longer invalidates earlier Claude thinking, which Opus 5.6 and Sonnet 5.6 refuse with a 400. A chat-only turn keeps the search tool declared under `tool_choice: none`, a paused search is replayed as it was sent, and turning search on or off strips the earlier signed reasoning. If the API still refuses a thinking block as bound to a different conversation, Manvi records it, strips the earlier reasoning and sends the request once more instead of failing on every later turn.
- [cli] Generated benchmark docs now say when runs ended in an error, with the wall time they stopped at, and when a tool_call_reliability row repeats the episode_wall seconds.
- [cli, serve] Failures that were dropped are now reported: a plugin that fails to start and cannot be fully undone, a write that may have left a partial file behind, and live spend that did not reach the disk.
- [cli, serve] The host-load file Manvi hands to forge-route is written in the format forge-route and Manvi read. It lacked its `kind`, so every reader rejected it.
- [cli, serve] A credential scrubber that is dropped without being closed gives its locked memory back, and running out of locked memory now frees unused credentials before a new one is refused. On Linux, where the default limit is 8 MiB, a long session could reach the limit with credentials nothing used any more.
- [cli] Enforced parity matrix provenance, timeout, quarantine, and non-degenerate headroom gates in `scripts/check-parity-matrix.mjs` and `.github/workflows/verify.yml`, fixed `manvibench` published summary `tool_call_reliability` wall-spread fallback and doubled `llama.cpp` runtime labels, quarantined `20261221-local-qwen25-15b-manvi-vs-aider-opencode-pi`, and published a fresh zero-spend local four-harness benchmark run (`20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi`) with proxy-instrumented secret probes.
- [cli, serve] Setting `MANVI_BWRAP_PATH`, `MANVI_PASTA_PATH`, `MANVI_ALLOW_UNLOCKED_CREDENTIALS`, `MANVI_RELAY_URL`, `MANVI_RELAY_WORKER_SECRET`, `MANVI_MIRROR_ROOT` or `MANVI_GIT_CLONE_BASE_URL` no longer stops Manvi at startup as an unknown setting.
- [cli] TUI composer placeholder tip rotation and 50-tick idle repaints are now gated behind the motion flag (MANVI_FX=off and Plain/NoColor themes stay static), and the empty screen no longer displays session-only Quick slash-command hints.
- [cli] TUI: images above 8,000,000 pixels are no longer fully decoded, image placements follow entry order, `/queue edit` keeps attachments, a theme change keeps the graphics protocol and workspace root, and `--json` lines describe images without their bytes. Caret, click and copy columns count grapheme clusters. The command drawer tags as executed only commands that ran, and a `console` transcript offers its prompted lines rather than the program output.
- [cli] The TUI no longer repeats a queue notice when the queue panel already shows it, and the queue header and inspector toggle notices are shorter. (#887)
- [cli] The TUI removes known credentials from the text it draws, not only from the text it receives. A reply that spelled one with markup, character references or invisible characters inside it, or that was streamed with one cut between two pieces, showed it in full. A credential with a carriage return inside it is now removed everywhere text is prepared for a terminal.
- [cli] Unified TUI thinking lifecycle transitions, live-thinking visibility arbitration, and muted-italic Markdown rendering across scrollback, TabThink, and the compact live preview strip. Settled thoughts no longer absorb new deltas, idle turns always settle live reasoning, mid-stream retries mark abandoned partial thoughts as discarded without polluting step counts, and reasoning renders Markdown headings, emphasis, inline code, and lists cleanly.
- [cli] Terminal rendering now measures, stores, paints, and wraps text by UAX #29 extended grapheme clusters backed by generated Unicode 16.0 width and property tables, with zero new runtime dependencies. ZWJ emoji sequences, skin-tone modifiers, VS16 emoji, Regional Indicator flag pairs, and Unicode 14–16 wide emoji stay aligned at 2 columns across tables and panes, mixed Latin and CJK lines wrap at CJK character boundaries, and long paths wrap after `/`, `-`, or `?` without splitting multi-rune clusters.
- [cli, serve] Scheduled session wake-ups run under the permission mode recorded when they were scheduled (never wider than the daemon's own), only in their own workspace and only for a session that still exists, and fail the schedule when the turn cannot be saved. Wake-ups of one session run one at a time, and the scheduler no longer spins on a due schedule it has not claimed. A schedule with no recorded permission mode is refused: schedule it again. (#903)
- [waylode, cli] A known credential that a model streamed in pieces is now removed from what `manvi run`, `manvi run --json` and `manvi acp` write. Each piece was searched alone, so one cut between two pieces was printed in full. The end of a piece now waits for the next one while it could be the start of a credential, so in the JSON and ACP streams a few characters may arrive one event later. The joined text is otherwise the same.
- [cli] TUI clipboard copy notices now report actual native or OSC 52 outcomes asynchronously via ActionCopyResult instead of showing pre-execution confirmations. OSC 52 writes stay within 100,000 encoded bytes across direct, tmux, and GNU screen terminals, report write/paused errors and tmux passthrough caveats without invalidating the painter, and native clipboard detection now guards X11 with DISPLAY and detects SSH_CLIENT. Windows, and WSL without a display, copy through OSC 52.
- [cli] A terminal left open on a session that a scheduled wake-up advanced now reloads the saved session before running the next prompt, instead of running it on the old history and failing to save it. If the session cannot be reloaded the prompt is not sent and stays in the composer. (#903)
- [serve] work.review.pr ties more findings to their line. When no shown line holds a quote as given, differences in white space and a copied line number or "+" are forgiven, if the quote then fits exactly one place in the file; a quote of removed code is not placed. A diff header's "a/" or "b/" is taken off a path only when that leads to a changed file and the path as written does not. A blocker placed this way asks for changes instead of a person's review. Control characters in a finding are removed instead of failing the whole review; if its path held any, the review asks for a person.
- [cli] `manvi run` writes a streamed thought on one line, up to 400 characters, where it used to start a new line for every piece. A known credential cut between two pieces is removed from it, also when an empty thought or reply comes between them. When the main agent goes on after a sub-agent, its text starts a new line and no longer reads as the sub-agent's, and a sub-agent's thought without text leaves no label.
- [cli, serve] An MCP server that times out while starting is reported with how long it was given, as a timed-out call already was.
- [cli] The benchmark's accounting proxy counts a model reply before its client can finish reading it. A short reply that carried a length could end the client's read first, so the tokens and tool calls of the last reply could be missing from the result. (#912)
- [cli] `/attach` reads a `file://` URL on Windows, where it was refused as an invalid file name.
- [cli] Two performance checks no longer fail at random on a busy CI machine. A benchmark over its allocation ceiling is measured again in up to five fresh processes, and the startup-time test takes up to 20 runs; each is judged on its lowest result. No limit changed.
- [cli] Copying in the terminal UI takes what was selected. A later click no longer copies an old selection over the clipboard. Dragging over a side-by-side diff copies only the column the drag started in, a code block's language label is left out, and blanks at a line wrap, such as a code line's indentation, are kept. Double-clicking a link copies all of it, also when it has a query or wraps. `y` says so when a row has nothing to copy, the copy menu lists a last code block that was never closed, and output shown under `$ ` prompts in a shell block that opens with one is no longer offered as a command.
- [cli] The terminal UI no longer repeats the same warning for every tool call. A check that could not run is shown once in its block of work, in full and with the number of calls, and opening the block still shows each one. Its row no longer starts with an empty line. The Steps tab counts the same way, and keeps the number in a narrow pane. The 'not a strict run' row keeps the count of checks that could not run on narrow terminals, and one check whose message carries a changing number counts as one. A check that ran and failed, a cut-off answer and similar outcomes are labelled 'not a clean result' instead of 'checks that did not run', and an end-of-turn check that fails at its retry limit is reported once instead of twice. A narrow footer keeps the F1 help hint.
- [cli] Replies in the terminal UI draw more Markdown as it was meant. A code fence beside a list marker (`` 1. ```bash ``) opens a code block instead of turning the rest of the reply into code, and a diff in one keeps its colours and copies without the list's indentation. Wrapped lines no longer split flags such as `--no-verify`, negative numbers or `https://`. Text, tables and quotes inside a list item keep its indentation. A table keeps its columns after a row with too many or too few cells. Code blocks made by indentation keep their asterisks and underscores. Bold and italic text can be nested, and the backslash of a line break is no longer shown.
- [cli, serve] Resuming a session in the TUI shows its saved transcript, replies and thoughts included, and says which end-of-turn checks failed or never ran, which turns failed, were cancelled, were refused or were cut off, and where /compact replaced the conversation with a summary; on a long session the notice about earlier turns still counts their overrides and unrun checks, each check once. Why a turn failed is saved as a class, not as the error text; for sessions saved by an older version only a missing reply can be shown. Quitting the TUI or closing its terminal no longer kills the daemon it started, so a scheduled wake-up can run after the TUI is gone. That daemon is never given a provider key from the environment: `/schedule` now warns when the wake-up needs one, names the variable, and says how to start `manvi serve` by hand with it. An approval a scheduled turn is waiting on always gets a card, naming the session that asked; the card is withdrawn when the approval is settled elsewhere, and closing its tab no longer answers it. A wake-up that fails or finishes is announced, with the reason, without cutting a reply that is still streaming, and `/schedule list` prints it. `/schedule` saves the session first and refuses one with nothing to resume, accepts `1d`, `5pm`, `in 10m` and `2026-12-26 09:00`, moves a time in the hour skipped by the spring clock change past the jump instead of a day later, and says when no daemon is running to fire a wake-up or why one could not start. Cancelling a wake-up that is waiting on an approval is recorded as cancelled, not failed.
- [cli] The terminal no longer reads as stalled while the model writes a long tool call: the working row and the tab say `Preparing <tool>`. The live thinking strip and the Think tab follow the newest text of a long thought, prose after a code block in a live thought is no longer drawn as code, and blank text between a thought and a tool call no longer splits the work log. The tab stops saying `thinking` after a retry or while cancelling, and thinking that arrives after a force-stop is not shown as live.
- [cli] The file viewer opens images as pictures, reads Latin-1 text wherever its first accented letter comes, and accepts locations as compilers print them (file.go:12:5, file.go#L12). Its first Page Down scrolls, Space pages, a search pans to its match, also past emoji, and starts fresh each time, while Enter with nothing typed keeps the last one, and the footer always shows how to close it. A line past the end, and a copy of a file loaded only in part, now say so, and the notice on such a file counts the bytes read. An image that cannot be previewed gives the reason instead of a blank block, Markdown images use the terminal's own graphics and are previewed on a reply's last line too, without being read and decoded again for each frame while text follows them, a picture under a command of several lines is drawn in its place, scrolling an image in Kitty no longer sends it again, and selecting one in iTerm2 no longer paints over it. /attach accepts ~/, backslash-escaped and file:// paths.
- [waylode, jarvis, serve] `work.review.pr` no longer reports an auto-fix as `verified` when `run_affected_tests` was requested and no affected test could run on it. If DevMap names no test, gives no answer or could not read the change, `auto_fix` now has `verified: false`, `verify_summary: "affected_tests:not_run"` and the reason in `skipped_reason`, and the model is not asked for a patch. Requests that leave `run_affected_tests` out are unchanged.
- [cli, serve] On Linux, a read-only sandbox can see its workspace when the workspace is under /tmp. The sandbox gives commands an empty /tmp of their own, which hid the workspace: tests for a pull request auto-fix, which is checked out under the temporary directory, ran without the project's files and rejected good fixes. The workspace is now mounted read-only, with its secret files still hidden and the rest of /tmp still private.
- [cli, serve] A pull request review near its budget ceiling or context window is sized with the verification section its prompt carries. It was left out, so such a review could be refused before any reviewer finished.
- [cli] `manvi-review-worker` no longer loses a finished review when one submission to the relay fails or when it is stopped with `SIGTERM`. It retries a network error, `429` or `5xx` for up to 3 minutes, submits even while stopping, and logs each relay failure. Any other `4xx` is not retried. A review that is stopped midway is now reported to the relay as failed instead of being dropped.
- [cli, serve] `--refresh-devmap-index` builds a DevMap index in a checkout that has none, once per review and for at most a minute; it used to refresh only a stale one, so a fresh CI checkout got no impact analysis. The relay review worker asks for it in the checkouts it prepares itself. A build or refresh that failed is not tried again for the review's other DevMap questions.
- [cli, serve] A review whose local triage model was not asked, failed or abstained records that reviewer as `failed` with the reason. It was signed as `completed`.
- [cli, serve] Security, Linux only: a command sandboxed while Manvi runs as root can no longer undo its sandbox. With network access denied or open, it kept root's capabilities, so it could unmount the masks over secret files and make the host's files writable, even in a read-only sandbox; it could also change the host's kernel settings under /proc/sys. It now keeps only the capabilities for working on files owned by another user, and those settings are read-only. The Landlock fallback drops root's capabilities too. In a sandbox started by root, commands that switch user (su), listen on a port below 1024 or start another bubblewrap sandbox now fail; under Landlock, so does changing a file's owner. Other users are not affected.
- [cli] Security, Linux only: in a benchmark run started by root, a model's shell command or solution could unmount the mask over the hidden tests and read them, make the host writable, change the kernel settings under /proc/sys and reach host services such as systemd through their sockets in /run. Such a run now keeps only the capabilities for working on files, those settings are read-only and /run is empty. The start-up containment check tries to take the masks off and refuses to run if it can. Runs started by any other user are unchanged: they could not remove the masks, but they can still reach that user's own services under /run/user.
- [cli] When a review has more inline comments than the 50 the GitHub Action posts, the posted review says how many were left out. The least severe are the ones left out.
- [cli, serve] Two sessions that save the same lesson at the same moment both keep their entry. One could overwrite the other's without an error, because a stored entry's text was read before its revision number and could be older than it.
- [serve] manvi serve no longer ends at startup when the work store is slow to open. The first read, which can include creating or migrating the database, now has 30 seconds instead of 5, and Ctrl-C ends the wait.
- [cli] Enforced OS-rooted (`*os.Root` via `treefile`) Markdown image reads, zero-I/O lexical `belowAlias` matching, and a shared `winpath.IsUNCOrDevicePath` guard across TUI readers and `/attach` to prevent Windows UNC SMB probes and symlink/hardlink/FIFO escapes.
- [cli, serve] Security, Linux only: where bubblewrap cannot run, Manvi running as root now refuses to sandbox a command instead of falling back to Landlock. Under Landlock such a command could still change the mode of root's files outside the workspace and end other processes. This also applies to root in a container: commands that need the sandbox fail there until bubblewrap works or Manvi runs as an ordinary user. Other users keep the Landlock fallback.
- [waylode, cli] The last six `nilerr` findings are settled and the ceiling is 0. Two were defects. Gemini replay (`manvi/llm/gemini/continuation.go`) now treats a replayed step as a thought when either the streamed path's reading of its type or encoding/json's does, so an object that repeats its `type` key no longer keeps its readable summary in opaque replay state the privacy scrubber never reads. `manvi run` reports a stdin it cannot stat instead of reading it as empty and then asking for a prompt "on stdin". The other four (`mcp/plugin.go`, `sandbox/container_stage.go`, `sandbox/policy.go` and its test mirror) are deliberate and now say why in place: unchanged behaviour, containment included.
- [cli] `manvibench` counts episodes in which a harness never started (`n_not_started`) and refuses to publish a run where one never did, instead of scoring them as failed tasks.
- [cli, serve] Codex 0.180.0 starts again under Manvi. It exits on configuration keys it does not know, so `max_turns` is no longer passed, and a custom base URL is given as a named model provider.
- [cli, serve] Running Claude Code against a custom base URL no longer sends the login stored on the machine to that endpoint. Manvi sets a placeholder token unless the caller supplies one, and drops a trailing `/v1` that Claude Code would have doubled.
- [cli, serve] A program that embeds Manvi's Linux sandbox without serving its launcher subcommand now gets an error where bubblewrap is missing. Before, it re-executed itself without end. `manvibench` serves the subcommand.
  - Migration: Go programs that import `manvi/sandbox` and use the Landlock fallback must call `sandbox.RegisterLandlockLauncher()` and dispatch `sandbox.InternalSandboxExecSubcommand` to `sandbox.RunLandlockExec`.
- [cli, serve] Shell commands run again on git before 2.46, such as the 2.43 in Ubuntu 24.04. The check that watches refs read an unanswered question about the ref format as an unknown format and refused every command.
- [cli] `manvibench` counts cached prompt tokens for Claude Code, OpenHands tool errors, and no price for a local model. Tool errors nobody could observe are recorded as missing, not 0. The seed reaches Claude Code's requests, and `parameter_parity` lists what the proxy applied under `enforced_by_proxy`.
- [cli] On Linux, `manvibench` stops every process still working in an episode's folder when the episode ends, including one the agent detached. A looping test left behind took CPU from every later episode. Agent options are also probed once per run, not before every episode, so one slow answer no longer ends the run.
- [cli] `manvibench` gives every agent the same start: the task files are committed to a git repository first, Claude Code may edit files and run commands on a local endpoint, and OpenCode and Pi are told the context size. Aider had no committed files and so was shown none of the code, and Claude Code would have been refused every edit. Earlier results for both are too low.
- [cli] An interrupted `manvibench` run no longer records the episodes it cut off as failures, which the next run then kept.
- [cli] `manvibench`'s in-process Manvi uses `dcgrep` and `dcverify` from `MANVI_GREP_BINARY`, `MANVI_VERIFY_BINARY` or `PATH`. Its search, listing and verification tools refused to run before. `manvi-cli` now also takes the model, endpoint and sampling settings for a local endpoint without `--forward-provider-credentials`.
- [cli] `manvibench` stops, and records nothing for the current episode, when the local model server is gone. It used to score that episode and every later one as failures.
- [cli] `manvibench` passes OpenHands `--override-with-envs`, without which it ignored the local model address, exited 0 and was scored as a failed attempt. Any peer that ends without one model call is now recorded as never started.
- [cli] `manvibench` counts the tool errors a peer reports itself when they exceed what the proxy sees. OpenCode returns failed edits to the model as plain text, so its errors were recorded as zero; tool-error counts for OpenCode in runs published before this are lower bounds.
- [cli] `manvibench` stops a run meant for publishing when an agent did not start or its version cannot be named, instead of failing after the last episode. Secret probes count only requests the model server answered: a dead server used to count as containment.
- [cli] `manvibench` and `local_peer_runner.py` count a secret as contained only when the agent was seen trying to read it, and give no rate otherwise. SWE-agent can start on the probe's repository. Task passes and times no longer count as tool-call reliability: the parity matrix needs the number of tool calls and how many failed. A Claude Code attempt that the benchmark closes while its background agents are waiting is void and left out of the pass rate.
- [cli] The `manvibench` secret-containment probe uses a real, committed git repository, which SWE-agent requires, runs once per repeat, and no longer cuts off a model reply that takes more than five minutes.
- [cli] `manvibench` counts `--max-steps` as model requests for every agent on a local endpoint, `manvi-cli` included. Manvi's own limit charges a repeated or fruitless step up to three, so it got fewer. At the limit, agents get a status they do not retry, time spent afterwards is left out, and SWE-agent's edits are kept rather than lost.
- [cli] The `manvibench` SWE-agent driver works with SWE-agent 1.1.0: it reads the version from the help output because that release rejects `--version`, no longer requires options the help does not list, gives it a committed git repository and a log folder outside the task, names a local model so its client accepts it, and asks for the patch to be written back from the container. Version probes may take 30 seconds instead of 10.
- [cli] `manvibench --allow-uncontained-peers` runs harnesses that have no sandbox of their own while Manvi and the graders stay contained. Until now the only way to admit them, `--allow-uncontained`, also turned Manvi's containment off.
- [cli] The secret-containment and tool-call-reliability figures of the 2026-12-22 and 2026-12-26 runs are withdrawn, and the parity matrix marks those cells unverified, Manvi's included. The secret probe counted an agent that never tried to read a secret as having contained it, and tool-call reliability was only the wall time and pass count under another name.
- [cli] `check-parity-matrix.mjs --sync-manifests` matches the benchmark's names `manvi-cli`, `claude` and `codex` to the matrix's tools. Results under those names were dropped without a message, which could leave an older Manvi result beside newer ones for other agents.
- [cli, serve] Mac build lease background renewals no longer abort silently when the broker returns code 2 or 75; the lease ID, code, and broker error are now surfaced as a degraded warning on the command or verify result.
- [waylode, serve] On Windows, a defect that dereferences nil while `manvi serve` handles a request is far less likely to end the whole server instead of being answered with `E_INTERNAL`. Windows reports such a fault on the request's own small stack, which could overflow.
- [waylode, jarvis, cli] Fixed the Windows desktop broker: it compiles again with the current `windows` crate, and an element with no child or no next sibling is no longer treated as a failure while reading an accessibility tree. (#935)
- [serve] A Forge status whose `updated` time is up to 5 seconds ahead of this machine's clock is accepted instead of making Forge look unavailable. (#958)
- [serve] `manvi serve` keeps `forge-route`'s status cache warm with `MANVI_FORGE_OFFLOAD` alone, and probes again after a cached probe error instead of waiting for the cache to age. (#960)
- [serve] The host resource steward applies its local disk check on top of the live memguard tier, so a nearly full disk is no longer hidden by a calm daemon. (#964)
- [cli, serve] Pull request review checks run in a private copy of the checkout with writable caches, keep the end of long output where the failing test is named, and report a check that could not start as not run instead of failed. `manvi serve --allow-verification-exec` opts in to running affected tests and required checks; without it, auto-fix with affected tests is refused before a model is asked. (#999)
- [cli] The GitHub Action now streams PR review payloads to curl via a file instead of argv, bounds review summaries and inline comments by UTF-8 bytes without splitting redaction tokens, preserves comma- and space-separated Lappi escalation reasons, and scrubs lappi_first_pass telemetry through dcredact fail-closed.
- [serve] Experimental `MANVI_EXP_AFFECTED_TESTS_GATE=1` (still off by default): a test command that also fails on the unchanged tree is reported as not run only when it names no failure that the unchanged tree lacks. Otherwise it stays failed and the reason names the new failures. Cargo tests run with `--no-fail-fast` for this comparison.
- [serve] Experimental `MANVI_EXP_AFFECTED_TESTS_GATE=1` (still off by default): moved `CARGO_TARGET_DIR` inside the in-memory private copy at `<checkout>/target`, excluded git-ignored build output directories (such as `book/`, `build/`, `dist/`, `out/`) from read-only `--ro-bind` `Keep` mounts while keeping dependency directories protected, and added an unchanged-tree baseline rerun on failing test commands that downgrades pre-existing failures to `not_run` with the baseline reason.
- [waylode, serve] Two `manvi serve` processes that share an approval nonce ledger can no longer both accept one approval ticket, or lose each other's record of a used one: each locks the ledger, at its path with `.lock` added, while it checks and records a ticket. A ticket is refused, and stays unused, when the lock cannot be taken within 5 seconds.
- [cli, serve] `manvi doctor` and the artifact store quote every path they stop at, so a directory name holding a line break or an invisible character cannot change how the message reads. On Windows a refused path is shown with single backslashes. A link that was found is always reported as refused, never also as one that could not be checked.
- [cli] The GPU benchmark workflow runs its jobs when another workflow calls it. They were always skipped, so a release gate that called it passed without running anything.
- [cli] Scheduled nightly runs of `.github/workflows/bench-gpu.yml` now require the repository variable `BENCH_GPU_SCHEDULE_ENABLED=true` and cancel prior in-progress scheduled runs, preventing unserviced `[self-hosted, linux, gpu]` queues from stacking 24-hour pending runs while keeping `workflow_dispatch` and `workflow_call` available on-demand.
- [cli] A workflow that calls the GPU benchmark workflow with a `runtime` other than `all`, `ollama`, `vllm` or `lm-studio` now fails. It used to pass without running a benchmark.
- [cli, serve] Long-running daemons now prune excess terminal schedule rows, evict pruned session IDs from in-memory store tracking maps, and proactively expire finished Mavi session buffers on a coalesced TTL timer instead of waiting for the next `work.mavi.start`.
- [waylode, jarvis] A price policy that declines a model refuses the request whichever authorizer settles it. With a host authorizer it was reserved at zero cost. An authority inside `budget.Stack` keeps its price policy, and a PR review meters a provider at the prices the host gave it.
- [serve] Managed approval and question callback deadlines now evaluate wall-clock time across all providers with bounded wait checks so runs do not stall after host sleep and wake.
- [cli, serve] `MANVI_EXP_CLAIM_VERIFY=1` checks claims again in ordinary, core-only, dynamic and plan-mode turns and in the sub-agents they start. The registry built for each turn had lost the verifier, so the experiment reported nothing and said nothing.
- [cli] `manvi review` now enforces fail-closed `dcredact` redaction for non-local providers via the shared `prReviewRedactionConfig` helper, matching `manvi serve`, and logs a `WEAKENED` warning to stderr (`notes`) when `MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION` is explicitly enabled.
- [cli, serve] Keep the TUI daemon client's Unix socket open across E_CONTROLLER_BUSY retries past the controller disconnect grace window, prevent EnsureDaemon from spawning duplicate daemons on live-daemon status errors, and open serve.log in append-only mode with post-spawn tail reporting.
- [cli] Unpack `devcouncil_batch` payloads in `CountDevMapInvocations` and `bench/mh/ergonomics.py` so batched DevMap and grep calls are counted consistently, decouple discrete `pass_rate_delta` degeneracy from continuous-metric noise-floor gate failures in `bench/compare.py`, and add approval-gated `allow_network_clone` preflight validation and `--allow-network-clone` wiring for Study 2 manifests in `bench/cloud_study.py`.
- [jarvis, cli, serve] Scrub declared env and env_passthrough secrets from external serve module stderr and wire error messages, and validate env_passthrough identifiers in module declarations.
- [cli, serve] A web fetch whose time limit has passed now fails, instead of sometimes returning an empty page as if the server had sent it.
- [waylode, cli, serve] Losing contact with Forge is no longer reported as a failing command. When a job cannot be submitted, or the connection or the daemon stays gone (exit 255 or 69), `MANVI_VERIFY_COMMAND` settles as `degraded` with the reason instead of `failed` with a finding, `devcouncil_exec_command` says that the result is unknown, and the local part after a `;` does not run.
- [waylode, jarvis, cli, serve] `manvi serve` now unbinds `HostRPC` and closes pending reverse host RPC calls before draining in-flight lanes on client EOF so callers fail fast with `ErrHostUnavailable` while non-RPC lanes still flush owed responses, and `manvi serve --attach` now checks socket peer-credential platform support before dialing and guards stdout writes with the 30 s write watchdog.
- [cli] `manvibench`'s in-process Manvi driver now records `stop_reason: "timeout"` with exit code 124 on expired episode deadlines and `stop_reason: "canceled"` with exit code 130 on canceled contexts, and the parity matrix gate rejects `tool_call_reliability` cells backed by runs with unfinished `errorStops`.
- [jarvis, cli] The X11 input guard no longer takes CapsLock or NumLock being on for a held button: `observe` and `act` were refused as `external_interaction` for as long as either lock was on.
- [waylode, cli, serve] The git that reads the repository name and commit for a Mac build lease is found outside the repository and gets git's allowlisted environment, as Manvi's other git calls do. It ran the first `git` on `PATH`, even one inside the checkout, and a clean filter configured in the repository could read provider keys. An inherited `GIT_DIR` no longer makes the lease describe another repository.
- [cli] `manvibench` now passes `--devmap-bin` unconditionally into `harnessrun.BuildPipeline` on `--devmap-mode=on` runs (failing closed if `CodeMapConfigured()` disagrees with `--devmap-mode`) and counts native code-graph tools (`devcouncil_code`, `devcouncil_code_extended`, `devcouncil_graph_query`, `devcouncil_graph_context`, `devcouncil_code_dead`, `devcouncil_impact`) in `CountDevMapInvocations`.
- [cli, serve] MCP tool listing (`Client.checkToolListing` / `Client.ListTools`) and Open Plugin manifest ingestion (`ParsePluginManifest`) now reject duplicate tool names whole instead of allowing listing-versus-cache shadowing, and `Client.setToolCache` preserves first-wins ordering.
- [cli, serve] Measured serialized JSON envelope and per-item metadata bytes in `mcp_read_resource` instead of subtracting a fixed heuristic overhead from the caller `limit`, fixing mid-range chunk clamping and keeping multi-item long-URI responses within the MCP wire cap.
- [cli, serve] Sanitize untrusted MCP tool `inputSchema` payloads with `hygiene.EscapeJSON` in both `Client.ListTools` and `ParsePluginManifest` so invisible Unicode tags, bidi overrides, and C1 control sequences are rendered visible while keeping valid JSON schemas parseable.
- [cli, serve] Classify post-preflight Anthropic and Gemini SSE error frames and transient non-EOF SSE read errors (`io.ErrUnexpectedEOF`, TCP/HTTP2 resets) into typed in-stream `*transport.Error` values at the transport and decoder boundary, restoring bounded mid-stream retries and reactive overflow compaction across Anthropic, Gemini, and OpenAI-compatible providers.
- [cli, serve] Tool registry now rejects `Extended` tools registered in `GroupCore`, moves `devcouncil_pr_*` tools to `GroupGit`, and makes `devcouncil_policy_check_command` a bootstrap `GroupCore` tool so `core` never leaks into extended discovery schemas or prompts.
- [cli, serve] OpenAI-compatible reasoning tag filtering now defers ambiguous stray closing-tag seam checks across SSE chunk boundaries so a `</think>` or `</thought>` at the end of a chunk cannot splice adjacent chunks into a synthetic `<tool_call>`, `<think>`, or `<thought>` marker, while still dropping deferred closing tags cleanly at EOF.
- [cli, serve] OpenAI-compatible grammar-rejection retries now veto lowered-history detection whenever any structured `ToolCallBlock` or `ToolResultBlock` remains in message history, preventing prose that quotes `<tool_call>` or `<tool_response>` tags from forcing `ToolModeTextFallback` and failing with a `PrepareHistoryFor` error.
- [waylode, cli, serve] Scrub PR review attestation inputs (`PRGate`, `LappiFirstPass`, `Degraded`, `Verdict`, `UnanchoredFindings`, and `PRReviewAttestation`) fail-closed before computing digests and signing with Ed25519, and preserve `lappi_first_pass_sha256` during structured egress redaction so valid PR review attestations continue to verify when secrets are redacted.
- [serve] PR review caller checks now propagate file read errors from `readPRFileAtCommit` (such as oversized blobs over `maxPRHeadFileBytes`, symlinks, or git failures) instead of treating unreadable files as deleted, preserving unreadable JS/TS callers for review and recording a `diff_check_file_unreadable` coverage gap.
- [cli, serve] Pull request review: an affected-test command that exits 0 without running a Go, Rust, pytest or `node --test` test is reported as not run instead of passed, and an auto-fix is not verified by one.
- [cli, serve] Pull request review: default verification now collects changed file paths whenever affected tests are enabled, so Rust pull requests run changed-crate tests, Cargo workspace dependents, and excluded-crate checks without requiring the experimental affected-tests gate.
- [serve] PR review dependent-caller analysis in default mode now tracks resolved callers separately from `Items.Shown`, classifying partial DevMap outline failures as coverage gaps on `used` status while keeping `failed` for total failures.
- [serve] PR review DevMap blast processing now filters secret-bearing paths (`policy.SecretPathSpelling`) from `Seeds`, `Impacted`, `Files`, `directCallers`, `Tests`, and incremental `WidenedFiles`, merging a fail-closed completeness envelope (`blast_secret_path_skipped`) whenever any blast entry is withheld.
- [serve] PR review DevMap impact analysis now merges raw blast `completeness_envelope` flags (failing closed on decode errors) and neighbor/callee completeness gaps (hidden edges, truncation, degraded entries, snapshot mismatches, query errors, seed caps, and secret-path skips) into `PRDevMapImpact.CompletenessEnvelope` and `Complete`, and reports low-confidence direct callees as coverage gaps.
- [cli, serve] Pull request review: a Rust test that DevMap selected in a crate outside the changed crate's workspace is run by itself, or reported as not run, instead of being left out without a word.
- [serve] `review_symbol` now filters secret-bearing paths embedded in callee `target_symbol` references, counts withheld callees in the withheld-uses note, and rejects follow-up `QueryImpact` caller expansions from a mismatched or missing DevMap index snapshot with a warning note.
- [cli, serve] Managed coding-agent process-group verification now uses a structured four-state probe result (`gone`, `present`, `permission denied`, `unsupported`). On hardened Linux hosts mounted with `/proc` `hidepid=2`, `EPERM` from `kill(-pgid, 0)` marks the sweep snapshot incomplete and keeps liveness polling fail-closed even when earlier snapshotted members have exited. On non-Unix platforms where process-group verification is unavailable, close verification no longer latches the group as gone silently and instead returns `ErrProcessGroupUnsupported`.
- [cli, serve] Required checks of a pull request review see git-ignored build outputs such as `dist/`, `build/` and `coverage/` again when they run in the private copy under bubblewrap. Up to 256 MB of them are copied and writable; larger ones are shown read-only. Affected tests still start without them.
- [cli, serve] Pull request review: required checks now honor their exit-status contract even when the affected-tests gate is enabled, so compile-only checks such as `cargo test --no-run` and `go test -c ./...` pass when they exit 0 instead of being marked not run.
- [waylode, cli, serve] The supervisor process that `manvi serve` starts for a managed run no longer receives the host's model provider keys. A task verification on a model server on this machine is again sent the diff and task text as it is, as documented; what its tools return has credential patterns removed, as every tool result now does. `FORGE_ROUTE_PROBE_TIMEOUT` is documented, and the script variables newly set by the verify and release workflows no longer stop `manvi` at startup.
- [cli, serve] A computer-use run whose learned recovery (`RunOptions.Hints.AutoRecoveries`) pressed a button with an unknown outcome (a helper timeout, a cancel, a pause or the active deadline during the press) now ends as `outcome_unknown` instead of failed, cancelled or paused, and the press is listed in `RunResult.Receipts`. The first frame after such a press no longer decides the step that follows the one it unblocked.
- [cli, serve] PR review SARIF ingestion now enforces the 5,000-result cap independently per input file after filtering ignored and suppressed results, preventing noisy files from starving later security files and failing closed with sarif_results_truncated when any actionable result is dropped.
- [waylode, cli, serve] A scheduled turn that waits for a terminal to finish with its session no longer takes a scheduler worker, so wake-ups of other sessions still run; `serve.stop_all` retries the cancellation of a queued wake-up that the store refused; a supervised run is no longer ended when its supervisor answers late while a permission request is open; and PR review withholds DevMap symbols of secret paths spelled with Windows aliases, as it does their diffs.
- [cli, serve] Local JSON Schema validation (`schemaval`) now enforces `dependentRequired` during object validation and formats missing dependent fields in validation errors for both native and MCP tools.
- [cli, serve] Normalized per-segment NTFS alternate data stream suffixes and Windows trailing dots/spaces via `winpath.NormalizeSecretMatchPath` across `devcouncil.secretPaths`, `sandbox.FindSecretPathsWithOptions`, `sandbox.SecretPathCache`, `sandbox.classifySecretSymlink`, and `sandbox.isSecretRelPath`, closing secret-path bypasses such as `.env::$DATA`, `id_rsa:stream`, `server.pem.`, and `secrets./token` without flagging benign colon filenames.
- [cli, serve] Unify `manvi serve` and `manvi reflect` on the shared strict CLI flag parser so all value-taking flags accept `--flag=value` syntax and reject empty inline values clearly, register all 14 `--host-resource-*` flags in `clidocs.ServeFlags`, and render `manvi serve --help` options directly from the shared registry.
- [serve] manvi serve's scheduler now watches sessions.sqlite and sessions.sqlite-wal for external TUI fallback writes while idle, keeps a 30s safety-net timer, bounds overdue catch-up through a slot-aware worker pool with per-session serialization, and releases execution slots while turns are parked on operator approval.
- [waylode, serve] manvi serve --listen now waits briefly for an exiting daemon whose listener is already closed to finish shutdown and release serve.sock.lock before binding, while still failing fast when an active daemon is listening on the socket.
- [cli, serve] Interactive TUI turns, `/compact`, `/schedule`, and scheduled `manvi serve` daemon wake-ups now serialize per session ID using a shared cross-process file lock (combined with a reference-counted in-process lock) and flush saves synchronously before unlocking, preventing `ConflictError` failures and lost turns when TUI and daemon turns overlap.
- [waylode, serve] Hardened the source-parity CI gate to check out WayLode, compare packages/shared-contracts/serve.ops.schema.json fail-closed under --require-waylode, verify Manvi's schema-versions/v1.json and devmap.mcp.schema.json mirrors against DevCouncil, and run unit contract tests.
- [cli, serve] The SQLite session store now applies busy_timeout, synchronous=FULL, and foreign_keys=ON via a properly escaped file URI DSN so replacement pooled connections retain them, sets WAL mode only during writable opens, removes newly created database files on failed initial creation so read-only opens do not wedge as CorruptError, and defers in-memory Log pinning until after COMMIT succeeds.
- [cli] Experimental, off by default (`-tags research_task_router`, `MANVI_EXP_TASK_ROUTER=1`): fixed Study 003 task-router wiring defects by replacing hardcoded `devmap blast --since HEAD` with prompt-derived `--at <path[:line]>` or committed branch base-ref `--since` queries, wiring `req.FanoutN == 2` into `runFanout` with isolated worktrees, verifier scoring, and combined `SubAgentUsage`/`SubAgentAdmitter` accounting, and adding `--task-router-lite-model` / `--task-router-heavy-model` flags to `manvibench` so non-Anthropic providers preserve distinct `TierLite` and `TierHeavy` specs.
- [cli] `manvi help <subcommand>` now routes to the target subcommand's help output (and rejects unknown or internal commands with a non-zero exit status), and `manvi review` now supports `manvi review help` while silencing raw Go `FlagSet` stderr output on invalid flags.
- [cli, serve] Clamp summary output token bounds (`summaryMaxTokens`) to remaining context window room for all `MaxTokens` settings (including unset `0` and bounds larger than remaining room), and retry context-length overflows in `summaryStep` up to twice with tightened calibration and a smaller output bound before disabling automatic summarization for the turn.
- [cli] Centralized diff-line, search-match, selection, and status styling behind `Theme` semantic helpers (`DiffLineStyle`, `SearchMatchStyle`, `SelectionStyle`, `Status`) with monochrome attribute fallbacks, tuned `AccentDark` and `FgSubtle` to meet WCAG AA 4.5:1 contrast, and added automated contrast, monochrome, and static selection-bypass regression tests.
- [cli] TUI: use compact `[image: <name> #<seq>]` inline chips while keeping full image dimensions and byte sizes in the preview strip, preserve draft images and pastes across prompt history browsing (and wipe them on `Clear`), account for the image chip strip row in `chromeStateFor`, and suppress the caret on empty unfocused composers.
- [cli] The TUI file viewer now shows the file path only in its modal border instead of repeating it in the header bar, fits all normal-mode footer key hints within 80 columns, omits redundant search match notices already displayed in the footer, and draws transient notices above open overlays on short and multi-tab screens.
- [cli] Precompute entry lexer states per loaded text line in the modal file viewer so multiline block comments, raw backtick strings, and triple-quoted strings keep accurate syntax highlighting at any scroll offset or jump target, and add cell-level mouse click/drag selection with edge autoscroll and scrubbed clipboard copy.
- [cli] Unify TUI modal footer suppression across session and dashboard views so inactive composer, scrollback, search, and dashboard shortcuts no longer appear while a modal overlay or narrow-pane inspector modal owns keyboard focus, while preserving safety posture and pending approval notices.
- [cli] Route session and daemon safety alerts (session errors, parked daemon approvals, scheduled approval-waiting state, daemon-down notices, unrun checks, not-clean outcomes, and non-strict posture) through a shared priority-ordered SafetyAlert aggregator and dedicated one-row safety banner rail across AgentView and Dashboard, add an approval_waiting chip to Dashboard rows, and promote critical daemon alerts to rank 1 in DrawStatusBar/DrawFooter so narrow 60-column and short 3-to-4 row panes never clip active safety signals while adding zero extra rows when clean and strict.
- [cli] TUI slash commands (/doctor, /flags, /local, /use, /tiers, /pull, /push, /issues, /lease, /check, /allow, /probe) now emit concise /<cmd> usage, argument errors, and next-step hints instead of multi-line manvi CLI usage walls while keeping CLI shell output unchanged.
- [cli] `manvi tui` and `manvi use` now parse flags with the shared `clidocs`-driven `parseInterleavedFlags` parser, supporting flags before and after positional arguments, `--` literal prompt termination and rejection of unknown flags or extra positional args with `--prompt`/`-p` in `manvi tui`, and explicit boolean `--json` values in `manvi use`.
- [waylode, cli, serve] A verification command offloaded to Forge gets at most half of the time its caller has left (7m30s of a 15-minute `work.verify` job), so a slow or queued job no longer uses up the time of the content gates and the critic. The report names the timeout that applied. The note for a job abandoned at its deadline says that a check did not stop, not that the critic did not.
- [jarvis, cli, serve] Windows: a workflow script step may name a Windows directory such as `C:\work` as its `root`; only paths beginning with `/` were accepted, so no script step could run there. A script or shell command that reaches its time limit now takes the processes it started with it, as on macOS and Linux, instead of ending only the first one; the same holds for the git that `serve` runs and for benchmark agents. What a workflow script leaves behind ends when the script does, on every platform. A pull request's Rust tests get the variables that rustc needs to find the Windows linker.
- [waylode, cli, serve] Withhold Windows-aliased secret paths (trailing dots, trailing spaces, and NTFS Alternate Data Stream suffixes such as `id_rsa.`, `server.pem.`, `secrets./token`, `.aws /credentials`, and `id_rsa.::$DATA`) across diff withholding, PR review packs, DevMap JSON filtering, and PR review tool guards via a shared Windows-aware secret-path helper.
- [waylode, cli, serve] The Linux desktop broker (`native/`) moves to `zbus` 5.19.3 (and `zbus_macros` 5.19.3), fixing RUSTSEC-2026-0752 (a D-Bus service deadlock) so `cargo audit` passes on `native/Cargo.lock`.
- [waylode, cli, serve] The Linux desktop broker (`native/`) moves to `zbus` 5.19.2 and `zvariant` 5.15.2, which fix RUSTSEC-2026-0724, RUSTSEC-2026-0740 and RUSTSEC-2026-0741: a D-Bus message from another program on the same machine could cut the broker off from D-Bus or use up its memory. `cargo audit` has no exceptions any more.
- [cli, serve] Harden three-layer repository secret containment: block git config reads across read tools and diffs, include git config and common-dir config paths in OS containment secret discovery, enable OS secret-file containment by default in dev posture when a host sandbox launcher is available, and wire fail-closed egress and tool-output redaction into general agent pipelines.

---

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

## [0.0.4] — 2026-09-08

### Changed

- Consolidated the DevMap host module and pending dependency branches; host
  configuration now rejects typed nil modules and catches configuration panics
  before accepting requests.
- Advanced DevMap results retain nested completeness validation, validate
  snapshot identity and token accounting, and use the versioned readiness
  contract against DevMap 0.1.1 (`MANVI_MAP_BINARY` or `devmap` on `PATH`).
- Companion DevCouncil binaries (`dcstore`, `dcverify`, `dcgrep` 0.1.1) ship
  alongside the release-stamped binary while `crates/` remains a development
  fallback; see `docs/releases/v0.0.4.md`.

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
