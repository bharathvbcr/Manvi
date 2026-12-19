package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Adapter drives an OpenAI-compatible server on the operator's machine.
type Adapter struct {
	*openaicompat.Adapter
	cfg Config

	// mu guards the discovery cache. Capability is reached from the agent loop
	// and from every fan-out sub-agent, so this is genuinely concurrent rather
	// than defensively locked.
	mu       sync.Mutex
	served   map[string]struct{}
	servedAt time.Time
	fetched  time.Time
	lastErr  error
	failures int
	flight   *discoveryFlight
	// now is injected for tests, so TTL behaviour is asserted rather than
	// slept through.
	now func() time.Time

	// validateCount tracks how many times validate ran, for tests verifying
	// that Stream validates each request once rather than twice.
	validateCount atomic.Int64

	// dimMu guards the discovered-dimensions cache, which is keyed by model
	// because one server can serve several with different windows.
	dimMu sync.Mutex
	dims  map[string]dimEntry
	// dimFlights holds the active single-flight probe per model, so a cold
	// fan-out coalesces onto one probe instead of one per caller. It is the
	// same bargain a.flight strikes for model discovery, kept in the same
	// shape so this package has one idiom for it rather than two.
	dimFlights map[string]*dimFlight
	// listedWindows holds max_model_len values seen on the model listing, so
	// the vLLM answer costs no extra request.
	listedWindows map[string]int
	// runtime, llamaDims, hasLlamaDims, and runtimeAt cache the server identity
	// and llama.cpp /props dimensions established by identify or a successful
	// probe, scoped to DiscoveryTTL.
	runtime      Runtime
	llamaDims    Dimensions
	hasLlamaDims bool
	runtimeAt    time.Time

	// constrainedCache caches compiled CRANE GBNF grammars and vLLM XGrammar
	// guided_json schemas keyed by runtime and offered tool-set hash.
	constrainedCache *constraintCache
	// constraintSkips holds the reasons this adapter has already reported
	// for sending a request unconstrained with the experiment switched on.
	constraintSkipMu sync.Mutex
	constraintSkips  map[string]struct{}
	// grammarRejectMu guards the per-adapter latch recording that the server
	// rejected a grammar payload with HTTP 400 or 422, so later turns skip
	// constrained decoding instead of repeating failing requests.
	grammarRejectMu     sync.Mutex
	grammarRejected     bool
	grammarRejectReason string
}

// New builds an adapter for the configured server.
//
// resolve may return a missing credential without that being fatal: most local
// servers ignore authorisation entirely, and requiring a key to talk to a
// process on loopback would be ceremony that protects nothing. When a
// credential is present it is sent, because some operators front their server
// with a proxy that does check.
func New(cfg Config, resolve func() (credentials.Secret, error)) *Adapter {
	cfg = cfg.withDefaults()
	headerTimeout := cfg.HeaderTimeout
	if headerTimeout == 0 {
		if cfg.StallTimeout < 0 {
			headerTimeout = -1
		} else {
			effectiveStall := cfg.StallTimeout
			if effectiveStall == 0 {
				effectiveStall = openaicompat.DefaultStallTimeout
			}
			headerTimeout = transport.FirstTokenBudget(effectiveStall)
		}
	}
	a := &Adapter{cfg: cfg, now: time.Now, constrainedCache: newConstraintCache()}
	a.Adapter = openaicompat.New(openaicompat.Options{
		Name:             Name,
		BaseURL:          cfg.BaseURL,
		DefaultBaseURL:   DefaultBaseURL,
		DefaultMaxTokens: cfg.MaxOutputTokens,
		ValidateContext: func(ctx context.Context, req llm.Request) error {
			if ctx.Value(validatedKey{}) != nil {
				return nil
			}
			return a.validate(ctx, req)
		},
		// Only sent when the operator declared that their server understands
		// it. Capability.Validate has already refused an effort level on a
		// server declared not to support reasoning, so by the time a request is
		// built this flag and the catalogue agree.
		SendReasoningEffort:    cfg.SupportsReasoning,
		SendOllamaNumCtx:       true,
		SendConstrainedTools:   true,
		StallTimeout:           cfg.StallTimeout,
		HeaderTimeout:          headerTimeout,
		AssumeReasoningPrefill: cfg.AssumeReasoningPrefill,
		// A local server is the one place a tool call can be left in the text:
		// it is only as good as the tool-call parser it was launched with. A
		// hosted provider (xai) leaves this off.
		TextToolFallback: true,
		ResolveToolMode:  a.toolModeFor,
		OnGrammarRejected: func(_ context.Context, _ llm.Request, status int) {
			a.recordGrammarRejection(status)
		},
		Header: func() (http.Header, error) {
			h := http.Header{}
			secret, present, err := credential(resolve)
			if err != nil {
				return nil, err
			}
			if !present {
				// No credential, and none is required on loopback. Send no
				// Authorization header at all rather than an empty bearer,
				// which some servers reject as malformed where they would
				// have accepted no header.
				return h, nil
			}
			if err := checkCredentialDestination(cfg.BaseURL, secret); err != nil {
				return nil, err
			}
			key, err := secret.Reveal()
			if err != nil {
				return nil, err
			}
			h.Set("Authorization", "Bearer "+key)
			return h, nil
		},
	})
	a.Adapter.Client().NoRetryHeaderTimeout = true
	return a
}

// borrowedCredentialSources names the environment variables this provider
// accepts that belong to a different vendor's tooling.
//
// OPENAI_API_KEY is listed on the "local" requirement so an operator who
// already has an OpenAI-shaped client configured does not have to invent a
// second variable for their llama.cpp server. But the value in it is a real
// OpenAI key, set for OpenAI, and llm.local.base_url does not have to name this
// machine. Nothing tied the two together: the loopback predicate existed and
// chose a connection pool with it, not whether to attach a credential — so an
// operator who pointed this provider at a remote inference host shipped their
// OpenAI key to that host as a bearer token, with nothing said about it.
var borrowedCredentialSources = map[string]bool{"OPENAI_API_KEY": true}

// DedicatedCredentialEnvVar is the variable that says "this key is for the
// server llm.local.base_url names". It is the one an operator sets on purpose.
const DedicatedCredentialEnvVar = "LOCAL_API_KEY"

// checkCredentialDestination refuses to send a borrowed credential off this
// machine.
//
// It fails the request rather than quietly dropping the header. Dropping it
// would leave a 401 to explain a decision this code made, and "the harness
// declined to send your key" and "your key was rejected" send an operator to
// opposite places. A credential resolved from this provider's own variable, or
// supplied in-process by an embedding program, is deliberate and travels
// wherever it is pointed; only a variable named for someone else's service is
// held back.
func checkCredentialDestination(baseURL string, secret credentials.Secret) error {
	if !borrowedCredentialSources[secret.Source()] {
		return nil
	}
	if transport.IsLoopbackURL(baseURL) {
		return nil
	}
	return fmt.Errorf(
		"refusing to send the credential in %s to %s: %s is not on this machine, and %s "+
			"is another service's key that happens to be accepted here as a convenience. "+
			"Set %s to the key that server actually wants, or point %s at a loopback address",
		secret.Source(), baseURL, baseURL, secret.Source(),
		DedicatedCredentialEnvVar, BaseURLSetting)
}

// Capability describes a model this adapter serves.
//
// The bool is false both for a model the server does not serve and for a server
// that could not be reached. Those are different conditions and the caller that
// needs to tell them apart is Stream, which reports the distinction through
// validate; Capability keeps llm.Provider's contract, under which false means
// only "this adapter does not serve it".
var _ llm.ContextCapabilityProvider = (*Adapter)(nil)

func (a *Adapter) Capability(model string) (llm.Capability, bool) {
	return a.CapabilityContext(context.Background(), model)
}

// CapabilityContext describes a model this adapter serves while honouring ctx
// for any model listing or dimension discovery probes.
func (a *Adapter) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	if strings.TrimSpace(model) == "" {
		return llm.Capability{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if a.cfg.AssumeModelServed {
		return a.capabilityFor(ctx, model), true
	}
	served, err := a.discover(ctx)
	if err != nil {
		return llm.Capability{}, false
	}
	if _, ok := served[model]; !ok {
		return llm.Capability{}, false
	}
	return a.capabilityFor(ctx, model), true
}

// capabilityFor merges what the server published with what the operator
// declared.
//
// Discovery wins on the context window, because a number read from the server
// beats a number typed into a setting — under-declaring it is the difference
// between compacting at 5% of a model's capacity and using it. Declared
// capabilities win where the operator turned something *off*, since that is a
// deliberate restriction rather than an unknown, and a harness that overruled
// it would be arguing with its operator about their own machine.
func (a *Adapter) capabilityFor(ctx context.Context, model string) llm.Capability {
	cap := a.cfg.baseCapability(model)
	dims := a.dimensionsFor(ctx, model)
	if dims.ContextWindow > 0 {
		cap.ContextWindow = dims.ContextWindow
		// The discovered window is the binding constraint, so the declared
		// output cap is re-clamped against it. A discovered window *smaller*
		// than the declared cap is the common case, not an exotic one: a 262k
		// model served with -c 8192 meets the shipped 16384-token default every
		// time llama.cpp starts.
		cap.MaxOutputTokens = outputCapFor(a.cfg.MaxOutputTokens, dims.ContextWindow)
	}
	if dims.CapabilitiesKnown {
		if !dims.SupportsCompletion {
			// Non-completion models (such as embedding-only models) cannot run
			// either native tools or text-fallback tool calls.
			cap.SupportsTools = false
		}
		// For completion-capable models, cap.SupportsTools stays governed by
		// Config.SupportsTools: models with native dims.SupportsTools send wire
		// tools, while completion-only models run via ToolModeTextFallback.
		//
		// openaicompat.toWireMessages does not encode ImageBlock, so leave
		// cap.SupportsImages false to reject image requests during
		// Capability.Validate. dims.SupportsVision still carries server metadata.
		if !a.cfg.SupportsReasoning && dims.SupportsReasoning {
			// Discovering that a server understands thinking does not mean it
			// accepts the reasoning_effort field, which is a separate wire
			// question the operator still declares. Effort levels stay off.
			cap.SupportsReasoning = false
		}
	}
	return cap
}

// requiresTextToolFallback reports whether the model's discovered capabilities
// require text-fallback tool delivery (completion-only without native tools).
func (a *Adapter) requiresTextToolFallback(ctx context.Context, model string) bool {
	if !a.cfg.SupportsTools || strings.TrimSpace(model) == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.dimensionsFor(ctx, model).TextToolFallbackOnly()
}

// constrainedGrammarEligible reports whether constrained local tool decoding is
// enabled for model on a llama.cpp runtime and has not been latched rejected by
// the server.
func (a *Adapter) constrainedGrammarEligible(ctx context.Context, model string) bool {
	if !a.cfg.SupportsTools || strings.TrimSpace(model) == "" {
		return false
	}
	if !a.constrainedToolsEnabled() || a.isGrammarRejected() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dims := a.dimensionsFor(ctx, model)
	if dims.Source == SourceLlamaCPP {
		return true
	}
	if rt, _, _, ok := a.cachedRuntime(); ok && ConstrainedToolsApplyOn(rt) {
		return true
	}
	return false
}

// usesTextToolFallback reports whether tool-enabled turns and tool history for
// model should use text-fallback mode instead of native wire tools.
//
// It returns true when Config.SupportsTools is enabled and either:
//   - the model's discovered capabilities report completion without native tool
//     support (TextToolFallbackOnly), or
//   - Config.ConstrainedTools or MANVI_EXP_LOCAL_CONSTRAINED_TOOLS is enabled,
//     the cached or discovered runtime is RuntimeLlamaCPP, and the server has
//     not latched a grammar rejection (llama-server refuses a grammar alongside
//     wire tools, so opted-in constrained decoding rides text-fallback mode).
func (a *Adapter) usesTextToolFallback(ctx context.Context, model string) bool {
	return a.requiresTextToolFallback(ctx, model) || a.constrainedGrammarEligible(ctx, model)
}

// toolModeFor selects native wire tools vs text-fallback-only mode for a model.
//
// Capability-driven fallback models (TextToolFallbackOnly) always use
// ToolModeTextFallback. Native-capable llama.cpp models enter
// ToolModeTextFallback only when tools are offered, a grammar is populated on
// req, and constrained grammar decoding is still eligible (not latched rejected);
// compile failures or latched rejections stay in ToolModeNative so wire tools
// and response_format are preserved.
func (a *Adapter) toolModeFor(ctx context.Context, req llm.Request) openaicompat.ToolMode {
	if a.requiresTextToolFallback(ctx, req.Model) {
		return openaicompat.ToolModeTextFallback
	}
	if !req.NoToolCalls && len(req.Tools) > 0 && strings.TrimSpace(req.Grammar) != "" && a.constrainedGrammarEligible(ctx, req.Model) {
		return openaicompat.ToolModeTextFallback
	}
	return openaicompat.ToolModeNative
}

// BaseURL is the address this adapter actually talks to.
//
// It is not always the configured one: when the operator left llm.local.base_url
// at its shipped guess, ResolveEndpoint may have found a server elsewhere. A
// caller reporting what a run will do has to be able to say which.
func (a *Adapter) BaseURL() string { return a.cfg.BaseURL }

// Dimensions reports what was established about a model and where each answer
// came from, for `manvi doctor` and `manvi probe`.
func (a *Adapter) Dimensions(ctx context.Context, model string) Dimensions {
	return a.dimensionsFor(ctx, model)
}

// ErrNoModelsListed is what discovery wraps when a server answered its model
// listing and the listing was empty: reachable, with nothing loaded. Scan reads
// it to report such a server as present instead of absent.
var ErrNoModelsListed = errors.New("the server listed no models; it is reachable but has nothing loaded")

// Models reports what the server currently serves, for `manvi providers` and
// for a refusal that can name the alternatives.
func (a *Adapter) Models(ctx context.Context) ([]string, error) {
	served, err := a.discover(ctx)
	if err != nil {
		return nil, err
	}
	return sortedCopy(served), nil
}

// Stream begins a model call, applying configured local sampling parameters when unset.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if req.Temperature == nil && a.cfg.Temperature != nil {
		req.Temperature = a.cfg.Temperature
	}
	if req.TopP == nil && a.cfg.TopP != nil {
		req.TopP = a.cfg.TopP
	}
	if req.MinP == nil && a.cfg.MinP != nil {
		req.MinP = a.cfg.MinP
	}
	if req.RepetitionPenalty == nil && a.cfg.RepetitionPenalty != nil {
		req.RepetitionPenalty = a.cfg.RepetitionPenalty
	}
	if req.TopK == nil && a.cfg.TopK != nil {
		req.TopK = a.cfg.TopK
	}
	if req.PresencePenalty == nil && a.cfg.PresencePenalty != nil {
		req.PresencePenalty = a.cfg.PresencePenalty
	}
	if req.FrequencyPenalty == nil && a.cfg.FrequencyPenalty != nil {
		req.FrequencyPenalty = a.cfg.FrequencyPenalty
	}
	if req.Seed == nil && a.cfg.Seed != nil {
		req.Seed = a.cfg.Seed
	}
	if len(req.Stop) == 0 && len(a.cfg.Stop) > 0 {
		req.Stop = append([]string(nil), a.cfg.Stop...)
	}
	// Validated once here with ctx, before the default output bound is resolved.
	// Resolving the bound means asking what the model's window is, and a request
	// naming no model — or one this server does not serve — has no window to ask
	// about: doing it the other way round contacts the server on behalf of a
	// request that is already refused, and reports a probe failure in place of
	// the naming error the operator needs. The context marker skips redundant
	// re-validation inside openaicompat.Adapter.Stream.
	if err := a.validate(ctx, req); err != nil {
		return nil, err
	}
	dims := a.dimensionsFor(ctx, req.Model)
	cap := a.capabilityFor(ctx, req.Model)
	if req.MaxTokens <= 0 {
		// openaicompat.Options.DefaultMaxTokens is fixed when the adapter is
		// constructed, from the declared cap, and discovery happens later — so
		// a request that names no MaxTokens would ship max_tokens: 16384 to a
		// server started with an 8192-token window for the whole life of the
		// process. The bound has to be applied here, where the discovered
		// window is known, rather than left to a value frozen before it was.
		if cap.MaxOutputTokens > 0 {
			req.MaxTokens = cap.MaxOutputTokens
		}
	}
	if dims.IsOllama {
		if req.NumCtx <= 0 {
			req.NumCtx = cap.ContextWindow
		}
		if dims.TrainingContextWindow > 0 && req.NumCtx > dims.TrainingContextWindow {
			req.NumCtx = dims.TrainingContextWindow
		}
		if req.NumCtx > maxPlausibleContextWindow {
			req.NumCtx = maxPlausibleContextWindow
		}
	} else {
		// Never emit Ollama-specific options.num_ctx to non-Ollama servers
		// (vLLM, llama.cpp, MLX, or unprobed endpoints).
		req.NumCtx = 0
	}
	applyLocalKeepAlive(&req)
	constraintMode := openaicompat.ToolModeNative
	if a.usesTextToolFallback(ctx, req.Model) {
		constraintMode = openaicompat.ToolModeTextFallback
	}
	if reason := a.applyConstrainedTools(&req, constraintMode); a.firstConstraintSkip(reason) {
		ctx = openaicompat.WithConstrainedToolsSkipped(ctx, reason)
	}
	return a.Adapter.Stream(context.WithValue(ctx, validatedKey{}, struct{}{}), req)
}

type validatedKey struct{}

// applyLocalKeepAlive copies MANVI_LLM_LOCAL_KEEP_ALIVE onto a request that
// did not name one. The field is json:"-" on llm.Request and is emitted only
// by the OpenAI-compatible wire body, so an Anthropic request never sends it.
// A blank value leaves the field unset, and the wire tag omits it.
func applyLocalKeepAlive(req *llm.Request) {
	if strings.TrimSpace(req.KeepAlive) != "" {
		return
	}
	if v := strings.TrimSpace(os.Getenv("MANVI_LLM_LOCAL_KEEP_ALIVE")); v != "" {
		req.KeepAlive = v
	}
}

// validate is the pre-send check. Unlike Capability it distinguishes the two
// failure modes, because this is where an operator reads the error.
func (a *Adapter) validate(ctx context.Context, req llm.Request) error {
	a.validateCount.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(req.Model) == "" {
		return errors.New("local: no model named; set llm.local.model or MANVI_MODEL")
	}
	if !a.cfg.AssumeModelServed {
		served, err := a.discover(ctx)
		if err != nil {
			return err
		}
		if _, ok := served[req.Model]; !ok {
			return &ErrNotServed{BaseURL: a.cfg.BaseURL, Model: req.Model, Served: sortedCopy(served)}
		}
	}
	cap := a.capabilityFor(ctx, req.Model)
	if err := ctx.Err(); err != nil {
		return err
	}
	return cap.Validate(req)
}

// listenerString neutralises a string a listener chose before anything else
// sees it. A model id or version comes off the wire from whatever answered on a
// port, and it is later printed to a terminal and into logs; ESC and the other
// terminal-hostile runes would be executed there rather than displayed. Doing
// it once, where the bytes are decoded, means no later printer has to remember.
// Line breaks are escaped as well, which ui.Sanitize keeps for ordinary text:
// an id that is one line of a listing must not be able to forge a second.
// Legitimate ids (letters, digits, '/', ':', '.', '-', '_') pass through
// unchanged, so matching a configured model against the listing is unaffected.
func listenerString(s string) string {
	return boundListenerString(listenerNewlines.Replace(ui.Sanitize(strings.TrimSpace(s))))
}

// maxListenerStringBytes bounds a model id or version a listener chose. Real
// ones are far shorter; the bound keeps one listener from filling every listing,
// doctor row and error that quotes it.
const maxListenerStringBytes = 256

// boundListenerString cuts s to maxListenerStringBytes on a rune boundary,
// ending in an ellipsis so a cut value is never mistaken for a whole one.
func boundListenerString(s string) string {
	const ellipsis = "…"
	if len(s) <= maxListenerStringBytes {
		return s
	}
	cut := maxListenerStringBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

var listenerNewlines = strings.NewReplacer("\n", `\n`, "\t", `\t`)

type modelList struct {
	Data []struct {
		ID string `json:"id"`
		// MaxModelLen is vLLM's addition to the model card. It is read here,
		// on the listing request the adapter already makes, rather than by a
		// second request to the same endpoint.
		MaxModelLen int `json:"max_model_len"`
	} `json:"data"`
}

const (
	// discoveryErrorRetry is the initial backoff for a failed /v1/models
	// discovery. Each consecutive failure doubles it up to DiscoveryTTL,
	// matching dimEntry.ttl so a transient server restart recovers quickly
	// while a permanently down server does not stampede.
	discoveryErrorRetry = 5 * time.Second
	// defaultDiscoveryStaleGrace caps how long a last-known-good model list may
	// be served past DiscoveryTTL when a refresh fails transiently.
	defaultDiscoveryStaleGrace = 5 * time.Minute
)

type discoveryFlight struct {
	done   chan struct{}
	served map[string]struct{}
	err    error
}

// discoveryErrorBackoff returns how long a failed discovery is cached before
// the next refresh attempt, doubling from discoveryErrorRetry up to
// discoveryTTL.
func discoveryErrorBackoff(failures int, discoveryTTL time.Duration) time.Duration {
	if failures <= 0 {
		return discoveryTTL
	}
	return min(discoveryTTL, discoveryErrorRetry<<min(max(failures-1, 0), 20))
}

func (a *Adapter) staleWindow() time.Duration {
	return a.cfg.DiscoveryTTL + min(a.cfg.DiscoveryTTL, defaultDiscoveryStaleGrace)
}

func (a *Adapter) canServeStaleLocked(now time.Time) bool {
	if a.served == nil || errors.Is(a.lastErr, ErrNoModelsListed) {
		return false
	}
	return now.Sub(a.servedAt) < a.staleWindow()
}

// discover returns the served model set, refreshing it when the cache is older
// than the TTL.
//
// Failures back off exponentially from discoveryErrorRetry up to DiscoveryTTL,
// coalescing concurrent callers onto a single detached flight so one cancelled
// caller cannot abort discovery for healthy siblings, and serving a recently
// verified listing within the bounded stale-while-error window during brief
// server restarts.
func (a *Adapter) discover(ctx context.Context) (map[string]struct{}, error) {
	// A fresh cached listing (or a stale one served through an error backoff)
	// costs no I/O, so it is answered whatever the caller's context; only a
	// network fetch is refused to a cancelled caller.
	a.mu.Lock()
	now := a.now()
	if a.lastErr == nil && a.served != nil && now.Sub(a.fetched) < a.cfg.DiscoveryTTL {
		served := a.served
		a.mu.Unlock()
		return served, nil
	}
	if a.lastErr != nil && now.Sub(a.fetched) < discoveryErrorBackoff(a.failures, a.cfg.DiscoveryTTL) {
		if a.canServeStaleLocked(now) {
			served := a.served
			a.mu.Unlock()
			return served, nil
		}
		err := a.lastErr
		a.mu.Unlock()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return nil, err
	}

	// Holding the lock across the request would serialise every caller behind
	// one network round trip, but releasing it lets several racing callers each
	// issue their own. A shared single-flight on a detached timeout context lets
	// all waiters receive the result as soon as it lands while allowing any
	// cancelled caller to exit immediately.
	f := a.flight
	if f == nil {
		f = &discoveryFlight{done: make(chan struct{})}
		a.flight = f
		go a.runDiscoveryFlight(context.WithoutCancel(ctx), f)
	}
	a.mu.Unlock()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return f.served, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *Adapter) runDiscoveryFlight(detachedCtx context.Context, f *discoveryFlight) {
	defer func() {
		a.mu.Lock()
		if a.flight == f {
			a.flight = nil
		}
		a.mu.Unlock()
		close(f.done)
	}()

	ctx, cancel := context.WithTimeout(detachedCtx, a.cfg.DiscoveryTimeout)
	defer cancel()

	served, err := a.fetchModels(ctx)

	a.mu.Lock()
	f.served, f.err = a.recordDiscoveryLocked(served, err)
	if a.flight == f {
		a.flight = nil
	}
	a.mu.Unlock()
}

func (a *Adapter) recordDiscoveryLocked(served map[string]struct{}, err error) (map[string]struct{}, error) {
	now := a.now()
	a.fetched = now
	if err == nil {
		a.served = served
		a.servedAt = now
		a.lastErr = nil
		a.failures = 0
		return served, nil
	}
	a.lastErr = err
	a.failures++
	if errors.Is(err, ErrNoModelsListed) {
		a.served = nil
		a.servedAt = time.Time{}
		return nil, err
	}
	if a.canServeStaleLocked(now) {
		return a.served, nil
	}
	return nil, err
}

func (a *Adapter) fetchModels(ctx context.Context) (map[string]struct{}, error) {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.DiscoveryTimeout)
	defer cancel()

	resp, err := a.Client().Get(ctx, openaicompat.ModelsPath)
	if err != nil {
		return nil, &ErrUndiscoverable{BaseURL: a.cfg.BaseURL, Err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	// Bounded: a server answering this endpoint with an unbounded stream must
	// not be able to exhaust the harness.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelListBytes))
	if err != nil {
		return nil, &ErrUndiscoverable{BaseURL: a.cfg.BaseURL, Err: err}
	}

	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawObj); err != nil {
		return nil, &ErrUndiscoverable{
			BaseURL: a.cfg.BaseURL,
			Err:     fmt.Errorf("the model listing was not the documented shape: %w", err),
		}
	}
	rawData, hasData := rawObj["data"]
	if !hasData {
		return nil, &ErrUndiscoverable{
			BaseURL: a.cfg.BaseURL,
			Err:     errors.New(`the model listing was not the documented shape: missing "data" field`),
		}
	}
	var list modelList
	if err := json.Unmarshal(rawData, &list.Data); err != nil {
		return nil, &ErrUndiscoverable{
			BaseURL: a.cfg.BaseURL,
			Err:     fmt.Errorf("the model listing was not the documented shape: %w", err),
		}
	}

	served := make(map[string]struct{}, len(list.Data))
	windows := map[string]int{}
	for _, m := range list.Data {
		id := listenerString(m.ID)
		if m.MaxModelLen > 0 && id != "" {
			windows[id] = m.MaxModelLen
		}
		if id == "" {
			// An entry with no id names no model. Skipping it is right;
			// admitting it would let the empty string match a request whose
			// model was never set.
			continue
		}
		served[id] = struct{}{}
	}
	a.dimMu.Lock()
	a.listedWindows = windows
	a.dimMu.Unlock()
	if len(served) == 0 {
		return nil, &ErrUndiscoverable{
			BaseURL: a.cfg.BaseURL,
			Err:     ErrNoModelsListed,
		}
	}
	return served, nil
}

// ReplayableOn answers the ReasoningReplayer question for this adapter.
//
// Always false, including for the very model that produced the reasoning. The
// OpenAI-compatible wire has no field that carries a thinking block back, so
// there is no such thing as replaying it here — and the wire adapter refuses a
// message containing one, which would end the turn on the step after the model
// first thought out loud.
func (a *Adapter) ReplayableOn(fromModel, toModel string) bool {
	return ReplayableOn(fromModel, toModel)
}

var (
	_ llm.TextOnlyToolHistory        = (*Adapter)(nil)
	_ llm.RequestTextOnlyToolHistory = (*Adapter)(nil)
)

// RequiresTextOnlyToolHistory answers llm.TextOnlyToolHistory for this adapter.
//
// Returns true only when tools are enabled on the adapter and the target
// model's discovered capabilities unconditionally require text-only tool
// history (TextToolFallbackOnly). Native-capable llama.cpp models with
// MANVI_EXP_LOCAL_CONSTRAINED_TOOLS enabled return false so model-only callers
// such as PrepareHistoryFor keep ToolCallBlock and ToolResultBlock structured;
// openaicompat.Adapter.buildRequestWithMode lowers them on the wire only when
// the request actually encodes in ToolModeTextFallback, preserving native tool
// roles on compile failures, NoToolCalls turns, and mid-session grammar
// rejection retries. Request-aware callers such as Loop.assembleRequest use
// RequiresTextOnlyToolHistoryForRequest below. When model dimensions are already
// cached within DiscoveryTTL (the common case after Capability or Stream), this
// reads from the in-memory cache with no network I/O. If discovery has not yet
// run, it runs a bounded single-flight probe via dimensionsFor (using
// DiscoveryTimeout) and caches the result; when probing is disabled
// (AssumeModelServed or TrustDeclaredContext) or ctx is already cancelled, no
// blocking probe is issued.
func (a *Adapter) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	return a.requiresTextToolFallback(ctx, model)
}

// RequiresTextOnlyToolHistoryForRequest answers llm.RequestTextOnlyToolHistory
// for this adapter so Stage 2 history lowering matches the exact wire tool mode
// that Stream and toolModeFor will use for req.
//
// Completion-only models (TextToolFallbackOnly) always require text-only tool
// history. Native-capable llama.cpp models with constrained tool decoding
// enabled require text-only tool history only when NoToolCalls is false, at
// least one tool is offered, constrainedGrammarEligible is true, and either
// req.Grammar is already populated or constrainedCache.getOrCompile succeeds
// with a non-empty grammar. Compile failures are never latched onto
// grammarRejected because a later turn with a different tool set may compile.
func (a *Adapter) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	if a.requiresTextToolFallback(ctx, req.Model) {
		return true
	}
	if req.NoToolCalls || len(req.Tools) == 0 {
		return false
	}
	if !a.constrainedGrammarEligible(ctx, req.Model) {
		return false
	}
	if strings.TrimSpace(req.Grammar) != "" {
		return true
	}
	if a.constrainedCache != nil {
		compiled := a.constrainedCache.getOrCompile(RuntimeLlamaCPP, a.cfg.AssumeReasoningPrefill, req.Tools)
		return compiled.err == nil && strings.TrimSpace(compiled.grammar) != ""
	}
	g, err := compileLlamaCPPGrammar(req.Tools, a.cfg.AssumeReasoningPrefill)
	return err == nil && strings.TrimSpace(g) != ""
}
