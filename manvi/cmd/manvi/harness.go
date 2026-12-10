package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/fetch"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// --- native tool surface ---

// nativeTools builds the DevCouncil tool surface over the same gate, store, and
// grant ledger every other command uses. There is no separate wiring for the
// CLI: `manvi tool` reaches exactly the code an agent reaches.
func nativeTools(reg *flags.Registry) (*devcouncil.Registry, *tools.Registry, error) {
	return nativeToolsWith(reg, nil)
}

// nativeToolsWith builds the same surface with an approval seam attached.
//
// A nil approver is the CLI's case and the headless case, and it is not a
// degraded mode: with nothing attached, a soft block is refused exactly as it
// was before this parameter existed.
func nativeToolsWith(reg *flags.Registry, approver ui.Approver) (*devcouncil.Registry, *tools.Registry, error) {
	return buildNativeTools(reg, approver, nil)
}

// agentTools builds the surface a model-driven session holds: nativeToolsWith's,
// plus the work_* board tools bound to this repository's store.
//
// This is the one place a face opts the agent in to the board, and `manvi run`
// and the TUI are the only callers (TestWorkBindingIsReachedOnlyFromRunAndTUI
// holds that list). `manvi reflect`, the verify critic, `manvi tool` and
// `manvi serve` build through nativeToolsWith and so offer no board tool; a
// sub-agent's registry is cut from its parent's and drops them (see
// subAgentRunner.prepare).
//
// sessionID names the run in every request id and audit line. It is the host's
// own identifier, never anything the model wrote, and it is used only when it
// fits the work binding's alphabet and length; otherwise the Registry mints one.
//
// SECURITY IMPACT: see docs/WORKBENCH.md, "Owner decisions of 2026-11-07".
func agentTools(reg *flags.Registry, approver ui.Approver, sessionID string) (*devcouncil.Registry, *tools.Registry, error) {
	return buildNativeTools(reg, approver, devcouncil.WorkBindingFor(sessionID))
}

// workspaceHarnessShared holds process-level services that a parent session
// creates once and shares with every isolated worktree child booted from it.
type workspaceHarnessShared struct {
	reg             *flags.Registry
	store           *store.Client
	fetch           *fetch.Client
	subRegistry     *agents.Registry
	subMgr          *agents.InstanceManager
	toolResolver    *credentials.Resolver
	toolScrubber    *credentials.Scrubber
	approver        ui.Approver
	extraSkillDirs  []string
	verifierBinary  string
	coverageFile    string
	withholdBatch   bool
	enableScript    bool
	enableDebate    bool
	execContainment string
	// execContainmentAllowPaths is the operator-scope
	// harness.exec_containment_allow_paths, repo-relative so it applies to
	// the parent checkout and every worktree child alike.
	execContainmentAllowPaths []string
	hostExtensions            []tools.Tool
}

// workspaceHarnessOpts configures one call to bootWorkspaceHarness.
type workspaceHarnessOpts struct {
	root        string
	gate        *gate.Gate
	shared      *workspaceHarnessShared
	subRunner   *subAgentRunner
	workspaces  devcouncil.WorkspaceCoordinator
	workBinding *devcouncil.WorkBinding
	extraTools  []tools.Tool
}

// workspaceHarness is the fully wired, plugin-managed tool surface for one
// workspace root (either the parent checkout or an isolated worktree child).
// The caller owns lifecycle disposal via core.plugins.Close().
type workspaceHarness struct {
	native   *devcouncil.Registry
	pipeline *tools.Registry
	core     *harnessCore
	caps     harnessCapability
}

// bootWorkspaceHarness is the single factory that builds all workspace-scoped
// dependencies (Root, Gate, Artifacts, MCP, Map, Grep, Subsystems) and wires
// them together with shared process-level services (Store, Fetch,
// SubagentRegistry, SubagentMgr, scrubber) under one plugin kernel.
//
// Both parent sessions and isolated worktree children boot through this
// factory. Process-global exit handlers are NOT registered here: parent
// callers register onProcessExit once, while worktree children dispose their
// kernel in childTurn.cleanup.
func bootWorkspaceHarness(opts workspaceHarnessOpts) (*workspaceHarness, error) {
	if opts.shared == nil {
		return nil, errors.New("harness: nil shared services")
	}
	if strings.TrimSpace(opts.root) == "" {
		return nil, errors.New("harness: empty workspace root")
	}
	if opts.gate == nil {
		return nil, errors.New("harness: nil policy gate")
	}

	core, err := bootHarnessCoreWith(opts.shared.reg, opts.root, opts.shared.fetch)
	if err != nil {
		return nil, err
	}
	if opts.shared.fetch == nil {
		opts.shared.fetch = core.fetch
	}

	// Keep the gate's subsystem map aligned with the workspace's own loaded
	// graph, using a nil interface when no graph exists for this root.
	var gateSubsystems policy.SubsystemMap
	if core.subsystems != nil {
		gateSubsystems = core.subsystems
	}
	opts.gate.Subsystems = gateSubsystems

	var subAgent devcouncil.SubAgentRunner
	if opts.subRunner != nil {
		subAgent = opts.subRunner
	}

	native, err := devcouncil.New(devcouncil.Deps{
		Store:          opts.shared.store,
		Gate:           opts.gate,
		Root:           opts.root,
		LeaseTTL:       15 * time.Minute,
		VerifierBinary: opts.shared.verifierBinary,
		CoverageFile:   opts.shared.coverageFile,
		Map:            core.codeMap,
		Grep:           core.grep,
		// Operator scope only. See operatorFetchHosts: an allowlist the agent
		// could write into the repository would not be one.
		Fetch:                     core.fetch,
		Subsystems:                core.subsystems,
		Approver:                  opts.shared.approver,
		QuestionAsker:             questionAsker(opts.shared.approver),
		Artifacts:                 core.artifacts,
		ArtifactsErr:              core.artifactsErr,
		MCP:                       core.mcp,
		SubagentRegistry:          opts.shared.subRegistry,
		SubagentMgr:               opts.shared.subMgr,
		SubAgent:                  subAgent,
		Workspaces:                opts.workspaces,
		ExtraSkillDirs:            opts.shared.extraSkillDirs,
		WithholdBatch:             opts.shared.withholdBatch,
		EnableScript:              opts.shared.enableScript,
		EnableDebateTool:          opts.shared.enableDebate,
		ExecContainment:           opts.shared.execContainment,
		ExecContainmentAllowPaths: opts.shared.execContainmentAllowPaths,
		KnownSecret:               knownSecretIn(opts.shared.toolScrubber, opts.shared.toolResolver),
		KnownSecretMaxLen:         knownSecretMaxLenIn(opts.shared.toolScrubber, opts.shared.toolResolver),
		Work:                      opts.workBinding,
	})
	if err != nil {
		_ = core.plugins.Close()
		return nil, err
	}

	pipeline := core.tools
	// Armed before any tool can run. Every result the model sees, and every
	// result the session log writes to disk, goes through this.
	pipeline.SetScrubber(armedClean(opts.shared.toolScrubber, opts.shared.toolResolver))
	if err := native.Register(pipeline); err != nil {
		_ = core.plugins.Close()
		return nil, err
	}
	for _, ext := range opts.shared.hostExtensions {
		if err := pipeline.Register(ext); err != nil {
			_ = core.plugins.Close()
			return nil, err
		}
	}
	for _, ext := range opts.extraTools {
		if err := pipeline.Register(ext); err != nil {
			_ = core.plugins.Close()
			return nil, err
		}
	}

	caps := harnessCapability{
		CodeMapConfigured: native.CodeMapConfigured(),
		DocLookup:         docLookupAvailable(core.fetch, core.mcp),
	}
	if core.subsystems != nil {
		caps.Areas = core.subsystems.Areas()
	}
	core.shared = opts.shared
	return &workspaceHarness{
		native:   native,
		pipeline: pipeline,
		core:     core,
		caps:     caps,
	}, nil
}

// buildNativeTools is the one constructor behind both. work is nil for every
// surface that is not a model-driven session.
func buildNativeTools(reg *flags.Registry, approver ui.Approver, work *devcouncil.WorkBinding) (*devcouncil.Registry, *tools.Registry, error) {
	g, _, err := buildGate(reg)
	if err != nil {
		return nil, nil, err
	}
	root := projectRoot()

	// One scrubber for the tool surface, built before the surface so the
	// commit check and the result scrubber ask the same question of the same
	// set of credentials.
	toolResolver := credentials.NewResolver()
	toolScrubber := newArmedScrubber(toolResolver)

	shared := &workspaceHarnessShared{
		reg:                       reg,
		store:                     storeClient(),
		subRegistry:               agents.NewRegistry(),
		subMgr:                    agents.NewInstanceManager(),
		toolResolver:              toolResolver,
		toolScrubber:              toolScrubber,
		approver:                  approver,
		extraSkillDirs:            harness.ConfiguredExtraSkillDirs(),
		verifierBinary:            toolBinary("MANVI_VERIFY_BINARY", "dcverify"),
		coverageFile:              os.Getenv("MANVI_COVERAGE"),
		withholdBatch:             batchToolWithheld(reg),
		enableScript:              scriptToolEnabled(reg),
		enableDebate:              debateToolEnabled(reg),
		execContainment:           execContainmentMode(reg),
		execContainmentAllowPaths: execContainmentAllowPaths(reg),
	}

	// Built empty and attached later, once a provider and the tool registry
	// below exist. Until something attaches it the tool refuses, which is the
	// behaviour that replaced it reporting completed work it never did.
	subRunner := &subAgentRunner{}

	wh, err := bootWorkspaceHarness(workspaceHarnessOpts{
		root:      root,
		gate:      g,
		shared:    shared,
		subRunner: subRunner,
		workspaces: &devcouncil.GitWorktreeCoordinator{
			Root:         root,
			DevmapBinary: toolBinary("MANVI_MAP_BINARY", "devmap"),
		},
		workBinding: work,
	})
	if err != nil {
		return nil, nil, err
	}
	// The manager spawns server subprocesses lazily and keeps them for the
	// life of the process. Close lives on the plugin kernel — the one place
	// every tool surface passes through — so servers and warm map clients die
	// with their harness instead of outliving it.
	onProcessExit(func() {
		wh.native.Close()
		_ = wh.core.plugins.Close()
	})
	rememberHarness(wh.pipeline, subRunner, wh.caps, wh.core)
	rememberHarnessNative(wh.native, shared)
	return wh.native, wh.pipeline, nil
}

// buildMCP constructs the MCP manager a tool surface will hold.
//
// Both settings it reads had been declared and read by nothing. mcp.enabled
// said "true" and there was no false: servers were discovered and registered on
// every run, and a consumer handed no manager built its own, so switching MCP
// off was not expressible at all. mcp.config named .devcouncil/mcp.json while
// discovery held that path hardcoded alongside two more, so pointing the
// setting anywhere else registered nothing and reported nothing.
//
// Off is carried as a manager that refuses rather than as a nil one, because
// nil is already spoken for and means the opposite — see mcp.NewDisabledManager.
// The refusal names the setting and where its value came from, so an operator
// reading "no servers are available" is told which of the two decided.
//
// The path is only held to existing when the operator typed it. The shipped
// default names a file most repositories do not have, and refusing to start
// over the absence of a file this harness guessed at would break every run that
// has never configured MCP at all.
func buildMCP(reg *flags.Registry, root string) (*mcp.Manager, error) {
	on, origin, err := reg.Bool(flags.MCPEnabled)
	if err != nil {
		return nil, err
	}
	if !on {
		return mcp.NewDisabledManager(root,
			fmt.Sprintf("%s=false (%s)", flags.MCPEnabled, origin)), nil
	}

	path, pathOrigin, err := reg.String(flags.MCPConfig)
	if err != nil {
		return nil, err
	}
	mgr := mcp.NewManager(root)
	trackMCPSecrets(mgr)
	// Discover reads declaration files and plugin manifests and never consults
	// its ctx; servers connect lazily, later, on their own contexts. The three
	// callers that reach here holding a ctx say so with a nolint:contextcheck
	// that is only true while that stays the case.
	if err := mgr.Discover(context.Background(), mcp.ConfigSource{
		Path:     path,
		Declared: pathOrigin != flags.OriginDefault,
	}); err != nil {
		return nil, fmt.Errorf("%s=%q (%s): %w", flags.MCPConfig, path, pathOrigin, err)
	}
	return mgr, nil
}

// questionAsker attaches pairing to the same seam the write gate escalates
// through, so devcouncil_ask_question reaches whoever answers this run's
// approvals — in the TUI, the session's own modal card.
//
// Nil when nothing is attached, which is the CLI's case and the headless case.
// That is not a degraded mode with a quiet default: the tool reports that no
// human was asked and names the defaults it assumed, rather than reporting an
// answer. Before this existed nothing in the harness ever set QuestionAsker, so
// every call took that unattended path — including in the attended TUI, where a
// human was sitting at the keyboard while the harness answered on their behalf
// and told the model they had.
func questionAsker(approver ui.Approver) devcouncil.QuestionAsker {
	if approver == nil {
		// Returned as an untyped nil so Deps.QuestionAsker is nil rather than a
		// non-nil interface holding a nil approver, which would pass the
		// handler's attached-check and then refuse every question.
		return nil
	}
	return devcouncil.ApproverAsker{Approver: approver}
}

// subRunners maps a built tool registry to the sub-agent runner wired into the
// devcouncil surface registered on it.
//
// nativeToolsWith already returns two values and both are load-bearing at every
// call site; threading a third through all of them to serve the one caller that
// resolves a provider would be a worse trade than this lookup. A caller that
// never resolves a provider simply never attaches, and the tool goes on
// refusing.
// Guarded because tool surfaces are built per session and the TUI builds them
// off the lock it takes to assign a tab number. Two tabs opening at once — a
// startup that restores several, or a fast hand on the shortcut — is two
// unsynchronised writes to the same map, which in Go is a process-ending panic
// rather than a lost entry. The maps were unguarded before this and the window
// was real; it had simply never been hit.
var harnessMu sync.Mutex

var subRunners = map[*tools.Registry]*subAgentRunner{}

// harnessCapability is what this build can actually do, resolved once where the
// dependencies are assembled.
//
// It is looked up by tool registry for the same reason subRunners is: the
// answers are decided in nativeToolsWith, where the code map, the MCP manager
// and the tool surface all exist together, and they are needed in the two
// faces, where none of them do. Threading three more values through every call
// site to serve two callers is the worse trade.
type harnessCapability struct {
	// CodeMapConfigured is whether a navigator is attached.
	CodeMapConfigured bool
	// DocLookup is whether anything here can fetch documentation.
	DocLookup bool
	// Areas is the repository's own shape, for orienting the model.
	Areas []repomap.AreaSummary
}

var harnessCaps = map[*tools.Registry]harnessCapability{}

var harnessCores = map[*tools.Registry]*harnessCore{}

var harnessSharedByNative = map[*devcouncil.Registry]*workspaceHarnessShared{}

func rememberHarnessNative(native *devcouncil.Registry, shared *workspaceHarnessShared) {
	harnessMu.Lock()
	defer harnessMu.Unlock()
	harnessSharedByNative[native] = shared
}

// rememberHarness records one tool surface's runner, capabilities and plugin
// kernel together, under one lock, because they are written at one point and
// read at one point and splitting the guard would only invite them to diverge.
func rememberHarness(pipeline *tools.Registry, runner *subAgentRunner, caps harnessCapability, core *harnessCore) {
	harnessMu.Lock()
	defer harnessMu.Unlock()
	subRunners[pipeline] = runner
	harnessCaps[pipeline] = caps
	harnessCores[pipeline] = core
}

func harnessCoreFor(pipeline *tools.Registry) *harnessCore {
	harnessMu.Lock()
	defer harnessMu.Unlock()
	return harnessCores[pipeline]
}

func harnessSharedFor(pipeline *tools.Registry, native *devcouncil.Registry) *workspaceHarnessShared {
	harnessMu.Lock()
	defer harnessMu.Unlock()
	if core := harnessCores[pipeline]; core != nil && core.shared != nil {
		return core.shared
	}
	return harnessSharedByNative[native]
}

// harnessFor returns what was recorded for a tool surface. A surface nothing
// recorded yields the zero values, which is the same answer the bare map
// lookups gave: no runner attached, and no capability claimed.
func harnessFor(pipeline *tools.Registry) (*subAgentRunner, harnessCapability) {
	harnessMu.Lock()
	defer harnessMu.Unlock()
	return subRunners[pipeline], harnessCaps[pipeline]
}

// listTools prints the surface `manvi run` and the TUI offer a model, board
// tools included: the documented tool counts are this list's length. Listing is
// all it does; `manvi tool` builds without the board (see agentTools).
func listTools(out io.Writer, reg *flags.Registry) error {
	catalog, err := toolCatalog(reg)
	if err != nil {
		return err
	}
	for _, e := range catalog {
		_, _ = fmt.Fprintf(out, "%-34s %-6s %s\n", e.Name, e.Class, e.Description)
	}
	_, _ = fmt.Fprintf(out, "\n%d tools, all native — no Python process is involved.\n", len(catalog))
	return nil
}

// toolsUsage is what `manvi tools` answers to any argument it does not know.
const toolsUsage = "usage: manvi tools [--json]"

// toolCatalogEntry is one row of `manvi tools`, and one element of the array
// `manvi tools --json` prints. The table and the JSON are both written from
// this, so they cannot disagree about which tools exist, in what order, or
// which are read-only.
type toolCatalogEntry struct {
	Name        string `json:"name"`
	Class       string `json:"class"` // "read" or "write"
	Description string `json:"description"`
}

// toolCatalog is the surface listTools describes, one entry per tool, in the
// pipeline's own order.
func toolCatalog(reg *flags.Registry) ([]toolCatalogEntry, error) {
	_, pipeline, err := agentTools(reg, nil, "")
	if err != nil {
		return nil, err
	}
	readOnly := map[string]bool{}
	for _, s := range pipeline.ReadOnlySchemas() {
		readOnly[s.Name] = true
	}
	schemas := pipeline.Schemas()
	catalog := make([]toolCatalogEntry, 0, len(schemas))
	for _, s := range schemas {
		class := "write"
		if readOnly[s.Name] {
			class = "read"
		}
		catalog = append(catalog, toolCatalogEntry{Name: s.Name, Class: class, Description: firstSentence(s.Description)})
	}
	return catalog, nil
}

// toolsCommand is `manvi tools [--json]`. No argument prints the table; --json
// prints the same catalog as one JSON array. Anything else is refused before
// the tool surface is built, as `version` refuses an argument it does not know.
func toolsCommand(out io.Writer, reg *flags.Registry, args []string) error {
	switch {
	case len(args) == 0:
		return listTools(out, reg)
	case len(args) == 1 && args[0] == "--json":
		catalog, err := toolCatalog(reg)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(catalog)
	default:
		return errors.New(toolsUsage)
	}
}

// toolUsage is what `manvi tool` answers to arguments it cannot read.
const toolUsage = "usage: manvi tool NAME [--json '{...}']"

// toolPayload reads what follows the tool's name: nothing, which means no
// arguments ({}), or one --json with its value, as "--json VALUE" or
// "--json=VALUE". Anything else is refused. It used to take the first --json it
// found and ignore the rest, so a misspelt flag (--jsno) or a --json with no
// value ran the tool with {} — a write tool then ran on empty arguments because
// of a typo.
func toolPayload(rest []string) (string, error) {
	if len(rest) == 0 {
		return "{}", nil
	}
	if len(rest) > 1 {
		if len(rest) == 2 && rest[0] == "--json" {
			return rest[1], nil
		}
		return "", errors.New(toolUsage)
	}
	if v, ok := strings.CutPrefix(rest[0], "--json="); ok {
		return v, nil
	}
	return "", errors.New(toolUsage)
}

// payloadEchoMax bounds how much of a refused --json value is quoted back in
// the error. The value is whatever the caller typed or a script generated; the
// error is printed to a terminal and recorded, so it carries a prefix and the
// total length, never the whole payload. No size cap on tool arguments exists
// elsewhere in manvi to reuse (the 1 MiB limit in run.go is for a prompt on
// stdin), so none is invented here: the operating system already bounds argv,
// and the TUI line is one typed line.
const payloadEchoMax = 200

// checkToolPayload refuses a --json value that is not a UTF-8 JSON object.
// Valid JSON that is not an object ([], null, 123, "s") is not a tool's
// arguments, and a tool that decodes into a struct reads some of those as the
// zero value and runs on it.
func checkToolPayload(payload string) error {
	switch {
	case !utf8.ValidString(payload):
		return fmt.Errorf("--json is not valid UTF-8 (%d bytes): %s", len(payload), payloadPreview(payload))
	case !json.Valid([]byte(payload)):
		return fmt.Errorf("--json is not valid JSON (%d bytes): %s", len(payload), payloadPreview(payload))
	case !strings.HasPrefix(strings.TrimLeft(payload, " \t\r\n"), "{"):
		return fmt.Errorf("--json must be a JSON object (%d bytes): %s", len(payload), payloadPreview(payload))
	}
	return nil
}

// payloadPreview quotes at most payloadEchoMax bytes of s, cut on a rune
// boundary, and says when it cut.
func payloadPreview(s string) string {
	if len(s) <= payloadEchoMax {
		return fmt.Sprintf("%q", s)
	}
	cut := payloadEchoMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%q... (first %d bytes)", s[:cut], cut)
}

// callTool runs one tool through the caller's pipeline.
//
// The pipeline is passed in for the reason the gate is: an attended session's
// tools carry its lease and its approval seam. A pipeline built here would take
// a lease on a registry nothing later releases, and would answer a blocked write
// by refusing it rather than by asking the operator who is sitting there.
//
// The scrubber is passed in for the same reason: a session's is armed from the
// credentials that session resolved.
func callTool(out io.Writer, notes io.Writer, scrubber *credentials.Scrubber, pipeline *tools.Registry, args []string) error {
	if len(args) == 0 {
		return errors.New(toolUsage)
	}
	if !pipeline.Has(args[0]) {
		return fmt.Errorf("no native tool %q (see: manvi tools)", args[0])
	}

	payload, err := toolPayload(args[1:])
	if err != nil {
		return err
	}
	if err := checkToolPayload(payload); err != nil {
		return err
	}

	result, err := pipeline.Run(context.Background(), tools.Call{
		ID: "cli", Name: args[0], Arguments: json.RawMessage(payload),
	})
	if err != nil {
		return err
	}

	// A tool result is file contents, grep hits, or a command's stdout: bytes
	// this harness did not write, going to a terminal that executes control
	// sequences rather than showing them. It was printed verbatim, so a file
	// holding "\x1b[2J\x1b[1;1H" cleared the operator's screen and could redraw
	// a prompt over it — the exact scenario Sanitize's doc names, on the one
	// command that echoes untrusted bytes most directly.
	if scrubber == nil {
		scrubber = newArmedScrubber(nil)
	}
	text := ui.Sanitize(scrubber.Clean(result.Text))

	if result.IsError {
		_, _ = fmt.Fprintln(out, text)
		return errors.New("tool reported an error")
	}
	_, _ = fmt.Fprintln(out, text)
	if result.GrantID != "" {
		// The qualification goes to the notes stream rather than to os.Stderr.
		// On the CLI that is stderr, so piping the tool's JSON stays clean; in
		// the TUI it is a buffer that becomes an event. Writing to os.Stderr
		// unconditionally put these bytes straight onto a terminal the painter
		// believes it owns, which overwrote whatever the frame had there.
		_, _ = fmt.Fprintf(notes, "\n(allowed by %s from %s — not a clean pass)\n",
			result.GrantID, result.GrantedBy)
	}
	return nil
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	return s
}
