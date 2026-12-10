package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

type countingFallback struct {
	mu      sync.Mutex
	secrets map[string]credentials.Secret
	calls   map[string]int
}

func (f *countingFallback) Resolve(provider string) (credentials.Secret, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[provider]++
	s, ok := f.secrets[provider]
	return s, ok, nil
}

func (f *countingFallback) Status(provider string) (string, bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.secrets[provider]
	if !ok {
		return "", false, false, nil
	}
	return s.Source(), s.Present(), true, nil
}

func (f *countingFallback) count(provider string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[provider]
}

func clearAllProviderKeyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ANTHROPIC_API_KEY",
		credentials.AnthropicFallbackKeyEnv,
		credentials.AnthropicWorkspaceEnv,
		credentials.AnthropicFallbackWorkspaceEnv,
		envAnthropicBudget,
		"XAI_API_KEY",
		"GROK_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"LOCAL_API_KEY",
		"OPENAI_API_KEY",
	} {
		t.Setenv(k, "")
	}
}

func drainStream(t *testing.T, stream llm.Stream) {
	t.Helper()
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("stream ended with %v", err)
			}
			return
		}
	}
}

const openAICompatTurn = "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

const geminiTurn = "event: content.delta\ndata: {\"delta\":{\"type\":\"text\",\"text\":\"ok\"}}\n\nevent: interaction.completed\ndata: {\"interaction\":{\"status\":\"completed\",\"usage\":{\"total_input_tokens\":1,\"total_output_tokens\":1}},\"event_type\":\"interaction.completed\"}\n\n"

// TestBuildProviderReusesResolvedSecret verifies that buildProvider captures
// the startup-resolved Secret for all four adapters and never re-invokes
// resolver.Resolve on subsequent requests.
func TestBuildProviderReusesResolvedSecret(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		headerName string
		wantHeader string
		secret     credentials.Secret
		sseBody    string
		setupEnv   func(t *testing.T, url string)
	}{
		{
			name:       anthropic.Name,
			model:      "claude-opus-5",
			headerName: anthropic.APIKeyHeader,
			wantHeader: "sk-ant-reuse-test",
			secret:     credentials.NewSecret("sk-ant-reuse-test", "counting-fallback"),
			sseBody:    fallbackTurn,
			setupEnv: func(t *testing.T, url string) {
				t.Setenv("ANTHROPIC_BASE_URL", url)
			},
		},
		{
			name:       xai.Name,
			model:      "grok-4.6",
			headerName: "Authorization",
			wantHeader: "Bearer sk-xai-reuse-test",
			secret:     credentials.NewSecret("sk-xai-reuse-test", "counting-fallback"),
			sseBody:    openAICompatTurn,
			setupEnv: func(t *testing.T, url string) {
				t.Setenv(flags.EnvKey(flags.LLMXAIBaseURL), url)
			},
		},
		{
			name:       gemini.Name,
			model:      "gemini-3.5-flash-lite",
			headerName: gemini.APIKeyHeader,
			wantHeader: "sk-gem-reuse-test",
			secret:     credentials.NewSecret("sk-gem-reuse-test", "counting-fallback"),
			sseBody:    geminiTurn,
			setupEnv: func(t *testing.T, url string) {
				t.Setenv(flags.EnvKey(flags.LLMGeminiBaseURL), url)
			},
		},
		{
			name:       local.Name,
			model:      "local-test-model",
			headerName: "Authorization",
			wantHeader: "Bearer sk-local-reuse-test",
			secret:     credentials.NewSecret("sk-local-reuse-test", local.DedicatedCredentialEnvVar),
			sseBody:    openAICompatTurn,
			setupEnv: func(t *testing.T, url string) {
				t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), url+"/v1")
				t.Setenv(flags.EnvKey(flags.LLMLocalAssumeModelServed), "true")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAllProviderKeyEnv(t)
			isolatedUserConfig(t)

			var mu sync.Mutex
			var gotHeaders []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				gotHeaders = append(gotHeaders, r.Header.Get(tc.headerName))
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.sseBody)
			}))
			t.Cleanup(srv.Close)
			tc.setupEnv(t, srv.URL)

			fb := &countingFallback{
				secrets: map[string]credentials.Secret{
					tc.name: tc.secret,
				},
			}
			credentials.SetFallback(fb)
			t.Cleanup(func() { credentials.SetFallback(nil) })

			resolver := credentials.NewResolver()
			provider, err := buildProvider(context.Background(), tc.name, registry(t), resolver, io.Discard, "")
			if err != nil {
				t.Fatalf("buildProvider(%s) = %v", tc.name, err)
			}
			if got := fb.count(tc.name); got != 1 {
				t.Fatalf("Resolve(%s) calls after buildProvider = %d, want 1", tc.name, got)
			}

			for i := 0; i < 2; i++ {
				stream, err := provider.Stream(context.Background(), llm.Request{
					Model:     tc.model,
					Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
					MaxTokens: 32,
				})
				if err != nil {
					t.Fatalf("Stream #%d = %v", i+1, err)
				}
				drainStream(t, stream)
			}

			if got := fb.count(tc.name); got != 1 {
				t.Fatalf("Resolve(%s) calls after 2 requests = %d, want 1 (reused startup secret)", tc.name, got)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(gotHeaders) != 2 {
				t.Fatalf("server received %d requests, want 2", len(gotHeaders))
			}
			for i, h := range gotHeaders {
				if h != tc.wantHeader {
					t.Errorf("request #%d header %s = %q, want %q", i+1, tc.headerName, h, tc.wantHeader)
				}
			}
		})
	}
}

// TestArmAnthropicFallbackReusesResolvedSecret verifies that armAnthropicFallback
// captures the startup-resolved fallback Secret and does not re-invoke
// resolver.Resolve on failover requests.
func TestArmAnthropicFallbackReusesResolvedSecret(t *testing.T) {
	clearAllProviderKeyEnv(t)
	isolatedUserConfig(t)

	const primary, fallback = "sk-ant-primary-reuse", "sk-ant-fallback-reuse"
	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		key := r.Header.Get(anthropic.APIKeyHeader)
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		if key == primary {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fallbackTurn)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	fb := &countingFallback{
		secrets: map[string]credentials.Secret{
			anthropic.Name:                credentials.NewSecret(primary, "counting-fallback"),
			credentials.AnthropicFallback: credentials.NewSecret(fallback, "counting-fallback"),
		},
	}
	credentials.SetFallback(fb)
	t.Cleanup(func() { credentials.SetFallback(nil) })

	var notes bytes.Buffer
	provider, err := buildProvider(context.Background(), anthropic.Name, registry(t), credentials.NewResolver(), &notes, "")
	if err != nil {
		t.Fatalf("buildProvider(anthropic) = %v", err)
	}
	if got := fb.count(anthropic.Name); got != 1 {
		t.Fatalf("primary Resolve calls after buildProvider = %d, want 1", got)
	}
	if got := fb.count(credentials.AnthropicFallback); got != 1 {
		t.Fatalf("fallback Resolve calls after buildProvider = %d, want 1", got)
	}

	for i := 0; i < 2; i++ {
		stream, err := provider.Stream(context.Background(), llm.Request{
			Model:     "claude-opus-5",
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			MaxTokens: 32,
		})
		if err != nil {
			t.Fatalf("Stream #%d = %v", i+1, err)
		}
		drainStream(t, stream)
	}

	if got := fb.count(anthropic.Name); got != 1 {
		t.Fatalf("primary Resolve calls after failover = %d, want 1", got)
	}
	if got := fb.count(credentials.AnthropicFallback); got != 1 {
		t.Fatalf("fallback Resolve calls after 2 failover requests = %d, want 1", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(keys, ",") != primary+","+fallback+","+fallback {
		t.Fatalf("keys sent = %v, want primary once then fallback twice", keys)
	}
}

// TestBuildProviderLocalStillChecksBorrowedDestination confirms that reusing
// the startup-resolved Secret in buildProvider preserves the local adapter's
// destination check on Secret.Source() before attaching any Authorization header.
func TestBuildProviderLocalStillChecksBorrowedDestination(t *testing.T) {
	clearAllProviderKeyEnv(t)
	isolatedUserConfig(t)

	t.Setenv("OPENAI_API_KEY", "sk-borrowed-openai-key")
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "https://remote-inference.example.invalid/v1")
	t.Setenv(flags.EnvKey(flags.LLMLocalAssumeModelServed), "true")

	provider, err := buildProvider(context.Background(), local.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatalf("buildProvider(local) = %v", err)
	}
	_, err = provider.Stream(context.Background(), llm.Request{
		Model:     "local-test-model",
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		MaxTokens: 32,
	})
	if err == nil {
		t.Fatal("expected destination check to refuse sending OPENAI_API_KEY to a remote host")
	}
	if !strings.Contains(err.Error(), "OPENAI_API_KEY") {
		t.Fatalf("err = %v, want refusal naming OPENAI_API_KEY", err)
	}
}
