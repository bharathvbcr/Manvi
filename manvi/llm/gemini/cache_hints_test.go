package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
)

func TestPromptCacheKeyExcludedFromNeutralJSON(t *testing.T) {
	req := request()
	req.PromptCacheKey = "jarvis:discovery:run-1"
	req.CachePrefixBlocks = 1
	req.OneShot = true

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "jarvis:discovery:run-1") || strings.Contains(text, "prompt_cache_key") {
		t.Fatalf("PromptCacheKey leaked into neutral JSON: %s", text)
	}
}

func TestCacheHintsGatedByDefaultToAvoid400(t *testing.T) {
	adapter, server := adapterFor(t, happyStream)
	req := request()
	req.PromptCacheKey = "jarvis:discovery:run-default"
	req.CachePrefixBlocks = 1

	stream, err := adapter.Stream(adaptertest.Ctx(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := adaptertest.Drain(stream); err != nil {
		t.Fatal(err)
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(server.Requests()[0]), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["prompt_cache_key"]; ok {
		t.Fatalf("prompt_cache_key emitted without capability flag: %s", server.Requests()[0])
	}
	if _, ok := body["cache_control"]; ok {
		t.Fatalf("cache_control emitted without capability flag: %s", server.Requests()[0])
	}
	if store, ok := body["store"].(bool); !ok || store {
		t.Fatalf("store = %v (present=%v), want false", body["store"], ok)
	}
}

func TestCacheHintsSerializeWhenEnabledAndPreserveStoreFalse(t *testing.T) {
	usage := `{"total_input_tokens":19,"total_cached_tokens":15,"total_output_tokens":41,"total_thought_tokens":8}`
	adapter, server := adapterFor(t, streamWithUsage(usage))
	adapter.EnableCacheHints = true

	req := request()
	req.PromptCacheKey = "jarvis:discovery:run-42"
	req.CachePrefixBlocks = 2

	stream, err := adapter.Stream(adaptertest.Ctx(), req)
	if err != nil {
		t.Fatal(err)
	}
	_, resp, err := adaptertest.Drain(stream)
	if err != nil {
		t.Fatal(err)
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(server.Requests()[0]), &body); err != nil {
		t.Fatal(err)
	}
	if got, _ := body["prompt_cache_key"].(string); got != "jarvis:discovery:run-42" {
		t.Fatalf("prompt_cache_key = %q, want %q", got, "jarvis:discovery:run-42")
	}
	cc, ok := body["cache_control"].(map[string]any)
	if !ok {
		t.Fatalf("cache_control missing or wrong type: %v", body["cache_control"])
	}
	if cc["type"] != "ephemeral" || cc["prefix_blocks"] != float64(2) {
		t.Fatalf("cache_control = %+v, want type=ephemeral prefix_blocks=2", cc)
	}
	if store, ok := body["store"].(bool); !ok || store {
		t.Fatalf("store = %v (present=%v), want false", body["store"], ok)
	}
	if resp.Usage.CacheReadTokens != 15 || resp.Usage.InputTokens != 19 {
		t.Fatalf("usage = %+v, want CacheReadTokens=15 InputTokens=19", resp.Usage)
	}
}

func TestOneShotSuppressesCacheHintsEvenWhenEnabled(t *testing.T) {
	adapter, server := adapterFor(t, happyStream)
	adapter.EnableCacheHints = true

	req := request()
	req.PromptCacheKey = "jarvis:assist:run-9"
	req.CachePrefixBlocks = 1
	req.OneShot = true

	stream, err := adapter.Stream(adaptertest.Ctx(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := adaptertest.Drain(stream); err != nil {
		t.Fatal(err)
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(server.Requests()[0]), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["prompt_cache_key"]; ok {
		t.Fatalf("OneShot request emitted prompt_cache_key: %s", server.Requests()[0])
	}
	if _, ok := body["cache_control"]; ok {
		t.Fatalf("OneShot request emitted cache_control: %s", server.Requests()[0])
	}
	if store, ok := body["store"].(bool); !ok || store {
		t.Fatalf("store = %v (present=%v), want false", body["store"], ok)
	}
}

func TestCacheHintsEnabledByCapabilityFlag(t *testing.T) {
	const model = "gemini-cache-cap-test"
	catalogue[model] = llm.Capability{
		Provider:            Name,
		Model:               model,
		ContextWindow:       1_048_576,
		MaxOutputTokens:     65_536,
		SupportsTools:       true,
		SupportsStreaming:   true,
		CachePointMinTokens: 1024,
	}
	t.Cleanup(func() { delete(catalogue, model) })

	adapter, server := adapterFor(t, happyStream)
	req := request()
	req.Model = model
	req.Effort = ""
	req.PromptCacheKey = "cap-key-1"
	req.CachePrefixBlocks = 1

	stream, err := adapter.Stream(adaptertest.Ctx(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := adaptertest.Drain(stream); err != nil {
		t.Fatal(err)
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(server.Requests()[0]), &body); err != nil {
		t.Fatal(err)
	}
	if got, _ := body["prompt_cache_key"].(string); got != "cap-key-1" {
		t.Fatalf("prompt_cache_key = %q, want %q", got, "cap-key-1")
	}
	if _, ok := body["cache_control"].(map[string]any); !ok {
		t.Fatalf("cache_control missing for capability-flagged model: %s", server.Requests()[0])
	}
}
