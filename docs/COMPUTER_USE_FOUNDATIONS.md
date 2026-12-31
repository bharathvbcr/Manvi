# Computer-use foundations

These changes extend the existing Go provider, tool, and session boundaries.
The separate `workflow` package supplies the pure capability compiler/reducer;
`computer` interprets its commands through the Rust native broker.

## Typed tool observations

`tools.Result.Content` and `session.ToolResultData.Content` use `llm.Content`,
a sequence of `llm.TextBlock` and `llm.ImageBlock`. Existing text tools continue
to use `Text`; a result with both representations is rejected. The registry
scrubs text blocks and copies image bytes before returning. Image input reaches
Gemini as `{type:"image", mime_type:..., data:...}` both in user input and in a
function result. Text-only adapters reject unsupported nested content.

The session projection reads the sanitized serialized event on both warm and
cold paths. Append callers, observers, event snapshots, restored logs, and
projected messages do not share mutable event or image bytes. Image comparisons
include SHA-256 of the bytes, including images inside tool results. A logged
compaction replaces the complete result with its logged text summary.

`Log.SetScrubber` receives decoded plain JSON strings, including escaped quotes,
backslashes, newlines and Unicode. It never rewrites canonical image bytes or
opaque signatures. `Events()` and session Store retain the private resumable
journal. `PublicEvents()` and `Event.Public()` remove provider replay state and
reasoning signatures; existing `Observe` callbacks receive these public copies.
Public events are for export/UI, not lossless provider continuation. Keep the
private journal outside exportable artifacts. A sanitized tool argument that
no longer agrees with signed private continuation causes Gemini to fail with a
payload-free diagnostic; use parameter references instead of sensitive literals.

`SetSensitiveScrubber` additionally replaces streaming fragments with a withheld
event marker. Chunk-by-chunk replacement cannot recognize a sensitive value
split across chunks. Completed messages retain sanitized text for projection;
ordinary logs keep their existing streaming behavior. Jarvis enables this policy
for both discovery and assisted recovery before appending new events.

Security impact: these APIs retain screenshot bytes in the session journal.
Text scrubbers cannot identify secrets inside pixels. Capture policy and image
redaction must run before constructing an image result. Sensitive tool inputs
must use parameter references: the agent journals assistant/tool-call arguments
before the tool approval pipeline runs. Installing a scrubber does not migrate
historical events. The generic session layer does not supply attachment expiry
or screenshot filtering. A computer-use host must bound observation size and
retention; `agent.CountRequestTokens` remains a text estimate, unsuitable for
pricing or bounding screenshot requests.

## Admission, cancellation, and accounting

`transport.WithAttemptGate(ctx, gate)` opts one request tree into admission
before every HTTP attempt, including HTTP retries and streaming preflight
retries. `AttemptInfo` exposes provider, method, path without query parameters,
attempt number, and serialized request size; it exposes no body or headers.
The returned callback runs once per admitted attempt. Accounting failures stop
retries.

`AttemptResult` is transport evidence, not a bill:

| State | Meaning |
| --- | --- |
| `not_sent` | No call to `http.Client.Do`; a reservation may be released. |
| `rejected` | HTTP rejection was observed; billed usage is not established. |
| `accepted` | HTTP/stream preflight accepted; final usage is not yet known. |
| `unknown` | Send or stream outcome is uncertain; retain the reservation. |

The host reserves a conservative model-specific upper bound before each attempt
and reconciles final provider usage separately. Cancellation, a missing usage
record, or a rejected response must not automatically refund a sent attempt.
No global quota or billing policy is enabled by this library change.

The optional `llm/budget.Provider` requires an inner
`transport.AttemptGatedProvider`; Gemini declares and tests this contract.
Ungated providers are rejected before `Stream` runs. The campaign ledger
validates contiguous attempt identities, state/usage/charge consistency and
overflow-safe totals on reopen. Failed persistence leaves the previous snapshot
intact, cancellation is checked again under the admission lock, and a closed
ledger cannot settle after releasing exclusive ownership. Only an accepted
attempt can settle once; unknown/rejected attempts keep full reservations.
The simple price model supports inclusive input tokens, uncached input pricing,
and separate output/reasoning tokens; nonzero cache-write usage is unsupported
and conservatively retains its reservation. Applications own exact model price
selection and the campaign limit.

The registry checks cancellation at entry, after approval, and immediately
before dispatch. It snapshots caller-owned argument bytes before approval.
For desktop broker communication (`computer.Client`), a call cancelled or timed out
after its request was written now stops and retires the broker for all mutative/acting
operations (`act`, `human_act`, `approve`, `attach`, `focus`, `resume`), ensuring delayed
or orphaned actions cannot execute after the caller abandons the call. Read-only worker
operations (`probe`, `observe`, `resolve`, `resolve_target`) drop their pending map entry
and send a bounded `cancel` request (using `context.WithoutCancel(ctx)`) targeting the
abandoned `request_id`; the broker terminates the in-flight read-only helper immediately
and clears `session.pending` without advancing `session.epoch` or mutating cached session
state (or returns idempotent success if the helper already finished). If the `cancel`
request itself fails or times out, the client fails closed and retires the broker via
`c.stop`. Synchronous control operations (`pause`, `detach`) only drop their pending map
entry without retiring the broker. As a backstop, `computer.Run`'s per-operation `workCtx`
deadline (`14s`, `runnerWorkTimeout`) exceeds the broker's `HELPER_TIMEOUT` (`12s` in
`native/crates/manvi-desktop/src/broker.rs`) by at least 2 seconds so the broker reaps slow
workers and returns `helper_timeout` before client-side abandonment. When a paused control
(`resume`, `handback`, `refresh`, `focus`, `human_act`, `assisted_action`) still returns
`context.DeadlineExceeded` or `context.Canceled`, the runner fences the broker with
`Control("pause")` (3-second timeout) to terminate any active helper, publishes the
incremented session epoch before recording `control_refused`, and fails the run closed if the
fence fails. Empty provider responses consume the agent's hard step budget.

## Gemini continuation

Indexed Interactions SSE responses retain ordered provider steps as version 2
opaque continuation state. Thought signatures remain attached to thought steps;
function calls and assistant prose remain in their original sequence. Unknown
step fields are retained. Unsupported continuation deltas fail explicitly.
Continuation content is checked against the neutral assistant message before
settling and before replay, so opaque state cannot silently override edited
tool arguments or prose. Provider/model ownership is checked at encoding.

The adapter continues to use `store:false` and does not use
`previous_interaction_id`. Existing unindexed fixtures and old journals retain
the legacy signature reader, including its historical loss of unsigned calls
and assistant prose in tool-using history. Such historical records cannot be
made lossless retroactively. Native computer-use hosts should use newly recorded
version 2 continuations, and treat a legacy continuation as a migration boundary.

The contract was checked against Google's [stateless function calling
guide](https://ai.google.dev/gemini-api/docs/function-calling) and
[Interactions API reference](https://ai.google.dev/api/interactions-api) on
2026-09-09. Local HTTP/SSE fixtures verify encoding, decoding, cancellation,
opaque-state retention, and argument consistency. These tests are not live
provider or native desktop verification.

## Provider fixtures

`llm/replay` owns fixture, request, response, and recording snapshots. Canceled
requests do not consume fixture turns, and canceled streams cannot settle.
`Fixture.StrictRequests` requires each `Turn.Request` and compares the complete
serialized request before consuming a turn. Request drift and a missing expected
request both fail; legacy fixtures remain permissive unless strict mode is set.
This is provider-response fixture replay, distinct from an approved deterministic
workflow that executes without a model.

## Workflow and native boundary

The computer runner retries input only after a broker receipt explicitly states
`not_sent` with `window_changed` or `state_changed`. The workflow event retains
the failure code. Each retry advances `State.ActionAttempt`, uses a distinct
`:attempt:N` action ID, focuses the attached window, captures fresh state, and
resolves a unique target. Change effects require another human approval. Sent,
unknown, contradictory, and unclassified failures never take this retry path.
The capability's observation-attempt limit also bounds input attempts per step;
exhaustion pauses and fences the run, and cannot be bypassed by resume. Additional
attempts also consume the overall action limit. Read/extract observation retries
retain their original action ID, and post-delivery capture never repeats input.

`workflow.Compile` owns artifact bytes and rejects duplicate keys, cycles,
unreachable steps, duplicate output definitions and references not available on
every incoming branch. Final steps must be observed checkpoints. `wait` uses the
same typed predicate as `assert`, reobserves after 250 ms, 500 ms, 1 s and then 2 s, and <!-- claim-lint-ignore: operational-timer -->
pauses after the configured observation-attempt bound. The pure reducer contains
no provider, driver, network or clock imports; offline replay cannot send input.

### Steps that need no window

`schema_version: 2` adds five step kinds that run on the host. Version 1 refuses
them and their fields.

| Kind | What it says | Who allows it |
| --- | --- | --- |
| `http_request` | `http`: method, URL, headers and body from references, `extract_path` | `OffDesktopPolicy.AllowedHosts`, checked again on every redirect |
| `exec_script` | `script`: binary, arguments from references, optional `sha256`, `extract_path` | `OffDesktopPolicy.AllowedBinaries` (absolute paths; `PATH` is not searched) and `AllowedScriptDigests` |
| `run_command` | `argv` or `command` without shell syntax, `root`, `env_keys` | `ScriptPolicyConfig`, `policy.check.command`, `SafetyGate` |
| `run_applescript` | `script_text`, `language`, `root` | the same, without the command gate |
| `run_browser_script` | `script_text`, `origin`, `root`; needs a host-supplied executor | the same, plus `AllowedBrowserOrigins` |

A `change` always waits for a person's approval. A `read` HTTP request can only
be `GET` or `HEAD`. A change that fails after it started ends the run as
`outcome_unknown`. What each session mode does with these steps, and which ones
ask although they say `read`, is below. An artifact has no way to say that the
host built its command: the words are the artifact's, and are judged as such.
These programs are not in the native sandbox: that is the broker's
`run_command`, `run_script` and `eval_browser_script` actions.

Version 2 also adds the parameter types `object` and `array` (JSON, at most
256 KiB) and `file` (a PDF of at most 512 KiB, with its size and SHA-256). A
declaration can narrow them with `max_bytes`, and a file with `mime_type`. Only
an `http_request` body can carry one, a file as its bytes. When one is
sensitive, each text in it is masked, not only the whole.

A version 2 capability can also name `tiers` (`off_desktop`, `ui`, `hybrid`),
each a full list of steps for the same outcome. `Program.SelectTier` returns the
program for one, with the digest of the whole artifact. A program needs no
`Desktop` if its only steps are `http_request`, `exec_script`, `run_command` and
`conclude`. An AppleScript or browser script counts as an interface step.

`computer.StartRun` owns input/privacy snapshots and serializes state transitions.
A sent receipt requires a fresh post-action capture. Pausing at this stage saves
`ResumePhase=post_action`; resume recaptures without repeating the input. Safe
capture-only `observation_inconsistent`/`window_changed` failures retry within the
observation bound; uncertain input never retries. Failed, cancelled and unknown
runs fence the broker and record its newer epoch, including the terminal `fence`
event. Clean completion keeps its last capture epoch. Recorder failures remain
errors and any unresolved delivery remains `outcome_unknown`.

A run and the session it drives share one `computer.SessionMode`, and the broker
and the runner both hold to it. A `schema_version` 2 step that no broker serves
follows the same mode:

| Mode | Desktop steps | `http_request`, `exec_script`, `run_command` | `run_applescript`, `run_browser_script` |
| --- | --- | --- | --- |
| `drive` | dispatched | run | run |
| `background` | accessibility actions only, never focus | run | refused: a script can take the foreground |
| `dry_run` | resolved and validated, no input | judged by the host's policy, not run | judged, not run |
| `guide` | marked by a click-through overlay | judged, not run | judged, not run |

A step that was only judged leaves a `planned_action` record and a `dry_run`
receipt, and the plan goes on. If the step declares an output, the run ends there
as not sent, because nothing produced the value. A change effect asks for its
approval in every mode. Pausing or cancelling a run in `dry_run` or `guide` never
leaves an unknown outcome, because nothing was sent.

`StartRun` refuses `background`, `dry_run` and `guide` on an attached session whose
`Session.Mode` is empty: such a session is a `drive` session, and its broker would
post what the run only means to rehearse. A run that names no mode takes the
session's.

The effect of a step is the artifact's own claim, so a host step is asked about
unless its kind bears the claim out. `http_request` is held to it by the method.
`run_command` runs unasked only if the program can write nothing under any option
(`cat`, `grep`, `ls` and the like, by bare name) or the command matches
`ScriptPolicyConfig.ReadOnlyCommands`, the host's own list. `exec_script`,
`run_applescript` and `run_browser_script` always ask. A change, or an
`exec_script` whatever it says, that ran and failed ends as `outcome_unknown`.
`osascript` is refused outside `run_applescript`, and AppleScript raw codes
(`«event …»`) are refused in it, approved or not.

A redirect of a change is refused: the person approved its URL and no other. A
read follows redirects between allowlisted hosts, and one to another origin
carries neither the step's headers nor a `Referer`, and is refused if it would
carry a body.

All tiers of an artifact share its digest and bytes. `State.tier` says which one a
run is on; `Reduce` accepts no other, and `Replay` selects it from the whole
artifact.

Learned hints (`RunOptions.Hints`) can reorder a target's ladder and add
fallbacks to it. `Observation.strategy_index` is the position that was tried;
`ladder_rung`, set when the two differ, is the compiled rung, or the ladder's
length plus the fallback's index. A visual fallback serves an approved click only
and is bound to its pixels as a compiled anchor is. A learned recovery that the
broker refuses leaves the step as it was; one that is in flight or whose outcome is
lost makes the run's outcome unknown.

`Run.Wait` returns after the last record. Work that was cancelled gets a few
seconds to end and to be journaled; a record that comes later is refused with
`ErrRunEnded`.

Approval binds epoch, action and reviewed observation. After explicit approval,
the runner focuses the attached window, captures it again and compares private
semantic form state, including protected values. Focus, timestamp, observation
IDs and geometry are excluded; the native broker rechecks actionability and
geometry. A change requests a new approval without granting or sending input:
each `approval_changed` event advances `State.ApprovalAttempts` and consumes
`Limits.MaxActions`, reobserving with a 200 ms delay and refocus until reaching <!-- claim-lint-ignore: operational-timer -->
the approval retry cap (`Limits.MaxApprovalRetries`, defaulting to
`Limits.ObservationAttempts` when unset, and narrowable by overlays). Reaching
the cap pauses and fences the broker with `state_changed` (`FailureStateChanged`)
without advancing `State.ActionAttempt`, so an operator can reconcile the form
and `resume` within `Limits.MaxActions`. Exceeding `Limits.MaxActions` fails
with `action_limit`. Cumulative time spent in `AwaitingApproval` and `Paused`
on a step is enforced against `Limits.InterventionSeconds` across repeated
`approval_changed` cycles, resetting only when `StepIndex` advances.
Equivalent state receives one native grant bound to the new observation. The
private semantic digest stays in memory and is never exported. Extracted values
come from the sanitized tree, including numeric outputs.

`AttachFocused` explicitly requests initial native focus; existing `Attach`
keeps its original behavior. `focus`/`refresh` require an idle paused run.
`human_act` requires a complete same-epoch paused observation and the exact
selected semantic node and input payload. Before resetting the native HID
baseline through focus, the runner captures that review in memory. It then
focuses, observes again and compares the entire private frame, private semantic
state, window geometry and selected target identity/geometry. Changed frames or
targets require a new human review; capture-local IDs may change only when the
same unique target can be established. The fresh sanitized revalidation must be
journaled before approval or input. Native dispatch still checks for later
interference. Manual review digests remain private and are never exported.
This intentionally refuses even benign pixel changes during review; physical
usability requires separate platform qualification.

`human_act` journals intent, revalidation, receipt and sanitized post-capture. `RunOptions.Assisted`
opts into one `assisted_action` per run: a read-only semantic Back/Dismiss button,
subject to the same fresh-frame gate and resolved against the private native
observation. Its actor is
`model_recovery`; success leaves the run paused. The host still needs explicit
resume and canonical workflow checkpoints. Read-only means no business/account
change: reviewed form entry stays read-only under the broker's trusted target
allowlist. No model is available to deterministic replay or to the native broker.
`RunOptions.ReadOnlyAllowlist` replaces Back and Dismiss with the host's own
selectors. Each needs a name or an identifier, as the broker's
`read_only_targets` do: a tree position does not say what a control does.

`RunOptions.Hints` carries what a host learned from earlier runs. It can change
the order of a target's compiled rungs, add `native_path` rungs (or, for an
approved click, a visual one) after them, wait at most 5 seconds or a quarter of <!-- claim-lint-ignore: operational-timer -->
`active_seconds` before the first step, and press a button of the same read-only
allowlist when a target is missing: at most 5 times for a rule and 10 in a run.
It drops no rung and permits nothing the allowlist does not. `ladder_order` on the
record numbers the rungs in the order they were tried, as `ladder_rung` above
does, and an added rung is in the event as `fallback`, so a replay needs no hints.

The client bounds request size and pending calls. A cancelled or short blocked
pipe write retires the broker process; a partial send remains uncertain. Closing
the client does not wait behind the blocked write lock. Native behavior and OS
permissions require separate physical platform qualification.

`workflow/catalog` publishes synchronized staging files through atomic
non-replacing links, rejects symlinks and mismatched artifact/path identities,
and reserves `current.json` for promotion metadata. Every read-modify-write of
`current.json` (such as `Revoke`, `Approve`, `Promote`, and `SetStability`) holds
an in-process mutex per identity directory and an exclusive cross-process file lock
(`.current.lock` via `internal/filelock`), bound by a 10-second timeout, ensuring
that concurrent processes (such as the Jarvis daemon and CLI) cannot overwrite revocations
or promotions. `SetStability` rewrites only its targeted stability field to preserve
unrelated metadata. Reads and directory sizes are bounded. Rooted filesystem handles
prevent path escape. Publication is atomic to readers; directory metadata flushing
is owned by `internal/syncdir`.

## Consumer: Jarvis

`workflow`, `workflow/catalog`, `computer`, `llm/budget` and the `session`
privacy API have no importer inside this repository. Their consumer is
**Jarvis** (`github.com/bharathvbcr/Jarvis`), which builds the desktop product
on them. That is why `deadcode` and `devmap dead` report them unreachable, and
why removing an exported symbol from them breaks Jarvis without failing
anything here (cab5166 and 995027c did). `scripts/check-consumers.sh` builds
and vets Jarvis against this checkout. `verify.sh` runs it in the `checks`
leg (CI clones Jarvis's main beside the checkout for it), and reports it NOT
COVERED when no Jarvis checkout is found; run it directly before removing or
changing an exported symbol in these packages.

`manvi/go.mod` requires `DevCouncil` and `gusset` at Go pseudo-versions naming
the commits pinned in `scripts/module-pins.txt`, so any Go consumer importing
`github.com/bharathvbcr/Manvi/manvi` resolves them through the module proxy
and declares no `replace` directives in its own `go.mod`. To build against
local `DevCouncil` or `gusset` checkouts, use a `go.work` file rather than a
committed `replace` (Manvi's release checks refuse one), adjusting relative
paths for the consumer module's location:

```bash
go work init
go work use . ../../DevCouncil/backend/go_orchestrator ../../gusset
```

### Removing or renaming an export Jarvis calls

Manvi's CI builds Jarvis's main as it stands, and Jarvis builds the Manvi
commit its `upstream.lock.json` pins. So an export Jarvis calls cannot be
removed in one step: the removal turns Manvi's `checks` leg red until Jarvis
stops calling it, and Jarvis cannot stop calling it until it pins a Manvi that
has the replacement. It takes two pin bumps:

1. **Add the replacement in Manvi** beside the old export, and land it on main.
   `check-consumers.sh` still passes, since nothing was removed.
2. **Bump Jarvis's pin to that commit and migrate.** In Jarvis, set the Manvi
   revision in `upstream.lock.json`, run `go get
   github.com/bharathvbcr/Manvi/manvi@<commit>`, move every call to the
   replacement, and pass `go run ./cmd/dev check-pins` and Jarvis CI. The pin
   commit says what Manvi's own CI concluded at the pinned commit, so a Jarvis
   built on a red Manvi says so.
3. **Remove the old export in Manvi.** `check-consumers.sh` now builds the
   migrated Jarvis main and passes.
4. **Bump Jarvis's pin again**, to the commit that removed it.

Changing an export's signature is a removal and an addition, and takes the same
four steps.

Contracts Jarvis relies on:

- **Failure codes come from a typed cause.** `workflow.State.Cause` records why
  `Reason` was set. `ResultFromState` reports `deadline_exceeded`,
  `action_limit`, `external_interaction`, `human_takeover`, `human_denied`,
  `not_actionable`, `ambiguous_target` or `checkpoint_failed` from it, and
  `computer.StuckReasonCode(state)` maps it onto the intervention reason codes
  (`external_interaction` and `human_takeover` are new). Neither reads the prose
  of `Reason`. A state recorded without a cause falls back to `checkpoint_failed`
  for a failure and `ambiguous_target` for a pause, as before. A cancel after a
  denied approval now carries `human_denied` in `Result.Failure`; a plain cancel
  still carries none. `ReasonLadderExhausted` is produced for an ambiguous target
  and `ReasonRecoveriesExhausted` has no producer yet.
- **Images are priced in request estimates.** `agent.CountRequestTokens` and
  `agent.ImageTokens` price an `llm.ImageBlock`, at top level or inside a tool
  result, with Anthropic's documented patch rule: `ceil(width/28) *
  ceil(height/28)` visual tokens, capped at the high-resolution tier's 4,784
  (<https://platform.claude.com/docs/en/build-with-claude/vision>, "Resolution
  and token cost", read 2026-10-10). The standard tier's cap is 1,568 and
  Gemini prices lower, so the estimate is an upper bound for every provider; an
  image whose size cannot be read (WebP, truncated, empty) costs the cap.
- **Catalog publication is crash-durable.** `catalog` publishes through a synced
  staged file and then syncs the directory, so a power loss cannot lose the name.
- `session.RestoreSensitiveLog` rebuilds a resumed log with its events scrubbed
  before the first projection. Jarvis resumes discovery sessions through it.
- `gemini-3.8-flash` is served with its stated limits (1,048,576 input,
  65,536 output), which `llm/budget` needs to bound a reservation.

## Local checks

From `manvi/`:

```sh
CGO_ENABLED=0 go test ./... -count=1
CGO_ENABLED=1 go test -race ./workflow/... ./computer ./llm/replay ./session ./tools ./llm/transport -count=1
```

Regressions cover sanitized warm/cold projections, mutable image/event aliases,
changed screenshot bytes, nested image capability and progress accounting,
approval-time argument mutation, cancellation around approval, strict fixture
matching, indexed Gemini step stops, multimodal requests, and retry admission.
The repository-wide `verify.sh` additionally checks Rust, lint, coverage, and
cross-language boundaries; the focused commands above do not replace that gate.
