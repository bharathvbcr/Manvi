# MANVI Terminal UI & Event Subsystem Specification

This document details the telemetry pipeline, terminal rendering engine, Elm-style TUI state machine, and raw input decoders in **MANVI**.

---

## 1. Unified Event Wire Architecture

All telemetry in MANVI originates as a strongly-typed `ui.Event` stream. The terminal UI, streaming line renderer, and CI NDJSON sink consume the exact same events.

```mermaid
flowchart TD
    subgraph EventProducers["Event Producers"]
        AgentLoop["Agent Turn Driver"]
        GateEngine["Policy Gate"]
        Tools["Tool Registry"]
        StoreIPC["Lease Store IPC"]
    end

    subgraph EventBus["Typed Event Stream (ui.Event)"]
        Stream["Channel / Multiplexer"]
    end

    subgraph Sinks["Three Symmetrical Sinks"]
        TUI["Fullscreen Elm-Loop TUI (manvi tui)"]
        Line["Terminal Line Renderer (manvi watch)"]
        JSON["NDJSON CI Event Sink (manvi watch --json)"]
    end

    EventProducers --> Stream
    Stream --> TUI
    Stream --> Line
    Stream --> JSON
```

### The `ui.Event` Payload

The JSON names are the wire contract a CI job reads, so they are shown here
rather than only the Go names. `manvi/internal/contract` re-reads this block
against `manvi/ui/event.go` on every run; a field added, renamed or retagged in
one and not the other fails the suite.

```go
type Event struct {
    Kind Kind      `json:"kind"`
    At   time.Time `json:"at"`

    // Agent names the sub-agent an event came from, empty for the parent turn.
    // Two agents' evidence in one stream is only readable if each line says
    // whose it is.
    Agent string `json:"agent,omitempty"`

    Text string `json:"text,omitempty"`
    // ReasoningState carries lifecycle state for KindReasoning events when the
    // provider opens, omits, or redacts a reasoning block without text. It is a
    // progress signal, not a block boundary: the last characters of the text
    // before it may follow it.
    ReasoningState  ReasoningState `json:"reasoning_state,omitempty"`
    Detail          string         `json:"detail,omitempty"`
    DiscardsPartial bool           `json:"discards_partial,omitempty"`

    // Tool fields.
    CallID    string          `json:"call_id,omitempty"`
    Tool      string          `json:"tool,omitempty"`
    Arguments json.RawMessage `json:"arguments,omitempty"`
    IsError   bool            `json:"is_error,omitempty"`

    // Policy fields. Rule is set whenever a rule fired, including on a success
    // the posture or a grant allowed — a qualified pass is not a clean one.
    Rule       string   `json:"rule,omitempty"`
    Severity   string   `json:"severity,omitempty"`
    Path       string   `json:"path,omitempty"`
    Subject    string   `json:"subject,omitempty"` // what Path is: "command", or empty/"path"
    Grantable  bool     `json:"grantable,omitempty"`
    GrantID    string   `json:"grant_id,omitempty"`
    GrantedBy  string   `json:"granted_by,omitempty"`
    // How many overrides are in the earlier turns this event stands in for, when a
    // resumed session opens on its last turns. For the terminal only, never on the wire.
    EarlierGrants     int               `json:"-"`
    Demoted           string            `json:"demoted,omitempty"`
    Degraded          []string          `json:"degraded,omitempty"`
    QualificationKind QualificationKind `json:"qualification_kind,omitempty"` // "posture", "grant", "degraded" or "hard_rule"; absent when not classified
    Weakened          []string          `json:"weakened,omitempty"`
    ApprovalID        string            `json:"approval_id,omitempty"`
    // Set on approval.request when the request is a question.
    Choices     []string `json:"choices,omitempty"`
    MultiSelect bool     `json:"multi_select,omitempty"`

    // Set only by the NDJSON sink, on a line standing in for an event whose
    // fields would not all marshal. It names what that line is missing, so the
    // transcript carries a hole a reader can see rather than one that looks
    // like an event that never happened.
    EncodeError string `json:"encode_error,omitempty"`

    // Session fields. session.start carries session_id, the id printed on stderr,
    // and the checkout it runs in.
    SessionID     string `json:"session_id,omitempty"`
    TaskID        string `json:"task_id,omitempty"`
    Posture       string `json:"posture,omitempty"`
    Model         string `json:"model,omitempty"`
    WorkspaceRoot string `json:"workspace_root,omitempty"`
    GitBranch     string `json:"git_branch,omitempty"`

    // Usage.
    InputTokens  int `json:"input_tokens,omitempty"`
    OutputTokens int `json:"output_tokens,omitempty"`
    // What the priced part cost, in billionths of a dollar, and how many steps
    // no price table covered (non-zero makes the cost a lower bound).
    CostNanoUSD        int64  `json:"cost_nano_usd,omitempty"`
    SettledCostNanoUSD int64  `json:"settled_cost_nano_usd,omitempty"`
    PricingSource      string `json:"pricing_source,omitempty"`
    WebSearchRequests  int    `json:"web_search_requests,omitempty"`
    UnpricedSteps      int    `json:"unpriced_steps,omitempty"`
    // The same usage split by the model that spent it.
    ByModel []ModelUsage `json:"by_model,omitempty"`
    // A step.usage event also carries the rest of the step's usage. Its
    // UnpricedSteps is 1 when no price table covered the step.
    ReasoningTokens       int     `json:"reasoning_tokens,omitempty"`
    CacheReadTokens       int     `json:"cache_read_tokens,omitempty"`
    CacheWriteTokens      int     `json:"cache_write_tokens,omitempty"`
    PromptEvalMS          float64 `json:"prompt_eval_ms,omitempty"`
    PromptTokensPerSecond float64 `json:"prompt_tokens_per_second,omitempty"`
    OutputTokensPerSecond float64 `json:"output_tokens_per_second,omitempty"`
    // A step.usage for a step that ended without a response sets NoResponse;
    // its UnpricedSteps stays 0.
    NoResponse bool `json:"no_response,omitempty"`

    // Verify report fields. Bounce is the attempt within the turn; absent
    // means the first.
    Verdict  string   `json:"verdict,omitempty"`
    Source   string   `json:"source,omitempty"`
    Paths    []string `json:"paths,omitempty"`
    Findings []string `json:"findings,omitempty"`
    Bounce   int      `json:"bounce,omitempty"`
    // TestSelection and SelectedTests are the verify report's test selection:
    // tests the index reaches from the changed files, selected and never run.
    TestSelection string   `json:"test_selection,omitempty"`
    SelectedTests []string `json:"selected_tests,omitempty"`

    // Diagnostic fields. Type names the session record the event came from and
    // Data is that record's own payload.
    Type string          `json:"type,omitempty"`
    Data json.RawMessage `json:"data,omitempty"`

    // Live status fields for KindStatus (retry backoff, context compaction).
    Phase       string `json:"phase,omitempty"`
    Attempt     int    `json:"attempt,omitempty"`
    MaxAttempts int    `json:"max_attempts,omitempty"`
    HTTPStatus  int    `json:"http_status,omitempty"`
    WaitMillis  int64  `json:"wait_ms,omitempty"`

    // Run summary fields for KindRunSummary ("run.summary"): emitted once when a
    // headless turn completes, with schema_version (currently 1), the outcome's
    // step and tool-call counts and the tool errors, beside the usage totals
    // (input_tokens, output_tokens, cost_nano_usd, unpriced_steps) and model.
    SchemaVersion int `json:"schema_version,omitempty"`
    Steps         int `json:"steps,omitempty"`
    ToolCalls     int `json:"tool_calls,omitempty"`
    ToolErrors    int `json:"tool_errors,omitempty"`

    // How the model's output decoded, on KindRunSummary. Each is absent when
    // zero, so a clean run carries none of them.
    MalformedCalls           int            `json:"malformed_calls,omitempty"`
    MalformedExhausted       bool           `json:"malformed_exhausted,omitempty"`
    MalformedExhaustedReason string         `json:"malformed_exhausted_reason,omitempty"`
    ToolSurfaceNarrowed      bool           `json:"tool_surface_narrowed,omitempty"`
    MalformedReasons         map[string]int `json:"malformed_reasons,omitempty"`
    FallbackParses           int            `json:"fallback_parses,omitempty"`
    FallbackFormats          map[string]int `json:"fallback_formats,omitempty"`
    ArgumentsRepaired        int            `json:"arguments_repaired,omitempty"`
    DuplicateIDsRefused      int            `json:"duplicate_ids_refused,omitempty"`
    ReasoningReclassified    int            `json:"reasoning_reclassified,omitempty"`
    PrefillDisproved         int            `json:"prefill_disproved,omitempty"`
    UnknownKinds             int            `json:"unknown_kinds,omitempty"`
    Panicked                 int            `json:"panicked,omitempty"`

    // Images carries multimodal image attachments associated with the event
    // (such as user-attached images on KindTurnStart or images returned by tools
    // on KindToolResult).
    Images []ImageAttachment `json:"images,omitempty"`
}

type ImageAttachment struct {
    MediaType string `json:"media_type"`
    Width     int    `json:"width,omitempty"`
    Height    int    `json:"height,omitempty"`
    ByteSize  int    `json:"byte_size,omitempty"`
    Alt       string `json:"alt,omitempty"`
    Source    string `json:"source,omitempty"`
    Data      []byte `json:"data,omitempty"`
}

type ModelUsage struct {
    Model              string `json:"model"` // "provider/model"
    InputTokens        int    `json:"input_tokens"`
    OutputTokens       int    `json:"output_tokens"`
    ReasoningTokens    int    `json:"reasoning_tokens,omitempty"`
    CacheReadTokens    int    `json:"cache_read_tokens,omitempty"`
    CacheWriteTokens   int    `json:"cache_write_tokens,omitempty"`
    WebSearchRequests  int    `json:"web_search_requests,omitempty"`
    CostNanoUSD        int64  `json:"cost_nano_usd,omitempty"`
    SettledCostNanoUSD int64  `json:"settled_cost_nano_usd,omitempty"`
    PricingSource      string `json:"pricing_source,omitempty"`
    UnpricedSteps      int    `json:"unpriced_steps,omitempty"`
}
```

### Reading the per-model usage line

Every finished turn emits one `turn.usage` event covering the turn's own agent
**and every sub-agent it dispatched**. Children can run on models other than
the parent's (a role's `model` placement), and the same thousand tokens cost
several times more on one model than another, so a token total alone cannot be
turned into money. The event therefore carries the split.

In the terminal it reads like this:

```text
  14500 in / 1450 out tokens
    cost at least $0.09 (3 step(s) unpriced) across 3 models:
    anthropic/claude-opus-5-5 · 1500 in / 150 out · $0.08
    anthropic/claude-haiku-5-5 · 4000 in / 400 out · cache 0 read / 300 written · $0.01
    local/qwen3 · 9000 in / 900 out · unpriced (3 step(s), no price table)
```

and with a single model it is one line under the token count, for example
`cost $0.02 · anthropic/claude-opus-5-5 · cache 1000 read / 200 written`.

- **The first line** is the total: every token the turn and its children
  consumed. It is the same figure the event's `input_tokens`/`output_tokens`
  carry.
- **`cost`** is the sum of every step's charge. Each step is priced on its own,
  from its model's own table (`budget.Prices`, the same table and arithmetic the
  spend cap uses), as its response arrives. Pricing per step matters: a table can
  switch to long-prompt rates on the size of one request, and pricing the
  summed usage would put short requests on the long rate.
- **`at least $X (N step(s) unpriced)`** means some steps ran on a model with no
  price table here — a local server, or a model the table does not list. Their
  tokens are counted; their cost is not known, so the figure is a lower bound.
  **`unpriced`** on a row means none of that model's steps could be priced. It
  is never shown as `$0.00`, because that would read as free.
- **One row per model**, keyed `provider/model`. The parent's own share and any
  children on the same model are merged into one row; what the children spent in
  total is also written to stderr by `manvi run` as `of that, N in / M out was
  spent by sub-agents`. A model is what a tier resolves to, so rows are the
  per-tier split.
- **`cache R read / W written`** is the prompt served from, and written to, the
  provider's cache. Writes are billed above a fresh input token and reads far
  below it, which is why two rows with similar token counts can differ in cost.
- In the TUI the figures are per turn: the session's meter accumulates across
  turns, and each line reports only what changed since the turn began.

`settled_cost_nano_usd` is the charge Manvi's budget ledger settled for the usage (the same
integer arithmetic as `budget.Prices.Charge`, long-prompt tiers and web-search surcharge included),
`pricing_source` names the pricer (`manvi_budget`) and `web_search_requests` the billed searches;
a consumer should read the settled figure rather than recompute spend from token counts. A
`task_id` set through the loop's `TaskID` attributes the usage to a task.

On the NDJSON stream the same numbers are `cost_nano_usd`, `unpriced_steps` and
`by_model[]`; `cost_nano_usd / 1e9` is dollars. Each child's own figures, with
its `model`, `cache_write_tokens`, `cost_nano_usd` and `unpriced_steps`, also
travel back to the dispatching agent in the fan-out tool's per-child `usage`.

### Kinds that exist only on the NDJSON stream

Three kinds are projected from the session log for `manvi run --json` and are
**not drawn** by the line renderer or the TUI (`ui.Kind.WireOnly`). A terminal
already says what they carry: `outcomeNotices` summarises a failed or degraded
check in prose and `turn.usage` prints the cost, so rendering both would say it
twice.

| Kind | From | Carries |
| --- | --- | --- |
| `step.usage` | `step/end` | One step's `input_tokens`, `output_tokens`, `reasoning_tokens`, `cache_read_tokens`, `cache_write_tokens`, `prompt_eval_ms`, `prompt_tokens_per_second`, `output_tokens_per_second` and `cost_nano_usd`, plus `settled_cost_nano_usd`, `pricing_source`, `web_search_requests` and `task_id` when the step was settled by the budget ledger. `unpriced_steps` is `1` when no price table covered the step, and then the cost is not a charge. A step that ended without a response (an early exit) has `no_response: true`, zero usage and `unpriced_steps` 0. Prefill duration and throughput are carried only when finite and positive. |
| `verify.report` | `verify/report` | `verdict`, `source`, `paths`, `findings`, `degraded` and `bounce`, for every verdict including `passed`; plus `test_selection` (the tests the code index reaches from the changed files, as "selected, not run" with index generation and staleness, or that the selection did not run) and `selected_tests` (capped at 20 names; the total is in the `test_selection` text). Nothing named there was executed. |
| `diagnostic` | `system/prompt_assembled`, `context/tool_result_compacted`, `context/overflow`, `tool/malformed`, `llm/decoding_compensated` | `type`, the session record's name, and `data`, its payload. For the prompt it holds the included and dropped sections, the token count, the budget and a SHA-256 `digest` of the exact prompt text: a digest that changes between turns means the provider's prompt-cache prefix went cold. A compaction's `data` carries sizes, not the shortened text. A payload over 16 KiB is replaced by `{"truncated_bytes":N}` and the event's `text` says so. |

`step.usage` is deliberately not `turn.usage`. `turn.usage` is one event per
turn covering the turn and its sub-agents, and consumers sum it; the per-step
lines are the breakdown of the parent's own steps and are not to be added to it.
A sub-agent's `step.usage` is not forwarded, because its tokens already reach
the parent's `turn.usage`. Its `verify.report` and `diagnostic` events are
forwarded, labelled with `agent`. A session log written before `step/end` carried
a payload yields no `step.usage`; a payload that cannot be read yields an
`error` event, as every unreadable record does.

---

## 2. The Elm Loop Architecture (`manvi/ui/tui`)

The full-screen TUI implements an Elm-style reactive loop (Input → Action → Dispatch → Effect → State Update), adapted from Grok Build's pager architecture:

```mermaid
stateDiagram-v2
    [*] --> Idle
    
    Idle --> DecodeInput : Keyboard / Mouse / Resize / Tick
    DecodeInput --> DispatchAction : Action (ActionFocus, ActionKey, ActionSend, etc.)
    
    DispatchAction --> ApplyUpdate : Update AppView State
    ApplyUpdate --> ExecuteEffects : Side-Effects (e.g. Goroutine Turn Run)
    
    ExecuteEffects --> PaintBuffer : Request Render Diff
    PaintBuffer --> Idle : Flush Diff Bytes to Terminal
```

```mermaid
flowchart TB
    subgraph AppView["AppView (Global State)"]
        GlobalStatus["Footer Status & Posture Banner"]
        GlobalShortcuts["Command Palette (Ctrl+P) & Dashboard (Ctrl+G)"]
        SessionTabs["Session List (Ctrl+N, Tab)"]
    end

    subgraph AgentView["AgentView (Per-Session State)"]
        Transcript["Scrollback Transcript (Virtual Scroll & Work Capsules)"]
        Inspector["Inspector Drawer (Ctrl+B: Think / Steps / Diffs / Info)"]
        ApprovalModal["Escalation Modal (Human Decision Prompt)"]
        PromptEditor["Multi-line Composer (Enter to send, Alt+E external editor)"]
    end

    AppView --> AgentView
```

### Key TUI Features

1. **Interactive Multi-Session Tab Strip**:
   - Visual tab bar displaying active sessions: `[ 1: S1 (ready) ]` `[ 2: S2 ⠋ ]` `[ + ]`.
   - Real-time status badges: busy spinner (`⠋`), pending human approval (`⚠`), and errors (`✕`).
   - Direct session navigation via `Ctrl+T` / `Shift+Tab` (next / previous), `Ctrl+N` (new session), mouse click hit-testing, and wheel-over-strip cycling.
2. **Live Dynamic Theme Switcher (`/theme`, `Ctrl+Y`)**:
   - Instant live switching between **Dark**, **Light**, **Terminal** (transparent `render.Default` background blending into the host terminal while keeping Fold M crimson accents and full status separability; also selectable via `MANVI_TUI_THEME=terminal`, `transparent`, or `adaptive`), and **Plain** (monochrome) themes without restarting the process.
   - Interactive theme picker overlay modal with live palette preview.
3. **Interactive Session Switcher Modal (`/sessions`, `Ctrl+S`)**:
   - Searchable overlay modal displaying all running and idle sessions with task IDs, token counts, elapsed time, and status chips.
   - Scheduled sessions are listed too. An open tab whose newest wake-up failed says so with the reason; a `[daemon]` row opens that session in a tab.
   - **Resumed sessions**: a tab opened by `-c`, `--resume` or a `[daemon]` row shows the banner, then the saved transcript. The store does not keep streamed deltas, so replies and thoughts are drawn from the settled messages. After each turn the replay repeats what the log recorded about how it ended (an end-of-turn check that failed, could not run or never ran, unreadable tool calls, decoding compensation, context overflow, a refusal, a cut-off or empty final answer, the step ceiling, a changed-file list that was cut short) in the words the live run used, and those entries count against `strict` as they did live. A turn that was cancelled or failed says so. A failure gives its class and any HTTP status, not the error text, which is not saved because it can quote the provider's response. The end of a turn is an optional payload on the log's `turn/end` event. A session saved before that payload existed can only show that a turn's last request got no response, and says that. After a `/compact`, the replay says the conversation above it was summarized, because the model no longer has it. At most the last 400 events are replayed, from the start of a prompt, under a notice saying how much earlier is not shown; that notice carries the number of overrides and every check that did not run or pass in the part left out, each check once, as `strict` counts it. A tab that takes in what another process added to its session (a finished wake-up) draws it the same way.
   - **Scheduled wake-ups (`/schedule`)**: the time is a delay (`30m`, `1h30m`, `2d`), a clock time (`14:30`, `5pm`), or `2026-12-26 09:00` / RFC3339, with an optional leading `in` or `at`; a time in the hour the clocks skip in spring moves past the jump (02:30 becomes 03:30 the same day). The session is saved before anything is scheduled, and a session with no turns yet is refused. A wake-up seen waiting or running is announced when it fails (with the reason) or finishes; while the tab is running a turn the transcript entry waits for the turn to end, so it cannot cut a streaming reply in two. `/schedule list` prints the reason too. The daemon `/schedule` starts keeps running when the TUI quits or its terminal closes: the exit sweep ends every other child process the TUI still has. With no daemon running, or one that runs no schedules, the status bar reads `sched: daemon off` instead of a countdown and `/schedule list` marks past-due wake-ups `overdue`. Opening the TUI does not start the daemon. A daemon `/schedule` starts never gets a provider key from the environment, as no child of `manvi` does, so a wake-up on a provider whose key is only in the environment fails. `/schedule` warns and names the variable; to run such wake-ups, start `manvi serve --listen <socket> --schedules` by hand in the project, from a shell that has it. The warning says "unless" when the daemon was already running, because the TUI cannot see what that one was given. Keyless local servers and the macOS Keychain fallback need nothing.
   - **Approvals parked by the daemon** open a card in the session's own tab, or in the oldest open tab, naming the session that asked. A card is only ever decided by the operator: with no tab to show it, or when its tab closes, the approval stays parked and the card is raised again. A card whose approval the daemon no longer holds is withdrawn, and an answer the daemon did not take is reported.
4. **Uniform Pointer Grammar (mouse or trackpad)**:
   - Every list surface — palette, pickers, help, dashboard — follows one rule: a left click moves the highlight, a left click on the highlighted row confirms it, and a left click outside a floating surface dismisses it. Hover highlights without stealing the keyboard's selection, and non-left buttons never confirm anything.
   - The wheel scrolls the topmost surface regardless of what is behind it: an open overlay pages, an unanswered approval card moves between its options, the session strip cycles sessions, and only then the transcript scrolls.
   - Hit tests read the geometry the last frame actually drew; session membership changes invalidate the record rather than letting a click land on a removed session's ghost.
5. **Fan-Out-Ready Dashboard (`Ctrl+G`)**:
   - Arrow keys (`↑↓←→`, `hjkl`), page keys, and `g`/`G`/`home`/`end` navigate the session list; the drawn window follows the selection so fleets larger than the screen stay reachable, with overflow cues in both directions.
6. **Settings Picker (`/settings`)**:
   - Searchable overlay listing every setting in the catalogue with its value, origin layer, and mutability scope.
7. **Rich Markdown, Syntax Highlighting & Unified Diffs**:
   - A reply is laid out as markdown: headings, bulleted and numbered lists that wrap beside their marker, quotes, rules, bold and inline code. A fenced block is drawn behind a rule down its left edge (`│ `), tabs expanded and long lines wrapped; the fence lines themselves draw nothing. Neither a code block nor inline code sits on a fill.
   - Whatever belongs to a list item is set in as far as it was written, up to eight columns and less in a narrow pane: a second line of text and the rows it wraps to, a quote, a table, a code block. A fence may open beside the marker itself (`` 1. ```bash ``); the marker is drawn ahead of the block, and the block can be copied like any other. Its first line says how much indentation the block loses; a diff written at the margin keeps its sign column. A diff set in by less than the marker's text loses those blanks when it opens with a hunk or file header, or with a `+` or `-` behind two blanks or more; otherwise they are read as a context line's own.
   - Four columns of indentation after a blank line, outside a list (an item marked `+` included), is code: it is drawn as written. A thought is the exception, as its preview starts partway through the text.
   - A table row with fewer cells than the head is filled up with empty ones, and what a row has over stays in its last cell.
   - A backslash that ends a line to break it there is not drawn. One after a blank (a shell continuation) or at the end of a path stays.
   - A line is wrapped after a `/`, `-` or `?` inside a word, never at a `-` of a flag (the first 64 bytes of a word that opens with `-`), of a signed number, or in the scheme of an address. A word wider than the pane is cut where the pane ends.
   - Syntax highlighting for `go`, `rust`, `json`, `bash`, `python`, and `sql` inside a fence.
   - A unified diff is coloured (`+` additions in green, `-` deletions in red, `@@` hunk headers in blue) in two places only: a fence marked `diff` or `patch`, and what a tool printed from its first hunk header on. A `- item` in a reply is a list item.
   - What a tool printed is never read as markdown. It is drawn as it was printed, one step quieter than the reply around it.
8. **A Transcript Read in Blocks**:
   - A blank row separates blocks: what was said (by the operator or the model), the work between, and notices. The work of a turn is one run of rows with no blank row inside it: a thought, a tool call, and a policy decision or approval on a call are a row each.
   - What the operator asked is wrapped in full, in bold behind a `›` mark in the brand's red, with the time it was asked at the row's edge. It has no fill behind it.
   - A model's thinking is one entry. While it arrives it is a `Thinking…` heading over its last six rows; once anything else arrives it folds to the one row `Thought for 9s`. `Enter` on it in the transcript opens it whole. The rows are drawn with the code blocks opened above them taken into account. Once later work has folded into a capsule, a live thought is one strip above the working row that shows its newest words. Blank text between a thought and a call is not a reply: it draws nothing and does not split the work around it.
   - A tool call reads as what is being done and to what (`Reading reader.go`, `Running go test ./...`, `Starting 3 subagents reader, tests, docs`), in the secondary text colour, a step quieter than the reply; the one coloured thing in the work log is a file the turn edited, wrote or deleted. A call that has returned, a result that passed and a thought share one quiet mark (`•`); a call still running keeps the tool mark (`⚙`), and a failure, a grant, a caution and an unrun check keep marks of their own. The wording is a table keyed by tool name (`manvi/ui/tui/activity.go`); a tool with no entry is `Using <tool>` with its arguments. When its result arrives straight after it, the two are one row: the outcome's mark, the call in the past tense, and how much came back (`• Read reader.go · 213 lines`). An edit also says how many lines it added and removed (`Edited reader.go  +3  -1`). One line of output is shown in place of the count where the row has room for it; more than one line is counted, never sampled. A failure says so on the call's row (`✕ Ran go test ./... · failed`) and keeps the first eight lines of what it printed, set in behind a rule in the failure colour, with a `… +N lines` row; a failure of one line is said on the call's row instead (`✕ Editing reader.go · target not found`). A call that failed stays in the present (`Editing`), because the past would say a change was made that was not; a command is `Ran`, because it ran. `Enter` opens any result whole.
   - A call keeps its own row when its result does not come straight after it: a policy decision or an approval between them stays under the call, and two calls running at once are not paired. The result then sits under them without naming the call again, and the call's own row says how it came out: an edit's size once it worked, `· failed` when it did not. A result that only repeats the decision above it draws nothing: the loop logs a gate's verdict as the decision and again as the result (`agent/loop.go` `recordCall`), so a refusal was the same sentence on two rows. Neither does one that only confirms the call above it (`patched reader.go (2148 bytes)` under `Edited reader.go`). A result carrying a qualification of its own is always drawn.
   - A policy decision names its rule and severity on the same row where they fit (`… · exec.allowlist (warn)`), and on the next row where they do not. A grant, a demotion, an unrun check or a weakened setting is printed under the entry whether it is folded or not.
   - A check that could not run on call after call is one row in its block of work, in full and with the number of calls (`checks that did not run: code graph index is stale ×20`), pinned under the folded block in both verbosity modes. Only a decision that says nothing else, in the same words and from the same agent, is counted this way: a different wording, a rule, a grant or a weakened setting keeps its row. Opening the block and unfolding the row shows every call. The Steps tab counts the same way, and shortens a check's wording before it drops the count.
   - `checks that did not run` is the label for every degraded entry except the outcomes the end-of-turn summary is known to write (`ui.SplitDegraded`: the check ran and failed, the answer was cut off, arguments were repaired). Those are labelled `not a clean result` and counted as caveats, and the run is no more strict for it.
   - The `not a strict run` row says what is news first: checks that could not run, caveats, overrides, flags off default, then the posture. A row too narrow gives up the posture sentence, which the footer names, then the long wording (`not strict: 1 check unrun; 1 flag off`). Under yolo `all gates off` stays. A check that reports a count (`N unrecorded site(s) in code graph`) is one check, listed with the largest count seen.
   - The one row under the composer is the footer (`DrawFooter`): what the session is on the left, the keys of the moment and `F1 more` on the right, which is the last key a narrow row gives up. The keys leave room for the posture and the model, and the rest of the status drops segments to fit. A notice (more approvals waiting, a transcript scrolled back) outranks the model but never the posture. The throughput sparkline is drawn only on a footer of 110 columns or more. The rest of the bindings are listed by `F1` and in the palette.
   - Colour is kept to the brand's red (the interface), one blue (a file a turn changed, and code in a reply), greys (text) and the failure red; green is a line a diff adds, or the count of them. No status colour is used as a fill. The outcomes that are not a plain pass are told apart by their mark and by type: a demotion is bold, a pass a grant cleared is underlined, a pass reached without a check running is slanted and underlined.
9. **Working Row**:
   - While a turn runs, the row above the composer shows a spinner, what the turn is doing (`Thinking`, `Writing`, what a running call is doing — `Reading reader.go`, `Using <tool>` — or `Preparing <tool>` while the model still writes a call's arguments, otherwise `Working`), how long it has run, how long since it last produced anything once that passes fifteen seconds, and `ctrl+c to interrupt`. An approval card takes its place. Arguments that are arriving count as activity (`ActionToolArguments`, posted at a call's start and then at most once a second by an observer on the session log); the call itself is drawn once it is logged, and the NDJSON stream does not carry this. The terminal's tab says `cancelling` once a turn is being cancelled, and stops saying `thinking` when a retry discards the thought.
   - The status holds what the session is, not what it is doing: posture, task, model, tokens, grants (and the session count). It is the left of the footer row under the composer, on the screen's own ground; nothing is pinned to the top of the screen. Too narrow for all of it, it drops whole segments, least important first; the posture is never dropped and the grant count goes last. The posture is a word, not a filled chip: quiet for strict, bold for a relaxed posture, the failure colour for yolo. A run that is not strict says so on a row of its own directly above the composer, and the composer's frame is a neutral rule rather than the brand colour.
10. **Numbered Composer Paste Chips, Clipboard Paste (`Ctrl+V`), History Search (`Ctrl+R`), `@` Completion & External Editor (`Alt+E`)**:
   - **Paste Chips (`Ctrl+O` expands)**: Pastes larger than 200 characters collapse into numbered chips (`[pasted N chars #k]` or `[pasted L lines · N chars #k]`) with monotonically increasing sequence IDs. Chips are pruned when deleted from the editor buffer, dropped completely on prompt submit, and expanded strictly left-to-right once to prevent recursive or out-of-order expansion.
   - **Clipboard Paste (`Ctrl+V`)**: Reads plain text from the local OS clipboard (`pbpaste`, `wl-paste`, `xclip`, `xsel`) when not in an SSH session (`SSH_TTY` / `SSH_CONNECTION`) and delivers it as an `ActionPaste`.
   - **Prompt History Search (`Ctrl+R`)**: Opens a searchable overlay (`HistoryOverlay`) over prior prompt submissions and loads the chosen entry back into the composer.
   - **`@` File Context Completion**: Typing `@` at a word boundary opens an inline completion dropdown populated by `Host.(FileCompleter).Files(query)` alongside `/` slash-command completion.
   - **External `$VISUAL`/`$EDITOR` Composition (`Alt+E` / `F4` / `/edit`)**: Expands any paste chips into a private `0600` temporary markdown file (`manvi-prompt-*.md`), closes it before launching the editor, stops and joins the input reader via `CloseAndWait()` (`poll(2)` + self-pipe on Unix so no keystrokes are stolen), pauses frame, desktop notification, and OSC 52 writes (`ttyPaused`), temporarily leaves raw mode, alternate screen, mouse, focus, and Kitty keyboard modes via `term.Terminal.RunExternal`, runs `$VISUAL` (falling back to `$EDITOR`, resolving bare names across trusted absolute `PATH` directories outside cwd/repo and accepting operator-pinned absolute paths, never via `sh -c`) off-loop with `childenv.Inherit()` so running turns keep draining without blocking, restores terminal modes, restarts input reading, re-queries terminal size, invalidates the painter, sanitizes C0/C1 controls, and delivers the edited draft to the originating `SessionID` via `ActionSetDraft` (staying undoable with `Ctrl+Z`, and preserving the original draft on non-zero exit or unchanged content). Note: on macOS terminals where "Use Option as Meta" is disabled, `Option+E` sends a dead key (`´`); use `F4` or `/edit` as a fallback.
11. **Turn Work Capsules & Pinned Safety Invariant (`Ctrl+O` / `/stack`)**:
   - In interactive sessions (`adaptiveWork`), contiguous runs of intermediate turn work (`KindReasoning`, `KindToolStart`, `KindToolResult`, `KindPolicy`, `KindApproval`, `KindApprovalDone`) collapse into a single expandable **Work Capsule** header showing disclosure chevron, elapsed duration, activity counts, and edit diff totals (`Worked 4s · 1 thought · 1 read · 1 edit (+2 -1)`).
   - Quiet mode counts standing policy exceptions in the header and groups repeated command failures by agent. Narrow panes wrap the counts. Blocks, approval decisions, grants and unexpected missing checks remain visible.
   - Click a header or press `Enter` or `e` in scrollback to toggle a section. Double-click an operation or press `Enter` to inspect its details. Closing the section in quiet mode folds the details again.
   - In quiet stacked mode, `Ctrl+F` also searches command options omitted from the summary and opens the matching result. In scrollback, `R` expands all, `E` folds all and `v` toggles verbosity. Use `/stack` to toggle grouping. It changes the view only; `/compact` is a different command (below).
   - **`/compact` summarizes the conversation.** The session's own model writes a summary, which takes the place of every earlier message in the context window, and the next prompt continues from it. The transcript on screen is untouched. It needs an idle session, costs one model request, and prints the summary with the estimated tokens it saved. A summary that was cut off, refused, empty or no smaller than the conversation is discarded and the conversation is kept. See [Agent & Turn Lifecycle](AGENT_AND_TURN_LIFECYCLE.md#summarizing-the-conversation-compact-and-automatic). The same thing happens by itself when the context is nearly full, and the transcript says so; `harness.auto_compact=false` turns that off.
12. **Toggleable Inspector Drawer (`Ctrl+B` / `/inspector`)**:
   - Right-hand Adaptive Workbench drawer (`manvi/ui/tui/inspector.go`) split side-by-side when terminal width is at least `116` columns (from `28` to `115` columns explicit `Ctrl+B` or `/inspector` opens it as a centered modal overlay with its own key and mouse routing — never auto-opening on resize so shrinking a wide pane falls back to the compact live-thinking strip — and below `28` columns refuses with a warning notice; auto-opens on new sessions at width `>= 132` columns).
   - Four tabs (`]` / `[` or click): **Think** (live regenerating reasoning trace with `h`/`l` or `←`/`→` step selection; past 2,000 lines or 64 KiB a live thought drops its earliest lines and says how many, and a finished one is shown from its start), **Steps** (turn steps and nested sub-agent activity), **Diffs** (synthesized unified diffs of edited files with `h`/`l` or file-list selection), and **Info** (posture, model, task, and session token/cost summary).
   - Press `y` or click the copy button to copy the active tab's content, `Tab` to cycle focus into the drawer, and `Esc` to return to the composer.
13. **Cell Drag-to-Select, Smart Copy Menu (`Y` / `/copy`) & Clipboard Output**:
   - **Cell Drag-to-Select (`selection.go`)**: Left-dragging across the transcript tracks selection in layout-row coordinates (surviving scrollback movement), strips the 3-column left gutter and leading code-block rules (`│ `), trims trailing spaces, and copies on mouse release. Only the release that ends a selection copies it; a later click on the copy menu, a scrollbar or a tab leaves the clipboard alone. Wrapped lines are rejoined with the blanks the wrap dropped. In a side-by-side diff the drag takes only the column it started in, without the other side or its line numbers, and a code block's language label and the `BEFORE | AFTER` header are left out when the drag also covers code.
   - **Double and Triple Click**: Double-click copies the word, file path or whole web address under the pointer, query and wrapped rows included. Triple-click copies the unwrapped line.
   - **Smart Copy Menu (`Y` in transcript, `/copy`)**: Searchable overlay (`CopyOverlay`) offering active drag selection, selected transcript entry, full last assistant reply, each fenced code block individually (`Code block #N (lang)`), last edit diff, and latest thinking trace. A last block whose closing fence never came is listed as `unfinished`, and is not offered as a command to run. Of a `bash`, `sh`, `zsh` or `shell` block that opens with a `$ ` prompt, comments aside, only what was typed at the prompts is offered as commands; any other is read as a script, and all of it is offered.
   - **Nothing to Copy**: `y` or right-click on a row without text shows a notice instead of staying silent. For a command that printed nothing the notice names `Alt+X`, which lists the command itself.
   - **Commands from Replies**: In a shell code block that shows `$ ` prompts, `Alt+X` and the suggested-command list take only the prompted lines. Everything else in it is output.
   - **Local + DCS-Wrapped OSC 52 Clipboard (`clipboard.go`, `run.go`)**: In local sessions (not over SSH), writes the full untruncated text off-loop via native OS tools (`pbcopy`, `wl-copy`, `xclip`, `xsel`) so large copies are never truncated or stall the UI loop. Over SSH (`SSH_TTY` / `SSH_CONNECTION` / `SSH_CLIENT`), when native copy fails, or where there is no native tool (Windows, and WSL without a display), falls back to OSC 52 (capped at about 73 KB of text, 100,000 bytes encoded) wrapped automatically in tmux (`$TMUX`: `\x1bPtmux;\x1b...\x1b\\`) or GNU screen (`$STY`: `\x1bP...\x1b\\`) DCS passthrough. Inside tmux 3.3+, ensure `set -g allow-passthrough on` is enabled in `~/.tmux.conf` so DCS-wrapped OSC 52 reaches the host terminal.
14. **File Viewer & Inline Images (`/view`, `fileview.go`, `images.go`, `render/painter.go`)**:
   - `/view` takes a path and the forms a location is printed in: `PATH:LINE`, `PATH:LINE:COLUMN`, a trailing colon, and `PATH#LLINE`. When no file has the shorter name, the argument is tried as a file name. A line past the end opens the last one and says so. An absolute path may name the workspace through a link to its root. Everything below the root is still read through no link, and a path outside the workspace is refused.
   - `PgUp` / `PgDn`, `Space` and `Ctrl+U` / `Ctrl+D` move the page and the active line together. `/` always starts a new search, and `Enter` with nothing typed keeps the last one. A match beyond either edge is panned to. On a file read in part (over 512 KiB) the header counts lines as `N+`, a banner gives the bytes read out of the file's size, and `Y` reports the first part of the file rather than the file.
   - Latin-1 text is converted and labelled in the header, wherever in the part read its first accented letter is. Other files that are not UTF-8 show the binary notice. A PNG, JPEG, GIF or WebP of up to 8 MiB is drawn as a picture instead. One that cannot be drawn keeps the notice, with its size in pixels and the reason.
   - A picture is drawn in half-blocks, and by the terminal itself where it speaks the Kitty or iTerm2 protocol, for attachments, tool results and Markdown images alike, also for an image on the last line of a reply. Half-blocks need an image of at most 8 megapixels that is not a WebP. Kitty also shows larger PNGs, and iTerm2 all four formats. An image nothing can show is its header row and a `no preview: …` reason, with no blank rows under it. In the transcript the terminal draws it over the rows laid out for it, so a paragraph collapsed to one row shows none. While a reply or a thought streams, the pictures it names are kept, up to 32 of them and 32 MiB, and one is read and decoded again only when its file changes, or drawn anew for another width, theme or protocol.
   - Moving a picture on a Kitty terminal places it again without sending its pixels again. Up to eight images are kept there, and all are freed on a full repaint, on exit, or when none is on screen. On iTerm2 the cells under a standing picture are not rewritten, as that would replace it. A notice or an overlay takes away a picture it covers.
   - `/attach` takes a path as typed first, then as a shell or file manager writes it: `~/`, backslash-escaped blanks, and `file://` URLs of this machine.
15. **Clean Signal Shutdown & Crash Resilience**:
   - Stop signals (`SIGTERM`, `SIGHUP`, `SIGINT`) follow the clean quit pathway: the alternate screen is exited, mouse reporting and bracketed paste are disabled, the tty is restored to cooked mode, running turns are cancelled and waited for, and held task leases are released before exit with status 1 (`stopped by <signal>`).
   - Panics on turn goroutines are caught and converted to transcript errors, persisting the session log and writing stack traces to stderr only after the terminal is restored. Any open tool calls left by an interrupted turn receive explicit error results so that durable session logs never hold orphan `tool_use` entries.

### Complete Keyboard Shortcuts Reference

| Shortcut | Scope | Action |
|---|---|---|
| `Ctrl+P` | Global | Open Command Palette / Fuzzy Tool Action Picker |
| `Ctrl+N` | Global | Spawn new concurrent agent session tab |
| `Ctrl+S` | Global | Open Interactive Session Switcher Modal (`/sessions`) |
| `Ctrl+Y` | Global | Open Live Theme Switcher Modal (`/theme`) |
| `Ctrl+G` | Global | Toggle System Telemetry Dashboard & Active Task Inspector |
| `Ctrl+B` | Global | Toggle Inspector Drawer (`Think` / `Steps` / `Diffs` / `Info`) |
| `Ctrl+O` | Global / Prompt | Expand paste chips in composer, or toggle Work Capsules (`/stack`) |
| `Ctrl+T` / `Shift+Tab` | Global | Cycle to the next / previous session |
| `Tab` | Global | Cycle focus: Composer → Transcript → Inspector (when open) |
| `F1` / `Ctrl+X` | Global | Show keyboard shortcuts and help (`/help`) |
| `Ctrl+C` | Global | Cancel running turn (or double-press to clear draft when idle) |
| `Ctrl+Q` / `Ctrl+D` | Global | Quit (double-press confirmation; `Ctrl+D` deletes in Prompt) |
| `Ctrl+Z` | Global | Suspend TUI and restore host terminal |
| `Ctrl+L` | Global | Force full terminal redraw |
| `Enter` | Prompt | Send prompt (or insert newline in multiline mode) |
| `Shift+Enter` / `Alt+Enter` | Prompt | Insert newline |
| `Ctrl+M` | Prompt | Toggle multiline mode |
| `Alt+E` / `F4` | Prompt | Compose/edit draft in external `$VISUAL` / `$EDITOR` (`/edit` fallback) |
| `Ctrl+R` | Prompt | Open searchable prompt history (`HistoryOverlay`) |
| `Ctrl+V` | Prompt | Paste plain text from local OS clipboard |
| `Ctrl+Z` / `Ctrl+_` | Prompt | Undo prompt edit |
| `Ctrl+Y` | Prompt | Yank from kill ring |
| `Esc` (2×) | Prompt | Clear current draft |
| `↑` / `k`, `↓` / `j` | Transcript | Select previous / next entry |
| `e` / `Enter`, `E`, `R` | Transcript | Toggle entry or capsule fold / fold all / expand all |
| `Ctrl+F` / `/`, `n` / `N` | Transcript | Search transcript / next or previous match |
| `y` / `Y` | Transcript | Copy drag selection or entry / open Smart Copy Menu (`/copy`) |
| `i` | Transcript | Toggle Inspector Drawer |
| `pgup` / `pgdn`, `Ctrl+U` / `Ctrl+D`, `g` / `G` | Transcript | Page / half-page / jump to top or bottom |
| `Esc` | Transcript | Return focus to composer & clear selection |
| `]` / `[` | Inspector | Next / previous tab (`Think`, `Steps`, `Diffs`, `Info`) |
| `←` / `h`, `→` / `l` | Inspector | Previous / next reasoning step or edited file diff |
| `↑` / `k`, `↓` / `j`, `pgup` / `pgdn` | Inspector | Scroll drawer body |
| `y` | Inspector | Copy active tab content |
| `Esc` | Inspector | Return focus to composer |
| `↑↓←→` / `hjkl`, `pgup` / `pgdn`, `g` / `G` | Dashboard | Navigate sessions |
| `Enter` / `r` / `Ctrl+X` / `Esc` | Dashboard | Open / rename / close highlighted session / back |

### The Mark, the Tab Title and Progress

**The mark in motion (`manvi/ui/logo`).** The empty screen draws the Fold M from quadrant block characters. It unfolds along the ribbon when the screen opens, a light crosses it every nine seconds, and a keypress sends one. Motion is a pure function of the frame tick, so a frame can be reproduced from its tick alone.

**Busy indicator.** While a turn runs, the working row above the composer shows the one-line mark (`▞▚▞▚`) with a light lapping it in place of the spinner. The light steps every other tick. Once the turn has gone thirty seconds without progress the mark keeps its place and its colours and goes bold, as the row's label does: the terminal UI has no warning colour left to turn it. The spinner is the fallback when `MANVI_FX` is off, at 16 colours (one red cannot show a light crossing), without block characters, or when the row would not fit whole with the mark, its label and the note after it. The tab strip's badge is unchanged.

**Terminal tab title (`manvi/ui/term`, `manvi/ui/tui`).** After each frame the runner hands the terminal a title and a progress state, and each is written only when it changes. The title is the still mark, a state and the session, for example `▞▚▞▚ working · session two (+1)`. With several sessions the most urgent state wins: approval, then failed, stalled, running, done.

**Progress.** OSC 9;4: busy while a turn runs, paused on a pending approval, error after a failed turn. Unless `MANVI_TERM_PROGRESS` says otherwise, it is sent only to terminals known to draw it and not inside tmux or GNU screen. Title and progress are both put back when the TUI stops or suspends. `MANVI_TERM_TITLE` and `MANVI_TERM_PROGRESS` are documented in [CLI & Configuration](CLI_AND_CONFIGURATION.md).

---

## 3. Damage-Diffed Painter

Unlike terminal libraries that redraw the entire screen on every frame, MANVI's painter maintains two in-memory cell grids: `front` (currently displayed on terminal) and `back` (newly computed layout).

```mermaid
sequenceDiagram
    autonumber
    participant Engine as TUI Render Loop
    participant Back as Back Buffer (Grid)
    participant Front as Front Buffer (Grid)
    participant TTY as stdout (/dev/tty)

    Engine->>Back: Paint Layout (Widgets, Panes, Modals)
    Engine->>Engine: Compare Back[y][x] vs Front[y][x]
    alt Cell Changed (Damage Detected)
        Engine->>TTY: Move Cursor (CUP: \x1b[y#59;xH) + Paint Runes + SGR Style
        Engine->>Front: Update Front[y][x] = Back[y][x]
    else Cell Identical (No Change)
        Engine->>Engine: Skip Cell (Zero Bytes)
    end
    alt No Cells Changed Across Frame
        Engine->>TTY: Emit 0 Bytes (Quiet Idle Tick)
    end
```

### Benefits

- **Zero Flicker & DEC 2026 Synchronized Output**: No full-screen clear codes (`\x1b[2J`) during normal updates. `Painter.SetSynchronized(true)` wraps non-empty frame flushes in DEC Mode 2026 (`\x1b[?2026h` … `\x1b[?2026l`) so terminals supporting synchronized updates paint atomically without tearing.
- **Minimal Bandwidth**: Idle ticks write exactly 0 bytes over SSH connections (even with synchronized output enabled).
- **Accurate Widths**: Full East Asian Width (Ambiguous / Fullwidth) and emoji handling in pure Go.
- **Combining Marks Cap**: Cells limit combining marks to at most 30 (`render.MaxCombPerCell`, conforming to UAX #15 Stream-Safe Text Format) to eliminate rendering stalls from runaway or adversarial Unicode combining sequences.
- **Linear-Time Long Line Layout**: Long unbroken lines (minified JSON, base64 blobs) wrap in linear time (`render.Line.Wrap`). Streamed open lines, indented ones too, keep rows before the last two in their final form, redrawing only the tail each frame.

---

## 4. Pure Go Terminal Input Decoder

Terminal input is decoded as a pure state transition function over raw byte slices: `decode(buf []byte, flush bool) (Event, int)`.

```mermaid
flowchart TD
    RawBytes["Raw Bytes from stdin"] --> Decoder{"Decode State Machine"}
    
    Decoder --> SingleByte{"Single Byte?"}
    SingleByte -- 0x09 --> CheckTab["KeyTab (Disambiguated from Ctrl+I)"]
    SingleByte -- 0x0A / 0x0D --> CheckEnter["KeyEnter"]
    SingleByte -- 0x1B --> CheckEscape{"Flush or Pending Bytes?"}
    
    CheckEscape -- Flush / Alone --> KeyEsc["KeyEscape"]
    CheckEscape -- Followed by [ --> ParseCSI["Parse CSI Escape Sequence"]
    
    ParseCSI -- [A, [B, [C, [D --> ArrowKeys["Up / Down / Right / Left"]
    ParseCSI -- [200~ ... [201~ --> PasteBlock["Bracketed Paste Event (Atomic)"]
    ParseCSI -- [<0;x;yM --> MouseEvent["Mouse Click / Scroll Event"]
```

### Ambiguities Resolved by Unit Test

1. **Tab vs Ctrl+I & Kitty CSI-u Negotiation**: `term.Options.KittyKeyboard` negotiates Kitty keyboard disambiguation (`\x1b[>1u` on start/resume, `\x1b[<u` on stop, suspend, or external-editor yield), and `decodeCSI` parses `ESC [ codepoint ; modifiers u` while validating `utf8.ValidRune` so `Shift+Enter`, `Alt+E`, and `Tab` vs `Ctrl+I` resolve unambiguously without letting invalid or surrogate codepoints enter the composer.
2. **Esc vs Arrow Keys**: Lone `0x1B` emits `KeyEscape` only when no CSI bytes follow within the read deadline.
3. **Bracketed Paste**: Multi-line pasted text is parsed as a single `input.Paste` payload in linear time, bookmarking search offsets across chunk reads to avoid quadratic re-scans, and preventing premature submission if the paste contains carriage returns.

---

## 5. ANSI Color Reduction Matrix

MANVI dynamically adapts its color palette based on terminal capabilities:

```mermaid
flowchart LR
    RGB["24-bit TrueColor (#C9384A)"] --> Detect{"Terminal Capability Profile"}
    Detect -- COLORTERM=truecolor --> PassRGB["TrueColor Direct (24-bit RGB)"]
    Detect -- 256 Color --> Reduce256["Distance Nearest Match (ANSI-256)"]
    Detect -- 16 Color --> Reduce16["Weighted Metric Reduction (ANSI-16)"]
    Detect -- NO_COLOR / Monochrome --> Plain["Plain Palette + Underline/Bold Fallbacks"]
```

### ANSI-16 Reduction Finding

Because standard ANSI-16 color conversion metrics are weighted heavily toward green luminance, deep red colors (such as `#C9384A`) collapse to *Bright Black* on 16-color terminals. To maintain legibility of critical UI elements:
- Deep dark red is used exclusively for background filled shapes (tiles, selection bands).
- A lighter, saturated red is used for text, glyphs, and status indicators.
- Under `NO_COLOR`, the outcomes that are not a plain pass keep distinct glyphs (`✕`, `⚠`, `◈`, `◐`), and without Unicode every outcome is an ASCII tag (`ok`, `XX`, `!!`, `G>`, `??`), rather than relying on color. With Unicode a plain pass carries the routine mark `•` at every colour depth.

---

## 6. Attended Approver Modal

When a soft rule triggers under `strict` posture in the interactive TUI, execution pauses and presents an approval dialog:

```mermaid
flowchart TD
    Block["Write Gate Blocks Unplanned File: src/helper.go"] --> CheckTUI{"Is Attended TUI Active?"}
    CheckTUI -- No (CLI/CI) --> Deny["Return Policy Error to Model"]
    CheckTUI -- Yes --> OpenModal["Render Modal on Top of Transcript"]
    
    OpenModal --> PromptUser["Display Rule and the Whole Subject (path or command)"]
    PromptUser --> Choice{"Operator Input"}
    Choice -- "[2] / [enter] on Allow Once" --> RequestReason["Prompt for Justification Reason"]
    Choice -- "[1] / [esc] Deny" --> SendDeny["Reject Tool Call & Inform Model"]
    
    RequestReason --> IssueGrant["Issue Scoped Human Grant in Ledger"]
    IssueGrant --> ResumeExecution["Allow Tool Execution & Resume Turn"]
```

### Type-Ahead Protection & Input Gating

To prevent accidental permission grants when an operator is typing into the composer as an approval request arrives:
- **Activation Quiet Period**: An approval card takes no input until it has been painted and 400 ms have passed since the later of that paint and the last input it refused. Type-ahead bursts of any length are dropped rather than replayed.
- **Mouse Safety**: Only the left mouse button operates the card; middle or right clicks do nothing. Wheel scrolling over the card navigates choices without confirming.
- **Whole Subject**: The card, the transcript entry and the line renderer lay the subject out through one function (`ui.DecisionRows`): wrapped, never cut, with newlines and tabs drawn as `\n` and `\t`, and labelled `command` or `path` from the event's `subject`. A subject longer than 8 rows scrolls with `pgup`/`pgdn`, and the allow option stays unarmed until the last row has been on screen. Deny is never gated.
- **Withdrawn Cards**: When the request's context is cancelled or times out, the card is retired with a `withdrawn: cancelled before an answer` entry, and a late answer to it is refused.
- **Escape / Quit Priority**: `Esc`, `Ctrl+C`, and quit shortcuts remain active immediately without activation delay to refuse or abort.
- **Overlay Isolation**: Closing an overlay (such as the command palette) over a card restarts the 400 ms quiet period.

---

## 7. Related Documentation

- [Documentation Index](README.md)
- [Why MANVI is Different (Comparison)](COMPARISON.md)
- [Technical Architecture Specification](ARCHITECTURE.md)
- [Policy & Safety Engine Specification](POLICY_AND_SAFETY.md)
- [CLI & Configuration Reference](CLI_AND_CONFIGURATION.md)
- [Hardening Ledger & Defects](HARDENING_LEDGER.md)

