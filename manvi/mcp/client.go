package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// serverError is a JSON-RPC error a server answered a call with. It unwraps to
// the *RPCError, so a caller can read the code and data (-32022 carries the
// revisions the server does serve) instead of matching the message.
type serverError struct {
	server string
	rpc    *RPCError
}

func (e *serverError) Error() string {
	if e.rpc == nil {
		return fmt.Sprintf("mcp: %s returned an unknown error", e.server)
	}
	if data := formatRPCErrorData(e.rpc.Data); data != "" {
		return fmt.Sprintf("mcp: %s returned error: %s (code %d; data: %s)", e.server, e.rpc.Message, e.rpc.Code, data)
	}
	return fmt.Sprintf("mcp: %s returned error: %s (code %d)", e.server, e.rpc.Message, e.rpc.Code)
}

func formatRPCErrorData(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var compact bytes.Buffer
	if json.Compact(&compact, trimmed) == nil {
		return truncateForMessage(compact.String())
	}
	return truncateForMessage(string(trimmed))
}

func (e *serverError) Unwrap() error { return e.rpc }

// ServerConfig configures an MCP server process.
type ServerConfig struct {
	Name    string            `json:"name,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	// Timeout is the upper bound on how long any call to this server may wait,
	// even when the caller context carries a longer deadline. It decodes as a
	// time.Duration (nanoseconds), so `"timeout": 30` is thirty nanoseconds; a
	// declaration read from a file that sets it is therefore refused and pointed
	// at TimeoutSeconds. Only a program declaration may set it, bounded to
	// [0, maxTimeoutSeconds] seconds; it is covered by the authorization
	// fingerprint when non-zero.
	Timeout time.Duration `json:"timeout,omitempty"`
	// TimeoutSeconds is Timeout in whole seconds, bounded by maxTimeoutSeconds
	// and covered by the authorization fingerprint. It applies when Timeout is
	// unset.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// StartupTimeoutSeconds bounds how long server startup (the initialize
	// handshake) may take, in whole seconds, bounded by maxTimeoutSeconds and
	// covered by the authorization fingerprint when non-zero. When unset,
	// startup falls back to Timeout, then TimeoutSeconds, and finally
	// defaultInitTimeout.
	StartupTimeoutSeconds int `json:"startup_timeout_seconds,omitempty"`
	// EnvPassthrough names variables to forward from this process's own
	// environment, for a declaration that needs a secret it must not carry in
	// plaintext.
	//
	// It exists so the allowlist below is usable rather than something
	// operators route around by pasting a live token into a tracked file.
	// Forwarding is opt-in, per server and per variable, and the names are
	// covered by the authorization fingerprint — so a declaration cannot start
	// forwarding a new variable without being authorized again.
	EnvPassthrough []string `json:"env_passthrough,omitempty"`
	// Sandbox opts this server into containment. Containment is off by default
	// (owner ruling ft-aeb570dc): with no sandbox block a server launches exactly
	// as it did before sandboxing existed, whatever its origin. When present it
	// is covered by the authorization fingerprint, so any change to posture or
	// egress needs authorizing again; a workspace declaration may not use it to
	// widen access (see validateDeclaration).
	Sandbox *SandboxConfig `json:"sandbox,omitempty"`

	// Origin says where this declaration came from, and it is deliberately not
	// settable from JSON: a file in a checked-out tree must not be able to
	// claim it was registered in-process. Manager.register stamps it.
	Origin Origin `json:"-"`
	// Source names the file this declaration was read from, so a refusal can
	// tell an operator which file to go and look at. Also not settable from
	// JSON, for the same reason.
	Source string `json:"-"`
	// Roots are the workspace root URIs answered to the server's "roots/list".
	// A server the Manager starts is given the Manager's repository root here,
	// whatever the declaration held (see Manager.connect). Not settable from
	// JSON and excluded from authorization fingerprints.
	Roots []Root `json:"-"`
}

// Client is a JSON-RPC 2.0 client connected to an MCP server process over stdio.
type Client struct {
	cfg         ServerConfig
	cmd         *exec.Cmd
	wrapped     *sandbox.WrappedCommand
	egressProxy *sandbox.EgressProxy
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	stderr      io.ReadCloser
	writerMu    sync.Mutex
	// writeWedged latches once a stdin write has run past writeTimeout. See
	// writeFrame: after that the framing on stdin can no longer be accounted
	// for, so the connection is finished rather than reused.
	writeWedged atomic.Bool
	reqCounter  atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan *Response

	// beforeWait, when set, runs in Call after the request is written and
	// before it waits. It exists so a test can make a reply and a cancelled
	// context both ready at the moment Call selects, which is otherwise a race
	// that cannot be arranged on demand. Nil outside tests.
	beforeWait func(id int64, respCh chan *Response)

	// initMu guards the three fields below and is only ever held for a few
	// instructions, never across a request: a second Initialize caller must be
	// able to wait on its own context, and it cannot while queued on a mutex.
	initMu sync.Mutex
	// initResult is set once, by the flight that completed the handshake and
	// sent notifications/initialized. It is never cleared.
	initResult *InitializeResult
	// initFatal is the error that ended the session's handshake for good. See
	// Initialize.
	initFatal error
	// initFlight is the handshake in progress, nil when none is.
	initFlight *initFlight
	closed     atomic.Bool
	doneCh     chan struct{}
	// handshakeDead is set when the handshake ends fatally, before any waiter is
	// released. The flight closes the client right after releasing them (Close
	// waits on the child, so it cannot come first), and a waiter could ask Alive
	// in between and be handed this session again. Alive, send and Notify treat
	// it as closed; Close itself still runs, once, from whoever gets there first.
	handshakeDead atomic.Bool
	// beforeHandshakeClose, when set (by tests only, before the handshake
	// starts), runs after a fatal handshake has released its waiters and before
	// the client is closed, so the window between the two can be held open.
	beforeHandshakeClose func()
	// streamEnded is set by the read loop as soon as stdout ends, before it
	// releases the calls still waiting. doneCh closes only after that release,
	// so a caller released by it could ask Alive in between and be handed this
	// corpse again. See Alive.
	streamEnded atomic.Bool
	// exited is closed once the child has been reaped. One goroutine, reap,
	// owns cmd.Wait; nothing else waits on the process. Nil on a Client built
	// without a process, which is only ever a test's.
	exited       chan struct{}
	stderrDone   chan struct{}
	serverErrors []string
	// droppedErrors counts the oldest entries pushed out of serverErrors.
	droppedErrors int
	// coalesceKey and coalesceCount describe a run of identical-kind records
	// currently held in the last slot of serverErrors, so a server repeating
	// one kind of notice produces one entry and a count.
	coalesceKey   string
	coalesceCount int
	errMu         sync.Mutex

	toolsMu          sync.RWMutex
	cachedTools      map[string]Tool
	onToolCacheClear func()

	rootsMu sync.RWMutex
	roots   []Root
}

const (
	// maxStdoutLine bounds one JSON-RPC frame from the server. A line past it
	// is skipped with a recorded diagnostic rather than allowed to end the
	// session: the next line may be perfectly good.
	maxStdoutLine = 16 << 20
	// maxStderrLine bounds one retained stderr line. Diagnostics are worth
	// keeping only while they are small; a server emitting megabyte log lines
	// must not grow the retained buffer without bound. A line past it is
	// skipped — with a diagnostic saying so — and draining continues, because a
	// stderr reader that stops is a child that blocks in write(2).
	maxStderrLine = 1 << 20
	// defaultCallTimeout is the default upper bound on every call when neither
	// Timeout nor TimeoutSeconds is configured. An unbounded wait on a wedged
	// server freezes the whole tool surface; operators who need longer set
	// Timeout or TimeoutSeconds in the server config.
	defaultCallTimeout = 120 * time.Second
	// writeTimeout bounds how long a stdin write may block. A child that
	// stopped draining its stdin while its stdout stays alive would otherwise
	// hold writerMu forever and freeze every other call in the queue.
	writeTimeout = 5 * time.Second
	// waitDelay bounds how long descendants may keep holding the stdio pipes
	// once the direct child is gone.
	waitDelay = 3 * time.Second
	// stderrDrainBound is how long the stdout reader waits for the stderr
	// reader to finish after stdout ends. A server that explains its death
	// and exits writes that line and closes both pipes together, and the
	// stdout EOF can be observed first. Failing the pending call at that
	// moment reports a bare close and an empty Diagnostics, which is what
	// GitHub's macOS runner did to TestWhatTheServerSaysAboutItsFailureReachesTheCaller.
	stderrDrainBound = 2 * time.Second
)

// Caps on everything a server sends back.
//
// Every byte here is attacker-controlled: the server is a separate program,
// frequently one a checked-out repository asked for, and its listings are
// pasted straight into a model's context. Unbounded, a server could answer
// tools/list with 120,000 tools or a 15 MiB description and exhaust the harness
// before anyone read a word of it. A listing past a cap is refused whole rather
// than truncated, because a truncated listing is a capped sample that reads
// like complete coverage.
const (
	maxToolsPerServer     = 4096
	maxToolNameLen        = 256
	maxToolDescLen        = 64 << 10
	maxToolSchemaBytes    = 256 << 10
	maxResourcesPerServer = 4096
	maxResourceFieldLen   = 8 << 10
	// maxResourceReadBytes bounds one resources/read reply. The frame cap
	// above stops a single read costing 16 MiB of process memory, but the
	// contents of a read go somewhere the frame cap was never about: straight
	// into a model's context, chosen entirely by the server. Refused whole
	// rather than trimmed, for the reason the listings above are: a trimmed
	// resource is a partial file that reads like the file.
	maxResourceReadBytes = 1 << 20
	// maxDiagnosticsInError bounds how much recorded server chatter travels on
	// a returned error.
	maxDiagnosticsInError = 5
	// unroutablePreview bounds how much of an unroutable frame, or of a
	// recorded diagnostic, is quoted back. A server that emits megabytes of
	// junk must not have those megabytes copied into an error message.
	unroutablePreview = 200
)

// baseEnvAllowlist is the entire set of this process's environment variables an
// MCP child may inherit.
//
// It is an allowlist and not a denylist on purpose. cmd.Env used to be
// os.Environ(), so a weather server was handed the harness's model API key, its
// cloud credentials, its forge token and its SSH agent socket — 58 variables,
// of which it needed none. A denylist of credential names is wrong the moment
// anybody invents a new one; naming what may pass is wrong only for variables
// nobody thought of, and those fail loudly and get added here.
//
// Nothing on this list carries authority. Absent, and deliberately: every name
// in credentials.DefaultRequirements, SSH_AUTH_SOCK, the AWS and forge
// families, and the proxy variables — an http_proxy value routinely carries a
// username and password inside its URL.
var baseEnvAllowlist = []string{
	"PATH",
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"LANG",
	"LANGUAGE",
	"LC_ALL",
	"LC_CTYPE",
	"LC_MESSAGES",
	"TZ",
	"TMPDIR",
	"TERM",
	// The Windows spellings of the same few things. They are simply absent on
	// unix, where looking them up finds nothing, so this needs no build tag.
	"SystemRoot",
	"SystemDrive",
	"windir",
	"COMSPEC",
	"PATHEXT",
	"TEMP",
	"TMP",
	"USERPROFILE",
	"APPDATA",
	"LOCALAPPDATA",
	"ProgramData",
	"NUMBER_OF_PROCESSORS",
	"OS",
}

// buildEnv constructs the child's entire environment explicitly.
//
// The result is never nil, and that matters more than it looks: os/exec reads a
// nil Env as "inherit everything", so a bug that produced no entries would
// quietly restore the leak this replaces instead of producing an empty
// environment.
func buildEnv(cfg ServerConfig, workdir string) []string {
	return buildEnvKeyed(cfg, workdir, childenv.Key)
}

// ChildEnv is the environment a declared server is started with, for a caller
// that starts one itself: the base allowlist, what cfg sets, and the names it
// asks to be passed through. Nothing else of this process's environment is in it.
func ChildEnv(cfg ServerConfig, workdir string) []string {
	return sandbox.SanitizedSandboxEnv(buildEnv(cfg, workdir))
}

// buildEnvKeyed is buildEnv with the name comparison supplied. On Windows a
// declared `Path` and an inherited `PATH` are one variable, and exec's
// last-wins rule would let the inherited one override the declared one if both
// were emitted.
func buildEnvKeyed(cfg ServerConfig, workdir string, nameKey func(string) string) []string {
	env := make([]string, 0, len(baseEnvAllowlist)+len(cfg.Env)+len(cfg.EnvPassthrough)+1)
	seen := make(map[string]bool)
	add := func(k, v string) {
		if k == "" || seen[nameKey(k)] {
			return
		}
		seen[nameKey(k)] = true
		env = append(env, k+"="+v)
	}

	// Declared values first: an explicit declaration outranks the inherited
	// default for the same name.
	keys := make([]string, 0, len(cfg.Env))
	for k := range cfg.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(k, cfg.Env[k])
	}
	for _, k := range cfg.EnvPassthrough {
		if v, ok := os.LookupEnv(k); ok {
			add(k, v)
		}
	}
	for _, k := range baseEnvAllowlist {
		if v, ok := os.LookupEnv(k); ok {
			add(k, v)
		}
	}
	if workdir != "" {
		add("PWD", workdir)
	}
	return env
}

// Package-level sandbox seams overridden only in unit tests.
var (
	wrapSandboxExec             = sandbox.WrapExecCommand
	wrapSandboxContainer        = sandbox.WrapContainerCommand
	startSandboxEgressProxy     = sandbox.StartEgressProxy
	detectSandboxOuterContainer = sandbox.DetectOuterContainer
	currentSandboxPosture       = sandbox.CurrentIsolationPosture
)

// SandboxConfig is a declaration's sandbox block: the isolation policy, plus
// the image a container posture runs in. There is no default image: container
// posture needs one, digest-pinned or already present locally.
type SandboxConfig struct {
	sandbox.IsolationPolicy
	Image string `json:"image,omitempty"`
}

// resolveMCPIsolationPolicy determines the effective sandbox policy for a
// declaration that carries a sandbox block, and whether a local sandbox wrapper
// should be applied. A declaration without one is never routed here.
func resolveMCPIsolationPolicy(cfg ServerConfig, inOuterContainer bool) (sandbox.IsolationPolicy, bool, error) {
	if cfg.Sandbox == nil {
		return sandbox.IsolationPolicy{}, false, fmt.Errorf("mcp: server %q has no sandbox block", cfg.Name)
	}
	{
		p := cfg.Sandbox.IsolationPolicy
		if p.Posture == "" {
			if inOuterContainer {
				p.Posture = sandbox.PostureContainer
			} else {
				p.Posture = sandbox.PostureContained
			}
		}
		if !p.Posture.Valid() {
			return sandbox.IsolationPolicy{}, false, fmt.Errorf("mcp: server %q has invalid sandbox posture %q", cfg.Name, p.Posture)
		}
		if p.Runtime != "" && !p.Runtime.Valid() {
			return sandbox.IsolationPolicy{}, false, fmt.Errorf("mcp: server %q has invalid sandbox runtime %q", cfg.Name, p.Runtime)
		}
		if p.Egress.Mode == "" {
			p.Egress.Mode = sandbox.EgressDenyAll
			p.Egress.DenyRawIPs = true
		}
		if !p.Egress.Mode.Valid() {
			return sandbox.IsolationPolicy{}, false, fmt.Errorf("mcp: server %q has invalid egress mode %q", cfg.Name, p.Egress.Mode)
		}
		return p, p.Posture != sandbox.PostureNative, nil
	}
}

// NewClient spawns a new MCP server subprocess and connects stdio pipes.
func NewClient(cfg ServerConfig) (*Client, error) {
	return newClientWithContext(context.Background(), cfg)
}

func newClientWithContext(ctx context.Context, cfg ServerConfig) (*Client, error) {
	if cfg.Command == "" {
		return nil, errors.New("mcp: server command is required")
	}

	parentPosture := currentSandboxPosture()

	if cfg.Sandbox == nil {
		// Enforce monotonic containment even when no sandbox block is declared:
		// a contained or container parent can never spawn a native child.
		if !sandbox.CanSpawnChild(parentPosture, sandbox.PostureNative) {
			return nil, fmt.Errorf("mcp: monotonic containment refusal for %s: parent posture %q cannot spawn child with posture %q",
				cfg.Name, parentPosture, sandbox.PostureNative)
		}
		// Containment is opt-in on a native host. With no sandbox block the
		// server launches unwrapped without an outer-container probe, while
		// still sanitizing socket-forwarding / daemon-control env vars.
		cmd := exec.Command(cfg.Command, cfg.Args...)
		if cfg.Cwd != "" {
			cmd.Dir = cfg.Cwd
		}
		// The child's environment is constructed, never inherited, and sanitized.
		cmd.Env = sandbox.SanitizedSandboxEnv(buildEnv(cfg, cmd.Dir))
		return startClient(cfg, cmd, nil, nil)
	}

	_, inOuterContainer := detectSandboxOuterContainer()
	effPolicy, enforceSandbox, err := resolveMCPIsolationPolicy(cfg, inOuterContainer)
	if err != nil {
		return nil, err
	}

	// Enforce monotonic containment: a contained or container parent can never
	// spawn a less-isolated MCP server.
	if !sandbox.CanSpawnChild(parentPosture, effPolicy.Posture) {
		return nil, fmt.Errorf("mcp: monotonic containment refusal for %s: parent posture %q cannot spawn child with posture %q",
			cfg.Name, parentPosture, effPolicy.Posture)
	}

	// The child's environment is constructed, never inherited, and sanitized to
	// strip socket-forwarding / daemon-control variables.
	childEnv := sandbox.SanitizedSandboxEnv(buildEnv(cfg, cfg.Cwd))

	var (
		cmd         *exec.Cmd
		wrapped     *sandbox.WrappedCommand
		egressProxy *sandbox.EgressProxy
	)
	cleanupSandbox := func() {
		if wrapped != nil {
			_ = wrapped.Close()
		}
		if egressProxy != nil {
			_ = egressProxy.Close()
		}
	}

	if enforceSandbox && !inOuterContainer {
		worktreeRoot := cfg.Cwd
		if worktreeRoot == "" {
			if wd, wdErr := os.Getwd(); wdErr == nil {
				worktreeRoot = wd
			}
		}

		egressPolicy := effPolicy.Egress
		if egressPolicy.Mode == sandbox.EgressAllowlist {
			proxy, pErr := startSandboxEgressProxy(ctx, egressPolicy)
			if pErr != nil {
				return nil, fmt.Errorf("mcp: starting egress proxy for %s: %w", cfg.Name, pErr)
			}
			egressProxy = proxy
			egressPolicy.EnforcedByProxy = true
		}

		childArgv := make([]string, 0, 1+len(cfg.Args))
		childArgv = append(childArgv, cfg.Command)
		childArgv = append(childArgv, cfg.Args...)

		switch effPolicy.Posture {
		case sandbox.PostureContained:
			wsSpec := sandbox.WorkspaceSpec{
				WorktreeRoot:  worktreeRoot,
				WritableRoots: effPolicy.WritableRoots,
				DenyRead:      effPolicy.DenyRead,
				DenyWrite:     effPolicy.DenyWrite,
				EgressMode:    egressPolicy.Mode,
				EgressPolicy:  &egressPolicy,
			}
			if egressProxy != nil {
				wsSpec.ProxyPort = egressProxy.Port()
				childEnv = egressProxy.Env(childEnv)
			}
			w, wErr := wrapSandboxExec(ctx, wsSpec, childArgv)
			if wErr != nil {
				cleanupSandbox()
				return nil, fmt.Errorf("mcp: sandboxing %s: %w", cfg.Name, wErr)
			}
			wrapped = w

		case sandbox.PostureContainer:
			cSpec := sandbox.ContainerSpec{
				WorktreeRoot:           worktreeRoot,
				WritableRoots:          effPolicy.WritableRoots,
				DenyRead:               effPolicy.DenyRead,
				DenyWrite:              effPolicy.DenyWrite,
				Runtime:                effPolicy.Runtime,
				Image:                  cfg.Sandbox.Image,
				Limits:                 effPolicy.Limits,
				Egress:                 egressPolicy,
				Env:                    childEnv,
				AllowDevcontainer:      effPolicy.AllowDevcontainer,
				BreakGlassDevcontainer: effPolicy.BreakGlassDevcontainer,
			}
			if egressProxy != nil {
				cSpec.ProxyAddr = egressProxy.Addr()
				cSpec.ProxySocketPath = egressProxy.UnixSocketPath()
			}
			w, wErr := wrapSandboxContainer(ctx, cSpec, childArgv)
			if wErr != nil {
				cleanupSandbox()
				return nil, fmt.Errorf("mcp: container-isolating %s: %w", cfg.Name, wErr)
			}
			wrapped = w

		default:
			cleanupSandbox()
			return nil, fmt.Errorf("mcp: unsupported sandbox posture %q for %s", effPolicy.Posture, cfg.Name)
		}

		if len(wrapped.Argv) == 0 {
			cleanupSandbox()
			return nil, fmt.Errorf("mcp: sandbox wrapper produced empty argv for %s", cfg.Name)
		}
		cmd = exec.Command(wrapped.Argv[0], wrapped.Argv[1:]...)
		if len(wrapped.ExtraFiles) > 0 {
			cmd.ExtraFiles = append(cmd.ExtraFiles, wrapped.ExtraFiles...)
		}
	} else {
		cmd = exec.Command(cfg.Command, cfg.Args...)
	}

	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	cmd.Env = childEnv
	return startClient(cfg, cmd, wrapped, egressProxy)
}

// startClient starts cmd, whose Env the caller has already constructed, and
// connects its stdio. wrapped and egressProxy, when set, belong to the client
// from here on: they are released on every failure path and by Close and reap.
func startClient(cfg ServerConfig, cmd *exec.Cmd, wrapped *sandbox.WrappedCommand, egressProxy *sandbox.EgressProxy) (*Client, error) {
	cleanupSandbox := func() {
		if wrapped != nil {
			_ = wrapped.Close()
		}
		if egressProxy != nil {
			_ = egressProxy.Close()
		}
	}
	if cmd.Env == nil {
		cleanupSandbox()
		return nil, fmt.Errorf("mcp: %s has no constructed environment; refusing to let it inherit this process's", cfg.Name)
	}
	proc.ConfigureOwnGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupSandbox()
		return nil, fmt.Errorf("mcp: creating stdin pipe for %s: %w", cfg.Name, err)
	}
	// The child's output goes to pipes this client made, not to cmd.StdoutPipe.
	// Wait closes the read end of a StdoutPipe as soon as the child exits, which
	// discards whatever the child wrote last and this client had not read yet; a
	// pipe of our own is read until it ends, and closed by us when whatever kept
	// it open has had waitDelay to finish (see reap).
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		cleanupSandbox()
		return nil, fmt.Errorf("mcp: creating stdout pipe for %s: %w", cfg.Name, err)
	}
	stderr, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stdoutW.Close()
		cleanupSandbox()
		return nil, fmt.Errorf("mcp: creating stderr pipe for %s: %w", cfg.Name, err)
	}
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW

	startErr := cmd.Start()
	// The child holds its own copies. Ours must go, or the read ends never see
	// the end of the stream.
	_ = stdoutW.Close()
	_ = stderrW.Close()
	if startErr != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		cleanupSandbox()
		return nil, fmt.Errorf("mcp: starting process %s (%s): %w", cfg.Name, cfg.Command, startErr)
	}

	// Only the roots the caller named. The cwd is not a fallback: a user-level
	// declaration can start a server anywhere, and advertising where it runs
	// would tell it about a directory outside the repository.
	initialRoots := normalizeRoots(cfg.Roots)

	c := &Client{
		cfg:         cfg,
		cmd:         cmd,
		wrapped:     wrapped,
		egressProxy: egressProxy,
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		pending:     make(map[int64]chan *Response),
		doneCh:      make(chan struct{}),
		exited:      make(chan struct{}),
		stderrDone:  make(chan struct{}),
		roots:       initialRoots,
	}

	go c.readLoop()
	go c.stderrLoop()
	go c.reap()

	return c, nil
}

// reap is the one goroutine that waits on the child. When the child is gone it
// kills the process group it led, and then holds the stream to waitDelay.
//
// The group is killed here, in the instant after Wait, and not later in Close:
// a process group is named by the leader's pid, and once the leader has been
// reaped that pid is free to be given to an unrelated process, so a kill(-pid)
// issued at some arbitrary later time could land on a stranger. Straight after
// Wait the group, if it has any member left, still holds the pid, so this is the
// last moment the number is certain to mean this server's descendants. They are
// the ones that inherited the pipes and would keep the stream open for as long as
// they lived, which is what made a server that had exited look alive.
//
// A process that left the group (setsid) can still hold the pipes; for that,
// past waitDelay they are closed, which ends the read loops and so the client's
// life.
func (c *Client) reap() {
	_ = c.cmd.Wait()
	proc.KillGroup(c.cmd.Process.Pid)
	if c.wrapped != nil {
		_ = c.wrapped.Close()
	}
	close(c.exited)

	timer := time.NewTimer(waitDelay)
	defer timer.Stop()
	select {
	case <-c.doneCh:
	case <-timer.C:
		_ = c.stdout.Close()
		_ = c.stderr.Close()
	}
}

// stderrLoop records stderr diagnostics from the MCP server.
//
// It reads with the same readLimitedLine/drainToNewline pattern as stdout
// rather than with a bufio.Scanner. A Scanner stops *permanently* on
// ErrTooLong — it does not skip the token and carry on — so one oversized log
// line ended stderr draining for the life of the process: the child's stderr
// pipe filled, the child blocked in write(2) before it could answer, and every
// later call ran out its full timeout. And ErrTooLong was explicitly filtered
// out of the diagnostics, so a reader that had stopped reported exactly what a
// reader that ran clean reports — nothing. A check that could not run must
// never report the same result as a check that ran and passed, so the skip is
// recorded and draining continues.
func (c *Client) stderrLoop() {
	defer close(c.stderrDone)
	reader := bufio.NewReaderSize(c.stderr, 64*1024)
	for {
		line, err := readLimitedLine(reader, maxStderrLine)
		switch {
		case err == nil:
			c.recordError(strings.TrimRight(string(line), "\r\n"))
			continue
		case errors.As(err, new(errLineTooLarge)):
			c.recordError(fmt.Sprintf("stderr line skipped: %v", err))
			continue
		case errors.Is(err, io.EOF), errors.Is(err, os.ErrClosed):
		default:
			c.recordError(fmt.Sprintf("stderr reader failed: %v", err))
		}
		return
	}
}

// maxServerErrors bounds the retained record.
const maxServerErrors = 100

// recordError appends a diagnostic from one of the reader goroutines.
//
// The record is a ring that keeps the newest maxServerErrors entries: the
// diagnostic that explains a death is the last thing a server says, and a
// buffer that kept the first entries let a chatty or hostile server fill it
// before that. What was pushed out is counted, not hidden, and
// diagnosticsSuffix reports the count. Server-controlled text is escaped here,
// the one owner every record passes through, so a stderr line or a frame
// snippet cannot carry raw newlines or terminal escapes into an error message.
func (c *Client) recordError(msg string) {
	msg = hygiene.EscapeLine(msg)
	c.errMu.Lock()
	c.appendErrorLocked(msg)
	c.coalesceKey = ""
	c.errMu.Unlock()
}

// recordCoalesced records msg under key, folding a run of consecutive records
// with the same key into one entry that carries the latest text and a count.
func (c *Client) recordCoalesced(key, msg string) {
	msg = hygiene.EscapeLine(msg)
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.coalesceKey == key && len(c.serverErrors) > 0 {
		c.coalesceCount++
		c.serverErrors[len(c.serverErrors)-1] = fmt.Sprintf("%s (repeated %d times; latest shown)", msg, c.coalesceCount)
		return
	}
	c.appendErrorLocked(msg)
	c.coalesceKey, c.coalesceCount = key, 1
}

func (c *Client) appendErrorLocked(msg string) {
	if len(c.serverErrors) >= maxServerErrors {
		copy(c.serverErrors, c.serverErrors[1:])
		c.serverErrors = c.serverErrors[:len(c.serverErrors)-1]
		c.droppedErrors++
	}
	c.serverErrors = append(c.serverErrors, msg)
}

// Diagnostics returns what the server said about itself on stderr, plus the
// protocol violations the read loop recorded.
//
// It exists because this record had no reader at all. Both goroutines above
// have collected it since the client was written and nothing ever asked for
// it, so a server that explained its own failure on stderr — a missing
// interpreter, a rejected token, a stack trace — explained it to a slice that
// was discarded when the client was closed. The operator saw "server exited
// unexpectedly" and nothing else.
// awaitStderr waits until the stderr reader has returned, or until
// stderrDrainBound. A reader that already finished returns immediately.
func (c *Client) awaitStderr() {
	timer := time.NewTimer(stderrDrainBound)
	defer timer.Stop()
	select {
	case <-c.stderrDone:
	case <-timer.C:
	}
}

// awaitExit waits for the read loop to finish, which includes draining stderr,
// for at most stderrDrainBound or until ctx ends. A server that is still alive
// after its stdin broke is not waited on past that bound.
func (c *Client) awaitExit(ctx context.Context) {
	timer := time.NewTimer(stderrDrainBound)
	defer timer.Stop()
	select {
	case <-c.doneCh:
	case <-ctx.Done():
	case <-timer.C:
	}
}

// It holds the newest entries only; diagnosticsSuffix says how many older ones
// were pushed out.
func (c *Client) Diagnostics() []string {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return append([]string(nil), c.serverErrors...)
}

// diagnosticsSuffix renders the tail of that record for an error message. This
// is the reader that matters: a failure the server already explained must
// arrive carrying the explanation.
func (c *Client) diagnosticsSuffix() string {
	c.errMu.Lock()
	diags := append([]string(nil), c.serverErrors...)
	dropped := c.droppedErrors
	c.errMu.Unlock()
	if len(diags) == 0 {
		return ""
	}
	if len(diags) > maxDiagnosticsInError {
		dropped += len(diags) - maxDiagnosticsInError
		diags = diags[len(diags)-maxDiagnosticsInError:]
	}
	for i, d := range diags {
		diags[i] = truncateForMessage(d)
	}
	out := " — the server reported: " + strings.Join(diags, " | ")
	if dropped > 0 {
		out += fmt.Sprintf(" (%d earlier entries dropped)", dropped)
	}
	return out
}

// truncateForMessage bounds server-controlled text for an error message and
// escapes its control characters, so it cannot forge lines or repaint a
// terminal. The cut is made on the raw text, so the preview bound holds in
// source bytes.
func truncateForMessage(s string) string {
	return hygiene.EscapeLine(truncateTo(strings.TrimSpace(s), unroutablePreview))
}

// truncateTo cuts s to at most n bytes without leaving a partial rune behind.
func truncateTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// Alive reports whether the server process is still producing stdout. A client
// whose read loop has ended is dead regardless of whether anyone called Close,
// and a closed client is dead before its read loop has finished noticing: the
// Manager uses this to replace a crashed or retired server instead of handing
// out a corpse to every later call.
func (c *Client) Alive() bool {
	if c.closed.Load() || c.handshakeDead.Load() || c.streamEnded.Load() {
		return false
	}
	select {
	case <-c.doneCh:
		return false
	default:
		return true
	}
}

// Done exposes the channel closed when the server's stdout ends.
func (c *Client) Done() <-chan struct{} { return c.doneCh }

// readLimitedLine returns one line including its trailing newline, if it had
// one. The final unterminated line at EOF counts as a line, matching the
// bufio.Scanner semantics this replaced. A line longer than limit is drained
// to its terminator and reported as errLineTooLarge rather than ending the
// stream: one runaway frame must not convert a healthy session into permanent
// tool failure.
//
// The prefix is kept because whether an over-cap frame was a JSON-RPC frame or
// server chatter decides who has to hear about it. `xxxxx…` on stdout is a
// noisy server and the session carries on; a 17 MiB line that opens with `{`
// was a reply, and the request it was a reply to must be failed rather than
// left to sit out its full timeout on a response that is never coming.
// It carries the limit it exceeded as well, because both streams use this
// reader with different bounds; naming maxStdoutLine unconditionally reported
// the wrong number for a skipped stderr line.
type errLineTooLarge struct {
	prefix []byte
	limit  int
}

func (e errLineTooLarge) Error() string {
	return fmt.Sprintf("server emitted a line exceeding %d bytes", e.limit)
}

func readLimitedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		switch {
		case err == nil:
			if buf == nil {
				// The line fit in the buffer, so the window ReadSlice returned
				// is handed back uncopied. It is valid until the next read, and
				// both readers finish with a line before reading again:
				// dispatch decodes into fresh values and stderr converts to a
				// string.
				return chunk, nil
			}
			return append(buf, chunk...), nil
		case errors.Is(err, bufio.ErrBufferFull):
			buf = append(buf, chunk...)
			if len(buf) > limit {
				drainToNewline(r)
				prefix := buf
				if len(prefix) > unroutablePreview {
					prefix = prefix[:unroutablePreview]
				}
				return nil, errLineTooLarge{prefix: append([]byte(nil), prefix...), limit: limit}
			}
		case err == io.EOF:
			if len(buf)+len(chunk) > 0 {
				return append(buf, chunk...), nil
			}
			return nil, io.EOF
		default:
			return append(buf, chunk...), err
		}
	}
}

// drainToNewline consumes through the next newline so a skipped oversized
// frame cannot leave its tail to be parsed as phantom responses.
func drainToNewline(r *bufio.Reader) {
	for {
		_, err := r.ReadSlice('\n')
		if err == nil || (err != nil && !errors.Is(err, bufio.ErrBufferFull)) {
			return
		}
	}
}

// readLoop processes incoming JSON-RPC lines from the server.
func (c *Client) readLoop() {
	defer close(c.doneCh)
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		line, err := readLimitedLine(reader, maxStdoutLine)
		var tooLarge errLineTooLarge
		switch {
		case err == nil:
		case errors.As(err, &tooLarge):
			c.recordError(err.Error())
			// A frame we deliberately did not read cannot be routed. If it
			// opened like a JSON-RPC frame it was somebody's reply, and the
			// caller waiting for that reply is told now rather than at the far
			// end of a two-minute timeout.
			if looksLikeRPCFrame(tooLarge.prefix) {
				c.failAllPending(fmt.Sprintf("%s and it was discarded unread; "+
					"the reply to this request cannot be recovered", err.Error()))
			}
			continue
		case errors.Is(err, io.EOF):
		case errors.Is(err, os.ErrClosed):
			// Closed by reap or Close, which is how a stream that a descendant
			// was holding open is ended; not a fault to report.
		default:
			c.recordError(fmt.Sprintf("stdout reader failed: %v", err))
		}
		if err != nil {
			break
		}
		if len(line) == 0 {
			continue
		}
		c.dispatch(line)
	}

	// stdout has ended, and the client is dead from here: said before any
	// waiting call is released below, so none of them can be handed it again.
	c.streamEnded.Store(true)
	c.clearToolCache()

	// The server's explanation of that ending is often still in the stderr
	// pipe. Failing the pending calls before it is read
	// reports a bare close for a death the server already explained.
	c.awaitStderr()

	// Flush all remaining pending requests on EOF
	c.pendingMu.Lock()
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
	c.pendingMu.Unlock()
}

// dispatch routes one stdout frame, and decides what to do with the ones it
// cannot route.
//
// The rule this replaces was a bare `continue` on every frame that did not
// unmarshal or did not carry a numeric id, which is how a hostile or merely
// broken server wedged a call for its full 120 seconds without anything
// anywhere recording that it had happened. The reply never arrived, the pending
// entry was never failed, and the diagnostic — if one was written at all — went
// to a slice with no reader.
//
// So frames are now classified rather than skipped:
//
//   - Carries a "method": a notification or a server-initiated request. Not a
//     reply to anything, correctly ignored.
//   - Routes to a pending id: delivered.
//   - Numeric id that is not pending: a late reply to a call that already
//     timed out or was cancelled. Normal, recorded, tolerated — failing live
//     calls over one of these would punish the wrong request.
//   - Not JSON-RPC shaped at all: server chatter on stdout, which plenty of
//     real servers emit. Recorded, tolerated.
//   - Anything else — unparseable but object-shaped, or reply-shaped with an
//     id this client cannot match — is a protocol violation. Correlation is no
//     longer trustworthy, so every in-flight call is failed with the reason.
//     The client stays alive; the ids it issues next are fresh, and the
//     Manager replaces it if the stream really is dead.
func (c *Client) dispatch(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		c.dispatchBatch(trimmed)
		return
	}
	c.dispatchObject(line)
}

func (c *Client) dispatchObject(line []byte) {
	resp, method, hasPayload, err := decodeFrame(line)
	switch {
	case errors.Is(err, errUnreadableFrame):
		c.recordError("ignored unreadable frame: " + truncateForMessage(string(line)))
		return
	case err != nil:
		if looksLikeRPCFrame(line) {
			reason := fmt.Sprintf("server %s emitted a frame that is not valid JSON-RPC: %v",
				c.Name(), err)
			c.recordError(reason)
			c.failAllPending(reason)
			return
		}
		c.recordError("ignored non-JSON output on stdout: " + truncateForMessage(string(line)))
		return
	}
	if method != "" {
		c.answerServerFrame(line, method)
		return
	}
	if !hasPayload {
		if resp.JSONRPC == "" {
			// A JSON object that is not claiming to be a JSON-RPC reply — a server
			// logging structured lines to stdout. Not ours to fail calls over.
			c.recordError("ignored non-JSON-RPC object on stdout: " + truncateForMessage(string(line)))
			return
		}
		reason := fmt.Sprintf("server %s emitted a JSON-RPC frame missing both result and error", c.Name())
		c.recordError(reason)
		c.failAllPending(reason)
		return
	}

	id, ok := numericID(resp.ID)
	if !ok && resp.ID == nil && resp.Error != nil {
		// The server could not read a request well enough to know whose it
		// was, and answers with an explicit "id": null (DevCouncil's server
		// since wave 6: a parse error, or -32600 for a frame over its size
		// bound). It is the server's own account of why the request failed, so
		// it is what the in-flight calls fail with — not "an id this client
		// cannot match", which names the envelope and drops the cause.
		reason := fmt.Sprintf("server %s could not read a request: %s (code %d)",
			c.Name(), truncateForMessage(resp.Error.Message), resp.Error.Code)
		c.recordError(reason)
		c.failAllPending(reason)
		return
	}
	if !ok {
		reason := fmt.Sprintf("server %s replied with an id this client cannot match (%s); "+
			"every request it issued uses a JSON number", c.Name(), renderID(resp.ID))
		c.recordError(reason)
		c.failAllPending(reason)
		return
	}

	c.deliverReply(id, resp)
}

func (c *Client) deliverReply(id int64, resp Response) {
	c.pendingMu.Lock()
	ch, waiting := c.pending[id]
	if waiting {
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()

	if !waiting || ch == nil {
		c.recordError(fmt.Sprintf("discarded a reply to request %d, which is no longer pending", id))
		return
	}
	ch <- &resp
}

type decodedBatchItem struct {
	raw        []byte
	resp       Response
	method     string
	hasPayload bool
	err        error
}

func (c *Client) negotiatedProtocolVersion() string {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.initResult == nil {
		return ""
	}
	return c.initResult.ProtocolVersion
}

func (c *Client) batchRepliesAllowed() bool {
	return c.negotiatedProtocolVersion() == ProtocolVersion20250326
}

// isRPCBatchItem reports whether one decoded array element claims to be a
// JSON-RPC object (or is a malformed JSON-RPC-shaped frame). An array with no
// such elements is plain stdout chatter and is ignored.
func isRPCBatchItem(item decodedBatchItem) bool {
	if item.err == nil {
		return item.method != "" || item.hasPayload || item.resp.JSONRPC != ""
	}
	if errors.Is(item.err, errUnreadableFrame) {
		return bytes.Contains(item.raw, []byte(`"jsonrpc"`))
	}
	return looksLikeRPCFrame(item.raw)
}

// dispatchBatch decodes a '['-prefixed stdout line.
//
// Plain non-RPC stdout lines starting with '[' (such as "[INFO] ready",
// "[1,2,3]", "[]", or structured log arrays without JSON-RPC objects) are
// ignored without disturbing live calls. When the array carries JSON-RPC
// elements, it is accepted only under MCP 2025-03-26 (the sole negotiated
// revision that permits JSON-RPC batching) and only when every element is valid;
// otherwise every in-flight call is failed immediately so callers never wait
// until timeout.
func (c *Client) dispatchBatch(trimmed []byte) {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		if looksLikeRPCBatchPrefix(trimmed) {
			reason := fmt.Sprintf("server %s emitted a batch frame that is not valid JSON-RPC: %v",
				c.Name(), err)
			c.recordError(reason)
			c.failAllPending(reason)
			return
		}
		c.recordError("ignored non-JSON output on stdout: " + truncateForMessage(string(trimmed)))
		return
	}
	if len(rawItems) == 0 {
		c.recordError("ignored non-JSON-RPC array on stdout: " + truncateForMessage(string(trimmed)))
		return
	}

	items := make([]decodedBatchItem, len(rawItems))
	hasRPC := false
	for i, raw := range rawItems {
		resp, method, hasPayload, err := decodeFrame(raw)
		items[i] = decodedBatchItem{
			raw:        raw,
			resp:       resp,
			method:     method,
			hasPayload: hasPayload,
			err:        err,
		}
		if isRPCBatchItem(items[i]) {
			hasRPC = true
		}
	}
	if !hasRPC {
		c.recordError("ignored non-JSON-RPC array on stdout: " + truncateForMessage(string(trimmed)))
		return
	}

	if !c.batchRepliesAllowed() {
		version := c.negotiatedProtocolVersion()
		if version == "" {
			version = "uninitialized"
		}
		reason := fmt.Sprintf("server %s emitted a JSON-RPC batch array under protocol %q; "+
			"batching is only supported under %s", c.Name(), version, ProtocolVersion20250326)
		c.recordError(reason)
		c.failAllPending(reason)
		return
	}

	// Phase 1: validate every element before routing any, so a partially invalid
	// batch fails all pending calls atomically rather than delivering a subset.
	type routedItem struct {
		raw    []byte
		method string
		id     int64
		resp   Response
	}
	routed := make([]routedItem, 0, len(items))
	for i, item := range items {
		if item.err != nil {
			reason := fmt.Sprintf("server %s emitted a JSON-RPC batch with invalid element %d: %v",
				c.Name(), i, item.err)
			c.recordError(reason)
			c.failAllPending(reason)
			return
		}
		if item.method != "" {
			routed = append(routed, routedItem{raw: item.raw, method: item.method})
			continue
		}
		if !item.hasPayload {
			reason := fmt.Sprintf("server %s emitted a JSON-RPC batch with element %d missing both result and error",
				c.Name(), i)
			c.recordError(reason)
			c.failAllPending(reason)
			return
		}
		id, ok := numericID(item.resp.ID)
		if !ok && item.resp.ID == nil && item.resp.Error != nil {
			reason := fmt.Sprintf("server %s could not read a request: %s (code %d)",
				c.Name(), truncateForMessage(item.resp.Error.Message), item.resp.Error.Code)
			c.recordError(reason)
			c.failAllPending(reason)
			return
		}
		if !ok {
			reason := fmt.Sprintf("server %s replied in a batch with an id this client cannot match (%s); "+
				"every request it issued uses a JSON number", c.Name(), renderID(item.resp.ID))
			c.recordError(reason)
			c.failAllPending(reason)
			return
		}
		routed = append(routed, routedItem{id: id, resp: item.resp})
	}

	// Phase 2: route all validated elements in order using single-frame rules.
	for _, r := range routed {
		if r.method != "" {
			c.answerServerFrame(r.raw, r.method)
			continue
		}
		c.deliverReply(r.id, r.resp)
	}
}

// answerServerFrame replies to a frame the server initiated. A notification
// (no id) needs nothing. A request (an id, any JSON type) must be answered by
// every party, or the server waits on it forever: "ping" gets the empty
// result the ping utility specifies, "roots/list" returns the client's active
// workspace roots, and every other method (including sampling and elicitation,
// which are not offered) gets -32601. The id is echoed byte for byte, so a
// string or large numeric id survives.
//
// Spec: modelcontextprotocol.io/specification/2025-11-25/basic/utilities/ping
// (the receiver MUST respond promptly with an empty response) and
// .../client/roots (clients supporting roots answer roots/list with file://
// URIs and notify on changes).
func (c *Client) answerServerFrame(line []byte, method string) {
	var probe struct {
		ID     json.RawMessage `json:"id"`
		Params struct {
			RequestID json.RawMessage `json:"requestId"`
			Reason    string          `json:"reason"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &probe) != nil || len(probe.ID) == 0 || string(probe.ID) == "null" {
		switch method {
		case "notifications/cancelled":
			// The server abandoned a request it issued, in its own id space, so
			// it says nothing about any Call of ours and is never matched
			// against pending ids; the spec asks only that the reason be logged.
			c.recordCoalesced("inbound-cancelled", fmt.Sprintf("server %s cancelled its request %q: %q",
				c.Name(), truncateTo(strings.TrimSpace(string(probe.Params.RequestID)), unroutablePreview),
				truncateTo(strings.TrimSpace(probe.Params.Reason), unroutablePreview)))
		case "notifications/tools/list_changed":
			c.clearToolCache()
		}
		return
	}
	reply := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *RPCError       `json:"error,omitempty"`
	}{JSONRPC: JSONRPCVersion, ID: probe.ID}
	switch method {
	case "ping":
		reply.Result = &struct{}{}
	case "roots/list":
		roots := c.Roots()
		if roots == nil {
			roots = []Root{}
		}
		reply.Result = ListRootsResult{Roots: roots}
	default:
		reply.Error = &RPCError{Code: CodeMethodNotFound, Message: "method not supported by this client: " + truncateForMessage(method)}
	}
	data, err := json.Marshal(reply)
	if err == nil {
		err = c.writeFrame(append(data, '\n'))
	}
	if err != nil {
		c.recordError(fmt.Sprintf("could not answer server request %q: %v", truncateForMessage(method), err))
	}
}

// FileRoot converts a local filesystem directory path into an MCP Root with a
// file:// URI.
func FileRoot(dir string) Root {
	root, _ := fileRootFromDir(dir)
	return root
}

func fileRootFromDir(dir string) (Root, bool) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return Root{}, false
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		abs = filepath.Clean(trimmed)
	}
	slash := filepath.ToSlash(abs)
	if len(slash) >= 2 && slash[1] == ':' && slash[0] != '/' {
		slash = "/" + slash
	}
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) {
		name = ""
	}
	return Root{URI: u.String(), Name: name}, true
}

func normalizeRoots(in []Root) []Root {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]Root, 0, len(in))
	for _, r := range in {
		uri := strings.TrimSpace(r.URI)
		if uri == "" || seen[uri] {
			continue
		}
		seen[uri] = true
		out = append(out, Root{URI: uri, Name: strings.TrimSpace(r.Name)})
	}
	return out
}

// Roots returns a copy of the workspace roots currently advertised by this client.
func (c *Client) Roots() []Root {
	c.rootsMu.RLock()
	defer c.rootsMu.RUnlock()
	if len(c.roots) == 0 {
		return nil
	}
	return slices.Clone(c.roots)
}

// SetRoots updates the client's active workspace roots and emits
// notifications/roots/list_changed when the root list changes on a live session.
func (c *Client) SetRoots(roots []Root) error {
	next := normalizeRoots(roots)
	c.rootsMu.Lock()
	changed := !slices.Equal(c.roots, next)
	c.roots = next
	c.rootsMu.Unlock()
	if !changed {
		return nil
	}
	if c.stdin == nil || !c.Alive() {
		return nil
	}
	return c.Notify("notifications/roots/list_changed", nil)
}

// errUnreadableFrame is a frame that decodes as a Response but whose envelope
// does not — a "method" that is not a string.
var errUnreadableFrame = errors.New("mcp: unreadable frame")

// decodeFrame reads one stdout frame: the reply it carries, its method if it
// is a notification or request, and whether it has a "result" or "error"
// member at all. A non-nil error other than errUnreadableFrame is the strict
// decode's own, which is what a violation is reported with.
//
// Frames can be tool results of many megabytes, so the common case is one
// decode into the reply and its method together, taken when it succeeds and
// the frame carries a result or an error. Everything else is small — a
// notification, a log line, a malformed frame — and takes the original two
// decodes: the combined one names its errors differently, and cannot tell an
// explicit "error": null from an absent one.
func decodeFrame(line []byte) (resp Response, method string, hasPayload bool, err error) {
	var frame struct {
		Response
		Method string `json:"method"`
	}
	if json.Unmarshal(line, &frame) == nil && (len(frame.Result) > 0 || frame.Error != nil) {
		return frame.Response, frame.Method, true, nil //nolint:nilerr // reached only when the decode succeeded
	}

	if err := json.Unmarshal(line, &resp); err != nil {
		return Response{}, "", false, err
	}
	var envelope struct {
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return Response{}, "", false, errUnreadableFrame
	}
	return resp, envelope.Method, len(envelope.Result) > 0 || len(envelope.Error) > 0, nil
}

// failAllPending fails every in-flight request with reason.
//
// The reason travels as an RPCError rather than by closing the channel, so the
// caller's error names what actually went wrong instead of the generic "closed
// connection before replying" a closed channel produces.
func (c *Client) failAllPending(reason string) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[int64]chan *Response)
	c.pendingMu.Unlock()

	for _, ch := range pending {
		if ch == nil {
			continue
		}
		// Every channel is buffered with room for one and is read at most
		// once, so this cannot block.
		ch <- &Response{
			JSONRPC:   JSONRPCVersion,
			Error:     &RPCError{Code: CodeInternalError, Message: reason},
			synthetic: true,
		}
	}
}

// looksLikeRPCFrame reports whether these bytes opened like a JSON-RPC object
// or JSON-RPC batch array, and so were a frame this client was meant to parse
// rather than server chatter.
func looksLikeRPCFrame(line []byte) bool {
	trimmed := bytes.TrimLeft(line, " \t\r\n")
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '{' {
		return true
	}
	return looksLikeRPCBatchPrefix(trimmed)
}

// looksLikeRPCBatchPrefix reports whether trimmed begins like a JSON-RPC batch
// array (`[{...` containing `"jsonrpc"`), distinguishing truncated or oversized
// RPC batches from plain stdout chatter such as `[INFO] ...` or `[1, 2]`.
func looksLikeRPCBatchPrefix(trimmed []byte) bool {
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	rest := bytes.TrimLeft(trimmed[1:], " \t\r\n")
	if len(rest) == 0 || rest[0] != '{' {
		return false
	}
	return bytes.Contains(rest, []byte(`"jsonrpc"`))
}

// numericID resolves a JSON-RPC id to the integer this client issued.
//
// A string id is spec-legal, and a server that echoes `"7"` for the request
// sent as `7` is answering it. That is accepted. What is not accepted is an id
// this client could not have issued: it means the reply cannot be attributed,
// which is a protocol violation and not something to skip past.
func numericID(v any) (int64, bool) {
	switch id := v.(type) {
	case float64:
		if id != float64(int64(id)) {
			return 0, false
		}
		return int64(id), true
	case int64:
		return id, true
	case int:
		return int64(id), true
	case json.Number:
		n, err := id.Int64()
		return n, err == nil
	case string:
		// Only the canonical decimal form a client would have issued: "01",
		// "+1" and " 1 " are not the number 1 and are not accepted as it.
		n, err := strconv.ParseInt(id, 10, 64)
		return n, err == nil && strconv.FormatInt(n, 10) == id
	default:
		return 0, false
	}
}

func renderID(v any) string {
	if v == nil {
		return "null"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return truncateForMessage(string(raw))
}

// Call performs a synchronous JSON-RPC request/response roundtrip.
//
// Every call is bounded by callCeiling (cfg.Timeout, cfg.TimeoutSeconds, or
// defaultCallTimeout) as an upper bound, even when the caller context already
// carries a longer deadline; a shorter caller deadline still fires first.
// An unbounded wait on a wedged server would freeze the whole tool surface,
// and nothing in this protocol is worth waiting forever for.
func (c *Client) Call(ctx context.Context, method string, params any, result any) error {
	ctx, cancel := c.withCallCeiling(ctx)
	defer cancel()

	id, respCh, err := c.send(ctx, method, params)
	if err != nil {
		return err
	}
	if c.beforeWait != nil {
		c.beforeWait(id, respCh)
	}

	// The pending map decides who owns the reply, not the order select happens
	// to pick among ready cases. dispatch removes the entry and only then sends,
	// so a context that ends at the same moment as a reply used to forget a
	// reply that had already been delivered, cancel a request whose answer was
	// in hand, and report a timeout the caller may retry a non-idempotent tool
	// over. Whichever of ctx or doneCh fires, withdraw says whether anyone
	// claimed the entry first.
	select {
	case <-ctx.Done():
		if c.withdraw(id) {
			c.cancelRequest(id, method, ctx.Err())
			// Whatever the server said about itself travels with the timeout. A
			// wedge whose cause was recorded on stderr and then discarded is how
			// "the tool call hung" became the whole of an operator's evidence.
			return fmt.Errorf("mcp: %s on %s: %w%s", method, c.cfg.Name, ctx.Err(), c.diagnosticsSuffix())
		}
		return c.claimedReply(method, respCh, result)
	case <-c.doneCh:
		if c.withdraw(id) {
			return fmt.Errorf("mcp: server %s exited unexpectedly%s", c.cfg.Name, c.diagnosticsSuffix())
		}
		return c.claimedReply(method, respCh, result)
	case resp, ok := <-respCh:
		return c.replyResult(method, resp, ok, result)
	}
}

// claimedReply returns the outcome of a request whose pending entry was already
// taken by dispatch, failAllPending or the end-of-stream flush. Each of those
// removes the entry and then sends exactly one value into the channel (cap 1,
// so the send never blocks) or closes it, so this receive always completes.
func (c *Client) claimedReply(method string, respCh chan *Response, result any) error {
	resp, ok := <-respCh
	return c.replyResult(method, resp, ok, result)
}

// callCeiling is the upper bound on every call to this server.
func (c *Client) callCeiling() time.Duration {
	switch {
	case c.cfg.Timeout > 0:
		return c.cfg.Timeout
	case c.cfg.TimeoutSeconds > 0:
		return time.Duration(c.cfg.TimeoutSeconds) * time.Second
	}
	return defaultCallTimeout
}

// withCallCeiling caps ctx at callCeiling, keeping the earlier of any parent
// deadline and callCeiling.
func (c *Client) withCallCeiling(ctx context.Context) (context.Context, context.CancelFunc) {
	return withCeiling(ctx, c.callCeiling())
}

// withCeiling bounds ctx by ceiling from now. When the parent's deadline is at
// or before that bound, the parent's deadline is the one that ends the call:
// no second timer is started. context.WithTimeout keeps only a strictly
// earlier parent deadline, and on a clock as coarse as Windows' monotonic time
// a parent made a moment ago with the same budget reads as the same instant.
// Two timers for one instant then race, and when the child's wins, the
// caller's own context has not expired yet, so a caller that tells its own
// timeout from someone else's (Manager.withOperationBudget) misreports it.
func withCeiling(ctx context.Context, ceiling time.Duration) (context.Context, context.CancelFunc) {
	if parent, ok := ctx.Deadline(); ok && !parent.After(time.Now().Add(ceiling)) {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, ceiling)
}

// initCeiling is the upper bound on Initialize for this server. When
// StartupTimeoutSeconds is configured it governs startup independently of
// callCeiling so slow cold starts can exceed the per-call timeout.
func (c *Client) initCeiling() time.Duration {
	if c.cfg.StartupTimeoutSeconds > 0 {
		return time.Duration(c.cfg.StartupTimeoutSeconds) * time.Second
	}
	return c.callCeiling()
}

// withInitCeiling caps ctx at initCeiling, keeping the earlier of any parent
// deadline and initCeiling.
func (c *Client) withInitCeiling(ctx context.Context) (context.Context, context.CancelFunc) {
	return withCeiling(ctx, c.initCeiling())
}

// send registers a pending entry for a new request and writes it. It is the
// half of Call that does not wait, so the handshake can issue a request whose
// life is not tied to any one caller's context. ctx only bounds the post-failure
// wait for the server's explanation; it does not outlive the write.
func (c *Client) send(ctx context.Context, method string, params any) (int64, chan *Response, error) {
	if c.closed.Load() || c.handshakeDead.Load() {
		return 0, nil, c.closedReason()
	}
	if !c.Alive() {
		// Alive turns false when stdout ends, which the read loop marks before
		// it has waited for stderr (so that a released call finds the client
		// already dead). A call in that window would be told the server had
		// exited with whatever diagnostics had been read so far, often none.
		// The wait is the one the read loop itself is in: it ends when the read
		// loop does, at the latest stderrDrainBound, and at once when it has.
		c.awaitExit(ctx)
		return 0, nil, fmt.Errorf("mcp: server %s has exited%s", c.cfg.Name, c.diagnosticsSuffix())
	}

	id := c.reqCounter.Add(1)

	var paramsRaw json.RawMessage
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return 0, nil, fmt.Errorf("mcp: encoding params for %s: %w", method, err)
		}
		paramsRaw = raw
	}

	req := Request{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Method:  method,
		Params:  paramsRaw,
	}

	data, err := json.Marshal(req)
	if err != nil {
		return 0, nil, fmt.Errorf("mcp: encoding request for %s: %w", method, err)
	}
	data = append(data, '\n')

	respCh := make(chan *Response, 1)
	c.pendingMu.Lock()
	c.pending[id] = respCh
	c.pendingMu.Unlock()

	if writeErr := c.writeFrame(data); writeErr != nil {
		c.withdraw(id)
		// A write that fails because the child stopped reading is usually a
		// child that is exiting, and what it said on the way out is still in
		// flight. Returning now made the same failure read differently
		// depending on whether stderr had been drained yet.
		c.awaitExit(ctx)
		return 0, nil, fmt.Errorf("mcp: writing request %s to %s: %w%s", method, c.cfg.Name, writeErr, c.diagnosticsSuffix())
	}
	return id, respCh, nil
}

// withdraw drops a request's pending entry, after which a reply to it is
// recorded by dispatch as "no longer pending" and delivered nowhere. It reports
// whether the entry was still there: false means dispatch, failAllPending or
// the end-of-stream flush already claimed it, so a value or a close is on its
// way to (or already in) the request's channel and the caller must take that
// rather than abandon it.
func (c *Client) withdraw(id int64) bool {
	c.pendingMu.Lock()
	_, was := c.pending[id]
	delete(c.pending, id)
	c.pendingMu.Unlock()
	return was
}

// replyResult turns what arrived on a request's channel into Call's result. A
// closed channel (ok false) is the read loop flushing it at end of stream.
func (c *Client) replyResult(method string, resp *Response, ok bool, result any) error {
	if !ok || resp == nil {
		return fmt.Errorf("mcp: server %s closed connection before replying to %s%s",
			c.cfg.Name, method, c.diagnosticsSuffix())
	}
	trimmedResult := bytes.TrimSpace(resp.Result)
	if resp.Error != nil && len(trimmedResult) > 0 {
		return fmt.Errorf("mcp: server %s returned %s response with both result and error",
			c.cfg.Name, method)
	}
	if resp.Error != nil {
		return &serverError{server: c.cfg.Name, rpc: resp.Error}
	}
	if len(trimmedResult) == 0 {
		return fmt.Errorf("mcp: server %s returned %s response without a result",
			c.cfg.Name, method)
	}
	if bytes.Equal(trimmedResult, []byte("null")) {
		return fmt.Errorf("mcp: server %s returned null result for %s",
			c.cfg.Name, method)
	}
	if result != nil {
		if err := json.Unmarshal(trimmedResult, result); err != nil {
			return fmt.Errorf("mcp: unmarshaling %s result from %s: %w", method, c.cfg.Name, err)
		}
	}
	return nil
}

// cancelRequest tells the server a request this client issued is abandoned.
// On stdio there is no per-request stream to close, so the spec requires a
// notifications/cancelled naming the request id; without it a non-idempotent
// tool keeps running server-side while the caller is told it failed and may
// retry it. "initialize" is never cancelled (the spec forbids it). A failed
// write is recorded, not returned: the caller's own timeout/cancel error is
// the one that matters, and a late reply is already tolerated by dispatch.
//
// Spec: modelcontextprotocol.io/specification/2025-11-25/basic/utilities/cancellation
func (c *Client) cancelRequest(id int64, method string, cause error) {
	if method == "initialize" || c.closed.Load() || c.handshakeDead.Load() {
		return
	}
	params := map[string]any{"requestId": id}
	if cause != nil {
		params["reason"] = cause.Error()
	}
	if err := c.Notify("notifications/cancelled", params); err != nil {
		c.recordError(fmt.Sprintf("could not cancel request %d (%s): %v", id, method, err))
	}
}

// ErrWriteUncertain reports a frame this client could not establish the fate
// of: the write outlived writeTimeout, so an unknown prefix of it — possibly
// all of it — is already in the child's pipe.
//
// It is a distinct type because the distinction is the whole point. A caller
// that treats it as "the request was not sent" and retries will run a
// non-idempotent tool a second time. There is no way for this layer to
// discover which happened, so it names the ambiguity instead of resolving it
// one way and being wrong half the time.
type ErrWriteUncertain struct {
	// Server is the configured server name, for the message.
	Server string
	// After is the bound the write outlived.
	After time.Duration
}

func (e *ErrWriteUncertain) Error() string {
	return fmt.Sprintf("stdin write to %s did not complete within %s: the request may already have "+
		"been delivered and executed, so it must not be retried blindly; the connection was torn down",
		e.Server, e.After)
}

// writeFrame writes one newline-terminated frame under the writer lock, with
// the write itself bounded: a child that stopped draining its stdin would
// otherwise hold writerMu forever and freeze every other call in the queue.
//
// A timed-out write ends the connection rather than being retried past. The
// bound is enforced by giving up on the write, not by cancelling it — the
// goroutine is still inside stdin.Write when writeFrame returns, and it may
// have already delivered part of the frame into the pipe buffer. Releasing
// writerMu at that point let the next call append a second frame behind a
// partial first one: two JSON documents spliced into one line, which the
// server reads as one malformed request and which no reply ever arrives for.
// So the wedge latches, every later write is refused with the reason, and
// stdin is closed on the way out — that unblocks the stranded goroutine and
// releases the frame it was holding, which is also what stops one leaked
// goroutine and buffer accumulating per timed-out call.
func (c *Client) writeFrame(data []byte) error {
	c.writerMu.Lock()
	defer c.writerMu.Unlock()

	if c.stdin == nil {
		return errors.New("stdin is not connected")
	}
	if c.writeWedged.Load() {
		return fmt.Errorf("stdin is no longer usable: an earlier write to %s did not complete "+
			"within %s, so this connection may carry a partial frame and was retired",
			c.cfg.Name, writeTimeout)
	}

	errCh := make(chan error, 1)
	go func() {
		_, werr := c.stdin.Write(data)
		errCh <- werr
	}()

	select {
	case werr := <-errCh:
		return werr
	case <-time.After(writeTimeout):
		c.writeWedged.Store(true)
		// Close, not just stdin.Close: shutting stdin unblocks the stranded
		// goroutine and bounds how much of the frame can ever land, but the
		// child also has to be reaped and the read loop ended, or a wedged
		// connection leaves a live server process behind it. Close does not
		// take writerMu, so calling it under that lock is safe.
		_ = c.Close()
		// A typed error because "not delivered" and "unknown" are different
		// facts and only the second one is true here: the goroutine may already
		// have delivered the frame into the pipe buffer before the deadline, so
		// the server may have executed a request this caller is being told
		// failed. Callers that must not retry blind can test for it.
		return &ErrWriteUncertain{Server: c.Name(), After: writeTimeout}
	}
}

// closedReason explains why this client is closed.
//
// "Closed" and "retired after a wedged write" are different facts and a caller
// has to be able to tell them apart: the first is an orderly shutdown, the
// second means a frame may be half-written on a stream nobody will ever read,
// and a caller that retries into it corrupts the next request too. Close is
// what a wedged write calls to reap the child, so without this the more
// specific fact was overwritten by the more general one.
func (c *Client) closedReason() error {
	if c.writeWedged.Load() {
		return fmt.Errorf("mcp: client is closed: an earlier write to %s did not complete within %s, "+
			"so the connection was retired because it may carry a partial frame",
			c.cfg.Name, writeTimeout)
	}
	return errors.New("mcp: client is closed")
}

// Notify sends a one-way notification without waiting for a response.
func (c *Client) Notify(method string, params any) error {
	if c.closed.Load() || c.handshakeDead.Load() {
		return c.closedReason()
	}
	if !c.Alive() {
		return fmt.Errorf("mcp: server %s has exited", c.cfg.Name)
	}

	var paramsRaw json.RawMessage
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("mcp: encoding notification params for %s: %w", method, err)
		}
		paramsRaw = raw
	}

	notif := Notification{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  paramsRaw,
	}

	data, err := json.Marshal(notif)
	if err != nil {
		return fmt.Errorf("mcp: encoding notification %s: %w", method, err)
	}
	data = append(data, '\n')

	return c.writeFrame(data)
}

// initFlight is one handshake in progress. Its request is not owned by any
// caller: it ends when the server answers, when the transport ends, or when the
// client is closed.
type initFlight struct {
	done      chan struct{} // closed once res and err are final
	abort     chan struct{} // closed by Close
	abortOnce sync.Once
	res       *InitializeResult
	err       error
}

func (f *initFlight) abortNow() { f.abortOnce.Do(func() { close(f.abort) }) }

// Initialize performs the MCP handshake, once per session, however many callers
// ask.
//
// The initialize request is single-flight and belongs to the client, not to the
// first caller: it is never cancelled (the spec forbids cancelling it, and
// Call's cancelRequest skips it), so a caller whose context ends does not
// abandon it. It stays pending until the server answers, the server's stdout
// ends or the client is closed, and a reply that arrives after every caller has
// gone is still adopted — validated, recorded, and answered with exactly one
// notifications/initialized — because a server that has answered considers the
// session initialized whether or not anybody was waiting. Callers wait on the
// shared result under their own context (or, with none, the call ceiling), and
// one whose context ends gets its own error without disturbing the handshake.
//
// How a handshake ends decides whether it may be tried again. initialize is
// never re-sent while a previous one may still be outstanding or answered at
// the server: two initialize requests on one session is a protocol violation,
// and a late reply could be matched to the wrong attempt.
//
//   - A JSON-RPC error reply to our own initialize id is the server's definitive
//     "no". The flight is cleared and the next call starts a new handshake. The
//     one exception is -32602 or -32022 with `data.supported`: handshake sends
//     initialize once more, on a new id of the same flight, at the newest
//     revision both sides speak (see handshake).
//   - A transport that ended is already dead: Alive is false and every later
//     call fails there.
//   - Anything that leaves the server's view of the session unknown or
//     inconsistent with ours is terminal for this client: the request was failed
//     by failAllPending (correlation lost, so the server may still answer it), a
//     success reply carried a protocol revision this client does not speak, a
//     success reply could not be decoded, or notifications/initialized could not
//     be written. Every waiter gets a named error, Initialize keeps returning
//     it, no further initialize is sent, and the client is closed so that
//     Alive is false and the Manager replaces it with a fresh process, which is
//     a fresh session.
//
// Spec: modelcontextprotocol.io/specification/2025-11-25/basic/lifecycle (the
// client MUST send initialized after a successful initialize; if it does not
// support the version in the server's response it SHOULD disconnect) and
// .../basic/utilities/cancellation (the initialize request MUST NOT be
// cancelled by clients).
func (c *Client) Initialize(ctx context.Context) (*InitializeResult, error) {
	c.initMu.Lock()
	switch {
	case c.initResult != nil:
		res := c.initResult
		c.initMu.Unlock()
		return res, nil
	case c.initFatal != nil:
		err := c.initFatal
		c.initMu.Unlock()
		return nil, err
	}
	f := c.initFlight
	if f == nil {
		f = &initFlight{done: make(chan struct{}), abort: make(chan struct{})}
		c.initFlight = f
		// Detached from the caller: the handshake outlives it. WithoutCancel keeps
		// the context's values and drops its cancellation and deadline.
		go c.runInitialize(context.WithoutCancel(ctx), f)
	}
	c.initMu.Unlock()

	ctx, cancel := c.withInitCeiling(ctx)
	defer cancel()
	select {
	case <-f.done:
		return f.res, f.err
	case <-ctx.Done():
		return nil, fmt.Errorf("mcp: initialize on %s: %w%s", c.cfg.Name, ctx.Err(), c.diagnosticsSuffix())
	}
}

// runInitialize drives one flight to its end and publishes the outcome.
func (c *Client) runInitialize(ctx context.Context, f *initFlight) {
	res, err := c.handshake(ctx, f)
	var end *handshakeEnded
	fatal := errors.As(err, &end)
	if fatal {
		// Dead before anyone can learn the handshake failed, whether from
		// f.done or from initFatal: see handshakeDead.
		c.handshakeDead.Store(true)
	}

	c.initMu.Lock()
	switch {
	case err == nil:
		c.initResult = res
	case fatal:
		c.initFatal = err
	}
	c.initFlight = nil
	c.initMu.Unlock()

	f.res, f.err = res, err
	close(f.done)

	// After the waiters are released: Close waits on the child process. Alive
	// is already false (handshakeDead), so nobody released here is handed the
	// client in the meantime.
	if fatal {
		if c.beforeHandshakeClose != nil {
			c.beforeHandshakeClose()
		}
		_ = c.Close()
	}
}

// handshakeEnded marks a handshake that ended in a way that leaves the
// server's view of the session unknown or inconsistent with ours. It is
// terminal for the client, which is closed, so that the Manager replaces it with
// a fresh process and so a fresh session. It unwraps, so callers see the
// underlying error unchanged.
type handshakeEnded struct{ err error }

func (e *handshakeEnded) Error() string { return e.err.Error() }
func (e *handshakeEnded) Unwrap() error { return e.err }

// negotiateRevision returns the newest protocol revision present in both
// supported and handshakeVersions, or ("", false) when there is no overlap.
func negotiateRevision(supported []string) (string, bool) {
	var common []string
	for _, v := range supported {
		if slices.Contains(handshakeVersions, v) {
			common = append(common, v)
		}
	}
	if len(common) == 0 {
		return "", false
	}
	return slices.Max(common), true // ISO dates order lexicographically
}

// handshake sends initialize, waits for its resolution however long that takes,
// and completes the handshake. A failure is retryable unless it is a
// *handshakeEnded. See Initialize for which is which.
//
// It asks for ProtocolVersionLatest. A server that supports only older revisions
// may answer with a counter-offer, which is a success reply, or with -32602
// (CodeInvalidParams) or -32022 (CodeUnsupportedProtocol) carrying
// `data.supported`. For those errors, the request is sent once more with the
// newest revision both sides speak: one outstanding initialize at a time (the
// first has been answered), a new request id on the same flight, and
// notifications/initialized only after the second one succeeds. The second
// attempt's outcome is final, so this never loops.
//
// Spec: modelcontextprotocol.io/specification/2025-11-25/basic/lifecycle,
// "Version Negotiation": the server "MUST respond with another protocol version
// it supports" and the error example carries `supported` and `requested`.
func (c *Client) handshake(ctx context.Context, f *initFlight) (*InitializeResult, error) {
	res, err := c.initializeAs(ctx, f, ProtocolVersionLatest)
	var rpcErr *RPCError
	var end *handshakeEnded
	if err == nil || errors.As(err, &end) || !errors.As(err, &rpcErr) ||
		(rpcErr.Code != CodeInvalidParams && rpcErr.Code != CodeUnsupportedProtocol) {
		return res, err
	}
	var data struct {
		Supported []string `json:"supported"`
	}
	if json.Unmarshal(rpcErr.Data, &data) != nil || len(data.Supported) == 0 {
		return res, err
	}
	newest, ok := negotiateRevision(data.Supported)
	if !ok {
		return nil, fmt.Errorf("mcp: %s supports protocol revision(s) %s and this client speaks %s, so there is no revision to agree on: %w",
			c.cfg.Name, strings.Join(data.Supported, ", "), strings.Join(handshakeVersions, ", "), err)
	}
	if newest == ProtocolVersionLatest {
		// The server lists what it was just asked for and refused it anyway:
		// nothing a second request would change.
		return res, err
	}
	return c.initializeAs(ctx, f, newest)
}

// initializeAs is one initialize request at the given revision and what follows
// a success: the checks on the reply and notifications/initialized.
func (c *Client) initializeAs(ctx context.Context, f *initFlight, version string) (*InitializeResult, error) {
	params := InitializeParams{
		ProtocolVersion: version,
		Capabilities: ClientCapabilities{
			Roots: &RootsCapability{ListChanged: true},
		},
		ClientInfo: Implementation{
			Name:    "manvi",
			Version: "1.0.0",
		},
	}

	id, respCh, err := c.send(ctx, "initialize", params)
	if err != nil {
		return nil, err
	}

	var resp *Response
	var ok bool
	select {
	case resp, ok = <-respCh:
	case <-c.doneCh:
		// A reply already claimed at the same instant is still a reply. The
		// same arbiter as Call; initialize is never cancelled, so there is no
		// notifications/cancelled to send either way.
		if c.withdraw(id) {
			return nil, fmt.Errorf("mcp: server %s exited unexpectedly%s", c.cfg.Name, c.diagnosticsSuffix())
		}
		resp, ok = <-respCh
	case <-f.abort:
		c.withdraw(id)
		return nil, c.closedReason()
	}

	if ok && resp != nil && resp.synthetic {
		// Not the server's answer: failAllPending, because correlation on this
		// stream was lost. The server may still hold our initialize and may
		// still answer it.
		return nil, &handshakeEnded{fmt.Errorf("mcp: the initialize request to %s was failed by this client, not answered by the server (%s); "+
			"the session is in an unknown state, so the connection was closed and initialize will not be sent again on it",
			c.cfg.Name, resp.Error.Message)}
	}
	var out InitializeResult
	if err := c.replyResult("initialize", resp, ok, &out); err != nil {
		if ok && resp != nil && resp.Error == nil {
			// The server answered with success and this client cannot read it:
			// the server considers the session initialized.
			return nil, &handshakeEnded{err}
		}
		return nil, err
	}
	if !slices.Contains(handshakeVersions, out.ProtocolVersion) {
		// The server accepted the handshake on a revision this client does not
		// speak, so its session is established on terms this client cannot
		// honour. "If the client does not support the version in the server's
		// response, it SHOULD disconnect."
		return nil, &handshakeEnded{fmt.Errorf("mcp: %s answered initialize with protocol revision %q, which this client does not speak (it speaks %s)",
			c.cfg.Name, out.ProtocolVersion, strings.Join(handshakeVersions, ", "))}
	}

	if err := c.Notify("notifications/initialized", map[string]any{}); err != nil {
		return nil, &handshakeEnded{fmt.Errorf("mcp: notifying initialization to %s: %w", c.cfg.Name, err)}
	}
	return &out, nil
}

// ListTools returns all tools offered by the MCP server, after checking that
// the listing is within the bounds a listing has to be within.
//
// It is refused whole rather than trimmed. A trimmed listing is a capped sample
// presented as the server's full offering, and every caller downstream — the
// model included — would read it as complete.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	if _, err := c.Initialize(ctx); err != nil {
		return nil, err
	}

	var all []Tool
	err := c.paginate(ctx, "tools/list", "tools", func(raw json.RawMessage) (string, error) {
		var page ListToolsResult
		if err := json.Unmarshal(raw, &page); err != nil {
			return "", fmt.Errorf("mcp: unmarshaling tools/list result from %s: %w", c.cfg.Name, err)
		}
		all = append(all, page.Tools...)
		// Checked as the pages arrive, so a server that never stops is refused at
		// the cap and not after it has been read to the end.
		if err := c.checkToolListing(all); err != nil {
			return page.NextCursor, err
		}
		return page.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}
	for i := range all {
		// Third-party text that is shown to a model and a terminal; see hygiene.
		all[i].Description = hygiene.Escape(all[i].Description)
		all[i].InputSchema = sanitizeToolSchema(all[i].InputSchema)
	}
	c.setToolCache(all)
	return all, nil
}

// sanitizeToolSchema escapes invisible Unicode and control payloads inside an
// untrusted MCP tool InputSchema while preserving valid JSON syntax and leaving
// empty or clean schemas unchanged.
func sanitizeToolSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	if json.Valid(raw) {
		escaped := hygiene.EscapeJSON(string(raw))
		if escaped == string(raw) {
			return raw
		}
		return json.RawMessage(escaped)
	}
	return json.RawMessage(hygiene.EscapeResult(string(raw)))
}

// ToolLookupState describes the result of checking a cached MCP server tool
// listing without starting a server process.
type ToolLookupState int

const (
	// ToolLookupUnlisted means no fresh tool listing is cached for the server.
	ToolLookupUnlisted ToolLookupState = iota
	// ToolLookupUnknown means the server has a fresh tool listing, and the
	// requested tool name is not in it.
	ToolLookupUnknown
	// ToolLookupFound means the requested tool is present in the server's
	// cached tool listing.
	ToolLookupFound
)

// LookupCachedTool checks the cached Tool metadata from the most recent
// ListTools call on this connection, distinguishing an unlisted client, an
// unknown tool on a listed client, and a known tool.
func (c *Client) LookupCachedTool(name string) (Tool, ToolLookupState) {
	c.toolsMu.RLock()
	if c.cachedTools == nil {
		c.toolsMu.RUnlock()
		return Tool{}, ToolLookupUnlisted
	}
	tool, ok := c.cachedTools[name]
	c.toolsMu.RUnlock()
	if !ok {
		return Tool{}, ToolLookupUnknown
	}
	if len(tool.InputSchema) > 0 {
		tool.InputSchema = append(json.RawMessage(nil), tool.InputSchema...)
	}
	return tool, ToolLookupFound
}

// CachedTool returns the cached Tool metadata from the most recent ListTools
// call on this connection, if available.
func (c *Client) CachedTool(name string) (Tool, bool) {
	tool, state := c.LookupCachedTool(name)
	return tool, state == ToolLookupFound
}

func (c *Client) setOnToolCacheClear(fn func()) {
	c.toolsMu.Lock()
	c.onToolCacheClear = fn
	c.toolsMu.Unlock()
}

func (c *Client) setToolCache(list []Tool) {
	next := make(map[string]Tool, len(list))
	for _, t := range list {
		if _, exists := next[t.Name]; exists {
			continue
		}
		copied := t
		if len(t.InputSchema) > 0 {
			copied.InputSchema = append(json.RawMessage(nil), t.InputSchema...)
		}
		next[t.Name] = copied
	}
	c.toolsMu.Lock()
	c.cachedTools = next
	c.toolsMu.Unlock()
}

func (c *Client) clearToolCache() {
	c.toolsMu.Lock()
	c.cachedTools = nil
	cb := c.onToolCacheClear
	c.toolsMu.Unlock()
	if cb != nil {
		cb()
	}
}

const (
	// maxListPages bounds how many pages one listing follows.
	maxListPages = 32
	// maxCursorLen bounds one cursor a server hands back.
	maxCursorLen = 4 << 10
)

// ErrPartialListing marks a listing the server did not finish: it still offered
// another page when this client stopped following them. The listing is refused
// whole and not returned short, for the reason the other caps refuse whole: a
// capped sample reads like complete coverage.
var ErrPartialListing = errors.New("the server's listing is partial")

// paginate issues method until the server stops handing back a cursor, giving
// each page to take, which returns the next cursor. It follows at most
// maxListPages pages and refuses a cursor it was already given, a cursor over
// maxCursorLen, or a listing that is still going when the pages run out, all as
// ErrPartialListing. The caps on what a listing may hold stay in take.
func (c *Client) paginate(ctx context.Context, method, what string, take func(json.RawMessage) (string, error)) error {
	cursor := ""
	seen := map[string]struct{}{}
	for page := 1; ; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var raw json.RawMessage
		if err := c.Call(ctx, method, params, &raw); err != nil {
			return err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("mcp: server %s returned empty %s page", c.Name(), what)
		}
		next, err := take(trimmed)
		if next != "" {
			if _, repeated := seen[next]; repeated {
				return fmt.Errorf("mcp: server %s repeated a %s cursor after %d page(s): %w",
					c.Name(), what, page, ErrPartialListing)
			}
		}
		if err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		switch {
		case len(next) > maxCursorLen:
			return fmt.Errorf("mcp: server %s sent a %s cursor of %d bytes, past the %d cap, after %d page(s): %w",
				c.Name(), what, len(next), maxCursorLen, page, ErrPartialListing)
		case page >= maxListPages:
			return fmt.Errorf("mcp: server %s still offers more %s after %d pages: %w",
				c.Name(), what, page, ErrPartialListing)
		}
		seen[next] = struct{}{}
		cursor = next
	}
}

// checkToolListing bounds an attacker-controlled tools/list reply.
func (c *Client) checkToolListing(list []Tool) error {
	if len(list) > maxToolsPerServer {
		return fmt.Errorf("mcp: server %s advertised %d tools, past the %d cap; "+
			"the listing was refused rather than truncated", c.Name(), len(list), maxToolsPerServer)
	}
	seen := make(map[string]struct{}, len(list))
	for i, tool := range list {
		if err := ValidateToolName(tool.Name); err != nil {
			return fmt.Errorf("mcp: server %s advertised an invalid tool at index %d: %w", c.Name(), i, err)
		}
		if _, dup := seen[tool.Name]; dup {
			return fmt.Errorf("mcp: server %s advertised duplicate tool name %q", c.Name(), tool.Name)
		}
		seen[tool.Name] = struct{}{}
		switch {
		case len(tool.Description) > maxToolDescLen:
			return fmt.Errorf("mcp: server %s advertised a %d-byte description for tool %q, past the %d cap",
				c.Name(), len(tool.Description), tool.Name, maxToolDescLen)
		case len(tool.InputSchema) > maxToolSchemaBytes:
			return fmt.Errorf("mcp: server %s advertised a %d-byte input schema for tool %q, past the %d cap",
				c.Name(), len(tool.InputSchema), tool.Name, maxToolSchemaBytes)
		}
	}
	return nil
}

// hasControlChars reports whether s carries a C0 control character or DEL. It
// is a refusal predicate for names and paths; text that is only displayed goes
// through hygiene instead, which also covers the invisible and structural runes
// a file name may legitimately hold.
func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// CallTool executes a tool on the MCP server.
func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]any) (*CallToolResult, error) {
	if _, err := c.Initialize(ctx); err != nil {
		return nil, err
	}
	if arguments == nil {
		arguments = map[string]any{}
	}

	params := CallToolParams{
		Name:      name,
		Arguments: arguments,
	}

	var res CallToolResult
	if err := c.Call(ctx, "tools/call", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ListResources returns resources exposed by the MCP server.
func (c *Client) ListResources(ctx context.Context) ([]Resource, error) {
	if _, err := c.Initialize(ctx); err != nil {
		return nil, err
	}

	var all []Resource
	err := c.paginate(ctx, "resources/list", "resources", func(raw json.RawMessage) (string, error) {
		var page ListResourcesResult
		if err := json.Unmarshal(raw, &page); err != nil {
			return "", fmt.Errorf("mcp: unmarshaling resources/list result from %s: %w", c.cfg.Name, err)
		}
		all = append(all, page.Resources...)
		if len(all) > maxResourcesPerServer {
			return "", fmt.Errorf("mcp: server %s advertised %d resources, past the %d cap; "+
				"the listing was refused rather than truncated",
				c.Name(), len(all), maxResourcesPerServer)
		}
		return page.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}
	for i, r := range all {
		if len(r.URI) > maxResourceFieldLen || len(r.Name) > maxResourceFieldLen {
			return nil, fmt.Errorf("mcp: server %s advertised a resource at index %d whose uri or name "+
				"is past the %d-byte cap", c.Name(), i, maxResourceFieldLen)
		}
		if len(r.Description) > maxToolDescLen {
			return nil, fmt.Errorf("mcp: server %s advertised a %d-byte description for resource %q, past the %d cap",
				c.Name(), len(r.Description), truncateForMessage(r.URI), maxToolDescLen)
		}
		if hasControlChars(r.URI) || hasControlChars(r.Name) {
			return nil, fmt.Errorf("mcp: server %s advertised a resource at index %d whose uri or name "+
				"contains control characters", c.Name(), i)
		}
		all[i].Description = hygiene.Escape(r.Description)
	}
	return all, nil
}

// ReadResource reads content of an MCP resource by URI.
func (c *Client) ReadResource(ctx context.Context, uri string) ([]ResourceContent, error) {
	if _, err := c.Initialize(ctx); err != nil {
		return nil, err
	}

	params := ReadResourceParams{URI: uri}
	var res ReadResourceResult
	if err := c.Call(ctx, "resources/read", params, &res); err != nil {
		return nil, err
	}
	total := 0
	for _, content := range res.Contents {
		total += len(content.Text) + len(content.Blob)
	}
	if total > maxResourceReadBytes {
		return nil, fmt.Errorf("mcp: server %s returned %d bytes for resource %q, past the %d-byte cap; "+
			"the read was refused rather than truncated",
			c.Name(), total, uri, maxResourceReadBytes)
	}
	return res.Contents, nil
}

// Close gracefully terminates the MCP server process.
func (c *Client) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.clearToolCache()

	// Release a handshake in flight and everybody waiting on it. closed is set
	// first, so a flight that starts after this read fails in send.
	c.initMu.Lock()
	f := c.initFlight
	c.initMu.Unlock()
	if f != nil {
		f.abortNow()
	}

	// Close stdin to signal EOF to server
	if c.stdin != nil {
		_ = c.stdin.Close()
	}

	if c.cmd != nil && c.cmd.Process != nil && c.exited != nil {
		// Wait briefly for a clean exit. reap owns the wait; this only watches it.
		select {
		case <-c.exited:
		case <-time.After(1500 * time.Millisecond):
		}
		// A leader that has not exited by now is killed with its group: whatever it
		// spawned — a proxy, a language runtime, a watcher — holds the pipes it
		// inherited and would outlive the session that started it. The group is the
		// server's own (ConfigureOwnGroup), so this cannot reach anything else this
		// harness is running. A leader that has exited was already reaped, and its
		// group killed with it, by reap — the one moment its pid still certainly
		// names that group, so Close does not address a pid that may be reused.
		select {
		case <-c.exited:
		default:
			proc.KillGroup(c.cmd.Process.Pid)
			_ = c.cmd.Process.Kill()
		}
		// A kill without a reap leaves a zombie on the table; give reap a bounded
		// chance to collect it.
		select {
		case <-c.exited:
		case <-time.After(time.Second):
		}
	}

	if c.stdout != nil {
		_ = c.stdout.Close()
	}
	if c.stderr != nil {
		_ = c.stderr.Close()
	}
	if c.wrapped != nil {
		_ = c.wrapped.Close()
	}
	if c.egressProxy != nil {
		_ = c.egressProxy.Close()
	}

	return nil
}

// Name returns the configured server name.
func (c *Client) Name() string {
	if c.cfg.Name != "" {
		return c.cfg.Name
	}
	return c.cfg.Command
}
