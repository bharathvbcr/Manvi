package local

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// ollamaServer mimics the endpoints Ollama actually exposes, including the
// architecture-prefixed context_length key and the capability list.
func ollamaServer(t *testing.T, model string, contextLength int, caps []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model, "object": "model"}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3_5.context_length": contextLength},
				"capabilities": caps,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestContextWindowIsDiscoveredFromOllama(t *testing.T) {
	const model = "qwen3.8:27b-mlx"
	// A cold Ollama server whose /api/show only reports model_info (the GGUF
	// training maximum) must NOT treat 262144 as a verified runtime window.
	srv := ollamaServer(t, model, 262144, []string{"completion", "vision", "tools", "thinking"})

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)

	dims := a.Dimensions(context.Background(), model)
	if dims.ContextWindow != 32768 {
		t.Fatalf("ContextWindow = %d, want declared 32768 when neither /api/ps nor parameters specifies a runtime window",
			dims.ContextWindow)
	}
	if dims.TrainingContextWindow != 262144 {
		t.Fatalf("TrainingContextWindow = %d, want 262144 from model_info", dims.TrainingContextWindow)
	}
	if !dims.IsOllama {
		t.Fatal("IsOllama = false, want true")
	}
	if dims.Discovered() {
		t.Fatalf("Source = %q; raw model_info must not be reported as a discovered runtime window", dims.Source)
	}
	if !strings.Contains(dims.Describe(), "ollama") {
		t.Errorf("Describe() hides the provenance: %q", dims.Describe())
	}

	cap, ok := a.Capability(model)
	if !ok {
		t.Fatal("the model was not served")
	}
	if cap.ContextWindow != 32768 {
		t.Fatalf("capability window = %d, want 32768", cap.ContextWindow)
	}
	if !dims.SupportsVision {
		t.Error("the server declared vision and the dimensions do not")
	}
	if cap.SupportsImages {
		t.Error("cap.SupportsImages = true; openaicompat does not encode images, so the capability stays false")
	}

	// When /api/show parameters declares num_ctx, that runtime window IS discovered.
	paramSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model, "object": "model"}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3_5.context_length": 262144},
				"parameters":   "temperature 0.7\nnum_ctx 65536\n",
				"capabilities": []string{"completion", "vision", "tools", "thinking"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(paramSrv.Close)

	aParam := New(Config{BaseURL: paramSrv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	pDims := aParam.Dimensions(context.Background(), model)
	if pDims.ContextWindow != 65536 || pDims.Source != SourceOllamaParameters || !pDims.Discovered() {
		t.Fatalf("dims = %+v, want 65536 from %q", pDims, SourceOllamaParameters)
	}
	if pDims.TrainingContextWindow != 262144 || !pDims.IsOllama {
		t.Fatalf("dims = %+v, want TrainingContextWindow=262144 and IsOllama=true", pDims)
	}
}

func TestOllamaDiscoveryUsesPSBeforeReloading(t *testing.T) {
	const model = "qwen3.8:27b"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model, "object": "model"}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3_5.context_length": 262144},
				"parameters":   "num_ctx 65536",
				"capabilities": []string{"completion", "tools"},
			})
		case "/api/ps":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": model, "model": model, "context_length": 8192},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)
	if dims.ContextWindow != 8192 {
		t.Fatalf("ContextWindow = %d, want warm /api/ps 8192 to avoid model reload", dims.ContextWindow)
	}
	if dims.Source != SourceOllamaPS || !dims.Discovered() {
		t.Fatalf("Source = %q, want %q", dims.Source, SourceOllamaPS)
	}
	if dims.TrainingContextWindow != 262144 || !dims.IsOllama {
		t.Fatalf("dims = %+v, want TrainingContextWindow=262144 and IsOllama=true", dims)
	}
	cap, ok := a.Capability(model)
	if !ok {
		t.Fatal("model not served")
	}
	if cap.ContextWindow != 8192 {
		t.Fatalf("cap.ContextWindow = %d, want 8192", cap.ContextWindow)
	}
	if cap.MaxOutputTokens != 4096 {
		t.Fatalf("cap.MaxOutputTokens = %d, want 4096 (clamped to window/2)", cap.MaxOutputTokens)
	}
}

func TestDeclaredWindowIsUsedWhenTheServerPublishesNone(t *testing.T) {
	// The MLX server: /v1/models and /health, nothing else. The declaration is
	// genuinely the only source, and that must be said rather than implied.
	const model = "mlx-community/Qwen3.8-27B-4bit"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 40000, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)

	if dims.ContextWindow != 40000 {
		t.Fatalf("ContextWindow = %d, want the declared 40000", dims.ContextWindow)
	}
	if dims.Discovered() {
		t.Fatal("a declared window was reported as discovered")
	}
	if !strings.Contains(dims.Describe(), "declared") {
		t.Errorf("Describe() = %q; an operator must be able to tell a read value from a typed one",
			dims.Describe())
	}
}

func TestVLLMWindowComesFromTheListingWithoutASecondRequest(t *testing.T) {
	const model = "Qwen/Qwen3-27B"
	var listCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			listCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model, "max_model_len": 131072}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)

	if dims.ContextWindow != 131072 || dims.Source != SourceVLLM {
		t.Fatalf("dims = %+v, want 131072 from vLLM", dims)
	}
	if listCalls != 1 {
		t.Fatalf("the listing was fetched %d times; the window rides on the request already made", listCalls)
	}
}

func TestLlamaCPPServedWindowBeatsTheModelCard(t *testing.T) {
	// A 262k-capable model served with -c 8192 has an 8192-token window. The
	// served value is the binding constraint and must win.
	const model = "qwen3"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/props":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"default_generation_settings": map[string]any{"n_ctx": 8192},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 262144, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)

	if dims.ContextWindow != 8192 {
		t.Fatalf("ContextWindow = %d, want the 8192 the server was started with", dims.ContextWindow)
	}
	if dims.Source != SourceLlamaCPP {
		t.Fatalf("Source = %q", dims.Source)
	}
}

func TestDiscoveryNeverWidensWhatTheOperatorTurnedOff(t *testing.T) {
	const model = "qwen3.8:27b-mlx"
	srv := ollamaServer(t, model, 262144, []string{"tools", "thinking", "vision"})

	// The operator declared no tool support. Discovery finding that the server
	// has tools must not re-enable them: turning something off is a decision,
	// not an absence of information.
	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: false}, noCredential)
	cap, ok := a.Capability(model)
	if !ok {
		t.Fatal("model not served")
	}
	if cap.SupportsTools {
		t.Fatal("discovery overruled an operator who deliberately disabled tools")
	}
	// reasoning_effort is a separate wire question from "the model thinks", so
	// discovering thinking must not start sending the field.
	if cap.SupportsReasoning {
		t.Fatal("discovering a thinking model turned on reasoning_effort, which is a different claim")
	}
}

func TestTrustDeclaredContextSkipsTheProbeEntirely(t *testing.T) {
	const model = "m"
	var showCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			showCalls++
		}
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 12345,
		SupportsTools: true, TrustDeclaredContext: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)

	if dims.ContextWindow != 12345 || dims.Discovered() {
		t.Fatalf("dims = %+v, want the declared value", dims)
	}
	if showCalls != 0 {
		t.Fatalf("the server was probed %d times despite the operator opting out", showCalls)
	}
}

func TestAnUnreachableProbeFallsBackRatherThanFailing(t *testing.T) {
	const model = "m"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
			return
		}
		// Everything else hangs up mid-response, which is worse than a 404.
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 9999, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)
	if dims.ContextWindow != 9999 {
		t.Fatalf("a broken probe did not fall back to the declaration: %+v", dims)
	}
}

func TestGarbageProbeResponsesAreIgnored(t *testing.T) {
	const model = "m"
	for _, body := range []string{
		`not json at all`,
		`{"model_info":{"x.context_length":"not a number"}}`,
		`{"model_info":{"x.context_length":0}}`,
		`{"model_info":null,"capabilities":null}`,
		`{"default_generation_settings":{"n_ctx":-5}}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 4321, SupportsTools: true}, noCredential)
		dims := a.Dimensions(context.Background(), model)
		if dims.ContextWindow != 4321 {
			t.Errorf("body %q produced window %d; garbage must not become a budget", body, dims.ContextWindow)
		}
		srv.Close()
	}
}

// TestAnImplausibleDiscoveredWindowIsNotBelieved. capability.go argues at
// length for a modest *declared* default because over-declaring a window
// produces a request the server truncates deep into a turn — and then this file
// accepted any positive *discovered* number without bound. A ten-billion-token
// budget is one the harness never compacts against, so every request overflows
// the real server mid-turn: exactly the failure the declared default avoids.
func TestAnImplausibleDiscoveredWindowIsNotBelieved(t *testing.T) {
	const model = "m"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{"x.context_length": 262144},
				"parameters": "num_ctx 10000000000",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)
	if dims.ContextWindow != 32768 {
		t.Fatalf("ContextWindow = %d; a ten-billion-token claim must fall back to the declaration",
			dims.ContextWindow)
	}
	if dims.Discovered() {
		t.Fatalf("Source = %q; a rejected number must not be reported as discovered", dims.Source)
	}
	// Silently clamping to a number nobody chose would leave an operator unable
	// to tell a believed window from a rejected one.
	desc := dims.Describe()
	if !strings.Contains(desc, "10000000000") {
		t.Fatalf("Describe() = %q; it must name what the server claimed", desc)
	}
}

// TestAPlausibleLargeWindowIsStillBelieved guards the ceiling from being set so
// low that it rejects a real model. Qwen3's 262144 is an ordinary local window.
func TestAPlausibleLargeWindowIsStillBelieved(t *testing.T) {
	const model = "m"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{"qwen3_5.context_length": 262144},
				"parameters": "num_ctx 262144",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	if got := a.Dimensions(context.Background(), model).ContextWindow; got != 262144 {
		t.Fatalf("ContextWindow = %d, want the discovered 262144", got)
	}
}

// TestTheTextContextLengthKeyWinsOverAComponentKey. A vision-language model
// carries a second ".context_length" under its vision sub-namespace, and the
// old suffix match broke on whichever key Go's map iteration reached first: the
// same server gave the same model a 262144-token budget in one process and a
// 1024-token one in the next, both reported as authoritative.
func TestTheTextContextLengthKeyWinsOverAComponentKey(t *testing.T) {
	const model = "qwen3vl"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{
					"general.architecture":          "qwen3vl",
					"qwen3vl.context_length":        262144,
					"qwen3vl.vision.context_length": 1024,
				},
				"capabilities": []string{"completion", "vision"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Fresh adapters, because the cache would hide a per-process choice behind
	// one lucky first answer.
	for i := 0; i < 40; i++ {
		a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
		if got := a.Dimensions(context.Background(), model).TrainingContextWindow; got != 262144 {
			t.Fatalf("run %d: TrainingContextWindow = %d, want the text window 262144 rather than the vision sub-key",
				i, got)
		}
	}
}

// TestTheContextLengthKeyIsChosenDeterministicallyWithoutAnArchitecture. Not
// every server publishes general.architecture, so the tie-break must still be
// deterministic — and must still prefer the top-level key over a component one.
func TestTheContextLengthKeyIsChosenDeterministicallyWithoutAnArchitecture(t *testing.T) {
	const model = "m"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{
					"llava.context_length":        131072,
					"llava.vision.context_length": 1024,
					"llava.audio.context_length":  512,
					"clip.vision.context_length":  768,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	for i := 0; i < 40; i++ {
		a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
		if got := a.Dimensions(context.Background(), model).TrainingContextWindow; got != 131072 {
			t.Fatalf("run %d: TrainingContextWindow = %d, want the top-level 131072", i, got)
		}
	}
}

// mlxHealthBody is the shape the MLX server actually returns, captured from
// mlx_vlm.server serving mlx-community/Qwen3.8-27B-4bit.
func mlxHealthBody(model string, loaded, effective int, configured any) map[string]any {
	return map[string]any{
		"status":                      "healthy",
		"loaded_model":                model,
		"loaded_adapter":              nil,
		"loaded_context_size":         loaded,
		"configured_context_limit":    configured,
		"effective_context_limit":     effective,
		"loaded_tool_parser":          "qwen3_coder",
		"continuous_batching_enabled": true,
		"apc_enabled":                 true,
	}
}

func mlxServer(t *testing.T, model string, loaded, effective int, configured any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/health":
			_ = json.NewEncoder(w).Encode(mlxHealthBody(model, loaded, effective, configured))
		default:
			// Everything the other probes ask for. The MLX server answers none
			// of it, which is the whole reason this probe had to exist.
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestMLXWindowIsDiscoveredFromHealth covers the server the package doc said
// could not be asked.
//
// The doc claimed the MLX server exposes "only /v1/models and /health", and
// concluded that the declaration was therefore the only source. The first half
// is right and the second does not follow: /health publishes the window. Left
// undiscovered, a 262k model ran against the 32k default — the harness
// compacting history it had eight times the room for.
func TestMLXWindowIsDiscoveredFromHealth(t *testing.T) {
	const model = "mlx-community/Qwen3.8-27B-4bit"
	srv := mlxServer(t, model, 262144, 262144, nil)

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)

	if dims.ContextWindow != 262144 {
		t.Fatalf("ContextWindow = %d, want the 262144 the server reports", dims.ContextWindow)
	}
	if dims.Source != SourceMLX {
		t.Fatalf("Source = %q, want %q", dims.Source, SourceMLX)
	}
}

// TestMLXConfiguredLimitBeatsTheLoadedSize is the same rule llama.cpp gets: an
// operator who capped the server below the weights meant it, and that cap is
// the binding constraint.
func TestMLXConfiguredLimitBeatsTheLoadedSize(t *testing.T) {
	const model = "m"
	srv := mlxServer(t, model, 262144, 16384, 16384)

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768}, noCredential)
	dims := a.Dimensions(context.Background(), model)

	if dims.ContextWindow != 16384 {
		t.Fatalf("ContextWindow = %d, want the 16384 the server was capped to", dims.ContextWindow)
	}
}

// TestMLXHealthForAnotherModelIsNotBorrowed guards the one way this probe could
// lie. /health describes whichever model is loaded now; a request for a
// different one must fall back to the declaration rather than inherit a window
// that was never measured for it.
func TestMLXHealthForAnotherModelIsNotBorrowed(t *testing.T) {
	srv := mlxServer(t, "some-other-model", 262144, 262144, nil)

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768}, noCredential)
	dims := a.Dimensions(context.Background(), "the-one-i-asked-for")

	if dims.ContextWindow != 32768 {
		t.Fatalf("ContextWindow = %d, want the declared 32768", dims.ContextWindow)
	}
	if dims.Source != SourceDeclared {
		t.Fatalf("Source = %q, want the declaration", dims.Source)
	}
}

// A server that hangs on its native endpoints has not said it publishes no
// window; the operator must not be told it has.
func TestAHungProbeIsNotReportedAsPublishingNoWindow(t *testing.T) {
	const model = "qwen3.5:4b"
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer close(release)

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 40000, DiscoveryTimeout: 300 * time.Millisecond, DiscoveryTTL: time.Hour}, noCredential)
	dims := a.Dimensions(context.Background(), model)
	if dims.ContextWindow != 40000 || dims.Discovered() {
		t.Fatalf("a hung probe did not fall back to the declaration: %+v", dims)
	}
	if strings.Contains(dims.Describe(), "publishes no window") {
		t.Fatalf("Describe() = %q: a server that never answered was reported as publishing no window", dims.Describe())
	}
}

func TestDirectDimensionsReusesCachedRuntimeAndLlamaProps(t *testing.T) {
	var propsCalls, showCalls, healthCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "m1"}, {"id": "m2"}},
			})
		case "/props":
			propsCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"default_generation_settings": map[string]any{"n_ctx": 16384},
			})
		case "/api/show":
			showCalls++
			w.WriteHeader(http.StatusNotFound)
		case "/health":
			healthCalls++
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, DiscoveryTTL: time.Hour}, noCredential)
	if _, err := a.Survey(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if propsCalls != 1 {
		t.Fatalf("propsCalls after Survey = %d, want 1", propsCalls)
	}

	d1 := a.Dimensions(context.Background(), "m1")
	d2 := a.Dimensions(context.Background(), "m2")
	if d1.ContextWindow != 16384 || d1.Source != SourceLlamaCPP {
		t.Fatalf("d1 = %+v, want 16384 from llama.cpp", d1)
	}
	if d2.ContextWindow != 16384 || d2.Source != SourceLlamaCPP {
		t.Fatalf("d2 = %+v, want 16384 from llama.cpp", d2)
	}
	if propsCalls != 1 || showCalls != 0 || healthCalls != 0 {
		t.Fatalf("unexpected extra probes: props=%d show=%d health=%d", propsCalls, showCalls, healthCalls)
	}
}

func TestMLXHealthRemainsUncachedAcrossDimensionsCalls(t *testing.T) {
	loaded := "model-a"
	window := 65536
	var showCalls, propsCalls, healthCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "model-a"}, {"id": "model-b"}},
			})
		case "/health":
			healthCalls++
			_ = json.NewEncoder(w).Encode(mlxHealthBody(loaded, window, window, nil))
		case "/api/show":
			showCalls++
			w.WriteHeader(http.StatusNotFound)
		case "/props":
			propsCalls++
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, DiscoveryTTL: time.Hour}, noCredential)
	dA := a.Dimensions(context.Background(), "model-a")
	if dA.ContextWindow != 65536 || dA.Source != SourceMLX {
		t.Fatalf("dA = %+v, want 65536 from MLX", dA)
	}
	if healthCalls != 1 {
		t.Fatalf("healthCalls = %d, want 1", healthCalls)
	}

	// Simulate an on-demand model swap on the MLX server.
	loaded = "model-b"
	window = 131072
	dB := a.Dimensions(context.Background(), "model-b")
	if dB.ContextWindow != 131072 || dB.Source != SourceMLX {
		t.Fatalf("dB = %+v, want 131072 from MLX after model swap", dB)
	}
	if healthCalls != 2 {
		t.Fatalf("healthCalls = %d, want 2 (fresh /health read on swap)", healthCalls)
	}
	if showCalls != 1 || propsCalls != 1 {
		t.Fatalf("expected runtime cache to skip /api/show and /props on second call: show=%d props=%d", showCalls, propsCalls)
	}
}

func TestCachedRuntimeExpiresAfterDiscoveryTTL(t *testing.T) {
	isOllama := false
	var propsCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "m1"}, {"id": "m2"}},
			})
		case "/props":
			propsCalls++
			if !isOllama {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"default_generation_settings": map[string]any{"n_ctx": 8192},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/api/show":
			if isOllama {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model_info": map[string]any{"qwen3_5.context_length": 262144},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Now()
	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, DiscoveryTTL: time.Minute}, noCredential)
	a.now = func() time.Time { return now }

	if _, err := a.Survey(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	d1 := a.Dimensions(context.Background(), "m1")
	if d1.ContextWindow != 8192 || d1.Source != SourceLlamaCPP {
		t.Fatalf("d1 = %+v, want 8192 from llama.cpp", d1)
	}
	if propsCalls != 1 {
		t.Fatalf("propsCalls = %d, want 1", propsCalls)
	}

	// Switch the server behind the port and expire DiscoveryTTL.
	isOllama = true
	now = now.Add(time.Minute + time.Second)

	d2 := a.Dimensions(context.Background(), "m2")
	if !d2.IsOllama || d2.TrainingContextWindow != 262144 || d2.ContextWindow != 32768 || d2.Source != SourceDeclared {
		t.Fatalf("d2 = %+v, want Ollama (training 262144, declared 32768 runtime) after DiscoveryTTL expiry", d2)
	}
}

func TestEmptyOllamaCapabilitiesPreserveToolsAndContextWindow(t *testing.T) {
	const model = "custom-chat:latest"
	cases := []struct {
		name string
		caps []string
	}{
		{name: "nil", caps: nil},
		{name: "empty", caps: []string{}},
		{name: "blank-only", caps: []string{"", "   ", "\t"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := ollamaServer(t, model, 262144, tc.caps)

			a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
			dims := a.Dimensions(context.Background(), model)
			if !dims.IsOllama || dims.TrainingContextWindow != 262144 || dims.ContextWindow != 32768 || dims.Source != SourceDeclared {
				t.Fatalf("dims = %+v, want Ollama with training window 262144 and declared runtime window 32768", dims)
			}
			if dims.CapabilitiesKnown {
				t.Fatalf("CapabilitiesKnown = true for %s capabilities; unknown metadata must not be treated as known", tc.name)
			}
			if dims.Embedding() {
				t.Fatalf("Embedding() = true for %s capabilities; unknown metadata must not classify a chat model as embedding", tc.name)
			}

			cap, ok := a.Capability(model)
			if !ok {
				t.Fatal("the model was not served")
			}
			if !cap.SupportsTools {
				t.Fatal("SupportsTools = false; omitting Ollama capabilities must preserve the operator's tool setting")
			}
			err := cap.Validate(llm.Request{
				Model:    model,
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
				Tools:    []llm.ToolSchema{{Name: "read_file"}},
			})
			if err != nil {
				t.Fatalf("Validate rejected tool request despite operator SupportsTools=true: %v", err)
			}

			disabled := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: false}, noCredential)
			capDisabled, ok := disabled.Capability(model)
			if !ok {
				t.Fatal("the model was not served")
			}
			if capDisabled.SupportsTools {
				t.Fatal("SupportsTools = true; operator SupportsTools=false must stay disabled")
			}
		})
	}
}

func TestOllamaVisionModelRejectsImagesDuringValidation(t *testing.T) {
	const model = "qwen3-vl:8b"
	var chatCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model, "object": "model"}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3vl.context_length": 131072},
				"capabilities": []string{"completion", "vision", "tools"},
			})
		case "/v1/chat/completions":
			chatCalls++
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)
	if !dims.SupportsVision {
		t.Fatal("dims.SupportsVision = false, want true so metadata reporting keeps Ollama vision info")
	}

	cap, ok := a.Capability(model)
	if !ok {
		t.Fatal("the model was not served")
	}
	if cap.SupportsImages {
		t.Fatal("cap.SupportsImages = true, want false because openaicompat does not encode images")
	}

	_, err := a.Stream(context.Background(), llm.Request{
		Model: model,
		Messages: []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "describe this"},
				llm.ImageBlock{MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}},
			},
		}},
	})
	if err == nil {
		t.Fatal("Stream accepted an image block; expected early rejection during capability validation")
	}
	if !strings.Contains(err.Error(), "does not accept images") {
		t.Fatalf("Stream error = %q, want capability validation error containing %q", err.Error(), "does not accept images")
	}
	if chatCalls != 0 {
		t.Fatalf("/v1/chat/completions was called %d times; image request must be rejected before wire encoding", chatCalls)
	}
}

func TestOllamaOmittedCapabilitiesKeyPreservesDiscoveredWindow(t *testing.T) {
	const model = "legacy-gguf:latest"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model, "object": "model"}},
			})
		case "/api/show":
			// Deliberately omit the "capabilities" JSON key altogether, matching
			// older Ollama releases and custom GGUF imports.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{"llama.context_length": 131072},
				"parameters": "num_ctx 65536\n",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
	dims := a.Dimensions(context.Background(), model)
	if dims.CapabilitiesKnown {
		t.Fatal("CapabilitiesKnown = true, want false when /api/show omits capabilities")
	}
	if dims.Embedding() {
		t.Fatal("Embedding() = true, want false when /api/show omits capabilities")
	}
	if dims.ContextWindow != 65536 || dims.Source != SourceOllamaParameters || !dims.Discovered() {
		t.Fatalf("dims = %+v, want discovered 65536 from %q", dims, SourceOllamaParameters)
	}
	if dims.TrainingContextWindow != 131072 || !dims.IsOllama {
		t.Fatalf("dims = %+v, want TrainingContextWindow=131072 and IsOllama=true", dims)
	}

	cap, ok := a.Capability(model)
	if !ok {
		t.Fatal("the model was not served")
	}
	if !cap.SupportsTools {
		t.Fatal("cap.SupportsTools = false, want true from Config.SupportsTools")
	}
}

func TestOllamaCapabilityToolMerging(t *testing.T) {
	const model = "test-model:latest"

	t.Run("completion-only preserves tools when text tool fallback is enabled", func(t *testing.T) {
		srv := ollamaServer(t, model, 131072, []string{"completion"})

		a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
		dims := a.Dimensions(context.Background(), model)
		if !dims.CapabilitiesKnown || !dims.SupportsCompletion || dims.SupportsTools || dims.Embedding() {
			t.Fatalf("dims = %+v, want CapabilitiesKnown=true, SupportsCompletion=true, SupportsTools=false, Embedding=false", dims)
		}
		cap, ok := a.Capability(model)
		if !ok {
			t.Fatal("the model was not served")
		}
		if !cap.SupportsTools {
			t.Fatal("cap.SupportsTools = false, want true when TextToolFallback is active for a non-embedding model")
		}

		// Operator-disabled tools must remain false.
		disabled := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: false}, noCredential)
		capDisabled, ok := disabled.Capability(model)
		if !ok {
			t.Fatal("the model was not served")
		}
		if capDisabled.SupportsTools {
			t.Fatal("cap.SupportsTools = true, want false when Config.SupportsTools is false")
		}

		// When TextToolFallback is disabled, missing "tools" clears cap.SupportsTools.
		noFallback := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
		noFallback.textToolFallback = false
		capNoFallback, ok := noFallback.Capability(model)
		if !ok {
			t.Fatal("the model was not served")
		}
		if capNoFallback.SupportsTools {
			t.Fatal("cap.SupportsTools = true, want false when TextToolFallback is disabled and Ollama omits tools")
		}
	})

	t.Run("confirmed embedding model clears tools", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps []string
		}{
			{name: "embedding-only", caps: []string{"embedding"}},
			{name: "embedding-with-tools", caps: []string{"embedding", "tools"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := ollamaServer(t, model, 8192, tc.caps)
				a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
				dims := a.Dimensions(context.Background(), model)
				if !dims.CapabilitiesKnown || !dims.Embedding() {
					t.Fatalf("dims = %+v, want CapabilitiesKnown=true and Embedding()=true", dims)
				}
				cap, ok := a.Capability(model)
				if !ok {
					t.Fatal("the model was not served")
				}
				if cap.SupportsTools {
					t.Fatal("cap.SupportsTools = true, want false for a confirmed embedding model")
				}
			})
		}
	})

	t.Run("non-empty unrecognized capabilities mark capabilities known and clear tools", func(t *testing.T) {
		srv := ollamaServer(t, model, 8192, []string{"custom_experimental"})
		a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, SupportsTools: true}, noCredential)
		dims := a.Dimensions(context.Background(), model)
		if !dims.CapabilitiesKnown {
			t.Fatal("CapabilitiesKnown = false, want true for non-empty capability list")
		}
		if dims.SupportsCompletion || dims.SupportsTools {
			t.Fatalf("dims = %+v, want SupportsCompletion=false and SupportsTools=false", dims)
		}
		if !dims.Embedding() {
			t.Fatal("Embedding() = false, want true when CapabilitiesKnown=true and SupportsCompletion=false")
		}
		cap, ok := a.Capability(model)
		if !ok {
			t.Fatal("the model was not served")
		}
		if cap.SupportsTools {
			t.Fatal("cap.SupportsTools = true, want false when model does not advertise completion")
		}
	})
}
