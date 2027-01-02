// Command manvi is the entry point.
//
// It exists to make the pieces observable from a terminal rather than only
// from tests: what the gate decides and why, what the flag registry resolves
// and from where, who holds a lease, and what an override actually records.
// Everything it prints is the same code path the agent loop uses — there is no
// separate "demo" implementation, because a demo that diverges from the real
// path is a demo that lies.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
	"github.com/bharathvbcr/Manvi/manvi/bootstrap"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const usageHeader = `manvi — the DevCouncil execution harness

Usage:
`

const usageFooter = `
Commands that keep state — the face, run, acp, reflect, watch, tool, allow,
lease, and map build/rebuild — first prepare the repository they are standing
in: the state directory the harness writes into and, inside a git working tree,
the .gitignore rules that keep that directory out of a commit. It is
idempotent, it only ever adds, it never adds a rule that would ignore a tracked
file, and it reports on stderr what it changed. Every other command — help,
version, serve, doctor, gusset-check, flags, logo, logs, demo, providers, account,
tiers, agents, budget, use/global, local, pull, push, issues, probe, tools,
check, map status, an unknown command, a missing or unknown subcommand, or
'--help' after any command — leaves the working tree as it found it. 'manvi tui' also
brings the navigation index up to date, in the background, so the first frame
does not wait on a build whose cost scales with the repository. Set
MANVI_HARNESS_INIT_ENABLED=false to leave the working tree untouched by those
too.

Exit status:
  'manvi run' documents its own — see 'manvi run --help'. 'manvi check' reports
  the decision it made, because a pre-flight that exits 0 on a refusal is a
  pre-flight that passes everything it was added to catch:
  0  not blocked
  6  blocked by a rule a grant can clear — the 'manvi allow' line is printed
  7  blocked by a hard rule, which no grant clears by any authority
  1  the command itself failed

Exit status of 'manvi tool NAME [--json ARGS]' (the same two statuses on every
failure, so read the message on stderr and the tool's own text on stdout):
  0  the tool ran and answered; the answer is on stdout
  1  anything else: no NAME, an unknown tool, an argument other than one --json VALUE
     (a typo such as --jsno is refused, never run with {}), --json that is not valid JSON, not valid
     UTF-8, or not a JSON object, a tool
     that refused or failed (a policy refusal included; its text is on stdout), a
     tool surface that could not be built, or an answer that could not be written
  No status above 1 is returned. 'dev tool call' differs: 0 answered, 1 refused,
  2 malformed, 3 could not run here; 'manvi tool' has no separate status for
  a refusal, a malformed request or a tool that could not run.
  'waylode-mcp call' differs in arguments and exits. It takes TOOL key=value ...,
  --json OBJECT, --json - (stdin) or --json @file, and --write for a tool that is
  not read-only; 'manvi tool' takes only --json VALUE or --json=VALUE, with no
  key=value, no - or @file, and no --write (the policy gate governs writes).
  waylode-mcp exits 0 answered, 1 tool error, 2 bad command line,
  3 answer incomplete, 4 timed out; manvi tool has no 2, 3 or 4.

Options (any command):
  --yolo               Run in yolo posture: every gate off, hard rules included.
                       Credential paths, restricted paths, git safety and the
                       repository boundary are not enforced, and nothing is put
                       to you for approval. Writes can land anywhere this process
                       can write; every result says it was reached this way.

Environment:
  MANVI_STATE_DIR      harness state dir (default: .devcouncil) — the store,
                       the graph, and the grant ledger default to live here
  MANVI_STORE_BINARY   path to dcstore   (default: PATH, then crates/target)
  MANVI_STORE_DB       path to the store (default: <state dir>/state.sqlite)
  MANVI_VERIFY_BINARY  path to dcverify  (default: PATH, then crates/target)
  MANVI_MAP_BINARY     path to devmap    (default: PATH, then crates/target)
  MANVI_GRAPH          code graph path   (default: <state dir>/graph/code_graph.json)
  MANVI_LOG_DIR        absolute directory for the 'manvi serve' log (default: per-OS; see 'manvi logs')
  MANVI_FILE_LOG       0, false, off or no turns the 'manvi serve' file log off
  MANVI_LOG_LEVEL      debug, info (default), warn or error: the file log's threshold
  MANVI_COVERAGE       Go coverprofile or LCOV report for the diff-coverage gate
  MANVI_MODEL          model id for 'manvi tui' (see: manvi providers)
  MANVI_TUI_THEME      dark | light | terminal | plain
  ANTHROPIC_WORKSPACE_ID  workspace for an API key not scoped to one (wrkspc_...)
  ANTHROPIC_API_KEY_FALLBACK       key from a second organisation, used when the
                                   first is out of credit
  ANTHROPIC_WORKSPACE_ID_FALLBACK  workspace for that key, if it needs one
  MANVI_<FLAG>         any setting from 'manvi flags'

Settings resolve lowest-first: the catalogue default, then
.devcouncil/config.yaml, then MANVI_<FLAG>. The file is a flat mapping of
dotted names to scalars ('llm.local.model: qwen3.8:27b-mlx') and is the one
thing under .devcouncil/ meant to be committed; the environment still wins
over it for a single run. 'manvi flags' shows where each value came from.
`

var usage = sync.OnceValue(func() string { return clidocs.FormatUsage(usageHeader, usageFooter) })

// processExitFns holds teardown work registered by the surfaces that own
// child processes, drained when run() returns. A slice under a mutex rather
// than a hook field on each command: the composition root is the one place
// that cannot forget to call it.
var processExitMu sync.Mutex

var processExitFns []func()

func onProcessExit(fn func()) {
	processExitMu.Lock()
	processExitFns = append(processExitFns, fn)
	processExitMu.Unlock()
}

func drainProcessExits() {
	processExitMu.Lock()
	fns := processExitFns
	processExitFns = nil
	processExitMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// answerWriter is stdout with a memory of the first write that did not land.
//
// A command's answer on stdout is a record: `manvi flags`, `manvi tools`,
// `manvi lease list` and `manvi local --resolve` are all parsed by something,
// this repository's own verify.sh among them. Around a hundred and sixty
// writes produce those answers and none of them checked, so a full disk or a
// revoked handle truncated the answer and the command still exited 0 — a
// caller reading a short answer as the whole one. Checking here rather than at
// each of those writes is the same choice drainProcessExits makes a few lines
// up: the composition root is the one place that cannot forget.
//
// The error is still returned to the caller as well as remembered, so a writer
// that does check — the JSON sink, the terminal renderer, the --quiet answer —
// behaves exactly as it did.
type answerWriter struct {
	to  io.Writer
	err error
}

func (a *answerWriter) Write(p []byte) (int, error) {
	n, err := a.to.Write(p)
	if err != nil && a.err == nil {
		a.err = err
	}
	return n, err
}

// Underlying satisfies ui.Decorator, so colour and terminal detection ask the
// screen rather than this wrapper.
func (a *answerWriter) Underlying() io.Writer { return a.to }

// Err reports the first write that did not land, or nil.
func (a *answerWriter) Err() error { return a.err }

func main() {
	sandbox.RegisterLandlockLauncher()
	// `manvi account ...` is the anthropic-account launcher (package
	// anthropicaccount, the same code the standalone binary runs). It is
	// handled before ClaimFD so an inherited MANVI_CREDENTIAL_FD is stripped
	// and replaced by `exec --credential-fd` rather than claimed by the
	// launcher itself.
	if len(os.Args) > 1 && os.Args[1] == "account" {
		os.Exit(anthropicaccount.RunMain("manvi account", accountVersion(), os.Args[2:], os.Stdout, os.Stderr))
	}
	// Explicit, disabled-by-default opt-in for constrained containers that
	// cannot lock memory. Must run before ClaimFD so FD-delivered credentials
	// honor the flag or MANVI_ALLOW_UNLOCKED_CREDENTIALS=1.
	args, allowUnlocked := takeAllowUnlockedCredentials(os.Args[1:])
	if !credentials.ConfigureUnlockedCredentials(allowUnlocked, os.Stderr) {
		if _, hasFD := os.LookupEnv(credentials.CredentialFDEnv); hasFD {
			if _, err := credentials.PreflightLockedMemory(); err != nil {
				fmt.Fprintf(os.Stderr, "manvi: %v\n", err)
				os.Exit(1)
			}
		}
	}
	// First, before any resolver exists or any child can be started: take the
	// provider credentials a host handed over on a descriptor instead of in the
	// environment (credential fd v1). A failure exits here, fail closed.
	if err := credentials.ClaimFD(); err != nil {
		fmt.Fprintf(os.Stderr, "manvi: %v\n", err)
		os.Exit(1)
	}
	// When a per-VM ephemeral credential broker is configured on Unix, install
	// it (running the RLIMIT_MEMLOCK preflight check) and fail closed on error.
	brokerActive, err := credentials.InstallBrokerFallbackFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "manvi: %v\n", err)
		os.Exit(1)
	}
	// Here and not in run, which tests drive: only the real process may read
	// the Keychain.
	if !brokerActive {
		installKeychainFallback()
	}
	os.Exit(exitStatus(os.Stdout, os.Stderr, args))
}

// accountVersion is what `manvi account version` reports: this binary's
// release stamp, read the way the standalone anthropic-account reads its own.
func accountVersion() string { return anthropicaccount.VersionString(stampedVersion) }

// exitStatus runs one invocation and returns the status the process exits with.
//
// It is separate from main so that the composition can be driven by a test:
// the backstop under every command's answer, and the mapping from a finished
// run to an exit status, are the two things here that a caller depends on and
// neither was reachable while they lived inside main. What is left in main is
// one line with nothing in it to get wrong.
func exitStatus(stdout, notes io.Writer, args []string) int {
	if len(args) > 0 && args[0] == "account" {
		return anthropicaccount.RunMain("manvi account", accountVersion(), args[1:], stdout, notes)
	}
	// The one background mode keeps a durable log; every other command writes
	// to the terminal that started it and nothing else. See durablelog.go.
	if mode := backgroundMode(args); mode != "" {
		return loggedExitStatus(mode, stdout, notes, args, answerStatus)
	}
	return answerStatus(stdout, notes, args)
}

// answerStatus is exitStatus without the durable log: one invocation, its
// answer on stdout, its diagnostics on notes, and the status it exits with.
func answerStatus(stdout, notes io.Writer, args []string) int {
	answer := &answerWriter{to: stdout}
	err := run(answer, notes, args)

	if errors.Is(err, errUsage) {
		// A request for help is not a failure.
		_, _ = fmt.Fprint(answer, runUsage)
		err = nil
	}

	// `manvi sandbox` propagates the wrapped child's exact exit code without
	// adding a `manvi:` diagnostic line on stderr.
	var sbExit *sandboxExitError
	if errors.As(err, &sbExit) {
		if answer.Err() != nil {
			return statusFor(outputStatus(nil, notes, nil, answer.Err()), notes)
		}
		return sbExit.code
	}

	// The backstop under every command's answer, and placed after the last of
	// those writes — the usage text above is one of them. A command that knows
	// which of its own writes was lost reports that itself and this rung stays
	// quiet; outputStatus is idempotent for exactly that reason.
	//
	// No scrubber: this error comes from the operating system naming a file
	// handle, and the commands whose output can carry a credential scrub it
	// before it reaches any writer.
	return statusFor(outputStatus(err, notes, nil, answer.Err()), notes)
}

// statusFor maps a finished run to the process's exit status.
//
// It is the counterpart to outcomeStatus, which decides what a turn ended as;
// this decides what a caller is told about it. Split out because the mapping
// is a contract — a benchmark branches on these numbers and the CLI reference
// documents them — and while it lived inline in main nothing could execute it.
func statusFor(err error, notes io.Writer) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errOutputCap):
		// Its own status, for the same reason errTruncated has one: the turn
		// ran and the answer is incomplete. Separate from 2 so a caller can
		// act on it — this one is fixed by a larger output cap, not by more
		// steps. The message was already written where it belongs.
		return 3
	case errors.Is(err, errTruncated):
		// Distinct from a failure, and distinct from success. The turn ran and
		// did not finish, and a caller that cannot tell those three apart will
		// commit half-done work. The message was already written where it
		// belongs, so this only sets the status.
		return 2
	case errors.Is(err, errUnfinished):
		// The turn ran and produced an answer that did not end on a finished
		// stop reason — a dropped connection, an unmapped status, or a
		// refusal. It exited 0, which is what a completed turn exits, so a
		// benchmark recorded a fragment as a result. The notice naming which
		// of the three it was is already on stderr.
		return 5
	case errors.Is(err, errNoAnswer):
		// The turn ran, hit neither ceiling, and produced nothing. It used to
		// exit 0, which is the worst of the four: a benchmark or CI step reads
		// that as the work having been done. The message was already written
		// where it belongs.
		return 4
	case errors.Is(err, errVerifyFailed):
		// The turn's own verification found something and the turn ended with
		// it standing. Exited 0 until now, the status of a verified turn. The
		// findings are in the verify.report event and the notice on stderr.
		return 10
	case errors.Is(err, errVerifyNotRun):
		// The verification was owed and could not complete: no verifier, a
		// turn that changed files through a command with none configured, a
		// turn that ended before the check ran. Not 10, because the code was
		// not found wrong; it was not examined.
		return 11
	case errors.Is(err, errCheckBlocked):
		// `manvi check` refused a write, and said why on stdout. It exited 0,
		// which is what an allowed write exits, so `manvi check "$f" && commit`
		// treated every block as a pass. The decision and the `manvi allow`
		// line that clears it are already printed.
		return 6
	case errors.Is(err, errUpdateCheckFailed):
		// `version --check` could not find out. Its own status so a script
		// never reads "could not ask" as "nothing newer", which exit 0 means.
		_, _ = fmt.Fprintf(notes, "manvi: %v\n", err)
		return 8
	case errors.Is(err, errUpdateCannotCompare):
		// This build has no release version to compare; also not an answer.
		_, _ = fmt.Fprintf(notes, "manvi: %v\n", err)
		return 9
	case errors.Is(err, errCheckHardBlocked):
		// As 6, but no grant clears it. Separate so a caller does not retry
		// after issuing an override that was never going to apply.
		return 7
	case errors.Is(err, errLeaseConflict):
		// `manvi lease acquire` hit contention and already printed the holder
		// line on stdout. Exit non-zero so chained commands do not continue as
		// if acquisition succeeded, without writing a duplicate line to notes.
		return 1
	default:
		_, _ = fmt.Fprintf(notes, "manvi: %v\n", err)
		return 1
	}
}

// run dispatches one invocation.
//
// notes is where anything that is not the command's answer goes: what the
// startup scaffolding changed, and any step of it that could not run. It is
// separate from out for the reason callTool's is — 'manvi tool --json' output
// gets piped, and a line about .gitignore in the middle of it is a line some
// script has to learn to skip.
func run(out, notes io.Writer, args []string) error {
	// Before anything else: no file is opened and no child is started until a
	// --approve-fd descriptor is close-on-exec. See claimApproveFDFromArgv.
	if err := claimApproveFDFromArgv(args); err != nil {
		return err
	}

	// Every subprocess the process spawned is reaped on the way out, however
	// the run ends — success, error, or a ceiling exit. Registered by the
	// surfaces that own children; drained here because this is the one frame
	// every invocation returns through.
	defer drainProcessExits()

	// Pulled out before the subcommand is read, so --yolo may sit on either
	// side of it. It is stripped rather than passed through because each
	// command parses its own arguments and an unrecognised one is an error in
	// several of them.
	args, yolo := takeYolo(args)
	args, _ = takeAllowUnlockedCredentials(args)

	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		_, _ = fmt.Fprint(out, usage())
		return nil
	}
	if len(args) > 0 && args[0] == "help" {
		return runHelp(out, notes, yolo, args[1:])
	}

	// Alongside help, and for the same reason it is here rather than in the
	// switch below: which build this is cannot depend on the configuration
	// being loadable or the working tree being writable. A CI job asking a
	// half-configured harness which binary it just ran must still get an
	// answer.
	if len(args) > 0 && (args[0] == "--version" || args[0] == "version") {
		if handled, err := defaultHelp(out, args[0], args[1:]); handled || err != nil {
			return err
		}
		v, err := parseVersionArgs(args[1:])
		if err != nil {
			return err
		}
		return runVersion(out, v)
	}

	// Beside the version, and for the same reason: where the log is must be
	// answerable when the configuration is what failed. It reads a directory
	// and nothing else, so it also leaves the working tree alone.
	if len(args) > 0 && args[0] == "logs" {
		return logsCommand(out, args[1:])
	}

	// Internal isolated worker subprocess for local ManviSession runs. Handled
	// before flag loading and repository scaffolding so startup latency stays
	// bounded and the working tree is untouched. It is deliberately absent from
	// the usage text and clidocs (TestLocalWorkerStaysOutOfHelpAndClidocs).
	if len(args) > 0 && args[0] == localWorkerCommand {
		return runLocalWorker(context.Background(), os.Stdin, out) // CLI entry point originates the root context
	}
	// Internal per-run supervisor shim subprocess for socket-served managed runs.
	// Handled before flag loading and repository scaffolding so it never touches
	// the working tree and stays out of user-facing help/clidocs.
	if len(args) > 0 && args[0] == runShimCommand {
		return runSupervisorShim(context.Background(), args[1:], os.Stdin, out)
	}
	// Internal Linux Landlock + seccomp-bpf pre-exec launcher. Handled before
	// flag loading and repository scaffolding so it never touches the working
	// tree and stays out of user-facing help/clidocs.
	if len(args) > 0 && args[0] == sandbox.InternalSandboxExecSubcommand {
		return sandbox.RunLandlockExec(args[1:])
	}

	env := &dispatchEnv{
		ctx:      context.Background(), // CLI entry point originates the root context
		out:      out,
		notes:    notes,
		yolo:     yolo,
		fullArgs: args,
		lazyBoot: true,
	}

	if len(args) == 0 || isLeadingTUIFlag(args[0]) {
		return runTUIWithEnv(env, args)
	}

	return dispatchCommand(env, args)
}

func runHelp(out, notes io.Writer, yolo bool, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, _ = fmt.Fprint(out, usage())
		return nil
	}
	target := args[0]
	switch target {
	case "version", "--version":
		if handled, err := defaultHelp(out, target, []string{"--help"}); handled || err != nil {
			return err
		}
		_, err := fmt.Fprint(out, usage())
		return err
	case "logs":
		return logsCommand(out, []string{"--help"})
	case "tools":
		if lines := clidocs.FormatCommandUsage("tools"); lines != "" {
			_, err := fmt.Fprint(out, "usage:\n"+lines)
			return err
		}
		_, err := fmt.Fprint(out, usage())
		return err
	case "account":
		if code := anthropicaccount.RunMain("manvi account", accountVersion(), []string{"--help"}, out, notes); code != 0 {
			return fmt.Errorf("account help exited %d", code)
		}
		return nil
	default:
		helpArgs := []string{target, "--help"}
		env := &dispatchEnv{
			ctx:      context.Background(), // CLI entry point originates the root context
			out:      out,
			notes:    notes,
			yolo:     yolo,
			fullArgs: helpArgs,
			lazyBoot: true,
		}
		return dispatchCommand(env, helpArgs)
	}
}

// --- configuration ---

func storeClient(ctx context.Context) *store.Client {
	return storeClientFor(ctx, projectRoot())
}

func storeClientFor(ctx context.Context, root string) *store.Client {
	return store.New(toolBinaryFor(ctx, root, "MANVI_STORE_BINARY", "dcstore"), storeDBPathFor(root))
}

func resolveStoreClient(ctx context.Context) (*store.Client, error) {
	return resolveStoreClientFor(ctx, projectRoot())
}

func resolveStoreClientFor(ctx context.Context, root string) (*store.Client, error) {
	bin, err := resolveToolBinaryFor(ctx, root, "MANVI_STORE_BINARY", "dcstore")
	if err != nil {
		return nil, err
	}
	return store.New(bin, storeDBPathFor(root)), nil
}

// mapClient builds the repo-navigation client.
func mapClient(ctx context.Context, root string) *devmap.Client {
	return devmap.New(toolBinaryFor(ctx, root, "MANVI_MAP_BINARY", "devmap"), root)
}

func resolveMapClient(ctx context.Context, root string) (*devmap.Client, error) {
	bin, err := resolveToolBinaryFor(ctx, root, "MANVI_MAP_BINARY", "devmap")
	if err != nil {
		return nil, err
	}
	return devmap.New(bin, root), nil
}

// warmMapClient builds a repo-navigation client backed by a warm `devmap mcp`
// stdio session (`P0.3`), falling back transparently to CLI invocations when
// the binary does not speak MCP. Caller owns Close().
func warmMapClient(ctx context.Context, root string) *devmap.Client {
	c := mapClient(ctx, root)
	c.EnableWarmMCP()
	return c
}

// devmapDisabledByEnv reports whether the operator explicitly disabled devmap
// via MANVI_MAP_BINARY (e.g. "off", "false", "none", "disabled", or "0").
func devmapDisabledByEnv() bool {
	return hostprogram.Off(os.Getenv("MANVI_MAP_BINARY"))
}

// devmapBinaryAvailable reports whether bin resolves to an executable devmap
// binary on this host (either directly or on PATH).
func devmapBinaryAvailable(bin string) bool {
	bin = strings.TrimSpace(bin)
	if bin == "" || bin == unresolvedTool("devmap") {
		return false
	}
	if hostprogram.Off(bin) {
		return false
	}
	if filepath.Base(bin) == bin {
		_, err := exec.LookPath(bin)
		return err == nil
	}
	return isExecutableFile(bin)
}

// warmMapClientIfAvailable probes devmap availability once and returns a warm
// client only when devmap is installed and not explicitly disabled. When devmap
// is missing from PATH or disabled, it returns nil so the harness omits
// code-graph tool schemas and prompt instructions rather than paying prompt
// tokens for tools that always fail with executable-not-found.
func warmMapClientIfAvailable(ctx context.Context, root string) *devmap.Client {
	if devmapDisabledByEnv() {
		return nil
	}
	bin := toolBinaryFor(ctx, root, "MANVI_MAP_BINARY", "devmap")
	if !devmapBinaryAvailable(bin) {
		return nil
	}
	c := devmap.New(bin, root)
	c.EnableWarmMCP()
	return c
}

// grepClient builds the repository-search client.
func grepClient(ctx context.Context, root string) *dcgrep.Client {
	return dcgrep.New(toolBinaryFor(ctx, root, dcgrep.BinaryEnv, "dcgrep"), root)
}

func resolveGrepClient(ctx context.Context, root string) (*dcgrep.Client, error) {
	bin, err := resolveToolBinaryFor(ctx, root, dcgrep.BinaryEnv, "dcgrep")
	if err != nil {
		return nil, err
	}
	return dcgrep.New(bin, root), nil
}

// preparesRepository reports whether the command in args keeps state — opens
// the store, writes the grant ledger or the index, or drives a session that
// does — and so needs the repository prepared before it runs.
//
// Everything else is left exactly as it was found: help and the version, which
// return before this is asked; the flag table, the logo, the provider and tool
// listings, 'check' (it reads the ledger and the graph, and writes neither); an
// unknown command; and a subcommand that is missing or unknown. Scaffolding
// used to run for all of them, so an agent probing a checkout with 'manvi
// logo' or a typo appended ignore rules to a .gitignore that was not the
// harness's to edit.
//
// The default is to leave the tree alone. A command added later writes nothing
// until it is listed here, which fails toward a store that says it cannot open
// rather than toward a file nobody asked to have changed.
func preparesRepository(args []string) bool {
	return clidocs.PreparesRepository(args, isLeadingTUIFlag, helpRequested)
}

// scaffold prepares the repository this invocation is standing in.
//
// The artifact paths are handed over so their parents are created too: an
// operator who pointed MANVI_STORE_DB or MANVI_GRAPH outside the state
// directory should not meet that decision as a failure from sqlite about a
// directory the harness could have made.
func scaffold(reg *flags.Registry) (bootstrap.Report, error) {
	on, _, err := reg.Bool(flags.HarnessInitEnabled)
	if err != nil {
		return bootstrap.Report{}, err
	}
	if !on {
		return bootstrap.Report{}, nil
	}
	root := projectRoot()
	return bootstrap.Ensure(root, bootstrap.Options{
		StateDir:      stateDir(),
		ArtifactPaths: []string{storeDBPath(), graphArtifactPath(), repoMapArtifactPath(), grantLedgerPath()},
		Gitignore:     true,
	}), nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// --- arg helpers ---

// parseInterleavedFlags parses CLI flags declared in specs from args in a
// single pass, supporting both "--flag value" and "--flag=value" before or
// after positional arguments. Flag scanning stops at the first "--" terminator,
// after which all remaining tokens are returned as literal positional
// arguments. Any token before "--" starting with "-" that is not a declared
// flag, or any declared value-taking flag missing its value (at the end of
// args or directly before "--"), returns an error. The caller's args slice is
// never mutated.
func parseInterleavedFlags(args []string, specs []clidocs.CLIFlagSpec) (map[string]string, []string, error) {
	byFlag := make(map[string]clidocs.CLIFlagSpec, len(specs))
	for _, spec := range specs {
		byFlag[spec.Flag()] = spec
		for i := range spec.Aliases {
			byFlag[spec.AliasFlag(i)] = spec
		}
	}

	values := make(map[string]string)
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flagName, eqVal, hasEq := strings.Cut(a, "=")
			spec, ok := byFlag[flagName]
			if !ok {
				return nil, nil, fmt.Errorf("unknown flag %q", flagName)
			}
			if spec.Value == "" {
				if hasEq {
					values[spec.Name] = eqVal
				} else {
					values[spec.Name] = "true"
				}
				continue
			}
			if hasEq {
				values[spec.Name] = eqVal
				continue
			}
			if i+1 >= len(args) || args[i+1] == "--" {
				return nil, nil, fmt.Errorf("flag %s requires a value", flagName)
			}
			values[spec.Name] = args[i+1]
			i++
			continue
		}
		positional = append(positional, a)
	}
	return values, positional, nil
}

// takeFlagValue extracts the value of a CLI flag (--name value or --name=value)
// and returns it alongside a fresh slice with all matching flags before "--"
// removed. Scanning stops at "--" so positional arguments starting with "-"
// (including flag names) are preserved.
func takeFlagValue(args []string, name string) (string, []string) {
	kept := make([]string, 0, len(args))
	var val string
	prefix := name + "="
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			kept = append(kept, args[i:]...)
			break
		}
		if a == name {
			if i+1 < len(args) {
				val = args[i+1]
				i++
			}
			continue
		}
		if v, ok := strings.CutPrefix(a, prefix); ok {
			val = v
			continue
		}
		kept = append(kept, a)
	}
	return val, kept
}

// stripFlagTerminator removes the first "--" option terminator from args once
// flag extraction has finished, leaving any subsequent arguments intact so
// paths or tokens starting with "-" work as positional arguments.
func stripFlagTerminator(args []string) []string {
	for i, a := range args {
		if a == "--" {
			kept := make([]string, 0, len(args)-1)
			kept = append(kept, args[:i]...)
			kept = append(kept, args[i+1:]...)
			return kept
		}
	}
	return args
}

// isLeadingTUIFlag reports whether the first argument is a TUI launch flag
// (for example `manvi --prompt "..."` or `manvi --resume <id>`), so bare
// invocations from Waylode terminals dispatch into the interactive TUI.
func isLeadingTUIFlag(arg string) bool {
	for _, spec := range clidocs.TUIFlags {
		flag := spec.Flag()
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
		for i := range spec.Aliases {
			alias := spec.AliasFlag(i)
			if arg == alias || strings.HasPrefix(arg, alias+"=") {
				return true
			}
		}
	}
	return false
}

// takeYolo removes every --yolo before "--" from args and reports whether one
// was there.
func takeYolo(args []string) ([]string, bool) {
	return takeGlobalBoolFlag(args, "--yolo")
}

// takeAllowUnlockedCredentials removes every --allow-unlocked-credentials
// before "--" from args and reports whether one was there.
func takeAllowUnlockedCredentials(args []string) ([]string, bool) {
	return takeGlobalBoolFlag(args, "--allow-unlocked-credentials")
}

// helpRequested reports whether args ask for help: '-h' or '--help' anywhere
// before '--', which ends the options so that a file named --help can still be
// named after it.
func helpRequested(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "--help":
			return true
		}
	}
	return false
}
