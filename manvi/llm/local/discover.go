package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Model dimensions are discovered where the server exposes them and declared
// where it does not.
//
// The package doc argues that a local server publishes no context window, so
// the operator must declare one. That is true of the OpenAI model listing and
// false of the servers this adapter actually talks to:
//
//   - Ollama's /api/show returns "<arch>.context_length" in model_info, and a
//     capabilities list naming tools, vision and thinking — three of the things
//     the flag catalogue currently asks an operator to assert by hand.
//   - vLLM puts max_model_len on each entry of /v1/models.
//   - llama.cpp's /props reports the n_ctx the server was actually started with,
//     which is the number that matters: a 262k model served with -c 8192 has an
//     8192-token window no matter what the weights say.
//   - the MLX server's /health carries effective_context_limit, which is that
//     same binding number, beside the loaded_context_size the weights allow.
//
// That last one was written off here as unanswerable — "only /v1/models and
// /health" was correct about the endpoints and wrong about the conclusion, and
// the cost of the mistake was a 262k model running against the 32k default and
// compacting history it had eight times the room for. Not every server answers
// even so. Hence: probe, fall back to the declaration, and always report which
// source won. A discovered
// window and a guessed one lead to the same request and to very different
// confidence, and an operator who cannot tell them apart cannot tell whether a
// mid-turn truncation was their configuration or their server.

// Source names where a dimension came from.
type Source string

const (
	// SourceDeclared is the operator's own setting.
	SourceDeclared Source = "declared"
	// SourceOllama is Ollama's /api/show.
	SourceOllama Source = "ollama:/api/show"
	// SourceOllamaPS is Ollama's /api/ps runtime context_length for a loaded model.
	SourceOllamaPS Source = "ollama:/api/ps"
	// SourceOllamaParameters is Ollama's /api/show Modelfile parameters num_ctx.
	SourceOllamaParameters Source = "ollama:/api/show (parameters)"
	// SourceVLLM is the max_model_len field on /v1/models.
	SourceVLLM Source = "vllm:/v1/models"
	// SourceLlamaCPP is llama.cpp's /props.
	SourceLlamaCPP Source = "llama.cpp:/props"
	// SourceMLX is the MLX server's /health.
	SourceMLX Source = "mlx:/health"
	// SourceDeclaredImplausible is the declaration, used because the server
	// published a window that cannot be real. It is a separate value from
	// SourceDeclared because the two lead an operator to different places: the
	// first means their server is reporting nonsense, the second means it
	// reports nothing at all.
	SourceDeclaredImplausible Source = "declared (the server's window was not believable)"
)

// Dimensions is what could be established about a served model.
type Dimensions struct {
	ContextWindow int
	// Source names where ContextWindow came from.
	Source Source
	// SupportsTools and SupportsReasoning are only set when the server said so;
	// Known reports whether they mean anything.
	SupportsTools     bool
	SupportsReasoning bool
	SupportsVision    bool
	// SupportsCompletion reports that the model generates text at all. It is
	// tracked separately from the rest because a local cache holds models that
	// do not: an embedding model answers /v1/models beside every chat model,
	// and offering it as something to run a turn on wastes an operator's time
	// on a failure whose cause is the model, not their configuration.
	SupportsCompletion bool
	// SupportsEmbedding reports that the server explicitly listed an embedding
	// capability for this model.
	SupportsEmbedding bool
	CapabilitiesKnown bool
	// ImplausibleWindow and RejectedSource record a window that was read off
	// the server and refused, so the refusal is reportable rather than silent.
	// Zero unless Source is SourceDeclaredImplausible.
	ImplausibleWindow int
	RejectedSource    Source
	// ProbeFailed records that the server did not answer at least one probe
	// (a timeout, a refused or dropped connection) and none produced a window,
	// so the declaration stands for want of an answer, not because the server
	// was shown to publish none. Only meaningful for a declared window.
	ProbeFailed bool
	// IsOllama records that the endpoint answered Ollama's native /api/show
	// surface, so outgoing chat requests may enforce options.num_ctx.
	IsOllama bool
	// TrainingContextWindow is the GGUF training maximum reported by Ollama's
	// /api/show model_info.<arch>.context_length. It is an upper bound on what
	// the weights support, not the runtime KV-cache window Ollama allocates.
	TrainingContextWindow int
}

// Embedding reports a model the server explicitly described as embedding-only.
// False when the server published no capabilities or when the model supports
// completion, because unknown is not a negative.
func (d Dimensions) Embedding() bool {
	return d.CapabilitiesKnown && !d.SupportsCompletion && d.SupportsEmbedding
}

// TextToolFallbackOnly reports a completion model whose server published
// capabilities without native tool support. Tool-enabled turns run by injecting
// tool schemas into the system prompt and recovering <tool_call> blocks via
// TextToolFallback without sending the wire tools array.
func (d Dimensions) TextToolFallbackOnly() bool {
	return d.CapabilitiesKnown && d.SupportsCompletion && !d.SupportsTools
}

// Discovered reports whether the window came from the server rather than a
// setting.
func (d Dimensions) Discovered() bool {
	return d.Source != "" && d.Source != SourceDeclared && d.Source != SourceDeclaredImplausible
}

// Describe renders the provenance for an operator.
func (d Dimensions) Describe() string {
	if d.Source == SourceDeclaredImplausible {
		return fmt.Sprintf("%d tokens (declared; %s reported %d tokens, past the %d-token ceiling, "+
			"so it was not believed)", d.ContextWindow, d.RejectedSource, d.ImplausibleWindow,
			maxPlausibleContextWindow)
	}
	if !d.Discovered() && d.ProbeFailed {
		return fmt.Sprintf("%d tokens (declared; the server did not answer the window probes, so what it publishes is unknown)", d.ContextWindow)
	}
	if !d.Discovered() && d.IsOllama {
		if d.TrainingContextWindow > 0 {
			return fmt.Sprintf("%d tokens (declared for ollama; weights support up to %d tokens)", d.ContextWindow, d.TrainingContextWindow)
		}
		return fmt.Sprintf("%d tokens (declared for ollama)", d.ContextWindow)
	}
	if !d.Discovered() {
		return fmt.Sprintf("%d tokens (declared; this server publishes no window)", d.ContextWindow)
	}
	return fmt.Sprintf("%d tokens (from %s)", d.ContextWindow, d.Source)
}

// ollamaShow is the useful part of Ollama's /api/show.
type ollamaShow struct {
	ModelInfo    map[string]json.RawMessage `json:"model_info"`
	Parameters   string                     `json:"parameters"`
	Capabilities []string                   `json:"capabilities"`
}

// ollamaPS is the useful part of Ollama's /api/ps.
type ollamaPS struct {
	Models []struct {
		Name          string `json:"name"`
		Model         string `json:"model"`
		ContextLength int    `json:"context_length"`
	} `json:"models"`
}

// llamaProps is the useful part of llama.cpp's /props.
type llamaProps struct {
	DefaultGenerationSettings struct {
		NCtx int `json:"n_ctx"`
	} `json:"default_generation_settings"`
	NCtx int `json:"n_ctx"`
}

// maxDimEntries bounds the discovered-dimensions cache. It is keyed by a
// caller-supplied model string, and with assume_model_served on any string a
// caller passes reaches it, so a long-lived `manvi serve` process would
// otherwise grow this map for the life of the run. A machine serving more than
// a couple of hundred distinct models inside one TTL is not a real
// configuration; the bound exists for the unbounded-key case, not to ration a
// real server.
const maxDimEntries = 256

// maxPlausibleContextWindow bounds a window read off a server before it is
// believed.
//
// The package doc argues for a modest *declared* default because over-declaring
// a window produces a request the server truncates deep into a turn — and then
// trusted any positive *discovered* number without bound, which is the same
// mistake with the operator taken out of it. A model card carrying
// "context_length": 10000000000 yields a ten-billion-token budget the harness
// never compacts against, so every request overflows the real server mid-turn.
//
// The number: 2^24 is roughly 16.8M tokens, comfortably above the largest
// window any released open-weight model declares (Llama 4 Scout's 10,485,760),
// so no real server trips it, while a garbage or unit-confused field is orders
// of magnitude past it. A window above this is not clamped to some number
// nobody chose — it falls back to the operator's declaration, and Describe()
// says that is what happened.
const maxPlausibleContextWindow = 1 << 24

// maxProbeBytes bounds every discovery read. A server answering these endpoints
// with an unbounded stream must not be able to exhaust the harness.
const maxProbeBytes = 4 << 20

// probeDimensions asks the server what it can, in cheapest-first order, and
// stops at the first definite answer.
//
// Every probe failure is silent and non-fatal by design: these endpoints are
// server-specific, so a 404 is the expected answer from the two thirds of
// servers that are not the one being probed. What must never be silent is the
// *result*, which carries its own provenance.
func (a *Adapter) cacheRuntime(rt Runtime, llamaDims Dimensions, hasLlamaDims bool) {
	a.dimMu.Lock()
	a.runtime = rt
	a.llamaDims = llamaDims
	a.hasLlamaDims = hasLlamaDims
	a.runtimeAt = a.now()
	a.dimMu.Unlock()
}

func (a *Adapter) cachedRuntime() (Runtime, Dimensions, bool, bool) {
	a.dimMu.Lock()
	defer a.dimMu.Unlock()
	if a.runtime == "" || a.now().Sub(a.runtimeAt) >= a.cfg.DiscoveryTTL {
		return "", Dimensions{}, false, false
	}
	return a.runtime, a.llamaDims, a.hasLlamaDims, true
}

func (a *Adapter) probeDimensionsForRuntime(ctx context.Context, model string, rt Runtime, llamaDims Dimensions, hasLlamaDims bool) Dimensions {
	declared := a.declaredDimensions()
	if a.cfg.TrustDeclaredContext || a.cfg.AssumeModelServed {
		return declared
	}

	ctx, cancel := context.WithTimeout(ctx, a.cfg.DiscoveryTimeout)
	defer cancel()
	log := &probeLog{}
	ctx = context.WithValue(ctx, probeLogKey{}, log)

	switch rt {
	case RuntimeVLLM:
		if d, ok := a.probeVLLM(ctx, model); ok {
			return believable(d, declared)
		}
	case RuntimeLlamaCPP:
		if hasLlamaDims {
			return believable(llamaDims, declared)
		}
		if d, ok := a.probeLlamaCPP(ctx); ok {
			a.cacheRuntime(RuntimeLlamaCPP, d, true)
			return believable(d, declared)
		}
	case RuntimeOllama:
		if d, ok := a.probeOllama(ctx, model, declared); ok {
			return clampToTrainingWindow(believable(d, declared))
		}
	case RuntimeLMStudio, RuntimeUnidentified:
		if d, ok := a.probeMLX(ctx, model); ok {
			return believable(d, declared)
		}
	}
	if log.failed.Load() {
		declared.ProbeFailed = true
	}
	return declared
}

func (a *Adapter) probeDimensions(ctx context.Context, model string) Dimensions {
	declared := a.declaredDimensions()

	// AssumeModelServed means the operator asked the harness not to interrogate
	// their server. Probing for dimensions would contradict that, so it implies
	// trusting the declaration here too.
	if a.cfg.TrustDeclaredContext || a.cfg.AssumeModelServed {
		return declared
	}

	if rt, llamaDims, hasLlamaDims, ok := a.cachedRuntime(); ok {
		return a.probeDimensionsForRuntime(ctx, model, rt, llamaDims, hasLlamaDims)
	}

	ctx, cancel := context.WithTimeout(ctx, a.cfg.DiscoveryTimeout)
	defer cancel()
	log := &probeLog{}
	ctx = context.WithValue(ctx, probeLogKey{}, log)

	// The probes all ask one host. Once a native probe could not run (refused or
	// dropped connection, timeout), the rest would only repeat the failure at the
	// server's expense, so the run ends there and says so. The first probe reads
	// the model listing, whose failure may be a cached one from an earlier call
	// and says nothing about the native endpoints, so it does not end the run.
	probes := []struct {
		rt    Runtime
		probe func() (Dimensions, bool)
	}{
		{RuntimeVLLM, func() (Dimensions, bool) { return a.probeVLLM(ctx, model) }},
		{RuntimeOllama, func() (Dimensions, bool) { return a.probeOllama(ctx, model, declared) }},
		{RuntimeLlamaCPP, func() (Dimensions, bool) { return a.probeLlamaCPP(ctx) }},
		{RuntimeUnidentified, func() (Dimensions, bool) { return a.probeMLX(ctx, model) }},
	}
	for i, p := range probes {
		if d, ok := p.probe(); ok {
			if p.rt == RuntimeLlamaCPP {
				a.cacheRuntime(RuntimeLlamaCPP, d, true)
			} else {
				a.cacheRuntime(p.rt, Dimensions{}, false)
			}
			return clampToTrainingWindow(believable(d, declared))
		}
		if i > 0 && log.failed.Load() {
			declared.ProbeFailed = true
			return declared
		}
	}
	return declared
}

// probeLog collects whether any probe of one probeDimensions run could not
// complete. It rides the context because the probes return only an answer or
// nothing, and a held caller (endpoints.go) shares them: a probe run without a
// log records nothing.
type probeLog struct{ failed atomic.Bool }

type probeLogKey struct{}

// noteProbeFailure records err on the run's log when it means the probe could
// not run to an answer. An HTTP status is an answer (a 404 says the server is
// not that kind of server); a transport failure, a timeout, a cancellation or
// a body that could not be read is not.
func noteProbeFailure(ctx context.Context, err error) {
	if err == nil {
		return
	}
	log, _ := ctx.Value(probeLogKey{}).(*probeLog)
	if log == nil {
		return
	}
	var te *transport.Error
	if errors.As(err, &te) && te.Status != 0 {
		return
	}
	log.failed.Store(true)
}

// unprobedRetry is how long a result for a server that did not answer its
// probes is first kept; each further consecutive failure doubles it (see
// dimEntry.ttl). It is short because the result is a guess made for want of an
// answer, and the next caller should ask again soon; it is not zero because a
// hung server costs every caller DiscoveryTimeout, and a bounded cache is what
// keeps that from being paid on every call.
const unprobedRetry = 10 * time.Second

// declaredDimensions is what the operator said, which is the answer whenever
// the server will not give one.
func (a *Adapter) declaredDimensions() Dimensions {
	return Dimensions{ContextWindow: a.cfg.ContextWindow, Source: SourceDeclared}
}

// unprobedDimensions is the declaration for a caller that got no answer from
// the server because it never asked: another caller's probe outlasted the wait.
func (a *Adapter) unprobedDimensions() Dimensions {
	d := a.declaredDimensions()
	d.ProbeFailed = true
	return d
}

// believable refuses a discovered window past maxPlausibleContextWindow and
// falls back to the declaration, keeping what was rejected so an operator can
// see it.
//
// What the same response said about tools, vision and thinking survives: those
// are separate fields answering separate questions, and discarding a model's
// vision capability because a number beside it was wrong would trade one silent
// misconfiguration for another.
func believable(d, declared Dimensions) Dimensions {
	if d.ContextWindow <= maxPlausibleContextWindow {
		return d
	}
	out := d
	out.ContextWindow = declared.ContextWindow
	out.ImplausibleWindow = d.ContextWindow
	out.RejectedSource = d.Source
	out.Source = SourceDeclaredImplausible
	return out
}

// probeVLLM reads the window off the model listing the adapter already
// fetched. It issues no request of its own: the listing and the window come
// from the same endpoint, and asking twice would double every startup.
func (a *Adapter) probeVLLM(ctx context.Context, model string) (Dimensions, bool) {
	if err := ctx.Err(); err != nil {
		noteProbeFailure(ctx, err)
		return Dimensions{}, false
	}
	// discover runs its own DiscoveryTimeout-bounded single-flight; detaching
	// ctx here ensures probeDimensions waits for that flight to settle rather
	// than racing ahead of it by a fraction of a millisecond on timeout.
	if _, err := a.discover(context.WithoutCancel(ctx)); err != nil {
		noteProbeFailure(ctx, err)
		return Dimensions{}, false
	}
	a.dimMu.Lock()
	window := a.listedWindows[model]
	a.dimMu.Unlock()
	if window <= 0 {
		return Dimensions{}, false
	}
	return Dimensions{ContextWindow: window, Source: SourceVLLM}, true
}

// clampToTrainingWindow ensures the resolved runtime window never exceeds the
// model's reported GGUF training maximum when one is known.
func clampToTrainingWindow(d Dimensions) Dimensions {
	if d.TrainingContextWindow > 0 && d.ContextWindow > d.TrainingContextWindow {
		d.ContextWindow = d.TrainingContextWindow
	}
	return d
}

func (a *Adapter) probeOllama(ctx context.Context, model string, declared Dimensions) (Dimensions, bool) {
	// /api/show sits beside the OpenAI-compatible surface, not under it: the
	// base URL ends in /v1 and this endpoint does not.
	base, ok := a.nativeRoot()
	if !ok {
		return Dimensions{}, false
	}
	payload, err := json.Marshal(map[string]string{"model": model})
	if err != nil {
		return Dimensions{}, false
	}
	body, err := a.postBoundedAbsolute(ctx, base+"/api/show", payload)
	if err != nil {
		return Dimensions{}, false
	}
	var show ollamaShow
	if json.Unmarshal(body, &show) != nil {
		return Dimensions{}, false
	}

	trainingWindow := contextLengthFrom(show.ModelInfo)
	paramCtx := ollamaParametersNumCtx(show.Parameters)
	if trainingWindow == 0 && paramCtx == 0 && len(show.Capabilities) == 0 {
		return Dimensions{}, false
	}

	psCtx := a.probeOllamaPS(ctx, base, model)

	d := Dimensions{IsOllama: true}
	if trainingWindow > 0 && trainingWindow <= maxPlausibleContextWindow {
		d.TrainingContextWindow = trainingWindow
	}
	for _, raw := range show.Capabilities {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		d.CapabilitiesKnown = true
		switch c {
		case "tools":
			d.SupportsTools = true
		case "thinking":
			d.SupportsReasoning = true
		case "vision":
			d.SupportsVision = true
		case "completion":
			d.SupportsCompletion = true
		case "embedding":
			d.SupportsEmbedding = true
		}
	}

	switch {
	case psCtx > 0:
		d.ContextWindow = psCtx
		d.Source = SourceOllamaPS
	case paramCtx > 0:
		d.ContextWindow = paramCtx
		d.Source = SourceOllamaParameters
	default:
		d.ContextWindow = declared.ContextWindow
		d.Source = SourceDeclared
	}
	return d, true
}

// probeOllamaPS asks Ollama's /api/ps for the runtime context_length of a
// currently loaded model. A missing endpoint, a cold model, or an unreadable
// response yields 0 so discovery falls back to /api/show parameters or the
// operator's declaration.
func (a *Adapter) probeOllamaPS(ctx context.Context, base, model string) int {
	body, err := a.getBoundedAbsolute(ctx, base+"/api/ps")
	if err != nil {
		return 0
	}
	var ps ollamaPS
	if json.Unmarshal(body, &ps) != nil {
		return 0
	}
	want := normalizeOllamaModelName(model)
	for _, m := range ps.Models {
		if m.ContextLength <= 0 {
			continue
		}
		if normalizeOllamaModelName(m.Model) == want || normalizeOllamaModelName(m.Name) == want {
			return m.ContextLength
		}
	}
	return 0
}

func normalizeOllamaModelName(model string) string {
	s := strings.TrimSpace(model)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, ":") {
		return s + ":latest"
	}
	return s
}

// ollamaParametersNumCtx extracts a positive num_ctx directive from Ollama's
// /api/show parameters string (Modelfile format, e.g. "num_ctx 8192"). When
// multiple num_ctx lines appear, the last valid one wins.
func ollamaParametersNumCtx(parameters string) int {
	best := 0
	for _, line := range strings.Split(parameters, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "num_ctx") {
			continue
		}
		raw := strings.Trim(fields[1], `"'`)
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			best = n
		}
	}
	return best
}

// contextLengthFrom picks the text context window out of Ollama's model_info.
//
// The key is architecture-prefixed — "qwen3_5.context_length" — and the
// architecture is whatever the model happens to be, so it is matched by suffix
// rather than guessed. More than one key can match: a vision-language model
// carries "<arch>.vision.context_length" beside "<arch>.context_length", and
// the first is the window of the vision tower, not of the text model the
// harness budgets against. Ranging the map and taking the first suffix match
// therefore gave one server two answers — 262144 tokens in one process and 1024
// in the next, both reported as authoritative — because Go randomises map
// iteration order.
//
// Determinism alone would not fix it; picking 1024 every time is just as wrong.
// The rule, in order:
//
//  1. model_info names its own architecture in "general.architecture", and
//     "<that>.context_length" is the model's own statement of its text window.
//     Where the server publishes it, that is the answer and nothing else is
//     consulted.
//  2. Otherwise the shallowest key wins: an extra segment before
//     ".context_length" namespaces the value under a component — vision, audio,
//     a bundled encoder — and a component's window is not the model's.
//  3. Ties break on the lexicographically smaller key, so a card the first two
//     rules cannot separate still yields the same budget in every process.
func contextLengthFrom(info map[string]json.RawMessage) int {
	if arch, ok := stringField(info["general.architecture"]); ok {
		if n, ok := positiveInt(info[arch+".context_length"]); ok {
			return n
		}
	}
	bestKey, best := "", 0
	for key, raw := range info {
		if !strings.HasSuffix(key, ".context_length") {
			continue
		}
		n, ok := positiveInt(raw)
		if !ok {
			continue
		}
		if bestKey == "" || moreSpecificContextKey(key, bestKey) {
			bestKey, best = key, n
		}
	}
	return best
}

// moreSpecificContextKey reports whether candidate describes the text model
// more nearly than incumbent does: fewer namespace segments first, then the
// lexicographically smaller key so the choice never depends on map order.
func moreSpecificContextKey(candidate, incumbent string) bool {
	c, i := strings.Count(candidate, "."), strings.Count(incumbent, ".")
	if c != i {
		return c < i
	}
	return candidate < incumbent
}

func stringField(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil || s == "" {
		return "", false
	}
	return s, true
}

func positiveInt(raw json.RawMessage) (int, bool) {
	var n int
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (a *Adapter) probeLlamaCPP(ctx context.Context) (Dimensions, bool) {
	base, ok := a.nativeRoot()
	if !ok {
		return Dimensions{}, false
	}
	body, err := a.getBoundedAbsolute(ctx, base+"/props")
	if err != nil {
		return Dimensions{}, false
	}
	var props llamaProps
	if json.Unmarshal(body, &props) != nil {
		return Dimensions{}, false
	}
	window := props.DefaultGenerationSettings.NCtx
	if window <= 0 {
		window = props.NCtx
	}
	if window <= 0 {
		return Dimensions{}, false
	}
	// This is the context the server was actually started with, which may be
	// far below what the weights support. It is the binding constraint, so it
	// wins over anything the model card would say.
	return Dimensions{ContextWindow: window, Source: SourceLlamaCPP}, true
}

// mlxHealth is the part of the MLX server's /health this probe reads.
type mlxHealth struct {
	LoadedModel string `json:"loaded_model"`
	// EffectiveContextLimit is the binding window: loaded_context_size unless
	// the operator capped the server below it, in which case it is the cap.
	EffectiveContextLimit int `json:"effective_context_limit"`
	LoadedContextSize     int `json:"loaded_context_size"`
}

// probeMLX reads the window off the MLX server's /health.
//
// The model check is what keeps this honest. /health describes whichever model
// is loaded right now, and this server loads on demand — so a window read while
// a different model is resident was never measured for the one being asked
// about. When they disagree the declaration is the better answer, because a
// borrowed window is worse than an admitted guess: it is wrong and it looks
// discovered.
//
// Deliberately not cached, unlike the model listing. /health describes the
// model resident at the moment it is asked, and this server swaps models on
// demand — a cached answer would go stale exactly when it matters. The request
// is a localhost GET against a server the harness is already talking to.
func (a *Adapter) fetchMLXHealth(ctx context.Context) (mlxHealth, bool) {
	base, ok := a.nativeRoot()
	if !ok {
		return mlxHealth{}, false
	}
	body, err := a.getBoundedAbsolute(ctx, base+"/health")
	if err != nil {
		return mlxHealth{}, false
	}
	var health mlxHealth
	if json.Unmarshal(body, &health) != nil {
		return mlxHealth{}, false
	}
	return health, true
}

func mlxDimensionsFromHealth(health mlxHealth, model string) (Dimensions, bool) {
	if health.LoadedModel == "" || health.LoadedModel != model {
		return Dimensions{}, false
	}
	window := health.EffectiveContextLimit
	if window <= 0 {
		window = health.LoadedContextSize
	}
	if window <= 0 {
		return Dimensions{}, false
	}
	return Dimensions{ContextWindow: window, Source: SourceMLX}, true
}

func (a *Adapter) probeMLX(ctx context.Context, model string) (Dimensions, bool) {
	health, ok := a.fetchMLXHealth(ctx)
	if !ok {
		return Dimensions{}, false
	}
	return mlxDimensionsFromHealth(health, model)
}

// nativeRoot strips the OpenAI-compatible suffix to reach a server's own API.
func (a *Adapter) nativeRoot() (string, bool) {
	base := strings.TrimRight(a.cfg.BaseURL, "/")
	trimmed := strings.TrimSuffix(base, "/v1")
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func (a *Adapter) getBoundedAbsolute(ctx context.Context, url string) ([]byte, error) {
	body, _, err := a.getBoundedAbsoluteWithHeaders(ctx, url)
	return body, err
}

func (a *Adapter) getBoundedAbsoluteWithHeaders(ctx context.Context, url string) ([]byte, http.Header, error) {
	resp, err := a.Client().Probe(ctx, "GET", url, nil)
	if err != nil {
		noteProbeFailure(ctx, err)
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBytes))
	noteProbeFailure(ctx, err)
	return body, resp.Header, err
}

func (a *Adapter) postBoundedAbsolute(ctx context.Context, url string, payload []byte) ([]byte, error) {
	resp, err := a.Client().Probe(ctx, "POST", url, payload)
	if err != nil {
		noteProbeFailure(ctx, err)
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBytes))
	noteProbeFailure(ctx, err)
	return body, err
}

// ProbeRuntimeContext queries the local server for model's active runtime
// context window, bypassing the discovery TTL cache so a server restarted with
// a different context size refreshes the session ceiling immediately.
//
// When TrustDeclaredContext is set, the operator's declared ContextWindow is
// returned as an explicit override. When AssumeModelServed is set or the server
// exposes no runtime context metadata, it degrades silently to (0, false).
func (a *Adapter) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if a == nil || strings.TrimSpace(model) == "" {
		return 0, false
	}
	if a.cfg.TrustDeclaredContext {
		if a.cfg.ContextWindow > 0 {
			return a.cfg.ContextWindow, true
		}
		return 0, false
	}
	if a.cfg.AssumeModelServed {
		return 0, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0, false
	}
	timeout := min(a.cfg.DiscoveryTimeout, 2*time.Second)
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// Clear cached runtime/listing timestamps so a server restarted with a new
	// context size within DiscoveryTTL is re-probed rather than serving stale
	// dimensions. Stale-while-error fallback (a.served) is left intact.
	a.dimMu.Lock()
	a.runtimeAt = time.Time{}
	a.dimMu.Unlock()
	a.mu.Lock()
	a.fetched = time.Time{}
	a.mu.Unlock()

	d := a.probeDimensions(ctx, model)
	if !d.Discovered() || d.ContextWindow <= 0 {
		return 0, false
	}
	a.dimMu.Lock()
	a.rememberDimensionsLocked(model, d)
	a.dimMu.Unlock()
	return d.ContextWindow, true
}

type dimFlight struct {
	done chan struct{}
	dims Dimensions
}

// dimensionsFor returns the discovered dimensions, probing at most once per
// TTL. The TTL is shared with model discovery because both answer the same
// question — what is this server serving right now — and a model pulled or
// restarted changes both together.
func (a *Adapter) dimensionsFor(ctx context.Context, model string) Dimensions {
	// A fresh cached answer costs no I/O, so it is served whatever the
	// caller's context: a cancelled turn still needs the right answer for
	// what it records on the way out. Only a probe is refused to it.
	a.dimMu.Lock()
	if entry, ok := a.dims[model]; ok && a.now().Sub(entry.at) < entry.ttl(a.cfg.DiscoveryTTL) {
		a.dimMu.Unlock()
		return entry.dims
	}
	if ctx.Err() != nil {
		a.dimMu.Unlock()
		return a.unprobedDimensions()
	}
	// Holding the lock across the probe would serialise every caller behind one
	// network round trip, but releasing it unguarded lets a cold fan-out issue
	// one probe per caller: 64 sub-agents calling Capability produced 64
	// identical /api/show posts, and twice that against a server shaped like
	// MLX, where the probe chain runs to the end before falling back. This is
	// not a startup-only cost — every DiscoveryTTL expiry makes every caller
	// miss at once. A detached single-flight per model coalesces all callers
	// onto one probe while allowing a cancelled caller to return immediately
	// without aborting sibling waiters.
	f := a.dimFlights[model]
	if f == nil {
		f = &dimFlight{done: make(chan struct{})}
		if a.dimFlights == nil {
			a.dimFlights = map[string]*dimFlight{}
		}
		a.dimFlights[model] = f
		go a.runDimFlight(context.WithoutCancel(ctx), model, f)
	}
	a.dimMu.Unlock()

	select {
	case <-f.done:
		return f.dims
	case <-ctx.Done():
		return a.unprobedDimensions()
	}
}

func (a *Adapter) runDimFlight(detachedCtx context.Context, model string, f *dimFlight) {
	defer func() {
		a.dimMu.Lock()
		if a.dimFlights[model] == f {
			delete(a.dimFlights, model)
		}
		a.dimMu.Unlock()
		close(f.done)
	}()

	ctx, cancel := context.WithTimeout(detachedCtx, a.cfg.DiscoveryTimeout)
	defer cancel()

	d := a.probeDimensions(ctx, model)
	f.dims = d

	a.dimMu.Lock()
	if a.dimFlights[model] == f {
		delete(a.dimFlights, model)
	}
	a.rememberDimensionsLocked(model, d)
	a.dimMu.Unlock()
}

// rememberDimensionsLocked caches one probe result and keeps the cache bounded.
// Expired entries go first because they are already worthless; only if that is
// not enough does the oldest live entry go, which costs at most one re-probe on
// the next call for it.
func (a *Adapter) rememberDimensionsLocked(model string, d Dimensions) {
	if a.dims == nil {
		a.dims = map[string]dimEntry{}
	}
	if _, replacing := a.dims[model]; !replacing {
		now := a.now()
		if len(a.dims) >= maxDimEntries {
			for key, entry := range a.dims {
				if now.Sub(entry.at) >= a.cfg.DiscoveryTTL {
					delete(a.dims, key)
				}
			}
		}
		for len(a.dims) >= maxDimEntries {
			oldestKey, oldest := "", time.Time{}
			for key, entry := range a.dims {
				if oldestKey == "" || entry.at.Before(oldest) {
					oldestKey, oldest = key, entry.at
				}
			}
			delete(a.dims, oldestKey)
		}
	}
	failures := 0
	if d.ProbeFailed {
		failures = a.dims[model].failures + 1
	}
	a.dims[model] = dimEntry{dims: d, at: a.now(), failures: failures}
}

type dimEntry struct {
	dims Dimensions
	at   time.Time
	// failures counts the consecutive probe runs of this model that got no
	// answer; a run that did answer resets it.
	failures int
}

// ttl is how long the entry may be served: the discovery TTL, or the shorter
// unprobedRetry for a result the server never answered.
func (e dimEntry) ttl(discovery time.Duration) time.Duration {
	if !e.dims.ProbeFailed {
		return discovery
	}
	// Doubling for each consecutive failure, so a server that stays down is
	// asked less and less often, up to the discovery TTL. The shift is capped
	// well before it could overflow.
	return min(discovery, unprobedRetry<<min(max(e.failures-1, 0), 20))
}
