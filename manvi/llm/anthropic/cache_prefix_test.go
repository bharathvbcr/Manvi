package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestSharedPrefixEndsACacheEntry(t *testing.T) {
	text := func(s string) llm.ContentBlock { return llm.TextBlock{Text: s} }
	request := func(n int, blocks ...llm.ContentBlock) llm.Request {
		return llm.Request{
			Model: "claude-sonnet-5-5", CachePrefixBlocks: n,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: blocks}},
		}
	}
	const marked = `"text":"diff","cache_control":{"type":"ephemeral"}`
	for name, tc := range map[string]struct {
		req    llm.Request
		marked bool
	}{
		"the shared block":              {request(1, text("diff"), text("who")), true},
		"no shared block":               {request(0, text("diff"), text("who")), false},
		"more blocks than there are":    {request(3, text("diff"), text("who")), false},
		"a block that never is sent":    {request(1, text("diff"), text(" "), text("who")), false},
		"a shared block that is a file": {request(1, llm.ImageBlock{MediaType: "image/png", Data: []byte{1}}, text("diff")), false},
	} {
		body, err := (&Adapter{}).buildRequest(tc.req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), marked); got != tc.marked {
			t.Errorf("%s: marked = %v, want %v\n%s", name, got, tc.marked, raw)
		}
		if body.CacheControl == nil {
			t.Errorf("%s: the automatic entry is gone", name)
		}
	}
}

// A single question with nothing after it writes no cache entry of its own.
func TestOneShotRequestWritesNoTrailingCacheEntry(t *testing.T) {
	req := llm.Request{Model: "claude-sonnet-5-5", NoToolCalls: true, OneShot: true, Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "q"}}}}}
	build := func(r llm.Request) *wireCache {
		body, err := (&Adapter{}).buildRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		return body.CacheControl
	}
	if build(req) != nil {
		t.Error("a one-shot request asked for a cache entry")
	}
	// The first turn of a chat with no tools is the same request but for what
	// its caller knows: a second turn resends it.
	chat := req
	chat.OneShot = false
	if build(chat) == nil {
		t.Error("a conversation's first turn lost its cache entry")
	}
}

func TestEveryCachePointMinimumIsForAModelServed(t *testing.T) {
	for model := range catalogue {
		if c, _ := Capability(model); c.CachePointMinTokens <= 0 || !c.CachePointInMessages {
			t.Errorf("%s has no cache minimum", model)
		}
	}
	for _, m := range cachePointMinTokens {
		if _, ok := catalogue[m.model]; !ok {
			t.Errorf("%s has a minimum and is not served", m.model)
		}
	}
}
