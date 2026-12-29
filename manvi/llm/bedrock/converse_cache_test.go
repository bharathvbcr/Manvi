package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// goldenConverseBody is what the encoder wrote for cacheRequest before it knew
// of cache points, with SYS, USER and DESC standing for the request's texts.
const goldenConverseBody = `{"messages":[{"role":"user","content":[{"text":"USER \u003c\u0026\u003e text"}]},` +
	`{"role":"assistant","content":[{"text":"looking"},{"toolUse":{"input":{"q":"x"},"name":"find","toolUseId":"c1"}}]},` +
	`{"role":"user","content":[{"toolResult":{"content":[{"text":"hit"}],"status":"success","toolUseId":"c1"}}]}],` +
	`"system":[{"text":"SYS"}],"inferenceConfig":{"maxTokens":1024},` +
	`"toolConfig":{"tools":[{"toolSpec":{"name":"find","description":"DESC","inputSchema":{"json":{"type":"object"}}}},` +
	`{"toolSpec":{"name":"bare","inputSchema":{"json":{"type":"object","properties":{}}}}}]},"serviceTier":{"type":"flex"}}`

func cacheRequest(model, sys, user, desc string) llm.Request {
	return llm.Request{
		Model:  model,
		System: sys,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: user + " <&> text"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.TextBlock{Text: "looking"},
				llm.ToolCallBlock{ID: "c1", Name: "find", Arguments: []byte(`{"q":"x"}`)},
			}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: "hit"}}}}},
		},
		Tools: []llm.ToolSchema{
			{Name: "find", Description: desc, InputSchema: []byte(`{"type": "object"}`)},
			{Name: "bare"},
		},
	}
}

func goldenFor(sys, user, desc string) string {
	return strings.NewReplacer("SYS", sys, "USER", user, "DESC", desc).Replace(goldenConverseBody)
}

func mustEncode(t *testing.T, req llm.Request) string {
	t.Helper()
	body, err := encodeConverseBody(req, 1024, llm.ServiceTierFlex)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// long is text well past every model's minimum cacheable prefix.
var long = strings.Repeat("abcd", 5_000)

// splitModels sorts the catalogue by what its entries say about cache points.
func splitModels(t *testing.T) (none, prefixOnly, everywhere []string) {
	t.Helper()
	for _, model := range Models() {
		c, ok := Capability(model)
		switch {
		case !ok:
			t.Fatalf("%s is listed without a capability", model)
		case c.CachePointMinTokens == 0:
			if c.CachePointInMessages {
				t.Errorf("%s takes a message cache point but has no minimum", model)
			}
			none = append(none, model)
		case c.CachePointInMessages:
			everywhere = append(everywhere, model)
		default:
			prefixOnly = append(prefixOnly, model)
		}
	}
	if len(none) == 0 || len(prefixOnly) == 0 || len(everywhere) == 0 {
		t.Fatalf("catalogue split = %v / %v / %v, want every kind present", none, prefixOnly, everywhere)
	}
	return none, prefixOnly, everywhere
}

// A model Bedrock does not document cache points for gets the exact bytes it
// got before, however long its prompt is. So does an ID the catalogue does not
// hold.
func TestConverseCachePointsLeaveUnsupportedModelsByteIdentical(t *testing.T) {
	none, _, _ := splitModels(t)
	want := goldenFor(long, long, long)
	for _, model := range append(none, "anthropic.not-in-the-catalogue-v1:0", "") {
		if got := mustEncode(t, cacheRequest(model, long, long, long)); got != want {
			t.Errorf("%q: the request changed (cachePoint present: %v)", model, strings.Contains(got, "cachePoint"))
		}
	}
}

const cachePointJSON = `{"cachePoint":{"type":"default"}}`

// cachePointSections names where a body's cache points are, and fails when one
// is anywhere but last in its section.
func cachePointSections(t *testing.T, raw string) []string {
	t.Helper()
	var doc struct {
		Messages []struct {
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
		System     []json.RawMessage `json:"system"`
		ToolConfig struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"toolConfig"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	var found []string
	look := func(name string, blocks []json.RawMessage) {
		for i, b := range blocks {
			if string(b) == cachePointJSON {
				found = append(found, name)
				if i != len(blocks)-1 || i == 0 {
					t.Errorf("%s: cache point is block %d of %d, want the last after content", name, i+1, len(blocks))
				}
			}
		}
	}
	look("tools", doc.ToolConfig.Tools)
	look("system", doc.System)
	for i, m := range doc.Messages {
		if i == 0 {
			look("first message", m.Content)
		} else {
			look("later message", m.Content)
		}
	}
	if n := strings.Count(raw, `"cachePoint"`); n != len(found) || n > 4 {
		t.Errorf("%d cache points, found %v; Bedrock takes at most 4", n, found)
	}
	return found
}

// Every supporting model gets a point after the tools, the system prompt and,
// where it takes one, the first message; nothing else in the request changes.
func TestConverseCachePointsEndTheStablePrefix(t *testing.T) {
	_, prefixOnly, everywhere := splitModels(t)
	check := func(model, want string) {
		t.Helper()
		// A regional profile caches as the model behind it does.
		for _, id := range []string{model, "us." + model} {
			raw := mustEncode(t, cacheRequest(id, long, long, long))
			if got := strings.Join(cachePointSections(t, raw), ","); got != want {
				t.Errorf("%s: cache points at %q, want %q", id, got, want)
			}
			if strings.ReplaceAll(raw, ","+cachePointJSON, "") != goldenFor(long, long, long) {
				t.Errorf("%s: more than the cache points changed", id)
			}
		}
	}
	for _, model := range prefixOnly {
		check(model, "tools,system")
	}
	for _, model := range everywhere {
		check(model, "tools,system,first message")
	}
}

// The minimum counts the whole prefix up to a point, so a short tool list gets
// none while the message that ends the long prefix does.
func TestConverseCachePointsWaitForTheMinimumPrefix(t *testing.T) {
	_, prefixOnly, everywhere := splitModels(t)
	for _, model := range append(prefixOnly, everywhere...) {
		if got := mustEncode(t, cacheRequest(model, "s", "u", "d")); got != goldenFor("s", "u", "d") {
			t.Errorf("%s: a prompt under the minimum changed: %s", model, got)
		}
	}
	for _, model := range everywhere {
		got := cachePointSections(t, mustEncode(t, cacheRequest(model, "s", long, "d")))
		if len(got) != 1 || got[0] != "first message" {
			t.Errorf("%s: cache points at %v, want only the first message", model, got)
		}
	}
}

// A request that offers no tool has no next request to read the cache back, so
// it does not pay for a write.
func TestConverseCachePointsNeedAFollowingRequest(t *testing.T) {
	_, _, everywhere := splitModels(t)
	for _, model := range everywhere {
		noTools := cacheRequest(model, long, long, long)
		noTools.Tools = nil
		forbidden := cacheRequest(model, long, long, long)
		forbidden.NoToolCalls = true
		for name, req := range map[string]llm.Request{"no tools": noTools, "tool calls forbidden": forbidden} {
			if got := cachePointSections(t, mustEncode(t, req)); len(got) != 0 {
				t.Errorf("%s, %s: cache points at %v, want none", model, name, got)
			}
		}
		blank := cacheRequest(model, long, long, long)
		blank.Messages[0].Content = append(blank.Messages[0].Content, llm.TextBlock{Text: " "})
		if got := strings.Join(cachePointSections(t, mustEncode(t, blank)), ","); got != "tools,system" {
			t.Errorf("%s: cache points at %q after a blank block, want tools,system", model, got)
		}
	}
}

// Cache writes and reads come back in the usage and are charged at their own
// rates, for every model that is sent cache points and has flex prices.
func TestConverseCacheTokensAreCountedAndCharged(t *testing.T) {
	_, prefixOnly, everywhere := splitModels(t)
	priced := 0
	for _, model := range append(prefixOnly, everywhere...) {
		prices, ok := PriceOf(model)
		if !ok {
			t.Errorf("%s: no prices, so its cache tokens could not be charged", model)
			continue
		}
		rates, err := prices.RatesForTier(llm.ServiceTierFlex, 0)
		if err != nil {
			continue // not sold on flex, so not sent through Converse
		}
		priced++
		usages := []string{
			`{"usage":{"inputTokens":7,"outputTokens":40,"cacheReadInputTokens":0,"cacheWriteInputTokens":5000},"serviceTier":{"type":"flex"}}`,
			`{"usage":{"inputTokens":300,"outputTokens":60,"cacheReadInputTokens":5000,"cacheWriteInputTokens":0},"serviceTier":{"type":"flex"}}`,
		}
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			usage := usages[min(len(bodies), len(usages)-1)]
			bodies = append(bodies, string(raw))
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			for _, f := range [][2]string{
				{"messageStart", `{"role":"assistant"}`},
				{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"ok"}}`},
				{"messageStop", `{"stopReason":"end_turn"}`},
				{"metadata", usage},
			} {
				_, _ = w.Write(encodeEventStreamFrameWithHeaders(map[string]string{
					":message-type": "event", ":event-type": f[0], ":content-type": "application/json",
				}, []byte(f[1])))
			}
		}))
		ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.json"), 10_000_000_000)
		if err != nil {
			t.Fatal(err)
		}
		metered := &budget.Provider{Ledger: ledger, Inner: New(Config{
			Region: "us-east-1", Endpoint: srv.URL, AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret-example-key", HTTPClient: srv.Client(),
		}, nil)}

		want := []struct {
			in, read, write int
			cost            int64
		}{
			{5007, 0, 5000, 7*rates.Input + 5000*rates.CacheWrite + 40*rates.Output},
			{5300, 5000, 0, 300*rates.Input + 5000*rates.CacheRead + 60*rates.Output},
		}
		var spent int64
		for i, w := range want {
			req := cacheRequest(model, long, long, long)
			req.ServiceTier = llm.ServiceTierFlex
			got := drainUsage(t, metered, req)
			if got.InputTokens != w.in || got.CacheReadTokens != w.read || got.CacheWriteTokens != w.write {
				t.Errorf("%s call %d: usage %+v, want input %d read %d write %d", model, i+1, got, w.in, w.read, w.write)
			}
			snap, err := ledger.Snapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			spent += w.cost
			if snap.SpentNanoUSD != spent {
				t.Errorf("%s call %d: settled %d nano-USD, want %d", model, i+1, snap.SpentNanoUSD, spent)
			}
		}
		if len(bodies) != 2 || !strings.Contains(bodies[0], cachePointJSON) {
			t.Errorf("%s: the calls sent no cache point", model)
		}
		srv.Close()
	}
	if priced == 0 {
		t.Fatal("no model with cache points has flex prices; the test charged nothing")
	}
}

func drainUsage(t *testing.T, p llm.Provider, req llm.Request) llm.Usage {
	t.Helper()
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatal(err)
	}
	return resp.Usage
}

// Requests that share the start of their first message get a point there,
// with tools or without, and never more than Bedrock's four.
func TestConverseCachePointEndsASharedPrefix(t *testing.T) {
	_, _, everywhere := splitModels(t)
	const model = "anthropic.claude-opus-5-5"
	if !slices.Contains(everywhere, model) {
		t.Fatalf("%s takes no point in messages", model)
	}
	request := func(n int, shared string, tools bool) llm.Request {
		req := cacheRequest(model, long, long, shared)
		req.Messages = []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: shared}, llm.TextBlock{Text: "who"}}}}
		req.CachePrefixBlocks = n
		if !tools {
			req.Tools = nil
		}
		return req
	}
	points := func(raw string) (total int, afterShared bool) {
		return strings.Count(raw, `"cachePoint"`), strings.Contains(raw, cachePointJSON+`,{"text":"who"}`)
	}
	for name, tc := range map[string]struct {
		req    llm.Request
		total  int
		shared bool
	}{
		"with tools":         {request(1, long, true), 4, true},
		"without tools":      {request(1, long, false), 1, true},
		"nothing shared":     {request(0, long, false), 0, false},
		"every block shared": {request(2, long, false), 0, false},
		"too short to cache": {func() llm.Request { r := request(1, "x", false); r.System = ""; return r }(), 0, false},
	} {
		if total, shared := points(mustEncode(t, tc.req)); total != tc.total || shared != tc.shared {
			t.Errorf("%s: %d point(s), after the shared block %v; want %d and %v", name, total, shared, tc.total, tc.shared)
		}
	}
}
