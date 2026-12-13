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
	mu               sync.Mutex
	served           map[string]struct{}
	fetched          time.Time
	lastErr          error
	discoverFailures int
	inflightDone     chan struct{}
	// now is injected for tests, so TTL behaviour is asserted rather than
	// slept through.
	now func() time.Time

	// dimMu guards the discovered-dimensions cache, which is keyed by model
	// because one server can serve several with different windows.
	dimMu sync.Mutex
	dims  map[string]dimEntry
	// dimInflight names the models a probe is currently running for, so a cold
	// fan-out coalesces onto one probe instead of one per caller. It is the
	// same bargain a.inflight strikes for model discovery, kept in the same
	// shape so this package has one idiom for it rather than two.
	dimInflight map[string]bool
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
	a := &Adapter{cfg: cfg, now: time.Now}
	a.Adapter = openaicompat.New(openaicompat.Options{
		Name:             Name,
		BaseURL:          cfg.BaseURL,
		DefaultBaseURL:   DefaultBaseURL,
		DefaultMaxTokens: cfg.MaxOutputTokens,
		Validate:         a.validate,
		// Only sent when the operator declared that their server understands
		// it. Capability.Validate has already refused an effort level on a
		// server declared not to support reasoning, so by the time a request is
		// built this flag and the catalogue agree.
		SendReasoningEffort:    cfg.SupportsReasoning,
		SendOllamaNumCtx:       true,
		StallTimeout:           cfg.StallTimeout,
		HeaderTimeout:          headerTimeout,
		AssumeReasoningPrefill: cfg.AssumeReasoningPrefill,
		// A local server is the one place a tool call can be left in the text:
		// it is only as good as the tool-call parser it was launched with. A
		// hosted provider (xai) leaves this off.
		TextToolFallback: true,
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
func (a *Adapter) Capability(model string) (llm.Capability, bool) {
	if strings.TrimSpace(model) == "" {
		return llm.Capability{}, false
	}
	if a.cfg.AssumeModelServed {
		return a.capabilityFor(context.Background(), model), true
	}
	served, err := a.discover(context.Background())
	if err != nil {
		return llm.Capability{}, false
	}
	if _, ok := served[model]; !ok {
		return llm.Capability{}, false
	}
	return a.capabilityFor(context.Background(), model), true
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
		cap.SupportsTools = cap.SupportsTools && dims.SupportsTools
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
	// Validated here, before the default output bound is resolved, and again by
	// the wire adapter on the way out. Resolving the bound means asking what the
	// model's window is, and a request naming no model — or one this server does
	// not serve — has no window to ask about: doing it the other way round
	// contacts the server on behalf of a request that is already refused, and
	// reports a probe failure in place of the naming error the operator needs.
	if err := a.validate(ctx, req); err != nil {
		return nil, err
	}
	dims := a.dimensionsFor(ctx, req.Model)
	cap := a.capabilityFor(ctx, req.Model)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	return a.Adapter.Stream(ctx, req)
}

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
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(req.Model) == "" {
		return errors.New("local: no model named; set llm.local.model or MANVI_MODEL")
	}
	if a.cfg.AssumeModelServed {
		cap := a.capabilityFor(ctx, req.Model)
		if err := ctx.Err(); err != nil {
			return err
		}
		return cap.Validate(req)
	}
	served, err := a.discover(ctx)
	if err != nil {
		return err
	}
	if _, ok := served[req.Model]; !ok {
		return &ErrNotServed{BaseURL: a.cfg.BaseURL, Model: req.Model, Served: sortedCopy(served)}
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

// discoverErrorTTL is how long a discovery failure is cached before the next
// caller retries /v1/models: unprobedRetry on the first failure, doubling on
// each consecutive failure up to discovery (DiscoveryTTL). The shift is capped
// well before it could overflow, matching dimEntry.ttl.
func discoverErrorTTL(failures int, discovery time.Duration) time.Duration {
	return min(discovery, unprobedRetry<<min(max(failures-1, 0), 20))
}

func (a *Adapter) cachedDiscoveryLocked() (map[string]struct{}, error, bool) {
	if a.served == nil && a.lastErr == nil {
		return nil, nil, false
	}
	ttl := a.cfg.DiscoveryTTL
	if a.lastErr != nil {
		ttl = discoverErrorTTL(a.discoverFailures, a.cfg.DiscoveryTTL)
	}
	if a.now().Sub(a.fetched) >= ttl {
		return nil, nil, false
	}
	return a.served, a.lastErr, true
}

// discover returns the served model set, refreshing it when the cache is older
// than the TTL.
//
// A genuine server failure is cached with bounded exponential backoff starting
// at unprobedRetry and doubling up to DiscoveryTTL. Without negative caching, a
// down server turns every Capability call on a fan-out into its own connection
// attempt; with exponential backoff instead of a flat DiscoveryTTL, a transient
// restart or 503 recovers promptly while a dead server still avoids stampedes.
// Caller cancellations are never cached so aborting one turn cannot poison
// subsequent turns.
func (a *Adapter) discover(ctx context.Context) (map[string]struct{}, error) {
	var deadline *time.Timer
	defer func() {
		if deadline != nil {
			deadline.Stop()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		a.mu.Lock()
		if served, err, ok := a.cachedDiscoveryLocked(); ok {
			a.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return served, nil
		}
		// Holding the lock across the request would serialise every caller behind
		// one network round trip, but releasing it lets several racing callers each
		// issue their own. inflightDone makes the losers wait for the winner's
		// result instead, which is the point of caching a slow answer.
		if a.inflightDone != nil {
			waitCh := a.inflightDone
			a.mu.Unlock()
			if deadline == nil {
				deadline = time.NewTimer(a.cfg.DiscoveryTimeout)
			}
			served, err, retry := a.awaitInflight(ctx, waitCh, deadline.C)
			if !retry {
				return served, err
			}
			continue
		}
		doneCh := make(chan struct{})
		a.inflightDone = doneCh
		a.mu.Unlock()

		served, err := a.fetchModels(ctx)
		callerDone := ctx.Err() != nil

		a.mu.Lock()
		a.inflightDone = nil
		if err != nil && callerDone {
			// Leave the cache untouched and wake waiting callers so they can
			// retry or exit cleanly without seeing a poisoned error.
			close(doneCh)
			a.mu.Unlock()
			return nil, ctx.Err()
		}
		a.fetched = a.now()
		if err != nil {
			a.served = nil
			a.lastErr = err
			a.discoverFailures++
		} else {
			a.served = served
			a.lastErr = nil
			a.discoverFailures = 0
		}
		close(doneCh)
		a.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return served, nil
	}
}

// awaitInflight waits for whichever caller is already discovering, bounded by
// the caller's context and by the discovery timeout, so a wedged request cannot
// strand every other goroutine behind it. When the leader finishes without
// populating a fresh cache entry (for example, due to caller cancellation), it
// returns retry=true so the caller can take over discovery or coalesce onto a
// new leader.
func (a *Adapter) awaitInflight(ctx context.Context, waitCh <-chan struct{}, deadline <-chan time.Time) (map[string]struct{}, error, bool) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err(), false
	case <-deadline:
		return nil, &ErrUndiscoverable{
			BaseURL: a.cfg.BaseURL,
			Err:     fmt.Errorf("timed out after %s waiting for an in-flight model discovery", a.cfg.DiscoveryTimeout),
		}, false
	case <-waitCh:
		a.mu.Lock()
		served, err, ok := a.cachedDiscoveryLocked()
		a.mu.Unlock()
		if ok {
			if err != nil {
				return nil, err, false
			}
			return served, nil, false
		}
		return nil, nil, true
	}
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
