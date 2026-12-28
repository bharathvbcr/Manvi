// Package clidocs owns the structured metadata for Manvi's CLI commands,
// repository auto-preparation rules, headless exit codes, flag catalog
// extensions, and user-config allowlist. Both cmd/manvi and the CLI
// documentation generator (cmd/clidocgen) read from this package so runtime
// behavior and docs/CLI_AND_CONFIGURATION.md cannot drift apart.
package clidocs

import (
	"slices"
	"strings"
	"sync"
)

// PrepareMode describes whether a CLI subcommand prepares the repository
// (creating the state directory and managed .gitignore rules) before running.
type PrepareMode int

const (
	// PrepareNever leaves the working tree untouched.
	PrepareNever PrepareMode = iota
	// PrepareAlways prepares the repository whenever the command runs (unless
	// help was requested).
	PrepareAlways
	// PrepareWithArg prepares the repository only when at least one argument
	// follows the command name (a bare invocation is a usage error).
	PrepareWithArg
	// PrepareSubcommands prepares the repository only when args[1] matches one
	// of CommandSpec.PrepareSubcommands.
	PrepareSubcommands
)

// CommandDocRow is one row in the CLI Command Reference table in
// docs/CLI_AND_CONFIGURATION.md.
type CommandDocRow struct {
	Title       string
	Syntax      string
	Description string
}

// CommandSpec is the single structured definition for one top-level Manvi CLI
// command.
type CommandSpec struct {
	// Name is the primary subcommand name (e.g. "doctor", "gusset-check").
	Name string
	// Aliases are additional top-level spellings that dispatch to the same
	// command (e.g. "global" for "use", "--version" for "version").
	Aliases []string
	// UsageLines are the exact indented lines printed under "Usage:" in
	// `manvi --help`.
	UsageLines []string
	// DocRows are the rows rendered into the CLI Command Reference table.
	DocRows []CommandDocRow
	// CLIFlags lists the structured CLI options for commands whose parsers share
	// flag specs with clidocs.
	CLIFlags []CLIFlagSpec
	// Prepare governs whether preparesRepository returns true for this command.
	Prepare PrepareMode
	// PrepareSubcommands lists the sub-verbs that prepare the repository when
	// Prepare == PrepareSubcommands.
	PrepareSubcommands []string
	// ReadOnlySubcommands lists sub-verbs explicitly called out as read-only in
	// the Repository Auto-Preparation section (for example "status" under "map").
	ReadOnlySubcommands []string
	// PreDispatch marks commands handled before config loading / dispatch table
	// lookup (help, version).
	PreDispatch bool
}

// Matches reports whether name is the command's primary name or one of its
// aliases.
func (c CommandSpec) Matches(name string) bool {
	if c.Name == name {
		return true
	}
	return slices.Contains(c.Aliases, name)
}

// ExitCodeSpec is one row in the Headless Exit Codes table in
// docs/CLI_AND_CONFIGURATION.md.
type ExitCodeSpec struct {
	Code           int
	Meaning        string
	Interpretation string
}

// commands is the ordered single source of truth for Manvi's top-level CLI.
// Order here governs `manvi --help` output and the CLI Command Reference table.
var commands = sync.OnceValue(func() []CommandSpec {
	return []CommandSpec{
		{
			Name: "tui",
			UsageLines: []string{
				"  manvi [--prompt TEXT|-p TEXT] [--resume ID|-c|--continue] [--permission-mode MODE|--mode MODE]",
				"  manvi tui [--prompt TEXT|-p TEXT] [--resume ID|-c|--continue] [--permission-mode MODE|--mode MODE]",
				"                                    Full-screen face: transcript, composer, approvals, dashboard",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Interactive TUI",
					Syntax:      "`manvi` or `manvi tui [--prompt TEXT\\|-p TEXT] [--resume ID\\|-c\\|--continue] [--permission-mode MODE\\|--mode MODE]`",
					Description: "Launch the modern full-screen Elm-loop TUI (tab strip, live theme switcher, session switcher, rich markdown & diff rendering). `--prompt` submits an opening prompt, `--resume` reopens a saved session by id, `-c`/`--continue` resumes the most recent saved session, and `--permission-mode` sets the starting permission mode, so a host terminal tab can launch Manvi ready to work.",
				},
			},
			Prepare: PrepareAlways,
		},
		{
			Name: "doctor",
			UsageLines: []string{
				"  manvi doctor                      Check configuration, store reachability, and weakened gates",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "System Diagnostics",
					Syntax:      "`manvi doctor`",
					Description: "Validate active configuration, verify SQLite store reachability, and detect weakened security gates. Strictly read-only: never scaffolds `.devcouncil` or mutates `.gitignore`.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "gusset-check",
			UsageLines: []string{
				"  manvi gusset-check                Prove the linked Rust engine is dc-glob on Gusset",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Gusset Engine Check",
					Syntax:      "`manvi gusset-check`",
					Description: "Prove the linked Rust policy glob engine is `dc-glob` on Gusset (or report pure-Go fallback under `CGO_ENABLED=0`).",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "flags",
			UsageLines: []string{
				"  manvi flags [--all]               Show settings, their values, and where each value came from",
				"  manvi flags set KEY VALUE         Move a setting on human authority, for this process",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Settings Inspection",
					Syntax:      "`manvi flags [--all]`",
					Description: "Display all configuration flags, active values, safety ratings, and origin layers.",
				},
				{
					Title:       "Runtime Flag Modification",
					Syntax:      "`manvi flags set KEY VALUE`",
					Description: "Set a configuration value for the current process. Fails closed if the flag is marked `startup`-only or moves a safety setting illegally.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "lease",
			UsageLines: []string{
				"  manvi lease list                  Show who holds what",
				"  manvi lease acquire TASK OWNER    Take a lease (--ttl 15m)",
				"  manvi lease release TASK TOKEN    Release a lease",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Task Lease Listing",
					Syntax:      "`manvi lease list`",
					Description: "Display active task checkouts, lease owners, tokens, and remaining TTLs.",
				},
				{
					Title:       "Task Lease Acquisition",
					Syntax:      "`manvi lease acquire TASK OWNER [--ttl 15m]`",
					Description: "Atomically checkout a task and claim an exclusive lease. Fails if task is already held.",
				},
				{
					Title:       "Task Lease Release",
					Syntax:      "`manvi lease release TASK TOKEN`",
					Description: "Atomically relinquish a held task lease using its cryptographic token.",
				},
			},
			Prepare:            PrepareSubcommands,
			PrepareSubcommands: []string{"list", "acquire", "release"},
		},
		{
			Name: "check",
			UsageLines: []string{
				"  manvi check (PATH | --cmd COMMAND) [--task ID]",
				"                                    Evaluate a write or command against policy, and say why",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Policy Pre-Check",
					Syntax:      "`manvi check (PATH \\| " + CheckFlagCmd.Flag() + " " + CheckFlagCmd.Value + ") " + CheckFlagTask.Syntax(true) + "`",
					Description: "Probe write or command gate policy for a file path or shell command (`--cmd`) without touching the filesystem; outputs decision, fired rules, and explanation.",
				},
			},
			CLIFlags: CheckFlags,
			Prepare:  PrepareNever,
		},
		{
			Name: "allow",
			UsageLines: []string{
				"  manvi allow (PATH | --cmd COMMAND) --reason TEXT [--task ID]",
				"                                    Grant a human override for a blocked write or command",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Human Override",
					Syntax:      "`manvi allow (PATH \\| " + AllowFlagCmd.Flag() + " " + AllowFlagCmd.Value + ") " + AllowFlagReason.Syntax(true) + " " + AllowFlagTask.Syntax(true) + "`",
					Description: "Record an audited human grant in the ledger to unblock a soft policy denial for a file path or shell command (`--cmd`), optionally scoped to `--task ID`.",
				},
			},
			CLIFlags: AllowFlags,
			Prepare:  PrepareWithArg,
		},
		{
			Name: "tools",
			UsageLines: []string{
				"  manvi tools [--json]              List the native DevCouncil tools an agent can call; --json prints",
				`                                    [{"name","class":"read"|"write","description"}], one per tool`,
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Native Tools List",
					Syntax:      "`manvi tools [--json]`",
					Description: `List all 59 native tools (58 in a repository with no skills) with a read/write class and a one-sentence description. ` + "`--json`" + ` prints the same list as one JSON array of ` + "`{\"name\": string, \"class\": \"read\"\\|\"write\", \"description\": string}`" + ` objects, in the table's order, and exits 0. Any other argument is refused with exit 1.`,
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "tool",
			UsageLines: []string{
				"  manvi tool NAME [--json ARGS]     Call one natively, the same path an agent takes",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Direct Tool Execution",
					Syntax:      "`manvi tool NAME [--json ARGS]`",
					Description: "Execute a native tool directly over the same dispatch path an agent takes.",
				},
			},
			Prepare: PrepareWithArg,
		},
		{
			Name: "providers",
			UsageLines: []string{
				"  manvi providers                   Show model providers and whether a credential is present",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Provider Detection",
					Syntax:      "`manvi providers`",
					Description: "List supported LLM providers and detect present API keys/credentials in environment.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "account",
			UsageLines: []string{
				"  manvi account <which|list|doctor|exec|version>",
				"                                    Select an Anthropic account from ~/.anthropic-accounts or exec with its Keychain key",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Anthropic Account Selector",
					Syntax:      "`manvi account <which\\|list\\|doctor\\|exec\\|version>`",
					Description: "Select an Anthropic account from `~/.anthropic-accounts`, verify Keychain credentials, or exec a command with its Keychain key. The standalone `anthropic-account` binary runs the same code.",
				},
			},
			Prepare:     PrepareNever,
			PreDispatch: true,
		},
		{
			Name: "agents",
			UsageLines: []string{
				"  manvi agents                      Show sub-agent roles: role → tier → model",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Sub-agent Roles",
					Syntax:      "`manvi agents`",
					Description: "Show each sub-agent role, the tier it runs on, and the model that tier resolves to for the default provider (role → tier → model).",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "budget",
			UsageLines: []string{
				"  manvi budget [reconcile]          Show hosted provider spend against MANVI_BUDGET_DAILY_USD and MANVI_BUDGET_RUN_USD;",
				"                                    reconcile retains reservations left by exited processes",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Hosted Spend",
					Syntax:      "`manvi budget`",
					Description: "Show hosted provider spend (settled, retained, in flight, daily, per-run, and per-provider totals) against `MANVI_BUDGET_DAILY_USD`, `MANVI_BUDGET_RUN_USD`, and `MANVI_ANTHROPIC_BUDGET_USD`. With any spend cap set, every hosted request (`anthropic`, `gemini`, `xai`) from any project or session draws on one shared ledger, local models remain explicitly zero-cost, and a request whose worst-case cost would pass an active cap is refused before it is sent. The ledger defaults to `<user config dir>/manvi/budget/anthropic.json`; set `MANVI_BUDGET_LEDGER` (or legacy `MANVI_ANTHROPIC_BUDGET_LEDGER`) to an absolute path to move it. Managed Claude agents started by `manvi serve` never inherit `ANTHROPIC_API_KEY`, cap or no cap (see [Child processes](#child-processes)), so spend they could make on it never bypasses the ledger. `manvi budget reconcile` moves attempts left in flight by an exited process into retained spend (still counted against the limit); every reservation does the same before it is admitted.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "tiers",
			UsageLines: []string{
				"  manvi tiers                       Show the model and effort each tier runs at, and where each came from",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Tier Profile",
					Syntax:      "`manvi tiers`",
					Description: "Print the model and effort each tier runs at — `advisor`, `main`, `heavy`, `lite`, `basic` — the setting and layer each value came from, and the effort ceiling each tier inherits. Runs the same check a session runs at startup, prints the table either way, and exits 1 on a profile a session would refuse. See [Tier profile](#tier-profile).",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "local",
			UsageLines: []string{
				"  manvi local [--resolve]           Find local model servers; --resolve prints what a run would use,",
				"                                    --timeout DURATION bounds the scan",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Local LLM Discovery",
					Syntax:      "`manvi local [--resolve] [--timeout DURATION]`",
					Description: "Scan loopback ports to discover active local LLM servers (Ollama, MLX, vLLM, llama.cpp, LM Studio, Jan). `--resolve` displays the chosen candidate with origin annotations.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name:    "use",
			Aliases: []string{"global"},
			UsageLines: []string{
				"  manvi use|global [" + strings.Join(UseModes, "|") + "] [--json]",
				"                                    Choose, for every app that runs manvi, cloud (Claude), local, or Bedrock;",
				"                                    cloud takes --model, local takes --base-url and --model, bedrock takes --region and --model",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Cloud or Local",
					Syntax:      "`manvi use [" + strings.Join(UseModes, `\|`) + "] " + FormatFlagsSyntax(UseFlags, true) + "` (alias `manvi global`)",
					Description: "Make Manvi's own user config the one cloud/local/bedrock switch for every app that runs manvi (a shell, Waylode, a script). Bare, report which is in force, where that came from (`default`, `config`, `env`, `flag`), the model each mode would use, any environment variable that shadows the saved choice, and the user config path; `--json` prints the same as a host contract (fields are added, never renamed). `use cloud` saves `llm.provider.default: anthropic`, and with `--model` the main tier `llm.tier.main` (checked against the Anthropic catalogue). `use local` saves `llm.provider.default: local` and optionally `llm.local.base_url` (an http(s) URL with a host, no credentials, query or fragment) and `llm.local.model`. `use bedrock` saves `llm.provider.default: bedrock` and optionally `llm.bedrock.region` (`--region`) and `llm.bedrock.model` (`--model`). The write goes to the user config (refused when that path is inside the repository), is atomic (temporary file and rename, `0600`), keeps every other line, and is read back through the real loader so the status printed is what the next run sees. It touches no credential: the key is whatever the host already supplies, and the status carries no credential state.",
				},
			},
			CLIFlags: UseFlags,
			Prepare:  PrepareNever,
		},
		{
			Name: "pull",
			UsageLines: []string{
				"  manvi pull                        Fast-forward the current branch; refuses a dirty tree",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Safe Pull",
					Syntax:      "`manvi pull`",
					Description: "Fast-forward the current branch with `git pull --ff-only`. Refuses to run while the working tree has staged, modified, or untracked files.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "push",
			UsageLines: []string{
				"  manvi push                        Push the current branch to its configured upstream",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Safe Push",
					Syntax:      "`manvi push`",
					Description: "Push the current branch to its configured upstream with no force or refspec override.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "issues",
			UsageLines: []string{
				"  manvi issues                      Report open GitHub issues, newest activity first",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Issue Report",
					Syntax:      "`manvi issues`",
					Description: "Report up to 100 open GitHub issues through the authenticated `gh` CLI, sorted by latest activity. A 100-row result is explicitly marked as capped.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "watch",
			UsageLines: []string{
				"  manvi watch [--json]              Render the event stream: a terminal face, or NDJSON for CI",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Event Wire Watcher",
					Syntax:      "`manvi watch [--json]`",
					Description: "Stream the typed `ui.Event` wire to terminal or emit raw NDJSON lines for CI pipelines.",
				},
			},
			Prepare: PrepareAlways,
		},
		{
			Name: "run",
			UsageLines: []string{
				"  manvi run [-p] PROMPT             Drive one turn with no terminal: scripts, CI, benchmarks",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Headless Turn",
					Syntax:      "`manvi run -p \"PROMPT\"`",
					Description: "Drive a single agent turn without terminal interaction. Ideal for scripts, CI, and benchmarks.<br/>• `-c`, `--continue`: Continue the latest session.<br/>• `--resume ID`: Resume a specific recorded session.<br/>• `--task ID`: Bind the turn to a task ID in `dcstore`.<br/>• `--json`: Emit the event stream as NDJSON. The first event is `session.start` and its `session_id` is the id printed on stderr.<br/>• `--approve-fd N`: With `--json` only. After each `approval.request`, read one JSON decision line from file descriptor N (3 or higher; 0, 1 and 2 are stdio). Absent, no approver is installed and a soft block is refused.<br/>• `--image PATH`: Attach an image to the user message. Repeatable, at most 4, each at most 8 MiB, sniffed as png, jpeg, gif or webp. A bad image exits 1 before a provider is contacted.<br/>• `--chat-only`: Offer the model no tools. The turn still runs. Absent, tools stay on, and `manvi run` does not infer the flag from the model.<br/>• `--max-steps N`: Cap maximum execution steps (default 500).<br/>• `--timeout D`: Bounded turn duration (e.g. `10m`).<br/>• `--quiet`: Suppress streaming prose.",
				},
			},
			Prepare: PrepareAlways,
		},
		{
			Name: "review",
			UsageLines: []string{
				"  manvi review --base SHA [--head SHA] [--json]  Run unified PR review agent over a commit range",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Pull Request Review",
					Syntax:      "`manvi review --base SHA [--head SHA] [--checkout PATH] [--json] [--allow-egress CLASS]`",
					Description: "Run the unified read-only Manvi PR review agent over a git commit range using isolated persona sessions, `dc-redact` egress scrubbing, `dcverify` diff+rigor+coverage gates, opt-in OS-contained affected tests and required checks, and optional `dcstore` lease + signed `dc.ReviewRecord` persistence. Strictly read-only on the reviewed checkout (never mutates `.devcouncil` or `.gitignore`). A non-loopback provider needs consent naming its endpoint class exactly: `--allow-egress aws_bedrock` or `--allow-egress anthropic_api` (or `MANVI_PR_REVIEW_ALLOW_EGRESS`), sent as `work.review.pr`'s `egress_consent`; a loopback provider needs none. Affected tests (`--affected-tests`) and required checks (`--required-check NAME=CMD`) run only when asked for, inside OS containment with network denied, and are reported `not_run` when containment is unavailable. With `--lappi-mode local-only` no hosted model is called and no consent is needed; if no local triage model answers either, the result's `review_kind` is `deterministic` and its recommendation is never `no_concerns_found`. `--refresh-devmap-index` builds a missing DevMap index or refreshes a stale one. `--verify-findings` (`verify_findings` on `work.review.pr`) makes one more model request after the reviewers, from the same ceiling, asking whether the diff, and the code around it that DevMap finds (the changed symbol, places that use it and the dependent code a claim names, up to 32 KB, including files the pull request does not touch), bears out up to 12 of their blocker and major findings; `cites` says which line contradicts a doubtful one; findings next to one the DevCouncil gate made are marked `corroborated` and not sent. It is advice: a `doubtful` finding gets confidence `low` and a note, and stays open at its severity with the verdict unchanged. If the budget or time left cannot carry it, or its answer is unusable, every finding stays as it was and `finding_verification` says why. How often it is right on Manvi's reviews has not been measured. `--prior-review FILE` (`prior_review` on `work.review.pr`) builds on the `--json` output of an earlier review of the same pull request: files it read in full that have not changed since are not read again, and its open findings are carried. It needs `MANVI_PR_REVIEW_SIGNING_KEY_FILE`, `dcredact`, `--repo` and `--pr`; when a prior review cannot be relied on, nothing is left to it and `review_chain` says why; that is a full review only when reviewers run. [What it checks and cannot see](PR_REVIEW_ACTION.md#reading-only-what-changed-since-the-last-review). The GitHub Action and its free modes are in [Pull Request Review in GitHub Actions](PR_REVIEW_ACTION.md). Exits `0` on `no_concerns_found`, `10` on `changes_required`, `11` on `needs_review` / unrun checks, and `1` on invocation or runtime error.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "reflect",
			UsageLines: []string{
				"  manvi reflect " + FormatFlagsSyntax(ReflectFlags, false),
				"                                    Turn one finished session into at most one lesson, filed under .devcouncil/artifacts/lessons/",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Session Reflection",
					Syntax:      "`manvi reflect " + FormatFlagsSyntax(ReflectFlags, true) + "`",
					Description: "Build an evidence packet from one session log (verify reports, prompt assembly and dropped sections, per-step usage, outcome counters; never message text or the checkpoint critic verdict) and run the read-only `reflector` role on it. The answer is read strictly: `<edits>` rows each attributed `helped`, `hurt`, `no observed effect` or `confounded`, then one `<experience>` (cue, lesson, evidence, confidence) or the line `NO_ENTRY`. An accepted lesson is stored as Markdown under `.devcouncil/artifacts/lessons/<library>/`; `NO_ENTRY` stores nothing; anything unreadable is refused, nothing is stored, the reason is printed and the status is 1. Lessons are never injected into a prompt: a person promotes them.",
				},
			},
			CLIFlags: ReflectFlags,
			Prepare:  PrepareAlways,
		},
		{
			Name: "map",
			UsageLines: []string{
				"  manvi map build                   Index the repository for navigation and the neighbour rule",
				"  manvi map rebuild                 Discard the index and rebuild it, when its analysis is in doubt",
				"  manvi map status                  Report index freshness, areas, and how permissive the rule is",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Code Graph Build",
					Syntax:      "`manvi map build`",
					Description: "Index repository symbols and AST relationships into `.devcouncil/graph/code_graph.json`.",
				},
				{
					Title:       "Code Graph Rebuild",
					Syntax:      "`manvi map rebuild`",
					Description: "Discard existing derived index and regenerate the code graph from scratch.",
				},
				{
					Title:       "Code Graph Status",
					Syntax:      "`manvi map status`",
					Description: "Report code graph freshness, indexed symbols, areas, and rule permissiveness.",
				},
			},
			Prepare:             PrepareSubcommands,
			PrepareSubcommands:  []string{"build", "rebuild"},
			ReadOnlySubcommands: []string{"status"},
		},
		{
			Name: "probe",
			UsageLines: []string{
				"  manvi probe PROVIDER " + FormatFlagsSyntax(ProbeFlags, false),
				"                                    Make one real request and check the live wire contract",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Wire Probe",
					Syntax:      "`manvi probe PROVIDER " + FormatFlagsSyntax(ProbeFlags, true) + "`",
					Description: "Dispatch a live test request with a real tool call to certify provider wire contracts, optionally overriding `--model` or reasoning `--effort`.",
				},
			},
			CLIFlags: ProbeFlags,
			Prepare:  PrepareNever,
		},
		{
			Name: "acp",
			UsageLines: []string{
				"  manvi acp [--stdio]               Serve Manvi over the Open Agent Client Protocol (ACP v1)",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "ACP Server",
					Syntax:      "`manvi acp " + FormatFlagsSyntax(ACPFlags, true) + "`",
					Description: "Serve Manvi over the Agent Client Protocol (ACP v1) as NDJSON JSON-RPC 2.0 on stdin/stdout: `initialize`, `session/new`, `session/prompt` with streamed `session/update` notifications (message and thought chunks, tool calls and their updates, and `notice` updates to a client that advertises the `session.notices` capability; without it, a degraded notice such as a retried stream arrives as a message chunk), `session/request_permission` (fail-closed: hard policy denials are never asked about) and `session/cancel`.",
				},
			},
			CLIFlags: ACPFlags,
			Prepare:  PrepareAlways,
		},
		{
			Name: "serve",
			UsageLines: []string{
				"  manvi serve [--posture P]         Serve the policy and local-LLM planes to a host over stdio",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Stdio / Socket Host Server",
					Syntax:      "`manvi serve " + FormatFlagsSyntax(ServeFlags, true) + "`",
					Description: "Expose policy evaluation, context preparation, completion parsing, and opt-in `work.*` workbench operations over NDJSON stdio or a detached Unix socket (`--listen` / `--attach`, optional `--idle-exit`, `--memguard-socket`, or deprecated `--legacy-workbench-crud`) for IDE extensions and host apps.",
				},
			},
			CLIFlags: ServeFlags,
			Prepare:  PrepareNever,
		},
		{
			Name: "logo",
			UsageLines: []string{
				"  manvi logo [--svg]                Print the mark, or emit it as SVG",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Mark",
					Syntax:      "`manvi logo [--svg]`",
					Description: "Draw the Fold M mark in the terminal from block characters, or print the published SVG.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "demo",
			UsageLines: []string{
				"  manvi demo <segments|tours|check|play|shoot|record|drive>",
				"                                    Show and record every part of the app over fictional data;",
				"                                    'drive' lets an agent do it step by step over NDJSON",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Demo Studio",
					Syntax:      "`manvi demo <segments\\|tours\\|check\\|play\\|shoot\\|record\\|drive>`",
					Description: "Control and record the TUI and the offline CLI for demos. The TUI is the real one, driven headlessly on a virtual clock against a fictional host, so it reads no session, credential or setting of yours and reaches no network. `segments` lists everything that can be shown, `record` writes an asciicast, a self-contained HTML player, SVG stills and text, and `drive` answers one step per line on stdin with a receipt and the screen. See [Demo Studio](DEMO_STUDIO.md).",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "logs",
			UsageLines: []string{
				"  manvi logs [--path] [--tail N] [--json]  Where 'manvi serve' keeps its durable, redacted, 7-day log; print it",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Durable Log",
					Syntax:      "`manvi logs [--path] [--tail N] [--json]`",
					Description: "Print where `manvi serve` keeps its redacted, 7-day log, list its files, and with `--tail N` print the last N lines. `--json` prints one object. Reads a directory only; never opens or creates a log. See [Logs](#logs).",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name: "sandbox",
			UsageLines: []string{
				"  manvi sandbox [FLAGS] -- CMD [ARGS...]  Run a command or MCP server inside Manvi's sandbox",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Sandbox Wrapper",
					Syntax:      "`manvi sandbox [--posture contained|container] [--profile workspace-write|read-only] [--writable-root PATH] [--egress deny_all|allowlist|open] [--allow-domain DOMAIN] [--runtime auto|docker|podman|...] [--image IMAGE] [--devcontainer] [--break-glass-devcontainer] -- CMD [ARGS...]`",
					Description: "Execute an arbitrary command or stdio MCP server inside Tier 1 OS containment (macOS Seatbelt / Linux bubblewrap + seccomp) or Tier 2 OCI/devcontainer isolation. Forwards stdin, stdout, stderr, and the child exit code transparently so external agent configs can wrap MCP servers directly. Fails closed on conflicting flags, missing runtimes, or monotonic containment violations. `--posture container` needs an explicit image (`--image` or a devcontainer's `image`) that is digest-pinned (`NAME@sha256:...`) or already present locally; no default image is pulled.",
				},
			},
			Prepare: PrepareNever,
		},
		{
			Name:    "version",
			Aliases: []string{"--version"},
			UsageLines: []string{
				"  manvi version, --version          Print which build this is: version, revision, toolchain",
				"  manvi version --json              The same as JSON, with the provider env no child inherits",
				"  manvi version --check [--prerelease]  Ask GitHub releases whether a newer release exists (only when you run it)",
			},
			DocRows: []CommandDocRow{
				{
					Title:       "Build Identity",
					Syntax:      "`manvi --version [--json]` (or `version`)",
					Description: "Print which build this is: version and where it came from, Git revision and tree state, commit time, toolchain, platform. `--json` prints the same as one object (`name`, `version`, `version_from`, `revision`, `tree_state`, `committed`, `module`, `go`, `platform`; an identity fact the binary does not record is omitted) plus `withholds_provider_credentials` (boolean) and `withheld_provider_env` (sorted array of variable names): the provider credentials no child of this build inherits. A host deciding whether to start `manvi` with a credential in its environment checks that every name it would inject is in `withheld_provider_env`; a build that omits the two keys predates the guarantee and does not withhold. See [Child processes](#child-processes).",
				},
				{
					Title:       "Update Check",
					Syntax:      "`manvi --version --check [--json] [--prerelease]` (or `version`)",
					Description: "Ask the GitHub releases of this project whether a newer release than this build exists, and print its version and release page. **Explicit only**: nothing runs it at startup or on a timer, and it is not an agent tool. It downloads and installs nothing, sends no credentials or identifiers (only `User-Agent: manvi/<version>`), and has a 10 s timeout and a 1 MiB response cap. Drafts are ignored; prereleases only with `--prerelease`. With `--json` the object gains `update_check` (`status`: `up_to_date`, `update_available`, `cannot_compare` or `check_failed`; `current`, `latest`, `url`, `source`, `skipped_tags`, `error`). Exit `0` means the comparison completed (up to date or update available; read the output). Exits `8` and `9` are listed under [Headless Exit Codes](#headless-exit-codes-manvi-run). The releases API source can be overridden via the update API environment variable (see [Environment Variables](#environment-variables)).",
				},
			},
			Prepare:     PrepareNever,
			PreDispatch: true,
		},
		{
			Name:    "help",
			Aliases: []string{"-h", "--help"},
			UsageLines: []string{
				"  manvi help, -h, --help            Show this help",
			},
			Prepare:     PrepareNever,
			PreDispatch: true,
		},
	}
})

// headlessExitCodes is the canonical table of exit codes for `manvi run` and
// `manvi --version --check`, pinned against statusFor in cmd/manvi/main.go.
var headlessExitCodes = []ExitCodeSpec{
	{
		Code:           0,
		Meaning:        "Success",
		Interpretation: "The turn finished on its own.",
	},
	{
		Code:           1,
		Meaning:        "Failure",
		Interpretation: "The run failed — an error, a policy rejection, or a tool failure.",
	},
	{
		Code:           2,
		Meaning:        "Step Ceiling Reached",
		Interpretation: "The step ceiling ended the turn before completion. Work is incomplete; CI should **not** commit partial changes.",
	},
	{
		Code:           3,
		Meaning:        "Output Cap Reached",
		Interpretation: "The output cap cut the final answer off mid-sentence. Read the answer before acting: one that was going somewhere wants a larger `llm.local.max_output_tokens`; one that was repeating itself was being held in check. Kept apart from `2` because the fix differs.",
	},
	{
		Code:           4,
		Meaning:        "No Answer",
		Interpretation: "The turn ended with no text and no tool call. Neither ceiling was reached, so raising one fixes nothing.",
	},
	{
		Code:           5,
		Meaning:        "Unfinished",
		Interpretation: "There is an answer, but the stream did not end on a stop reason meaning the work was done — a dropped connection, an unmapped status, or a refusal. stderr says which. Retrying helps the first and not the last.",
	},
	{
		Code:           10,
		Meaning:        "Verification Failed",
		Interpretation: "The turn changed files, and the end-of-turn check ran over them and found something that was still standing when the turn ended: the bounce limit was reached. A turn the step ceiling ended exits `2`, not `10`, though the ceiling runs the check one last time so the verdict in `verify.report` is about the final tree. The findings are in the `verify.report` event. The code needs fixing.",
	},
	{
		Code:           11,
		Meaning:        "Verification Did Not Run",
		Interpretation: "The turn changed files and the end-of-turn check could not be completed: no verifier binary, a turn that changed files through a command with no `MANVI_VERIFY_COMMAND` set, a verification command that timed out, or a turn that ended (provider error, cancellation) before the check ran. Nothing here is evidence the changes are sound. The `degraded` list on the `verify.report` event names what did not run.",
	},
	{
		Code:           8,
		Meaning:        "Update Check Failed",
		Interpretation: "Only `manvi --version --check`. The release lookup could not be answered: a network error, a timeout (10 s), a rate limit or refusal (403/429), an oversized or malformed response, an empty tag, or no eligible semantic-version release. Tags that are not semantic versions are skipped and counted (`skipped_tags` in JSON), not fatal. It is never reported as up to date; stderr says which.",
	},
	{
		Code:           9,
		Meaning:        "Cannot Compare",
		Interpretation: "Only `manvi --version --check`. This build has no semantic release version (an unstamped or dev build), so it cannot be compared with a release and is not claimed to be up to date.",
	},
}

// Commands returns a defensive copy of the canonical CLI command registry.
func Commands() []CommandSpec {
	out := make([]CommandSpec, len(commands()))
	copy(out, commands())
	return out
}

// LookupCommand finds the command spec matching name or any of its aliases.
func LookupCommand(name string) (CommandSpec, bool) {
	for _, c := range commands() {
		if c.Matches(name) {
			return c, true
		}
	}
	return CommandSpec{}, false
}

// HeadlessExitCodes returns a defensive copy of the canonical exit code table.
func HeadlessExitCodes() []ExitCodeSpec {
	out := make([]ExitCodeSpec, len(headlessExitCodes))
	copy(out, headlessExitCodes)
	return out
}

// PreparesRepository reports whether the invocation in args keeps state and
// needs the repository prepared before running, driven directly from the
// structured command registry.
func PreparesRepository(args []string, isLeadingTUIFlag func(string) bool, helpRequested func([]string) bool) bool {
	if len(args) == 0 {
		return true
	}
	if isLeadingTUIFlag != nil && isLeadingTUIFlag(args[0]) {
		return helpRequested == nil || !helpRequested(args)
	}
	if len(args) > 1 && helpRequested != nil && helpRequested(args[1:]) {
		return false
	}
	spec, ok := LookupCommand(args[0])
	if !ok {
		return false
	}
	switch spec.Prepare {
	case PrepareAlways:
		return true
	case PrepareWithArg:
		return len(args) > 1
	case PrepareSubcommands:
		return len(args) > 1 && slices.Contains(spec.PrepareSubcommands, args[1])
	default:
		return false
	}
}

// FormatUsage builds the complete `manvi --help` text from the structured
// command registry plus the surrounding header and footer prose.
func FormatUsage(header, footer string) string {
	var b strings.Builder
	b.WriteString(header)
	for _, c := range commands() {
		for _, line := range c.UsageLines {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	b.WriteString(footer)
	return b.String()
}

// FormatCommandUsage returns the usage lines for one command (by primary name
// or alias), or "" if the command is unknown.
func FormatCommandUsage(name string) string {
	spec, ok := LookupCommand(name)
	if !ok || len(spec.UsageLines) == 0 {
		return ""
	}
	var b strings.Builder
	for _, line := range spec.UsageLines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// FormatCommandArgs returns a concise argument-hint string for one command (by
// primary name or alias) derived from its structured CLI metadata, or "" when
// the command takes no arguments or is unknown.
func FormatCommandArgs(name string) string {
	spec, ok := LookupCommand(name)
	if !ok {
		return ""
	}
	return spec.ArgsHint()
}

// ArgsHint derives the command's argument syntax from DocRows (falling back to
// UsageLines when DocRows omits optional arguments) so TUI dropdown hints stay
// synchronized with the CLI documentation without duplicating flag strings.
func (c CommandSpec) ArgsHint() string {
	if forms := extractDocRowArgs(c.Name, c.DocRows); len(forms) > 0 {
		return strings.Join(forms, " | ")
	}
	if forms := extractUsageLineArgs(c.Name, c.UsageLines); len(forms) > 0 {
		return strings.Join(forms, " | ")
	}
	return ""
}

func extractDocRowArgs(cmdName string, rows []CommandDocRow) []string {
	prefix := "manvi " + cmdName
	var forms []string
	for _, row := range rows {
		rest := row.Syntax
		for {
			start := strings.IndexByte(rest, '`')
			if start < 0 {
				break
			}
			rest = rest[start+1:]
			end := strings.IndexByte(rest, '`')
			if end < 0 {
				break
			}
			span := rest[:end]
			rest = rest[end+1:]
			if !strings.HasPrefix(span, prefix) {
				continue
			}
			after := span[len(prefix):]
			if after != "" && after[0] != ' ' {
				continue
			}
			arg := strings.TrimSpace(strings.ReplaceAll(after, `\|`, "|"))
			if arg != "" && !slices.Contains(forms, arg) {
				forms = append(forms, arg)
			}
			break
		}
	}
	return forms
}

func extractUsageLineArgs(cmdName string, lines []string) []string {
	prefix := "manvi " + cmdName
	var forms []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		after := trimmed[len(prefix):]
		if after != "" && after[0] != ' ' {
			continue
		}
		// Usage lines separate the invocation syntax from the description
		// column with two or more spaces.
		if idx := strings.Index(after, "  "); idx >= 0 {
			after = after[:idx]
		}
		arg := strings.TrimSpace(after)
		if arg != "" && !slices.Contains(forms, arg) {
			forms = append(forms, arg)
		}
	}
	return forms
}
