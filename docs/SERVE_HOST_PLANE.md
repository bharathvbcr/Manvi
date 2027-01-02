# Embedded Stdio Host Plane (`manvi serve`)

`manvi serve` exposes MANVI's policy enforcement engine, local-LLM preparation pipeline, and capability discovery to external host processes (editors, IDEs, desktop applications, VS Code/JetBrains extensions) over standard input/output (`stdin`/`stdout`).

---

## Wire Protocol & Transport

- **Transport**: Line-delimited JSON (NDJSON) over standard input (`stdin`) and standard output (`stdout`).
- **Request Format**: One JSON object per line on `stdin`, containing a caller-assigned `"id"`, an `"op"` (operation name), and optional `"params"`.
- **Response Format**: One JSON object per line on `stdout`, containing matching `"id"`, `"ok"` (boolean), optional `"result"`, and optional `"error"`.
- **Diagnostics**: Warnings, logs, and trace telemetry are emitted exclusively to standard error (`stderr`), never corrupting the `stdout` NDJSON stream.
- **Zero Cgo / Cross-Language Boundary**: Non-Go host applications (TypeScript/Node, Rust, Python, Kotlin, C#) integrate directly without C shared libraries (`.so`/`.dylib`/`.dll`) or FFI overhead.
- **Graceful Shutdown**: The server handles `SIGINT`, `SIGTERM`, and clean `EOF` on `stdin` without writing truncated lines.
- **Line Cap**: A request line past 8 MiB is refused with `E_TOO_LARGE` — correlated by id where one can be recovered from the line's head — and the session **continues**; other in-flight calls are unaffected.
- **Forward Compatibility (Protocol 1)**: Responses always ignore unknown fields, and requests ignore unknown additive fields by default on all non-security v1 operations while still enforcing valid UTF-8, single JSON object framing, no duplicate keys, no trailing data, and per-operation byte caps. Narrow security-sensitive surfaces fail closed on unknown fields so a policy or harness widening is never silently dropped:
  - `harness.resolve` (top-level params and nested `spec`) rejects unknown fields with `E_BAD_REQUEST`.
  - The nested `harness` object in `work.runs.managed.prepare` rejects unknown fields with `E_BAD_REQUEST` (while the top-level `work.runs.managed.prepare` object remains lenient).
  - `work.review.pr` rejects unknown fields with `E_BAD_REQUEST`.
  - Deprecated `--legacy-workbench-crud` `dc-store` passthrough operations reject unknown fields with `invalid_input` in `dc-store`.
  - `hello.strict_ops` advertises the exact list of served operations that reject unknown top-level request fields (populated directly from the router's registered metadata), and `contracts/serve.ops.schema.json` publishes the per-operation `unknown_request_fields` map (`"ignore"` or `"reject"`). When `strict_ops` is absent from an older v1 binary, hosts must treat strictness as unknown rather than assuming no strict operations exist.

```bash
# Launch the host plane server
manvi serve [--posture host|devcouncil] [--workbench-db /absolute/profile.sqlite]

# Or serve the same protocol on a unix socket, so the server and its managed runs
# can outlive the program that started it (see "Socket-served mode")
manvi serve --listen /absolute/private-dir/serve.sock [--idle-exit 5m] [--workbench-db ...]

# --schedules also lets that server run scheduled session wake-ups (see "Scheduled sessions")
manvi serve --listen /absolute/private-dir/serve.sock --schedules
```

---

## Supported Operations

| Operation (`op`) | Description |
|---|---|
| `hello` | Handshake negotiating protocol version and reporting posture, supported operations, governance summary, op limits, and capabilities. |
| `policy.check.file` | Evaluates a proposed file write or deletion against hard/soft policy rules without modifying the filesystem. |
| `policy.check.command` | Evaluates a proposed shell command against the command gate and safety allowlists. |
| `capability.probe` | Live-probes local endpoints to inspect tool calling, token budget, and context limits. A successful answer the server gave is reused by a repeat probe with identical parameters for up to the local adapter's discovery TTL (60 s, the freshness the harness itself accepts); a changed base URL or any other changed parameter probes afresh, and failures and declared-window fallbacks are never reused, so a retry after starting a server or pulling a model asks the server again. |
| `local.scan` | Discovers runnable local LLM servers and returns advertised models plus capability flags (`supports_tools`, `supports_vision`, `supports_reasoning`). |
| `chat.prepare` | Computes token budgets, applies self-calibration, and plans one-way compaction. |
| `chat.settle` | Parses completed model responses: reclassifies `<think>` tags, recovers tool calls, and handles truncations. |
| `chat.forget` | Explicitly drops a conversation's compaction and calibration ledger. |
| `host.resources.status` | Returns the embedded host resource steward's cached CPU load, available memory, swap usage, free disk space, current pressure tier (`clear`, `elevated`, `severe`), per-sensor readings, and any missing-sensor names inline without blocking the read loop. |
| `host.resources.directives` | Returns the embedded host resource steward's active tier, directive codes (`throttle_concurrency`, `pause_new_launches`), concurrency guidance hint, and whether new managed/Mavi launches are currently paused inline. |
| `harness.resolve` (optional) | Resolves a harness spec (`repo`, `named` or `inline`) into sections, roles, a bounded skills listing and a digest for the host to compose into its own `System`. Listed in `hello.ops` only when served; a host that does not see it runs with no harness. See [Host harness](#host-harness). |
| `serve.status` / `serve.stop_all` / `serve.takeover` (optional, socket mode only) | Registered only by `manvi serve --listen`, so a stdio server's `hello.ops` is unchanged. `serve.status` reports the server's `owner_id` (`manvi-{pid}-{nanos}-{token}`), its pid, whether the asking connection is the controller, the live managed jobs and the idle period; `serve.stop_all {wait_ms?}` cancels every live managed job and says which ended and which are still ending; `serve.takeover` replaces the controlling client. See [Socket-served mode](#socket-served-mode-manvi-serve---listen). |
| `work.scan.gaps` / `work.scan.get` / `work.scan.cancel` (with `work.*`) | `work.scan.gaps {repo_root, since?, max_proposals?}` claims a no-model repository gap scan and answers at once with a `scan_id`; `work.scan.get {scan_id}` reads its `coverage`, `complete` flag and `proposals` (each with a `fingerprint`, a `new`/`known`/`attached` status and, for dead code, both signals); `work.scan.cancel` stops it. `repo_root` must be absolute, free of symlinks and the top of a git work tree, else `E_BAD_ROOT`; an unbuilt or degraded DevMap index is refused with `E_DEPENDENCY` naming `devmap status`. The scan never writes the board: the host files a proposal with its `scan:<fp>` label and the `manvi-scan:` description line. Later scans dedupe on the label alone, because item cards omit descriptions; the description line is a trace for people and is not read back. Only open cards hold a finding (`archived:false` and not Done), so a finished or archived card does not silence a gap that has come back. `work.scan.cancel` frees the root at once: a `work.scan.gaps` for it afterwards starts a new scan, while the cancelled one, if still unwinding, keeps counting against the limit of two concurrent scans (`E_BUSY`, retryable). The claim is in-process (it does not survive a sidecar restart). |
| `work.*` (opt-in via `--workbench-db`) | Go-owned profile host operations enabled by `--workbench-db`: task organization/suggestions (`work.tasks.suggest`, `work.tasks.organize`), asynchronous enhancement generation/refinement/worker control (`work.enhancements.generate`, `work.enhancements.refine`, `work.enhancements.wake`, `work.enhancements.worker`, `work.enhancements.configuration`), one-shot AI assist (`work.assist.complete`, own `assist` lane, at most two in flight, no shared enhancement slot; see [Workbench](WORKBENCH.md#assist-completion)), gap scanning (`work.scan.gaps`, `work.scan.get`, `work.scan.cancel`), verification (`work.verify.task`, `work.verify.get`, `work.verify.cancel`), managed agent runs (`work.runs.managed.prepare`, `activate`, `continue` — including `queue_if_busy: true` and `queue_action: "resume"|"clear"` for follow-ups while a turn is in flight — `follow`, `stop`, `wake`), shared budget pool (`work.budget.*`), and Mavi sessions (`work.mavi.*`). Model resolution uses `resolveModelFor` matching `run`; enhancement ops check only the main tier, omit sampling parameters when rejected by the model (`RejectsSampling`), and automatic enhancements never spend on default-origin models without an explicit operator choice (pausing with `model_source: "default"`). For any model not proven to be on loopback, `work.verify.task` critic calls and automatic `work.tasks.suggest` calls go through `redact.Provider` (`manvi/serve/egress.go`) with `dcredact` required (checking behind JSON escapes unconditionally, as `work.review.pr` does); without `dcredact`, nothing is sent. `work.verify.task` claims and answers at once, then verifies a board item on a job context of its own (changed paths from git with `--no-textconv --no-ext-diff`, secret-named files excluded from the diff shown to the critic on every model, the operator's verification command and rigor gates, DevMap-affected tests, and a read-only critic on the `advisor` tier through `agents.Route` scoring each stored acceptance criterion; degrading gracefully if the advisor tier profile is unrunnable) and records a `passed`/`failed`/`degraded` verdict as dc-store evidence; `work.verify.get` reads it. A retry with the same `request_id` replays the record and never re-runs the critic; the request carries no command and no path list. Board CRUD does not cross the `manvi serve` seam by default (hosts run board CRUD in-process via `dc-store` or via the `dcstore` CLI). **Deprecated**: `--legacy-workbench-crud` temporarily restores the frozen 58 `work.<crud>` passthrough operations (without the removed `items.put`/`automation.put` wake hook), emits a deprecation warning on `stderr`, and is scheduled for removal. See [Workbench](WORKBENCH.md) and `contracts/serve.ops.schema.json`. |

---

## Operation Schemas & Examples

### 1. `hello` (Handshake)

<!-- BEGIN GENERATED: hello -->
**Request:**
```json
{
  "id": "req-1",
  "op": "hello",
  "params": {
    "host": "example-host",
    "protocol": 1
  }
}
```

**Response (stock `manvi serve` defaults):**
```json
{
  "id": "req-1",
  "ok": true,
  "result": {
    "allow_neighbors": false,
    "allow_same_dir": false,
    "budget_authority_enforced": false,
    "command_allowlist_default": "demote",
    "contract_digest": "0063e7478b854826231fe1d0c81d6e12c376b28a367072e2914e500c5992f092",
    "contract_manifest_digest": "1de48e3c4ea39eee2064ce7fe3ee53cac5d858fdbea276bbef673b31eb554587",
    "contract_package_version": "1.2.0",
    "governance": {
      "active_grant_count": 0,
      "degraded_checks": [],
      "non_strict_reasons": [
        "dev posture demotes scope rules"
      ],
      "posture_tier": "dev",
      "serve_posture": "host",
      "strict_run": false,
      "weakened_flags": []
    },
    "hard_rules": true,
    "hard_rules_origin": "default",
    "max_protocol": 1,
    "min_protocol": 1,
    "op_limits": {
      "capability.probe": {
        "deadline_ms": 630000,
        "lane": "local"
      },
      "chat.forget": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "chat.prepare": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "chat.settle": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "governance.status": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "harness.resolve": {
        "deadline_ms": 120000,
        "lane": "module"
      },
      "hello": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "host.resources.directives": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "host.resources.status": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "local.scan": {
        "deadline_ms": 45000,
        "lane": "local"
      },
      "policy.bundle.verify_and_apply": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "policy.check.command": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "policy.check.file": {
        "deadline_ms": 0,
        "lane": "inline"
      },
      "serve.cancel": {
        "deadline_ms": 0,
        "lane": "inline"
      }
    },
    "ops": [
      "capability.probe",
      "chat.forget",
      "chat.prepare",
      "chat.settle",
      "governance.status",
      "harness.resolve",
      "hello",
      "host.resources.directives",
      "host.resources.status",
      "local.scan",
      "policy.bundle.verify_and_apply",
      "policy.check.command",
      "policy.check.file",
      "serve.cancel"
    ],
    "posture": "host",
    "protocol": 1,
    "strict_ops": [
      "harness.resolve"
    ],
    "withheld_provider_env": [
      "ANTHROPIC_API_KEY",
      "ANTHROPIC_API_KEY_FALLBACK",
      "ANTHROPIC_AUTH_TOKEN",
      "ANTHROPIC_WORKSPACE_ID",
      "ANTHROPIC_WORKSPACE_ID_FALLBACK",
      "AWS_ACCESS_KEY_ID",
      "AWS_BEARER_TOKEN_BEDROCK",
      "AWS_PROFILE",
      "AWS_SECRET_ACCESS_KEY",
      "AWS_SESSION_TOKEN",
      "GEMINI_API_KEY",
      "GOOGLE_API_KEY",
      "GROK_API_KEY",
      "LOCAL_API_KEY",
      "MANVI_CRED_BROKER_FD",
      "MANVI_CRED_BROKER_SOCKET",
      "MANVI_CRED_BROKER_TOKEN",
      "MANVI_LABS_SESSION_TOKEN",
      "MANVI_PR_REVIEW_SIGNING_KEY_FILE",
      "MANVI_RELAY_WORKER_SECRET",
      "MANVI_REPO_CACHE_WORKER_SECRET",
      "OPENAI_API_KEY",
      "WAYLODE_CRED_BROKER_FD",
      "WAYLODE_CRED_BROKER_SOCKET",
      "WAYLODE_CRED_BROKER_TOKEN",
      "XAI_API_KEY"
    ],
    "withholds_provider_credentials": true
  }
}
```

**`HelloParams` schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `budget_authority` | `boolean` | no | omitempty |
| `host` | `string` | no | omitempty |
| `max_protocol` | `integer` | no | omitempty |
| `min_protocol` | `integer` | no | omitempty |
| `protocol` | `integer` | yes | — |

**`HelloResult` schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `active_policy_bundle` | `object` | no | omitempty; nullable |
| `allow_neighbors` | `boolean` | no | omitempty; nullable |
| `allow_same_dir` | `boolean` | no | omitempty; nullable |
| `assist_caller_classes` | `string[]` | no | omitempty; nullable |
| `budget_authority_enforced` | `boolean` | no | — |
| `budget_rpc` | `boolean` | no | omitempty |
| `command_allowlist_default` | `string` | no | omitempty |
| `contract_digest` | `string` | no | omitempty |
| `contract_manifest_digest` | `string` | no | omitempty |
| `contract_package_version` | `string` | no | omitempty |
| `governance` | `object` | no | omitempty; nullable |
| `hard_rules` | `boolean` | no | omitempty; nullable |
| `hard_rules_origin` | `string` | no | omitempty |
| `managed_capabilities` | `string[]` | no | omitempty; nullable |
| `managed_providers` | `string[]` | no | omitempty; nullable |
| `max_protocol` | `integer` | no | omitempty |
| `min_protocol` | `integer` | no | omitempty |
| `op_limits` | `map<string, object>` | no | omitempty; nullable |
| `ops` | `string[]` | yes | nullable |
| `posture` | `string` | yes | enum: `devcouncil`, `host` |
| `protocol` | `integer` | yes | — |
| `strict_ops` | `string[]` | no | omitempty; nullable |
| `withheld_provider_env` | `string[]` | yes | nullable |
| `withholds_provider_credentials` | `boolean` | yes | — |

**`OpLimit` schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `deadline_ms` | `integer` | yes | — |
| `lane` | `string` | yes | — |
<!-- END GENERATED: hello -->

**Host budget authority is sticky.** `budget_rpc` in the `hello` result is a
capability only: this process can route hosted-provider budget checks and
`budget.authorize_credit` over the reverse RPC channel. `budget_authority_enforced`
is the effective state after the `hello` was applied, not an echo of the
request. It is true when the process was started with `MANVI_HOST_BUDGET_RPC=1`
or when any `hello` in this process's life has sent `budget_authority: true`;
from then on only a restart clears it. A later `hello` with `budget_authority`
false or omitted still succeeds, but does not lower it (the server writes one
diagnostics line saying so), and spend stays host-brokered: while no host is
attached a `budget.*` reverse RPC fails with `ErrHostUnavailable`, and an attached
host that does not answer it gets an error or a timeout. Either way the spend is
refused and never runs unbrokered. A host that reads `budget_authority_enforced:
true` must answer the `budget.*` reverse operations listed under
`reverse_operations` in `contracts/serve.ops.schema.json`.

### Embedding and customization

Go hosts construct `serve.Server` directly and add one configuration line per
module. A module registers handlers through `Configure(*serve.Router)`.
Registration is per server, collision checked, and frozen before any protocol
input is read. `Register` adds a new operation; `Replace` must name an existing
one, which prevents a misspelling from creating a parallel path. The `hello`
operation is reserved and cannot be replaced.

<!-- BEGIN GENERATED: go-embedding -->
```go
type hostPingModule struct{}

func (hostPingModule) Configure(r *serve.Router) error {
	return r.Register("host.ping", func(_ context.Context, _ json.RawMessage) (any, *serve.Error) {
		return map[string]bool{"pong": true}, nil
	})
}

srv := serve.New(&stdout, serve.Options{
	HardRules: true,
	Posture:   serve.PostureHost,
	Modules: []serve.Module{
		hostPingModule{},
	},
})
if err := srv.Serve(ctx, stdin); err != nil {
	panic(err)
}
```
<!-- END GENERATED: go-embedding -->

**Go module resolution (no `replace` directives):** `manvi/go.mod` requires
`DevCouncil` and `gusset` at Go pseudo-versions naming the commits pinned in
`scripts/module-pins.txt`, so a consumer Go module importing
`github.com/bharathvbcr/Manvi/manvi/serve` resolves them through the module
proxy at the versions `manvi/go.mod` requires and declares no `replace`
rules. To build against local `DevCouncil` or `gusset` checkouts, use a
`go.work` file rather than a committed `replace` (Manvi's release checks
refuse one), adjusting the relative paths to its directory:

```bash
go work init
go work use . ../../DevCouncil/backend/go_orchestrator ../../gusset
```

Replacing `policy.check.file` or `policy.check.command` changes the host's
security boundary. Manvi never replaces them by default; an embedding host
that does so owns the replacement's authorization behavior. `HardRules` must
also be set explicitly when constructing `serve.Server` directly. The CLI
derives it from Manvi's effective policy configuration and announces a
weakened setting on stderr.

---

### 2. `policy.check.file` (File Write Gate)

<!-- BEGIN GENERATED: policy-check-file -->
**Request:**
```json
{
  "id": "req-2",
  "op": "policy.check.file",
  "params": {
    "path": "src/helper.go",
    "root": "/abs/repo",
    "scope": {
      "planned_files": [
        "src/helper.go"
      ],
      "task_id": "TASK-001"
    }
  }
}
```

**Response:**
```json
{
  "id": "req-2",
  "ok": true,
  "result": {
    "action": "allow",
    "reason": "File change is allowed.",
    "rule": "",
    "severity": "none",
    "target": "src/helper.go",
    "task_id": "TASK-001"
  }
}
```

**`FileCheckParams` schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `internal` | `boolean` | no | omitempty |
| `op` | `string` | no | enum: `create`, `modify`, `delete`, `write`; omitempty |
| `path` | `string` | yes | — |
| `root` | `string` | yes | — |
| `scope` | `object` | no | omitempty; nullable |

**`HostScope` schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `allowed_commands` | `string[]` | no | omitempty; nullable |
| `forbidden_changes` | `string[]` | no | omitempty; nullable |
| `planned_files` | `string[]` | no | omitempty; nullable |
| `task_id` | `string` | yes | — |
| `worktree` | `string` | no | omitempty |

**`PolicyDecision` (`policy.Decision`) schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `action` | `string` | yes | enum: `allow`, `warn`, `deny` |
| `degraded` | `string[]` | no | omitempty; nullable |
| `demoted` | `string` | no | omitempty |
| `grant_id` | `string` | no | omitempty |
| `granted_by` | `string` | no | omitempty |
| `reason` | `string` | yes | — |
| `rule` | `string` | yes | — |
| `severity` | `string` | yes | enum: `hard`, `soft`, `warn`, `none` |
| `target` | `string` | yes | — |
| `task_id` | `string` | no | omitempty |
| `widened` | `string` | no | omitempty |
<!-- END GENERATED: policy-check-file -->

`root` and `path` are required (`E_BAD_REQUEST` if either is missing). `scope`
is optional: under the default `host` posture (`PostureHost`), omitting `scope`
demotes taskless soft denials (`task.absent`) to `action: "allow"` with
`demoted` set while still enforcing hard rules; supplying `scope` evaluates
scope rules (`scope.unplanned`, `task.forbidden_change`, etc.) without
demotion.

---

### 3. `policy.check.command` (Command Gate)

<!-- BEGIN GENERATED: policy-check-command -->
**Request:**
```json
{
  "id": "req-3",
  "op": "policy.check.command",
  "params": {
    "command": "git push --force origin main",
    "root": "/abs/repo",
    "scope": {
      "task_id": "TASK-001"
    }
  }
}
```

**Response:**
```json
{
  "id": "req-3",
  "ok": true,
  "result": {
    "action": "deny",
    "reason": "Force pushes are not allowed (unsupported git push flag \"--force\").",
    "rule": "command.force_push",
    "severity": "hard",
    "target": "git push --force origin main",
    "task_id": "TASK-001"
  }
}
```

**`CommandCheckParams` schema** (from `contracts/serve.ops.schema.json`):

| Field | Type | Required | Notes |
|---|---|---|---|
| `allowed_commands` | `string[]` | no | omitempty; nullable |
| `allowed_push_branch` | `string` | no | omitempty |
| `approval_ticket` | `object` | no | omitempty; nullable |
| `command` | `string` | yes | — |
| `enforce_allowlist` | `boolean` | no | omitempty |
| `host_argv` | `string[]` | no | omitempty; nullable |
| `pr_head_oid` | `string` | no | omitempty |
| `root` | `string` | no | omitempty |
| `scope` | `object` | no | omitempty; nullable |
| `secret_gate` | `object` | no | omitempty; nullable |

Returns `PolicyDecision` (see schema table under `policy.check.file`).
<!-- END GENERATED: policy-check-command -->

`root` is optional for plain commands and required only when the command
contains a file redirection (omitting `root` on a redirecting command returns
`E_BAD_REQUEST`). Under the default `host` posture (`PostureHost`), soft
allowlist denials (`command.not_allowed`) are demoted to `action: "allow"` with
`demoted` set unless `enforce_allowlist: true`, while hard command rules and
redirection checks against a declared `scope` are enforced without demotion.

---

### 4. `local.scan` (Local LLM Server Discovery)

**Request:**
```json
{
  "id": "req-4",
  "op": "local.scan",
  "params": {
    "timeout_ms": 2000,
    "capabilities": true
  }
}
```

**Response:**
```json
{
  "id": "req-4",
  "ok": true,
  "result": {
    "servers": [
      {
        "base_url": "http://127.0.0.1:11434",
        "runtime": "ollama",
        "version": "0.7.2",
        "models": [
          {
            "id": "qwen3:30b",
            "context_window": 32768,
            "context_window_source": "server",
            "capabilities_known": true,
            "supports_tools": false,
            "supports_reasoning": true,
            "supports_vision": false,
            "supports_completion": true
          }
        ]
      }
    ],
    "scanned": 12,
    "capabilities": true
  }
}
```

---

### 5. `chat.prepare` (Context & Token Budget Preparation)

**Request:**
```json
{
  "id": "req-5",
  "op": "chat.prepare",
  "params": {
    "session_id": "sess-abc",
    "system": "You are a coding agent.",
    "tools": [{"name": "Read", "input_schema": {"type": "object"}}],
    "messages": [
      {"role": "user", "text": "fix the failing test in math.go"},
      {"role": "assistant", "tool_calls": [{"id": "c1", "name": "Grep", "arguments": "{\"pattern\":\"x\"}"}]},
      {"role": "tool", "tool_call_id": "c1", "text": "...grep output..."}
    ],
    "context_window": 32768,
    "observed_prompt_tokens": 150
  }
}
```

**Response:**
```json
{
  "id": "req-5",
  "ok": true,
  "result": {
    "steps": [
      {"tool_call_id": "c1", "occurrence": 1, "text": "[compacted]", "from_bytes": 8100, "to_bytes": 11}
    ],
    "before_tokens": 2100,
    "after_tokens": 640,
    "threshold_tokens": 24576,
    "target_tokens": 16384,
    "insufficient": false,
    "calibration_ratio": 0.78,
    "calibration_samples": 3
  }
}
```

A step names a result, not only a call id. `occurrence` is which `role: "tool"`
message carrying `tool_call_id` is meant, counted from 1 in the `messages` the
host sent. A host that reuses a call id across responses applies the step to
that message and to no other with the same id; a host whose ids are unique
always sees 1 and can ignore the field. The session's ledger is keyed the same
way, so a shortening recorded for one result is never substituted for, or taken
as already done on, another that shares its id. `occurrence` is optional and
additive within protocol 1.

Token estimation self-calibration calibrates observed prompt token counts against
the raw `CountRequestTokens` estimate of the request payload rather than the corrected
estimate, ensuring the ratio converges to true ground truth without compounding distortion.

---

### 6. `chat.settle` (Completion Ingestion & Recovery)

**Request:**
```json
{
  "id": "req-6",
  "op": "chat.settle",
  "params": {
    "content": "<think>Inspect math.go first</think><tool_call>{\"name\":\"Read\",\"arguments\":{\"file_path\":\"math.go\"}}</tool_call>",
    "tools": [{"name": "Read", "input_schema": {"type": "object"}}],
    "server_parsed_calls": false,
    "finish_reason": "stop"
  }
}
```

**Response:**
```json
{
  "id": "req-6",
  "ok": true,
  "result": {
    "text": "",
    "reasoning": "Inspect math.go first",
    "calls": [
      {"name": "Read", "arguments": "{\"file_path\":\"math.go\"}"}
    ],
    "format": "hermes-json",
    "truncated": false
  }
}
```

---

### 7. `chat.forget` (Session Ledger Reset)

**Request:**
```json
{
  "id": "req-7",
  "op": "chat.forget",
  "params": {
    "session_id": "sess-abc"
  }
}
```

**Response:**
```json
{
  "id": "req-7",
  "ok": true,
  "result": {
    "forgotten": true
  }
}
```

---

### Host harness

`harness.resolve` is an optional op: a build serves it when its host-plane module is
configured, and says so in `hello.ops`. A host that does not find it there has no
harness to resolve and runs without one; it must not guess the op exists.

```json
{"id":"h1","op":"harness.resolve","params":{"session_id":"sess-abc","provider":"anthropic",
  "root":"/abs/repo","spec":{"kind":"repo","name":"team"}}}
```

`kind` is `repo` (`.devcouncil/harness/<name>.json` under `root`, read through the repository's
gated reader), `named` (a spec the process registered) or `inline` (`spec.inline`, the spec
document itself). `root` is required for `repo`; when given for any kind it is where the
skills listing is read. The result is `{sections, roles, skills, digest, rejected, notes?}`:
the host composes `System` from its own essentials, then `sections` in order. Pass `digest` as
`chat.prepare`'s `harness_digest`; a change between prepares is reported once as
`prefix_moved` and leaves the compaction ledger untouched.

A spec only adds text and narrows roles. It is decoded strictly (exact lowercase keys, no
duplicates, no unknown field) and validated like a repository spec, so a `write_exceptions`,
flag, tier, posture, MCP, verify or fetch field, or a section named like one the prompt owns, is
refused with `E_HARNESS_REFUSED` and every problem is listed. Params this build does not know
on `harness.resolve` — and on the nested `harness` object in `work.runs.managed.prepare` — are
refused with `E_BAD_REQUEST` for the same reason: a widening a host believes was applied must
not be dropped. `harness.resolve` is advertised in `hello.strict_ops` (and marked `"reject"` in
`contracts/serve.ops.schema.json`), while the top-level `work.runs.managed.prepare` object
remains lenient under protocol 1. `E_HARNESS_NOT_FOUND` says no such spec exists.

Bounds, as enforced: a spec document, inline or read from a repository file, is at most
256 KiB (`harness.MaxSpecBytes`); the request line carrying it is at most 8 MiB (the serve line
cap). Inside a document: at most 32 sections of at most 16 KiB each, 16 roles, and a total of
8192 estimated tokens of section text (a quarter of the prompt budget on a provider that has
one, whichever is less). A document over 256 KiB, or a section over 16 KiB, is refused with
`E_HARNESS_REFUSED`. The skills listing is the repository's own, at most 200 skills examined, cut to
the prompt listing's token share where the provider has a budget; what was cut is said in `notes`.

`root` is not confined to any workspace. Like the `root` and `repo_root` of the devmap and scan
ops, it is whatever absolute path the host names (validated as the top of a git work tree, with
no symlink), and the host is trusted to name only repositories it may read. A repository spec
under it is read through the same read gate as `read_file`.

A managed Claude run needs the Claude Code CLI itself, not a wrapper that starts it as a child
process. `work.runs.managed.prepare` refuses, before activation, a configured program
(`MANVI_CLAUDE_BINARY`, else `claude` on `PATH`; symlinks are followed) that is a shell script
(an account picker, an nvm or asdf shim) or a script under any interpreter other than `node`,
`bun` or `deno`. A native executable and an npm-installed `#!/usr/bin/env node` launcher are
accepted. The error names `MANVI_CLAUDE_BINARY` and the resolved path. A host behind a shell
wrapper sets `MANVI_CLAUDE_BINARY` to the Claude Code executable and carries any wrapper-set
environment (such as `CLAUDE_CONFIG_DIR`) itself. The check reads 256 bytes and never runs the
program; the post-start process-identity check is unchanged and stays fail-closed. See
`docs/WORKBENCH.md`.

Managed Antigravity (`MANVI_AGY_BINARY`, else `agy` on `PATH` or in a native install directory) follows the same
launch-shape rule as Claude and is refused with the same kind of error, naming `MANVI_AGY_BINARY`.
Unlike Claude it has no post-start process-identity check: ACP's `initialize` reply carries an agent
name and version but no process id, so the host has nothing to compare. The launch-shape refusal is
the only check, and, as with Codex, a launcher it accepts (a `node` or `bun` script) or a file
swapped after the head read leaves the process id the host activates describing the launcher.

Managed Codex (`MANVI_CODEX_BINARY`, else `codex` on `PATH`) has no such refusal, because Codex
reports no process identity for the host to compare. Set `MANVI_CODEX_BINARY` to the native
`codex` executable so the process id the host activates is the one running the model; a
launcher that starts it as a child is accepted but leaves that id describing the launcher.

Managed runs take `harness: {kind: "repo"|"named", name}` on `work.runs.managed.prepare`.
Inline is refused there: the text would go into the file an unattended agent obeys, and has no
reviewed artifact behind it. The whole prepare request is at most 4096 bytes (so a harness
member is a name and nothing more), the spec it names is read under the same 256 KiB bound, and
an instruction file over 4 MiB is refused rather than truncated. The sections are written as
one block at the end of `AGENTS.md` (Codex) or `CLAUDE.md` (Claude), after the claim and before
the process starts, and removed when the run ends. A failed write aborts the run with
`E_HARNESS_MATERIALISE`. `harness_digest` is in the prepare result and in
`effective_configuration`.

How the block is kept safe:

- Its BEGIN and END lines carry a fresh 128-bit random nonce. Only a span byte-identical to
  the bytes Manvi appended (separator included) is ever removed; text that merely looks like a
  block has no nonce Manvi issued and is ordinary content, never matched or removed. Restore
  does not strip newlines: a file with no trailing newline, CRLF or a BOM comes back byte for
  byte, and an agent's own edits before or after the block stay.
- If the agent edited inside the block, restore refuses with `E_HARNESS_MATERIALISE` ("the
  checkout carries a modified harness block"), leaves the file as it is, and keeps a record
  under `.devcouncil/managed-harness-pending.json` (tool state, which diffs already leave out).
  The next prepare on that checkout refuses once with the same typed error and clears the
  record, so it is never wedged by it.
- That record is written before the block. A run that dies with Manvi leaves it, and the next
  `work.runs.managed.prepare` on that checkout, with a harness or not, takes the block out
  first and reports it in `harness_recovery`.
- One live harness per checkout: an attempt with a harness is refused with `E_HARNESS_BUSY`
  while any other managed run is live on the same checkout, and an attempt without one is
  refused while a run with a harness is, because the block would be in its instruction file and
  its diff. Attempts without a harness share a checkout as before.
- `work.verify.task` and `work.scan.gaps` refuse with `E_HARNESS_BUSY` ("a managed harness run
  is in progress") while a block is live in the worktree, or a record of one has not been
  applied: a diff taken then would not be the agent's. They refuse rather than exclude the span.
  The refusal runs both ways: a verification or scan holds a lease in the managed runner's checkout
  table for as long as it runs, so an attempt that carries a harness (`work.runs.managed.prepare` with
  `harness`) on that worktree is refused with the same `E_HARNESS_BUSY` until the job has ended
  (settled, failed, cancelled or timed out). An attempt without a harness is not refused, and a
  verification that is already running is not stopped.
- `work.verify.task` judges the worktree the request names, and the critic refuses a root that is not
  the canonical top of a git work tree. Per verification the native tools that read the worktree
  (files, git, code graph, grep) are rebuilt for it through `Registry.ForWorktree`. Still taken from the
  directory `manvi serve` was started in and shared with the critic: the policy gate's rules (the
  flags, ledger, subsystem map and matcher are shared pointers; only the command allowlist is copied),
  the MCP and plugin tools on the base registry, and the repository map the navigation and reuse tools
  read. Re-rooting those is not done.
- A `running` verification record is settled as "the process that was verifying this task ended" only
  by the process that claimed it, or by another process once the claimant is shown gone: its pid
  names no process, the pid now has a different start time, or the process is a zombie (exited, not
  reaped). Whatever the owner looks like, a claim older than the job deadline plus a minute is settled
  too, as no live owner works past its deadline; the basis names whether the owner was unreadable,
  absent or looked alive. The degraded line names the basis. A younger record whose owner is still
  running is returned as running. A job that does not stop at its deadline (a critic ignoring
  cancellation) is settled as degraded a grace period later and releases its worktree lease.
  The owner is kept in the stored evidence row beside the record and is not part of the wire record.
- **Process group reaping and checkout holds**: On Unix, closing a managed coding agent
  sweeps and kills its entire process group (`SIGKILL`), then waits up to 5s for the agent to
  be reaped and, from that moment, a further 5s for all descendants to exit, so background dev
  servers or grandchildren redirecting stdio cannot outlive the run. If the agent is not
  reaped, or any group member remains alive after close (`Exit.GroupLive`), the run is
  recorded `unresolved` and the checkout is held, for every managed run, with a harness block
  or without (a plain run has no block to leave in place, and its instruction file is not
  touched). While held, every `work.runs.managed.prepare` on the checkout (with a harness or
  without) and every `work.verify.task` and `work.scan.gaps` on the worktree refuses with
  `E_HARNESS_BUSY`; the message names the run, since when, that no harness block was written
  (for a plain run) and, once the provider has answered, the live process group. The
  background reaper keeps asking, releases the checkout (taking the block out first, for a
  harness run) when a later close finds the group gone, and revises the stored run from
  `unresolved` to `exited` with the agent's code, unless that close still carries an error.
  The hold covers the tree, not one spelling of the directory: a checkout overlaps another
  when either is the other or lies inside it (resolved paths, so a run started in a
  subdirectory of a held worktree is refused, and so is `work.verify.task` on it); unrelated
  sibling directories do not overlap. A revision the store refuses is retried (3 attempts) and
  then logged by `manvi serve`; a first finish the store refused (the run still `running`) is
  repaired by the same revision.
  The hold is process memory: it ends with `manvi serve`, and restarting is the way out
  if the group never empties (a zombie left in the group by a parent outside it reads as live).
  **A restart frees the checkout while the group may still be writing it**: the hold is not
  carried over, so restart only when that process group is known to be gone or acceptable to
  race. A plain run whose group is gone at close releases at once.

---

## Socket-served mode (`manvi serve --listen`)

The stdio server lives and dies with the program that spawned it, and so do the
managed runs it hosts. `--listen <absolute path>` serves **the same framed NDJSON
protocol** on a unix socket instead, so a host can leave managed runs running when
it quits and reconnect to them later. stdio is unchanged and still the default; the
socket mode reads no stdin and writes nothing to stdout.

```bash
manvi serve --listen "$XDG_RUNTIME_DIR/manvi/serve.sock" --workbench-db /abs/profile.sqlite --idle-exit 5m
```

What persists across connections is what the host-plane modules hold: the managed
runner and its jobs, the store, the enhancement, scan and verification runners. What is
per connection is what a stdio server also keeps for its one host: the `chat.*`
compaction and calibration ledgers and the `capability.probe` reuse cache. A host that
reconnects starts with those empty — a `chat.prepare` after a reconnect plans against a
fresh ledger — exactly as it would after restarting a stdio server.

The process is meant to be started detached. It catches `SIGHUP` (a closed terminal)
and `SIGPIPE` (its starter's stderr pipe closing; the next log line would otherwise
kill a Go process that writes to fd 2) and goes on. It ends on `SIGINT`/`SIGTERM`,
after `--idle-exit` (default 5 minutes, at most 24 hours) with **no client connected
and no live managed run**, or if the listener fails. A client disconnecting is not
one of them. On exit it closes the socket and removes the file it made; the caller
then closes the managed runner, which is what ends any run still going when the
process is signalled. Other background work (automatic enhancement, scans,
verification) is not a managed job and does not hold the server up.

### Scheduled sessions

A socket server runs scheduled session wake-ups only when started with
`--schedules`. A wake-up is a model turn with nobody watching, so no host gets one
without asking. The terminal interface passes the flag when it starts its own
server. The flag needs `--listen`, and is refused when `--posture host` is also
given, so a host that names that posture does not get it by accident.

Without it, `session.schedule.*` and `session.approvals.*` answer `E_UNAVAILABLE`
and say why, `serve.status` carries neither `scheduled_sessions` nor
`pending_approvals`, and a saved schedule is neither claimed nor changed and does
not hold the server up.

A terminal interface that finds such a server on its socket saves the schedule in
`sessions.sqlite`. Do not enter it again: it runs once a server with the flag
serves the project. End the `manvi serve` process and start
`manvi serve --listen <socket> --schedules` in the project directory; the default
socket is `<state-dir>/serve.sock`. `/schedule list` shows what is saved and
`/schedule cancel <id>` drops it.

### Security model

- **Where.** The socket's directory is created `0700` if absent (the parent must
  exist) and must be owned by the effective uid with no group or other access. An
  existing directory is checked, never repaired: changing the mode of a directory the
  operator pointed us at is not ours to do. The socket is `0600`. Because the
  directory is closed to everyone else, no other user can reach the socket in the
  moment between `bind` and `chmod`.
- **No links, no clobbering.** The socket path and its directory must not be
  symbolic links, and the path must name a socket or nothing. A regular file is never
  removed. A socket is removed only when nothing answers on it (`ECONNREFUSED`); one
  that answers is another server (`already being served`), and one that cannot be
  classified is left alone. The path must fit a unix socket address (100 bytes).
- **Peer check.** Every accepted connection is checked against the kernel's record of
  the peer's uid (`LOCAL_PEERCRED` on macOS, `SO_PEERCRED` on Linux) and closed without
  a word unless it is this process's effective uid. A platform that cannot report it
  refuses to start: a socket that authenticates nobody is not a fallback.
- **What that authenticates.** The peer uid is the only authentication. Every process
  running as the same user can drive the server, as it can already drive a stdio
  server it spawned or write the profile database the server uses. The model does not
  defend against the user's own other processes.
- **Bounds.** At most 8 connections (the controller and those waiting); a waiting
  connection is closed after 30 s with no request and may send lines of at most 4 KiB;
  a client that stops reading is cut off after 30 s of a blocked write; the idle period
  is bounded. A controlling client's lines are bounded as on stdio (8 MiB).

### One controlling client

Exactly one connection controls the server at a time. Only it can send ops, so there
are never two writers.

| Situation | What happens |
|---|---|
| The slot is free | The connection controls at once. No handshake is needed; a stdio host's bytes work unchanged. |
| A controller is attached | The new connection enters a bounded FIFO handover queue as a *waiting* connection. `serve.status` answers immediately with `controller: false`, `has_controller: true`, `controller_state` (`"active"` or `"draining"`), and `waiting_clients`. When the controller is `"active"`, every request except `serve.status` and `serve.takeover` is answered `E_CONTROLLER_BUSY` (retryable) and never reaches an op. When the controller is `"draining"` from a disconnect and this connection is at the head of the queue, a first request is held briefly until draining finishes and then answered on the persistent server without polling. |
| The controller disconnects (closes, or its process dies and the kernel closes the socket) | **Handover.** The slot is marked `"draining"` while in-flight requests get up to 5 s (`disconnectGrace`) to finish before being cancelled. Once draining completes, the head of the FIFO handover queue promotes automatically to the persistent `Server` (preserving chat compaction ledgers, token calibrators, capability probe caches, and subsystem graph caches). |
| `serve.takeover` on a waiting connection | The current controller is marked `"draining"`, cancelled, and its connection closed, and the caller is moved to the front of the handover queue. The server waits (10 s) for draining to finish; only then does the caller control, and the answer says `took_over: true`. If draining does not finish in time, the takeover returns a retryable `E_CONTROLLER_BUSY` error stating that the previous controller was closed and is still draining, while preserving the caller's front-of-queue priority so it promotes automatically as soon as draining completes. Two takeovers at once leave exactly one able to write; a takeover replaces whoever controls, including one that took over a moment before. |
| `serve.takeover` with the slot free, or by the controller | Claims the slot / reports that it already has it (`took_over: false`). |

A client that wants to adopt what is running connects, sends `serve.status`, and
decides: if it is the controller it has what it needs; if another controller is draining it
will promote automatically in FIFO order; if another controller is active it may wait in
the handover queue or take over on purpose.

### Org policy bundles belong to one controller

An org policy bundle applied with `policy.bundle.verify_and_apply` is held in memory for
the controller that applied it. The server clears it when a controller attaches and
again when one detaches (after that controller's in-flight requests have drained), so a
reconnect, a handover from the queue, or a `serve.takeover` always starts with no bundle.
Until a host applies one, `policy.check.file` and `policy.check.command` answer from the
server's own posture and hard rules only: the bundle's `forbidden_changes` and
`allowed_commands` no longer apply.

A host that depends on a bundle must, after every attach and every takeover, read
`active_policy_bundle` in the `hello` result (also in `governance.status`) and, when it is
absent or names a different `sha256`, send `policy.bundle.verify_and_apply` again before
any policy check it relies on. Older protocol 1 servers omit the field.

### Adopting running jobs

Managed jobs run on contexts of their own and keep running while no client is
connected. `serve.status` returns:

- `owner_id` — the server's identity, `manvi-{pid}-{nanos}-{token}` stamped when it
  started: the same form a managed claim records, so reconciliation that proves a claim's
  owner gone (no such pid, or one that started after the stamp) works on it unchanged.
  Every job's own `owner_id` carries the **same pid**: while that process lives, the job is
  not orphaned.
- `jobs` — every managed job that has not ended (at most 64), in id order: `id`,
  `owner_id`, `session_id`, `process_id`, `phase` (`preparing`, `awaiting_activation`,
  `running`, or what it ended as), `provider`, `activated`, and, for a run prepared with
  `max_continuations`, `continue` (the state `work.runs.managed.continue` reads:
  `running`, `parked`, `unresolved`, `ended`, with turn counts). A job that is
  `awaiting_activation` is given up after five minutes; a host that was between
  `prepare` and `activate` when it went away may activate it. The id is what every
  `work.runs.managed.*` op takes, so a reconnecting host drives an adopted run exactly as
  the host that started it did.
- `controller`, `idle_exit_ms`, `process_id`, `protocol`.

`serve.stop_all {wait_ms?}` is the explicit end of every job: it cancels each live
managed job the way `work.runs.managed.stop` cancels one, waits up to `wait_ms`
(default 5000, at most 30000) and answers `{stopped: [...], pending: [...]}`. A job in
`pending` is ending: read `serve.status` or the run. It does not close the runner or the
server, and a job prepared afterwards runs as usual.

### Output while no client is connected

Nothing is lost and nothing is buffered for a client. The server never pushes a line the
host did not ask for (every line is the one response to a request), so there is no
outbound backlog to overflow. A job's text and tool snapshot are checkpointed into its
run record (`runs.protocol` `output`, bounded by 128 KiB and marked `output_truncated`
when it overflows) by the job's own drive loop, on a one-second cadence and at every
turn boundary, whether or not anyone is connected. A reconnecting host reads the run
record. A connection that ends cancels only its own in-flight requests; a job is never
one of them.

---

## Error Codes

Every failed response sets `"ok": false` and returns an `Error` object (`{code, message, retryable?}`). Hosts should branch on `code` and `retryable`, never on `message`, and treat any unrecognised `E_*` code as a generic failure.

<!-- BEGIN GENERATED: error-codes -->
| Code | Go constant | Source | Meaning |
|---|---|---|---|
| `E_BAD_REQUEST` | `ErrBadRequest` | `manvi/serve/protocol.go` | ErrBadRequest is a malformed line, an unknown op, or params that do not decode. It is never retryable: the same bytes fail the same way. |
| `E_BAD_ROOT` | `ErrBadRoot` | `manvi/serve/root.go` | ErrBadRoot means a repository root the request named is not usable: not absolute, missing, a symlink, or not the top of a git work tree. It is never retryable, and the server never substitutes its own working directory for it: a sidecar's cwd is wherever its host launched it, so an answer about that directory is an answer about the wrong tree. |
| `E_BUDGET_EXCEEDED` | `ErrBudgetExceeded` | `manvi/serve/budget_pool.go` | ErrBudgetExceeded is returned when a run or budget group has reached its configured dollar ceiling. Not retryable without raising the cap. |
| `E_BUDGET_EXHAUSTED` | `ErrBudgetExhausted` | `manvi/serve/host_rpc.go` | ErrBudgetExhausted is the wire error code returned by the host on a budget.* reverse RPC when a pre-flight reservation would exceed a daily or per-session spend cap. Matches budget.ErrCodeBudgetExhausted. |
| `E_BUDGET_REFUSED` | `ErrBudgetRefused` | `manvi/serve/protocol.go` | ErrBudgetRefused means a capability budget envelope or credit authorization refused the operation. |
| `E_BUSY` | `ErrBusy` | `manvi/serve/protocol.go` | ErrBusy means the target lane, capacity cap, host/memory pressure gate, or paused queue refused the request. Callers should inspect Retryable, Reason, and RetryAfterMs to decide whether to back off and retry or take a remedial action (such as resuming a paused continuation queue). |
| `E_CANCELLED` | `ErrCancelled` | `manvi/serve/protocol.go` | ErrCancelled means the host cancelled this request with serve.cancel before it finished. |
| `E_CLOSED` | `ErrClosed` | `manvi/serve/protocol.go` | ErrClosed means the target workbench worker or subsystem has been closed and will not accept further work. |
| `E_CONTINUE_LIMIT` | `ErrContinueLimit` | `manvi/serve/managed_continue.go` | ErrContinueLimit means the run took all the turns it was prepared for, or its saved output has no room left for the claim. Not retryable. |
| `E_CONTINUE_PENDING` | `ErrContinuePending` | `manvi/serve/managed_continue.go` | ErrContinuePending means the wait for the delivery's outcome ran out before it was known. Retrying with the same request id returns it. |
| `E_CONTINUE_RATE` | `ErrContinueRate` | `manvi/serve/managed_continue.go` | ErrContinueRate means follow-ups came faster than one per continueMinInterval. Retryable. |
| `E_CONTINUE_UNRESOLVED` | `ErrContinueUnresolved` | `manvi/serve/managed_continue.go` | ErrContinueUnresolved means a follow-up's delivery cannot be told from a lost one. It is never resent and the run ends unresolved. Not retryable, and the same request id answers the same way. |
| `E_CONTINUE_UNSUPPORTED` | `ErrContinueUnsupported` | `manvi/serve/managed_continue.go` | ErrContinueUnsupported means the provider, or this run's preparation, cannot take a follow-up turn. Not retryable. |
| `E_CONTROLLER_BUSY` | `ErrControllerBusy` | `manvi/serve/protocol.go` | ErrControllerBusy means a socket-served `manvi serve` already has a controlling client and this connection is not it. Retryable: the slot frees when that client disconnects, and serve.takeover replaces it on purpose. |
| `E_DEPENDENCY` | `ErrDependency` | `manvi/serve/protocol.go` | ErrDependency means a configured local service was unavailable or its advertised contract was incompatible with this build. |
| `E_HARNESS_BUSY` | `ErrHarnessBusy` | `manvi/serve/managed.go` | ErrHarnessBusy means the checkout is held: a managed run with a harness is live on it, or this attempt asks for a harness and another run is. Retryable once that run ends. |
| `E_HARNESS_MATERIALISE` | `ErrHarnessMaterialise` | `manvi/serve/harness_materialise.go` | ErrHarnessMaterialise is the typed reason a managed run was aborted because its harness could not be written into the checkout, or taken out of it. |
| `E_HARNESS_NOT_FOUND` | `ErrHarnessNotFound` | `manvi/serve/harness.go` | ErrHarnessNotFound means no spec has that name in the place named. |
| `E_HARNESS_REFUSED` | `ErrHarnessRefused` | `manvi/serve/harness.go` | ErrHarnessRefused means the spec was found or supplied and is refused: it carries a field a spec may not carry, or fails validation. The message lists every problem. |
| `E_INTERNAL` | `ErrInternal` | `manvi/serve/protocol.go` | ErrInternal is a defect in the harness rather than in the request. |
| `E_NOT_FOUND` | `ErrNotFound` | `manvi/serve/protocol.go` | ErrNotFound means the requested workbench record or resource does not exist. |
| `E_NOT_SERVED` | `ErrNotServed` | `manvi/serve/protocol.go` | ErrNotServed is a model the server answered about and does not serve. Distinct from ErrUnreachable because the remedies differ: one is a process to start, the other a model to pull or a name to correct. |
| `E_PROVIDER_AUTH` | `ErrProviderAuth` | `manvi/serve/assist.go` | ErrProviderAuth answers an assist call the model provider refused because it rejected the credential itself (Anthropic: HTTP 401, a wrong, revoked or disabled key). It is not retryable: the same key fails the same way until it is replaced. A host branches on the code, never on the message, which stays the runner's redacted provider text. |
| `E_REQUEST_CONFLICT` | `ErrRequestConflict` | `manvi/serve/protocol.go` | ErrRequestConflict means an idempotency key or request_id was reused with conflicting parameters. |
| `E_REVISION_CONFLICT` | `ErrRevisionConflict` | `manvi/serve/protocol.go` | ErrRevisionConflict means the target record's revision changed since the caller read it (optimistic concurrency conflict). |
| `E_RUN_ENDED` | `ErrRunEnded` | `manvi/serve/managed_continue.go` | ErrRunEnded means the run no longer takes follow-ups: it ended, was stopped, or this host does not own it. |
| `E_SIGNATURE_INVALID` | `ErrSignatureInvalid` | `manvi/serve/protocol.go` | ErrSignatureInvalid means cryptographic verification (such as an org policy bundle Ed25519 signature or SHA-256 digest) failed. Never retryable with the same bytes; enforcement fails closed. |
| `E_STORE_ERROR` | `ErrStoreError` | `manvi/serve/protocol.go` | ErrStoreError means a backing profile store read or write failed. |
| `E_TOO_LARGE` | `ErrTooLarge` | `manvi/serve/protocol.go` | ErrTooLarge is a request line past the wire cap. The session survives it; the remedy is a smaller request — fewer messages, or compaction. |
| `E_TURN_IN_FLIGHT` | `ErrTurnInFlight` | `manvi/serve/managed_continue.go` | ErrTurnInFlight means a turn is running, or the run is not between turns. Retryable once the status read says parked. |
| `E_UNAVAILABLE` | `ErrUnavailable` | `manvi/serve/protocol.go` | ErrUnavailable means a required workbench resource or backing service is transiently unavailable. Retryable. |
| `E_UNREACHABLE` | `ErrUnreachable` | `manvi/serve/protocol.go` | ErrUnreachable is a server the harness could not reach. |
| `E_UNREADABLE_REMAINDER` | `ErrUnreadableRemainder` | `manvi/serve/protocol.go` | ErrUnreadableRemainder means a paged workbench listing could not read the remaining records needed to complete the operation. |
<!-- END GENERATED: error-codes -->

---

## Postures in `manvi serve`

The `--posture` flag controls how the host server treats operations outside an active task scope:

- **`host` (Default)**: 
  Hard safety rules (secret paths, `.git` protection, root containment) are strictly enforced. Soft denials that only indicate *"no task authorises this"* are demoted to explicit `allow [demoted]` records with rule provenance preserved. Ideal for general-purpose editor extensions and desktop pair programmers.
- **`devcouncil`**: 
  Requires an active task lease for modifications; absence of an authorizing task produces a strict `deny`. Ideal for automated benchmark runners and strict CI multi-agent tasks.

---

## Embedding in External Applications

To embed MANVI in a VS Code extension, JetBrains plugin, or Python script:
1. Spawn `manvi serve` as a subprocess with piped `stdin`, `stdout`, and `stderr`.
2. Send a `hello` handshake to verify connectivity and negotiate capabilities.
3. Stream file writes and command attempts through `policy.check.file` and `policy.check.command` before performing disk IO.
4. Optionally call `local.scan` to discover runnable local servers before probing capabilities.
5. Pass model completions through `chat.settle` to transparently recover function calls and sanitize chain-of-thought blocks.
6. Do not rely on its stderr. `manvi serve` mirrors it, and the native broker's, into a redacted 7-day log (`manvi logs --path`; `MANVI_LOG_DIR`, `MANVI_FILE_LOG=0`). Set `MANVI_FILE_LOG=0` in the spawn environment if the host must leave no file. See [Logs](CLI_AND_CONFIGURATION.md#logs).

### Credential handoff (`MANVI_CREDENTIAL_FD` v1)

Hosts that do not want provider API keys in `manvi serve`'s process environment (where `/proc/<pid>/environ` or `ps e` can read them) should use **credential fd v1**:

1. Probe `manvi version --json` and check for `"accepts_credential_fd": 1` (absent on older builds that only accept environment credentials).
2. Write a single JSON object (for example `{"ANTHROPIC_API_KEY":"..."}`, at most 16 KiB) into a pipe, close the write end, and pass the inherited read descriptor number (`>= 3`) via `MANVI_CREDENTIAL_FD`.
3. `manvi` reads the descriptor once at startup, closes it, unsets `MANVI_CREDENTIAL_FD`, keeps the credential in memory only, and exits non-zero without echoing the payload if it is malformed or names an unsupported key. Child processes never inherit provider credentials (`withholds_provider_credentials: true` and `withheld_provider_env` in `hello`).

See [Child processes](CLI_AND_CONFIGURATION.md#child-processes) for the full credential-withholding and `MANVI_CREDENTIAL_FD` contract.

### Ephemeral credential broker handoff (`MANVI_CRED_BROKER_FD`)

Host launchers that supply a per-VM ephemeral credential broker on Unix should pass an authenticated, pre-connected Unix socketpair descriptor (`>= 3`) via `MANVI_CRED_BROKER_FD` instead of a filesystem socket path (`MANVI_CRED_BROKER_SOCKET`) and role token (`MANVI_CRED_BROKER_TOKEN`):

1. Create a `socketpair(AF_UNIX, SOCK_STREAM)` in the launcher, bind the server end to the broker session/role out-of-band, and pass the client end (`>= 3`) to `manvi` via `MANVI_CRED_BROKER_FD`.
2. At startup, `manvi` enforces `FD_CLOEXEC` on the inherited descriptor before duplicating it, closes the raw descriptor on both success and failure, verifies `FD_CLOEXEC` on the active connection, and unsets all six `MANVI_CRED_BROKER_*` and `WAYLODE_CRED_BROKER_*` variables (which are also stripped by `manvi/childenv` and `manvi/sandbox`).
3. `MANVI_CRED_BROKER_FD` takes precedence over `MANVI_CRED_BROKER_SOCKET`. Legacy socket-path handoff emits a deprecation warning during migration and can be refused fail-closed by setting `MANVI_CRED_BROKER_FD_ONLY=1`.
