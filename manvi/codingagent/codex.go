// Package codingagent adapts managed coding-provider protocols. It never infers
// permission from terminal text or retries a provider response after uncertainty.
package codingagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const MaxFrameBytes = 1024 * 1024

// Options contains host-selected settings. Program is an absolute executable
// path or a name resolved through the host PATH. Bypass is explicit for this connection and is never inferred from defaults.
type Options struct {
	// Provider names the managed adapter this run asked for. It is carried in
	// Options rather than as a second factory argument so that a host which
	// forgets to route on it fails to compile against the adapters, instead of
	// handing one provider's stream to another's reader.
	Provider           string
	Program, Cwd, Mode string
	AcknowledgeBypass  bool
	// Resume, when set, continues a provider session this host already
	// recorded. The new process still accepts exactly one turn. Callers pass
	// the id the adapter stored, never a value a renderer invented.
	Resume string
	// McpServers configures explicit stdio MCP servers for providers (such as
	// `agy acp --include-default-customizations=false`) that accept per-session
	// MCP definitions during session creation and resumption.
	McpServers []McpServer
	// MaxTurns caps the number of agentic turns for managed Claude and Codex runs.
	// For Claude, zero uses DefaultClaudeMaxTurns and values above MaxClaudeTurnsBound are rejected.
	MaxTurns int
	// MaxBudgetUSD caps USD spend for managed Claude runs.
	// Zero uses DefaultClaudeMaxBudgetUSD; values above MaxClaudeBudgetUSDBound are rejected.
	MaxBudgetUSD float64
	// ExtraEnv appends or overrides environment variables on the spawned managed
	// provider process (e.g. attenuated WAYLODE_BUDGET_ENVELOPE).
	ExtraEnv []string
	// GitHooksPath, when set, injects core.hooksPath into the child process via
	// GIT_CONFIG_COUNT after agentEnv scrubs inherited GIT_CONFIG_* variables,
	// enabling session-scoped pre-push collision hooks without mutating .git/config.
	GitHooksPath string
	// Model optionally pins the LLM model for managed Claude (`--model`),
	// Codex (`-c model=...` and `thread/start` `model`), and native "manvi"
	// runs; BaseURL optionally pins the local/custom LLM endpoint for "manvi",
	// Claude (`ANTHROPIC_BASE_URL`), and Codex (`OPENAI_BASE_URL`). When
	// empty, StartManvi discovers a runnable local server via local.Scan and
	// capability probing, and Claude/Codex use their configured default model.
	Model   string
	BaseURL string
	// Temperature, TopP, and Seed optionally forward sampling parameters to
	// managed provider adapters that expose matching configuration knobs.
	Temperature *float64
	TopP        *float64
	Seed        *int
	// OnChildPGID, when set, is invoked when a managed worker spawns (active=true)
	// or reaps (active=false) a child command process group (such as
	// devcouncil_exec_command) so the host can register/unregister that PGID
	// with memguard alongside the worker's own PGID.
	OnChildPGID func(pgid int, active bool) `json:"-"`
	// BindParentDeath, when true on Linux, binds the spawned provider process to
	// parent exit via PR_SET_PDEATHSIG (SIGKILL) on a locked OS thread so an
	// unexpected crash of the per-run supervisor shim never orphans the provider.
	BindParentDeath bool
}

// McpEnvVar is a single environment variable passed to an explicit ACP MCP server.
type McpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// McpServer describes a stdio MCP server passed in ACP `session/new` or `session/resume`.
type McpServer struct {
	Name    string      `json:"name"`
	Command string      `json:"command"`
	Args    []string    `json:"args"`
	Env     []McpEnvVar `json:"env"`
}

// ManagedProviders are the providers with a managed adapter in this package.
// The workbench gates on this list; a provider absent from it has a terminal
// lane and no managed one.
var ManagedProviders = []string{"codex", "claude", "agy", "manvi"}

// IsManagedProvider reports whether a stored run's provider has an adapter.
func IsManagedProvider(provider string) bool {
	for _, known := range ManagedProviders {
		if known == provider {
			return true
		}
	}
	return false
}

type Sandbox struct {
	Type                string   `json:"type"`
	NetworkAccess       bool     `json:"networkAccess"`
	WritableRoots       []string `json:"writableRoots,omitempty"`
	ExcludeSlashTmp     bool     `json:"excludeSlashTmp,omitempty"`
	ExcludeTmpdirEnvVar bool     `json:"excludeTmpdirEnvVar,omitempty"`
}
type Effective struct {
	ProviderUserAgent string  `json:"provider_user_agent"`
	Cwd               string  `json:"cwd"`
	ApprovalPolicy    string  `json:"approvalPolicy"`
	ApprovalsReviewer string  `json:"approvalsReviewer"`
	Sandbox           Sandbox `json:"sandbox"`
	Model             string  `json:"model"`
	ModelProvider     string  `json:"modelProvider"`
	Thread            struct {
		ID        string `json:"id"`
		Cwd       string `json:"cwd"`
		Ephemeral bool   `json:"ephemeral"`
	} `json:"thread"`
}

// clone is the copy both adapters hand out from Effective, so a caller holding
// it cannot reach the session's own slices.
func (e Effective) clone() Effective {
	e.Sandbox.WritableRoots = append([]string(nil), e.Sandbox.WritableRoots...)
	return e
}

type Request struct {
	ID, ThreadID, TurnID, Kind, Payload, Digest string
	Questions                                   []Question
	ExpiresAt                                   time.Time
}
type Question struct {
	ID       string `json:"id"`
	Header   string `json:"header"`
	Question string `json:"question"`
	IsSecret bool   `json:"isSecret"`
}
type Response struct {
	Decision string
	Answers  map[string][]string
}

// Tool is one provider tool call as the host last saw it. A later event for the
// same ID replaces the row; empty fields keep what was already known. This is a
// snapshot, not a log: the host retains at most maxTools of them inside the
// same output budget as the turn text.
type Tool struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Status   string `json:"status,omitempty"`
	ParentID string `json:"parent_id,omitempty"`
	Input    string `json:"input,omitempty"`
	Output   string `json:"output,omitempty"`
}

const (
	maxTools      = 64
	maxToolInput  = 4096
	maxToolOutput = 8192
	maxOpaque     = 256
)

// BoundTool drops a tool whose id is not an opaque provider identity and caps
// the fields the record is willing to keep. A name, status, or parent that is
// not opaque is omitted rather than failing the turn.
func BoundTool(t Tool) (Tool, bool) {
	if !opaque(t.ID) {
		return Tool{}, false
	}
	t.Name = boundOpaque(t.Name)
	t.Status = boundOpaque(t.Status)
	t.ParentID = boundOpaque(t.ParentID)
	t.Input = boundText(t.Input, maxToolInput)
	t.Output = boundText(t.Output, maxToolOutput)
	return t, true
}

// BoundRenderedTool is BoundTool for a tool the adapter's seam has already
// neutralised, which a host applies as defence in depth to a tool from any
// provider. Each string may be MaxEscapeGrowth times its raw limit; Input is
// raw at the seam, so it keeps its own. A text field is cut at an escape
// boundary, an identity that is not opaque is omitted, and a tool with no valid
// ID is dropped.
func BoundRenderedTool(t Tool) (Tool, bool) {
	limit := maxOpaque * MaxEscapeGrowth
	rendered := func(s string) string {
		if s == "" || (strings.TrimSpace(s) != "" && len(s) <= limit && !strings.ContainsRune(s, '\x00')) {
			return s
		}
		return ""
	}
	if rendered(t.ID) == "" {
		return Tool{}, false
	}
	t.Name = rendered(t.Name)
	t.Status = rendered(t.Status)
	t.ParentID = rendered(t.ParentID)
	t.Input = boundText(t.Input, maxToolInput)
	t.Output = CutNeutralised(t.Output, maxToolOutput*MaxEscapeGrowth)
	return t, true
}

func boundOpaque(s string) string {
	if s == "" || opaque(s) {
		return s
	}
	return ""
}

func boundText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}

// ResourceAdvisory carries a non-terminal host resource pressure escalation
// notice surfaced mid-turn by the supervisor without terminating the turn.
type ResourceAdvisory struct {
	Tier                   string   `json:"tier"`
	Codes                  []string `json:"codes,omitempty"`
	Reasons                []string `json:"reasons,omitempty"`
	RecommendedMaxParallel int      `json:"recommended_max_parallel,omitempty"`
	RecommendedFlags       []string `json:"recommended_flags,omitempty"`
	ForgeOffloadStatus     string   `json:"forge_offload_status,omitempty"`
	Message                string   `json:"message,omitempty"`
}

// Event carries provider evidence. Status is turn completion, not task acceptance
// or process termination. A resolved callback does not prove its tool succeeded.
// Tools is the snapshot carried by this frame only; the host merges it by id.
type Event struct {
	Request                  *Request
	ResolvedID, Text, Status string
	TurnID                   string
	// CancelledID names a callback that can no longer be answered, withdrawn
	// before any answer was delivered: Claude's control_cancel_request, and, for
	// every adapter, the end of the turn or of the connection under a callback
	// still pending. The host resolves the decision row as cancelled and stops
	// awaiting a person.
	CancelledID string
	Tools       []Tool
	// ResourceAdvisory carries a non-terminal mid-turn host pressure advisory
	// injected by the supervisor on tier escalation.
	ResourceAdvisory *ResourceAdvisory
	// CostUSD carries the provider-reported cumulative turn cost in US dollars
	// when reported on a completion frame (e.g. Claude Code's total_cost_usd).
	CostUSD float64
	// PromptTokens, OutputTokens, and Steps carry provider-reported token usage
	// and step/turn counts when reported on stream or completion frames.
	PromptTokens int
	OutputTokens int
	Steps        int
	// TruncatedBySteps reports that the provider terminated the turn because it
	// hit its step/turn ceiling (e.g. Claude Code's error_max_turns).
	TruncatedBySteps bool
}

// ErrCallbackWithdrawn is returned for an answer to a callback the provider
// had already withdrawn. It is not a stale or tampered answer: the host drops
// the callback and carries on instead of failing the run.
var ErrCallbackWithdrawn = errors.New("the provider withdrew this callback before it was answered")

type pendingRequest struct {
	source Request
	wireID json.RawMessage
	method string
	sent   bool
}

// Codex owns one ephemeral thread and one turn. Operations serialize; Close can
// interrupt a blocked read. Persist a human decision and consume its durable host
// claim before Respond. This in-memory one-use guard supplements that transaction.
type Codex struct {
	mu           sync.Mutex
	options      Options
	initializing bool
	ready        bool
	wire         *connection
	effective    Effective
	turnID       string
	// prior is the ids of the turns this session finished before turnID, at most
	// 1+MaxContinuations of them.
	prior        map[string]bool
	started      bool
	finished     bool
	queue        []packet
	deferred     []Event
	items        map[string]json.RawMessage
	pending      map[string]*pendingRequest
	seen         map[string]bool
	withdrawn    withdrawnIDs
	requestCount int
	// Per-turn usage and step accumulators populated from stream notifications.
	promptTokens int
	outputTokens int
	steps        int
	// ledger counts turns and gates ContinueTurn; see continue.go.
	ledger turnLedger
}

// codexArgs is the bare app-server launch line.
//
// No `--listen stdio://`. Codex carried that flag when this adapter was
// written; codex-cli 0.153.4 no longer accepts it, and rather than failing it
// exits 0 having written nothing — so the session ended immediately and the
// run reported only "managed provider connection ended", naming no cause.
// stdio is the default, and asking for it by name is what broke.
func codexArgs() []string { return []string{"app-server"} }

// codexLaunchArgs builds the app-server CLI arguments, adding `-c` TOML config
// overrides for any explicit stdio MCP servers so managed Codex runs receive
// the same Waylode/DevMap/DevCouncil tool surface as managed Claude and Agy.
func codexLaunchArgs(servers []McpServer) ([]string, error) {
	if len(servers) == 0 {
		return codexArgs(), nil
	}
	normalized, err := normalizeMcpServers("Codex", servers)
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, 1+len(normalized)*6)
	for _, srv := range normalized {
		key := codexTOMLKey(srv.Name)
		args = append(args,
			"-c", fmt.Sprintf("mcp_servers.%s.command=%s", key, codexTOMLString(srv.Command)),
			"-c", fmt.Sprintf("mcp_servers.%s.args=%s", key, codexTOMLStringArray(srv.Args)),
		)
		if len(srv.Env) > 0 {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.env=%s", key, codexTOMLInlineEnv(srv.Env)))
		}
	}
	args = append(args, codexArgs()...)
	return args, nil
}

func codexTOMLKey(name string) string {
	if name != "" {
		bare := true
		for i := 0; i < len(name); i++ {
			c := name[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
				bare = false
				break
			}
		}
		if bare {
			return name
		}
	}
	return codexTOMLString(name)
}

func codexTOMLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func codexTOMLStringArray(items []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(codexTOMLString(item))
	}
	b.WriteByte(']')
	return b.String()
}

func codexTOMLInlineEnv(env []McpEnvVar) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, ev := range env {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(codexTOMLKey(ev.Name))
		b.WriteString(" = ")
		b.WriteString(codexTOMLString(ev.Value))
	}
	b.WriteByte('}')
	return b.String()
}

// StartCodex starts only the stdio process. The owner records its OS process
// identity before Initialize negotiates the provider thread or StartTurn sends work.
func StartCodex(ctx context.Context, options Options) (*Codex, error) {
	args, err := codexLaunchArgsForOptions(options)
	if err != nil {
		return nil, beforeStart(err)
	}
	return startCodex(ctx, options, args)
}

func codexLaunchArgsForOptions(options Options) ([]string, error) {
	base, err := codexLaunchArgs(options.McpServers)
	if err != nil {
		return nil, err
	}
	if options.MaxTurns < 0 {
		return nil, fmt.Errorf("managed Codex max_turns %d must be non-negative", options.MaxTurns)
	}
	var prefix []string
	if model := strings.TrimSpace(options.Model); model != "" {
		if !opaque(model) || strings.HasPrefix(model, "-") {
			return nil, errors.New("managed Codex model must be a non-empty opaque identifier")
		}
		prefix = append(prefix, "-c", fmt.Sprintf("model=%s", codexTOMLString(model)))
	}
	// MaxTurns is not forwarded: Codex has no such setting, and since 0.180.0 it
	// exits on an unknown -c key.
	if baseURL := strings.TrimSpace(options.BaseURL); baseURL != "" {
		// A provider of its own, because the built-in one requires an OpenAI login.
		prefix = append(prefix,
			"-c", fmt.Sprintf(`model_providers.manvi_endpoint={name = "manvi_endpoint", base_url = %s, wire_api = "responses"}`, codexTOMLString(baseURL)),
			"-c", `model_provider="manvi_endpoint"`)
	}
	if len(prefix) == 0 {
		return base, nil
	}
	args := make([]string, 0, len(prefix)+len(base))
	args = append(args, prefix...)
	args = append(args, base...)
	return args, nil
}

func codexExtraEnv(options Options) []string {
	baseURL := strings.TrimSpace(options.BaseURL)
	if baseURL == "" {
		return options.ExtraEnv
	}
	out := append([]string(nil), options.ExtraEnv...)
	for _, kv := range out {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.EqualFold(strings.TrimSpace(k), "OPENAI_BASE_URL") {
			return out
		}
	}
	return append(out, "OPENAI_BASE_URL="+baseURL)
}
func openCodex(ctx context.Context, options Options, args []string) (*Codex, error) {
	s, err := startCodex(ctx, options, args)
	if err != nil {
		return nil, err
	}
	if err := s.Initialize(ctx); err != nil {
		_, closeErr := s.Close()
		return nil, errors.Join(err, closeErr)
	}
	return s, nil
}
func startCodex(ctx context.Context, options Options, args []string) (*Codex, error) {
	if len(options.McpServers) > 0 {
		mcpServers, err := normalizeMcpServers("Codex", options.McpServers)
		if err != nil {
			return nil, beforeStart(err)
		}
		options.McpServers = mcpServers
	}
	program, err := exec.LookPath(options.Program)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve managed Codex executable: %w", err))
	}
	options.Program = program
	if !filepath.IsAbs(program) || !filepath.IsAbs(options.Cwd) || strings.ContainsAny(program+options.Cwd, "\x00\r\n") {
		return nil, beforeStart(errors.New("managed Codex requires an absolute executable and checkout path"))
	}
	cwd, err := filepath.EvalSymlinks(options.Cwd)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve managed checkout: %w", err))
	}
	options.Cwd = cwd
	if _, _, _, err := policy(options); err != nil {
		return nil, beforeStart(err)
	}
	wire, err := startConnectionWithExtraEnvHooksAndContainment(ctx, program, args, cwd, codexExtraEnv(options), options.GitHooksPath, options.BindParentDeath, validateCodexFrame)
	if err != nil {
		return nil, err
	}
	return &Codex{wire: wire, options: options, items: make(map[string]json.RawMessage), pending: make(map[string]*pendingRequest), seen: make(map[string]bool)}, nil
}
func (s *Codex) Initialize(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initializing {
		return errors.New("provider initialization is already consumed")
	}
	s.initializing = true
	options := s.options
	sandbox, approval, reviewer, err := policy(options)
	if err != nil {
		return err
	}
	ready, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	init := json.RawMessage(`{"clientInfo":{"name":"manvi_waylode","version":"1"},"capabilities":{"experimentalApi":false}}`)
	initialized, err := s.call(ready, "initialize", init)
	if err != nil {
		return err
	}
	var identity struct {
		UserAgent string `json:"userAgent"`
	}
	if json.Unmarshal(initialized, &identity) != nil || !opaque(identity.UserAgent) {
		return errors.New("Codex omitted its initialized provider identity")
	}
	s.effective.ProviderUserAgent = identity.UserAgent
	if err = s.wire.send(ready, packet{Method: "initialized", Params: json.RawMessage(`{}`)}); err != nil {
		return err
	}
	var params []byte
	method := "thread/start"
	requestedModel := strings.TrimSpace(options.Model)
	if opaque(options.Resume) {
		// A resumed thread is the one the previous process stored. Do not send
		// ephemeral:true: that would ask Codex to mint a new thread.
		method = "thread/resume"
		params, err = json.Marshal(struct {
			ThreadID string `json:"threadId"`
			Cwd      string `json:"cwd"`
			Approval string `json:"approvalPolicy"`
			Reviewer string `json:"approvalsReviewer"`
			Sandbox  string `json:"sandbox"`
			Model    string `json:"model,omitempty"`
		}{options.Resume, options.Cwd, approval, reviewer, sandbox, requestedModel})
	} else {
		params, err = json.Marshal(struct {
			Cwd       string `json:"cwd"`
			Approval  string `json:"approvalPolicy"`
			Reviewer  string `json:"approvalsReviewer"`
			Sandbox   string `json:"sandbox"`
			Ephemeral bool   `json:"ephemeral"`
			Model     string `json:"model,omitempty"`
		}{options.Cwd, approval, reviewer, sandbox, true, requestedModel})
	}
	if err != nil {
		return err
	}
	result, err := s.call(ready, method, params)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(result, &s.effective); err != nil {
		return errors.New("invalid Codex thread configuration")
	}
	if err = s.verify(options, sandbox, approval, reviewer); err != nil {
		return err
	}
	s.ready = true
	return nil
}
func policy(o Options) (string, string, string, error) {
	if (o.Mode == "bypass") != o.AcknowledgeBypass {
		return "", "", "", errors.New("bypass requires acknowledgment for this managed attempt only")
	}
	switch o.Mode {
	case "inspect":
		return "read-only", "never", "user", nil
	case "ask":
		return "read-only", "on-request", "user", nil
	case "edit":
		return "workspace-write", "on-request", "user", nil
	case "preapproved":
		return "workspace-write", "never", "user", nil
	case "auto_review":
		return "workspace-write", "on-request", "auto_review", nil
	case "bypass":
		return "danger-full-access", "never", "user", nil
	default:
		return "", "", "", errors.New("unsupported managed Codex permission mode")
	}
}
func (s *Codex) verify(o Options, sandbox, approval, reviewer string) error {
	e := s.effective
	actual, err := filepath.EvalSymlinks(e.Cwd)
	threadRoot, threadErr := filepath.EvalSymlinks(e.Thread.Cwd)
	resumed := opaque(o.Resume)
	threadOK := opaque(e.Thread.ID) && e.Thread.Ephemeral
	if resumed {
		threadOK = e.Thread.ID == o.Resume && !e.Thread.Ephemeral
	}
	if err != nil || threadErr != nil || actual != o.Cwd || threadRoot != o.Cwd || !threadOK || !opaque(e.Model) || !opaque(e.ModelProvider) || e.ApprovalPolicy != approval || e.ApprovalsReviewer != reviewer {
		return errors.New("Codex effective thread, checkout or approval settings differ from the requested run")
	}
	if requestedModel := strings.TrimSpace(o.Model); requestedModel != "" && e.Model != requestedModel {
		return fmt.Errorf("Codex effective model %q differs from requested model %q", e.Model, requestedModel)
	}
	expected := map[string]string{"read-only": "readOnly", "workspace-write": "workspaceWrite", "danger-full-access": "dangerFullAccess"}[sandbox]
	if e.Sandbox.Type != expected || (sandbox != "danger-full-access" && e.Sandbox.NetworkAccess) || len(e.Sandbox.WritableRoots) > 32 {
		return errors.New("Codex effective sandbox widens the requested managed run")
	}
	for _, root := range e.Sandbox.WritableRoots {
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil || resolved != o.Cwd {
			return errors.New("Codex configured extra writable roots outside the selected checkout")
		}
	}
	return nil
}
func (s *Codex) PID() int { return s.wire.pid }

// Done is closed when the provider process has exited and been reaped. A run
// parked between turns reads no frames, so this is how it learns the process is
// gone.
func (s *Codex) Done() <-chan struct{} { return s.wire.done }
func (s *Codex) Effective() Effective {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return Effective{}
	}
	return s.effective.clone()
}
func (s *Codex) Close() (Exit, error) {
	// Before the wire is closed, and without s.mu, which a blocked read holds:
	// a ContinueTurn that raced this Close must still refuse.
	s.ledger.closed.Store(true)
	return s.wire.close()
}

func (s *Codex) StartTurn(ctx context.Context, brief string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready || s.started || strings.TrimSpace(brief) == "" || len(brief) > 128*1024 {
		return errors.New("a managed connection accepts one bounded, nonblank task brief")
	}
	s.started = true // Uncertain send can never become a second model turn.
	s.ledger.turns = 1
	return s.startTurn(ctx, brief)
}

// startTurn sends `turn/start` on the session's thread and adopts the turn id
// the provider answers with. The first turn and every follow-up take this path.
func (s *Codex) startTurn(ctx context.Context, text string) error {
	input, err := json.Marshal(struct {
		ThreadID string `json:"threadId"`
		Input    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"input"`
	}{s.effective.Thread.ID, []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{"text", text}}})
	if err != nil {
		return err
	}
	reply, err := s.call(ctx, "turn/start", input)
	if err != nil {
		return err
	}
	var result struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(reply, &result) != nil || !opaque(result.Turn.ID) {
		return errors.New("Codex did not return a valid turn identity")
	}
	if s.turnID != "" && s.turnID != result.Turn.ID {
		if s.prior == nil {
			s.prior = make(map[string]bool)
		}
		s.prior[s.turnID] = true
	}
	s.turnID = result.Turn.ID
	return nil
}

// ContinueTurn starts another turn on the same thread with a follow-up user
// message, once the previous turn has finished. See continue.go for the
// mechanism and the rules.
//
// Nothing is written until every precondition holds, and each failed one is a
// refusal. Once `turn/start` is written, an error that is not the provider's
// own JSON-RPC rejection is DeliveryUnresolved and halts the session. A
// rejection is an answer: the provider said it started nothing, so the session
// goes back to between turns and the follow-up may be offered again.
func (s *Codex) ContinueTurn(ctx context.Context, message string) error {
	// A read holds s.mu for as long as it blocks, and a session that is being
	// read is not between turns.
	if !s.mu.TryLock() {
		return RefuseContinue(ErrTurnInFlight)
	}
	defer s.mu.Unlock()
	// Whatever the finished turn left in the pipe or in the queue (a late usage
	// or diff notification, or what a rejected follow-up read past) is decoded
	// now, so an event with no meaning is dropped here instead of making the
	// session look busy, or being read after the new turn's id was adopted. A
	// meaningful one is parked in deferred, which backlogged still counts.
	drainErr := s.drain()
	if err := s.ledger.admit(ctx, message, s.ready, s.started, s.finished, s.backlogged(), s.wire); err != nil {
		return err
	}
	if drainErr != nil {
		// Nothing has been written. The backlog could not be read, so what the
		// last turn left is unknown and no follow-up is started on top of it.
		return RefuseContinue(fmt.Errorf("the finished turn's events could not be read: %w", drainErr))
	}
	// The turn id stays the finished turn's until the reply names the new one;
	// events of the new turn that arrive first wait in s.queue and are read
	// after it has been adopted.
	s.finished = false
	s.ledger.turns++
	if err := s.startTurn(ctx, message); err != nil {
		if errors.Is(err, ErrProviderRejected) {
			s.finished = true
			s.ledger.turns--
			return RefuseContinue(err)
		}
		s.ledger.halted = true
		return &unresolvedDelivery{cause: err}
	}
	// A fileChange the finished turn left half-reviewed belongs to that turn.
	clear(s.items)
	s.promptTokens, s.outputTokens, s.steps = 0, 0, 0
	return nil
}

// backlogged reports unread events or unanswered callbacks of the last turn.
func (s *Codex) backlogged() bool {
	if len(s.deferred) > 0 || len(s.queue) > 0 {
		return true
	}
	for _, p := range s.pending {
		if !p.sent {
			return true
		}
	}
	return false
}

// ErrProviderRejected marks a JSON-RPC error response: the provider answered
// that it did not do what was asked.
var ErrProviderRejected = errors.New("provider rejected the request")

// providerRejection keeps the message call has always produced while letting
// ContinueTurn tell an answer from a failure to get one.
type providerRejection struct{ method string }

func (e *providerRejection) Error() string {
	return fmt.Sprintf("Codex rejected %s; provider error details are not copied into logs", e.method)
}
func (e *providerRejection) Is(target error) bool { return target == ErrProviderRejected }
func (s *Codex) call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	id := s.wire.nextID()
	if err := s.wire.send(ctx, packet{ID: id, Method: method, Params: params}); err != nil {
		return nil, err
	}
	for {
		p, err := s.wire.receive(ctx)
		if err != nil {
			return nil, err
		}
		if p.Method == "" {
			if string(p.ID) != string(id) {
				return nil, errors.New("Codex returned an unrecognized response identity")
			}
			if len(p.Error) > 0 {
				return nil, &providerRejection{method: method}
			}
			if len(p.Result) == 0 {
				return nil, errors.New("Codex response has no result")
			}
			return p.Result, nil
		}
		if len(s.queue) >= 64 {
			return nil, errors.New("Codex exceeded the handshake event queue")
		}
		s.queue = append(s.queue, p)
	}
}

// Next returns the next provider event with every agent-authored string in it
// neutralised (neutraliseEvent): the one seam all of this adapter's events leave
// through, so no event-building path can bypass it.
func (s *Codex) Next(ctx context.Context) (Event, error) {
	e, err := s.next(ctx)
	return neutraliseEvent(e), err
}

func (s *Codex) next(ctx context.Context) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.deferred) > 0 {
		e := s.deferred[0]
		s.deferred = s.deferred[1:]
		return e, nil
	}
	for {
		var p packet
		if len(s.queue) > 0 {
			p = s.queue[0]
			s.queue = s.queue[1:]
		} else {
			var err error
			p, err = s.wire.receive(ctx)
			if err != nil {
				if e, ended, lerr := withdrawAtEnd(ctx, &s.deferred, s.withdrawPending); ended {
					return e, lerr
				}
				return Event{}, err
			}
		}
		e, meaningful, err := s.event(p)
		if err != nil {
			return Event{}, err
		}
		if meaningful {
			return e, nil
		}
		if err := ctx.Err(); err != nil {
			return Event{}, err
		}
	}
}
func opaque(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= maxOpaque && !strings.ContainsRune(s, '\x00')
}
func wireIdentity(id json.RawMessage) (string, error) {
	if len(id) == 0 || len(id) > 256 {
		return "", errors.New("missing or oversized provider request identity")
	}
	var str string
	if json.Unmarshal(id, &str) == nil && opaque(str) {
		return "s:" + str, nil
	}
	var n json.Number
	if json.Unmarshal(id, &n) == nil {
		if _, err := n.Int64(); err == nil {
			return "n:" + n.String(), nil
		}
	}
	return "", errors.New("unsupported provider request identity")
}
func payloadDigest(value string) string {
	h := sha256.Sum256([]byte(value))
	return hex.EncodeToString(h[:])
}

type codexTokenUsageCounts struct {
	InputTokens           int `json:"inputTokens"`
	CachedInputTokens     int `json:"cachedInputTokens"`
	OutputTokens          int `json:"outputTokens"`
	ReasoningOutputTokens int `json:"reasoningOutputTokens"`
	InputTokensSnake      int `json:"input_tokens"`
	CachedInputSnake      int `json:"cached_input_tokens"`
	OutputTokensSnake     int `json:"output_tokens"`
	ReasoningOutputSnake  int `json:"reasoning_output_tokens"`
}

func (u codexTokenUsageCounts) totals() (prompt, output int) {
	in := u.InputTokens
	if in == 0 {
		in = u.InputTokensSnake
	}
	cached := u.CachedInputTokens
	if cached == 0 {
		cached = u.CachedInputSnake
	}
	out := u.OutputTokens
	if out == 0 {
		out = u.OutputTokensSnake
	}
	reasoning := u.ReasoningOutputTokens
	if reasoning == 0 {
		reasoning = u.ReasoningOutputSnake
	}
	return in + cached, out + reasoning
}

func (s *Codex) event(p packet) (Event, bool, error) {
	var v struct {
		ThreadID   string          `json:"threadId"`
		TurnID     string          `json:"turnId"`
		ItemID     string          `json:"itemId"`
		RequestID  json.RawMessage `json:"requestId"`
		Item       json.RawMessage `json:"item"`
		Delta      string          `json:"delta"`
		TokenUsage *struct {
			Total *codexTokenUsageCounts `json:"total"`
			Last  *codexTokenUsageCounts `json:"last"`
		} `json:"tokenUsage"`
		Usage *codexTokenUsageCounts `json:"usage"`
		Turn  struct {
			ID       string                 `json:"id"`
			Status   string                 `json:"status"`
			Steps    int                    `json:"steps"`
			NumTurns int                    `json:"numTurns"`
			Turns    int                    `json:"num_turns"`
			Usage    *codexTokenUsageCounts `json:"usage"`
		} `json:"turn"`
	}
	if len(p.Params) > 0 && json.Unmarshal(p.Params, &v) != nil {
		return Event{}, false, errors.New("invalid Codex event parameters")
	}
	if v.ThreadID != "" && v.ThreadID != s.effective.Thread.ID {
		return Event{}, false, errors.New("Codex event belongs to another thread")
	}
	// A notification that names a turn this session already finished is a late
	// tail of it (a usage or diff update sent after turn/completed), not a fault
	// of the current turn. It reaches here only when it overtook the follow-up's
	// reply; its turn is over, so nothing is taken from it. A request is never
	// ignored: a server request must be answered or refused, not dropped.
	if len(p.ID) == 0 && (s.prior[v.TurnID] || s.prior[v.Turn.ID]) {
		return Event{}, false, nil
	}
	if v.TurnID != "" && v.TurnID != s.turnID {
		return Event{}, false, errors.New("Codex event belongs to another turn")
	}
	if (strings.HasPrefix(p.Method, "item/") || strings.HasPrefix(p.Method, "turn/") || p.Method == "serverRequest/resolved") && v.ThreadID != s.effective.Thread.ID {
		return Event{}, false, errors.New("Codex control event has no matching thread identity")
	}
	if p.Method == "serverRequest/resolved" {
		id, err := wireIdentity(v.RequestID)
		if err != nil {
			return Event{}, false, err
		}
		if s.withdrawn.has(id) {
			// The turn end already withdrew it and the host was told; the
			// provider's receipt for it is late, not a fault.
			return Event{}, false, nil
		}
		if s.pending[id] == nil {
			return Event{}, false, errors.New("Codex resolved an unknown callback")
		}
		delete(s.pending, id)
		return Event{ResolvedID: id}, true, nil
	}
	if len(p.ID) > 0 {
		return s.capture(p, v.ThreadID, v.TurnID, v.ItemID)
	}
	switch p.Method {
	case "thread/tokenUsage/updated":
		var u *codexTokenUsageCounts
		if v.TokenUsage != nil {
			if v.TokenUsage.Total != nil {
				u = v.TokenUsage.Total
			} else if v.TokenUsage.Last != nil {
				u = v.TokenUsage.Last
			}
		} else if v.Usage != nil {
			u = v.Usage
		}
		if u != nil {
			pt, ot := u.totals()
			if pt > s.promptTokens {
				s.promptTokens = pt
			}
			if ot > s.outputTokens {
				s.outputTokens = ot
			}
		}
		return Event{}, false, nil
	case "turn/started":
		if v.Turn.ID != s.turnID {
			return Event{}, false, errors.New("Codex started an unexpected turn")
		}
		return Event{TurnID: s.turnID}, true, nil
	case "turn/completed":
		if v.Turn.ID != s.turnID || s.finished || !s.started || (v.Turn.Status != "completed" && v.Turn.Status != "failed" && v.Turn.Status != "interrupted") {
			return Event{}, false, errors.New("invalid Codex turn completion")
		}
		s.finished = true
		s.ledger.last = v.Turn.Status
		promptTokens, outputTokens := s.promptTokens, s.outputTokens
		if u := v.Turn.Usage; u != nil {
			pt, ot := u.totals()
			if pt > promptTokens {
				promptTokens = pt
			}
			if ot > outputTokens {
				outputTokens = ot
			}
		} else if u := v.Usage; u != nil {
			pt, ot := u.totals()
			if pt > promptTokens {
				promptTokens = pt
			}
			if ot > outputTokens {
				outputTokens = ot
			}
		}
		steps := v.Turn.Steps
		if steps <= 0 {
			steps = v.Turn.NumTurns
		}
		if steps <= 0 {
			steps = v.Turn.Turns
		}
		if steps <= 0 {
			steps = s.steps
		}
		// A callback still awaiting an answer can never be answered once the
		// turn is over: each is withdrawn ahead of the status, as agy and Claude
		// do, so the host resolves its decision row.
		return leadWith(&s.deferred, append(s.withdrawPending(), Event{
			Status:       v.Turn.Status,
			PromptTokens: promptTokens,
			OutputTokens: outputTokens,
			Steps:        steps,
		})), true, nil
	case "item/started", "item/completed":
		var item struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(v.Item, &item) != nil || !opaque(item.ID) {
			return Event{}, false, errors.New("invalid Codex item")
		}
		if p.Method == "item/started" && item.Type == "fileChange" {
			if len(s.items) >= 32 || len(v.Item) > 64*1024 {
				return Event{}, false, errors.New("Codex file review exceeds the retained context budget")
			}
			s.items[item.ID] = append(json.RawMessage(nil), v.Item...)
		}
		if p.Method == "item/completed" {
			delete(s.items, item.ID)
			s.steps++
			// A completed agent message is the turn's text. It is not also a
			// tool row, and neither is each outputDelta below.
			if item.Type == "agentMessage" {
				return Event{Text: item.Text}, true, nil
			}
		}
		var described struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(v.Item, &described)
		status := described.Status
		if !opaque(status) {
			if p.Method == "item/completed" {
				status = "completed"
			} else {
				status = "started"
			}
		}
		tool, ok := BoundTool(Tool{ID: item.ID, Name: item.Type, Status: status, Input: string(v.Item)})
		if !ok {
			return Event{}, false, nil
		}
		return Event{Tools: []Tool{tool}}, true, nil
	case "item/commandExecution/outputDelta":
		return Event{Text: v.Delta}, true, nil
	}
	return Event{}, false, nil
}

// capture turns a server request into a durable, one-use callback.
//
// Whether the method is one this adapter can answer is decided before whether
// the request belongs to the active turn. The refusal is what the host records
// as the run's reason, and most callbacks Codex can send that are not handled
// here — MCP elicitation, dynamic tool calls, account refresh, the legacy
// approvals — carry no itemId or no threadId. Checked the other way round,
// every one of them was reported as "no matching active turn", which names
// neither what the agent asked nor why nobody answered.
func (s *Codex) capture(p packet, thread, turn, item string) (Event, bool, error) {
	r := Request{ThreadID: thread, TurnID: turn, Kind: "permission", ExpiresAt: callbackDeadline(5 * time.Minute)}
	var extra json.RawMessage
	switch p.Method {
	case "item/commandExecution/requestApproval":
		var pms struct {
			Command *string         `json:"command"`
			Network json.RawMessage `json:"networkApprovalContext"`
		}
		if json.Unmarshal(p.Params, &pms) != nil || (pms.Command == nil && (len(pms.Network) == 0 || string(pms.Network) == "null")) {
			return Event{}, false, errors.New("Codex approval omits its reviewable action")
		}
	case "item/fileChange/requestApproval":
		var pms struct {
			GrantRoot *string `json:"grantRoot"`
		}
		if json.Unmarshal(p.Params, &pms) != nil {
			return Event{}, false, errors.New("invalid file request")
		}
		if pms.GrantRoot != nil {
			return Event{}, false, errors.New("session-wide file grants are unsupported; use the provider terminal")
		}
		extra = s.items[item]
		if len(extra) == 0 {
			return Event{}, false, errors.New("Codex file approval has no complete proposed changes")
		}
	case "item/tool/requestUserInput":
		r.Kind = "question"
		var pms struct {
			Questions      []Question `json:"questions"`
			AutoResolution *uint64    `json:"autoResolutionMs"`
		}
		if json.Unmarshal(p.Params, &pms) != nil || len(pms.Questions) == 0 || len(pms.Questions) > 3 {
			return Event{}, false, errors.New("unsupported Codex question set")
		}
		ids := make(map[string]bool)
		for _, q := range pms.Questions {
			if !opaque(q.ID) || q.IsSecret || ids[q.ID] {
				return Event{}, false, errors.New("secret or duplicate questions require the provider terminal")
			}
			ids[q.ID] = true
		}
		r.Questions = pms.Questions
		if pms.AutoResolution != nil && *pms.AutoResolution < 300000 {
			r.ExpiresAt = callbackDeadline(time.Duration(*pms.AutoResolution) * time.Millisecond)
		}
	default:
		return Event{}, false, fmt.Errorf("unsupported Codex callback %q; no response was granted", p.Method)
	}
	if !s.started || s.finished || thread != s.effective.Thread.ID || turn != s.turnID || !opaque(item) {
		return Event{}, false, errors.New("Codex callback has no matching active turn")
	}
	id, err := wireIdentity(p.ID)
	if err != nil {
		return Event{}, false, err
	}
	if s.seen[id] || len(s.pending) >= maxPendingCallbacks || s.requestCount >= maxRunCallbacks {
		return Event{}, false, errors.New("Codex callback is duplicated or exceeds the run budget")
	}
	r.ID = id
	payload, err := json.Marshal(struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Item   json.RawMessage `json:"item,omitempty"`
	}{p.Method, p.Params, extra})
	if err != nil || len(payload) > 65536 {
		return Event{}, false, errors.New("complete Codex approval payload exceeds 64 KiB")
	}
	r.Payload = string(payload)
	r.Digest = payloadDigest(r.Payload)
	retained := r
	retained.Questions = append([]Question(nil), r.Questions...)
	s.pending[id] = &pendingRequest{source: retained, wireID: append(json.RawMessage(nil), p.ID...), method: p.Method}
	s.seen[id] = true
	s.requestCount++
	return Event{Request: &r}, true, nil
}

// ValidateResponse checks the complete response before the host consumes its
// durable delivery claim. It observes already-buffered control events; remote
// resolution can still race the eventual write, so Respond repeats the check.
func (s *Codex) ValidateResponse(request Request, response Response) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.drain(); err != nil {
		return err
	}
	_, err := s.response(request, response)
	return err
}
func (s *Codex) drain() error {
	return drainBacklog("Codex", s.wire, &s.queue, &s.deferred,
		func(next wireRead) packet { return next.value }, s.event)
}

// withdrawPending forgets every unanswered callback and returns one CancelledID
// event for each, in a stable order.
func (s *Codex) withdrawPending() []Event {
	var ids []string
	for id, p := range s.pending {
		if !p.sent {
			ids = append(ids, id)
			delete(s.pending, id)
		}
	}
	return s.withdrawn.withdrawalEvents(ids)
}
func (s *Codex) response(request Request, response Response) (json.RawMessage, error) {
	if s.withdrawn.has(request.ID) {
		return nil, ErrCallbackWithdrawn
	}
	p := s.pending[request.ID]
	if p == nil || callbackStale(request, p.source, p.sent, s.finished) {
		return nil, errors.New("Codex callback is stale, changed or already consumed")
	}
	var raw json.RawMessage
	if p.source.Kind == "permission" {
		if len(response.Answers) > 0 || (response.Decision != "allow_once" && response.Decision != "deny") {
			return nil, errors.New("choose a one-time approval or denial")
		}
		choice := "decline"
		if response.Decision == "allow_once" {
			choice = "accept"
		}
		raw = []byte(`{"decision":"` + choice + `"}`)
	} else {
		answers := make(map[string]struct {
			Answers []string `json:"answers"`
		})
		if response.Decision == "answer" {
			if len(response.Answers) != len(p.source.Questions) {
				return nil, errors.New("answer every captured question by its identity")
			}
			for _, q := range p.source.Questions {
				a := response.Answers[q.ID]
				if len(a) != 1 || strings.TrimSpace(a[0]) == "" || len(a[0]) > 16384 {
					return nil, errors.New("question answer is missing or exceeds its limit")
				}
				answers[q.ID] = struct {
					Answers []string `json:"answers"`
				}{a}
			}
		} else if response.Decision != "deny" || len(response.Answers) > 0 {
			return nil, errors.New("a question accepts answers or denial, not permission")
		}
		encoded, err := json.Marshal(struct {
			Answers map[string]struct {
				Answers []string `json:"answers"`
			} `json:"answers"`
		}{answers})
		if err != nil {
			return nil, err
		}
		raw = encoded
	}
	return raw, nil
}
func (s *Codex) Respond(ctx context.Context, request Request, response Response) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.drain(); err != nil {
		return err
	}
	raw, err := s.response(request, response)
	if err != nil {
		return err
	}
	p := s.pending[request.ID]
	if p == nil {
		return errors.New("Codex callback is stale, changed or already consumed")
	}
	p.sent = true // Consume before writing; even a failed/partial write must not retry.
	return s.wire.send(ctx, packet{ID: p.wireID, Result: raw})
}
