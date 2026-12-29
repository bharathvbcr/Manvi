# MANVI Policy & Safety Engine Specification

This document details the security model, policy evaluation hierarchy, override mechanics, and containment boundaries in **MANVI**.

---

## 1. Overview & Core Tenet

In MANVI:
> **A check that did not run must never report the same result as a check that ran and passed.**  
> **A grant that cleared a rule must never report as a clean pass.**  
> **Blocks are overridable when appropriate, but never invisible.**

```mermaid
flowchart TD
    Operation["Tool Call Attempt (File Write / Command Exec)"] --> BoundaryCheck{"1. Boundary Check:<br/>Within Repo Root?"}
    BoundaryCheck -- No --> Refusal["Hard Refusal<br/>(Cannot Escape Repo)"]
    BoundaryCheck -- Yes --> HardRules{"2. Hard Rules Engine:<br/>Secret paths, .git internal, force-push?"}
    
    HardRules -- Matched --> HardBlock["Hard Block<br/>(No Grant / Posture Clears)"]
    HardRules -- Clear --> SoftRules{"3. Soft Rules Engine:<br/>Planned scope, adjacent code graph?"}
    
    SoftRules -- Passed --> CleanPass["Decision: ALLOW<br/>(Clean Pass)"]
    SoftRules -- Violates --> GrantsLedger{"4. Active Grants Check:<br/>Valid unexpired grant?"}
    
    GrantsLedger -- Granted --> GrantedPass["Decision: ALLOW<br/>(Qualified: Marked 'granted' with Grant ID)"]
    GrantsLedger -- No Grant --> PostureCheck{"5. Posture Check:<br/>dev or yolo active?"}
    
    PostureCheck -- yolo --> YoloPass["Decision: ALLOW<br/>(Qualified: Marked 'demoted' by yolo)"]
    PostureCheck -- dev --> DevPass["Decision: ALLOW<br/>(Qualified: Marked 'demoted' by dev)"]
    PostureCheck -- strict --> ApproverCheck{"6. TUI Approver Attached?"}
    
    ApproverCheck -- Yes (Attended TUI) --> OperatorPrompt["Escalate to Operator Modal"]
    OperatorPrompt -- Approved --> HumanGrant["Issue Human Grant & ALLOW"]
    OperatorPrompt -- Denied --> PolicyBlock["Decision: BLOCK"]
    ApproverCheck -- No (Unattended/CI) --> PolicyBlock
```

---

## 2. Five Outcome States

The policy evaluation engine categorizes every operation into five distinct semantic states:

```mermaid
stateDiagram-v2
    [*] --> Evaluated
    Evaluated --> Passed : Rules satisfied cleanly
    Evaluated --> Blocked : Hard rule fired OR soft rule ungranted
    Evaluated --> Granted : Soft rule bypassed via Human/Agent Grant
    Evaluated --> Demoted : Soft rule relaxed by Posture (dev/yolo)
    Evaluated --> Degraded : Rule evaluated without optional index/data
```

| Outcome | Visual Marker | Semantics | Carries Metadata |
|---|---|---|---|
| **Passed** | `✓` (Green) | Strict clean pass. All rules evaluated and satisfied. | None |
| **Blocked** | `✗` (Red) | Operation prevented by hard rule or ungranted soft rule. | Fired Rule, Reason, Severity |
| **Granted** | `✓ [granted]` (Yellow) | Allowed because an explicit override was recorded. | Rule, Grant ID, Grantor, Reason, Expiry |
| **Demoted** | `✓ [demoted]` (Amber) | Allowed because harness posture is `dev` or `yolo`. | Demoting Posture, Shadowed Rule |
| **Degraded** | `✓ [degraded]` (Magenta)| Check executed with missing dependencies or disabled tools. | Degraded Subsystem Name |

---

## 3. The Write Gate Ladder

The Write Gate controls all file creations, overwrites, modifications, and deletions.

```mermaid
flowchart TD
    subgraph HardRulesGroup["Tier 1: Hard Rules (Immutable & Ungrantable)"]
        H1["path.outside_root: Path leaves workspace root"]
        H2["path.secret: Matches .env*, *.pem, *.key, id_rsa, etc."]
        H3["path.restricted: Write to .git, .devcouncil, or an agent client config directory"]
        H4["task.forbidden_change: Path is listed in the task's forbidden changes"]
    end

    subgraph SoftRulesGroup["Tier 2: Soft Rules (Overridable via Grants & Posture)"]
        S1["scope.unplanned: Path was not listed in task plan"]
        S2["scope.read_only: Planned file is read-only"]
        S3["task.absent: No running task authorizes the write"]
    end

    HardRulesGroup --> SoftRulesGroup
```

### Write Gate Rule Details

| Rule ID | Tier | Default Action | Overridable By | Description |
|---|---|---|---|---|
| `path.outside_root` | Hard | **Reject** | *Never* | Traversal attempts (`../`), absolute paths outside workspace. Writes under the temporary directories are allowed unless the root itself lives there. |
| `path.secret` | Hard | **Block** | *Never* | Matches sensitive files (`.env`, `credentials/`, `secrets/`, `id_ed25519`, `*.pem`). |
| `path.restricted` | Hard | **Block** | *Never* | Protects `.git`, `.devcouncil` and the agent client config directories (`.claude/`, `.codex/`, `.cursor/`, ...). |
| `task.forbidden_change` | Hard | **Block** | *Never* | The task lists the path in `forbidden_changes`. |
| `path.secret_read` | Hard | **Block** | *Never* | The read-side twin of `path.secret`: `devcouncil_read_file`, and the diff, search and history readers, withhold credential paths and name what they withheld. |
| `scope.unplanned` | Soft | **Block** | Human, Posture | Changes to files not declared during `devcouncil_checkout_task`. |
| `scope.read_only` | Soft | **Block** | Human | The plan declares the file read-only. |
| `task.absent` | Soft | **Block** | Human, Posture | No running task authorizes the write. |
| `path.protected_write` | Warn | **Warn** | Agent | A high-impact file (`package.json`, lockfiles, `Dockerfile`, CI workflows) is allowed but must be verified. |

---

## 4. The Command Gate Ladder

The Command Gate verifies shell commands before execution by the agent. The
diagram shows the rules that judge what a command does, not every hard rule:
the structural refusals (`command.substitution`, `command.heredoc`,
`command.reparse`, `command.directory_change`, `command.too_long`,
`command.operand.unverifiable`, ...) are not drawn, and DevCouncil's
`backend/go_orchestrator/policy/decision.go` is the full list.

```mermaid
flowchart TD
    subgraph HardCmdRules["Command Gate Hard Rules"]
        C1["command.force_push: Rejects push -f, push --force-with-lease, +refs/heads/*"]
        C2["command.bypass_flag: Rejects --no-verify / commit -n, --no-gpg-sign, core.hooksPath and GIT_CONFIG_* overrides, git config writes, env -i git, and raw plumbing (update-ref, commit-tree, send-pack, fast-import)"]
        C3["command.git_read_argument: Rejects a read-only git command whose arguments do more than read: a command substitution, a path outside the root or a secret path, --output/--no-index/-O, a -c key or GIT_* assignment that can run a program or point git elsewhere"]
        C4["command.secret_read: Rejects a command whose operand or input redirection names a secret path"]
        C5["command.protected_reset: Rejects a hard reset of a protected branch"]
    end

    subgraph SoftCmdRules["Command Gate Soft Rules"]
        C6["command.no_lease: Shell commands need an active task lease"]
        C7["command.not_allowed: Command is in neither the task's nor the global allowlist"]
    end

    HardCmdRules --> SoftCmdRules
```

### What a Command Line Reads

`command.secret_read` is the shell's half of `path.secret_read`. A clause is
refused, in every posture that keeps the hard rules (all but `yolo`), when one of
its operands, a `--opt=value` or `rev:path` value, or the target of a `<`
redirection names a path under the secret patterns. Wildcards are expanded
against the working tree, so `cat .e*` is judged as `.env`; symlinks inside the
root are followed; a plain file reader (`cat`, `head`, `cp`, `base64`, ...) given
an operand a command substitution chooses (`cat $(pick)`) is refused as
unjudgeable.

Variables are read before any rung runs (DevCouncil `policy/command_bindings.go`).
A leading `~`, `$HOME`, `$TMPDIR` and every variable the line assigns a literal
value — `f=x; …`, `export W=…`, each item of a `for` list — are rewritten to their
values and every reading is judged, so `F=.env; cat $F` is refused and
`cat ~/notes` is judged as the path it names. A variable the line does not bind
(`cat $f`, `cp a $W/b`) is judged by its spelling rather than refused; the
accepted cost is that a parent environment can point it somewhere the gate did
not see. Writes under the temporary directories (`$TMPDIR`, `/tmp`,
`/private/tmp`) are allowed although they leave the root, unless the root itself
lives there. Operands a command only writes (`cp`'s destination, `tee`, `sed -i`) are the
write rungs' to judge, commands that only print a name (`echo`, `ls`, `rm`)
are not reads, and search/text-tool program or pattern operands (for example
`grep -o 'gh:.*'`) are not judged as file paths.

What this rung does not do is stated, not implied. It reads the command line, so
it does not see a script on disk, an interpreter's own argument
(`python -c "open('.env')"`), or an expansion given to a command outside the
plain-reader list. Nor is there a rule for destructive commands (`rm -rf /`,
`mkfs`, fork bombs): those are refused only because no allowlist admits them
(`command.not_allowed`, soft), and an allowlist entry or a demoting posture lets
them through. `git_commit` additionally refuses staged content that is, or
contains, what a secret-path file or a known credential holds, so copying `.env`
to another name does not put it in history.

### What a Command Line Writes

A command line has two things to judge, not one: the command, and the files its
redirections open. The second is judged through exactly the path a `WriteFile`
call faces, so `cmd > .env` cannot be treated differently from writing `.env`
directly.

Three properties make that hold rather than merely intend it:

- **Redirect enumeration descends into command substitutions.** `sh -c` executes
  what is inside `$( )`, backticks, `<( )` and `>( )`, redirections included, so
  `echo $(echo x > .env)` writes `.env`. Targets are collected from every span
  the ladder recurses into, to the same depth bound.
- **The rung is skipped only for a *hard* denial.** A hard denial is undemotable
  and ungrantable, so the command cannot run. Every other outcome — including a
  *soft* denial — has its redirections judged, because a soft denial is exactly
  what a gate mode demotes or a grant clears. The two verdicts are merged by
  DevCouncil's `BlockStrength` (`DevCouncil/backend/go_orchestrator/policy/decision.go`), so the stronger survives into the grant-and-mode step.
- **A target that cannot be resolved refuses.** `> $HOME/x`, `> ~/.ssh/keys`, and
  any target inside a construct that could not be read to its end are refused as
  unverifiable writes rather than skipped.

The invariant these add up to, and the one the differential test in
`gate/redirect_test.go` asserts against the real filesystem, is:

> The gate's verdict on a command line is never more permissive than its verdict
> on the files that command writes.

### Bounded Cost

The gate is asked about every command an agent runs, and the command is a string
a model composed, so deciding must cost a bounded amount and the bound cannot
rest on the model's restraint. Two limits enforce that, and both refuse rather
than truncate:

- `command.too_long` (Hard, 128 KiB) is checked once before any rung reads the
  line. It is not a rung inside the ladder, because a rung is reached per clause
  — after the splitter has already walked the whole input, which is most of the
  cost it exists to avoid.
- `maxRedirectTargets` (64 distinct paths, `DevCouncil/backend/go_orchestrator/policy/command_redirect.go`) bounds how many writes one command
  line may be judged to perform. Exceeding it is reported as an *incomplete*
  enumeration, so the caller fails closed instead of judging the first sixty-four
  and ignoring the rest.

`gate/bounds_test.go` asserts that every adversarial shape decides inside a
budget, which is what keeps these from silently drifting into "large enough not
to matter".

### The Boundary: Inline Code vs. Code On Disk

Two rungs — `command.heredoc` and `command.reparse` — refuse constructs whose
meaning is not in the text being judged. A heredoc body has no statically
checkable end; an `eval` argument is a single quoted word until sh discards the
quotes that made it one. Both are refused outright rather than guessed at.

Executing a script that lives **on disk** is deliberately not addressed by this
ladder. `sh x.sh`, `make`, `pytest` and every test runner load code that is not
in the command string at all, so no reading of that string could catch it; the
allowlist decides whether those command words may run, and the write gate
decides what the resulting process may write through the harness's own tools.
Refusing the command words that read files would deny ordinary development work
while leaving the capability one rename away. This boundary is stated here so it
is a known limit rather than an assumed guarantee.

### Command-policy fixture

Command policy normalization is pinned across 256 test vectors in `testdata/command-parity.tsv` (a frozen snapshot of the Go gate; the Python `devcouncil` package is deleted):
- Unwraps `uv run`, `poetry run`, `bundle exec`, `npx`.
- Decodes shell chaining (`&&`, `||`, `;`, `|`).
- Detects refspec force pushes (e.g. `git push origin +main:main`).
- Intercepts `--no-gpg-sign` on git commit and push. (Since DevCouncil cc203919 the live gate also refuses `--no-verify`; this frozen fixture predates that.)

### Shell commits and the post-exec ref guard

The command policy allows `git commit` in the shell. Since DevCouncil cc203919 it refuses `--no-verify`/`-n` and inline `commit-tree`/`update-ref` plumbing as hard `command.bypass_flag`, but a command string is not a boundary the harness can read: sh builds words at run time (`git${IFS}commit`, `{git,commit}`, `xargs git`, `| sh`), and a renamed git, an interpreter, `make`, a script, a pre-commit hook or `commit-tree` + `update-ref` can commit without the line saying so. Manvi's staged-content secret scan is not a hook, so it is not waived. `devcouncil_exec_command` therefore checks the outcome rather than the command (`manvi/devcouncil/refguard.go`):

1. Before the shell runs, every ref (including `refs/stash`, the detached `HEAD` of every worktree from `git worktree list --porcelain`, and the per-worktree `refs/worktree`, `refs/bisect` and `refs/rewritten` of linked worktrees) is recorded. If the refs cannot be recorded in a repository, the command is not run. A directory that is not a git repository is not guarded.
2. After it returns, however it ended, each ref that changed or appeared is read and the commits newly reachable from it and from no recorded oid are listed (more than 200 is reported as an unscanned set, never scanned in part).
3. Each new commit is judged against its parent(s) by `treeContentLeaks`, the same content scanner the commit tool uses on the tree it is about to commit, plus the secret-path names. A merge is blamed only for what leaks against every parent.
4. **Rollback (owner may veto this):** only a ref whose new commits leak is restored, with `git update-ref <ref> <old> <current>` (a ref that did not exist is deleted with `update-ref -d <ref> <current>`), so a ref moved meanwhile is not clobbered. The result is a hard `path.secret` violation naming the ref, the commit and the files, never the value. The index and working tree are untouched. If the snapshot, scan or restore fails, the result is a violation that says MANUAL INTERVENTION NEEDED with the exact ref and oid state; it is never a pass.

**Found versus not scanned.** A commit that leaks is `path.secret`. A set the guard could not scan (more than 200 new commits, a timeout, an unreadable ref, or a linked worktree's refs readable before a command and not after it) is `ref.unscanned`: the same hard, ungrantable block, with its own label and wording and the ref and reason named, and never reported as a credential found. A directory that is not a git repository is recognised by the absence of any `.git` entry (or bare-repository shape) on its path, not by git's locale-dependent message. A linked worktree's own refs (`HEAD`, `refs/worktree`, `refs/bisect`, `refs/rewritten`) are read through its administrative directory in the common git dir (`git --git-dir=<common>/worktrees/<id>`), which needs no working tree: a worktree whose directory was moved, deleted, lost its `.git` or has a garbage one is still read, and a rollback of such a ref uses the same `--git-dir`. The only skip is an admin directory git cannot read whose worktree git itself lists as prunable with its directory gone; any other unreadable admin directory refuses the command, and one readable before a command and not after it is `ref.unscanned`.

**Between calls.** The refs as the last call left them are kept as a baseline. A descendant that left the killed process group (a `setsid()` survivor) can move a ref after the check; the next call compares the current refs with that baseline before it takes its own snapshot and scans what appeared. A leak found there is **reported as a violation and not rolled back**: the writer may be the operator, and the harness never rewrites the operator's refs. A baseline that cannot be compared (the repository was re-created, or overlapping calls made it ambiguous) is reported as a problem or a note, never passed silently. The same stored baseline means a leak committed between calls is reported, not rolled back.

The commit tool keeps its pre-commit scan and refuses before committing.

Residuals: commit and push in one command line (the objects have left before the check; the guard names the remote when a remote-tracking ref moved onto the leak and says so when the command mentions push, but cannot recall it; plain `git push` is allowed by the command policy, only force pushes are denied); dangling objects and the reflog hold the secret until git expires them; repositories other than the one at the registry root (a fresh `git init` or clone elsewhere; linked worktrees share refs and are covered); objects written but never referenced; and the secret set is read after the command. A two-step disable (`mv .git .gitx`, run a command in the non-repository, move it back, then commit) is the same class as commit-and-push and is not covered. Rollback is per Registry, not per author: a leaking commit an operator or another Registry's sub-agent made during the command is rolled back with the command's own, because the guard has no identity to attribute it by (scoping is an owner decision). A `git stash` whose contents leak is rolled back like any other ref (the stash commit id is in the report for recovery).

---

## 5. The Grants Ledger & Overrides

Grants provide a traceable, scoped, time-bounded exemption from soft policy rules.

```mermaid
classDiagram
    class Grant {
        +ID: string
        +Authority: Authority (Human | Agent)
        +Rule: string
        +Pattern: string
        +Reason: string
        +IssuedAt: time.Time
        +ExpiresAt: time.Time
        +IsValid(rule, target) bool
    }

    class Authority {
        <<enumeration>>
        Human
        Agent
    }

    class Ledger {
        -grants: []Grant
        +Issue(req GrantRequest) (Grant, error)
        +Match(rule, path) (Grant, bool)
        +Active() []Grant
        +PruneExpired()
    }

    Ledger o-- Grant
    Grant --> Authority
```

### Grant Authority Invariants

1. **Hard Rules Are Ungrantable**: Any attempt to issue a grant for a hard rule (`path.secret`, `path.outside_root`, `command.force_push`) fails immediately with `ErrUngrantableRule`.
2. **Mandatory Reason**: Every grant must specify a non-empty human-readable justification.
3. **Bounded TTL**: Grants have a maximum lifetime (default: 15 minutes). A negative or zero TTL fails validation.
4. **Literal vs Glob Matching**: Path patterns are matched strictly; literal paths cannot alias to globs.

---

## 6. Harness Posture Matrix

Harness posture governs the baseline behavior of soft rules across the entire system.

```mermaid
flowchart LR
    subgraph Postures["Harness Postures"]
        Dev["dev (Default)"]
        Strict["strict"]
        Yolo["yolo"]
    end

    subgraph DevBehavior["dev Posture"]
        D1["Hard Rules: ENFORCE"]
        D2["Soft Rules: REPORT (Demoted)"]
        D3["Operator Asked: NO"]
    end

    subgraph StrictBehavior["strict Posture"]
        S1["Hard Rules: ENFORCE"]
        S2["Soft Rules: ENFORCE"]
        S3["Operator Asked: YES (in TUI)"]
    end

    subgraph YoloBehavior["yolo Posture"]
        Y1["Hard Rules: OFF (Repo Root Included)"]
        Y2["Soft Rules: OFF"]
        Y3["Operator Asked: NO"]
    end

    Dev --> DevBehavior
    Strict --> StrictBehavior
    Yolo --> YoloBehavior
```

### Detailed Posture Comparison

| Feature / Behavior | `strict` | `dev` (Shipped Default) | `yolo` |
|---|---|---|---|
| **Root Containment** | Enforced (the policy gate excepts temp directories; the file tools do not) | Enforced (same as `strict`) | *Off* (Recorded as degraded) |
| **Credential & Git Hard Rules** | **Enforced** | **Enforced** | *Off* (Recorded as degraded) |
| **Task Scope Soft Rules** | **Enforced** | *Advisory* (Recorded as demoted) | *Off* |
| **Operator Escalation (TUI)** | Prompts Modal | No Prompts | No Prompts |
| **Run Classification** | Strict | Weakened | Weakened |
| **Permitted Authority** | Human / Agent | Human / Agent | Human Only |

---

## 7. Credential Scrubber Subsystem

Credential protection operates in multiple layers to prevent API keys and secrets from reaching the terminal, logs, or LLM providers:

```mermaid
flowchart LR
    Source["Raw Text Output<br/>(Tool results, Errors, HTTP responses)"] --> Scrubber["credentials.Scrubber"]
    Scrubber --> PatternMatch["Match Watched Values:<br/>exact credential values the process holds"]
    PatternMatch --> Redact["Redact to [redacted]"]
    Redact --> Sanitize["ui.Sanitize:<br/>Strip ANSI escape injections & Bidi controls"]
    Sanitize --> Sink["Terminal / TUI / session log"]
```

- **`credentials.Scrubber`**: Exact-value scrubber: it replaces the credential values the process was given to watch (provider keys resolved from the environment and keychain) and recognises no key formats or high-entropy strings. A value split across stream fragments therefore matches nothing, which is why the session file does not persist `AssistantChunk` events at all.
  It fails closed: once a value it was given cannot be watched (no locked memory, or a secret that cannot be opened) or its guarded copies have been wiped, `Clean` returns `[withheld: the credential scrubber is not armed: <reason>]` in place of every text for the rest of the process, rather than passing text on as cleaned.
  Concurrent updates to watched needles use copy-on-write buffer management, ensuring concurrent turns and watchers never race on memory slices.
- **JSON Object Key Scrubbing**: Structured session payloads (`rewritePayload`) scrub JSON object keys as well as values. Secret keys are redacted, and duplicate names created by scrubbing are disambiguated deterministically with linear `#2`, `#3` suffixes in byte order. Structural schema keys (`kind`, `message`, `provenance`, etc.) are protected from renaming to preserve JSON envelope decodability.
- **`credentials.Secret` type**: Prevents in-memory strings from printing via `fmt.Sprintf` `%v` or `%s`.
- **Signed Reasoning Scrubbing**: When the privacy scrubber modifies text inside a cryptographically signed thinking block, replaying that block with its original signature would fail provider validation (e.g., Anthropic 400 rejection). The scrubber drops modified signed thinking blocks whole along with their entire signed run (`reasoning_redacted`). Furthermore, retroactive history scrubs (`RestoreSensitiveLog`) drop subsequent assistant signed reasoning via `llm.DropSignedReasoning`, since upstream thinking signatures cryptographically bind earlier conversation history.
- **`ui.Sanitize`**: Cleans bi-directional override characters (Bidi), terminal control codes, and malformed UTF-8 sequences.

---

## 8. Environmental, Transport & Input Hygiene

Beyond write and command execution ladders, MANVI enforces fail-closed safety across external interfaces:

1. **Cross-Origin Transport Isolation**:
   - Provider HTTP clients strictly refuse cross-origin redirects (e.g. HTTP 307/308 redirects changing scheme, host, or port) with a permanent `ErrCrossOriginRedirect`.
   - Prevents credential headers (`x-api-key`, `x-goog-api-key`) and prompt payloads from leaking to foreign domains. Same-origin redirects are capped at 10 hops.
2. **Git Diff Driver & Hook Hardening**:
   - Every patch-producing Git invocation (`diff`, `show`, `log -p`, `blame`, `diff-tree`, `format-patch`, etc.) strictly enforces `--no-textconv --no-ext-diff`.
   - Prevents untrusted repositories from executing arbitrary local binaries via `.gitattributes` textconv or external diff configurations during verification or diff rendering.
   - All Git subprocesses spawned by the `devcouncil` package enforce `core.hooksPath=os.DevNull` and `core.fsmonitor=false`, preventing repository hooks (`.husky`, `.git/hooks`) or background fsmonitor programs from executing un-gated scripts or staging uninspected files during agent turns. The host's own git helpers (`serve/git.go`, `bootstrap`) carry the same two settings. Commit signing (`commit.gpgsign`, `gpg.program`) and operator-configured `filter.<x>.clean` filters are deliberately left as the operator configured them, since `.git/config` is a protected write path; `devcouncil_exec_command` running `git commit` keeps repository hooks, as the shell already runs arbitrary commands under the same gate.
3. **Commit Tool Staging & Post-Condition Invariants**:
   - The commit tool scans only added content by blob across all versions Git holds (HEAD, index, working tree).
   - Binary files are streamed by blob from the object store to detect exact credential copies without buffering entire large files in memory.
   - Resource bounds (e.g. unreadable files or line limits) are emitted as non-fatal `scan_notes` rather than locking the agent out of committing unrelated work.
   - Post-commit tree verification: the staged tree is verified before and after policy checks, and the newly committed tree must match the checked tree; any discrepancy triggers an immediate compare-and-swap rollback via `update-ref` that only affects this call's commit.
4. **Literal Git Staging & Object Resolution**:
   - `devcouncil_git_stage` executes with `GIT_LITERAL_PATHSPECS=1` and evaluates all directory expansions against secret-path rules prior to invoking `git add`, blocking wildcard-based bypasses (e.g., `.e*`).
   - `devcouncil_git_show` resolves arguments strictly via `<object>^{commit}`, preventing `:` syntax from leaking blobs or trees into commit metadata.
5. **Untrusted Prompt Input & Hidden-Rune Validation**:
   - Instruction files (`AGENTS.md`, `CLAUDE.md`) and skill files are read through gated readers and validated against an enumerated hidden-rune policy (`unicode/hidden.go`).
   - Rejects zero-width spaces, joiners, and bidi override controls designed to conceal prompt-injection payloads from human inspection while allowing legitimate multilingual Unicode text.
6. **Lessons Database Integrity**:
   - Lesson store inputs are validated to prevent markdown headings that mimic internal section markers (`lessons.Heading`), preventing structure forgery during persistence and restore.
7. **OS-Rooted Workspace Readers & Windows Path Guards (`manvi/internal/winpath`, `manvi/internal/rootedpath`)**:
   - TUI file and image readers (`/view`, `/attach`, image cache, inspector) enforce OS-rooted workspace handles (`manvi/cmd/manvi/tui.go`, `manvi/ui/image.go`, `manvi/ui/tui/`).
   - `winpath` checks Windows path aliases and UNC paths lexically cross-platform and refuses Windows reserved DOS device names (`CON`, `NUL`, `COM0`–`COM9`, `LPT0`–`LPT9`, etc.) on Windows only (`IsUNCOrDevicePath`), so filenames containing `:` remain readable outside Windows.
8. **Linux Landlock Non-Root Requirement (`manvi/sandbox/landlock.go`)**:
   - Where bubblewrap (`bwrap`) cannot run, Linux falls back to Landlock + seccomp-bpf only for ordinary (non-root) users. Running Landlock as root returns `ErrLandlockAsRoot` and refuses the command, because Landlock does not restrict `chmod` or signals; bubblewrap remains available as root.
9. **Off-Loopback Egress Redaction (`manvi/serve/egress.go`, `manvi/llm/redact`)**:
   - Every request passing through `redact.Provider` (including pull request review and triage) inspects text behind JSON escapes unconditionally.
   - Off-loopback calls from `work.verify.task` (verification critic) and automatic `work.tasks.suggest` require `dcredact`; secret-named files are excluded from verification diffs on every model (degraded and named), and tasks holding credential-shaped fields are held back from automatic suggestions.

---

## 9. Related Documentation

- [Documentation Index](README.md)
- [Why MANVI is Different (Comparison)](COMPARISON.md)
- [Technical Architecture Specification](ARCHITECTURE.md)
- [Agent & Turn Lifecycle Specification](AGENT_AND_TURN_LIFECYCLE.md)
- [CLI & Configuration Reference](CLI_AND_CONFIGURATION.md)
- [DevCouncil Native Tool Suite](TOOLS_REFERENCE.md)
- [Hardening Ledger & Defects](HARDENING_LEDGER.md)
- [Architectural Trade-offs](TRADE_OFFS.md)

