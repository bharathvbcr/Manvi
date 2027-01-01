package main

import (
	"bytes"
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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// --- native tool surface ---

// nativeTools builds the DevCouncil tool surface over the same gate, store, and
// grant ledger every other command uses. There is no separate wiring for the
// CLI: `manvi tool` reaches exactly the code an agent reaches.
func nativeTools(ctx context.Context, reg *flags.Registry) (*devcouncil.Registry, *tools.Registry, error) {
	return nativeToolsWith(ctx, reg, nil)
}

// nativeToolsWith builds the same surface with an approval seam attached.
//
// A nil approver is the CLI's case and the headless case, and it is not a
// degraded mode: with nothing attached, a soft block is refused exactly as it
// was before this parameter existed.
func nativeToolsWith(ctx context.Context, reg *flags.Registry, approver ui.Approver) (*devcouncil.Registry, *tools.Registry, error) {
	return buildNativeTools(ctx, reg, approver, nil, projectRoot())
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
func agentTools(ctx context.Context, reg *flags.Registry, approver ui.Approver, sessionID string, roots ...string) (*devcouncil.Registry, *tools.Registry, error) {
	root := ""
	if len(roots) > 0 {
		root = strings.TrimSpace(roots[0])
	}
	if root == "" {
		root = projectRoot()
	}
	return buildNativeTools(ctx, reg, approver, devcouncil.WorkBindingFor(sessionID), root)
}

// buildNativeTools is the one constructor behind both. work is nil for every
// surface that is not a model-driven session.
func buildNativeTools(ctx context.Context, reg *flags.Registry, approver ui.Approver, work *devcouncil.WorkBinding, root string) (*devcouncil.Registry, *tools.Registry, error) {
	if root == "" {
		root = projectRoot()
	}
	g, subsystems, err := buildGateFor(reg, root)
	if err != nil {
		return nil, nil, err
	}

	core, err := bootHarnessCore(ctx, reg, root)
	if err != nil {
		return nil, nil, err
	}
	subRegistry := agents.NewRegistry()
	subMgr := agents.NewInstanceManager()

	// One scrubber for the tool surface, built before the surface so the
	// commit check and the result scrubber ask the same question of the same
	// set of credentials.
	toolResolver := credentials.NewResolver()
	toolScrubber := newArmedScrubber(toolResolver)

	// Every program the surface keeps is looked up under this: see the check
	// before it is handed over.
	ctx, slowLookup := hostprogram.WatchLookups(ctx)

	// Built empty and attached later, once a provider and the tool registry
	// below exist. Until something attaches it the tool refuses, which is the
	// behaviour that replaced it reporting completed work it never did.
	subRunner := &subAgentRunner{}
	mc := warmMapClientIfAvailable(ctx, root)

	native, err := devcouncil.New(devcouncil.Deps{
		// Read from memguard's published host state on each call: this
		// process starts no steward and no memguard client of its own.
		PressureSnapshot: func() (devcouncil.PressureSnapshot, bool) {
			return serve.PressureSnapshotFromHostState("", time.Now())
		},
		RuntimeState: func(ctx context.Context) (devcouncil.RuntimeStateSnapshot, error) {
			return serve.RuntimeStateFromCaches(ctx, "", time.Now())
		},
		Store:          storeClientFor(ctx, root),
		Gate:           g,
		Root:           root,
		LeaseTTL:       15 * time.Minute,
		VerifierBinary: toolBinaryFor(ctx, root, "MANVI_VERIFY_BINARY", "dcverify"),
		CoverageFile:   os.Getenv("MANVI_COVERAGE"),
		Map:            mc,
		Grep:           grepClient(ctx, root),
		// Operator scope only. See operatorFetchHosts: an allowlist the agent
		// could write into the repository would not be one.
		Fetch:            core.fetch,
		Subsystems:       subsystems,
		Approver:         approver,
		QuestionAsker:    questionAsker(approver),
		Artifacts:        core.artifacts,
		ArtifactsErr:     core.artifactsErr,
		MCP:              core.mcp,
		SubagentRegistry: subRegistry,
		SubagentMgr:      subMgr,
		SubAgent:         subRunner,
		Workspaces: &devcouncil.GitWorktreeCoordinator{
			Root:         root,
			DevmapBinary: toolBinaryFor(ctx, root, "MANVI_MAP_BINARY", "devmap"),
		},
		ExtraSkillDirs:            harness.ConfiguredExtraSkillDirs(),
		WithholdBatch:             batchToolWithheld(reg),
		ExecContainment:           execContainmentMode(reg),
		ExecContainmentAllowPaths: execContainmentAllowPaths(reg),
		KnownSecret:               knownSecretIn(toolScrubber, toolResolver),
		KnownSecretMaxLen:         knownSecretMaxLenIn(toolScrubber, toolResolver),
		Work:                      work,
	})
	if err != nil {
		if mc != nil {
			_ = mc.Close()
		}
		_ = core.plugins.Close()
		return nil, nil, err
	}
	pipeline := core.tools
	// Armed before any tool can run. Every result the model sees, and every
	// result the session log writes to disk, goes through this.
	pipeline.SetScrubber(armedClean(toolScrubber, toolResolver))
	if err := native.Register(pipeline); err != nil {
		if mc != nil {
			_ = mc.Close()
		}
		_ = core.plugins.Close()
		return nil, nil, err
	}
	// The programs above were looked up under ctx. If it ended meanwhile they
	// were not judged, and a session built around that answer would report no
	// code graph, store or verifier for its whole life.
	err = slowLookup()
	if ctx.Err() != nil {
		err = fmt.Errorf("the tool surface was not built: %w", ctx.Err())
	}
	if err != nil {
		native.Close()
		if mc != nil {
			_ = mc.Close()
		}
		_ = core.plugins.Close()
		return nil, nil, err
	}
	caps := harnessCapability{
		CodeMapConfigured: native.CodeMapConfigured(),
		DocLookup:         docLookupAvailable(core.fetch, core.mcp),
	}
	if subsystems != nil {
		caps.Areas = subsystems.Areas()
	}
	// The manager spawns server subprocesses lazily and keeps them for the
	// life of the process. Close lives on the plugin kernel — the one place
	// every tool surface passes through — so servers die with their harness
	// instead of outliving it. CloseAll existed and was tested, but nothing
	// ever called it until this teardown was registered.
	onProcessExit(func() {
		native.Close()
		if mc != nil {
			_ = mc.Close()
		}
		_ = core.plugins.Close()
	})
	rememberHarness(pipeline, subRunner, caps, core)
	return native, pipeline, nil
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
func buildMCP(ctx context.Context, reg *flags.Registry, root string) (*mcp.Manager, error) {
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
	// Discover reads declaration files and plugin manifests; servers connect
	// lazily, later, on their own contexts.
	if err := mgr.Discover(ctx, mcp.ConfigSource{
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
func listTools(ctx context.Context, out io.Writer, reg *flags.Registry) error {
	catalog, err := toolCatalog(ctx, reg)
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
func toolCatalog(ctx context.Context, reg *flags.Registry) ([]toolCatalogEntry, error) {
	_, pipeline, err := agentTools(ctx, reg, nil, "")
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
func toolsCommand(ctx context.Context, out io.Writer, reg *flags.Registry, args []string) error {
	switch {
	case len(args) == 0:
		return listTools(ctx, out, reg)
	case len(args) == 1 && args[0] == "--json":
		catalog, err := toolCatalog(ctx, reg)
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
func callTool(ctx context.Context, out io.Writer, notes io.Writer, scrubber *credentials.Scrubber, pipeline *tools.Registry, args []string) error {
	return callToolWithPreflight(ctx, out, notes, scrubber, nil, pipeline, args, false)
}

// callCLITool runs one tool for the one-shot `manvi tool` CLI command.
//
// Because each CLI process starts with a fresh in-memory MCP listing cache,
// direct `manvi tool mcp_call_tool` calls preflight `mcp_list_tools` on the
// same pipeline for dynamic servers before invoking `mcp_call_tool`.
// Long-lived sessions (agent, TUI `/tool`, ACP, serve) use callTool directly
// and keep requiring an explicit `mcp_list_tools` call.
func callCLITool(ctx context.Context, out io.Writer, notes io.Writer, scrubber *credentials.Scrubber, native *devcouncil.Registry, pipeline *tools.Registry, args []string) error {
	return callToolWithPreflight(ctx, out, notes, scrubber, native, pipeline, args, true)
}

type toolArgs struct {
	name    string
	payload string
}

func parseToolArgs(args []string) (toolArgs, error) {
	if len(args) == 0 {
		return toolArgs{}, errors.New(toolUsage)
	}
	payload, err := toolPayload(args[1:])
	if err != nil {
		return toolArgs{}, err
	}
	if err := checkToolPayload(payload); err != nil {
		return toolArgs{}, err
	}
	return toolArgs{
		name:    args[0],
		payload: payload,
	}, nil
}

func callToolWithPreflight(ctx context.Context, out io.Writer, notes io.Writer, scrubber *credentials.Scrubber, native *devcouncil.Registry, pipeline *tools.Registry, args []string, preflightMCP bool) error {
	parsed, err := parseToolArgs(args)
	if err != nil {
		return err
	}
	if !pipeline.Has(parsed.name) {
		return fmt.Errorf("no native tool %q (see: manvi tools)", parsed.name)
	}
	return runParsedTool(ctx, out, notes, scrubber, native, pipeline, parsed, preflightMCP)
}

func runParsedTool(ctx context.Context, out io.Writer, notes io.Writer, scrubber *credentials.Scrubber, native *devcouncil.Registry, pipeline *tools.Registry, parsed toolArgs, preflightMCP bool) error {
	if scrubber == nil {
		scrubber = newArmedScrubber(nil)
	}
	if preflightMCP && parsed.name == "mcp_call_tool" && pipeline.Has("mcp_list_tools") {
		if err := preflightCLIMCPCall(ctx, out, notes, scrubber, native, pipeline, parsed.payload); err != nil {
			return err
		}
	}

	result := pipeline.Run(ctx, tools.Call{
		ID: "cli", Name: parsed.name, Arguments: json.RawMessage(parsed.payload),
	})

	// A tool result is file contents, grep hits, or a command's stdout: bytes
	// this harness did not write, going to a terminal that executes control
	// sequences rather than showing them. It was printed verbatim, so a file
	// holding "\x1b[2J\x1b[1;1H" cleared the operator's screen and could redraw
	// a prompt over it — the exact scenario Sanitize's doc names, on the one
	// command that echoes untrusted bytes most directly.
	text := ui.CleanText(scrubber, result.Text)

	if result.IsError {
		_, _ = fmt.Fprintln(out, text)
		return errors.New("tool reported an error")
	}
	_, _ = fmt.Fprintln(out, text)
	if result.GrantID != "" && notes != nil {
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

// preflightCLIMCPCall primes the one-shot CLI process's MCP tool cache by
// running mcp_list_tools on the same pipeline before mcp_call_tool. It skips
// preflight when the payload is malformed, names an empty/invalid server or
// tool, carries invalid arguments, or targets a server whose tools already
// resolve from an authorized static plugin manifest.
func preflightCLIMCPCall(ctx context.Context, out io.Writer, notes io.Writer, scrubber *credentials.Scrubber, native *devcouncil.Registry, pipeline *tools.Registry, payload string) error {
	serverName, ok := parseMCPCallPreflightServer(payload)
	if !ok {
		return nil
	}
	if native != nil && native.HasStaticMCPTools(serverName) {
		return nil
	}
	preflightArgs, err := json.Marshal(struct {
		ServerName     string `json:"server_name"`
		IncludeSchemas bool   `json:"include_schemas"`
	}{
		ServerName:     serverName,
		IncludeSchemas: true,
	})
	if err != nil {
		return err
	}
	preflight := pipeline.Run(ctx, tools.Call{
		ID:        "cli-preflight",
		Name:      "mcp_list_tools",
		Arguments: preflightArgs,
	})
	if preflight.IsError {
		_, _ = fmt.Fprintln(out, ui.CleanText(scrubber, preflight.Text))
		return errors.New("tool reported an error")
	}
	if preflight.GrantID != "" && notes != nil {
		_, _ = fmt.Fprintf(notes, "\n(allowed by %s from %s — not a clean pass)\n",
			preflight.GrantID, preflight.GrantedBy)
	}
	return nil
}

// parseMCPCallPreflightServer validates the mcp_call_tool payload using the
// same structural checks as mcpCallTool so malformed requests reach
// mcp_call_tool validation without starting an MCP server.
func parseMCPCallPreflightServer(payload string) (string, bool) {
	raw := bytes.TrimSpace([]byte(payload))
	if len(raw) == 0 {
		return "", false
	}
	if _, err := schemaval.DecodeStrictJSONValue(raw); err != nil {
		return "", false
	}
	var args struct {
		ServerName string          `json:"server_name"`
		ToolName   string          `json:"tool_name"`
		Arguments  json.RawMessage `json:"arguments"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return "", false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", false
	}
	if strings.TrimSpace(args.ServerName) == "" || strings.TrimSpace(args.ToolName) == "" {
		return "", false
	}
	if err := mcp.ValidateServerName(args.ServerName); err != nil {
		return "", false
	}
	if err := mcp.ValidateToolName(args.ToolName); err != nil {
		return "", false
	}
	if !validMCPCallArguments(args.Arguments) {
		return "", false
	}
	return args.ServerName, true
}

func validMCPCallArguments(raw json.RawMessage) bool {
	rawArgs := bytes.TrimSpace(raw)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		return true
	}
	if rawArgs[0] == '"' {
		var inner string
		if err := json.Unmarshal(rawArgs, &inner); err != nil {
			return false
		}
		innerTrimmed := strings.TrimSpace(inner)
		if innerTrimmed == "" || innerTrimmed == "null" || innerTrimmed[0] != '{' {
			return false
		}
		rawArgs = []byte(innerTrimmed)
	}
	if rawArgs[0] != '{' {
		return false
	}
	val, err := schemaval.DecodeStrictJSONValue(rawArgs)
	if err != nil {
		return false
	}
	toolArgs, ok := val.(map[string]any)
	return ok && toolArgs != nil
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	return s
}
