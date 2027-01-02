package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/internal/prreview"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

var serveUsage = `manvi serve — expose the harness's planes to a host process over stdio

Usage:
  manvi serve [--posture host|devcouncil] [--workbench-db /absolute/profile.sqlite]
  manvi serve --listen /absolute/dir/serve.sock [--idle-exit 5m] [--posture ...] [--workbench-db ...]
  manvi serve --listen /absolute/dir/serve.sock --schedules
  manvi serve --attach /absolute/dir/serve.sock

Options:
` + clidocs.FormatOptionLines(clidocs.ServeFlags, 48) + `  -h, --help, help                                Show this help

Speaks NDJSON on stdin/stdout: one JSON request object per line in, one
response object per line out, correlated by the caller's "id". Diagnostics go
to stderr, so stdout carries nothing but protocol.

This is how a host that is not written in Go — an editor, an IDE, a desktop
app — uses the local-LLM, policy, and deep code-intelligence planes without a
cgo boundary or a second implementation of any of them.

Postures:
  host        Hard rules enforced; a denial that only says "no task authorises
              this" is demoted to an allow that records why. For a host with no
              DevCouncil task model. This is the default, because a process
              being driven over stdio by another program is embedded.
  devcouncil  The harness's own posture: a task is required and its absence is
              a denial.

'manvi serve' leaves its working directory untouched — it does not create a
state directory or modify .gitignore in the directory it is spawned in. Hosts
that may spawn older manvi binaries can still set MANVI_HARNESS_INIT_ENABLED=false
as defense in depth.

--workbench-db explicitly enables Go-owned work.* enhancement, scan, verify,
and managed-run operations against a profile database. Its parent directory
must already exist. Use a separate profile file from repository execution/lease
databases. No worker is started until the host sends its first work.* request.
work.enhancements.generate starts the explicitly selected provider/model
asynchronously after a durable claim; board reads and cancellation remain
responsive.

--legacy-workbench-crud (DEPRECATED, scheduled for removal) temporarily
restores the frozen 58 work.<crud> passthrough operations when --workbench-db
is set. Board CRUD should use the dcstore CLI or in-process dc-store instead.

Closing stdin shuts the server and its store processes down cleanly.

--listen serves the same protocol on a unix socket instead of stdio, so the
server (and the managed runs it hosts) can outlive the program that started it
and a later program can reconnect and adopt them. stdin and stdout are not used;
start it detached. The socket's directory is created 0700 if absent and must be
owned by you and closed to everyone else; the socket is 0600; a symbolic link in
either place is refused; a connection from another uid is closed. One client
controls the server at a time: a second connection is answered E_CONTROLLER_BUSY
(except serve.status, and serve.takeover to replace the first), and the slot is
free again when the first disconnects. Managed runs keep running while no client
is connected. serve.status reports the server's owner id and its live runs;
serve.stop_all ends them. The server exits on SIGINT/SIGTERM, or after
--idle-exit (default 5m, at most 24h) with no client and no live managed run.
SIGHUP and SIGPIPE do not end it, so a closed terminal or a closed stderr pipe
leaves it running.

--schedules lets a --listen server run scheduled session wake-ups, with nobody
watching. Without it session.schedule.* and session.approvals.* are refused,
serve.status lists no schedules, and a saved schedule is neither run nor changed
and does not hold the server up. The terminal interface passes it when it starts
its own server. It needs --listen and is refused when --posture host is also
given.

--allow-verification-exec explicitly opts in to executing sandboxed affected
tests and configured required repository checks during work.review.pr (including
auto-fix verification). Off by default so untrusted pull-request code is never
executed unless the operator opts in.
`

type serveOptions struct {
	posture               serve.Posture
	hostPostureNamed      bool
	schedules             bool
	allowVerificationExec bool
	workbenchDB           string
	legacyWorkbenchCRUD   bool
	moduleDeclPaths       []string
	approvalPubKeys       []ed25519.PublicKey
	approvalNonceLedger   string
	memguardSocket        string
	listenPath            string
	attachPath            string
	idleExit              time.Duration
	hostResourceCfg       serve.HostResourceConfig
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		posture:  serve.PostureHost,
		idleExit: defaultServeIdleExit,
	}
}

func serveFlagSpecs() []strictFlagSpec {
	specs := make([]strictFlagSpec, 0, len(clidocs.ServeFlags)+1)
	specs = append(specs, strictFlagSpec{name: "--help", aliases: []string{"-h"}})
	for _, fl := range clidocs.ServeFlags {
		flag := fl.Flag()
		aliases := make([]string, len(fl.Aliases))
		for i := range fl.Aliases {
			aliases[i] = fl.AliasFlag(i)
		}
		specs = append(specs, strictFlagSpec{
			name:       flag,
			aliases:    aliases,
			takesValue: fl.Value != "",
			repeatable: flag == clidocs.ServeFlagModule.Flag() || flag == clidocs.ServeFlagApprovalPublicKey.Flag(),
		})
	}
	return specs
}

func parseServeArgs(args []string, defaults serveOptions) (serveOptions, bool, error) {
	parsed, err := parseStrictSpecArgs("serve", args, serveFlagSpecs())
	if err != nil {
		return serveOptions{}, false, err
	}
	if parsed.bools["--help"] || slices.Contains(parsed.positional, "help") {
		return serveOptions{}, true, nil
	}
	opts, err := applyParsedServeArgs(parsed, defaults)
	if err != nil {
		return serveOptions{}, false, err
	}
	return opts, false, nil
}

func applyParsedServeArgs(parsed parsedArgs, defaults serveOptions) (serveOptions, error) {
	opts := defaults
	if opts.posture == "" {
		opts.posture = serve.PostureHost
	}
	if opts.idleExit == 0 {
		opts.idleExit = defaultServeIdleExit
	}

	// Socket flags: validate duplicates, paths, mutual exclusion, and --attach compatibility.
	if parsed.counts[clidocs.ServeFlagListen.Flag()] > 1 {
		return serveOptions{}, fmt.Errorf("--listen must be supplied only once")
	}
	if raw, ok := parsed.values[clidocs.ServeFlagListen.Flag()]; ok {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return serveOptions{}, fmt.Errorf("--listen needs an absolute socket path")
		}
		opts.listenPath = filepath.Clean(raw)
	}
	if parsed.counts[clidocs.ServeFlagAttach.Flag()] > 1 {
		return serveOptions{}, fmt.Errorf("--attach must be supplied only once")
	}
	if raw, ok := parsed.values[clidocs.ServeFlagAttach.Flag()]; ok {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return serveOptions{}, fmt.Errorf("--attach needs an absolute socket path")
		}
		opts.attachPath = filepath.Clean(raw)
	}
	if parsed.counts[clidocs.ServeFlagIdleExit.Flag()] > 1 {
		return serveOptions{}, fmt.Errorf("--idle-exit must be supplied only once")
	}
	idleSet := false
	if raw, ok := parsed.values[clidocs.ServeFlagIdleExit.Flag()]; ok {
		d, parseErr := time.ParseDuration(raw)
		if parseErr != nil || d <= 0 || d > serve.MaxIdleExit {
			return serveOptions{}, fmt.Errorf("--idle-exit needs a duration between 1ns and %s such as 90s or 5m, not %q", serve.MaxIdleExit, raw)
		}
		opts.idleExit, idleSet = d, true
	}
	if opts.listenPath != "" && opts.attachPath != "" {
		return serveOptions{}, fmt.Errorf("--listen and --attach cannot be used together")
	}
	if idleSet && opts.listenPath == "" {
		return serveOptions{}, fmt.Errorf("--idle-exit applies to --listen: a stdio server ends when its host closes stdin")
	}
	if opts.attachPath != "" {
		for _, fl := range clidocs.ServeFlags {
			name := fl.Flag()
			if name == clidocs.ServeFlagAttach.Flag() {
				continue
			}
			if parsed.counts[name] > 0 {
				return serveOptions{}, fmt.Errorf("--attach cannot be combined with %q", name)
			}
		}
		if len(parsed.positional) > 0 {
			return serveOptions{}, fmt.Errorf("--attach cannot be combined with %q", parsed.positional[0])
		}
		return opts, nil
	}

	if len(parsed.positional) > 0 {
		return serveOptions{}, unexpectedArgError("serve", parsed.positional[0])
	}

	if raw, ok := parsed.values[clidocs.ServeFlagPosture.Flag()]; ok {
		switch strings.ToLower(raw) {
		case string(serve.PostureHost):
			opts.posture = serve.PostureHost
			opts.hostPostureNamed = true
		case string(serve.PostureDevCouncil):
			opts.posture = serve.PostureDevCouncil
		default:
			return serveOptions{}, fmt.Errorf("unknown posture %q (want host or devcouncil)", raw)
		}
	}
	if parsed.bools[clidocs.ServeFlagSchedules.Flag()] {
		opts.schedules = true
	}
	if parsed.bools[clidocs.ServeFlagAllowVerificationExec.Flag()] {
		opts.allowVerificationExec = true
	}
	if parsed.counts[clidocs.ServeFlagWorkbenchDB.Flag()] > 1 {
		return serveOptions{}, fmt.Errorf("--workbench-db must be supplied only once")
	}
	if raw, ok := parsed.values[clidocs.ServeFlagWorkbenchDB.Flag()]; ok {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return serveOptions{}, fmt.Errorf("--workbench-db needs an absolute profile database path")
		}
		opts.workbenchDB = filepath.Clean(raw)
	}
	if parsed.bools[clidocs.ServeFlagLegacyWorkbenchCRUD.Flag()] {
		opts.legacyWorkbenchCRUD = true
	}
	if raw, ok := parsed.values[clidocs.ServeFlagMemguardSocket.Flag()]; ok {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return serveOptions{}, fmt.Errorf("--memguard-socket needs an absolute unix socket path")
		}
		opts.memguardSocket = filepath.Clean(raw)
	}
	for _, raw := range parsed.multiValues[clidocs.ServeFlagModule.Flag()] {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return serveOptions{}, fmt.Errorf("--module needs an absolute external module declaration path")
		}
		opts.moduleDeclPaths = append(opts.moduleDeclPaths, filepath.Clean(raw))
	}
	for _, raw := range parsed.multiValues[clidocs.ServeFlagApprovalPublicKey.Flag()] {
		pub, err := parseApprovalPublicKey(raw)
		if err != nil {
			return serveOptions{}, fmt.Errorf("--approval-public-key: %w", err)
		}
		opts.approvalPubKeys = append(opts.approvalPubKeys, pub)
	}
	if raw, ok := parsed.values[clidocs.ServeFlagApprovalNonceLedger.Flag()]; ok {
		if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
			return serveOptions{}, fmt.Errorf("--approval-nonce-ledger needs an absolute file path")
		}
		opts.approvalNonceLedger = filepath.Clean(raw)
	}
	for _, fl := range clidocs.ServeHostResourceFlags {
		if raw, ok := parsed.values[fl.Flag()]; ok {
			if _, err := applyHostResourceValue(fl.Flag(), raw, &opts.hostResourceCfg); err != nil {
				return serveOptions{}, err
			}
		}
	}

	if opts.schedules && opts.listenPath == "" {
		return serveOptions{}, fmt.Errorf("--schedules applies to --listen: a stdio server runs no scheduled sessions")
	}
	if opts.schedules && opts.hostPostureNamed {
		return serveOptions{}, fmt.Errorf("--schedules cannot be used with --posture host: a hosted Manvi does not run scheduled sessions")
	}
	if err := serve.ValidateHostResourceConfig(opts.hostResourceCfg); err != nil {
		return serveOptions{}, err
	}
	return opts, nil
}

// serveCommand runs the stdio server until stdin closes or the process is
// signalled.
func serveCommand(out io.Writer, reg *flags.Registry, args []string) error {
	return serveCommandNotes(out, os.Stderr, reg, args)
}

// serveCommandNotes is serveCommand with the diagnostic stream named. notes is
// where every line this server says about itself goes: it is stderr, wrapped by
// exitStatus so the same lines also reach the durable log. It is never stdout,
// which carries nothing but protocol.
func serveCommandNotes(out, notes io.Writer, reg *flags.Registry, args []string) error {
	return serveCommandRun(out, notes, func() (*flags.Registry, error) { return reg, nil }, args)
}

func serveCommandRun(out, notes io.Writer, loadReg func() (*flags.Registry, error), args []string) error {
	parsed, parseErr := parseStrictSpecArgs("serve", args, serveFlagSpecs())
	if parseErr == nil && (parsed.bools["--help"] || slices.Contains(parsed.positional, "help")) {
		_, _ = fmt.Fprint(out, serveUsage)
		return nil
	}

	defaults := defaultServeOptions()
	if rawModules := strings.TrimSpace(os.Getenv("MANVI_SERVE_MODULES")); rawModules != "" {
		for _, p := range filepath.SplitList(rawModules) {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if !filepath.IsAbs(p) || strings.ContainsRune(p, '\x00') {
				return fmt.Errorf("MANVI_SERVE_MODULES needs absolute module declaration paths")
			}
			defaults.moduleDeclPaths = append(defaults.moduleDeclPaths, filepath.Clean(p))
		}
	}
	memguardSocket := strings.TrimSpace(os.Getenv("MANVI_MEMGUARD_SOCKET"))
	if memguardSocket != "" {
		// The variable gets the same check as --memguard-socket: a relative
		// path would dial whatever socket sits under the working directory.
		if !filepath.IsAbs(memguardSocket) || strings.ContainsRune(memguardSocket, '\x00') {
			return fmt.Errorf("MANVI_MEMGUARD_SOCKET needs an absolute unix socket path")
		}
		defaults.memguardSocket = filepath.Clean(memguardSocket)
	}
	hostResourceCfg, err := parseHostResourceEnv()
	if err != nil {
		return err
	}
	defaults.hostResourceCfg = hostResourceCfg

	if parseErr != nil {
		return parseErr
	}
	opts, err := applyParsedServeArgs(parsed, defaults)
	if err != nil {
		return err
	}
	if opts.attachPath != "" {
		if _, err := loadReg(); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) //nolint:gocritic // CLI attach entry point originates the signal-bound root context
		defer stop()
		return attachToSocket(ctx, notes, opts.attachPath, os.Stdin, out)
	}

	posture := opts.posture
	schedules := opts.schedules
	allowVerificationExec := opts.allowVerificationExec
	workbenchDB := opts.workbenchDB
	legacyWorkbenchCRUD := opts.legacyWorkbenchCRUD
	moduleDeclPaths := opts.moduleDeclPaths
	approvalPubKeys := opts.approvalPubKeys
	approvalNonceLedger := opts.approvalNonceLedger
	memguardSocket = opts.memguardSocket
	listenPath := opts.listenPath
	idleExit := opts.idleExit
	hostResourceCfg = opts.hostResourceCfg

	reg, err := loadReg()
	if err != nil {
		return err
	}

	// Read through the same accessor the gate uses, so `manvi serve` and
	// `manvi check` cannot disagree about what is enforced — including under
	// the yolo posture, which EffectiveHardRules folds in.
	hardRules, hardOrigin, err := flags.EffectiveHardRules(reg)
	if err != nil {
		return err
	}
	neighbors, _, err := reg.Bool(flags.PolicyNeighborScope)
	if err != nil {
		return err
	}

	sameDir, _, err := reg.Bool(flags.PolicyScopeSameDir)
	if err != nil {
		return err
	}
	harnessPosture, _, _ := reg.String(flags.HarnessPosture)
	weakened := weakenedNames(reg)

	// Announced on stderr, never stdout. A gate that was turned off must not be
	// silent about it, and a host reading protocol on stdout must not have to
	// skip a banner to find its first response.
	if !hardRules {
		_, _ = fmt.Fprintf(notes,
			"manvi serve: WEAKENED — hard rules are off (%s). Credential paths, restricted "+
				"paths, the repository boundary and git safety are not enforced.\n", hardOrigin)
	}
	if legacyWorkbenchCRUD {
		_, _ = fmt.Fprintf(notes,
			"manvi serve: DEPRECATED — --legacy-workbench-crud exposes the frozen work.<crud> "+
				"passthrough operations and is scheduled for removal; migrate to the dcstore CLI "+
				"or in-process dc-store.\n")
	}
	if allowVerificationExec {
		_, _ = fmt.Fprintf(notes,
			"manvi serve: --allow-verification-exec enabled; work.review.pr may execute "+
				"sandboxed affected tests and required repository checks.\n")
	}

	// SIGINT and SIGTERM end the server as cleanly as a closed stdin. Without
	// this a host that kills the sidecar leaves a half-written line on the
	// wire, which the host then reports as a protocol error against itself.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) //nolint:gocritic // CLI serve entry point originates the signal-bound root context
	defer stop()

	// Opened before anything that would have to be stopped again when a module
	// is refused.
	external, closeExternal, err := openExternalModules(ctx, notes, moduleDeclPaths)
	if err != nil {
		return err
	}
	defer func() { _ = closeExternal() }()

	var hostRPC *serve.HostRPC
	var creditAuthProvider func() serve.RelayCreditAuthorizer
	if posture == serve.PostureHost {
		hostRPC = serve.NewHostRPC(hostBudgetRPCEnvEnabled())
		hostAuth := budget.NewHostAuthorizer(func(callCtx context.Context, op string, params any, result any) error {
			err := hostRPC.Call(callCtx, op, params, result)
			if err == nil {
				return nil
			}
			var se *serve.Error
			if errors.As(err, &se) {
				return &budget.HostRPCError{Code: se.Code, Message: se.Message}
			}
			return err
		}, 0)
		defer setHostBudgetAuthorizer(func() budget.Authorizer {
			if hostRPC.BudgetAuthorityEnabled() {
				return hostAuth
			}
			return nil
		})()
		hostCreditAuth := serve.NewHostRelayCreditAuthorizer(hostRPC, 0)
		creditAuthProvider = func() serve.RelayCreditAuthorizer {
			if hostRPC.BudgetAuthorityEnabled() {
				return hostCreditAuth
			}
			return nil
		}
	}

	// Every devmap client is built for a root the request named and the server
	// validated, never for this process's working directory: Waylode launches
	// the sidecar in a scratch directory. WarmDevmapPool reuses one bounded
	// `devmap mcp` stdio session per canonical root (`P0.3`).
	mapProgram := component("MANVI_MAP_BINARY", "devmap")
	devmapPool := serve.NewWarmDevmapPoolComponent(mapProgram)
	defer func() { _ = devmapPool.Close() }()
	forRoot := func(ctx context.Context, root string) serve.DevmapClient { return devmapPool.ForRoot(ctx, root) }
	resolver := serveHarnessResolver(reg)
	prReviewScrubber := newArmedScrubber(nil)
	redactBin := toolBinary("MANVI_REDACT_BINARY", dcredact.ComponentID)
	if os.Getenv("MANVI_REDACT_BINARY") == "" && !isExecutableFile(redactBin) {
		redactBin = ""
	}
	// The critic and automatic suggestions judge the program themselves: who
	// chose it, and whether a found one is inside the repository at hand.
	egressProgram := component("MANVI_REDACT_BINARY", dcredact.ComponentID)
	if !egressProgram.Chosen && !isExecutableFile(egressProgram.Path) {
		egressProgram.Path = ""
	}
	requireRedactBinary, allowBuiltinRedaction := prReviewRedactionConfig(
		os.Getenv("MANVI_PR_REVIEW_PROVIDER"),
		os.Getenv("MANVI_LLM_PROVIDER_DEFAULT"),
		os.Getenv("MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION"),
	)
	if allowBuiltinRedaction {
		_, _ = fmt.Fprintf(notes,
			"manvi serve: WEAKENED — MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION is set; "+
				"work.review.pr may fall back to the narrower built-in scrubber when dcredact is unavailable.\n")
	}
	prReviewKeyID, prReviewPrivKey, err := loadPRReviewSigningKeyFromEnv()
	if err != nil {
		return err
	}
	build := currentBuild()
	verifierProgram := component("MANVI_VERIFY_BINARY", "dcverify")
	grepProgram := component("MANVI_GREP_BINARY", "dcgrep")
	prReviewMod, prReviewCleanup, err := prreview.NewModule(prreview.ModuleConfig{
		NewProvider:           prReviewProviderFactory(reg, prReviewScrubber),
		Devmap:                forRoot,
		VerifierBinary:        verifierProgram.Path,
		VerifierChosen:        verifierProgram.Chosen,
		VerifierRejected:      verifierProgram.Rejected,
		VerifierRefused:       verifierProgram.Refused,
		RedactBinary:          redactBin,
		RequireRedactBinary:   requireRedactBinary,
		AllowBuiltinRedaction: allowBuiltinRedaction,
		GrepBinary:            grepProgram.Path,
		GrepChosen:            grepProgram.Chosen,
		GrepRefused:           grepProgram.Refused,
		AllowVerificationExec: allowVerificationExec,
		Scrubber:              prReviewScrubber,
		ArmScrubber:           armScrubber,
		NewSessionLog:         newSessionLog,
		SessionStore:          session.NewStore(reviewSessionsDir()),
		SigningKeyID:          prReviewKeyID,
		SigningKey:            prReviewPrivKey,
		BuildVersion:          build.Version,
		BuildCommit:           build.Revision,
	})
	if err != nil {
		return err
	}
	defer prReviewCleanup()
	modules := []serve.Module{
		serve.HarnessModule{Resolver: resolver},
		prReviewMod,
	}
	var client *store.Client
	var runner *serve.EnhancementRunner
	var managed *serve.ManagedRunner
	var scan *serve.ScanRunner
	var verify *serve.VerifyRunner
	var memguardClient *serve.MemguardClient
	// The native manvi session runs as this binary re-executed in an isolated
	// worker process. Which binary that is gets resolved once, here, from the
	// running executable: never from PATH, and never per run.
	selfProgram := managedWorkerProgram()
	managedFactory := func(ctx context.Context, options codingagent.Options) (serve.ManagedSession, error) {
		// Routed on the stored run's provider. Returning a typed-nil
		// session on error would let the runner dereference it, so each
		// branch returns an untyped nil explicitly.
		switch options.Provider {
		case "codex":
			options.Program = toolBinary("MANVI_CODEX_BINARY", "codex")
			if err := attachManagedServers(ctx, &options); err != nil {
				return nil, err
			}
			session, err := codingagent.StartCodex(ctx, options)
			if err != nil {
				return nil, err
			}
			return session, nil
		case "claude":
			options.Program = managedAgentBinary("MANVI_CLAUDE_BINARY", "claude")
			if err := attachManagedServers(ctx, &options); err != nil {
				return nil, err
			}
			// Started without this process's provider keys, budget or no
			// budget: it runs on the CLI's own login. See childenv.
			session, err := codingagent.StartClaude(ctx, options)
			if err != nil {
				return nil, err
			}
			return session, nil
		case "agy":
			options.Program = managedAgentBinary("MANVI_AGY_BINARY", "agy")
			if err := attachManagedServers(ctx, &options); err != nil {
				return nil, err
			}
			session, err := codingagent.StartAgy(ctx, options)
			if err != nil {
				return nil, err
			}
			return session, nil
		case "manvi":
			options.Program = selfProgram
			session, err := codingagent.StartManvi(ctx, options)
			if err != nil {
				return nil, err
			}
			return session, nil
		default:
			return nil, fmt.Errorf("no managed adapter for provider %q", options.Provider)
		}
	}
	if workbenchDB != "" {
		// One store serves every repository, so each request's is judged.
		storeProgram := component("MANVI_STORE_BINARY", "dcstore")
		ctx = hostprogram.WithHost(ctx, storeProgram)
		client = store.New(storeProgram.Path, workbenchDB)
		defer client.Close()
		prReviewMod.Deps.Store = client
		scrubber := newArmedScrubber(nil)
		runner, err = serve.NewEnhancementRunner(client, func(ctx context.Context, name, model string) (llm.Provider, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// The check manvi run and the TUI make before any request, made here
			// for the tier this op uses and when the op needs it rather than
			// when serve starts: a main tier the catalogue does not hold
			// names itself instead of reaching the provider as a refused
			// request, the host still starts, and no other tier is its concern.
			if name == anthropic.Name {
				if err := checkMainTierFor(reg, name, model); err != nil {
					return nil, err
				}
			}
			resolver := credentials.NewResolver()
			armScrubber(scrubber, resolver)
			provider, err := buildProvider(ctx, name, reg, resolver, io.Discard, model)
			armScrubber(scrubber, resolver)
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return provider, nil
		}, func(err error) string { return scrubber.Clean(err.Error()) })
		if err != nil {
			return err
		}
		runner.SetEgress(serve.ModelEgress{Program: egressProgram, Credentials: scrubber, Writable: agentWritable})
		configuration, err := workbenchEnhancementConfiguration(ctx, notes, reg)
		if err != nil {
			return err
		}
		managed, err = serve.NewManagedRunner(ctx, client, managedFactory, func(err error) string { return scrubber.Clean(err.Error()) })
		if err != nil {
			return err
		}
		managed.SetSessionServers(managedSessionServers)
		if err := managed.SetHarness(resolver); err != nil {
			return err
		}
		if memguardSocket != "" {
			memguardClient = serve.NewMemguardClient(memguardSocket, notes)
			managed.SetMemguardClient(memguardClient)
		}
		if creditAuthProvider != nil {
			managed.SetCreditAuthorizerProvider(creditAuthProvider)
		}
		if listenPath != "" {
			if shimErr := enableSocketShimsAndAdopt(ctx, notes, listenPath, selfProgram, managed); shimErr != nil {
				_, _ = fmt.Fprintf(notes, "manvi serve: supervisor shims unavailable: %v\n", shimErr)
			}
		}
		scan, err = serve.NewScanRunner(serve.ScanDeps{
			// Every client is built for the root the scan validated, never for
			// this process's working directory.
			Devmap: func(ctx context.Context, root string) serve.ScanDevmap { return devmapPool.ForRoot(ctx, root) },
			Text:   func(ctx context.Context, root string) serve.ScanText { return grepClient(ctx, root) },
			Gaps:   scanGapSource,
			Board:  client,
			Lease:  managed.Lease("scan"),
		})
		if err != nil {
			return err
		}
		// The verification op runs the operator's command and nothing a request
		// names: both the command and the dcverify binary come from operator
		// scope (environment), the same sources the end-of-turn sensor uses.
		critic := newServeCritic(reg)
		critic.egress.Program = egressProgram
		verify, err = serve.NewVerifyRunner(serve.VerifyDeps{
			Client:          client,
			Critic:          critic,
			Command:         operatorVerifyCommand(),
			VerifierBinary:  verifierProgram.Path,
			VerifierChosen:  verifierProgram.Chosen,
			VerifierRefused: verifierProgram.Refused,
			CoverageFile:    os.Getenv("MANVI_COVERAGE"),
			Devmap: func(ctx context.Context, worktree string) serve.DevmapClient {
				return devmapPool.ForRoot(ctx, worktree)
			},
			Lease:                    managed.Lease("verification"),
			CreditAuthorizerProvider: creditAuthProvider,
		})
		if err != nil {
			return err
		}
		modules = append(modules, serve.WorkbenchModule{Client: client, Runner: runner, Configuration: &configuration, Managed: managed, Devmap: forRoot, Scan: scan, Verify: verify, LegacyCRUDProxy: legacyWorkbenchCRUD})
	} else if listenPath != "" {
		scrubber := newArmedScrubber(nil)
		managed, err = serve.NewMaviManagedRunner(managedFactory, func(err error) string { return scrubber.Clean(err.Error()) })
		if err != nil {
			return err
		}
		if memguardSocket != "" {
			memguardClient = serve.NewMemguardClient(memguardSocket, notes)
			managed.SetMemguardClient(memguardClient)
		}
		if creditAuthProvider != nil {
			managed.SetCreditAuthorizerProvider(creditAuthProvider)
		}
		modules = append(modules, serve.MaviModule{Managed: managed})
	}
	resourceSteward := serve.NewHostResourceSteward(hostResourceCfg)
	resourceSteward.Start(ctx)
	if managed != nil {
		managed.SetResourceSteward(resourceSteward)
		cwd, _ := os.Getwd()
		managed.StartForgeStatusRefresher(serve.ForgeRefresherConfig{
			Root: cwd,
			Log:  notes,
		})
	}
	if memguardClient != nil {
		resourceSteward.SetMemguardStatusSource(memguardClient.Status)
		resourceSteward.SetMemguardTierSource(memguardClient.TierState)
		resourceSteward.SetMemguardSnapshotSource(memguardClient.LatestSnapshot)
	}
	var scheduler *serve.ScheduleRunner
	var schedStore *session.Store
	if schedules {
		schedStore = session.NewStore(sessionsDir())
		scheduler, err = serve.NewScheduleRunner(serve.ScheduleRunnerConfig{
			Store: schedStore,
			Exec:  newDaemonTurnExecutor(reg, notes, schedStore),
			Log:   notes,
		})
		if err != nil {
			_ = schedStore.Close()
			return err
		}
		if err := scheduler.Start(ctx); err != nil {
			_ = scheduler.Close()
			_ = schedStore.Close()
			return err
		}
		modules = append(modules, serve.ScheduleModule{Runner: scheduler})
	} else if listenPath != "" {
		// The operations stay registered so that a caller is told why.
		modules = append(modules, serve.ScheduleModule{})
	}
	// Last, so that a clash with a built-in operation is refused as the module's.
	modules = append(modules, external...)
	var ticketVerifier *policy.TicketVerifier
	var nonceLedgerPath string
	if len(approvalPubKeys) > 0 {
		nonceLedgerPath, err = approvalNonceLedgerPath(approvalNonceLedger, os.Getenv("MANVI_STATE_DIR"))
		if err != nil {
			return err
		}
		ledger, err := policy.NewNonceLedger(nonceLedgerPath)
		if err != nil {
			return fmt.Errorf("init approval nonce ledger: %w", err)
		}
		ticketVerifier = policy.NewTicketVerifier(approvalPubKeys, ledger)
	}
	options := serve.Options{
		HardRules:               hardRules,
		HardRulesOrigin:         string(hardOrigin),
		AllowNeighbors:          neighbors,
		AllowSameDir:            sameDir,
		Posture:                 posture,
		PostureTier:             harnessPosture,
		WeakenedFlags:           weakened,
		Subsystems:              devmapPool.SubsystemsForRoot,
		Modules:                 modules,
		Diagnostics:             notes,
		HostRPC:                 hostRPC,
		ResourceSteward:         resourceSteward,
		ApprovalTicketVerifier:  ticketVerifier,
		ApprovalNonceLedgerPath: nonceLedgerPath,
	}
	var closeOnce sync.Once
	var runnersClosed bool
	closeRunners := func() error {
		var closeErr error
		closeOnce.Do(func() {
			runnersClosed = true
			resourceSteward.Stop()
			if managed != nil {
				if listenPath != "" {
					closeErr = errors.Join(closeErr, managed.Detach())
				} else {
					closeErr = errors.Join(closeErr, managed.Close())
				}
			}
			if runner != nil {
				closeErr = errors.Join(closeErr, runner.Close())
			}
			if scan != nil {
				closeErr = errors.Join(closeErr, scan.Close())
			}
			if verify != nil {
				closeErr = errors.Join(closeErr, verify.Close())
			}
			if scheduler != nil {
				closeErr = errors.Join(closeErr, scheduler.Close())
			}
			if schedStore != nil {
				closeErr = errors.Join(closeErr, schedStore.Close())
			}
			closeErr = errors.Join(closeErr, devmapPool.Close())
			if client != nil {
				client.Close()
			}
			closeErr = errors.Join(closeErr, closeExternal())
		})
		return closeErr
	}
	if listenPath != "" {
		activity := serve.CombineBackgroundActivity(managed, verify, scan, runner)
		err = serveOnSocket(ctx, notes, listenPath, idleExit, options, managed, scheduler, activity, closeRunners)
	} else {
		stdioCtx, stdioCancel := context.WithCancel(ctx)
		defer stdioCancel()
		var srv *serve.Server
		outWriter := newWriteWatchdog(os.Stdout, defaultStdioWriteTimeout, func() {
			_, _ = fmt.Fprintf(notes, "manvi serve: stdout write stalled for %s; cancelling server\n", defaultStdioWriteTimeout)
			if srv != nil {
				srv.AbortStream(fmt.Errorf("stdout write stalled for %s", defaultStdioWriteTimeout))
			}
			stdioCancel()
		})
		srv = serve.New(outWriter, options)
		err = srv.Serve(stdioCtx, os.Stdin)
	}
	if !runnersClosed {
		err = errors.Join(err, closeRunners())
	}
	// The policy plane's engine handle, if this build links one. Bounded: a
	// stuck engine is reported as a shutdown error and left to process exit,
	// never joined without a limit.
	err = errors.Join(err, gussetcheck.Shutdown(2*time.Second))
	// After Shutdown, so the drain sees anything the drain logged.
	_, _ = gussetcheck.DrainLogs(notes)
	return err
}

// openExternalModules loads every declared external module. The function it
// returns closes them all, and may be called more than once.
func openExternalModules(ctx context.Context, notes io.Writer, declPaths []string) ([]serve.Module, func() error, error) {
	var proxies []*serve.ExternalModuleProxy
	closeAll := func() error {
		var err error
		for _, p := range proxies {
			err = errors.Join(err, p.Close())
		}
		return err
	}
	if len(declPaths) == 0 {
		return nil, closeAll, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, nil, fmt.Errorf("external modules: %w", err)
	}
	var modules []serve.Module
	for _, path := range declPaths {
		decl, err := serve.LoadExternalModuleDecl(path)
		if err != nil {
			return nil, nil, errors.Join(err, closeAll())
		}
		proxy, err := serve.OpenExternalModuleProxy(ctx, cwd, decl, notes)
		if err != nil {
			return nil, nil, errors.Join(err, closeAll())
		}
		trackExternalModuleSecrets(proxy)
		proxies = append(proxies, proxy)
		modules = append(modules, proxy)
		_, _ = fmt.Fprintf(notes, "manvi serve: loaded external module %q (namespace %s, %d ops)\n", decl.Name, decl.Namespace, len(proxy.Operations()))
	}
	return modules, closeAll, nil
}

// takeSocketFlags removes --listen, --attach, and --idle-exit, with their
// values (in either space-separated or --flag=value form), from args and
// returns them with the arguments that are left.
func takeSocketFlags(args []string) (listenPath, attachPath string, idle time.Duration, rest []string, err error) {
	idle = defaultServeIdleExit
	idleSet := false
	rest = make([]string, 0, len(args))
	skip := false
	for i, arg := range args {
		if skip {
			skip = false
			continue
		}
		flagName := arg
		var value string
		hasEq := false
		if name, val, ok := strings.Cut(arg, "="); ok {
			switch name {
			case clidocs.ServeFlagListen.Flag(), clidocs.ServeFlagAttach.Flag(), clidocs.ServeFlagIdleExit.Flag():
				flagName = name
				value = val
				hasEq = true
				if value == "" {
					return "", "", 0, nil, fmt.Errorf("option %q requires a value (see: manvi serve --help)", name)
				}
			}
		}
		if !hasEq {
			switch arg {
			case clidocs.ServeFlagListen.Flag(), clidocs.ServeFlagAttach.Flag(), clidocs.ServeFlagIdleExit.Flag():
				if i+1 >= len(args) || args[i+1] == "" {
					return "", "", 0, nil, fmt.Errorf("option %q requires a value (see: manvi serve --help)", arg)
				}
				value = args[i+1]
				skip = true
			default:
				rest = append(rest, arg)
				continue
			}
		}
		if flagName == clidocs.ServeFlagListen.Flag() {
			if listenPath != "" {
				return "", "", 0, nil, fmt.Errorf("--listen must be supplied only once")
			}
			if !filepath.IsAbs(value) || strings.ContainsRune(value, '\x00') {
				return "", "", 0, nil, fmt.Errorf("--listen needs an absolute socket path")
			}
			listenPath = filepath.Clean(value)
			continue
		}
		if flagName == clidocs.ServeFlagAttach.Flag() {
			if attachPath != "" {
				return "", "", 0, nil, fmt.Errorf("--attach must be supplied only once")
			}
			if !filepath.IsAbs(value) || strings.ContainsRune(value, '\x00') {
				return "", "", 0, nil, fmt.Errorf("--attach needs an absolute socket path")
			}
			attachPath = filepath.Clean(value)
			continue
		}
		if idleSet {
			return "", "", 0, nil, fmt.Errorf("--idle-exit must be supplied only once")
		}
		d, parseErr := time.ParseDuration(value)
		if parseErr != nil || d <= 0 || d > serve.MaxIdleExit {
			return "", "", 0, nil, fmt.Errorf("--idle-exit needs a duration between 1ns and %s such as 90s or 5m, not %q", serve.MaxIdleExit, value)
		}
		idle, idleSet = d, true
	}
	if listenPath != "" && attachPath != "" {
		return "", "", 0, nil, fmt.Errorf("--listen and --attach cannot be used together")
	}
	if idleSet && listenPath == "" {
		return "", "", 0, nil, fmt.Errorf("--idle-exit applies to --listen: a stdio server ends when its host closes stdin")
	}
	return listenPath, attachPath, idle, rest, nil
}

// attachToSocket bridges stdin/stdout NDJSON to an existing `manvi serve --listen`
// Unix socket. Used as a stdio-to-socket fallback when SSH stream-local
// forwarding (`ssh -L`) is disabled on the host.
func attachToSocket(ctx context.Context, notes io.Writer, path string, in io.Reader, out io.Writer) error {
	return attachToSocketWith(ctx, notes, path, in, out, defaultStdioWriteTimeout, serve.CheckSocketPlatform)
}

func attachToSocketWith(ctx context.Context, notes io.Writer, path string, in io.Reader, out io.Writer, writeTimeout time.Duration, checkPlatform func() error) error {
	if notes == nil {
		notes = io.Discard
	}
	if checkPlatform == nil {
		checkPlatform = serve.CheckSocketPlatform
	}
	if err := checkPlatform(); err != nil {
		return err
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("attach to %s: %w", path, err)
	}
	conn, ok := rawConn.(*net.UnixConn)
	if !ok {
		_ = rawConn.Close()
		return fmt.Errorf("attach to %s: expected unix socket connection", path)
	}
	defer func() { _ = conn.Close() }()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer close(done)

	inDone := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(conn, in)
		_ = conn.CloseWrite()
		inDone <- copyErr
	}()

	stalled := make(chan struct{})
	var stallOnce sync.Once
	watchedOut := newWriteWatchdog(out, writeTimeout, func() {
		stallOnce.Do(func() {
			_ = conn.Close()
			close(stalled)
		})
	})

	outDone := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(watchedOut, conn)
		outDone <- copyErr
	}()

	select {
	case <-stalled:
		stallErr := fmt.Errorf("stdout write stalled for %s", writeTimeout)
		_, _ = fmt.Fprintf(notes, "manvi serve --attach: %v; closing connection\n", stallErr)
		_ = conn.Close()
		return stallErr
	case outErr := <-outDone:
		select {
		case <-stalled:
			stallErr := fmt.Errorf("stdout write stalled for %s", writeTimeout)
			_, _ = fmt.Fprintf(notes, "manvi serve --attach: %v; closing connection\n", stallErr)
			_ = conn.Close()
			return stallErr
		default:
		}
		if outErr != nil && ctx.Err() == nil && !errors.Is(outErr, net.ErrClosed) {
			_, _ = fmt.Fprintf(notes, "manvi serve --attach: read error: %v\n", outErr)
			return outErr
		}
	}
	select {
	case inErr := <-inDone:
		if inErr != nil && ctx.Err() == nil && !errors.Is(inErr, net.ErrClosed) {
			return inErr
		}
	case <-time.After(2 * time.Second):
	}
	return nil
}

// defaultServeIdleExit is how long a socket-served process with no client and no
// live managed run waits before it exits.
const defaultServeIdleExit = 5 * time.Minute

// defaultStdioWriteTimeout bounds one stdout Write call in stdio mode. If the
// host stops draining stdout past this window, the watchdog cancels the server
// context so the sidecar terminates instead of hanging forever.
const defaultStdioWriteTimeout = 30 * time.Second

// writeWatchdog wraps an io.Writer and invokes onStall if any single Write call
// does not finish within timeout.
type writeWatchdog struct {
	w       io.Writer
	timeout time.Duration
	onStall func()
}

func newWriteWatchdog(w io.Writer, timeout time.Duration, onStall func()) *writeWatchdog {
	return &writeWatchdog{w: w, timeout: timeout, onStall: onStall}
}

func (ww *writeWatchdog) Write(p []byte) (int, error) {
	if ww.timeout <= 0 || ww.onStall == nil {
		return ww.w.Write(p)
	}
	timer := time.AfterFunc(ww.timeout, ww.onStall)
	defer timer.Stop()
	return ww.w.Write(p)
}

// serveOnSocket runs the host plane on a unix socket until ctx ends or the
// server has been idle for idleExit. It invokes onShutdown (closing runners and
// the store) before unlinking the socket and releasing the sibling lockfile.
//
// The process is meant to outlive the program that started it, which stdio never
// had to cope with. A closed terminal sends SIGHUP and a closed stderr pipe makes
// the next write to it raise SIGPIPE, which Go turns into the death of a process
// that writes to fd 1 or 2. Neither is a reason to end it, so both are caught and
// dropped here, and the writes return their errors instead.
//
// Caught rather than signal.Ignore'd: an ignored signal cannot be given back, and
// a Notify is undone by Stop. Nothing reads the channel; the runtime never blocks
// on a full one.
func serveOnSocket(ctx context.Context, notes io.Writer, path string, idleExit time.Duration, options serve.Options, managed *serve.ManagedRunner, scheduler *serve.ScheduleRunner, activity func() int, onShutdown func() error) error {
	detached := make(chan os.Signal, 1)
	signal.Notify(detached, syscall.SIGHUP, syscall.SIGPIPE)
	defer signal.Stop(detached)
	server, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:               path,
		Options:            options,
		Managed:            managed,
		Scheduler:          scheduler,
		BackgroundActivity: activity,
		OnShutdown:         onShutdown,
		IdleExit:           idleExit,
		Log:                notes,
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(notes, "manvi serve: listening on %s (owner %s, pid %d); idle exit %s\n", server.Path(), server.OwnerID(), os.Getpid(), idleExit)
	return server.Serve(ctx)
}

// serveHarnessResolver is what harness.resolve and a managed attempt's harness
// resolve against: the section names and token limits of this process's own
// prompt assembler, so a host-supplied spec is judged by the rules the prompt
// itself keeps. Nothing here is a list of its own.
func serveHarnessResolver(reg *flags.Registry) *serve.HarnessResolver {
	return &serve.HarnessResolver{
		Reserved: func(provider string) []string {
			return reservedPromptNames(reg, PromptOptions{Provider: provider})
		},
		Budget: func(provider string) serve.HarnessBudget {
			budget := promptTokenBudget(reg, provider)
			return serve.HarnessBudget{Prompt: budget, Skills: budget / skillsBudgetShare}
		},
	}
}

// workbenchEnhancementConfiguration is the provider and model the host's
// enhancement ops run on, read once when serve starts.
//
// On anthropic the model is what run and the TUI send: resolveModelFor is
// called, not copied, so MANVI_MODEL, then the main tier, can never be answered
// differently here. A main tier that resolves to nothing must not stop serve —
// the host serves the board, the code graph and scans besides, the reasoning
// newServeCritic gives — so it leaves the selection without a model, which
// refuses the ops that need one, and says why on notes. Every other provider
// resolves as it did before this followed the run path.
func workbenchEnhancementConfiguration(ctx context.Context, notes io.Writer, reg *flags.Registry) (serve.EnhancementConfiguration, error) {
	provider, _, err := reg.String(flags.LLMDefaultProvider)
	if err != nil {
		return serve.EnhancementConfiguration{}, err
	}
	configuration := serve.EnhancementConfiguration{OK: true, Provider: provider, Providers: providerNames(), ModelSource: "none"}
	if provider == anthropic.Name {
		model, source, err := resolveModelFor(ctx, provider, nil, reg)
		if err != nil {
			_, _ = fmt.Fprintf(notes, "manvi serve: no model for enhancements on %s: %v\n", provider, err)
			return configuration, nil
		}
		configuration.Model, configuration.ModelSource = model, string(source)
		// The built-in main tier is what run sends, but nobody chose it:
		// reported as the default so automatic enhancement, which spends with
		// nobody present, can tell it from a tier the operator set. An origin
		// that cannot be read counts as the default.
		if source == SourceTierMain {
			if _, from, err := tierSetting(reg, tierModelKey(agents.TierMain)); err != nil || from == string(flags.OriginDefault) {
				configuration.ModelSource = serve.ModelSourceDefault
			}
		}
		return configuration, nil
	}
	if model := strings.TrimSpace(os.Getenv("MANVI_MODEL")); model != "" {
		configuration.Model, configuration.ModelSource = model, string(SourceEnv)
	} else if provider == "local" {
		model, _, err := reg.String(flags.LLMLocalModel)
		if err != nil {
			return serve.EnhancementConfiguration{}, err
		}
		if model = strings.TrimSpace(model); model != "" {
			configuration.Model, configuration.ModelSource = model, string(SourceSetting)
		}
	}
	return configuration, nil
}

// prReviewProviderFactory builds the provider `work.review.pr` sends a pull
// request to, resolving MANVI_PR_REVIEW_PROVIDER first and falling back to
// MANVI_LLM_PROVIDER_DEFAULT when MANVI_PR_REVIEW_PROVIDER is blank: when both
// are blank (or explicit "bedrock"), Amazon Bedrock is used via the review op
// itself; "anthropic" is the Anthropic API under the operator's key; "local" is
// the configured local model server, which the op accepts only on loopback.
// Settings-file llm.default_provider (`manvi use`) is not read here, though
// headless operators who set MANVI_LLM_PROVIDER_DEFAULT without
// MANVI_PR_REVIEW_PROVIDER will route PR reviews to that default provider
// instead of Bedrock unless they explicitly set MANVI_PR_REVIEW_PROVIDER=bedrock.
// Any other value is refused, wrapping serve.ErrPRReviewProviderNotAllowed.
// The provider keeps whatever metering buildProvider put around it; the op
// adds its per-review envelope inside that authority.
func prReviewProviderFactory(reg *flags.Registry, scrubber *credentials.Scrubber) func(context.Context) (llm.Provider, string, error) {
	return prreview.NewProviderFactory(prreview.ProviderFactoryConfig{
		Registry:    reg,
		Scrubber:    scrubber,
		ArmScrubber: armScrubber,
		ResolveModel: func(ctx context.Context, providerName string, reg *flags.Registry) (string, error) {
			resolved, _, err := resolveModelFor(ctx, providerName, nil, reg)
			if err != nil {
				return "", err
			}
			if err := checkMainTierFor(reg, providerName, resolved); err != nil {
				return "", err
			}
			return resolved, nil
		},
		BuildProvider: buildProvider,
	})
}

// prReviewProviderChoice reads the effective PR review provider value: blank is
// bedrock, and only bedrock, anthropic and local are accepted.
func prReviewProviderChoice(raw string) (string, error) {
	return prreview.ProviderChoice(raw)
}

// prReviewRedactionConfig returns (requireRedactBinary, allowBuiltinRedaction)
// for PRReviewDeps using the same MANVI_PR_REVIEW_PROVIDER ->
// MANVI_LLM_PROVIDER_DEFAULT -> bedrock fallback as prReviewProviderFactory.
// Non-local providers default to requiring dcredact (fail closed) unless
// MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION is explicitly set. Local loopback
// providers may run without dcredact unless MANVI_REDACT_BINARY is explicitly
// configured.
func prReviewRedactionConfig(providerEnv, defaultProviderEnv, allowBuiltinEnv string) (requireBinary, allowBuiltin bool) {
	return prreview.RedactionConfig(providerEnv, defaultProviderEnv, allowBuiltinEnv)
}

// scanGapSource opens the verification store a repository keeps under its own
// state directory, or reports none when it has never recorded a gap there.
func scanGapSource(ctx context.Context, root string) serve.ScanGaps {
	db := filepath.Join(root, ".devcouncil", "state.sqlite")
	if _, err := os.Stat(db); err != nil {
		return nil
	}
	return closingGaps{store.New(toolBinaryFor(ctx, root, "MANVI_STORE_BINARY", "dcstore"), db)}
}

type closingGaps struct{ *store.Client }

func (g closingGaps) Close() error { g.Client.Close(); return nil }

// managedSessionServers is the servers a managed session is started with. A
// session keeps them for its whole life, so none is given around a lookup that
// was too slow to answer. It is nil for a provider that is handed none.
func managedSessionServers(ctx context.Context, provider, mode, cwd string) ([]codingagent.McpServer, error) {
	switch provider {
	case "codex", "claude", "agy":
	default:
		return nil, nil
	}
	ctx, slowLookup := hostprogram.WatchLookups(ctx)
	servers := managedMcpServersFor(ctx, mode, cwd)
	if err := slowLookup(); err != nil {
		return nil, err
	}
	if servers == nil {
		servers = []codingagent.McpServer{}
	}
	return servers, nil
}

// attachManagedServers gives options those servers, unless the host has already
// chosen them.
func attachManagedServers(ctx context.Context, options *codingagent.Options) error {
	if options.McpServers != nil {
		return nil
	}
	servers, err := managedSessionServers(ctx, options.Provider, options.Mode, options.Cwd)
	if err == nil {
		options.McpServers = servers
	}
	return err
}

// managedMcpServers is the MCP servers every managed Codex, Claude and Agy
// session is started with. Each is attached only when its binary resolves to
// an absolute executable path, and each has its own opt-out: point its
// variable at a non-empty path that is not an executable file (an empty value
// counts as unset). The devmap server follows MANVI_DEVMAP_MCP_BINARY first,
// so it can be turned off without touching MANVI_MAP_BINARY, which is also the
// devmap Manvi itself navigates with. The waylode server follows
// MANVI_WAYLODE_MCP_BINARY / waylode-mcp first, falling back to
// MANVI_GITPULSE_MCP_BINARY / gitpulse-mcp when MANVI_WAYLODE_MCP_BINARY is
// unset and waylode-mcp is absent. When both waylode and devmap are attached,
// waylode receives WAYLODE_MCP_NO_DEVMAP=1 so managed runs never register
// duplicate devmap_* tools. The devcouncil server follows
// MANVI_DEVCOUNCIL_MCP_BINARY / devcouncil when available.
//
// An inspect session gets only devmap, whose tools are all read-only: waylode
// and devcouncil expose mutating worktree, terminal, task and lease tools that
// a read-only inspect session has no business holding (owner decision,
// 2026-11-19).
func managedMcpServers(ctx context.Context, mode string) []codingagent.McpServer {
	return managedMcpServersFor(ctx, mode, "")
}

func managedMcpServersFor(ctx context.Context, mode, projectRoot string) []codingagent.McpServer {
	devmap := toolBinary("MANVI_MAP_BINARY", "devmap")
	if os.Getenv("MANVI_DEVMAP_MCP_BINARY") != "" {
		devmap = toolBinary("MANVI_DEVMAP_MCP_BINARY", "devmap")
	}
	devmapUsable := isUsableMcpBinary(devmap, "devmap")
	waylodeResolved, waylodeBin := resolveWaylodeMcpBinary()
	if filepath.IsAbs(projectRoot) {
		// The session's own checkout judges the devmap it is given.
		key := "MANVI_MAP_BINARY"
		if os.Getenv("MANVI_DEVMAP_MCP_BINARY") != "" {
			key = "MANVI_DEVMAP_MCP_BINARY"
		}
		devmap = toolBinaryFor(ctx, projectRoot, key, "devmap")
		devmapUsable = isUsableMcpBinary(devmap, "devmap")
	}
	devcouncilResolved := toolBinary("MANVI_DEVCOUNCIL_MCP_BINARY", "devcouncil")
	devcouncilEnv := []codingagent.McpEnvVar{}
	if filepath.IsAbs(projectRoot) {
		devcouncilEnv = []codingagent.McpEnvVar{{Name: "DEVCOUNCIL_PROJECT_ROOT", Value: filepath.Clean(projectRoot)}}
	}
	var servers []codingagent.McpServer
	for _, spec := range []struct {
		name     string
		resolved string
		bin      string
		args     []string
		env      []codingagent.McpEnvVar
	}{
		{
			name:     "waylode",
			resolved: waylodeResolved,
			bin:      waylodeBin,
			args:     []string{},
			env:      waylodeMcpEnv(devmapUsable),
		},
		{name: "devmap", resolved: devmap, bin: "devmap", args: []string{"mcp"}, env: []codingagent.McpEnvVar{}},
		{name: "devcouncil", resolved: devcouncilResolved, bin: "devcouncil", args: []string{"mcp"}, env: devcouncilEnv},
	} {
		if mode == "inspect" && spec.name != "devmap" {
			continue
		}
		if isUsableMcpBinary(spec.resolved, spec.bin) {
			servers = append(servers, codingagent.McpServer{
				Name:    spec.name,
				Command: spec.resolved,
				Args:    spec.args,
				Env:     spec.env,
			})
		}
	}
	return servers
}

func waylodeMcpEnv(devmapAttached bool) []codingagent.McpEnvVar {
	if !devmapAttached {
		return []codingagent.McpEnvVar{}
	}
	return []codingagent.McpEnvVar{{Name: "WAYLODE_MCP_NO_DEVMAP", Value: "1"}}
}

func resolveWaylodeMcpBinary() (resolved, bin string) {
	if os.Getenv("MANVI_WAYLODE_MCP_BINARY") != "" {
		return toolBinary("MANVI_WAYLODE_MCP_BINARY", "waylode-mcp"), "waylode-mcp"
	}
	if os.Getenv("MANVI_GITPULSE_MCP_BINARY") != "" {
		return toolBinary("MANVI_GITPULSE_MCP_BINARY", "gitpulse-mcp"), "gitpulse-mcp"
	}
	if p := toolBinary("MANVI_WAYLODE_MCP_BINARY", "waylode-mcp"); isUsableMcpBinary(p, "waylode-mcp") {
		return p, "waylode-mcp"
	}
	return toolBinary("MANVI_GITPULSE_MCP_BINARY", "gitpulse-mcp"), "gitpulse-mcp"
}

func isUsableMcpBinary(resolved, bin string) bool {
	return filepath.IsAbs(resolved) && resolved != unresolvedTool(bin) && isExecutableFile(resolved)
}

const prReviewSigningKeyFileEnv = "MANVI_PR_REVIEW_SIGNING_KEY_FILE"

// loadPRReviewSigningKeyFromEnv loads an operator-managed persistent Ed25519
// signing key for `work.review.pr` from MANVI_PR_REVIEW_SIGNING_KEY_FILE when
// set. Fails closed on relative paths, loose file permissions, malformed keys,
// or the reserved ephemeral key ID. The variable is removed from this
// process's environment as soon as it is read, so no child of serve (a managed
// agent, git, a verifier, all started from childenv.Inherit) learns where the
// signing key lives.
func loadPRReviewSigningKeyFromEnv() (string, ed25519.PrivateKey, error) {
	value, set := os.LookupEnv(prReviewSigningKeyFileEnv)
	if set {
		if err := os.Unsetenv(prReviewSigningKeyFileEnv); err != nil {
			return "", nil, fmt.Errorf("withhold %s from child processes: %w", prReviewSigningKeyFileEnv, err)
		}
	}
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "", nil, nil
	}
	if !filepath.IsAbs(raw) || strings.ContainsRune(raw, '\x00') {
		return "", nil, fmt.Errorf("%s needs an absolute path to a mode-restricted Ed25519 signing key file", prReviewSigningKeyFileEnv)
	}
	keyID, privKey, err := dc.LoadSigningKey(filepath.Clean(raw))
	if err != nil {
		return "", nil, fmt.Errorf("load %s: %w", prReviewSigningKeyFileEnv, err)
	}
	if strings.TrimSpace(keyID) == "manvi-pr-review-ephemeral" {
		return "", nil, fmt.Errorf("%s: key_id %q is reserved for ephemeral keys", prReviewSigningKeyFileEnv, keyID)
	}
	return keyID, privKey, nil
}

// approvalNonceLedgerPath says where used approval tickets are recorded: the
// flag, else an absolute MANVI_STATE_DIR. With neither there is nowhere a
// restarted server would look, and it would accept a ticket that was already
// used, so trusting a key without one is refused at start. A relative state
// directory does not count: it is inside whichever folder the host started in,
// where the agent the tickets restrain can delete it.
func approvalNonceLedgerPath(flag, stateDir string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if stateDir = strings.TrimSpace(stateDir); filepath.IsAbs(stateDir) {
		return filepath.Join(stateDir, "approval-nonces.json"), nil
	}
	return "", errors.New("--approval-public-key needs --approval-nonce-ledger PATH, or an absolute MANVI_STATE_DIR, to record used tickets across restarts")
}

// parseApprovalPublicKey decodes a 32-byte Ed25519 public key from standard
// base64, raw base64, or 64-character hex.
func parseApprovalPublicKey(raw string) (ed25519.PublicKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty Ed25519 public key")
	}
	if len(s) == ed25519.PublicKeySize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	return nil, fmt.Errorf("expected 32-byte Ed25519 public key encoded as base64 or hex")
}
