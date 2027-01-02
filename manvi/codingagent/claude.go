package codingagent

// Claude Code's managed adapter.
//
// The protocol is Claude Code's `stream-json` transport, verified against the
// installed CLI (2.1.278) rather than transcribed from documentation. Three
// facts about it shape everything below, and each one is a trap:
//
//   - **The host must write first.** The CLI emits nothing — not even its
//     `system/init` frame — until it has read a line from stdin. A driver that
//     waits for init before speaking deadlocks with no error on either side.
//
//   - **`--permission-prompt-tool stdio` is what creates an approval surface.**
//     `--permission-prompts host` alone does not: without the prompt tool every
//     `ask` decision silently becomes an automatic *deny*, reported only as a
//     `system/permission_denied` frame. A managed run that looked like it was
//     enforcing approvals would in fact be refusing everything.
//
//   - **`system/init` only arrives once a turn has begun**, which is after the
//     host has to publish the run's effective configuration. So the settings
//     that decide what this run may do are taken from the `initialize`
//     control_response, which is available before the turn, and `system/init`
//     is re-checked against them when it does arrive.
//
// Claude Code sandbox ownership and `Effective.Sandbox` are resolved before
// handshake from lane-scoped `--settings`, Claude's user/seat `settings.json`
// (`sandbox.enabled`), or an outer container boundary. Seatbelt/bwrap is never
// nested around Claude: either Claude owns its Bash sandbox or the outer
// container owns isolation, and an uncontained run still reports `"none"`.
import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// Budgets mirror the Codex adapter: the same run is being protected, and a
// second set of numbers for the same risk would only drift.
const (
	claudeHandshake   = 30 * time.Second
	claudeMaxPending  = maxPendingCallbacks
	claudeMaxRequests = maxRunCallbacks
	claudeMaxQueue    = 512

	// The build probe is bounded by its own deadline and then by how long a
	// descendant may keep the stdout pipe open after the process is gone.
	claudeProbeTimeout   = 10 * time.Second
	claudeProbeWaitDelay = 2 * time.Second

	// Safe defaults and hard upper bounds for managed Claude CLI execution caps.
	DefaultClaudeMaxTurns     = 50
	MaxClaudeTurnsBound       = 200
	DefaultClaudeMaxBudgetUSD = 10.0
	MaxClaudeBudgetUSDBound   = 100.0
)

type claudePending struct {
	source       Request
	requestID    string
	sent         bool
	kind         string // "", "approval", "ask_user_question", "elicitation_form"
	rawInput     json.RawMessage
	questionKeys []string
	elicitTypes  []string
}

// Claude owns one session and one turn. Operations serialize; Close can
// interrupt a blocked read. Persist a human decision and consume its durable
// host claim before Respond; the one-use guard here supplements that
// transaction, it does not replace it.
type Claude struct {
	mu             sync.Mutex
	options        Options
	initializing   bool
	ready          bool
	wire           *connection
	effective      Effective
	sandbox        Sandbox
	sandboxOwner   sandbox.SandboxOwner
	sessionID      string
	turnID         string
	build          string
	reported       string
	started        bool
	finished       bool
	sawText        bool
	sawInit        bool
	queue          [][]byte
	deferred       []Event
	pending        map[string]*claudePending
	withdrawn      withdrawnIDs
	seen           map[string]bool
	requestCount   int
	promptTokens   int
	outputTokens   int
	assistantTurns int
	// ledger counts turns and gates ContinueTurn; see continue.go.
	ledger turnLedger
}

// StartClaude starts only the stdio process. The owner records its OS process
// identity before Initialize negotiates the session or StartTurn sends work.
func StartClaude(ctx context.Context, options Options) (*Claude, error) {
	return startClaude(ctx, options, claudeArgs)
}

// claudePolicy maps a managed permission mode onto the CLI's own vocabulary,
// and onto what the CLI then *reports* being in — which is not always the same
// word. `manual` is reported as `default`; verified against 2.1.278 for all six.
func claudePolicy(o Options) (flag string, reported string, err error) {
	if (o.Mode == "bypass") != o.AcknowledgeBypass {
		return "", "", errors.New("bypass requires acknowledgment for this managed attempt only")
	}
	switch o.Mode {
	case "inspect":
		return "plan", "plan", nil
	case "ask":
		return "manual", "default", nil
	case "edit":
		return "acceptEdits", "acceptEdits", nil
	case "preapproved":
		return "dontAsk", "dontAsk", nil
	case "auto_review":
		return "auto", "auto", nil
	case "bypass":
		return "bypassPermissions", "bypassPermissions", nil
	default:
		return "", "", errors.New("unsupported managed Claude permission mode")
	}
}

// claudeBuild identifies the executable about to be started.
//
// Needed before the turn because the host records a run's effective
// configuration once and the store then holds it immutable, while the CLI only
// publishes its build on `system/init` — a frame that does not exist until a
// turn is running. So the build is read from the binary itself, and the live
// session's own `system/init` is checked against it later: if the process that
// answered is not the build that was recorded, the run fails rather than
// carrying a configuration describing something else.
func claudeBuild(ctx context.Context, program string) (string, error) {
	probe, stop := context.WithTimeout(ctx, claudeProbeTimeout)
	defer stop()
	cmd := exec.CommandContext(probe, program, "--version")
	// The deadline has to reach what the executable started, not only the
	// executable: Output waits for the pipe to close, and a descendant holding
	// it kept a 10 s probe running for 25. The group is killed with the
	// deadline, and WaitDelay stops the wait on a pipe nobody will close.
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = claudeProbeWaitDelay
	// The probe is the same executable the session will be; it gets the same
	// withholding and drops nested-Claude markers.
	cmd.Env = applyEnvOverrides(childenv.Inherit(), envOverrides{
		unsetKeys: []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT"},
	})
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) && probe.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The process exited 0 and a descendant outlived it holding stdout.
		// That is not a failed probe: the answer is what was read, and the
		// identity checks below are what decide whether it is the right one.
		// Whatever is still holding the pipe has nothing left to do for this
		// call, so the group goes with it.
		proc.KillGroup(cmd.Process.Pid)
		err = nil
	}
	if err != nil {
		return "", fmt.Errorf("read managed Claude build identity: %w", err)
	}
	// `claude --version` prints `<semver> (Claude Code)`. The suffix is the
	// identity check — a binary named `claude` that says something else is not
	// the provider this adapter speaks to.
	text := strings.TrimSpace(string(out))
	if len(text) > 256 || !strings.Contains(text, "(Claude Code)") {
		return "", errors.New("managed Claude executable did not identify itself as Claude Code")
	}
	version, _, _ := strings.Cut(text, " ")
	if !opaque(version) {
		return "", errors.New("managed Claude executable reported no version")
	}
	return version, nil
}

func claudeSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate managed Claude session identity: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// startClaude spawns the CLI. `argv` builds the launch line from the negotiated
// mode and the session identity this host chose, so a test can wrap the real
// arguments rather than reinventing them and drifting from what ships.
func startClaude(ctx context.Context, options Options, argv func(mode, session string) []string) (*Claude, error) {
	program, err := exec.LookPath(options.Program)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve managed Claude executable: %w", err))
	}
	options.Program = program
	if !filepath.IsAbs(program) || !filepath.IsAbs(options.Cwd) || strings.ContainsAny(program+options.Cwd, "\x00\r\n") {
		return nil, beforeStart(errors.New("managed Claude requires an absolute executable and checkout path"))
	}
	// Before anything is run, the probe included: a wrapper that starts the CLI
	// as a child would otherwise fail the process-identity check only after the
	// run began, without saying why. A script the kernel runs in place (an
	// npm install's node launcher) or a verified version-manager shim resolved
	// to its underlying executable keeps its pid and is accepted.
	resolvedProgram, err := resolveLaunchableClaude(program)
	if err != nil {
		return nil, beforeStart(err)
	}
	program = resolvedProgram
	options.Program = program
	cwd, err := filepath.EvalSymlinks(options.Cwd)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve managed checkout: %w", err))
	}
	options.Cwd = cwd
	mode, reported, err := claudePolicy(options)
	if err != nil {
		return nil, beforeStart(err)
	}
	seatOverrides, err := claudeSeatOverrides(cwd)
	if err != nil {
		return nil, beforeStart(err)
	}
	session := options.Resume
	if !opaque(session) {
		var sessionErr error
		session, sessionErr = claudeSessionID()
		if sessionErr != nil {
			return nil, beforeStart(sessionErr)
		}
	}
	build, err := claudeBuild(ctx, program)
	if err != nil {
		return nil, beforeStart(err)
	}
	maxTurns, maxBudgetUSD, err := resolveClaudeCaps(options.MaxTurns, options.MaxBudgetUSD)
	if err != nil {
		return nil, beforeStart(err)
	}
	args := applyClaudeCapArgs(argv(mode, session), maxTurns, maxBudgetUSD)
	if opaque(options.Resume) {
		// argv is claudeArgs for a real launch. Swap its session flag here so
		// claudeArgs itself stays the new-session line every other test pins.
		args, err = claudeResumeArgs(args)
		if err != nil {
			return nil, beforeStart(err)
		}
	}
	if len(options.McpServers) > 0 {
		mcpConfig, mcpErr := claudeMcpConfigJSON(options.McpServers)
		if mcpErr != nil {
			return nil, beforeStart(mcpErr)
		}
		args = append(args, "--mcp-config", mcpConfig)
	}
	if options.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(options.MaxTurns))
	}
	if options.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(options.MaxBudgetUSD, 'f', -1, 64))
	}
	if model := strings.TrimSpace(options.Model); model != "" {
		if !opaque(model) || strings.HasPrefix(model, "-") {
			return nil, beforeStart(errors.New("managed Claude model must be a non-empty opaque identifier"))
		}
		args = append(args, "--model", model)
	}
	// Only the servers Manvi attached, always (owner decision, 2026-11-19).
	// --setting-sources user keeps the operator's user settings, and with them
	// their user-level MCP servers and plugins; those loaded beside Manvi's, so
	// the MANVI_*_MCP_BINARY opt-outs removed Manvi's waylode server while the
	// operator's own waylode/gitpulse plugin (worktree_merge, terminal_spawn, …)
	// stayed in every managed session, inspect included. Measured on Claude Code
	// 2.1.328 under a real user profile: MCP tools went from 129 to 2, and every
	// configured and plugin MCP server (waylode/gitpulse, devmap, scholarlm,
	// lightpanda, …) was gone. The two left were tools plugins register
	// in-process (cockpit's and blast-radius's selfcheck), which the flag does
	// not cover.
	args = append(args, "--strict-mcp-config")
	args, resolvedSandbox, sandboxOwner, isoErr := resolveClaudeIsolation(ctx, cwd, options.Mode, args, seatOverrides)
	if isoErr != nil {
		return nil, beforeStart(isoErr)
	}
	// After isolation, which may have added the line's --settings.
	if mode == "plan" {
		if args, err = claudePromptInPlan(args, cwd); err != nil {
			return nil, beforeStart(err)
		}
	}
	extraEnv, seatOverrides := claudeLaunchEnv(options, seatOverrides)
	wire, err := startConnectionEnvWithContainment(ctx, program, args, cwd, applyEnvOverrides(mergeExtraEnv(childenv.Inherit(), extraEnv), seatOverrides), options.GitHooksPath, options.BindParentDeath, validateClaudeFrame)
	if err != nil {
		return nil, err
	}
	return &Claude{
		wire:         wire,
		options:      options,
		sandbox:      resolvedSandbox,
		sandboxOwner: sandboxOwner,
		sessionID:    session,
		build:        build,
		reported:     reported,
		pending:      make(map[string]*claudePending),
		seen:         make(map[string]bool),
	}, nil
}

// customEndpointToken stands in for a credential when Options.BaseURL names the
// server. Claude Code otherwise sends the operator's stored login there.
const customEndpointToken = "manvi-custom-endpoint"

func claudeExtraEnv(options Options) []string {
	baseURL := strings.TrimSpace(options.BaseURL)
	hasURL := envNames(options.ExtraEnv, "ANTHROPIC_BASE_URL")
	if baseURL == "" && !hasURL {
		return options.ExtraEnv
	}
	out := append([]string(nil), options.ExtraEnv...)
	if !hasURL {
		// Claude Code appends "/v1/messages" to the base URL itself.
		out = append(out, "ANTHROPIC_BASE_URL="+strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1"))
	}
	if !envNames(options.ExtraEnv, "ANTHROPIC_AUTH_TOKEN") {
		out = append(out, "ANTHROPIC_AUTH_TOKEN="+customEndpointToken)
	}
	return out
}

func envNames(env []string, name string) bool {
	return slices.ContainsFunc(env, func(kv string) bool {
		k, _, ok := strings.Cut(kv, "=")
		return ok && strings.EqualFold(strings.TrimSpace(k), name)
	})
}

// claudeLaunchEnv returns the environment added for this run and the seat
// overrides applied after it. Seat routing unsets ANTHROPIC_AUTH_TOKEN so an
// inherited one cannot beat the seat's login; childenv.Inherit already withholds
// that one, so with a custom endpoint the token left is the one meant for it, and
// unsetting it would send the seat's login there instead.
func claudeLaunchEnv(options Options, seat envOverrides) ([]string, envOverrides) {
	extra := claudeExtraEnv(options)
	if envNames(extra, "ANTHROPIC_BASE_URL") {
		seat.unsetKeys = slices.DeleteFunc(slices.Clone(seat.unsetKeys), func(k string) bool {
			return k == "ANTHROPIC_AUTH_TOKEN"
		})
	}
	return extra, seat
}

// claudeArgs is the launch line, and every flag on it is load-bearing.
//
// `--setting-sources user` deliberately omits `project` and `local`: those
// settings files live *inside the checkout this run is about to edit*, so
// honouring them would let a repository widen the permissions of the run
// inspecting it — and in `ask` mode, empty the approval surface the managed
// lane exists to provide. The operator's own user settings still apply, which
// is their choice to have made. The flag scopes more than settings files:
// project CLAUDE.md, rules, skills and `.mcp.json` follow it too (measured on
// Claude Code 2.1.289, the project CLAUDE.md is absent from such a session's
// context). serve.managedTurn therefore tells the agent to read the
// repository's instruction files itself; they are content, not settings, so
// reading them widens nothing.
func claudeArgs(mode, session string) []string {
	return []string{
		"--print",
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--verbose",
		"--permission-mode", mode,
		// Without this, `ask` silently becomes auto-deny. See the file comment.
		"--permission-prompt-tool", "stdio",
		"--setting-sources", "user",
		"--session-id", session,
		"--max-turns", strconv.Itoa(DefaultClaudeMaxTurns),
		"--max-budget-usd", fmt.Sprintf("%.2f", DefaultClaudeMaxBudgetUSD),
	}
}

// resolveClaudeCaps validates user-provided turn and dollar overrides against
// hard upper bounds, substituting safe defaults when an override is zero.
func resolveClaudeCaps(maxTurns int, maxBudgetUSD float64) (int, float64, error) {
	turns := maxTurns
	if turns == 0 {
		turns = DefaultClaudeMaxTurns
	}
	if turns < 0 || turns > MaxClaudeTurnsBound {
		return 0, 0, fmt.Errorf("managed Claude max_turns %d out of bounds (1..=%d)", maxTurns, MaxClaudeTurnsBound)
	}
	budget := maxBudgetUSD
	if budget == 0 {
		budget = DefaultClaudeMaxBudgetUSD
	}
	if math.IsNaN(budget) || math.IsInf(budget, 0) || budget < 0 || budget > MaxClaudeBudgetUSDBound {
		return 0, 0, fmt.Errorf("managed Claude max_budget_usd %v out of bounds (0..=%.2f]", maxBudgetUSD, MaxClaudeBudgetUSDBound)
	}
	return turns, budget, nil
}

// applyClaudeCapArgs ensures --max-turns and --max-budget-usd are present in
// args, replacing existing flag values in place when already present or
// inserting them before any `--` separator otherwise.
func applyClaudeCapArgs(args []string, maxTurns int, maxBudgetUSD float64) []string {
	turnsVal := strconv.Itoa(maxTurns)
	budgetVal := fmt.Sprintf("%.2f", maxBudgetUSD)
	out := append([]string(nil), args...)

	hasTurns := false
	hasBudget := false
	for i := 0; i < len(out)-1; i++ {
		switch out[i] {
		case "--max-turns":
			out[i+1] = turnsVal
			hasTurns = true
			i++
		case "--max-budget-usd":
			out[i+1] = budgetVal
			hasBudget = true
			i++
		}
	}

	var extra []string
	if !hasTurns {
		extra = append(extra, "--max-turns", turnsVal)
	}
	if !hasBudget {
		extra = append(extra, "--max-budget-usd", budgetVal)
	}
	if len(extra) == 0 {
		return out
	}
	if sep := slices.Index(out, "--"); sep >= 0 {
		inserted := make([]string, 0, len(out)+len(extra))
		inserted = append(inserted, out[:sep]...)
		inserted = append(inserted, extra...)
		inserted = append(inserted, out[sep:]...)
		return inserted
	}
	return append(out, extra...)
}

// claudeArgsWithCaps builds the managed Claude CLI args with validated turn
// and budget caps.
func claudeArgsWithCaps(mode, session string, maxTurns int, maxBudgetUSD float64) ([]string, error) {
	turns, budget, err := resolveClaudeCaps(maxTurns, maxBudgetUSD)
	if err != nil {
		return nil, err
	}
	return applyClaudeCapArgs(claudeArgs(mode, session), turns, budget), nil
}

func claudeMcpConfigJSON(servers []McpServer) (string, error) {
	normalized, err := normalizeMcpServers("Claude", servers)
	if err != nil {
		return "", err
	}
	type claudeMcpEntry struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args,omitempty"`
		Env     map[string]string `json:"env,omitempty"`
	}
	mcpMap := make(map[string]claudeMcpEntry, len(normalized))
	for _, srv := range normalized {
		entry := claudeMcpEntry{
			Type:    "stdio",
			Command: srv.Command,
			Args:    srv.Args,
		}
		if len(srv.Env) > 0 {
			entry.Env = make(map[string]string, len(srv.Env))
			for _, ev := range srv.Env {
				entry.Env[ev.Name] = ev.Value
			}
		}
		mcpMap[srv.Name] = entry
	}
	raw, err := json.Marshal(struct {
		McpServers map[string]claudeMcpEntry `json:"mcpServers"`
	}{McpServers: mcpMap})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// claudeResumeArgs is claudeArgs with `--session-id` replaced by `--resume`.
// The two flags are not combined: a resume that also passed `--session-id`
// would mint a second session. The input slice is not modified.
func claudeResumeArgs(args []string) ([]string, error) {
	out := append([]string(nil), args...)
	swapped := false
	for i := 0; i < len(out)-1; i++ {
		if out[i] == "--session-id" {
			out[i] = "--resume"
			swapped = true
		}
	}
	if !swapped {
		return nil, errors.New("managed Claude resume requires the session-id launch flag")
	}
	for _, arg := range out {
		if arg == "--session-id" {
			return nil, errors.New("managed Claude resume must not also pass --session-id")
		}
	}
	return out, nil
}

func (s *Claude) PID() int { return s.wire.pid }

// Done is closed when the provider process has exited and been reaped. A run
// parked between turns reads no frames, so this is how it learns the process is
// gone.
func (s *Claude) Done() <-chan struct{} { return s.wire.done }

func (s *Claude) Effective() Effective {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return Effective{}
	}
	return s.effective.clone()
}

// SandboxOwner reports the single containment owner active for this Claude
// session (OwnerNone, OwnerProviderClaude, or an outer container owner).
func (s *Claude) SandboxOwner() sandbox.SandboxOwner {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandboxOwner
}

func (s *Claude) Close() (Exit, error) {
	// Before the wire is closed, and without s.mu, which a blocked read holds:
	// a ContinueTurn that raced this Close must still refuse.
	s.ledger.closed.Store(true)
	return s.wire.close()
}

type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

func (u *claudeUsage) totals() (prompt, output int) {
	if u == nil {
		return 0, 0
	}
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens, u.OutputTokens
}

// claudeFrame is the envelope plus the fields this adapter reads. Bodies that
// vary per type (`message`, `request`) stay raw and are decoded where used.
type claudeFrame struct {
	Type         string          `json:"type"`
	Subtype      string          `json:"subtype"`
	SessionID    string          `json:"session_id"`
	UUID         string          `json:"uuid"`
	Cwd          string          `json:"cwd"`
	Model        string          `json:"model"`
	Mode         string          `json:"permissionMode"`
	ToolName     string          `json:"tool_name"`
	Version      string          `json:"claude_code_version"`
	Message      json.RawMessage `json:"message"`
	RequestID    string          `json:"request_id"`
	Request      json.RawMessage `json:"request"`
	Response     json.RawMessage `json:"response"`
	IsError      bool            `json:"is_error"`
	Result       string          `json:"result"`
	Terminal     string          `json:"terminal_reason"`
	TotalCostUSD float64         `json:"total_cost_usd"`
	CostUSD      float64         `json:"cost_usd"`
	NumTurns     int             `json:"num_turns"`
	Usage        *claudeUsage    `json:"usage,omitempty"`
}

func decodeClaude(raw []byte) (claudeFrame, error) {
	var f claudeFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		return claudeFrame{}, errors.New("invalid Claude stream frame")
	}
	return f, nil
}

func (s *Claude) send(ctx context.Context, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(encoded) > MaxFrameBytes {
		return errors.New("managed request exceeds its wire budget")
	}
	return s.wire.sendRaw(ctx, encoded)
}

// Initialize negotiates the control channel and fixes the run's configuration.
//
// What can be verified here is the permission mode, because the CLI reports it
// on the `initialize` reply. What cannot is anything carried only by
// `system/init` — that frame does not exist until a turn is running, and the
// host publishes this configuration before starting one. Those fields are
// filled and cross-checked in Next when init arrives; a disagreement there
// fails the run rather than being overwritten quietly.
func (s *Claude) Initialize(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initializing {
		return errors.New("provider initialization is already consumed")
	}
	s.initializing = true
	ready, stop := context.WithTimeout(ctx, claudeHandshake)
	defer stop()
	if err := s.send(ready, map[string]any{
		"type":       "control_request",
		"request_id": "manvi_initialize",
		"request":    map[string]any{"subtype": "initialize", "hooks": map[string]any{}},
	}); err != nil {
		return err
	}
	reply, err := s.await(ready, "manvi_initialize")
	if err != nil {
		return err
	}
	var identity struct {
		PID     int    `json:"pid"`
		Mode    string `json:"current_permission_mode"`
		Account struct {
			Provider     string `json:"apiProvider"`
			Subscription string `json:"subscriptionType"`
		} `json:"account"`
	}
	if json.Unmarshal(reply, &identity) != nil {
		return errors.New("invalid Claude initialization reply")
	}
	if identity.PID != s.wire.pid {
		// Still refused, exactly as before. The usual cause is a wrapper that
		// started the CLI as a child, which the launch-time check cannot see
		// when the wrapper is not a script it recognises, so say so.
		return errors.New("Claude reported a process identity other than the one this host started; " +
			"the usual cause is a wrapper that runs the Claude CLI as a child process, so set " +
			ClaudeBinaryVariable + " to the Claude Code executable itself")
	}
	if identity.Mode != s.reported {
		return fmt.Errorf("Claude negotiated permission mode %q for a run that requested %q", identity.Mode, s.reported)
	}
	if !opaque(identity.Account.Provider) {
		return errors.New("Claude omitted its model provider identity")
	}
	reportedSandbox := s.sandbox
	if reportedSandbox.Type == "" {
		reportedSandbox = Sandbox{Type: "none", NetworkAccess: true}
	}
	s.effective = Effective{
		ProviderUserAgent: "claude-code/" + s.build,
		Cwd:               s.options.Cwd,
		ApprovalPolicy:    identity.Mode,
		ApprovalsReviewer: "user",
		Sandbox:           reportedSandbox,
		ModelProvider:     identity.Account.Provider,
	}
	if s.options.Mode == "auto_review" {
		s.effective.ApprovalsReviewer = "auto_review"
	}
	s.effective.Thread.ID = s.sessionID
	s.effective.Thread.Cwd = s.options.Cwd
	// Persisted: the session id above resumes this run in a terminal later.
	s.effective.Thread.Ephemeral = false
	s.ready = true
	return nil
}

// await reads until the control_response for `id`, buffering everything else.
func (s *Claude) await(ctx context.Context, id string) (json.RawMessage, error) {
	for {
		_, raw, err := s.wire.receiveFrame(ctx)
		if err != nil {
			return nil, err
		}
		f, err := decodeClaude(raw)
		if err != nil {
			return nil, err
		}
		if f.Type == "control_response" {
			// No `error` field: a non-success subtype is refused on the
			// subtype alone, and the provider's error text is deliberately not
			// copied anywhere — decoding it would advertise a detail this
			// adapter does not carry.
			var response struct {
				Subtype   string          `json:"subtype"`
				RequestID string          `json:"request_id"`
				Response  json.RawMessage `json:"response"`
			}
			if json.Unmarshal(f.Response, &response) != nil {
				return nil, errors.New("invalid Claude control response")
			}
			if response.RequestID != id {
				return nil, errors.New("Claude answered an unrecognized control request")
			}
			if response.Subtype != "success" {
				return nil, errors.New("Claude rejected the control request; provider error details are not copied into logs")
			}
			return response.Response, nil
		}
		if len(s.queue) >= claudeMaxQueue {
			return nil, errors.New("Claude exceeded the handshake event queue")
		}
		s.queue = append(s.queue, raw)
	}
}

func (s *Claude) StartTurn(ctx context.Context, brief string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready || s.started || strings.TrimSpace(brief) == "" || len(brief) > 128*1024 {
		return errors.New("a managed connection accepts one bounded, nonblank task brief")
	}
	s.started = true // Uncertain send can never become a second model turn.
	s.ledger.turns = 1
	return s.send(ctx, claudeUserFrame(brief))
}

// claudeUserFrame is the `user` frame that carries one turn's message, for the
// first turn and every follow-up alike.
func claudeUserFrame(text string) map[string]any {
	return map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": []map[string]string{{"type": "text", "text": text}},
		},
	}
}

// ContinueTurn sends a follow-up user message on the same session, once the
// previous turn has finished. See continue.go for the mechanism and the rules.
//
// Nothing is written until every precondition holds, and each failed one is a
// refusal. From the write on, a failure is DeliveryUnresolved and halts the
// session: Claude acknowledges a user frame with nothing before the new turn's
// own frames, so a write that errored cannot be told from one that landed.
func (s *Claude) ContinueTurn(ctx context.Context, message string) error {
	// A read holds s.mu for as long as it blocks, and a session that is being
	// read is not between turns.
	if !s.mu.TryLock() {
		return RefuseContinue(ErrTurnInFlight)
	}
	defer s.mu.Unlock()
	if err := s.ledger.admit(ctx, message, s.ready, s.started, s.finished, s.backlogged(), s.wire); err != nil {
		return err
	}
	encoded, err := json.Marshal(claudeUserFrame(message))
	if err != nil || len(encoded) > MaxFrameBytes {
		return RefuseContinue(ErrContinueMessage)
	}
	// The next turn begins from clean per-turn state. `seen` and `requestCount`
	// stay cumulative: the run's callback budget is for the run, not the turn.
	// The turn id is learned again from the new turn's first assistant message,
	// which is what binds the new turn's approvals to it; a callback of the
	// finished turn that was never answered would have refused the follow-up
	// (see backlogged). Answered ones are dropped so they do not count against
	// the pending cap for the rest of the run: `seen` still refuses a request
	// id used twice, and a late answer for one finds nothing pending and is
	// refused as stale.
	for id, p := range s.pending {
		if p.sent {
			delete(s.pending, id)
		}
	}
	s.finished, s.sawInit, s.sawText, s.turnID = false, false, false, ""
	s.promptTokens, s.outputTokens, s.assistantTurns = 0, 0, 0
	s.ledger.turns++
	if err := s.wire.sendRaw(ctx, encoded); err != nil {
		s.ledger.halted = true
		return &unresolvedDelivery{cause: err}
	}
	return nil
}

// backlogged reports unread events or unanswered callbacks of the last turn.
func (s *Claude) backlogged() bool {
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

// Next returns the next provider event with every agent-authored string in it
// neutralised (neutraliseEvent): the one seam all of this adapter's events leave
// through, so no event-building path can bypass it.
func (s *Claude) Next(ctx context.Context) (Event, error) {
	e, err := s.next(ctx)
	return neutraliseEvent(e), err
}

func (s *Claude) next(ctx context.Context) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.deferred) > 0 {
		e := s.deferred[0]
		s.deferred = s.deferred[1:]
		return e, nil
	}
	for {
		var raw []byte
		if len(s.queue) > 0 {
			raw = s.queue[0]
			s.queue = s.queue[1:]
		} else {
			var err error
			_, raw, err = s.wire.receiveFrame(ctx)
			if err != nil {
				if e, ended, lerr := withdrawAtEnd(ctx, &s.deferred, s.withdrawPending); ended {
					return e, lerr
				}
				return Event{}, err
			}
		}
		e, meaningful, err := s.event(raw)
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

func (s *Claude) event(raw []byte) (Event, bool, error) {
	f, err := decodeClaude(raw)
	if err != nil {
		return Event{}, false, err
	}
	// Every frame that names a session must name this one. A frame from
	// another session is not noise to skip past; it means the stream is not
	// the one this run negotiated.
	if f.SessionID != "" && f.SessionID != s.sessionID {
		return Event{}, false, errors.New("Claude event belongs to another session")
	}
	switch f.Type {
	case "system":
		return s.system(f)
	case "assistant":
		return s.assistant(f)
	case "control_request":
		return s.capture(f)
	case "result":
		return s.result(f)
	case "control_cancel_request":
		return s.withdraw(f.RequestID)
	case "user":
		return s.userResults(f)
	case "stream_event", "rate_limit_event", "control_response":
		// Partial deltas, rate-limit notices and answers to our own control
		// requests carry nothing the managed run records. Tool results arrive
		// on user frames and are kept; a user frame with no tool_use_id is not.
		return Event{}, false, nil
	default:
		// Additive protocol: an unknown frame type is not an error, because a
		// newer CLI adding one must not fail a run that does not need it.
		return Event{}, false, nil
	}
}

// withdraw handles the CLI cancelling a permission request it offered. A
// request still awaiting an answer is forgotten here and reported, so the host
// can resolve its decision row instead of leaving it live; one already answered
// (or never captured) has nothing left to withdraw.
func (s *Claude) withdraw(id string) (Event, bool, error) {
	p := s.pending[id]
	if p == nil || p.sent {
		return Event{}, false, nil
	}
	delete(s.pending, id)
	s.withdrawn.add(id)
	return Event{CancelledID: id}, true, nil
}

func (s *Claude) system(f claudeFrame) (Event, bool, error) {
	switch f.Subtype {
	case "init":
		// One init per turn: the CLI repeats `system/init` at the start of every
		// turn (verified on 2.1.316), and ContinueTurn clears sawInit for it. A
		// second one inside a turn is still a protocol fault.
		if s.sawInit {
			return Event{}, false, errors.New("Claude re-initialized an active managed session")
		}
		s.sawInit = true
		actual, err := filepath.EvalSymlinks(f.Cwd)
		if err != nil || actual != s.options.Cwd {
			return Event{}, false, errors.New("Claude started in a checkout other than the one this run selected")
		}
		if f.Mode != s.reported {
			return Event{}, false, fmt.Errorf("Claude is running in permission mode %q for a run that requested %q", f.Mode, s.reported)
		}
		if !opaque(f.Model) || !opaque(f.Version) {
			return Event{}, false, errors.New("Claude omitted its model or build identity")
		}
		if f.Version != s.build {
			return Event{}, false, fmt.Errorf("Claude session reports build %q for a run recorded against %q", f.Version, s.build)
		}
		// The model is learned here and not before: the CLI names it only once
		// a turn is running, which is after the host has already written this
		// run's effective configuration and the store has made it immutable.
		// It is therefore absent from that record by construction — the record
		// carries what could be verified before the turn, and nothing it could
		// not.
		if requested := strings.TrimSpace(s.options.Model); requested != "" && !claudeModelMatches(requested, f.Model) {
			return Event{}, false, fmt.Errorf("Claude session reports model %q for a run that requested %q", f.Model, requested)
		}
		if s.effective.Model != "" && s.effective.Model != f.Model {
			// A later turn's init names the model again. The first one is what
			// the run's record holds, so a different one is not the same run.
			return Event{}, false, fmt.Errorf("Claude changed model from %q to %q between turns", s.effective.Model, f.Model)
		}
		s.effective.Model = f.Model
		return Event{}, false, nil
	case "permission_denied":
		// The CLI denied a tool without asking. In a managed run that is
		// evidence the operator should see, not something to swallow: it is
		// exactly how a missing approval surface presents.
		//
		// `tool_name` and `message` are siblings of `subtype` on this frame,
		// and `message` is a plain string here while it is an object on an
		// assistant frame — which is why it is decoded per frame type rather
		// than once in the envelope.
		tool := f.ToolName
		if !opaque(tool) {
			tool = "a tool"
		}
		reason := ""
		if json.Unmarshal(f.Message, &reason) != nil || !opaque(reason) {
			reason = "no reason given"
		}
		return Event{Text: fmt.Sprintf("\n[permission denied: %s — %s]\n", tool, reason)}, true, nil
	}
	return Event{}, false, nil
}

// claudeContent is one block of an assistant or user message. A block that is
// neither text nor a tool call is ignored: an unknown block is not a failed turn.
type claudeContent struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	ToolUse string          `json:"tool_use_id"`
	Parent  string          `json:"parent_tool_use_id"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"is_error"`
}

func claudeRaw(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

func claudeModelMatches(requested, reported string) bool {
	if requested == reported {
		return true
	}
	return strings.HasPrefix(reported, requested+"-") || strings.HasPrefix(reported, requested+"[")
}

func (s *Claude) assistant(f claudeFrame) (Event, bool, error) {
	var message struct {
		ID      string          `json:"id"`
		Content []claudeContent `json:"content"`
		Usage   *claudeUsage    `json:"usage,omitempty"`
	}
	if json.Unmarshal(f.Message, &message) != nil {
		return Event{}, false, errors.New("invalid Claude assistant message")
	}
	s.assistantTurns++
	if message.Usage != nil {
		pt, ot := message.Usage.totals()
		s.promptTokens += pt
		s.outputTokens += ot
	}
	// Claude Code's stream has no turn identity. The first model response of
	// the run is the closest thing to one that the provider actually issues,
	// so it is used as such rather than inventing a local label and recording
	// it as provider evidence.
	turn := ""
	if s.turnID == "" && opaque(message.ID) {
		s.turnID = message.ID
		turn = message.ID
	}
	text := strings.Builder{}
	var tools []Tool
	for _, block := range message.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			if tool, ok := BoundTool(Tool{
				ID: block.ID, Name: block.Name, Status: "started",
				ParentID: block.Parent, Input: claudeRaw(block.Input),
			}); ok {
				tools = append(tools, tool)
			}
		}
	}
	if text.Len() > 0 {
		s.sawText = true
	}
	// A tool-only message still has to be delivered. Dropping it would leave
	// the host with no row for the call, and a reader that stops only on a
	// request or a status would never see the request that follows it.
	if turn == "" && text.Len() == 0 && len(tools) == 0 {
		return Event{}, false, nil
	}
	return Event{TurnID: turn, Text: text.String(), Tools: tools}, true, nil
}

// userResults keeps tool_result blocks that name the call they finish. A user
// frame that carries no result array is skipped, and that skip is not a failed
// turn: the message may be absent, or its content a plain string. claudeArgs
// does not ask for --replay-user-messages, so the stream does not echo our own
// turn back by default, but nothing guarantees the CLI never sends a string
// user frame, so one is still tolerated. A results array that does not decode
// is different: it is a real tool_result that would be lost while the run
// reports completed, so it fails like an undecodable assistant message does.
func (s *Claude) userResults(f claudeFrame) (Event, bool, error) {
	if len(f.Message) == 0 || string(f.Message) == "null" {
		return Event{}, false, nil
	}
	var message struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(f.Message, &message) != nil {
		return Event{}, false, errors.New("invalid Claude user message")
	}
	content := bytes.TrimSpace(message.Content)
	if len(content) == 0 || string(content) == "null" || content[0] == '"' {
		// Absent, null or a string: no result array to read or to lose.
		return Event{}, false, nil
	}
	var blocks []claudeContent
	if json.Unmarshal(content, &blocks) != nil {
		return Event{}, false, errors.New("invalid Claude user message")
	}
	var tools []Tool
	for _, block := range blocks {
		if block.Type != "tool_result" || !opaque(block.ToolUse) {
			continue
		}
		status := "completed"
		if block.IsError {
			status = "error"
		}
		if tool, ok := BoundTool(Tool{ID: block.ToolUse, Status: status, Output: claudeRaw(block.Content)}); ok {
			tools = append(tools, tool)
		}
	}
	if len(tools) == 0 {
		return Event{}, false, nil
	}
	return Event{Tools: tools}, true, nil
}

func (s *Claude) result(f claudeFrame) (Event, bool, error) {
	if s.finished || !s.started {
		return Event{}, false, errors.New("invalid Claude turn completion")
	}
	s.finished = true
	status := "failed"
	switch {
	case f.Terminal == "aborted_streaming" || f.Terminal == "aborted_tools":
		status = "interrupted"
	case f.Subtype == "success" && !f.IsError:
		status = "completed"
	}
	s.ledger.last = status
	// A permission still awaiting an answer can never be answered once the turn
	// is over, and left pending it would refuse the next turn (see backlogged):
	// each is withdrawn here, ahead of the status, as agy does.
	// The result text repeats the last assistant message, so it is carried
	// only when it would otherwise be the run's only explanation.
	text := ""
	if status != "completed" || !s.sawText {
		text = f.Result
	}
	costUSD := f.TotalCostUSD
	if costUSD <= 0 && f.CostUSD > 0 {
		costUSD = f.CostUSD
	}
	promptTokens, outputTokens := f.Usage.totals()
	if promptTokens == 0 && s.promptTokens > 0 {
		promptTokens = s.promptTokens
	}
	if outputTokens == 0 && s.outputTokens > 0 {
		outputTokens = s.outputTokens
	}
	steps := f.NumTurns
	if steps <= 0 {
		steps = s.assistantTurns
	}
	truncatedBySteps := f.Subtype == "error_max_turns" || f.Terminal == "max_turns"
	return leadWith(&s.deferred, append(s.withdrawPending(), Event{
		Status:           status,
		Text:             text,
		CostUSD:          costUSD,
		PromptTokens:     promptTokens,
		OutputTokens:     outputTokens,
		Steps:            steps,
		TruncatedBySteps: truncatedBySteps,
	})), true, nil
}

// withdrawPending forgets every unanswered permission and returns one
// CancelledID event for each.
func (s *Claude) withdrawPending() []Event {
	var ids []string
	for id, p := range s.pending {
		if !p.sent {
			ids = append(ids, id)
			delete(s.pending, id)
		}
	}
	return s.withdrawn.withdrawalEvents(ids)
}

// capture turns an approval or supported question request into a durable,
// one-use callback, or immediately declines URL-mode elicitations.
func (s *Claude) capture(f claudeFrame) (Event, bool, error) {
	var request struct {
		Subtype         string          `json:"subtype"`
		ToolName        string          `json:"tool_name"`
		Display         string          `json:"display_name"`
		Input           json.RawMessage `json:"input"`
		ToolUseID       string          `json:"tool_use_id"`
		Reason          string          `json:"decision_reason"`
		Kind            string          `json:"decision_reason_type"`
		Mode            string          `json:"mode"`
		Message         string          `json:"message"`
		RequestedSchema json.RawMessage `json:"requested_schema"`
	}
	if json.Unmarshal(f.Request, &request) != nil {
		return Event{}, false, errors.New("invalid Claude control request")
	}
	if request.Subtype == "elicitation" && request.Mode == "url" {
		if !opaque(f.RequestID) {
			return Event{}, false, errors.New("invalid Claude control request")
		}
		if err := s.send(s.wire.ctx, map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": f.RequestID,
				"response":   map[string]any{"action": "cancel"},
			},
		}); err != nil {
			return Event{}, false, err
		}
		return Event{}, false, nil
	}

	if request.Subtype == "elicitation" && (request.Mode == "form" || request.Mode == "") {
		questions, keys, types, ok := parseClaudeElicitationForm(request.Message, request.RequestedSchema)
		if !ok {
			return Event{}, false, fmt.Errorf("unsupported Claude callback %q; no response was granted", request.Subtype)
		}
		if !s.started || s.finished || s.turnID == "" {
			return Event{}, false, errors.New("Claude callback has no matching active turn")
		}
		if !opaque(f.RequestID) {
			return Event{}, false, errors.New("Claude callback omits its request identity")
		}
		if s.seen[f.RequestID] || len(s.pending) >= claudeMaxPending || s.requestCount >= claudeMaxRequests {
			return Event{}, false, errors.New("Claude callback is duplicated or exceeds the run budget")
		}
		payload := bytes.TrimSpace(f.Request)
		if len(payload) == 0 || len(payload) > 65536 {
			return Event{}, false, errors.New("complete Claude elicitation payload exceeds 64 KiB")
		}
		r := Request{
			ID:        f.RequestID,
			ThreadID:  s.sessionID,
			TurnID:    s.turnID,
			Kind:      "question",
			Payload:   string(payload),
			Digest:    payloadDigest(string(payload)),
			Questions: questions,
			ExpiresAt: callbackDeadline(5 * time.Minute),
		}
		s.pending[f.RequestID] = &claudePending{
			source:       r,
			requestID:    f.RequestID,
			kind:         "elicitation_form",
			questionKeys: keys,
			elicitTypes:  types,
		}
		s.seen[f.RequestID] = true
		s.requestCount++
		return Event{Request: &r}, true, nil
	}

	if request.Subtype != "can_use_tool" {
		// `request_user_dialog` and unsupported/schema-less `elicitation` need a
		// free-form answer whose shape this adapter does not model. Refusing is
		// the honest outcome: granting a response it cannot construct would be
		// worse than failing.
		return Event{}, false, fmt.Errorf("unsupported Claude callback %q; no response was granted", request.Subtype)
	}
	// A `can_use_tool` always follows the `tool_use` block that provoked it, so
	// by the time one arrives the turn identity is known. Without it there is
	// nothing to bind the approval to, and the host would durably record an
	// empty turn as the provider's own — so this is refused rather than
	// captured with a blank.
	if !s.started || s.finished || s.turnID == "" {
		return Event{}, false, errors.New("Claude callback has no matching active turn")
	}
	if !opaque(f.RequestID) || !opaque(request.ToolName) || len(request.Input) == 0 {
		return Event{}, false, errors.New("Claude approval omits its reviewable action")
	}
	if s.seen[f.RequestID] || len(s.pending) >= claudeMaxPending || s.requestCount >= claudeMaxRequests {
		return Event{}, false, errors.New("Claude callback is duplicated or exceeds the run budget")
	}
	payload, err := json.Marshal(struct {
		Tool      string          `json:"tool_name"`
		Display   string          `json:"display_name,omitempty"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id,omitempty"`
		Reason    string          `json:"decision_reason,omitempty"`
		Kind      string          `json:"decision_reason_type,omitempty"`
	}{request.ToolName, request.Display, request.Input, request.ToolUseID, request.Reason, request.Kind})
	if err != nil || len(payload) > 65536 {
		return Event{}, false, errors.New("complete Claude approval payload exceeds 64 KiB")
	}
	kind := "permission"
	pending := &claudePending{requestID: f.RequestID}
	var questions []Question
	if request.ToolName == "AskUserQuestion" {
		if qs, keys, ok := parseClaudeAskUserQuestion(request.Input); ok {
			kind = "question"
			questions = qs
			pending.kind = "ask_user_question"
			pending.rawInput = append(json.RawMessage(nil), request.Input...)
			pending.questionKeys = keys
		}
	}
	r := Request{
		ID:        f.RequestID,
		ThreadID:  s.sessionID,
		TurnID:    s.turnID,
		Kind:      kind,
		Payload:   string(payload),
		Digest:    payloadDigest(string(payload)),
		Questions: questions,
		ExpiresAt: callbackDeadline(5 * time.Minute),
	}
	pending.source = r
	s.pending[f.RequestID] = pending
	s.seen[f.RequestID] = true
	s.requestCount++
	return Event{Request: &r}, true, nil
}

func parseClaudeAskUserQuestion(raw json.RawMessage) ([]Question, []string, bool) {
	var in struct {
		Questions []struct {
			Question    string `json:"question"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
		} `json:"questions"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &in) != nil {
		return nil, nil, false
	}
	if len(in.Questions) < 1 || len(in.Questions) > 3 {
		return nil, nil, false
	}
	questions := make([]Question, 0, len(in.Questions))
	keys := make([]string, 0, len(in.Questions))
	seenKeys := make(map[string]struct{}, len(in.Questions))
	for i, item := range in.Questions {
		if item.MultiSelect || strings.TrimSpace(item.Question) == "" {
			return nil, nil, false
		}
		if _, dup := seenKeys[item.Question]; dup {
			return nil, nil, false
		}
		seenKeys[item.Question] = struct{}{}
		questions = append(questions, Question{
			ID:       fmt.Sprintf("q_%d", i),
			Header:   item.Header,
			Question: item.Question,
		})
		keys = append(keys, item.Question)
	}
	return questions, keys, true
}

func parseClaudeElicitationForm(message string, raw json.RawMessage) ([]Question, []string, []string, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil, nil, false
	}
	var schema struct {
		Type       string `json:"type"`
		Properties map[string]struct {
			Type        string `json:"type"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	if json.Unmarshal(raw, &schema) != nil || schema.Type != "object" {
		return nil, nil, nil, false
	}
	if len(schema.Properties) < 1 || len(schema.Properties) > 3 {
		return nil, nil, nil, false
	}
	keys := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		if strings.TrimSpace(k) == "" {
			return nil, nil, nil, false
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	questions := make([]Question, 0, len(keys))
	types := make([]string, 0, len(keys))
	for i, k := range keys {
		prop := schema.Properties[k]
		switch prop.Type {
		case "string", "boolean", "integer", "number":
		default:
			return nil, nil, nil, false
		}
		header := prop.Title
		if strings.TrimSpace(header) == "" {
			header = k
		}
		qText := prop.Description
		if strings.TrimSpace(qText) == "" {
			if len(keys) == 1 && strings.TrimSpace(message) != "" {
				qText = message
			} else {
				qText = k
			}
		}
		questions = append(questions, Question{
			ID:       fmt.Sprintf("q_%d", i),
			Header:   header,
			Question: qText,
		})
		types = append(types, prop.Type)
	}
	return questions, keys, types, true
}

// ValidateResponse checks the complete response before the host consumes its
// durable delivery claim. It observes already-buffered control events; remote
// resolution can still race the eventual write, so Respond repeats the check.
func (s *Claude) ValidateResponse(request Request, response Response) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.drain(); err != nil {
		return err
	}
	_, err := s.response(request, response)
	return err
}

func (s *Claude) drain() error {
	return drainBacklog("Claude", s.wire, &s.queue, &s.deferred,
		func(next wireRead) []byte { return next.raw }, s.event)
}

func (s *Claude) response(request Request, response Response) (any, error) {
	if s.withdrawn.has(request.ID) {
		return nil, ErrCallbackWithdrawn
	}
	p := s.pending[request.ID]
	if p == nil || callbackStale(request, p.source, p.sent, s.finished) {
		return nil, errors.New("Claude callback is stale, changed or already consumed")
	}
	switch p.kind {
	case "ask_user_question", "elicitation_form":
		if response.Decision == "deny" {
			if len(response.Answers) > 0 {
				return nil, errors.New("declining a question takes no answers")
			}
			if p.kind == "elicitation_form" {
				return map[string]any{"action": "decline"}, nil
			}
			return map[string]any{
				"behavior": "deny",
				"message":  "The operator declined this question in Waylode.",
			}, nil
		}
		if response.Decision != "answer" {
			return nil, errors.New("answer each question or decline it")
		}
		if len(response.Answers) != len(p.source.Questions) {
			return nil, errors.New("answer every question once")
		}
		values := make([]string, len(p.source.Questions))
		for i, q := range p.source.Questions {
			a := response.Answers[q.ID]
			if len(a) != 1 || strings.TrimSpace(a[0]) == "" || len(a[0]) > 16384 {
				return nil, errors.New("each question needs one nonblank answer")
			}
			values[i] = a[0]
		}
		if p.kind == "ask_user_question" {
			var updated map[string]any
			dec := json.NewDecoder(bytes.NewReader(p.rawInput))
			dec.UseNumber()
			if len(p.rawInput) == 0 || dec.Decode(&updated) != nil || updated == nil {
				return nil, errors.New("invalid stored AskUserQuestion input")
			}
			answers := make(map[string]string, len(values))
			for i, key := range p.questionKeys {
				answers[key] = values[i]
			}
			updated["answers"] = answers
			return map[string]any{
				"behavior":     "allow",
				"updatedInput": updated,
			}, nil
		}
		content := make(map[string]any, len(values))
		for i, key := range p.questionKeys {
			coerced, err := coerceClaudeElicitationValue(p.elicitTypes[i], values[i])
			if err != nil {
				return nil, err
			}
			content[key] = coerced
		}
		return map[string]any{
			"action":  "accept",
			"content": content,
		}, nil
	default:
		if len(response.Answers) > 0 || (response.Decision != "allow_once" && response.Decision != "deny") {
			return nil, errors.New("choose a one-time approval or denial")
		}
		if response.Decision == "allow_once" {
			// No updatedInput and no updatedPermissions: this approves exactly the
			// call that was reviewed, and grants nothing beyond it. A rule added
			// here would outlive the decision the human actually made.
			return map[string]any{"behavior": "allow"}, nil
		}
		return map[string]any{
			"behavior": "deny",
			"message":  "The operator denied this action in Waylode.",
		}, nil
	}
}

func coerceClaudeElicitationValue(kind, raw string) (any, error) {
	trimmed := strings.TrimSpace(raw)
	switch kind {
	case "string":
		return raw, nil
	case "boolean":
		switch strings.ToLower(trimmed) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return nil, errors.New("boolean field requires true or false")
		}
	case "integer":
		v, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return nil, errors.New("integer field requires a whole number")
		}
		return v, nil
	case "number":
		v, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New("number field requires a finite number")
		}
		return v, nil
	default:
		return nil, errors.New("unsupported elicitation field type")
	}
}

func (s *Claude) Respond(ctx context.Context, request Request, response Response) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.drain(); err != nil {
		return err
	}
	decision, err := s.response(request, response)
	if err != nil {
		return err
	}
	p := s.pending[request.ID]
	if p == nil {
		return errors.New("Claude callback is stale, changed or already consumed")
	}
	p.sent = true // Consume before writing; even a failed/partial write must not retry.
	return s.send(ctx, map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": p.requestID,
			"response":   decision,
		},
	})
}

// Refuse denies a pending request that nobody decided, telling the model why.
// Unlike Respond it is accepted after the request has expired: a denial grants
// nothing.
func (s *Claude) Refuse(ctx context.Context, request Request, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.drain(); err != nil {
		return err
	}
	if s.withdrawn.has(request.ID) {
		return ErrCallbackWithdrawn
	}
	p := s.pending[request.ID]
	if p == nil || p.sent || s.finished {
		return errors.New("Claude callback is stale or already consumed")
	}
	decision := map[string]any{"behavior": "deny", "message": message}
	if p.kind == "elicitation_form" {
		decision = map[string]any{"action": "decline"}
	}
	p.sent = true // Consume before writing; even a failed/partial write must not retry.
	return s.send(ctx, map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": p.requestID,
			"response":   decision,
		},
	})
}

// resolveClaudeIsolation resolves single-owner containment for Claude Code:
//  1. Verified outer container (sandbox.DetectOuterContainer): container owns
//     isolation; do not nest Claude's OS sandbox or Seatbelt.
//  2. Claude's Bash sandbox (explicit --settings flag, lane-scoped settings
//     injected via sandbox.ResolveEffectiveIsolation for
//     WAYLODE_ISOLATION_POSTURE=contained / MANVI_CLAUDE_SANDBOX=1, or active
//     CLAUDE_CONFIG_DIR/settings.json with sandbox.enabled=true): Claude owns
//     isolation; Seatbelt is never nested.
//  3. Otherwise: uncontained ("none", NetworkAccess: true), subject to
//     monotonic containment enforcement in sandbox.ResolveEffectiveIsolation.
func resolveClaudeIsolation(ctx context.Context, cwd, mode string, args []string, seatOverrides envOverrides) ([]string, Sandbox, sandbox.SandboxOwner, error) {
	if owner, ok := sandbox.DetectOuterContainer(); ok {
		sb := Sandbox{
			Type:          "workspaceWrite",
			NetworkAccess: os.Getenv("WAYLODE_EGRESS_MODE") != string(sandbox.EgressDenyAll),
			WritableRoots: []string{cwd},
		}
		// Nothing here stops a write, inspect included: what the container
		// allows is not known, so the run is not recorded as read-only.
		return args, sb, owner, nil
	}

	parentPosture := sandbox.CurrentIsolationPosture()

	if parsed, ok := parseClaudeSettingsFromArgs(args); ok && parsed.Sandbox.Enabled {
		if !sandbox.CanSpawnChild(parentPosture, sandbox.PostureContained) {
			return nil, Sandbox{}, sandbox.OwnerNone, fmt.Errorf("sandbox: monotonic containment refusal: parent posture %q cannot spawn child with posture %q",
				parentPosture, sandbox.PostureContained)
		}
		return args, claudeSandboxFromSettings(cwd, parsed), sandbox.OwnerProviderClaude, nil
	}

	if os.Getenv("WAYLODE_ISOLATION_POSTURE") == string(sandbox.PostureContained) ||
		os.Getenv("MANVI_CLAUDE_SANDBOX") == "1" ||
		parentPosture != sandbox.PostureNative {
		reqPosture := sandbox.PostureContained
		if parentPosture == sandbox.PostureContainer {
			reqPosture = sandbox.PostureContainer
		}
		eff, _, err := sandbox.ResolveEffectiveIsolation(ctx, sandbox.IsolationResolveRequest{
			Provider: "claude",
			Mode:     mode,
			Policy: &sandbox.IsolationPolicy{
				Posture: reqPosture,
			},
		})
		if err != nil {
			return nil, Sandbox{}, sandbox.OwnerNone, err
		}
		settingsJSON, err := sandbox.BuildClaudeSandboxSettings(ctx, sandbox.ClaudeSandboxConfig{
			WorktreeRoot:       cwd,
			AllowedDomains:     parseAllowedDomainsEnv(),
			DenyWorktreeWrites: mode == "inspect",
		}, nil)
		if err != nil {
			return nil, Sandbox{}, sandbox.OwnerNone, err
		}
		var parsed sandbox.ClaudeSettings
		if uErr := json.Unmarshal(settingsJSON, &parsed); uErr != nil {
			return nil, Sandbox{}, sandbox.OwnerNone, uErr
		}
		outArgs := append(append([]string(nil), args...), "--settings", string(settingsJSON))
		sb := claudeSandboxFromSettings(cwd, parsed)
		if mode == "inspect" {
			sb = claudeRecordInspect(sb, seatOverrides)
		}
		return outArgs, sb, eff.Owner, nil
	}

	if mode != "bypass" {
		if parsed, ok := readClaudeSeatSandboxSettings(seatOverrides); ok && parsed.Sandbox.Enabled {
			sb := claudeSandboxFromSettings(cwd, parsed)
			if mode == "inspect" {
				// The operator's sandbox allows the checkout, lets a command
				// leave it, and may start without it. Claude merges these over
				// it.
				extra, err := sandbox.ClaudeInspectAdditions(ctx, cwd)
				if err != nil {
					return nil, Sandbox{}, sandbox.OwnerNone, err
				}
				args = append(slices.Clone(args), "--settings", string(extra))
				sb = claudeRecordInspect(sb, seatOverrides)
			}
			return args, sb, sandbox.OwnerProviderClaude, nil
		}
	}

	if _, _, err := sandbox.ResolveEffectiveIsolation(ctx, sandbox.IsolationResolveRequest{
		Provider: "claude",
		Mode:     mode,
		Policy: &sandbox.IsolationPolicy{
			Posture: sandbox.PostureNative,
		},
	}); err != nil {
		return nil, Sandbox{}, sandbox.OwnerNone, err
	}

	return args, Sandbox{Type: "none", NetworkAccess: true}, sandbox.OwnerNone, nil
}

// claudePromptInPlan turns off Claude Code's auto mode review of shell commands
// in plan mode, which is on by default. A command the classifier approves runs
// without reaching the approval surface, and it can change files. With the
// review off, a command outside Claude's read-only set asks the host instead.
// https://code.claude.com/docs/en/settings-reference#useautomodeduringplan
//
// The key goes into each --settings value the line already carries, keeping the
// rest of it, or into one of its own. A value that cannot be read is an error:
// a second flag might replace it.
func claudePromptInPlan(args []string, cwd string) ([]string, error) {
	const flag, inline = "--settings", "--settings="
	out := slices.Clone(args)
	found := false
	for i := 0; i < len(out); i++ {
		at, prefix := i, ""
		switch {
		case out[i] == flag && i+1 < len(out):
			at = i + 1
		case strings.HasPrefix(out[i], inline):
			prefix = inline
		default:
			continue
		}
		merged, err := claudeSettingsWithoutPlanReview(strings.TrimPrefix(out[at], prefix), cwd)
		if err != nil {
			return nil, err
		}
		out[at], found, i = prefix+merged, true, at
	}
	if !found {
		merged, err := claudeSettingsWithoutPlanReview("{}", cwd)
		if err != nil {
			return nil, err
		}
		out = append(out, flag, merged)
	}
	return out, nil
}

// claudeSettingsWithoutPlanReview is value, inline JSON or the path of a JSON
// file as --settings takes it, with useAutoModeDuringPlan false.
func claudeSettingsWithoutPlanReview(value, cwd string) (string, error) {
	raw := []byte(strings.TrimSpace(value))
	if len(raw) == 0 || raw[0] != '{' {
		path := string(raw)
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		var err error
		if raw, err = readSmallRegularFile(path, maxClaudeIdentityFileBytes); err != nil {
			return "", fmt.Errorf("read managed Claude --settings file: %w", err)
		}
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil || settings == nil {
		return "", errors.New("managed Claude --settings is not a JSON object")
	}
	settings["useAutoModeDuringPlan"] = json.RawMessage("false")
	merged, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("encode managed Claude --settings: %w", err)
	}
	return string(merged), nil
}

func claudeSandboxFromSettings(cwd string, parsed sandbox.ClaudeSettings) Sandbox {
	return Sandbox{
		Type:          "workspaceWrite",
		NetworkAccess: len(parsed.Sandbox.Network.AllowedDomains) > 0,
		WritableRoots: []string{cwd},
	}
}

// claudeRecordInspect records an inspect run whose checkout Manvi's settings
// deny as read-only, unless the operator's own settings open the sandbox.
func claudeRecordInspect(sb Sandbox, seatOverrides envOverrides) Sandbox {
	if claudeOperatorKeepsSandbox(seatOverrides) {
		sb.Type = "readOnly"
		sb.WritableRoots = nil
	}
	return sb
}

// claudeOperatorKeepsSandbox reports whether the operator's user settings leave
// the denial whole: no command excluded from the sandbox, which Claude runs
// outside it, and filesystem isolation not switched off. Settings that cannot be
// read leave it in doubt. An organization's managed settings are not read.
func claudeOperatorKeepsSandbox(seatOverrides envOverrides) bool {
	dir := claudeExplicitConfigDir(seatOverrides)
	if dir == "" {
		// The HOME the run is started with, where the seat gives one.
		home, err := os.UserHomeDir()
		for _, entry := range seatOverrides.set {
			if v, ok := strings.CutPrefix(entry, "HOME="); ok {
				home, err = v, nil
			}
		}
		if err != nil || home == "" {
			return false
		}
		dir = filepath.Join(home, ".claude")
	}
	raw, err := readSmallRegularFile(filepath.Join(dir, "settings.json"), maxClaudeIdentityFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	var settings struct {
		Sandbox struct {
			ExcludedCommands []json.RawMessage `json:"excludedCommands"`
			Filesystem       struct {
				Disabled bool `json:"disabled"`
			} `json:"filesystem"`
		} `json:"sandbox"`
	}
	if json.Unmarshal(raw, &settings) != nil {
		return false
	}
	return len(settings.Sandbox.ExcludedCommands) == 0 && !settings.Sandbox.Filesystem.Disabled
}

func parseAllowedDomainsEnv() []string {
	raw := strings.TrimSpace(os.Getenv("WAYLODE_ALLOWED_DOMAINS"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseClaudeSettingsFromArgs(args []string) (sandbox.ClaudeSettings, bool) {
	for i := 0; i < len(args); i++ {
		var val string
		switch {
		case args[i] == "--settings" && i+1 < len(args):
			val = args[i+1]
		case strings.HasPrefix(args[i], "--settings="):
			val = strings.TrimPrefix(args[i], "--settings=")
		default:
			continue
		}
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			continue
		}
		var raw []byte
		if strings.HasPrefix(trimmed, "{") {
			raw = []byte(trimmed)
		} else {
			fileBytes, err := readSmallRegularFile(trimmed, maxClaudeIdentityFileBytes)
			if err != nil {
				continue
			}
			raw = fileBytes
		}
		var parsed sandbox.ClaudeSettings
		if json.Unmarshal(raw, &parsed) == nil {
			return parsed, true
		}
	}
	return sandbox.ClaudeSettings{}, false
}

// claudeExplicitConfigDir is the CLAUDE_CONFIG_DIR a run is started with, or ""
// when none is set.
func claudeExplicitConfigDir(seatOverrides envOverrides) string {
	configDir := ""
	for _, entry := range seatOverrides.set {
		if v, ok := strings.CutPrefix(entry, "CLAUDE_CONFIG_DIR="); ok {
			configDir = v
			break
		}
	}
	if configDir == "" {
		// Only consult CLAUDE_CONFIG_DIR when explicitly set; do not couple
		// default runs to ambient ~/.claude/settings.json unless explicitly configured.
		unsetConfigDir := slices.Contains(seatOverrides.unsetKeys, "CLAUDE_CONFIG_DIR")
		if !unsetConfigDir {
			configDir = strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
		}
	}
	return configDir
}

func readClaudeSeatSandboxSettings(seatOverrides envOverrides) (sandbox.ClaudeSettings, bool) {
	configDir := claudeExplicitConfigDir(seatOverrides)
	if configDir == "" {
		return sandbox.ClaudeSettings{}, false
	}
	raw, err := readSmallRegularFile(filepath.Join(configDir, "settings.json"), maxClaudeIdentityFileBytes)
	if err != nil {
		return sandbox.ClaudeSettings{}, false
	}
	var parsed sandbox.ClaudeSettings
	if json.Unmarshal(raw, &parsed) != nil {
		return sandbox.ClaudeSettings{}, false
	}
	return parsed, true
}
