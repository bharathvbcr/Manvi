package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// listingServer answers only the OpenAI-compatible model listing, which is what
// the MLX server does and therefore the floor every scan must handle.
func listingServer(t *testing.T, models ...string) *httptest.Server {
	t.Helper()
	entries := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entries = append(entries, map[string]any{"id": m, "object": "model"})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ollamaFleet answers the three endpoints Ollama actually serves, for a set of
// models each with its own capability list.
func ollamaFleet(t *testing.T, version string, caps map[string][]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			entries := make([]map[string]any, 0, len(caps))
			for id := range caps {
				entries = append(entries, map[string]any{"id": id, "object": "model"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
		case "/api/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": version})
		case "/api/show":
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			list, ok := caps[req.Model]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3_5.context_length": 262144},
				"capabilities": list,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func endpointsOf(urls ...string) []Endpoint {
	out := make([]Endpoint, 0, len(urls))
	for _, u := range urls {
		out = append(out, Endpoint{BaseURL: u + "/v1"})
	}
	return out
}

// TestAnEmbeddingModelIsNotOfferedAsSomethingToRun is the case that motivated
// reading capabilities at all. An embedding model answers /v1/models beside
// every chat model, and a listing that presents it as a candidate sends an
// operator to debug a configuration that was never the problem.
func TestAnEmbeddingModelIsNotOfferedAsSomethingToRun(t *testing.T) {
	srv := ollamaFleet(t, "0.32.13", map[string][]string{
		"qwen3.8:27b-mlx":         {"completion", "tools", "thinking"},
		"nomic-embed-text:latest": {"embedding"},
	})

	servers := Scan(context.Background(), ScanOptions{
		Endpoints: endpointsOf(srv.URL), Capabilities: true, Timeout: 10 * time.Second,
	})
	if len(servers) != 1 {
		t.Fatalf("found %d servers, want 1", len(servers))
	}
	usable := servers[0].Usable()
	if len(usable) != 1 || usable[0].ID != "qwen3.8:27b-mlx" {
		t.Fatalf("usable = %v, want only the chat model", usable)
	}

	model, why := SoleUsableModel(servers[0])
	if model != "qwen3.8:27b-mlx" {
		t.Fatalf("SoleUsableModel = %q (%s), want the one model that can run a turn", model, why)
	}
	for _, m := range servers[0].Models {
		if m.ID != "nomic-embed-text:latest" {
			continue
		}
		if !m.Embedding() {
			t.Error("the embedding model was not recognised as one")
		}
		if !strings.Contains(m.Why(), "embedding") {
			t.Errorf("Why() = %q; a rejected model must say why", m.Why())
		}
	}
}

// TestACompletionOnlyModelIsUsableWithTextFallback verifies that a chat model
// reporting ["completion"] without native "tools" remains usable via text-tool
// fallback, while non-completion models stay rejected with their reason.
func TestACompletionOnlyModelIsUsableWithTextFallback(t *testing.T) {
	srv := ollamaFleet(t, "0.32.13", map[string][]string{
		"textonly:7b": {"completion"},
		"rerank:1b":   {"rerank"},
	})
	servers := Scan(context.Background(), ScanOptions{
		Endpoints: endpointsOf(srv.URL), Capabilities: true, Timeout: 10 * time.Second,
	})
	if len(servers) != 1 {
		t.Fatalf("found %d servers, want 1", len(servers))
	}
	usable := servers[0].Usable()
	if len(usable) != 1 || usable[0].ID != "textonly:7b" {
		t.Fatalf("usable = %+v, want only textonly:7b", usable)
	}
	if !usable[0].TextToolFallbackOnly() {
		t.Fatalf("TextToolFallbackOnly() = false for completion-only model: %+v", usable[0].Dimensions)
	}
	if usable[0].Why() != "" {
		t.Errorf("Why() = %q, want empty for usable completion-only model", usable[0].Why())
	}
	model, why := SoleUsableModel(servers[0])
	if model != "textonly:7b" || why != "" {
		t.Fatalf("SoleUsableModel = %q (%q), want textonly:7b", model, why)
	}
	for _, m := range servers[0].Models {
		if m.ID != "rerank:1b" {
			continue
		}
		if m.Usable() {
			t.Error("rerank:1b reported Usable() = true")
		}
		if m.Embedding() {
			t.Error("rerank:1b reported Embedding() = true despite not declaring embedding")
		}
		if !strings.Contains(m.Why(), "completion") {
			t.Errorf("Why() = %q, want non-completion reason", m.Why())
		}
	}
}

// TestSilenceIsNotATNegativeCapabilityResult guards the MLX case. That server
// publishes nothing about any model, and treating "did not say" as "cannot"
// would hide every model it serves.
func TestSilenceIsNotANegativeCapabilityResult(t *testing.T) {
	srv := listingServer(t, "mlx-community/Qwen3.8-27B-4bit")
	servers := Scan(context.Background(), ScanOptions{
		Endpoints: endpointsOf(srv.URL), Capabilities: true, Timeout: 10 * time.Second,
	})
	if len(servers) != 1 {
		t.Fatalf("found %d servers, want 1", len(servers))
	}
	if len(servers[0].Usable()) != 1 {
		t.Fatal("a server that published no capabilities had its only model hidden")
	}
	if servers[0].Models[0].CapabilitiesKnown {
		t.Error("capabilities were reported as known when the server said nothing")
	}
	if servers[0].Models[0].Why() != "" {
		t.Errorf("Why() = %q; an unchecked model must not carry a rejection",
			servers[0].Models[0].Why())
	}
}

// TestRuntimeIsEstablishedByAskingNotByPort is the whole reason identification
// exists as a probe. httptest servers listen on an arbitrary port, so a runtime
// read off a port number could not possibly be right here — which is exactly
// the situation of an operator who moved theirs.
func TestRuntimeIsEstablishedByAskingNotByPort(t *testing.T) {
	ollama := ollamaFleet(t, "0.32.13", map[string][]string{"qwen3.8:27b-mlx": {"completion", "tools"}})
	bare := listingServer(t, "some-model")

	servers := Scan(context.Background(), ScanOptions{
		Endpoints: endpointsOf(ollama.URL, bare.URL), Timeout: 10 * time.Second,
	})
	if len(servers) != 2 {
		t.Fatalf("found %d servers, want 2", len(servers))
	}
	if servers[0].Runtime != RuntimeOllama {
		t.Errorf("runtime = %q, want %q", servers[0].Runtime, RuntimeOllama)
	}
	if servers[0].Version != "0.32.13" {
		t.Errorf("version = %q, want the one the server reported", servers[0].Version)
	}
	if servers[1].Runtime != RuntimeUnidentified {
		t.Errorf("runtime = %q; a server this harness cannot identify must say so "+
			"rather than be labelled with whatever conventionally holds its port",
			servers[1].Runtime)
	}
}

// TestVLLMIsIdentifiedFromTheListingItAlreadyFetched keeps identification free
// for the one runtime that marks its own model card.
func TestVLLMIsIdentifiedFromTheListingItAlreadyFetched(t *testing.T) {
	var otherNativeRequests int
	var versionRequests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "Qwen/Qwen3.8-27B", "max_model_len": 262144}},
			})
		case "/version":
			versionRequests++
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.8.5"})
		default:
			otherNativeRequests++
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	servers := Scan(context.Background(), ScanOptions{
		Endpoints: endpointsOf(srv.URL), Timeout: 10 * time.Second,
	})
	if len(servers) != 1 || servers[0].Runtime != RuntimeVLLM {
		t.Fatalf("servers = %+v, want one identified as vllm", servers)
	}
	if servers[0].Version != "0.8.5" {
		t.Errorf("servers[0].Version = %q, want 0.8.5", servers[0].Version)
	}
	if versionRequests != 1 {
		t.Errorf("versionRequests = %d, want 1", versionRequests)
	}
	if otherNativeRequests != 0 {
		t.Errorf("%d unrelated native probes were issued; vLLM is identifiable from the "+
			"listing already fetched and must only probe /version", otherNativeRequests)
	}
}

func TestLMStudioVersionMetadataExtraction(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		headers     map[string]string
		wantVersion string
	}{
		{
			name:        "json version field",
			body:        `{"version":"0.3.14","models":[{"key":"m1","state":"loaded"}]}`,
			wantVersion: "0.3.14",
		},
		{
			name:        "response header",
			body:        `{"models":[{"key":"m1","state":"loaded"}]}`,
			headers:     map[string]string{"X-LM-Studio-Version": "0.3.15"},
			wantVersion: "0.3.15",
		},
		{
			name:        "no version exposed",
			body:        `{"models":[{"key":"m1","state":"loaded"}]}`,
			wantVersion: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "m1"}}})
				case "/api/v1/models":
					for k, v := range tc.headers {
						w.Header().Set(k, v)
					}
					_, _ = w.Write([]byte(tc.body))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			servers := Scan(context.Background(), ScanOptions{
				Endpoints: endpointsOf(srv.URL), Timeout: 10 * time.Second,
			})
			if len(servers) != 1 || servers[0].Runtime != RuntimeLMStudio {
				t.Fatalf("servers = %+v, want one lm-studio", servers)
			}
			if servers[0].Version != tc.wantVersion {
				t.Errorf("Version = %q, want %q", servers[0].Version, tc.wantVersion)
			}
		})
	}
}

// TestADeadEndpointIsAbsentRatherThanAnError is what makes scanning five
// addresses acceptable: four of them are expected to refuse.
func TestADeadEndpointIsAbsentRatherThanAnError(t *testing.T) {
	live := listingServer(t, "a-model")
	servers := Scan(context.Background(), ScanOptions{
		Endpoints: []Endpoint{
			{BaseURL: "http://127.0.0.1:1/v1"},
			{BaseURL: live.URL + "/v1"},
		},
		Timeout: 5 * time.Second,
	})
	if len(servers) != 1 || servers[0].BaseURL != live.URL+"/v1" {
		t.Fatalf("servers = %+v, want only the live one", servers)
	}
}

// TestScanPreservesEndpointOrder matters because resolution and the listing
// both read position as preference.
func TestScanPreservesEndpointOrder(t *testing.T) {
	first := listingServer(t, "first")
	second := listingServer(t, "second")
	servers := Scan(context.Background(), ScanOptions{
		Endpoints: endpointsOf(first.URL, second.URL), Timeout: 5 * time.Second,
	})
	if len(servers) != 2 {
		t.Fatalf("found %d servers, want 2", len(servers))
	}
	if servers[0].BaseURL != first.URL+"/v1" || servers[1].BaseURL != second.URL+"/v1" {
		t.Fatalf("order = %s, %s; a concurrent scan must still answer in endpoint order",
			servers[0].BaseURL, servers[1].BaseURL)
	}
}

// TestADeclaredAddressIsNeverSecondGuessed is the hinge of the whole feature.
// Probing alternatives to a value someone typed is the harness arguing with its
// operator about their own machine.
func TestADeclaredAddressIsNeverSecondGuessed(t *testing.T) {
	res := ResolveEndpoint(context.Background(), ResolveOptions{
		Declared: "http://127.0.0.1:9999/v1", DeclaredByOperator: true,
	})
	if res.BaseURL != "http://127.0.0.1:9999/v1" {
		t.Fatalf("BaseURL = %q, want the declared one unchanged", res.BaseURL)
	}
	if !res.Declared {
		t.Error("the resolution did not record that the operator declared it")
	}
	if len(res.Scanned) != 0 {
		t.Errorf("%d endpoints were scanned behind a declared address", len(res.Scanned))
	}
	if res.Note() != "" {
		t.Errorf("Note() = %q; there is nothing to report about an address that was configured", res.Note())
	}
}

// TestASingleFoundServerIsUsed is the case the shipped default gets wrong: an
// operator running Ollama meets a refusal about vLLM's port.
func TestASingleFoundServerIsUsed(t *testing.T) {
	srv := ollamaFleet(t, "0.32.13", map[string][]string{"qwen3.8:27b-mlx": {"completion", "tools"}})
	res := resolveOver(t, endpointsOf(srv.URL), DefaultBaseURL)
	if res.BaseURL != srv.URL+"/v1" {
		t.Fatalf("BaseURL = %q, want the one server that answered", res.BaseURL)
	}
	if res.Found == nil || res.Found.Runtime != RuntimeOllama {
		t.Fatalf("Found = %+v, want the identified server", res.Found)
	}
	if !strings.Contains(res.Note(), srv.URL) {
		t.Errorf("Note() = %q; an address that was found must not read like one that was configured", res.Note())
	}
}

// TestTheShippedDefaultIsNotATiebreaker replaces a test that asserted the
// opposite, and was wrong.
//
// It used to require that when several servers answered, one sitting on the
// configured address won. But this branch only runs when the operator has NOT
// configured an address — a declared one skips the scan entirely — so the value
// it was matching against was the harness's own shipped guess. The test
// therefore encoded "a guess outranks the other servers", which made the
// ambiguity report unreachable on any machine with something on port 8000, and
// on this author's machine picked a server publishing no capabilities over one
// publishing all of them for no better reason than the port number.
func TestTheShippedDefaultIsNotATiebreaker(t *testing.T) {
	onDefaultPort := listingServer(t, "model-a")
	other := listingServer(t, "model-b")

	// The declared value is the shipped default, as it always is here, and one
	// of the answering servers is standing in for it.
	res := ResolveEndpoint(context.Background(), ResolveOptions{
		Declared:  onDefaultPort.URL + "/v1",
		Endpoints: endpointsOf(onDefaultPort.URL, other.URL),
		Timeout:   5 * time.Second,
	})
	if res.Found != nil {
		t.Fatalf("resolved to %s; a guess was treated as a preference", res.Found.BaseURL)
	}
	if len(res.Ambiguous) != 2 {
		t.Fatalf("Ambiguous = %d, want both servers reported", len(res.Ambiguous))
	}
}

// TestANamedModelSettlesWhichServerToUse is the case that makes discovery
// usable on a machine running more than one server.
//
// The operator named a model and not an address. Exactly one running server has
// that model, so there is nothing left to choose — and what chooses is their own
// setting, not the harness.
func TestANamedModelSettlesWhichServerToUse(t *testing.T) {
	wrong := listingServer(t, "mlx-community/Qwen3.8-27B-4bit")
	right := ollamaFleet(t, "0.32.13", map[string][]string{
		"qwen3.8:27b-mlx": {"completion", "tools"},
	})

	res := ResolveEndpoint(context.Background(), ResolveOptions{
		Declared:  DefaultBaseURL,
		Model:     "qwen3.8:27b-mlx",
		Endpoints: endpointsOf(wrong.URL, right.URL),
		Timeout:   5 * time.Second,
	})
	if res.BaseURL != right.URL+"/v1" {
		t.Fatalf("BaseURL = %q, want the server that actually has the model", res.BaseURL)
	}
	if res.MatchedModel != "qwen3.8:27b-mlx" {
		t.Errorf("MatchedModel = %q; the report cannot say what settled it", res.MatchedModel)
	}
	if !strings.Contains(res.Note(), "qwen3.8:27b-mlx") {
		t.Errorf("Note() = %q, want it to name the model that decided", res.Note())
	}
}

// TestANamedModelOnSeveralServersIsStillAmbiguous keeps the rule narrow: it
// settles the question only when it actually settles it.
func TestANamedModelOnSeveralServersIsStillAmbiguous(t *testing.T) {
	a := listingServer(t, "shared:7b")
	b := listingServer(t, "shared:7b")
	res := ResolveEndpoint(context.Background(), ResolveOptions{
		Declared:  DefaultBaseURL,
		Model:     "shared:7b",
		Endpoints: endpointsOf(a.URL, b.URL),
		Timeout:   5 * time.Second,
	})
	if res.Found != nil {
		t.Fatalf("resolved to %s; two servers have this model and neither was chosen by anyone",
			res.Found.BaseURL)
	}
	if len(res.Ambiguous) != 2 {
		t.Errorf("Ambiguous = %d, want both reported", len(res.Ambiguous))
	}
}

// TestANamedModelNoServerHasChangesNothing keeps a typo in the model setting
// from silently steering the address too.
func TestANamedModelNoServerHasChangesNothing(t *testing.T) {
	a := listingServer(t, "a:7b")
	b := listingServer(t, "b:7b")
	res := ResolveEndpoint(context.Background(), ResolveOptions{
		Declared:  DefaultBaseURL,
		Model:     "typo:7b",
		Endpoints: endpointsOf(a.URL, b.URL),
		Timeout:   5 * time.Second,
	})
	if res.Found != nil {
		t.Fatalf("resolved to %s on the strength of a model nothing serves", res.Found.BaseURL)
	}
	if len(res.Ambiguous) != 2 {
		t.Errorf("Ambiguous = %d, want both reported", len(res.Ambiguous))
	}
}

// TestSeveralServersAndNoConfiguredOneIsReportedNotGuessed is the refusal that
// keeps this from being the permissive default llm.Provider forbids.
func TestSeveralServersAndNoConfiguredOneIsReportedNotGuessed(t *testing.T) {
	a := listingServer(t, "model-a")
	b := listingServer(t, "model-b")
	res := resolveOver(t, endpointsOf(a.URL, b.URL), DefaultBaseURL)
	if res.BaseURL != DefaultBaseURL {
		t.Fatalf("BaseURL = %q; the harness picked between an operator's servers", res.BaseURL)
	}
	if len(res.Ambiguous) != 2 {
		t.Fatalf("Ambiguous = %d, want both servers reported", len(res.Ambiguous))
	}
	note := res.Note()
	if !strings.Contains(note, BaseURLSetting) {
		t.Errorf("Note() = %q; an ambiguity an operator must settle has to name the setting that settles it", note)
	}
}

// TestNothingFoundKeepsTheDeclaredAddress leaves the adapter's own diagnosis as
// the one an operator reads, instead of a second message about the same failure.
func TestNothingFoundKeepsTheDeclaredAddress(t *testing.T) {
	res := resolveOver(t, []Endpoint{{BaseURL: "http://127.0.0.1:1/v1"}}, DefaultBaseURL)
	if res.BaseURL != DefaultBaseURL {
		t.Fatalf("BaseURL = %q, want the declared address", res.BaseURL)
	}
	if res.Found != nil {
		t.Error("a server was reported where none answered")
	}
	if len(res.Scanned) == 0 {
		t.Error("the scan is not recorded, so a report cannot say the check ran")
	}
}

// TestSoleUsableModelRefusesToChoose holds the line the model-resolution path
// depends on: picking which weights someone's work runs against is not a
// default worth holding.
func TestSoleUsableModelRefusesToChoose(t *testing.T) {
	srv := Server{BaseURL: "http://127.0.0.1:11434/v1", Models: []ServedModel{
		{ID: "b-model"}, {ID: "a-model"},
	}}
	model, why := SoleUsableModel(srv)
	if model != "" {
		t.Fatalf("SoleUsableModel = %q; it chose between two models", model)
	}
	if !strings.Contains(why, "a-model") || !strings.Contains(why, "b-model") {
		t.Errorf("why = %q, want it to name the alternatives", why)
	}
}

// TestSoleUsableModelSaysWhenThereIsNothingToRun distinguishes an empty server
// from one whose models are all the wrong kind.
func TestSoleUsableModelSaysWhenThereIsNothingToRun(t *testing.T) {
	empty := Server{BaseURL: "http://x/v1"}
	if _, why := SoleUsableModel(empty); !strings.Contains(why, "no models") {
		t.Errorf("why = %q, want it to report an empty server", why)
	}

	embeddingOnly := Server{BaseURL: "http://x/v1", Models: []ServedModel{{
		ID:         "nomic-embed-text",
		Dimensions: Dimensions{CapabilitiesKnown: true, SupportsEmbedding: true},
	}}}
	_, why := SoleUsableModel(embeddingOnly)
	if !strings.Contains(why, "embedding") {
		t.Errorf("why = %q, want the reason each model was rejected", why)
	}
}

// resolveOver runs the real resolution against a fixed endpoint list. It exists
// so these tests exercise ResolveEndpoint rather than a copy of its rules kept
// beside it, which would pass whatever the shipped function did.
func resolveOver(t *testing.T, endpoints []Endpoint, declared string) Resolution {
	t.Helper()
	return ResolveEndpoint(context.Background(), ResolveOptions{
		Declared:  declared,
		Endpoints: endpoints,
		Timeout:   5 * time.Second,
	})
}

// flightServer answers every model listing and every Ollama show request after
// a short pause, and records the most requests it ever had open at once.
func flightServer(t *testing.T, models int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var open, peak atomic.Int32
	entries := make([]map[string]any, 0, models)
	for i := range models {
		entries = append(entries, map[string]any{"id": fmt.Sprintf("m%d", i), "object": "model"})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := open.Add(1)
		defer open.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		switch {
		case strings.HasSuffix(r.URL.Path, "/models") && !strings.HasPrefix(r.URL.Path, "/api"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
		case r.URL.Path == "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3_5.context_length": 262144},
				"capabilities": []string{"completion", "tools"},
			})
		case r.URL.Path == "/api/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &peak
}

func TestScanProbesNoMoreEndpointsAtOnceThanItsLimit(t *testing.T) {
	srv, peak := flightServer(t, 1)
	var eps []Endpoint
	for i := range 6 * ScanConcurrency {
		eps = append(eps, Endpoint{BaseURL: fmt.Sprintf("%s/e%d/v1", srv.URL, i)})
	}
	found := Scan(context.Background(), ScanOptions{Endpoints: eps, Timeout: 5 * time.Second})
	if len(found) != len(eps) {
		t.Fatalf("answered %d of %d endpoints", len(found), len(eps))
	}
	if got := int(peak.Load()); got > ScanConcurrency {
		t.Fatalf("peak %d requests in flight, limit %d", got, ScanConcurrency)
	}
	if peak.Load() < 2 {
		t.Fatalf("peak %d: the pool never ran two probes together", peak.Load())
	}
}

func TestSurveyAsksNoMoreModelsAtOnceThanItsLimit(t *testing.T) {
	srv, peak := flightServer(t, 6*SurveyConcurrency)
	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, DiscoveryTimeout: 5 * time.Second}, nil)
	got, err := a.Survey(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Models) != 6*SurveyConcurrency {
		t.Fatalf("surveyed %d models", len(got.Models))
	}
	for _, m := range got.Models {
		if !m.CapabilitiesKnown {
			t.Fatalf("model %s was never asked: %+v", m.ID, m)
		}
	}
	if got := int(peak.Load()); got > SurveyConcurrency {
		t.Fatalf("peak %d requests in flight, limit %d", got, SurveyConcurrency)
	}
}

// One endpoint that never answers holds one worker until its timeout; the rest
// of the list is still probed by the others, in order, and the scan ends at the
// timeout rather than at the sum of them.
func TestASlowEndpointHoldsOneWorkerNotTheScan(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the body first: the server notices the client hanging up only
		// once it has, and Close waits for this handler.
		_, _ = io.Copy(io.Discard, r.Body)

		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	fast, _ := flightServer(t, 1)
	eps := []Endpoint{{BaseURL: slow.URL + "/v1"}}
	for i := range 4 * ScanConcurrency {
		eps = append(eps, Endpoint{BaseURL: fmt.Sprintf("%s/e%d/v1", fast.URL, i)})
	}
	start := time.Now()
	found := Scan(context.Background(), ScanOptions{Endpoints: eps, Timeout: 400 * time.Millisecond})
	if len(found) != 4*ScanConcurrency {
		t.Fatalf("answered %d, want %d", len(found), 4*ScanConcurrency)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("scan took %s; the slow endpoint held more than its own worker", took)
	}
}

// Cancelling the context ends a scan whose workers are all stuck, leaves the
// endpoints nobody started unprobed, and leaks no goroutine.
func TestCancellingAScanEndsItWithoutLeakingWorkers(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the body first: the server notices the client hanging up only
		// once it has, and Close waits for this handler.
		_, _ = io.Copy(io.Discard, r.Body)

		started.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer hang.Close()
	var eps []Endpoint
	for i := range 500 {
		eps = append(eps, Endpoint{BaseURL: fmt.Sprintf("%s/e%d/v1", hang.URL, i)})
	}
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan []Server, 1)
	go func() { done <- Scan(ctx, ScanOptions{Endpoints: eps, Timeout: time.Minute}) }()
	for started.Load() < ScanConcurrency {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case found := <-done:
		if len(found) != 0 {
			t.Fatalf("a cancelled scan reported %d servers", len(found))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Scan did not return after its context was cancelled")
	}
	close(release)
	if got := int(started.Load()); got > 2*ScanConcurrency {
		t.Fatalf("%d endpoints were probed after cancellation of a %d-endpoint scan", got, len(eps))
	}
	hang.CloseClientConnections()
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+4 {
		t.Fatalf("goroutines %d before, %d after: workers leaked", before, after)
	}
}

// TestEmptyModelServerIsDiscoveredByScanAndResolve verifies that a running
// local server returning HTTP 200 {"object":"list","data":[]} (such as Ollama
// with no models loaded) is discovered by Scan and ResolveEndpoint rather than
// silently dropped as "none answered", while non-LLM JSON without "data" is
// still rejected.
func TestEmptyModelServerIsDiscoveredByScanAndResolve(t *testing.T) {
	// Merge note (2026-11-30): a default Scan leaves idle servers out, because
	// hosts and endpoint resolution rely on it (emptylist_test.go). A caller
	// that wants them asks with IncludeIdle, and then the empty server is
	// reported, identified, with no models.
	emptyOllama := ollamaFleet(t, "0.32.13", map[string][]string{})
	nonLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"ok"}`)
	}))
	t.Cleanup(nonLLM.Close)

	servers := Scan(context.Background(), ScanOptions{
		Endpoints:   endpointsOf(emptyOllama.URL, nonLLM.URL),
		Timeout:     5 * time.Second,
		IncludeIdle: true,
	})
	if len(servers) != 1 {
		t.Fatalf("Scan found %d servers (%+v), want 1 (the empty Ollama server only)", len(servers), servers)
	}
	if servers[0].BaseURL != emptyOllama.URL+"/v1" {
		t.Errorf("BaseURL = %q, want %q", servers[0].BaseURL, emptyOllama.URL+"/v1")
	}
	if servers[0].Runtime != RuntimeOllama || servers[0].Version != "0.32.13" {
		t.Errorf("Runtime/Version = %q/%q, want ollama/0.32.13", servers[0].Runtime, servers[0].Version)
	}
	if len(servers[0].Models) != 0 {
		t.Errorf("Models = %v, want 0", servers[0].Models)
	}

	a := New(Config{BaseURL: emptyOllama.URL + "/v1", SupportsTools: true}, noCredential)
	if _, err := a.Models(context.Background()); !errors.Is(err, ErrNoModelsListed) {
		t.Errorf("Adapter.Models on empty server = %v, want ErrNoModelsListed", err)
	}
}

func TestSurveyRequestCountsByRuntime(t *testing.T) {
	const modelCount = 6
	models := make([]string, modelCount)
	for i := range models {
		models[i] = fmt.Sprintf("model-%d", i)
	}

	cases := []struct {
		name        string
		wantRuntime Runtime
		wantTotal   int64
		wantPaths   map[string]int64
		handler     func(w http.ResponseWriter, r *http.Request)
		check       func(t *testing.T, srv Server)
	}{
		{
			name:        "vllm",
			wantRuntime: RuntimeVLLM,
			wantTotal:   2,
			wantPaths:   map[string]int64{"/v1/models": 1, "/version": 1},
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				entries := make([]map[string]any, 0, len(models))
				for _, m := range models {
					entries = append(entries, map[string]any{"id": m, "max_model_len": 131072})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
			},
			check: func(t *testing.T, srv Server) {
				for _, m := range srv.Models {
					if m.ContextWindow != 131072 || m.Source != SourceVLLM {
						t.Errorf("model %s: dims = %+v, want 131072 from vLLM", m.ID, m.Dimensions)
					}
				}
			},
		},
		{
			name:        "ollama",
			wantRuntime: RuntimeOllama,
			wantTotal:   2*modelCount + 2,
			wantPaths:   map[string]int64{"/v1/models": 1, "/api/version": 1, "/api/show": modelCount, "/api/ps": modelCount},
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					entries := make([]map[string]any, 0, len(models))
					for _, m := range models {
						entries = append(entries, map[string]any{"id": m})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				case "/api/version":
					_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.32.13"})
				case "/api/show":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"model_info":   map[string]any{"qwen3_5.context_length": 262144},
						"capabilities": []string{"completion", "tools"},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			check: func(t *testing.T, srv Server) {
				for _, m := range srv.Models {
					if !m.IsOllama || m.TrainingContextWindow != 262144 || m.ContextWindow != 32768 || m.Source != SourceDeclared || !m.CapabilitiesKnown || !m.SupportsTools {
						t.Errorf("model %s: dims = %+v, want Ollama (training 262144, declared 32768) with tools", m.ID, m.Dimensions)
					}
				}
			},
		},
		{
			name:        "llama.cpp",
			wantRuntime: RuntimeLlamaCPP,
			wantTotal:   3,
			wantPaths:   map[string]int64{"/v1/models": 1, "/api/version": 1, "/props": 1},
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					entries := make([]map[string]any, 0, len(models))
					for _, m := range models {
						entries = append(entries, map[string]any{"id": m})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				case "/props":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"default_generation_settings": map[string]any{"n_ctx": 16384},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			check: func(t *testing.T, srv Server) {
				for _, m := range srv.Models {
					if m.ContextWindow != 16384 || m.Source != SourceLlamaCPP {
						t.Errorf("model %s: dims = %+v, want 16384 from llama.cpp", m.ID, m.Dimensions)
					}
				}
			},
		},
		{
			name:        "mlx",
			wantRuntime: RuntimeUnidentified,
			wantTotal:   5,
			wantPaths:   map[string]int64{"/v1/models": 1, "/api/version": 1, "/props": 1, "/api/v1/models": 1, "/health": 1},
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					entries := make([]map[string]any, 0, len(models))
					for _, m := range models {
						entries = append(entries, map[string]any{"id": m})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				case "/health":
					_ = json.NewEncoder(w).Encode(mlxHealthBody("model-0", 262144, 65536, 65536))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			check: func(t *testing.T, srv Server) {
				for _, m := range srv.Models {
					if m.ID == "model-0" {
						if m.ContextWindow != 65536 || m.Source != SourceMLX {
							t.Errorf("loaded model %s: dims = %+v, want 65536 from MLX", m.ID, m.Dimensions)
						}
					} else {
						if m.ContextWindow != 32768 || m.Source != SourceDeclared {
							t.Errorf("unloaded model %s: dims = %+v, want declared 32768", m.ID, m.Dimensions)
						}
					}
				}
			},
		},
		{
			name:        "lm-studio",
			wantRuntime: RuntimeLMStudio,
			wantTotal:   5,
			wantPaths:   map[string]int64{"/v1/models": 1, "/api/version": 1, "/props": 1, "/api/v1/models": 1, "/health": 1},
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					entries := make([]map[string]any, 0, len(models))
					for _, m := range models {
						entries = append(entries, map[string]any{"id": m})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				case "/api/v1/models":
					_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			check: func(t *testing.T, srv Server) {
				for _, m := range srv.Models {
					if m.ContextWindow != 32768 || m.Source != SourceDeclared || m.ProbeFailed {
						t.Errorf("model %s: dims = %+v, want declared 32768", m.ID, m.Dimensions)
					}
				}
			},
		},
		{
			name:        "generic",
			wantRuntime: RuntimeUnidentified,
			wantTotal:   5,
			wantPaths:   map[string]int64{"/v1/models": 1, "/api/version": 1, "/props": 1, "/api/v1/models": 1, "/health": 1},
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				entries := make([]map[string]any, 0, len(models))
				for _, m := range models {
					entries = append(entries, map[string]any{"id": m})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
			},
			check: func(t *testing.T, srv Server) {
				for _, m := range srv.Models {
					if m.ContextWindow != 32768 || m.Source != SourceDeclared || m.ProbeFailed {
						t.Errorf("model %s: dims = %+v, want declared 32768", m.ID, m.Dimensions)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var total atomic.Int64
			var mu sync.Mutex
			paths := map[string]int64{}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				total.Add(1)
				mu.Lock()
				paths[r.URL.Path]++
				mu.Unlock()
				tc.handler(w, r)
			}))
			defer srv.Close()

			a := New(Config{
				BaseURL:          srv.URL + "/v1",
				ContextWindow:    32768,
				SupportsTools:    true,
				DiscoveryTimeout: 5 * time.Second,
			}, noCredential)

			got, err := a.Survey(context.Background(), true)
			if err != nil {
				t.Fatalf("Survey error: %v", err)
			}
			if got.Runtime != tc.wantRuntime {
				t.Fatalf("Runtime = %q, want %q", got.Runtime, tc.wantRuntime)
			}
			if len(got.Models) != modelCount {
				t.Fatalf("len(Models) = %d, want %d", len(got.Models), modelCount)
			}
			if n := total.Load(); n != tc.wantTotal {
				mu.Lock()
				t.Fatalf("total requests = %d, want %d (paths=%v)", n, tc.wantTotal, paths)
			}
			mu.Lock()
			for path, want := range tc.wantPaths {
				if paths[path] != want {
					t.Errorf("path %s hits = %d, want %d (all=%v)", path, paths[path], want, paths)
				}
			}
			for path, count := range paths {
				if _, ok := tc.wantPaths[path]; !ok {
					t.Errorf("unexpected probe to %s (%d hits)", path, count)
				}
			}
			mu.Unlock()
			tc.check(t, got)
		})
	}
}

func TestSurveySkipsDimensionProbesWhenDeclaredOrAssumed(t *testing.T) {
	var showCalls, healthCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "m1"}, {"id": "m2"}},
			})
		case "/api/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.32.13"})
		case "/api/show":
			showCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/health":
			healthCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"TrustDeclaredContext", Config{BaseURL: srv.URL + "/v1", ContextWindow: 12345, TrustDeclaredContext: true}},
		{"AssumeModelServed", Config{BaseURL: srv.URL + "/v1", ContextWindow: 12345, AssumeModelServed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			showCalls.Store(0)
			healthCalls.Store(0)
			a := New(tc.cfg, noCredential)
			got, err := a.Survey(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if showCalls.Load() != 0 || healthCalls.Load() != 0 {
				t.Fatalf("unexpected dimension probes: /api/show=%d /health=%d", showCalls.Load(), healthCalls.Load())
			}
			for _, m := range got.Models {
				if m.ContextWindow != 12345 || m.Source != SourceDeclared {
					t.Errorf("model %s: dims = %+v, want declared 12345", m.ID, m.Dimensions)
				}
			}
		})
	}
}

func TestSurveySharedHealthTransportErrorSetsProbeFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "m1"}, {"id": "m2"}},
			})
		case "/health":
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", ContextWindow: 32768, DiscoveryTimeout: 2 * time.Second}, noCredential)
	got, err := a.Survey(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got.Models {
		if m.Source != SourceDeclared || !m.ProbeFailed {
			t.Errorf("model %s: dims = %+v, want SourceDeclared with ProbeFailed=true", m.ID, m.Dimensions)
		}
	}
}

func BenchmarkSurveyMultiModel(b *testing.B) {
	const modelCount = 16
	models := make([]string, modelCount)
	for i := range models {
		models[i] = fmt.Sprintf("model-%d", i)
	}

	benches := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "llama.cpp",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					entries := make([]map[string]any, 0, len(models))
					for _, m := range models {
						entries = append(entries, map[string]any{"id": m})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				case "/props":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"default_generation_settings": map[string]any{"n_ctx": 16384},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
		},
		{
			name: "mlx",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					entries := make([]map[string]any, 0, len(models))
					for _, m := range models {
						entries = append(entries, map[string]any{"id": m})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				case "/health":
					_ = json.NewEncoder(w).Encode(mlxHealthBody("model-0", 262144, 65536, 65536))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
		},
		{
			name: "generic",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				entries := make([]map[string]any, 0, len(models))
				for _, m := range models {
					entries = append(entries, map[string]any{"id": m})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
			},
		},
	}

	for _, bc := range benches {
		b.Run(bc.name, func(b *testing.B) {
			srv := httptest.NewServer(http.HandlerFunc(bc.handler))
			defer srv.Close()

			b.ResetTimer()
			for b.Loop() {
				a := New(Config{
					BaseURL:          srv.URL + "/v1",
					ContextWindow:    32768,
					SupportsTools:    true,
					DiscoveryTimeout: 5 * time.Second,
				}, noCredential)
				if _, err := a.Survey(context.Background(), true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestOllamaModelWithEmptyCapabilitiesRemainsUsable(t *testing.T) {
	cases := []struct {
		name string
		caps []string
	}{
		{name: "nil", caps: nil},
		{name: "empty", caps: []string{}},
		{name: "blank-only", caps: []string{"", "  ", "\t"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := ollamaFleet(t, "0.5.0", map[string][]string{
				"legacy-chat:7b":          tc.caps,
				"nomic-embed-text:latest": {"embedding"},
			})

			servers := Scan(context.Background(), ScanOptions{
				Endpoints:    endpointsOf(srv.URL),
				Capabilities: true,
				Timeout:      10 * time.Second,
			})
			if len(servers) != 1 {
				t.Fatalf("found %d servers, want 1", len(servers))
			}

			usable := servers[0].Usable()
			if len(usable) != 1 || usable[0].ID != "legacy-chat:7b" {
				t.Fatalf("usable = %+v, want only legacy-chat:7b", usable)
			}
			if usable[0].CapabilitiesKnown {
				t.Error("CapabilitiesKnown = true, want false when Ollama omits capabilities")
			}
			if !usable[0].IsOllama || usable[0].TrainingContextWindow != 262144 || usable[0].ContextWindow != 32768 {
				t.Errorf("dims = %+v, want Ollama with training window 262144 and declared runtime window 32768", usable[0].Dimensions)
			}
			if usable[0].Embedding() {
				t.Error("Embedding() = true, want false when capabilities are unknown")
			}
			if usable[0].Why() != "" {
				t.Errorf("Why() = %q, want empty string for usable model", usable[0].Why())
			}

			model, why := SoleUsableModel(servers[0])
			if model != "legacy-chat:7b" || why != "" {
				t.Fatalf("SoleUsableModel = (%q, %q), want (%q, %q)", model, why, "legacy-chat:7b", "")
			}
		})
	}
}
