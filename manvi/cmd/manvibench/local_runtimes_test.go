package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
			_, _ = w.Write([]byte(`{"version":"0.8.2"}`))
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
	if got := ep.Protocol["local_server_version"]; got != "0.8.2" {
		t.Errorf("episode protocol.local_server_version = %v, want %q", got, "0.8.2")
	}
	summaryProto, _ := res.Summary["protocol"].(map[string]any)
	if got := summaryProto["local_runtime"]; got != string(local.RuntimeVLLM) {
		t.Errorf("summary protocol.local_runtime = %v, want %q", got, local.RuntimeVLLM)
	}
	if got := summaryProto["local_base_url"]; got != baseURL {
		t.Errorf("summary protocol.local_base_url = %v, want %q", got, baseURL)
	}
	if got := summaryProto["local_server_version"]; got != "0.8.2" {
		t.Errorf("summary protocol.local_server_version = %v, want %q", got, "0.8.2")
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

	// Without --local-server-version or --allow-unversioned-server, LM Studio
	// (which reports no HTTP version) must fail closed before running episodes.
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results-refused"),
		WorkDir:          filepath.Join(tmp, "work-refused"),
		Provider:         local.Name,
		Model:            "lmstudio-model",
		BaseURL:          baseURL,
		ConfigName:       "manvi",
		Tag:              "lmstudio-refused",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         3,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err == nil {
		t.Fatal("expected fail-closed error when LM Studio reports no version and neither flag is set")
	}
	if !strings.Contains(err.Error(), "--local-server-version") || !strings.Contains(err.Error(), "--allow-unversioned-server") {
		t.Errorf("refusal error should name both flags, got: %v", err)
	}
	if chatHits.Load() != 0 {
		t.Fatalf("expected 0 chat completions when refused, got %d", chatHits.Load())
	}

	// With --local-server-version 0.4.2, run succeeds and stamps "0.4.2".
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:          benchRoot,
		ResultsDir:         filepath.Join(tmp, "results-versioned"),
		WorkDir:            filepath.Join(tmp, "work-versioned"),
		Provider:           local.Name,
		Model:              "lmstudio-model",
		BaseURL:            baseURL,
		LocalServerVersion: "0.4.2",
		ConfigName:         "manvi",
		Tag:                "lmstudio-versioned",
		Tasks:              []string{"binsearch"},
		Repeat:             1,
		MaxSteps:           3,
		Timeout:            2 * time.Minute,
		AllowUncontained:   !hasLiveOSBackend(),
		Out:                &outBuf,
		Notes:              &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run against mock LM Studio with --local-server-version failed: %v\nnotes:\n%s", err, notesBuf.String())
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
	if got := ep.Protocol["local_server_version"]; got != "0.4.2" {
		t.Errorf("episode protocol.local_server_version = %v, want %q", got, "0.4.2")
	}

	// With --allow-unversioned-server, run succeeds and stamps "unversioned".
	resUnv, err := Run(context.Background(), RunnerConfig{
		BenchRoot:              benchRoot,
		ResultsDir:             filepath.Join(tmp, "results-unversioned"),
		WorkDir:                filepath.Join(tmp, "work-unversioned"),
		Provider:               local.Name,
		Model:                  "lmstudio-model",
		BaseURL:                baseURL,
		AllowUnversionedServer: true,
		ConfigName:             "manvi",
		Tag:                    "lmstudio-unversioned",
		Tasks:                  []string{"binsearch"},
		Repeat:                 1,
		MaxSteps:               3,
		Timeout:                2 * time.Minute,
		AllowUncontained:       !hasLiveOSBackend(),
		Out:                    &bytes.Buffer{},
		Notes:                  &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("Run against mock LM Studio with --allow-unversioned-server failed: %v", err)
	}
	epUnvRaw, err := os.ReadFile(filepath.Join(resUnv.OutDir, "binsearch.rep0.json"))
	if err != nil {
		t.Fatalf("read unversioned episode: %v", err)
	}
	var epUnv EpisodePayload
	if err := json.Unmarshal(epUnvRaw, &epUnv); err != nil {
		t.Fatalf("unmarshal unversioned episode: %v", err)
	}
	if got := epUnv.Protocol["local_server_version"]; got != "unversioned" {
		t.Errorf("episode protocol.local_server_version = %v, want %q", got, "unversioned")
	}
}

func TestManvibenchAutoDiscoveryAndAmbiguity(t *testing.T) {
	benchRoot := repoBenchRoot(t)

	vllmSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"shared-model","max_model_len":32768}]}`))
		case "/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"0.8.2"}`))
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
	if got := summaryProto["local_server_version"]; got != "0.8.2" {
		t.Errorf("summary protocol.local_server_version = %v, want %q", got, "0.8.2")
	}

	// Auto-discovered Ollama without --base-url stamps both env_ollama_version
	// and local_server_version from the resolved endpoint without extra flags.
	resOllama, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results-ollama"),
		WorkDir:          filepath.Join(tmp, "work-ollama"),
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
	ollamaProto, _ := resOllama.Summary["protocol"].(map[string]any)
	if got := ollamaProto["local_runtime"]; got != string(local.RuntimeOllama) {
		t.Errorf("ollama summary protocol.local_runtime = %v, want %q", got, local.RuntimeOllama)
	}
	if got := ollamaProto["env_ollama_version"]; got != "0.6.1" {
		t.Errorf("ollama summary protocol.env_ollama_version = %v, want %q", got, "0.6.1")
	}
	if got := ollamaProto["local_server_version"]; got != "0.6.1" {
		t.Errorf("ollama summary protocol.local_server_version = %v, want %q", got, "0.6.1")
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

	// vLLM server with /version returns detected version.
	vllmVerSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen:7b","max_model_len":8192}]}`))
		case "/version":
			_, _ = w.Write([]byte(`{"version":"0.8.4"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer vllmVerSrv.Close()
	rtVLLM, verVLLM, err := CheckLocalResidencyForRuntime(context.Background(), tmp, vllmVerSrv.URL+"/v1", local.RuntimeVLLM, "qwen:7b", false)
	if err != nil {
		t.Fatalf("unexpected error for healthy vLLM server: %v", err)
	}
	if rtVLLM != local.RuntimeVLLM || verVLLM != "0.8.4" {
		t.Errorf("got runtime=%q version=%q, want vllm 0.8.4", rtVLLM, verVLLM)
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

	// LM Studio server with a peer loaded model must fail on contended GPU when
	// shareGPU is false, succeed with 1 peer when shareGPU is true, and fail
	// with 2 peers even when shareGPU is true.
	lmsContendedSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"target-model"},{"id":"peer-1"}]}`))
		case "/api/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"key":"target-model","state":"loaded"},{"key":"peer-1","state":"loaded"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer lmsContendedSrv.Close()
	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, lmsContendedSrv.URL+"/v1", local.RuntimeLMStudio, "target-model", false); err == nil {
		t.Fatal("expected contended GPU refusal for LM Studio when shareGPU=false")
	} else if !strings.Contains(err.Error(), "--share-gpu") || !strings.Contains(err.Error(), "peer-1") {
		t.Errorf("expected contended GPU error naming peer-1 and --share-gpu, got: %v", err)
	}
	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, lmsContendedSrv.URL+"/v1", local.RuntimeLMStudio, "target-model", true); err != nil {
		t.Fatalf("expected LM Studio with 1 peer to succeed when shareGPU=true, got: %v", err)
	}

	lmsTwoPeersSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"target-model"},{"id":"peer-1"},{"id":"peer-2"}]}`))
		case "/api/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"key":"target-model","state":"loaded"},{"key":"peer-1","state":"loaded"},{"key":"peer-2","state":"loaded"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer lmsTwoPeersSrv.Close()
	if _, _, err := CheckLocalResidencyForRuntime(context.Background(), tmp, lmsTwoPeersSrv.URL+"/v1", local.RuntimeLMStudio, "target-model", true); err == nil {
		t.Fatal("expected contended GPU refusal for LM Studio with 2 peers even when shareGPU=true")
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

func TestManviCLILocalDiscoveryResidencyAttestationAndForwarding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock manvi-cli test requires POSIX /bin/sh")
	}
	benchRoot := repoBenchRoot(t)
	vllmSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen2.5-coder:7b","max_model_len":32768}]}`))
		case "/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"0.8.2"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer vllmSrv.Close()

	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	envCapture := filepath.Join(tmp, "captured_env.txt")
	leaseCapture := filepath.Join(tmp, "lease_seen.txt")
	fakeManvi := filepath.Join(tmp, "fake-manvi")
	script := `#!/bin/sh
set -eu
if [ "${1:-}" = "--version" ]; then
  echo "manvi 0.9.0-test"
  exit 0
fi
env | sort > "` + envCapture + `"
if ls "` + resultsDir + `"/runner-*.lease.json >/dev/null 2>&1; then
  echo "LEASE_PRESENT" > "` + leaseCapture + `"
else
  echo "LEASE_MISSING" > "` + leaseCapture + `"
fi
echo '{"type":"turn.end","steps":1,"tool_calls":0,"input_tokens":10,"output_tokens":5,"model":"qwen2.5-coder:7b"}'
`
	if err := os.WriteFile(fakeManvi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake manvi: %v", err)
	}

	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:                  benchRoot,
		ResultsDir:                 resultsDir,
		WorkDir:                    filepath.Join(tmp, "work"),
		Provider:                   local.Name,
		Model:                      "qwen2.5-coder:7b",
		ConfigName:                 "manvi-cli",
		Tag:                        "manvi-cli-local",
		Harnesses:                  []string{"manvi-cli"},
		HarnessBinaries:            map[string]string{"manvi-cli": fakeManvi},
		Tasks:                      []string{"binsearch"},
		Repeat:                     1,
		MaxSteps:                   2,
		Timeout:                    time.Minute,
		AllowUncontained:           true,
		ForwardProviderCredentials: true,
		LocalEndpoints: []local.Endpoint{
			{BaseURL: vllmSrv.URL + "/v1", Convention: "vLLM"},
		},
		Out:   &outBuf,
		Notes: &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run(--provider local --harnesses manvi-cli) failed: %v\nnotes:\n%s", err, notesBuf.String())
	}

	// Verify MANVI_LLM_LOCAL_BASE_URL was forwarded to manvi-cli from auto-discovery.
	envRaw, err := os.ReadFile(envCapture)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	wantEnv := "MANVI_LLM_LOCAL_BASE_URL=" + vllmSrv.URL + "/v1"
	if !strings.Contains(string(envRaw), wantEnv) {
		t.Errorf("manvi-cli child env missing %q:\n%s", wantEnv, string(envRaw))
	}

	// Verify runner lease was acquired before episode execution and released after.
	leaseRaw, err := os.ReadFile(leaseCapture)
	if err != nil {
		t.Fatalf("read lease capture: %v", err)
	}
	if strings.TrimSpace(string(leaseRaw)) != "LEASE_PRESENT" {
		t.Errorf("runner lease state during episode = %q, want LEASE_PRESENT", strings.TrimSpace(string(leaseRaw)))
	}
	if matches, _ := filepath.Glob(filepath.Join(resultsDir, "runner-*.lease.json")); len(matches) != 0 {
		t.Errorf("runner lease not released after Run: %v", matches)
	}

	// Verify episode and summary protocol stamps are non-null and accurate.
	hDir := res.HarnessDirs["manvi-cli"]
	epRaw, err := os.ReadFile(filepath.Join(hDir, "binsearch.rep0.json"))
	if err != nil {
		t.Fatalf("read episode: %v", err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(epRaw, &ep); err != nil {
		t.Fatalf("unmarshal episode: %v", err)
	}
	wantBaseURL := vllmSrv.URL + "/v1"
	for label, proto := range map[string]map[string]any{
		"episode": ep.Protocol,
		"summary": res.Summary["protocol"].(map[string]any),
	} {
		if got := proto["local_runtime"]; got != string(local.RuntimeVLLM) {
			t.Errorf("%s protocol.local_runtime = %v, want %q", label, got, local.RuntimeVLLM)
		}
		if got := proto["local_base_url"]; got != wantBaseURL {
			t.Errorf("%s protocol.local_base_url = %v, want %q", label, got, wantBaseURL)
		}
		if got := proto["local_base_url_class"]; got != baseURLClassLoopback {
			t.Errorf("%s protocol.local_base_url_class = %v, want %q", label, got, baseURLClassLoopback)
		}
		if got := proto["local_server_version"]; got != "0.8.2" {
			t.Errorf("%s protocol.local_server_version = %v, want %q", label, got, "0.8.2")
		}
	}
}

func TestExternalHarnessLocalResidencyLeaseAndVersionAttestation(t *testing.T) {
	benchRoot := repoBenchRoot(t)

	// 1. Contended GPU: Ollama has another model resident -> aider refused before episodes start.
	contendedOllama := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"target-model"}]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.6.5"}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"other-resident-model"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer contendedOllama.Close()

	{
		var ran []string
		tmp := t.TempDir()
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       filepath.Join(tmp, "results"),
			WorkDir:          filepath.Join(tmp, "work"),
			Provider:         local.Name,
			Model:            "target-model",
			BaseURL:          contendedOllama.URL + "/v1",
			Harnesses:        []string{"aider"},
			DriverOverrides:  map[string]HarnessDriver{"aider": &recordingMockDriver{name: "aider", available: true, mu: &sync.Mutex{}, log: &ran}},
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			Timeout:          time.Minute,
			AllowUncontained: true,
			Out:              &bytes.Buffer{},
			Notes:            &bytes.Buffer{},
		})
		if err == nil || !strings.Contains(err.Error(), "--share-gpu") || !strings.Contains(err.Error(), "other-resident-model") {
			t.Fatalf("contended GPU with aider: err = %v, want refusal naming --share-gpu and other-resident-model", err)
		}
		if len(ran) != 0 {
			t.Fatalf("aider ran despite contended GPU: %v", ran)
		}
	}

	// 2. Conflicting runner lease held by another live PID -> pi refused before episodes start.
	healthyOllama := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"target-model"}]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.6.5"}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer healthyOllama.Close()

	{
		var ran []string
		tmp := t.TempDir()
		resultsDir := filepath.Join(tmp, "results")
		if err := os.MkdirAll(resultsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		otherPID := os.Getppid()
		if otherPID <= 0 || otherPID == os.Getpid() {
			t.Skip("cannot obtain distinct live parent PID for conflicting lease test")
		}
		leasePath := filepath.Join(resultsDir, fmt.Sprintf("runner-%d.lease.json", otherPID))
		if err := WriteJSONAtomic(leasePath, RunnerLease{
			PID:     otherPID,
			Model:   "conflicting-model",
			Runner:  "manvibench",
			Started: time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}

		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       resultsDir,
			WorkDir:          filepath.Join(tmp, "work"),
			Provider:         local.Name,
			Model:            "target-model",
			BaseURL:          healthyOllama.URL + "/v1",
			Harnesses:        []string{"pi"},
			DriverOverrides:  map[string]HarnessDriver{"pi": &recordingMockDriver{name: "pi", available: true, mu: &sync.Mutex{}, log: &ran}},
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			Timeout:          time.Minute,
			AllowUncontained: true,
			Out:              &bytes.Buffer{},
			Notes:            &bytes.Buffer{},
		})
		if err == nil || !strings.Contains(err.Error(), "conflicting-model") {
			t.Fatalf("conflicting lease with pi: err = %v, want refusal naming conflicting-model", err)
		}
		if len(ran) != 0 {
			t.Fatalf("pi ran despite conflicting lease: %v", ran)
		}
	}

	// 3. Unversioned local server (LM Studio) -> aider refused without --local-server-version or --allow-unversioned-server.
	lmsSrv := newMockOpenAIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"lmstudio-model"}]}`))
		case "/api/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"key":"lmstudio-model","state":"loaded"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer lmsSrv.Close()

	{
		var ran []string
		tmp := t.TempDir()
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       filepath.Join(tmp, "results"),
			WorkDir:          filepath.Join(tmp, "work"),
			Provider:         local.Name,
			Model:            "lmstudio-model",
			BaseURL:          lmsSrv.URL + "/v1",
			Harnesses:        []string{"aider"},
			DriverOverrides:  map[string]HarnessDriver{"aider": &recordingMockDriver{name: "aider", available: true, mu: &sync.Mutex{}, log: &ran}},
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			Timeout:          time.Minute,
			AllowUncontained: true,
			Out:              &bytes.Buffer{},
			Notes:            &bytes.Buffer{},
		})
		if !errors.Is(err, errLocalServerVersionRequired) {
			t.Fatalf("unversioned LM Studio with aider: err = %v, want errLocalServerVersionRequired", err)
		}
		if len(ran) != 0 {
			t.Fatalf("aider ran despite missing server version attestation: %v", ran)
		}
	}

	// 4. Non-loopback base URL -> pi refused before contacting remote host.
	{
		var ran []string
		tmp := t.TempDir()
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       filepath.Join(tmp, "results"),
			WorkDir:          filepath.Join(tmp, "work"),
			Provider:         local.Name,
			Model:            "target-model",
			BaseURL:          "http://203.0.113.7:8000/v1",
			Harnesses:        []string{"pi"},
			DriverOverrides:  map[string]HarnessDriver{"pi": &recordingMockDriver{name: "pi", available: true, mu: &sync.Mutex{}, log: &ran}},
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			Timeout:          time.Minute,
			AllowUncontained: true,
			Out:              &bytes.Buffer{},
			Notes:            &bytes.Buffer{},
		})
		if !errors.Is(err, errRemoteBaseURLRefused) {
			t.Fatalf("remote base URL with pi: err = %v, want errRemoteBaseURLRefused", err)
		}
		if len(ran) != 0 {
			t.Fatalf("pi ran despite non-loopback local base URL: %v", ran)
		}
	}

	// 5. Attested LM Studio with pi succeeds and stamps all four local_* protocol fields.
	{
		var ran []string
		tmp := t.TempDir()
		res, err := Run(context.Background(), RunnerConfig{
			BenchRoot:          benchRoot,
			ResultsDir:         filepath.Join(tmp, "results"),
			WorkDir:            filepath.Join(tmp, "work"),
			Provider:           local.Name,
			Model:              "lmstudio-model",
			BaseURL:            lmsSrv.URL + "/v1",
			LocalServerVersion: "0.4.2",
			Harnesses:          []string{"pi"},
			DriverOverrides:    map[string]HarnessDriver{"pi": &recordingMockDriver{name: "pi", available: true, mu: &sync.Mutex{}, log: &ran}},
			Tasks:              []string{"binsearch"},
			Repeat:             1,
			Timeout:            time.Minute,
			AllowUncontained:   true,
			Out:                &bytes.Buffer{},
			Notes:              &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("attested LM Studio with pi failed: %v", err)
		}
		if len(ran) != 1 {
			t.Fatalf("expected 1 episode run, got %v", ran)
		}
		proto, _ := res.Summary["protocol"].(map[string]any)
		if proto["local_runtime"] != string(local.RuntimeLMStudio) ||
			proto["local_base_url"] != lmsSrv.URL+"/v1" ||
			proto["local_base_url_class"] != baseURLClassLoopback ||
			proto["local_server_version"] != "0.4.2" {
			t.Fatalf("unexpected local protocol stamps for pi: %v", proto)
		}
	}
}
