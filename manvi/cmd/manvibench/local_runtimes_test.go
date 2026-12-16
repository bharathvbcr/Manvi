package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

func newMockOpenAIServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(handler))
}

func writeChatCompletion(w http.ResponseWriter, model, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk1, _ := json.Marshal(map[string]any{
		"id":     "chatcmpl-test",
		"object": "chat.completion.chunk",
		"model":  model,
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": content},
				"finish_reason": nil,
			},
		},
	})
	chunk2, _ := json.Marshal(map[string]any{
		"id":     "chatcmpl-test",
		"object": "chat.completion.chunk",
		"model":  model,
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     120,
			"completion_tokens": 18,
			"total_tokens":      138,
		},
	})
	_, _ = w.Write([]byte("data: " + string(chunk1) + "\n\n"))
	_, _ = w.Write([]byte("data: " + string(chunk2) + "\n\n"))
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

func TestManvibenchEndToEndVLLM(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	var modelsHits, chatHits atomic.Int32
	srv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			modelsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen2.5-coder:7b","max_model_len":32768}]}`))
		case "/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"0.8.5"}`))
		case "/v1/chat/completions":
			chatHits.Add(1)
			writeChatCompletion(w, "qwen2.5-coder:7b", "Done.")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer srv.Close()

	tmp := t.TempDir()
	baseURL := srv.URL + "/v1"
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Provider:         local.Name,
		Model:            "qwen2.5-coder:7b",
		BaseURL:          baseURL,
		ConfigName:       "manvi",
		Tag:              "vllm-e2e",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         3,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &outBuf,
		Notes:            &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run against mock vLLM failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if modelsHits.Load() == 0 {
		t.Fatal("expected /v1/models to be probed")
	}
	if chatHits.Load() == 0 {
		t.Fatal("expected /v1/chat/completions to be called")
	}

	epRaw, err := os.ReadFile(filepath.Join(res.OutDir, "binsearch.rep0.json"))
	if err != nil {
		t.Fatalf("read episode: %v", err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(epRaw, &ep); err != nil {
		t.Fatalf("unmarshal episode: %v", err)
	}
	if got := ep.Protocol["local_runtime"]; got != string(local.RuntimeVLLM) {
		t.Errorf("episode protocol.local_runtime = %v, want %q", got, local.RuntimeVLLM)
	}
	if got := ep.Protocol["local_base_url"]; got != baseURL {
		t.Errorf("episode protocol.local_base_url = %v, want %q", got, baseURL)
	}
	if got := ep.Protocol["local_server_version"]; got != "0.8.5" {
		t.Errorf("episode protocol.local_server_version = %v, want %q", got, "0.8.5")
	}
	if got := ep.Protocol["env_ollama_version"]; got != nil {
		t.Errorf("episode protocol.env_ollama_version = %v, want nil for vLLM", got)
	}
	summaryProto, _ := res.Summary["protocol"].(map[string]any)
	if got := summaryProto["local_runtime"]; got != string(local.RuntimeVLLM) {
		t.Errorf("summary protocol.local_runtime = %v, want %q", got, local.RuntimeVLLM)
	}
	if got := summaryProto["local_base_url"]; got != baseURL {
		t.Errorf("summary protocol.local_base_url = %v, want %q", got, baseURL)
	}
	if got := summaryProto["local_server_version"]; got != "0.8.5" {
		t.Errorf("summary protocol.local_server_version = %v, want %q", got, "0.8.5")
	}
}

func TestManvibenchEndToEndLMStudio(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	var nativeModelsHits, chatHits atomic.Int32
	srv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"lmstudio-model"}]}`))
		case "/api/v1/models":
			nativeModelsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"key":"lmstudio-model","state":"loaded"}]}`))
		case "/v1/chat/completions":
			chatHits.Add(1)
			writeChatCompletion(w, "lmstudio-model", "Done.")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer srv.Close()

	tmp := t.TempDir()
	baseURL := srv.URL + "/v1"
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Provider:         local.Name,
		Model:            "lmstudio-model",
		BaseURL:          baseURL,
		ConfigName:       "manvi",
		Tag:              "lmstudio-e2e",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         3,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &outBuf,
		Notes:            &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run against mock LM Studio failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if nativeModelsHits.Load() == 0 {
		t.Fatal("expected /api/v1/models to be probed")
	}
	if chatHits.Load() == 0 {
		t.Fatal("expected /v1/chat/completions to be called")
	}

	epRaw, err := os.ReadFile(filepath.Join(res.OutDir, "binsearch.rep0.json"))
	if err != nil {
		t.Fatalf("read episode: %v", err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(epRaw, &ep); err != nil {
		t.Fatalf("unmarshal episode: %v", err)
	}
	if got := ep.Protocol["local_runtime"]; got != string(local.RuntimeLMStudio) {
		t.Errorf("episode protocol.local_runtime = %v, want %q", got, local.RuntimeLMStudio)
	}
	if got := ep.Protocol["local_base_url"]; got != baseURL {
		t.Errorf("episode protocol.local_base_url = %v, want %q", got, baseURL)
	}
	if got, exists := ep.Protocol["local_server_version"]; !exists || got != nil {
		t.Errorf("episode protocol.local_server_version = %v (exists=%v), want nil when LM Studio exposes no version", got, exists)
	}
}

func TestManvibenchAutoDiscoveryAndAmbiguity(t *testing.T) {
	benchRoot := repoBenchRoot(t)

	vllmSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"shared-model","max_model_len":32768}]}`))
		case "/v1/chat/completions":
			writeChatCompletion(w, "shared-model", "Done.")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer vllmSrv.Close()

	ollamaSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"shared-model"}]}`))
		case "/api/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"0.6.1"}`))
		case "/api/ps":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[]}`))
		case "/v1/chat/completions":
			writeChatCompletion(w, "shared-model", "Done.")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer ollamaSrv.Close()

	// Single active server is auto-discovered without --base-url.
	tmp := t.TempDir()
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results-single"),
		WorkDir:          filepath.Join(tmp, "work-single"),
		Provider:         local.Name,
		Model:            "shared-model",
		ConfigName:       "manvi",
		Tag:              "autodiscover",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         3,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
		LocalEndpoints: []local.Endpoint{
			{BaseURL: vllmSrv.URL + "/v1", Convention: "vLLM"},
		},
	})
	if err != nil {
		t.Fatalf("auto-discovery with single server failed: %v", err)
	}
	summaryProto, _ := res.Summary["protocol"].(map[string]any)
	if got := summaryProto["local_runtime"]; got != string(local.RuntimeVLLM) {
		t.Errorf("summary protocol.local_runtime = %v, want %q", got, local.RuntimeVLLM)
	}
	if got := summaryProto["local_base_url"]; got != vllmSrv.URL+"/v1" {
		t.Errorf("summary protocol.local_base_url = %v, want %q", got, vllmSrv.URL+"/v1")
	}

	// Auto-discovered Ollama without --base-url stamps matching non-null
	// env_ollama_version and local_server_version from /api/version.
	ollamaRes, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results-ollama-auto"),
		WorkDir:          filepath.Join(tmp, "work-ollama-auto"),
		Provider:         local.Name,
		Model:            "shared-model",
		ConfigName:       "manvi",
		Tag:              "autodiscover-ollama",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         3,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
		LocalEndpoints: []local.Endpoint{
			{BaseURL: ollamaSrv.URL + "/v1", Convention: "Ollama"},
		},
	})
	if err != nil {
		t.Fatalf("auto-discovery with single Ollama server failed: %v", err)
	}
	ollamaEpRaw, err := os.ReadFile(filepath.Join(ollamaRes.OutDir, "binsearch.rep0.json"))
	if err != nil {
		t.Fatalf("read auto-discovered Ollama episode: %v", err)
	}
	var ollamaEp EpisodePayload
	if err := json.Unmarshal(ollamaEpRaw, &ollamaEp); err != nil {
		t.Fatalf("unmarshal auto-discovered Ollama episode: %v", err)
	}
	if got := ollamaEp.Protocol["env_ollama_version"]; got != "0.6.1" {
		t.Errorf("episode protocol.env_ollama_version = %v, want %q", got, "0.6.1")
	}
	if got := ollamaEp.Protocol["local_server_version"]; got != "0.6.1" {
		t.Errorf("episode protocol.local_server_version = %v, want %q", got, "0.6.1")
	}
	ollamaSummaryProto, _ := ollamaRes.Summary["protocol"].(map[string]any)
	if got := ollamaSummaryProto["env_ollama_version"]; got != "0.6.1" {
		t.Errorf("summary protocol.env_ollama_version = %v, want %q", got, "0.6.1")
	}
	if got := ollamaSummaryProto["local_server_version"]; got != "0.6.1" {
		t.Errorf("summary protocol.local_server_version = %v, want %q", got, "0.6.1")
	}

	// Multiple active servers serving the same model must fail with clear ambiguity error naming both --base-url values.
	_, err = Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results-ambig"),
		WorkDir:          filepath.Join(tmp, "work-ambig"),
		Provider:         local.Name,
		Model:            "shared-model",
		ConfigName:       "manvi",
		Tag:              "ambiguous",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         3,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
		LocalEndpoints: []local.Endpoint{
			{BaseURL: ollamaSrv.URL + "/v1", Convention: "Ollama"},
			{BaseURL: vllmSrv.URL + "/v1", Convention: "vLLM"},
		},
	})
	if err == nil {
		t.Fatal("expected ambiguity error when multiple local servers answer without --base-url")
	}
	if !strings.Contains(err.Error(), ollamaSrv.URL+"/v1") || !strings.Contains(err.Error(), vllmSrv.URL+"/v1") {
		t.Errorf("ambiguity error should name both --base-url values, got: %v", err)
	}
}

func TestCheckLocalResidencyErrorsAndRuntimes(t *testing.T) {
	tmp := t.TempDir()

	// Unreachable server must fail (never silently return nil).
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL + "/v1"
	deadSrv.Close()
	if err := CheckLocalResidency(context.Background(), tmp, deadURL, "any-model", false); err == nil {
		t.Fatal("expected error for unreachable local server, got nil")
	}

	// HTTP 404 server must fail (never silently return nil).
	notFoundSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer notFoundSrv.Close()
	if err := CheckLocalResidency(context.Background(), tmp, notFoundSrv.URL+"/v1", "any-model", false); err == nil {
		t.Fatal("expected error for HTTP 404 server, got nil")
	}

	// vLLM server missing requested model must fail fast.
	vllmSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"other-model","max_model_len":8192}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	defer vllmSrv.Close()
	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, vllmSrv.URL+"/v1", local.RuntimeVLLM, "missing-model", false); err == nil {
		t.Fatal("expected error when vLLM does not serve requested model")
	}

	// LM Studio server with unloaded model must fail fast.
	lmsSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"unloaded-model"}]}`))
		case "/api/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"key":"unloaded-model","state":"not-loaded"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer lmsSrv.Close()
	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, lmsSrv.URL+"/v1", local.RuntimeLMStudio, "unloaded-model", false); err == nil {
		t.Fatal("expected error when LM Studio model is not loaded")
	}

	// Ollama server with version returns detected runtime and version.
	ollamaSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen:7b"}]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.6.5"}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen:7b"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer ollamaSrv.Close()
	rt, ver, err := CheckLocalResidencyForRuntime(context.Background(), tmp, ollamaSrv.URL+"/v1", "", "qwen:7b", false)
	if err != nil {
		t.Fatalf("unexpected error for healthy Ollama server: %v", err)
	}
	if rt != local.RuntimeOllama || ver != "0.6.5" {
		t.Errorf("got runtime=%q version=%q, want ollama 0.6.5", rt, ver)
	}

	// Unsupported --runtime flag must fail.
	if _, err := normalizeLocalRuntime("bogus-runtime"); err == nil {
		t.Fatal("expected error for unsupported --runtime")
	}
}

func TestLMStudioResidencyAndVersionChecks(t *testing.T) {
	tmp := t.TempDir()

	// Contended LM Studio with one other loaded model: refused with ShareGPU=false,
	// allowed with ShareGPU=true (up to shareGPUMaxPeers).
	onePeerSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"target-model"},{"id":"peer-1"}]}`))
		case "/api/v1/models":
			w.Header().Set("X-LM-Studio-Version", "0.3.15")
			_, _ = w.Write([]byte(`{"models":[{"key":"target-model","state":"loaded"},{"key":"peer-1","state":"loaded"},{"key":"idle-model","state":"not-loaded"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer onePeerSrv.Close()

	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, onePeerSrv.URL+"/v1", local.RuntimeLMStudio, "target-model", false); err == nil {
		t.Fatal("expected residency error for LM Studio with another loaded model when shareGPU=false")
	} else if !strings.Contains(err.Error(), "peer-1") {
		t.Errorf("expected refusal to name resident peer-1, got: %v", err)
	}

	rt, ver, err := CheckLocalResidencyForRuntime(context.Background(), tmp, onePeerSrv.URL+"/v1", local.RuntimeLMStudio, "target-model", true)
	if err != nil {
		t.Fatalf("expected LM Studio with 1 peer and shareGPU=true to succeed, got: %v", err)
	}
	if rt != local.RuntimeLMStudio || ver != "0.3.15" {
		t.Errorf("got runtime=%q version=%q, want lm-studio 0.3.15", rt, ver)
	}

	// Contended LM Studio with two other loaded models: refused even with ShareGPU=true.
	twoPeersSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"target-model"},{"id":"peer-1"},{"id":"peer-2"}]}`))
		case "/api/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"key":"target-model","state":"loaded"},{"key":"peer-1","state":"loaded"},{"key":"peer-2","state":"loaded"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer twoPeersSrv.Close()

	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, twoPeersSrv.URL+"/v1", local.RuntimeLMStudio, "target-model", true); err == nil {
		t.Fatal("expected residency error for LM Studio with 2 peers even when shareGPU=true")
	}

	// Explicit vLLM runtime probes /version and returns it.
	vllmSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen:7b","max_model_len":32768}]}`))
		case "/version":
			_, _ = w.Write([]byte(`{"version":"0.8.6"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer vllmSrv.Close()

	rt, ver, err = CheckLocalResidencyForRuntime(context.Background(), tmp, vllmSrv.URL+"/v1", local.RuntimeVLLM, "qwen:7b", false)
	if err != nil {
		t.Fatalf("unexpected error for healthy vLLM server: %v", err)
	}
	if rt != local.RuntimeVLLM || ver != "0.8.6" {
		t.Errorf("got runtime=%q version=%q, want vllm 0.8.6", rt, ver)
	}
}
