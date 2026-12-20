package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
)

func sampleCodingTools() []llm.ToolSchema {
	return []llm.ToolSchema{
		{
			Name:        "read_file",
			Description: "Read a file from disk",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string"},
					"start_line": {"type": "integer"},
					"end_line": {"type": "integer"}
				},
				"required": ["path"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "run_command",
			Description: "Run a shell command",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"cmd": {"type": "string"},
					"mode": {"type": "string", "enum": ["fast", "full"]},
					"dry_run": {"type": "boolean"},
					"args": {"type": "array", "items": {"type": "string"}}
				},
				"required": ["cmd"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "list_files",
			Description: "List files with all optional parameters",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"dir": {"type": "string"},
					"recursive": {"type": "boolean"}
				},
				"additionalProperties": false
			}`),
		},
	}
}

func TestConstrainedToolsRuntimeDispatch(t *testing.T) {
	tools := sampleCodingTools()

	cases := []struct {
		name        string
		env         string
		runtime     Runtime
		noToolCalls bool
		tools       []llm.ToolSchema
		wantField   string // "grammar", "guided_json", or ""
	}{
		{
			name:      "llama.cpp with flag unset omits constraints",
			env:       "",
			runtime:   RuntimeLlamaCPP,
			tools:     tools,
			wantField: "",
		},
		{
			// When opted in on a discovered llama.cpp server, the adapter
			// routes into text-fallback mode, omits wire tools, and attaches
			// the compiled CRANE grammar.
			name:      "llama.cpp with flag enabled routes to text fallback and attaches grammar",
			env:       "1",
			runtime:   RuntimeLlamaCPP,
			tools:     tools,
			wantField: "grammar",
		},
		{
			name:        "llama.cpp with NoToolCalls omits grammar",
			env:         "1",
			runtime:     RuntimeLlamaCPP,
			noToolCalls: true,
			tools:       tools,
			wantField:   "",
		},
		{
			name:      "llama.cpp with zero tools omits grammar",
			env:       "1",
			runtime:   RuntimeLlamaCPP,
			tools:     nil,
			wantField: "",
		},
		{
			name:      "vLLM with flag unset omits constraints",
			env:       "",
			runtime:   RuntimeVLLM,
			tools:     tools,
			wantField: "",
		},
		{
			// The vLLM arm is refused: the request goes out as the baseline.
			name:      "vLLM with flag enabled sends the baseline request",
			env:       "1",
			runtime:   RuntimeVLLM,
			tools:     tools,
			wantField: "",
		},
		{
			name:      "Ollama with flag enabled omits constraints",
			env:       "1",
			runtime:   RuntimeOllama,
			tools:     tools,
			wantField: "",
		},
		{
			name:      "LM Studio with flag enabled omits constraints",
			env:       "1",
			runtime:   RuntimeLMStudio,
			tools:     tools,
			wantField: "",
		},
		{
			name:      "unidentified runtime with flag enabled omits constraints",
			env:       "1",
			runtime:   RuntimeUnidentified,
			tools:     tools,
			wantField: "",
		},
		{
			name:      "unknown/unprobed runtime with flag enabled omits constraints",
			env:       "1",
			runtime:   "",
			tools:     tools,
			wantField: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ConstrainedToolsEnvVar, tc.env)

			var capturedBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					if tc.runtime == RuntimeVLLM {
						_, _ = w.Write([]byte(`{"data":[{"id":"test-model","max_model_len":32768}]}`))
					} else {
						_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
					}
				case "/props":
					if tc.runtime == RuntimeLlamaCPP {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
						return
					}
					http.NotFound(w, r)
				case "/api/show":
					if tc.runtime == RuntimeOllama {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"model_info":{"qwen2.context_length":32768},"capabilities":["completion","tools"]}`))
						return
					}
					http.NotFound(w, r)
				case "/v1/chat/completions":
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					_ = json.Unmarshal(raw, &capturedBody)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cfg := Config{
				BaseURL:       srv.URL + "/v1",
				SupportsTools: true,
			}
			if tc.runtime == "" {
				// Simulate unprobed/unknown runtime.
				cfg.AssumeModelServed = true
			}
			adapter := New(cfg, nil)
			if tc.runtime == RuntimeLMStudio || tc.runtime == RuntimeUnidentified {
				adapter.cacheRuntime(tc.runtime, Dimensions{}, false)
			}

			stream, err := adapter.Stream(context.Background(), llm.Request{
				Model:       "test-model",
				Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
				Tools:       tc.tools,
				NoToolCalls: tc.noToolCalls,
			})
			if err != nil {
				t.Fatalf("Stream failed: %v", err)
			}
			for {
				if _, err := stream.Next(); err != nil {
					break
				}
			}
			_ = stream.Close()

			_, hasGrammar := capturedBody["grammar"]
			_, hasGuided := capturedBody["guided_json"]
			_, hasRespFmt := capturedBody["response_format"]
			_, hasTools := capturedBody["tools"]

			switch tc.wantField {
			case "grammar":
				if !hasGrammar {
					t.Errorf("expected grammar field on wire request, got keys: %v", mapKeys(capturedBody))
				}
				if hasTools {
					t.Errorf("grammar must never accompany wire tools: %v", mapKeys(capturedBody))
				}
				if hasGuided || hasRespFmt {
					t.Errorf("unexpected vLLM/response_format fields alongside grammar: %v", mapKeys(capturedBody))
				}
			case "guided_json":
				if !hasGuided {
					t.Errorf("expected guided_json field on wire request, got keys: %v", mapKeys(capturedBody))
				}
				if hasGrammar || hasRespFmt {
					t.Errorf("unexpected grammar/response_format fields alongside guided_json: %v", mapKeys(capturedBody))
				}
			default:
				if hasGrammar || hasGuided || hasRespFmt {
					t.Errorf("expected no constrained-decoding fields, got grammar=%v guided_json=%v response_format=%v",
						hasGrammar, hasGuided, hasRespFmt)
				}
				if tc.runtime == RuntimeLlamaCPP && tc.env == "" && len(tc.tools) > 0 && !tc.noToolCalls && !hasTools {
					t.Errorf("llama.cpp with flag unset should keep native wire tools; keys: %v", mapKeys(capturedBody))
				}
			}
		})
	}
}

func TestCRANEGrammarMatchesValidAndRejectsMalformed(t *testing.T) {
	tools := sampleCodingTools()
	grammarText, err := compileLlamaCPPGrammar(tools, false)
	if err != nil {
		t.Fatalf("compileLlamaCPPGrammar failed: %v", err)
	}
	g, err := parseGBNF(grammarText)
	if err != nil {
		t.Fatalf("generated GBNF failed to parse: %v\ngrammar:\n%s", err, grammarText)
	}

	validCases := []struct {
		name  string
		input string
	}{
		{
			name:  "unconstrained think with broken json and tool_call mention then valid read_file",
			input: "<think>Let me inspect {broken: json and maybe <tool_call> ideas first.\nOkay, I'll read main.go.</think>\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"main.go\", \"end_line\": 40, \"start_line\": 1}}\n</tool_call>",
		},
		{
			name:  "valid read_file without think block",
			input: `<tool_call>{"name":"read_file","arguments":{"path":"go.mod"}}</tool_call>`,
		},
		{
			name:  "multiple valid tool calls after think block",
			input: "<think>Check files and run tests.</think>\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"main.go\"}}\n</tool_call>\n<tool_call>\n{\"name\": \"run_command\", \"arguments\": {\"cmd\": \"go test\", \"args\": [\"./...\"], \"dry_run\": false, \"mode\": \"fast\"}}\n</tool_call>",
		},
		{
			name:  "all-optional tool call with empty arguments object",
			input: `<tool_call>{"name":"list_files","arguments":{}}</tool_call>`,
		},
		{
			name:  "all-optional tool call with second optional field only",
			input: `<tool_call>{"name":"list_files","arguments":{"recursive":true}}</tool_call>`,
		},
		{
			name:  "all-optional tool call with both optional fields",
			input: `<tool_call>{"name":"list_files","arguments":{"dir":"src","recursive":false}}</tool_call>`,
		},
		{
			name:  "think block followed by plain final text answer",
			input: "<think>Everything passed.</think>\nAll unit tests are green and the bug is fixed.",
		},
	}

	for _, tc := range validCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			if !g.matches(tc.input) {
				t.Errorf("expected generated CRANE GBNF to ACCEPT input:\n%s", tc.input)
			}
		})
	}

	invalidCases := []struct {
		name  string
		input string
	}{
		{
			name:  "invalid tool name not offered",
			input: `<think>Try unknown tool.</think><tool_call>{"name":"delete_everything","arguments":{}}</tool_call>`,
		},
		{
			name:  "broken JSON missing closing brace",
			input: `<think>Oops.</think><tool_call>{"name":"read_file","arguments":{"path":"main.go"}</tool_call>`,
		},
		{
			name:  "broken JSON unquoted key",
			input: `<tool_call>{name:"read_file",arguments:{path:"main.go"}}</tool_call>`,
		},
		{
			name:  "missing required argument path",
			input: `<tool_call>{"name":"read_file","arguments":{"start_line":1}}</tool_call>`,
		},
		{
			name:  "wrong argument type string for integer",
			input: `<tool_call>{"name":"read_file","arguments":{"path":"main.go","start_line":"ten"}}</tool_call>`,
		},
		{
			name:  "invalid enum value",
			input: `<tool_call>{"name":"run_command","arguments":{"cmd":"go test","mode":"turbo"}}</tool_call>`,
		},
		{
			name:  "disallowed additional property",
			input: `<tool_call>{"name":"read_file","arguments":{"path":"main.go","extra":true}}</tool_call>`,
		},
		{
			name:  "unclosed tool_call tag",
			input: `<think>Almost.</think><tool_call>{"name":"read_file","arguments":{"path":"main.go"}}`,
		},
	}

	for _, tc := range invalidCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if g.matches(tc.input) {
				t.Errorf("expected generated CRANE GBNF to REJECT input:\n%s", tc.input)
			}
		})
	}
}

func TestCRANEGrammarAssumeReasoningPrefill(t *testing.T) {
	tools := sampleCodingTools()
	grammarText, err := compileLlamaCPPGrammar(tools, true)
	if err != nil {
		t.Fatalf("compileLlamaCPPGrammar(prefill=true) failed: %v", err)
	}
	g, err := parseGBNF(grammarText)
	if err != nil {
		t.Fatalf("parseGBNF failed: %v", err)
	}
	input := "I am already inside the prefilled think tag, so no opening tag.</think>\n<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}</tool_call>"
	if !g.matches(input) {
		t.Errorf("expected prefill CRANE GBNF to accept prefilled think continuation:\n%s", input)
	}
}

func TestConstrainedToolCacheReusesCompiledOutput(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	cache := newConstraintCache()
	adapter := New(Config{SupportsTools: true}, nil)
	adapter.constrainedCache = cache
	adapter.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)

	tools := sampleCodingTools()
	req1 := llm.Request{Model: "m", Tools: tools}
	adapter.applyConstrainedTools(&req1, openaicompat.ToolModeTextFallback)
	if req1.Grammar == "" {
		t.Fatal("expected compiled grammar on first call")
	}
	if cache.compilations != 1 {
		t.Fatalf("compilations = %d, want 1", cache.compilations)
	}

	req2 := llm.Request{Model: "m", Tools: tools}
	adapter.applyConstrainedTools(&req2, openaicompat.ToolModeTextFallback)
	if req2.Grammar != req1.Grammar {
		t.Fatal("cached grammar differed from first call")
	}
	if cache.compilations != 1 {
		t.Fatalf("expected cache hit; compilations = %d, want 1", cache.compilations)
	}

	// Changing the offered tool set must trigger a new compilation.
	req3 := llm.Request{Model: "m", Tools: tools[:1]}
	adapter.applyConstrainedTools(&req3, openaicompat.ToolModeTextFallback)
	if req3.Grammar == "" || req3.Grammar == req1.Grammar {
		t.Fatal("expected distinct grammar for narrowed tool set")
	}
	if cache.compilations != 2 {
		t.Fatalf("compilations = %d, want 2", cache.compilations)
	}
}

func TestUnsupportedSchemaFallsBackCleanlyToBaselineRecovery(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")

	unsupportedTools := []llm.ToolSchema{
		{
			Name:        "complex_tool",
			Description: "Uses unsupported $ref keyword",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/foo"}}}`),
		},
	}

	for _, rt := range []Runtime{RuntimeLlamaCPP, RuntimeVLLM} {
		t.Run(string(rt), func(t *testing.T) {
			adapter := New(Config{SupportsTools: true}, nil)
			adapter.cacheRuntime(rt, Dimensions{}, false)

			req := llm.Request{
				Model: "m",
				Tools: unsupportedTools,
			}
			adapter.applyConstrainedTools(&req, openaicompat.ToolModeTextFallback)
			if req.Grammar != "" || len(req.GuidedJSON) > 0 || req.ResponseFormat != nil {
				t.Fatalf("expected clean fallback with no constraints for unsupported schema on %s", rt)
			}

			// Verify baseline RecoverFromText still recovers valid tool calls
			// cleanly when constrained decoding falls back.
			assistantText := "<think>Thinking freely.</think>\n<tool_call>\n{\"name\": \"complex_tool\", \"arguments\": {\"x\": \"ok\"}}\n</tool_call>"
			rec := openaicompat.RecoverFromText(assistantText, unsupportedTools, false)
			if len(rec.Calls) != 1 || rec.Calls[0].Name != "complex_tool" {
				t.Fatalf("baseline RecoverFromText failed after fallback: %+v", rec)
			}
			if rec.Reasoning != "Thinking freely." {
				t.Errorf("reasoning = %q, want %q", rec.Reasoning, "Thinking freely.")
			}
		})
	}

	// Complexity bound: > maxConstrainedTools must fall back cleanly.
	manyTools := make([]llm.ToolSchema, maxConstrainedTools+1)
	for i := range manyTools {
		manyTools[i] = llm.ToolSchema{
			Name:        fmt.Sprintf("tool_%d", i),
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		}
	}
	if _, err := compileLlamaCPPGrammar(manyTools, false); err == nil {
		t.Error("expected complexity limit error for too many tools in GBNF compiler")
	}
	if _, err := compileVLLMGuidedJSON(manyTools); err == nil {
		t.Error("expected complexity limit error for too many tools in vLLM compiler")
	}
}

func BenchmarkCompileLlamaCPPGrammar(b *testing.B) {
	tools := sampleCodingTools()
	b.ResetTimer()
	for range b.N {
		g, err := compileLlamaCPPGrammar(tools, false)
		if err != nil || g == "" {
			b.Fatalf("compile failed: %v", err)
		}
	}
}

func BenchmarkCompileVLLMGuidedJSON(b *testing.B) {
	tools := sampleCodingTools()
	b.ResetTimer()
	for range b.N {
		gj, err := compileVLLMGuidedJSON(tools)
		if err != nil || len(gj) == 0 {
			b.Fatalf("compile failed: %v", err)
		}
	}
}

func BenchmarkConstraintCacheHit(b *testing.B) {
	tools := sampleCodingTools()
	cache := newConstraintCache()
	_ = cache.getOrCompile(RuntimeLlamaCPP, false, tools)
	b.ResetTimer()
	for range b.N {
		res := cache.getOrCompile(RuntimeLlamaCPP, false, tools)
		if res.err != nil || res.grammar == "" {
			b.Fatalf("cache hit failed: %v", res.err)
		}
	}
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// --- Minimal GBNF parser & backtracking matcher for grammar unit tests ---

type gbnfGrammar struct {
	rules map[string]gbnfExpr
}

type gbnfExpr interface {
	match(g *gbnfGrammar, s string, pos int, cont func(int) bool) bool
}

type gbnfSeq struct{ items []gbnfExpr }
type gbnfAlt struct{ alts []gbnfExpr }
type gbnfLit struct{ val string }
type gbnfRef struct{ name string }
type gbnfRep struct {
	inner gbnfExpr
	min   int
	max   int // -1 = unbounded
}
type gbnfCharClass struct {
	neg    bool
	ranges [][2]rune
}

func (e gbnfSeq) match(g *gbnfGrammar, s string, pos int, cont func(int) bool) bool {
	var step func(idx, p int) bool
	step = func(idx, p int) bool {
		if idx == len(e.items) {
			return cont(p)
		}
		return e.items[idx].match(g, s, p, func(next int) bool {
			return step(idx+1, next)
		})
	}
	return step(0, pos)
}

func (e gbnfAlt) match(g *gbnfGrammar, s string, pos int, cont func(int) bool) bool {
	for _, a := range e.alts {
		if a.match(g, s, pos, cont) {
			return true
		}
	}
	return false
}

func (e gbnfLit) match(_ *gbnfGrammar, s string, pos int, cont func(int) bool) bool {
	if strings.HasPrefix(s[pos:], e.val) {
		return cont(pos + len(e.val))
	}
	return false
}

func (e gbnfRef) match(g *gbnfGrammar, s string, pos int, cont func(int) bool) bool {
	target, ok := g.rules[e.name]
	if !ok {
		return false
	}
	return target.match(g, s, pos, cont)
}

func (e gbnfRep) match(g *gbnfGrammar, s string, pos int, cont func(int) bool) bool {
	var step func(count, p int) bool
	step = func(count, p int) bool {
		if e.max == -1 || count < e.max {
			if e.inner.match(g, s, p, func(next int) bool {
				if next == p {
					return false
				}
				return step(count+1, next)
			}) {
				return true
			}
		}
		if count >= e.min {
			return cont(p)
		}
		return false
	}
	return step(0, pos)
}

func (e gbnfCharClass) match(_ *gbnfGrammar, s string, pos int, cont func(int) bool) bool {
	if pos >= len(s) {
		return false
	}
	r, size := utf8.DecodeRuneInString(s[pos:])
	hit := false
	for _, rng := range e.ranges {
		if r >= rng[0] && r <= rng[1] {
			hit = true
			break
		}
	}
	if e.neg {
		hit = !hit
	}
	if !hit {
		return false
	}
	return cont(pos + size)
}

func (g *gbnfGrammar) matches(input string) bool {
	root, ok := g.rules["root"]
	if !ok {
		return false
	}
	return root.match(g, input, 0, func(end int) bool {
		return end == len(input)
	})
}

func parseGBNF(src string) (*gbnfGrammar, error) {
	rules := make(map[string]gbnfExpr)
	for _, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "::=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid GBNF rule: %q", line)
		}
		name := strings.TrimSpace(parts[0])
		p := &gbnfParser{s: strings.TrimSpace(parts[1])}
		expr, err := p.parseAlt()
		if err != nil {
			return nil, fmt.Errorf("rule %s: %w", name, err)
		}
		p.skipWS()
		if p.pos != len(p.s) {
			return nil, fmt.Errorf("rule %s: trailing tokens %q", name, p.s[p.pos:])
		}
		rules[name] = expr
	}
	return &gbnfGrammar{rules: rules}, nil
}

type gbnfParser struct {
	s   string
	pos int
}

func (p *gbnfParser) skipWS() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *gbnfParser) parseAlt() (gbnfExpr, error) {
	first, err := p.parseSeq()
	if err != nil {
		return nil, err
	}
	alts := []gbnfExpr{first}
	for {
		p.skipWS()
		if p.pos < len(p.s) && p.s[p.pos] == '|' {
			p.pos++
			next, err := p.parseSeq()
			if err != nil {
				return nil, err
			}
			alts = append(alts, next)
		} else {
			break
		}
	}
	if len(alts) == 1 {
		return alts[0], nil
	}
	return gbnfAlt{alts: alts}, nil
}

func (p *gbnfParser) parseSeq() (gbnfExpr, error) {
	var items []gbnfExpr
	for {
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] == '|' || p.s[p.pos] == ')' {
			break
		}
		atom, err := p.parseAtom()
		if err != nil {
			return nil, err
		}
		if p.pos < len(p.s) {
			switch p.s[p.pos] {
			case '?':
				p.pos++
				atom = gbnfRep{inner: atom, min: 0, max: 1}
			case '*':
				p.pos++
				atom = gbnfRep{inner: atom, min: 0, max: -1}
			case '+':
				p.pos++
				atom = gbnfRep{inner: atom, min: 1, max: -1}
			}
		}
		items = append(items, atom)
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return gbnfSeq{items: items}, nil
}

func (p *gbnfParser) parseAtom() (gbnfExpr, error) {
	p.skipWS()
	if p.pos >= len(p.s) {
		return nil, fmt.Errorf("unexpected end of expression")
	}
	switch p.s[p.pos] {
	case '(':
		p.pos++
		inner, err := p.parseAlt()
		if err != nil {
			return nil, err
		}
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return nil, fmt.Errorf("missing ')' at %d", p.pos)
		}
		p.pos++
		return inner, nil
	case '"':
		return p.parseLiteral()
	case '[':
		return p.parseCharClass()
	default:
		start := p.pos
		for p.pos < len(p.s) && isIdentChar(p.s[p.pos]) {
			p.pos++
		}
		if p.pos == start {
			return nil, fmt.Errorf("unexpected char %q at %d", p.s[p.pos], p.pos)
		}
		return gbnfRef{name: p.s[start:p.pos]}, nil
	}
}

func (p *gbnfParser) parseLiteral() (gbnfExpr, error) {
	p.pos++ // skip opening '"'
	var sb strings.Builder
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == '"' {
			p.pos++
			return gbnfLit{val: sb.String()}, nil
		}
		if c == '\\' {
			r, err := p.parseEscape()
			if err != nil {
				return nil, err
			}
			sb.WriteRune(r)
			continue
		}
		r, size := utf8.DecodeRuneInString(p.s[p.pos:])
		sb.WriteRune(r)
		p.pos += size
	}
	return nil, fmt.Errorf("unterminated string literal")
}

func (p *gbnfParser) parseCharClass() (gbnfExpr, error) {
	p.pos++ // skip '['
	neg := false
	if p.pos < len(p.s) && p.s[p.pos] == '^' {
		neg = true
		p.pos++
	}
	var ranges [][2]rune
	for p.pos < len(p.s) && p.s[p.pos] != ']' {
		lo, err := p.parseClassRune()
		if err != nil {
			return nil, err
		}
		if p.pos+1 < len(p.s) && p.s[p.pos] == '-' && p.s[p.pos+1] != ']' {
			p.pos++
			hi, err := p.parseClassRune()
			if err != nil {
				return nil, err
			}
			ranges = append(ranges, [2]rune{lo, hi})
		} else {
			ranges = append(ranges, [2]rune{lo, lo})
		}
	}
	if p.pos >= len(p.s) || p.s[p.pos] != ']' {
		return nil, fmt.Errorf("unterminated char class")
	}
	p.pos++
	return gbnfCharClass{neg: neg, ranges: ranges}, nil
}

func (p *gbnfParser) parseClassRune() (rune, error) {
	if p.s[p.pos] == '\\' {
		return p.parseEscape()
	}
	r, size := utf8.DecodeRuneInString(p.s[p.pos:])
	p.pos += size
	return r, nil
}

func (p *gbnfParser) parseEscape() (rune, error) {
	p.pos++ // skip '\'
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("unterminated escape")
	}
	c := p.s[p.pos]
	p.pos++
	switch c {
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	case '"':
		return '"', nil
	case '\\':
		return '\\', nil
	case 'x':
		if p.pos+2 > len(p.s) {
			return 0, fmt.Errorf("short \\x escape")
		}
		v, err := strconv.ParseInt(p.s[p.pos:p.pos+2], 16, 32)
		if err != nil {
			return 0, err
		}
		p.pos += 2
		return rune(v), nil
	default:
		return rune(c), nil
	}
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
}

// TestConstrainedToolsSwitchIsTheExperimentName pins the switch's name: the
// experiment contract reads MANVI_EXP_LOCAL_CONSTRAINED_TOOLS, and the
// prototype's unprefixed name must not turn the experiment on.
func TestConstrainedToolsSwitchIsTheExperimentName(t *testing.T) {
	t.Setenv("MANVI_EXP_LOCAL_CONSTRAINED_TOOLS", "")
	t.Setenv("MANVI_LOCAL_CONSTRAINED_TOOLS", "1")
	if localConstrainedToolsEnabled() {
		t.Fatal("the unprefixed MANVI_LOCAL_CONSTRAINED_TOOLS enabled the experiment; only MANVI_EXP_LOCAL_CONSTRAINED_TOOLS may")
	}
	for _, v := range []string{"1", "true", "TRUE", "yes", "on"} {
		t.Setenv("MANVI_EXP_LOCAL_CONSTRAINED_TOOLS", v)
		if !localConstrainedToolsEnabled() {
			t.Errorf("MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=%q did not enable the experiment", v)
		}
	}
	for _, v := range []string{"", "0", "false", "off", "2"} {
		t.Setenv("MANVI_EXP_LOCAL_CONSTRAINED_TOOLS", v)
		if localConstrainedToolsEnabled() {
			t.Errorf("MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=%q enabled the experiment; it is default-off", v)
		}
	}
}

// TestConstrainedSchemaDecodingIsJSONv2 pins the encoding/json/v2 behaviour
// the compilers rely on: a schema with a duplicate member name falls back
// instead of being lowered from the last duplicate, and a const literal is
// held to the plain text a model emits, not v1's HTML-escaped \u003c form.
func TestConstrainedSchemaDecodingIsJSONv2(t *testing.T) {
	dup := []llm.ToolSchema{{
		Name:        "dup",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}},"type":"object"}`),
	}}
	if _, err := compileLlamaCPPGrammar(dup, false); err == nil {
		t.Error("compileLlamaCPPGrammar accepted an input_schema with a duplicate member name")
	}
	if _, err := compileVLLMGuidedJSON(dup); err == nil {
		t.Error("compileVLLMGuidedJSON accepted an input_schema with a duplicate member name")
	}

	tag := []llm.ToolSchema{{
		Name:        "tag",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"t":{"const":"<a&b>"}},"required":["t"]}`),
	}}
	grammarText, err := compileLlamaCPPGrammar(tag, false)
	if err != nil {
		t.Fatalf("compileLlamaCPPGrammar: %v", err)
	}
	if !strings.Contains(grammarText, `"\"<a&b>\""`) {
		t.Errorf("const literal was not emitted unescaped; grammar:\n%s", grammarText)
	}
	g, err := parseGBNF(grammarText)
	if err != nil {
		t.Fatalf("parseGBNF: %v", err)
	}
	if !g.matches("<tool_call>{\"name\":\"tag\",\"arguments\":{\"t\":\"<a&b>\"}}</tool_call>") {
		t.Error("grammar rejected the plain const value a model would emit")
	}

	// Map keys must come out sorted on every call (v2 does not sort them by
	// default), so the compiled body is byte-identical across compilations.
	first, err := compileVLLMGuidedJSON(sampleCodingTools())
	if err != nil {
		t.Fatalf("compileVLLMGuidedJSON: %v", err)
	}
	for range 20 {
		again, err := compileVLLMGuidedJSON(sampleCodingTools())
		if err != nil {
			t.Fatalf("compileVLLMGuidedJSON: %v", err)
		}
		if string(again) != string(first) {
			t.Fatalf("guided_json is not deterministic:\n%s\n%s", first, again)
		}
	}
}

// TestConstrainedGrammarRidesTextFallback exercises real /v1/models and /props
// runtime discovery against a mock llama.cpp server (without manually injecting
// CapabilitiesKnown or cacheRuntime): when MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1,
// the adapter discovers RuntimeLlamaCPP, routes to ToolModeTextFallback (no
// wire "tools"), and attaches the compiled CRANE grammar; when unset, it keeps
// native wire "tools" and no grammar.
func TestConstrainedGrammarRidesTextFallback(t *testing.T) {
	var captured map[string]any
	var propsCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
		case "/props":
			propsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			captured = nil
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	req := llm.Request{
		Model:    "test-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
		Tools:    sampleCodingTools(),
	}

	// Flag enabled: real /props discovery routes to text-fallback + grammar.
	t.Setenv(ConstrainedToolsEnvVar, "1")
	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	resp := settle(t, a, req)
	if propsCalls.Load() == 0 {
		t.Fatal("expected real /props discovery probe against llama.cpp server")
	}
	if _, ok := captured["tools"]; ok {
		t.Fatalf("text-fallback request carried wire tools: %v", mapKeys(captured))
	}
	g, ok := captured["grammar"].(string)
	if !ok || !strings.Contains(g, "tool-call-body ::=") {
		t.Fatalf("text-fallback request carried no CRANE grammar; keys: %v", mapKeys(captured))
	}
	if resp.Decoding.ConstrainedToolsSkipped != "" {
		t.Fatalf("expected clean constrained request, got skip reason %q", resp.Decoding.ConstrainedToolsSkipped)
	}
	// Native-capable llama.cpp models keep RequiresTextOnlyToolHistory false so
	// callers preserve structured ToolCallBlock/ToolResultBlock entries until
	// openaicompat encodes the wire request in ToolModeTextFallback.
	if a.RequiresTextOnlyToolHistory(context.Background(), "test-model") {
		t.Fatal("RequiresTextOnlyToolHistory() = true for native-capable llama.cpp adapter; constrained tool history is lowered at wire serialization")
	}

	// Flag disabled: baseline native wire tools and no grammar.
	t.Setenv(ConstrainedToolsEnvVar, "")
	b := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	respOff := settle(t, b, req)
	if _, ok := captured["tools"]; !ok {
		t.Fatalf("flag-off request omitted native wire tools; keys: %v", mapKeys(captured))
	}
	if _, ok := captured["grammar"]; ok {
		t.Fatalf("flag-off request unexpectedly carried grammar; keys: %v", mapKeys(captured))
	}
	if respOff.Decoding.ConstrainedToolsSkipped != "" {
		t.Fatalf("flag-off request reported skip reason %q", respOff.Decoding.ConstrainedToolsSkipped)
	}
	if b.RequiresTextOnlyToolHistory(context.Background(), "test-model") {
		t.Fatal("RequiresTextOnlyToolHistory() = true when flag is unset on llama.cpp")
	}
}

// TestCRANEGrammarTagEscapesAreClosedAsAClass pins the free-text rules. The
// prototype's plain-text rule let each negated class consume "<", so a "<"
// could hide the start of a real tag: "<<tool_call>" and "<t<tool_call>"
// smuggled an unchecked tool call through as plain text, and "<</think>"
// could not close a reasoning span. Checked with this file's backtracking
// GBNF matcher (parseGBNF/matches), not a real llama.cpp grammar engine.
func TestCRANEGrammarTagEscapesAreClosedAsAClass(t *testing.T) {
	for _, prefill := range []bool{false, true} {
		grammarText, err := compileLlamaCPPGrammar(sampleCodingTools(), prefill)
		if err != nil {
			t.Fatalf("compileLlamaCPPGrammar(prefill=%v): %v", prefill, err)
		}
		g, err := parseGBNF(grammarText)
		if err != nil {
			t.Fatalf("parseGBNF: %v\n%s", err, grammarText)
		}
		open := "<think>"
		if prefill {
			open = ""
		}
		bad := `<tool_call>{"name":"not_offered","arguments":{}}</tool_call>`
		good := `<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`
		reject := []string{
			"<" + bad,
			"<<" + bad,
			"<t" + bad,
			"<tool_cal" + bad,
			"ok <" + bad,
			"x <to<" + bad,
			"hello " + bad,
			"text <think>second reasoning span</think> more",
			"<<think>x</think>",
		}
		accept := []string{
			"a << b",
			"x < y",
			"if a<b && c>d { return }",
			"vec<T> and <tool and <tool_cal and <thinking> are text",
			"<",
			"ends with <tool_call",
			"x <t<to<too fine",
		}
		for _, body := range reject {
			in := body
			if prefill {
				in = "reasoning</think>" + body
			}
			if g.matches(in) {
				t.Errorf("prefill=%v: grammar accepted an escaped tag: %q", prefill, in)
			}
		}
		for _, body := range accept {
			in := body
			if prefill {
				in = "reasoning</think>" + body
			}
			if !g.matches(in) {
				t.Errorf("prefill=%v: grammar rejected plain text: %q", prefill, in)
			}
		}
		// A "<" just before the closing tag still closes the reasoning span,
		// and what follows it is held to the tool schemas.
		closeIn := open + "a <</think>" + good
		if !g.matches(closeIn) {
			t.Errorf("prefill=%v: \"<</think>\" did not close reasoning: %q", prefill, closeIn)
		}
		if g.matches(open + "a <</think>" + bad) {
			t.Errorf("prefill=%v: an unoffered tool after \"<</think>\" was accepted", prefill)
		}
		if !g.matches(open + "x <t<th</thin</think " + "free</think>" + good) {
			t.Errorf("prefill=%v: partial closing tags inside reasoning were rejected", prefill)
		}
	}
}

// vllmServer answers a model listing that identifies vLLM and records each
// chat request body it is sent.
func vllmServer(t *testing.T, bodies *[]map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model","max_model_len":32768}]}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			*bodies = append(*bodies, body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func settle(t *testing.T, a *Adapter, req llm.Request) llm.Response {
	t.Helper()
	stream, err := a.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); err != nil {
			break
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	return resp
}

// TestVLLMIsSentTheBaselineAndToldOnce pins the refusal of the vLLM arm: with
// the switch on, no guided_json reaches a vLLM server, and the adapter says so
// on the first response only.
func TestVLLMIsSentTheBaselineAndToldOnce(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	var bodies []map[string]any
	srv := vllmServer(t, &bodies)
	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	req := llm.Request{
		Model:    "test-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
		Tools:    sampleCodingTools(),
	}
	first := settle(t, a, req)
	second := settle(t, a, req)

	if len(bodies) != 2 {
		t.Fatalf("server saw %d chat requests, want 2", len(bodies))
	}
	for i, body := range bodies {
		for _, key := range []string{"guided_json", "grammar", "structured_outputs"} {
			if _, ok := body[key]; ok {
				t.Errorf("request %d carried %q to vLLM: %v", i, key, mapKeys(body))
			}
		}
	}
	if !strings.Contains(first.Decoding.ConstrainedToolsSkipped, "constrained decoding unsupported on vLLM") {
		t.Errorf("first response did not report the refusal: %q", first.Decoding.ConstrainedToolsSkipped)
	}
	if first.Decoding.Clean() {
		t.Error("a response that skipped the switched-on experiment reported a clean decoding")
	}
	if second.Decoding.ConstrainedToolsSkipped != "" {
		t.Errorf("second response repeated the once-per-adapter notice: %q", second.Decoding.ConstrainedToolsSkipped)
	}

	// Switched off, vLLM is the baseline and nothing is reported.
	t.Setenv(ConstrainedToolsEnvVar, "")
	b := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	if off := settle(t, b, req); off.Decoding.ConstrainedToolsSkipped != "" {
		t.Errorf("switch off still reported a skip: %q", off.Decoding.ConstrainedToolsSkipped)
	}
}

// TestSwitchedOnUnconstrainedRequestsSayWhy pins that every switched-on
// request with tools to constrain that goes out without a constraint returns
// a reason, where the prototype dropped compiled.err in silence.
func TestSwitchedOnUnconstrainedRequestsSayWhy(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	many := make([]llm.ToolSchema, maxConstrainedTools+1)
	for i := range many {
		many[i] = llm.ToolSchema{Name: fmt.Sprintf("t%d", i), InputSchema: json.RawMessage(`{"type":"object"}`)}
	}
	refSchema := []llm.ToolSchema{{Name: "r", InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/y"}}}`)}}

	cases := []struct {
		name    string
		runtime Runtime // "" = never identified
		mode    openaicompat.ToolMode
		tools   []llm.ToolSchema
		want    string
	}{
		{"unidentified runtime", "", openaicompat.ToolModeTextFallback, sampleCodingTools(), "has not been identified"},
		{"ollama", RuntimeOllama, openaicompat.ToolModeTextFallback, sampleCodingTools(), `unsupported on runtime "ollama"`},
		{"vllm", RuntimeVLLM, openaicompat.ToolModeTextFallback, sampleCodingTools(), "unsupported on vLLM"},
		{"llama.cpp native tools", RuntimeLlamaCPP, openaicompat.ToolModeNative, sampleCodingTools(), "text-prompt tool mode"},
		{"schema compile error", RuntimeLlamaCPP, openaicompat.ToolModeTextFallback, refSchema, "could not be compiled"},
		{"complexity cap", RuntimeLlamaCPP, openaicompat.ToolModeTextFallback, many, "complexity limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{SupportsTools: true}, nil)
			if tc.runtime != "" {
				a.cacheRuntime(tc.runtime, Dimensions{}, false)
			}
			req := llm.Request{Model: "m", Tools: tc.tools}
			reason := a.applyConstrainedTools(&req, tc.mode)
			if !strings.HasPrefix(reason, constrainedToolsSkipPrefix) || !strings.Contains(reason, tc.want) {
				t.Errorf("reason = %q, want it to name %q", reason, tc.want)
			}
			if req.Grammar != "" || len(req.GuidedJSON) > 0 {
				t.Errorf("an unconstrained request still carried a constraint")
			}
		})
	}

	a := New(Config{SupportsTools: true}, nil)
	a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
	ok := llm.Request{Model: "m", Tools: sampleCodingTools()}
	if reason := a.applyConstrainedTools(&ok, openaicompat.ToolModeTextFallback); reason != "" || ok.Grammar == "" {
		t.Errorf("a constrained request reported %q (grammar set: %v)", reason, ok.Grammar != "")
	}
	none := llm.Request{Model: "m", Tools: sampleCodingTools(), NoToolCalls: true}
	if reason := a.applyConstrainedTools(&none, openaicompat.ToolModeTextFallback); reason != "" {
		t.Errorf("a NoToolCalls request has nothing to constrain but reported %q", reason)
	}

	if !a.firstConstraintSkip("r1") || a.firstConstraintSkip("r1") || !a.firstConstraintSkip("r2") || a.firstConstraintSkip("") {
		t.Error("firstConstraintSkip must report each non-empty reason exactly once per adapter")
	}

	withRF := llm.Request{
		Model: "m",
		Tools: sampleCodingTools(),
		ResponseFormat: &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{
				Name:   "out",
				Strict: true,
				Schema: json.RawMessage(`{"type":"object"}`),
			},
		},
	}
	// A text-fallback tool step never sends response_format (openaicompat
	// omits it there and reports the omission), so a caller's ResponseFormat
	// does not stop the grammar being attached.
	reasonRF := a.applyConstrainedTools(&withRF, openaicompat.ToolModeTextFallback)
	if reasonRF != "" || withRF.Grammar == "" {
		t.Errorf("ResponseFormat text-fallback tool step reported %q (grammar set: %v)", reasonRF, withRF.Grammar != "")
	}
}

// TestLlamaCPPConstrainedMultiTurnToolHistoryLowering verifies that a
// multi-turn tool loop against a discovered llama.cpp server lowers prior
// ToolCallBlock and ToolResultBlock entries via PrepareHistoryFor when
// MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1, attaches grammar without wire tools,
// reuses cached discovery without extra /props probes, and respects
// cancelled/no-probe guardrails.
func TestLlamaCPPConstrainedMultiTurnToolHistoryLowering(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	turn1Text := "\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}\n</tool_call>"
	turn1Frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": turn1Text}, "finish_reason": "stop"}}})
	turn2Frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": "a.go defines package main."}, "finish_reason": "stop"}}})

	var propsCalls atomic.Int64
	var chatCalls atomic.Int64
	var turn2Body map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
		case "/props":
			propsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			n := chatCalls.Add(1)
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Simulate llama-server rejecting wire tools alongside grammar or
			// unlowered native tool roles in text-fallback mode.
			if _, hasTools := body["tools"]; hasTools {
				http.Error(w, `{"error":"Cannot use custom grammar constraints with tools."}`, http.StatusBadRequest)
				return
			}
			if _, hasGrammar := body["grammar"]; !hasGrammar {
				http.Error(w, `{"error":"expected grammar"}`, http.StatusBadRequest)
				return
			}
			if msgs, ok := body["messages"].([]any); ok {
				for _, m := range msgs {
					mm, _ := m.(map[string]any)
					if mm["role"] == "tool" || mm["tool_calls"] != nil || mm["tool_call_id"] != nil {
						http.Error(w, `{"error":"native tool roles not supported"}`, http.StatusBadRequest)
						return
					}
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", turn1Frame)
				return
			}
			turn2Body = body
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", turn2Frame)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tools := sampleCodingTools()
	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	history := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
	}

	// Turn 1.
	prepared1, _ := llm.PrepareHistoryFor(history, a, model)
	resp1 := settle(t, a, llm.Request{
		Model:    model,
		System:   "You are helpful.",
		Messages: prepared1,
		Tools:    tools,
	})
	calls := resp1.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("turn 1 calls = %+v, want 1 read_file call", calls)
	}

	// Prepare Turn 2 using cached runtime/dimensions without extra /props calls.
	propsBeforePrepare := propsCalls.Load()
	history = append(history,
		resp1.Message,
		llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{
					ToolCallID: calls[0].ID,
					Content:    []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}},
				},
			},
		},
	)
	// Native-capable llama.cpp models defer tool-history lowering to wire
	// encoding so compile-failure and grammar-rejection fallbacks keep native
	// tool roles; PrepareHistoryFor must keep ToolCallBlock/ToolResultBlock
	// structured while openaicompat lowers them on the wire in ToolModeTextFallback.
	if a.RequiresTextOnlyToolHistory(context.Background(), model) {
		t.Fatal("RequiresTextOnlyToolHistory() = true on native-capable llama.cpp model; constrained tool history is lowered at wire serialization")
	}
	prepared2, _ := llm.PrepareHistoryFor(history, a, model)
	if propsCalls.Load() != propsBeforePrepare {
		t.Fatalf("PrepareHistoryFor triggered %d extra /props probes despite cached discovery", propsCalls.Load()-propsBeforePrepare)
	}
	if len(prepared2) != 3 {
		t.Fatalf("PrepareHistoryFor returned %d messages, want 3: %+v", len(prepared2), prepared2)
	}
	if _, ok := prepared2[1].Content[0].(llm.ToolCallBlock); !ok {
		t.Fatalf("PrepareHistoryFor lowered ToolCallBlock prematurely: got %T", prepared2[1].Content[0])
	}
	if _, ok := prepared2[2].Content[0].(llm.ToolResultBlock); !ok {
		t.Fatalf("PrepareHistoryFor lowered ToolResultBlock prematurely: got %T", prepared2[2].Content[0])
	}

	// Turn 2.
	resp2 := settle(t, a, llm.Request{
		Model:    model,
		System:   "You are helpful.",
		Messages: prepared2,
		Tools:    tools,
	})
	if resp2.Message.Text() != "a.go defines package main." {
		t.Fatalf("turn 2 text = %q, want final answer", resp2.Message.Text())
	}
	if _, hasTools := turn2Body["tools"]; hasTools {
		t.Fatalf("turn 2 carried wire tools: %v", mapKeys(turn2Body))
	}
	if _, hasGrammar := turn2Body["grammar"]; !hasGrammar {
		t.Fatalf("turn 2 missing grammar: %v", mapKeys(turn2Body))
	}
	msgs, _ := turn2Body["messages"].([]any)
	var sawLoweredCall, sawLoweredResult bool
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		content, _ := mm["content"].(string)
		if mm["role"] == "assistant" && strings.Contains(content, "<tool_call>") && strings.Contains(content, "read_file") {
			sawLoweredCall = true
		}
		if mm["role"] == "user" && strings.Contains(content, "<tool_response>") && strings.Contains(content, "package main") {
			sawLoweredResult = true
		}
	}
	if !sawLoweredCall || !sawLoweredResult {
		t.Fatalf("turn 2 did not lower prior tool blocks into text: call=%v result=%v msgs=%+v", sawLoweredCall, sawLoweredResult, msgs)
	}

	// Guardrails: cancelled ctx, AssumeModelServed, and TrustDeclaredContext
	// must never issue blocking /props network probes.
	propsBeforeGuardrails := propsCalls.Load()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cold := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	if cold.RequiresTextOnlyToolHistory(cancelled, model) {
		t.Error("cancelled ctx unexpectedly returned true on cold adapter")
	}
	assumed := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, AssumeModelServed: true}, nil)
	if assumed.RequiresTextOnlyToolHistory(context.Background(), model) {
		t.Error("AssumeModelServed adapter unexpectedly returned true without cached runtime")
	}
	trusted := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, TrustDeclaredContext: true}, nil)
	if trusted.RequiresTextOnlyToolHistory(context.Background(), model) {
		t.Error("TrustDeclaredContext adapter unexpectedly returned true without cached runtime")
	}
	if propsCalls.Load() != propsBeforeGuardrails {
		t.Fatalf("guardrail checks issued %d /props network probes", propsCalls.Load()-propsBeforeGuardrails)
	}
}

// TestCRANEGrammarAllowsLeadingWhitespace verifies that leading spaces, tabs,
// and newlines before <think> and <tool_call> are accepted in both prefill
// modes while <tool_call> remains forbidden inside plain-text.
func TestCRANEGrammarAllowsLeadingWhitespace(t *testing.T) {
	goodCall := `<tool_call>{"name":"read_file","arguments":{"path":"main.go"}}</tool_call>`
	badCall := `<tool_call>{"name":"not_offered","arguments":{}}</tool_call>`

	for _, prefill := range []bool{false, true} {
		t.Run(fmt.Sprintf("prefill=%v", prefill), func(t *testing.T) {
			grammarText, err := compileLlamaCPPGrammar(sampleCodingTools(), prefill)
			if err != nil {
				t.Fatalf("compileLlamaCPPGrammar: %v", err)
			}
			g, err := parseGBNF(grammarText)
			if err != nil {
				t.Fatalf("parseGBNF: %v", err)
			}

			accept := []string{
				"\n" + goodCall,
				"  \n\t" + goodCall,
				"\n\nPlain answer after leading newlines.",
				"   Plain answer after leading spaces.",
			}
			if prefill {
				accept = append(accept,
					"\nreasoning</think>\n"+goodCall,
					"  reasoning</think>\n\nPlain answer.",
				)
			} else {
				accept = append(accept,
					"\n<think>reasoning</think>\n"+goodCall,
					"  \t\n<think>reasoning</think>\n"+goodCall,
					"\n<think>reasoning</think>\nPlain answer.",
				)
			}
			for _, in := range accept {
				if !g.matches(in) {
					t.Errorf("grammar rejected valid input with leading whitespace: %q", in)
				}
			}

			reject := []string{
				"\n" + badCall,
				"  \n" + badCall,
				"\nHello " + goodCall,
				"  Hello " + badCall,
			}
			if !prefill {
				reject = append(reject, "\n<think>reasoning</think>\nHello "+goodCall)
			}
			for _, in := range reject {
				if g.matches(in) {
					t.Errorf("grammar accepted disallowed input: %q", in)
				}
			}
		})
	}
}

// TestConstrainedGrammarWinsOverResponseFormatOnTextFallbackToolStep verifies
// that when ResponseFormat is set on a llama.cpp request with the experiment
// enabled, the opted-in text-fallback tool step carries the compiled grammar
// and omits response_format (a JSON Schema would block <tool_call> emission),
// so the two are never serialized together and nothing is reported skipped.
func TestConstrainedGrammarWinsOverResponseFormatOnTextFallbackToolStep(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	resp := settle(t, a, llm.Request{
		Model:    "test-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
		Tools:    sampleCodingTools(),
		ResponseFormat: &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{
				Name:   "reply",
				Strict: true,
				Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
			},
		},
	})

	if _, ok := captured["grammar"]; !ok {
		t.Fatalf("expected the compiled grammar on the text-fallback tool step; keys: %v", mapKeys(captured))
	}
	if _, ok := captured["response_format"]; ok {
		t.Fatalf("response_format must not be sent alongside grammar on a text-fallback tool step; keys: %v", mapKeys(captured))
	}
	if _, ok := captured["tools"]; ok {
		t.Fatalf("grammar must never accompany wire tools; keys: %v", mapKeys(captured))
	}
	if resp.Decoding.ConstrainedToolsSkipped != "" {
		t.Fatalf("ConstrainedToolsSkipped = %q, want empty: the grammar was applied", resp.Decoding.ConstrainedToolsSkipped)
	}
	if !strings.Contains(resp.Decoding.ResponseFormatOmitted, "response_format omitted") || resp.Decoding.Clean() {
		t.Fatalf("Decoding = %+v, want the omitted response_format reported", resp.Decoding)
	}
}

// TestCombinatorSiblingValidationRejectsAndFallsBack verifies that
// validateSchemaNode rejects schemas combining anyOf and oneOf together or
// combining either combinator with sibling constraint keywords, returning
// errUnsupportedSchema and falling back cleanly to unconstrained decoding.
func TestCombinatorSiblingValidationRejectsAndFallsBack(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")

	rejectCases := []struct {
		name   string
		schema string
	}{
		{"both anyOf and oneOf", `{"anyOf":[{"type":"string"}],"oneOf":[{"type":"integer"}]}`},
		{"anyOf with properties", `{"anyOf":[{"type":"object"}],"properties":{"a":{"type":"string"}}}`},
		{"anyOf with required", `{"anyOf":[{"type":"object"}],"required":["a"]}`},
		{"anyOf with type", `{"type":"string","anyOf":[{"const":"a"},{"const":"b"}]}`},
		{"anyOf with const", `{"const":"a","anyOf":[{"type":"string"}]}`},
		{"anyOf with enum", `{"enum":["a","b"],"anyOf":[{"type":"string"}]}`},
		{"anyOf with items", `{"items":{"type":"string"},"anyOf":[{"type":"array"}]}`},
		{"anyOf with additionalProperties", `{"additionalProperties":false,"anyOf":[{"type":"object"}]}`},
		{"oneOf with properties", `{"oneOf":[{"type":"object"}],"properties":{"a":{"type":"string"}}}`},
		{"oneOf with required", `{"oneOf":[{"type":"object"}],"required":["a"]}`},
		{"oneOf with type", `{"type":"object","oneOf":[{"properties":{"a":{"type":"string"}}}]}`},
		{"oneOf with const", `{"const":1,"oneOf":[{"type":"integer"}]}`},
		{"oneOf with enum", `{"enum":[1,2],"oneOf":[{"type":"integer"}]}`},
		{"oneOf with items", `{"items":{"type":"integer"},"oneOf":[{"type":"array"}]}`},
		{"oneOf with additionalProperties", `{"additionalProperties":false,"oneOf":[{"type":"object"}]}`},
		{"nested property with anyOf+type", `{"type":"object","properties":{"x":{"type":"string","anyOf":[{"const":"a"}]}}}`},
	}

	for _, tc := range rejectCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			tools := []llm.ToolSchema{{Name: "t", InputSchema: json.RawMessage(tc.schema)}}
			_, err := compileLlamaCPPGrammar(tools, false)
			if !errors.Is(err, errUnsupportedSchema) {
				t.Fatalf("compileLlamaCPPGrammar err = %v, want errUnsupportedSchema", err)
			}

			a := New(Config{SupportsTools: true}, nil)
			a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
			req := llm.Request{Model: "m", Tools: tools}
			reason := a.applyConstrainedTools(&req, openaicompat.ToolModeTextFallback)
			if req.Grammar != "" {
				t.Errorf("expected empty grammar on unsupported combinator schema")
			}
			if !strings.HasPrefix(reason, constrainedToolsSkipPrefix) || !strings.Contains(reason, "could not be compiled") {
				t.Errorf("skip reason = %q, want compile failure reason", reason)
			}
		})
	}

	// Pure annotation siblings (title, description, default) remain accepted.
	validTool := []llm.ToolSchema{{
		Name: "t",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"val": {
					"title": "Value",
					"description": "String or null",
					"default": null,
					"anyOf": [{"type": "string"}, {"type": "null"}]
				}
			}
		}`),
	}}
	if _, err := compileLlamaCPPGrammar(validTool, false); err != nil {
		t.Fatalf("expected anyOf with annotation-only siblings to compile, got: %v", err)
	}
}

func TestApplyConstrainedToolsLeavesResponseFormatToWireLayer(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "pr_review_reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","required":["summary","findings"],"properties":{"summary":{"type":"string"},"findings":{"type":"array"}}}`),
		},
	}

	a := New(Config{SupportsTools: true}, nil)
	a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)

	t.Run("text_fallback active tools attaches grammar and leaves ResponseFormat to the wire layer", func(t *testing.T) {
		req := llm.Request{Model: "m", Tools: sampleCodingTools(), ResponseFormat: rf}
		if reason := a.applyConstrainedTools(&req, openaicompat.ToolModeTextFallback); reason != "" {
			t.Fatalf("unexpected skip reason: %q", reason)
		}
		if req.Grammar == "" {
			t.Fatal("expected compiled grammar to be attached")
		}
		if req.ResponseFormat != rf {
			t.Fatalf("ResponseFormat changed: openaicompat owns omitting (and reporting) it on text-prompt tool steps, got %+v", req.ResponseFormat)
		}
	})

	t.Run("text_fallback active tools with caller grammar leaves ResponseFormat to the wire layer", func(t *testing.T) {
		req := llm.Request{Model: "m", Tools: sampleCodingTools(), Grammar: `root ::= "ok"`, ResponseFormat: rf}
		if reason := a.applyConstrainedTools(&req, openaicompat.ToolModeTextFallback); reason != "" {
			t.Fatalf("unexpected skip reason: %q", reason)
		}
		if req.Grammar != `root ::= "ok"` {
			t.Fatalf("caller grammar changed: %q", req.Grammar)
		}
		if req.ResponseFormat != rf {
			t.Fatalf("ResponseFormat changed alongside caller grammar: openaicompat owns omitting it, got %+v", req.ResponseFormat)
		}
	})

	t.Run("NoToolCalls preserves ResponseFormat and clears grammar", func(t *testing.T) {
		req := llm.Request{Model: "m", Tools: sampleCodingTools(), NoToolCalls: true, Grammar: `root ::= "ok"`, ResponseFormat: rf}
		if reason := a.applyConstrainedTools(&req, openaicompat.ToolModeTextFallback); reason != "" {
			t.Fatalf("unexpected skip reason: %q", reason)
		}
		if req.Grammar != "" {
			t.Fatalf("expected grammar cleared on NoToolCalls, got %q", req.Grammar)
		}
		if req.ResponseFormat == nil {
			t.Fatal("expected ResponseFormat preserved on NoToolCalls")
		}
	})

	t.Run("zero tools preserves ResponseFormat and clears grammar", func(t *testing.T) {
		req := llm.Request{Model: "m", Grammar: `root ::= "ok"`, ResponseFormat: rf}
		if reason := a.applyConstrainedTools(&req, openaicompat.ToolModeTextFallback); reason != "" {
			t.Fatalf("unexpected skip reason: %q", reason)
		}
		if req.Grammar != "" {
			t.Fatalf("expected grammar cleared with zero tools, got %q", req.Grammar)
		}
		if req.ResponseFormat == nil {
			t.Fatal("expected ResponseFormat preserved with zero tools")
		}
	})

	t.Run("native mode preserves ResponseFormat and does not attach grammar", func(t *testing.T) {
		req := llm.Request{Model: "m", Tools: sampleCodingTools(), ResponseFormat: rf}
		reason := a.applyConstrainedTools(&req, openaicompat.ToolModeNative)
		if !strings.Contains(reason, "text-prompt tool mode") {
			t.Fatalf("unexpected skip reason for native mode: %q", reason)
		}
		if req.Grammar != "" {
			t.Fatalf("expected no grammar in native mode, got %q", req.Grammar)
		}
		if req.ResponseFormat == nil {
			t.Fatal("expected ResponseFormat preserved in native mode")
		}
	})
}

func TestLocalLlamaCPPTextFallbackToolsAndRepairWireSeparation(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "pr_review_reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","required":["summary","findings"],"properties":{"summary":{"type":"string"},"findings":{"type":"array"}}}`),
		},
	}

	var (
		captured []map[string]any
		retries  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		captured = append(captured, body)
		_, hasGrammar := body["grammar"]
		_, hasRF := body["response_format"]
		if hasGrammar && hasRF {
			retries++
			http.Error(w, `{"error":"cannot use grammar and response_format together"}`, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"summary\\\":\\\"ok\\\",\\\"findings\\\":[]}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, AssumeModelServed: true}, nil)
	a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
	a.dimMu.Lock()
	if a.dims == nil {
		a.dims = map[string]dimEntry{}
	}
	a.dims["test-model"] = dimEntry{
		dims: Dimensions{CapabilitiesKnown: true, SupportsCompletion: true, ContextWindow: 32768},
		at:   a.now(),
	}
	a.dimMu.Unlock()

	toolResp := settle(t, a, llm.Request{
		Model:          "test-model",
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
		Tools:          sampleCodingTools(),
		ResponseFormat: rf,
	})
	if toolResp.Decoding.ResponseFormatDropped {
		t.Fatalf("tool step unexpectedly reported ResponseFormatDropped: %+v", toolResp.Decoding)
	}

	repairResp := settle(t, a, llm.Request{
		Model:          "test-model",
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "repair"}}}},
		NoToolCalls:    true,
		ResponseFormat: rf,
	})
	if repairResp.Decoding.ResponseFormatDropped {
		t.Fatalf("repair step unexpectedly reported ResponseFormatDropped: %+v", repairResp.Decoding)
	}

	if retries != 0 {
		t.Fatalf("expected 0 HTTP 422 retries, got %d", retries)
	}
	if len(captured) != 2 {
		t.Fatalf("expected 2 wire requests, got %d", len(captured))
	}
	if _, hasGrammar := captured[0]["grammar"]; !hasGrammar {
		t.Fatalf("tool step missing grammar: %v", mapKeys(captured[0]))
	}
	if _, hasRF := captured[0]["response_format"]; hasRF {
		t.Fatalf("tool step unexpectedly carried response_format alongside grammar: %v", mapKeys(captured[0]))
	}
	if _, hasGrammar := captured[1]["grammar"]; hasGrammar {
		t.Fatalf("repair step unexpectedly carried grammar: %v", mapKeys(captured[1]))
	}
	if _, hasRF := captured[1]["response_format"]; !hasRF {
		t.Fatalf("repair step missing response_format: %v", mapKeys(captured[1]))
	}
}

func TestConfigConstrainedToolsEnablesGrammarWithoutEnvVar(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "")

	off := New(Config{SupportsTools: true, ConstrainedTools: false, AssumeModelServed: true}, nil)
	off.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
	off.dimMu.Lock()
	off.dims = map[string]dimEntry{
		"m": {dims: Dimensions{Source: SourceLlamaCPP, CapabilitiesKnown: true, SupportsCompletion: true, SupportsTools: true}, at: off.now()},
	}
	off.dimMu.Unlock()
	if off.usesTextToolFallback(context.Background(), "m") {
		t.Fatal("ConstrainedTools=false unexpectedly routed native-tool llama.cpp model to text fallback")
	}
	reqOff := llm.Request{Model: "m", Tools: sampleCodingTools()}
	if reason := off.applyConstrainedTools(&reqOff, openaicompat.ToolModeTextFallback); reason != "" || reqOff.Grammar != "" {
		t.Fatalf("ConstrainedTools=false unexpectedly applied grammar or skip: reason=%q grammarSet=%v", reason, reqOff.Grammar != "")
	}

	on := New(Config{SupportsTools: true, ConstrainedTools: true, AssumeModelServed: true}, nil)
	on.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
	on.dimMu.Lock()
	on.dims = map[string]dimEntry{
		"m": {dims: Dimensions{Source: SourceLlamaCPP, CapabilitiesKnown: true, SupportsCompletion: true, SupportsTools: true}, at: on.now()},
	}
	on.dimMu.Unlock()
	if !on.usesTextToolFallback(context.Background(), "m") {
		t.Fatal("ConstrainedTools=true did not route llama.cpp model to text fallback")
	}
	reqOn := llm.Request{Model: "m", Tools: sampleCodingTools()}
	if reason := on.applyConstrainedTools(&reqOn, openaicompat.ToolModeTextFallback); reason != "" || reqOn.Grammar == "" {
		t.Fatalf("ConstrainedTools=true failed to compile grammar: reason=%q grammarSet=%v", reason, reqOn.Grammar != "")
	}
}

func TestLlamaCPPCompileFailureFallsBackToNativeToolsAndResponseFormat(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")

	unsupportedTools := []llm.ToolSchema{
		{
			Name:        "complex_tool",
			Description: "Uses unsupported $ref keyword",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/foo"}}}`),
		},
	}
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			captured = nil
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Run("native-capable model falls back to ToolModeNative on compile failure", func(t *testing.T) {
		a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
		resp := settle(t, a, llm.Request{
			Model:          "test-model",
			System:         "Be helpful.",
			Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
			Tools:          unsupportedTools,
			ResponseFormat: rf,
		})
		if _, ok := captured["grammar"]; ok {
			t.Fatalf("compile failure request unexpectedly carried grammar: %v", mapKeys(captured))
		}
		if _, ok := captured["tools"]; !ok {
			t.Fatalf("compile failure on native-capable llama.cpp omitted wire tools: %v", mapKeys(captured))
		}
		if _, ok := captured["response_format"]; !ok {
			t.Fatalf("compile failure on native-capable llama.cpp omitted response_format: %v", mapKeys(captured))
		}
		if msgs, ok := captured["messages"].([]any); ok && len(msgs) > 0 {
			if sys, ok := msgs[0].(map[string]any); ok && sys["role"] == "system" {
				if content, _ := sys["content"].(string); strings.Contains(content, "<tool_call>") {
					t.Fatalf("native fallback system prompt unexpectedly carried <tool_call> instructions: %q", content)
				}
			}
		}
		if resp.Decoding.ResponseFormatOmitted != "" {
			t.Fatalf("ResponseFormatOmitted = %q, want empty in native mode", resp.Decoding.ResponseFormatOmitted)
		}
		if !strings.Contains(resp.Decoding.ConstrainedToolsSkipped, "could not be compiled") {
			t.Fatalf("ConstrainedToolsSkipped = %q, want compile failure reason", resp.Decoding.ConstrainedToolsSkipped)
		}
	})

	t.Run("TextToolFallbackOnly model stays in ToolModeTextFallback on compile failure", func(t *testing.T) {
		a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, AssumeModelServed: true}, nil)
		a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
		a.dimMu.Lock()
		a.dims = map[string]dimEntry{
			"test-model": {
				dims: Dimensions{Source: SourceLlamaCPP, CapabilitiesKnown: true, SupportsCompletion: true, SupportsTools: false, ContextWindow: 32768},
				at:   a.now(),
			},
		}
		a.dimMu.Unlock()

		resp := settle(t, a, llm.Request{
			Model:          "test-model",
			System:         "Be helpful.",
			Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
			Tools:          unsupportedTools,
			ResponseFormat: rf,
		})
		if _, ok := captured["grammar"]; ok {
			t.Fatalf("compile failure request unexpectedly carried grammar: %v", mapKeys(captured))
		}
		if _, ok := captured["tools"]; ok {
			t.Fatalf("TextToolFallbackOnly model unexpectedly sent wire tools: %v", mapKeys(captured))
		}
		if _, ok := captured["response_format"]; ok {
			t.Fatalf("TextToolFallbackOnly model unexpectedly sent response_format: %v", mapKeys(captured))
		}
		if !strings.Contains(resp.Decoding.ResponseFormatOmitted, "response_format omitted") {
			t.Fatalf("ResponseFormatOmitted = %q, want omission notice for TextToolFallbackOnly", resp.Decoding.ResponseFormatOmitted)
		}
		if !strings.Contains(resp.Decoding.ConstrainedToolsSkipped, "could not be compiled") {
			t.Fatalf("ConstrainedToolsSkipped = %q, want compile failure reason", resp.Decoding.ConstrainedToolsSkipped)
		}
	})
}

func TestLlamaCPPGrammarRejectionRestoresNativeToolsAndLatches(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}}}`),
		},
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var bodies []map[string]any
			var chatCalls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					n := chatCalls.Add(1)
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					bodies = append(bodies, body)
					if _, hasGrammar := body["grammar"]; hasGrammar {
						http.Error(w, `{"error":"failed to parse grammar"}`, status)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if n == 2 {
						// Retry on step 1 returns a native tool call.
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"))
						return
					}
					_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"{\"summary\":\"done\"}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			tools := sampleCodingTools()
			history := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
			}

			// Step 1: initial attempt carries grammar and is rejected; retry restores native wire tools + response_format.
			resp1 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       history,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 2 {
				t.Fatalf("step 1 sent %d requests, want 2 (initial + retry)", len(bodies))
			}
			if _, ok := bodies[0]["grammar"]; !ok {
				t.Fatalf("step 1 initial request missing grammar: %v", mapKeys(bodies[0]))
			}
			if _, ok := bodies[1]["grammar"]; ok {
				t.Fatalf("step 1 retry unexpectedly carried grammar: %v", mapKeys(bodies[1]))
			}
			if _, ok := bodies[1]["tools"]; !ok {
				t.Fatalf("step 1 retry did not restore wire tools: %v", mapKeys(bodies[1]))
			}
			if _, ok := bodies[1]["response_format"]; !ok {
				t.Fatalf("step 1 retry did not restore response_format: %v", mapKeys(bodies[1]))
			}
			if resp1.Decoding.ResponseFormatOmitted != "" {
				t.Fatalf("step 1 ResponseFormatOmitted = %q, want empty", resp1.Decoding.ResponseFormatOmitted)
			}
			if !strings.Contains(resp1.Decoding.ConstrainedToolsSkipped, "grammar") {
				t.Fatalf("step 1 ConstrainedToolsSkipped = %q, want grammar rejection notice", resp1.Decoding.ConstrainedToolsSkipped)
			}
			if a.RequiresTextOnlyToolHistory(context.Background(), model) {
				t.Fatal("RequiresTextOnlyToolHistory() = true after grammar rejection was latched on native-capable model")
			}

			calls := resp1.Message.ToolCalls()
			if len(calls) != 1 || calls[0].Name != "read_file" {
				t.Fatalf("step 1 calls = %+v, want 1 read_file call", calls)
			}

			// Step 2: rejection is latched; PrepareHistoryFor preserves native tool blocks,
			// no grammar is sent, no extra 400/422 round-trip occurs, and the latched skip is reported once.
			history = append(history,
				resp1.Message,
				llm.Message{
					Role: llm.RoleUser,
					Content: []llm.ContentBlock{
						llm.ToolResultBlock{
							ToolCallID: calls[0].ID,
							Content:    []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}},
						},
					},
				},
			)
			prepared2, _ := llm.PrepareHistoryFor(history, a, model)
			resp2 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared2,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 3 {
				t.Fatalf("step 2 sent %d total requests, want 3 (no retry)", len(bodies))
			}
			if _, ok := bodies[2]["grammar"]; ok {
				t.Fatalf("step 2 unexpectedly sent grammar after rejection latch: %v", mapKeys(bodies[2]))
			}
			if _, ok := bodies[2]["tools"]; !ok {
				t.Fatalf("step 2 missing native wire tools: %v", mapKeys(bodies[2]))
			}
			if _, ok := bodies[2]["response_format"]; !ok {
				t.Fatalf("step 2 missing response_format: %v", mapKeys(bodies[2]))
			}
			msgs2, _ := bodies[2]["messages"].([]any)
			var sawToolRole bool
			for _, m := range msgs2 {
				if mm, ok := m.(map[string]any); ok && mm["role"] == "tool" {
					sawToolRole = true
				}
			}
			if !sawToolRole {
				t.Fatalf("step 2 did not preserve native tool role in history after rejection latch: %+v", msgs2)
			}
			if !strings.Contains(resp2.Decoding.ConstrainedToolsSkipped, "server rejected grammar") {
				t.Fatalf("step 2 ConstrainedToolsSkipped = %q, want latched rejection notice", resp2.Decoding.ConstrainedToolsSkipped)
			}

			// Step 3: latched skip notice is not repeated.
			resp3 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared2,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 4 {
				t.Fatalf("step 3 sent %d total requests, want 4", len(bodies))
			}
			if _, ok := bodies[3]["grammar"]; ok {
				t.Fatalf("step 3 unexpectedly sent grammar: %v", mapKeys(bodies[3]))
			}
			if resp3.Decoding.ConstrainedToolsSkipped != "" {
				t.Fatalf("step 3 repeated once-per-adapter latched skip notice: %q", resp3.Decoding.ConstrainedToolsSkipped)
			}
		})
	}
}

func TestLlamaCPPTextToolFallbackOnlyStaysInFallbackAndLatchesRejection(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "completion-only-llama"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object"}`),
		},
	}

	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		if _, hasGrammar := body["grammar"]; hasGrammar {
			http.Error(w, `{"error":"grammar not supported"}`, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, AssumeModelServed: true}, nil)
	a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
	a.dimMu.Lock()
	a.dims = map[string]dimEntry{
		model: {
			dims: Dimensions{Source: SourceLlamaCPP, CapabilitiesKnown: true, SupportsCompletion: true, SupportsTools: false, ContextWindow: 32768},
			at:   a.now(),
		},
	}
	a.dimMu.Unlock()

	req := llm.Request{
		Model:          model,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:          sampleCodingTools(),
		ResponseFormat: rf,
	}

	// Step 1: initial attempt carries grammar -> 422 -> retry stays in text-fallback mode (no tools, no response_format).
	resp1 := settle(t, a, req)
	if len(bodies) != 2 {
		t.Fatalf("step 1 sent %d requests, want 2", len(bodies))
	}
	if _, ok := bodies[1]["grammar"]; ok {
		t.Fatalf("step 1 retry carried grammar: %v", mapKeys(bodies[1]))
	}
	if _, ok := bodies[1]["tools"]; ok {
		t.Fatalf("TextToolFallbackOnly retry unexpectedly sent wire tools: %v", mapKeys(bodies[1]))
	}
	if _, ok := bodies[1]["response_format"]; ok {
		t.Fatalf("TextToolFallbackOnly retry unexpectedly sent response_format: %v", mapKeys(bodies[1]))
	}
	if !strings.Contains(resp1.Decoding.ResponseFormatOmitted, "response_format omitted") {
		t.Fatalf("step 1 ResponseFormatOmitted = %q, want omission notice", resp1.Decoding.ResponseFormatOmitted)
	}
	if !a.RequiresTextOnlyToolHistory(context.Background(), model) {
		t.Fatal("RequiresTextOnlyToolHistory() = false for TextToolFallbackOnly model after grammar rejection")
	}

	// Step 2: rejection is latched so no 422 round-trip occurs, while staying in text-fallback mode.
	_ = settle(t, a, req)
	if len(bodies) != 3 {
		t.Fatalf("step 2 sent %d total requests, want 3 (latched rejection should avoid retry)", len(bodies))
	}
	if _, ok := bodies[2]["grammar"]; ok {
		t.Fatalf("step 2 sent grammar after rejection latch: %v", mapKeys(bodies[2]))
	}
	if _, ok := bodies[2]["tools"]; ok {
		t.Fatalf("step 2 unexpectedly sent wire tools for TextToolFallbackOnly model: %v", mapKeys(bodies[2]))
	}
}

func assertNativeToolHistoryWithoutTextTags(t *testing.T, label string, body map[string]any) {
	t.Helper()
	msgs, ok := body["messages"].([]any)
	if !ok {
		t.Fatalf("%s: missing messages array in body: %v", label, mapKeys(body))
	}
	var sawAssistantToolCalls, sawToolRole bool
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		content, _ := mm["content"].(string)
		if strings.Contains(content, "<tool_call>") || strings.Contains(content, "<tool_response>") {
			t.Fatalf("%s: mixed protocol state: native request carried lowered text tool tags in %+v", label, mm)
		}
		if mm["role"] == "assistant" {
			if tc, ok := mm["tool_calls"].([]any); ok && len(tc) > 0 {
				sawAssistantToolCalls = true
			}
		}
		if mm["role"] == "tool" && mm["tool_call_id"] != nil {
			sawToolRole = true
		}
	}
	if !sawAssistantToolCalls {
		t.Fatalf("%s: missing native assistant.tool_calls in messages: %+v", label, msgs)
	}
	if !sawToolRole {
		t.Fatalf("%s: missing native role:tool message in messages: %+v", label, msgs)
	}
}

func TestLlamaCPPCompileFailureMultiTurnPreservesNativeToolHistory(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	unsupportedTools := []llm.ToolSchema{
		{
			Name:        "complex_tool",
			Description: "Uses unsupported $ref keyword",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/foo"}}}`),
		},
	}
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	var bodies []map[string]any
	var chatCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			n := chatCalls.Add(1)
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			bodies = append(bodies, body)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"complex_tool","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"{\"ok\":true}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	history := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "run complex_tool"}}},
	}

	prepared1, _ := llm.PrepareHistoryFor(history, a, model)
	resp1 := settle(t, a, llm.Request{
		Model:          model,
		System:         "Be helpful.",
		Messages:       prepared1,
		Tools:          unsupportedTools,
		ResponseFormat: rf,
	})
	calls := resp1.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "complex_tool" {
		t.Fatalf("turn 1 calls = %+v, want 1 complex_tool call", calls)
	}

	history = append(history,
		resp1.Message,
		llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{
					ToolCallID: calls[0].ID,
					Content:    []llm.ContentBlock{llm.TextBlock{Text: "tool output"}},
				},
			},
		},
	)
	prepared2, _ := llm.PrepareHistoryFor(history, a, model)
	resp2 := settle(t, a, llm.Request{
		Model:          model,
		System:         "Be helpful.",
		Messages:       prepared2,
		Tools:          unsupportedTools,
		ResponseFormat: rf,
	})
	if resp2.Message.Text() != `{"ok":true}` {
		t.Fatalf("turn 2 text = %q, want final answer", resp2.Message.Text())
	}
	if len(bodies) != 2 {
		t.Fatalf("sent %d requests, want 2", len(bodies))
	}
	turn2 := bodies[1]
	if _, ok := turn2["grammar"]; ok {
		t.Fatalf("turn 2 compile failure unexpectedly sent grammar: %v", mapKeys(turn2))
	}
	if _, ok := turn2["tools"]; !ok {
		t.Fatalf("turn 2 compile failure omitted wire tools: %v", mapKeys(turn2))
	}
	if _, ok := turn2["response_format"]; !ok {
		t.Fatalf("turn 2 compile failure omitted response_format: %v", mapKeys(turn2))
	}
	assertNativeToolHistoryWithoutTextTags(t, "compile-failure turn 2", turn2)
}

func TestLlamaCPPGrammarRejectionMultiTurnRetryPreservesNativeToolHistory(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}}}`),
		},
	}
	turn1Payload, err := json.Marshal(map[string]any{
		"choices": []map[string]any{{
			"delta":         map[string]any{"content": "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>"},
			"finish_reason": "stop",
		}},
	})
	if err != nil {
		t.Fatalf("marshal turn 1 payload: %v", err)
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var bodies []map[string]any
			var chatCalls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					n := chatCalls.Add(1)
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					bodies = append(bodies, body)
					if n == 1 {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", turn1Payload)
						return
					}
					if _, hasGrammar := body["grammar"]; hasGrammar {
						http.Error(w, `{"error":"failed to parse grammar"}`, status)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"{\"summary\":\"done\"}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			tools := sampleCodingTools()
			history := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
			}

			// Turn 1: constrained grammar succeeds and produces a tool call.
			prepared1, _ := llm.PrepareHistoryFor(history, a, model)
			resp1 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared1,
				Tools:          tools,
				ResponseFormat: rf,
			})
			calls := resp1.Message.ToolCalls()
			if len(calls) != 1 || calls[0].Name != "read_file" {
				t.Fatalf("turn 1 calls = %+v, want 1 read_file call", calls)
			}

			// Turn 2: prior tool history exists; server rejects grammar with 400/422.
			// Initial attempt must send lowered text history with grammar; immediate retry
			// must send untouched native tool history with wire tools and response_format.
			history = append(history,
				resp1.Message,
				llm.Message{
					Role: llm.RoleUser,
					Content: []llm.ContentBlock{
						llm.ToolResultBlock{
							ToolCallID: calls[0].ID,
							Content:    []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}},
						},
					},
				},
			)
			prepared2, _ := llm.PrepareHistoryFor(history, a, model)
			resp2 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared2,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if resp2.Message.Text() != `{"summary":"done"}` {
				t.Fatalf("turn 2 text = %q, want final answer", resp2.Message.Text())
			}
			if len(bodies) != 3 {
				t.Fatalf("sent %d total requests, want 3 (turn 1 + turn 2 grammar + turn 2 retry)", len(bodies))
			}

			// Verify turn 2 initial constrained attempt lowered tool history on the wire.
			turn2Initial := bodies[1]
			if _, ok := turn2Initial["grammar"]; !ok {
				t.Fatalf("turn 2 initial attempt missing grammar: %v", mapKeys(turn2Initial))
			}
			if _, ok := turn2Initial["tools"]; ok {
				t.Fatalf("turn 2 initial attempt unexpectedly sent wire tools: %v", mapKeys(turn2Initial))
			}
			initMsgs, _ := turn2Initial["messages"].([]any)
			var sawLoweredCall, sawLoweredResult bool
			for _, m := range initMsgs {
				mm, _ := m.(map[string]any)
				if mm["role"] == "tool" || mm["tool_calls"] != nil {
					t.Fatalf("turn 2 initial constrained attempt leaked native tool fields: %+v", mm)
				}
				content, _ := mm["content"].(string)
				if mm["role"] == "assistant" && strings.Contains(content, "<tool_call>") {
					sawLoweredCall = true
				}
				if mm["role"] == "user" && strings.Contains(content, "<tool_response>") {
					sawLoweredResult = true
				}
			}
			if !sawLoweredCall || !sawLoweredResult {
				t.Fatalf("turn 2 initial constrained attempt did not lower tool blocks: call=%v result=%v msgs=%+v", sawLoweredCall, sawLoweredResult, initMsgs)
			}

			// Verify turn 2 immediate retry restored native tool history + wire tools + response_format.
			turn2Retry := bodies[2]
			if _, ok := turn2Retry["grammar"]; ok {
				t.Fatalf("turn 2 retry unexpectedly sent grammar: %v", mapKeys(turn2Retry))
			}
			if _, ok := turn2Retry["tools"]; !ok {
				t.Fatalf("turn 2 retry omitted wire tools: %v", mapKeys(turn2Retry))
			}
			if _, ok := turn2Retry["response_format"]; !ok {
				t.Fatalf("turn 2 retry omitted response_format: %v", mapKeys(turn2Retry))
			}
			assertNativeToolHistoryWithoutTextTags(t, "grammar-rejection turn 2 retry", turn2Retry)

			// Verify caller's req.Messages slice was not mutated during wire lowering.
			if len(prepared2) != 3 {
				t.Fatalf("len(prepared2) = %d, want 3", len(prepared2))
			}
			if len(prepared2[1].ToolCalls()) != 1 {
				t.Fatalf("prepared2[1] lost structured ToolCallBlock: %+v", prepared2[1].Content)
			}
			if _, ok := prepared2[2].Content[0].(llm.ToolResultBlock); !ok {
				t.Fatalf("prepared2[2] lost structured ToolResultBlock: %+v", prepared2[2].Content)
			}
		})
	}
}

// nativeScaleAndMCPToolCatalog builds a 44-tool native-scale catalog (mirroring
// Manvi's 44 native tools: closed objects with required/optional properties,
// all-optional objects, arrays, enums, nested objects, and free-form open
// objects like mcp_call_tool.arguments and devcouncil_batch.calls[].args) plus
// additional MCP tools with open-object schemas.
func nativeScaleAndMCPToolCatalog() []llm.ToolSchema {
	tools := make([]llm.ToolSchema, 0, 52)
	// Two native tools with free-form open objects matching schema_audit_test.go.
	tools = append(tools,
		llm.ToolSchema{
			Name: "mcp_call_tool",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"server": {"type": "string"},
					"tool": {"type": "string"},
					"arguments": {"type": "object"}
				},
				"required": ["server", "tool"],
				"additionalProperties": false
			}`),
		},
		llm.ToolSchema{
			Name: "devcouncil_batch",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"calls": {
						"type": "array",
						"minItems": 1,
						"items": {
							"type": "object",
							"properties": {
								"tool": {"type": "string"},
								"args": {"type": "object"}
							},
							"required": ["tool"],
							"additionalProperties": false
						}
					}
				},
				"required": ["calls"],
				"additionalProperties": false
			}`),
		},
	)
	// Remaining 42 native-scale tools: mix of required+optional, all-optional,
	// arrays, enums, and nested objects (6-8 properties each, realistic scale).
	for i := range 42 {
		var schema string
		switch i % 3 {
		case 0:
			// Required + optional properties with array and enum.
			schema = `{
				"type": "object",
				"properties": {
					"path": {"type": "string"},
					"query": {"type": "string"},
					"limit": {"type": "integer"},
					"offset": {"type": "integer"},
					"mode": {"type": "string", "enum": ["fast", "full", "exact"]},
					"include_hidden": {"type": "boolean"},
					"globs": {"type": "array", "items": {"type": "string"}}
				},
				"required": ["path"],
				"additionalProperties": false
			}`
		case 1:
			// All-optional object (exercises chained -rest rules).
			schema = `{
				"type": "object",
				"properties": {
					"dir": {"type": "string"},
					"branch": {"type": "string"},
					"limit": {"type": "integer"},
					"depth": {"type": "integer"},
					"recursive": {"type": "boolean"},
					"include_tests": {"type": "boolean"},
					"format": {"type": "string", "enum": ["json", "text"]}
				},
				"additionalProperties": false
			}`
		case 2:
			// Nested object + array of objects.
			schema = `{
				"type": "object",
				"properties": {
					"target": {"type": "string"},
					"dry_run": {"type": "boolean"},
					"timeout_sec": {"type": "integer"},
					"options": {
						"type": "object",
						"properties": {
							"strict": {"type": "boolean"},
							"retries": {"type": "integer"},
							"tag": {"type": "string"}
						},
						"additionalProperties": false
					},
					"tags": {"type": "array", "items": {"type": "string"}}
				},
				"required": ["target"],
				"additionalProperties": false
			}`
		}
		tools = append(tools, llm.ToolSchema{
			Name:        fmt.Sprintf("native_tool_%02d", i+1),
			Description: "Synthetic native-scale tool",
			InputSchema: json.RawMessage(schema),
		})
	}
	// 8 additional MCP tools (52 tools total, within maxConstrainedTools=64),
	// including open-object schemas (additionalProperties omitted).
	for i := range 8 {
		tools = append(tools, llm.ToolSchema{
			Name:        fmt.Sprintf("mcp_ext_tool_%02d", i+1),
			Description: "Synthetic MCP tool with open-object schema",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"id": {"type": "string"},
					"filter": {"type": "string"},
					"limit": {"type": "integer"},
					"verbose": {"type": "boolean"}
				},
				"required": ["id"]
			}`),
		})
	}
	return tools
}

func TestCompileLlamaCPPGrammarNative44PlusMCPCatalog(t *testing.T) {
	tools := nativeScaleAndMCPToolCatalog()
	if len(tools) != 52 {
		t.Fatalf("catalog size = %d, want 52", len(tools))
	}

	grammarText, err := compileLlamaCPPGrammar(tools, false)
	if err != nil {
		t.Fatalf("compileLlamaCPPGrammar failed on 44-native + 8-MCP catalog (errComplexityExceeded=%v): %v",
			errors.Is(err, errComplexityExceeded), err)
	}

	g, err := parseGBNF(grammarText)
	if err != nil {
		t.Fatalf("parseGBNF failed on compiled 52-tool catalog: %v", err)
	}
	t.Logf("52-tool catalog compiled to %d GBNF rules, %d bytes", len(g.rules), len(grammarText))

	// Verify determinism across repeated compilations.
	again, err := compileLlamaCPPGrammar(tools, false)
	if err != nil {
		t.Fatalf("second compileLlamaCPPGrammar failed: %v", err)
	}
	if again != grammarText {
		t.Fatal("compiled grammar is not deterministic across repeated calls")
	}

	// Verify atomic primitives are inlined rather than wrapped in per-property -val rules.
	if strings.Contains(grammarText, "-val-") {
		// Nested objects/arrays/enums may still use -val- rules, but simple
		// `::= json-string` / `::= json-integer` / `::= json-boolean` wrapper
		// rules must not be emitted.
		for _, line := range strings.Split(grammarText, "\n") {
			for _, prim := range []string{"json-string", "json-integer", "json-number", "json-boolean", "json-null", "json-value", "json-object"} {
				if strings.HasSuffix(strings.TrimSpace(line), "::= "+prim) {
					t.Errorf("unexpected atomic wrapper rule emitted: %s", line)
				}
			}
		}
	}

	// Spot-check matching against native and MCP tools in the compiled catalog.
	validCall := `<tool_call>{"name":"native_tool_01","arguments":{"path":"README.md","limit":10}}</tool_call>`
	if !g.matches(validCall) {
		t.Errorf("52-tool grammar rejected valid native tool call: %s", validCall)
	}
	validMCP := `<tool_call>{"name":"mcp_ext_tool_01","arguments":{"id":"abc","extra_field":123}}</tool_call>`
	if !g.matches(validMCP) {
		t.Errorf("52-tool grammar rejected valid open-object MCP tool call: %s", validMCP)
	}
	dupMCP := `<tool_call>{"name":"mcp_ext_tool_01","arguments":{"id":"abc","id":"def"}}</tool_call>`
	if g.matches(dupMCP) {
		t.Errorf("52-tool grammar accepted duplicate declared key in open-object MCP tool call: %s", dupMCP)
	}
}

func TestOpenObjectGrammarExcludesDeclaredKeys(t *testing.T) {
	tools := []llm.ToolSchema{
		{
			Name: "open_req_opt",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"a": {"type": "string"},
					"ab": {"type": "integer"},
					"mode": {"type": "string"}
				},
				"required": ["a"]
			}`),
		},
		{
			Name: "open_all_opt",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"foo": {"type": "string"},
					"bar": {"type": "boolean"}
				}
			}`),
		},
		{
			Name: "open_typed_ap",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name": {"type": "string"},
					"a-b": {"type": "string"},
					"a]b": {"type": "string"}
				},
				"required": ["name"],
				"additionalProperties": {"type": "integer"}
			}`),
		},
	}

	grammarText, err := compileLlamaCPPGrammar(tools, false)
	if err != nil {
		t.Fatalf("compileLlamaCPPGrammar failed: %v", err)
	}
	g, err := parseGBNF(grammarText)
	if err != nil {
		t.Fatalf("parseGBNF failed: %v\ngrammar:\n%s", err, grammarText)
	}

	accept := []struct {
		name  string
		input string
	}{
		{"req_opt with extra key", `<tool_call>{"name":"open_req_opt","arguments":{"a":"x","extra":1}}</tool_call>`},
		{"req_opt with prefix-adjacent extra keys", `<tool_call>{"name":"open_req_opt","arguments":{"a":"x","ab":2,"abc":3,"ac":4,"":5}}</tool_call>`},
		{"req_opt with declared optional and extra", `<tool_call>{"name":"open_req_opt","arguments":{"a":"x","mode":"fast","mode2":"slow"}}</tool_call>`},
		{"all_opt empty", `<tool_call>{"name":"open_all_opt","arguments":{}}</tool_call>`},
		{"all_opt extra only", `<tool_call>{"name":"open_all_opt","arguments":{"baz":true,"fo":1,"fooo":2}}</tool_call>`},
		{"all_opt declared plus extra", `<tool_call>{"name":"open_all_opt","arguments":{"foo":"ok","extra":"yes"}}</tool_call>`},
		{"typed_ap valid extra integer", `<tool_call>{"name":"open_typed_ap","arguments":{"name":"n","a-c":1,"a]c":2,"other":3}}</tool_call>`},
	}
	for _, tc := range accept {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			if !g.matches(tc.input) {
				t.Errorf("expected grammar to ACCEPT %s", tc.input)
			}
		})
	}

	reject := []struct {
		name  string
		input string
	}{
		{"req_opt duplicate required key a", `<tool_call>{"name":"open_req_opt","arguments":{"a":"x","a":"y"}}</tool_call>`},
		{"req_opt duplicate optional key ab", `<tool_call>{"name":"open_req_opt","arguments":{"a":"x","ab":1,"ab":2}}</tool_call>`},
		{"req_opt declared optional key in extra tail", `<tool_call>{"name":"open_req_opt","arguments":{"a":"x","extra":1,"mode":"fast"}}</tool_call>`},
		{"all_opt duplicate declared key foo", `<tool_call>{"name":"open_all_opt","arguments":{"foo":"x","foo":"y"}}</tool_call>`},
		{"all_opt duplicate declared key bar", `<tool_call>{"name":"open_all_opt","arguments":{"bar":true,"bar":false}}</tool_call>`},
		{"all_opt declared key after extra", `<tool_call>{"name":"open_all_opt","arguments":{"extra":1,"foo":"x"}}</tool_call>`},
		{"typed_ap duplicate required key name", `<tool_call>{"name":"open_typed_ap","arguments":{"name":"n","name":1}}</tool_call>`},
		{"typed_ap duplicate hyphenated declared key", `<tool_call>{"name":"open_typed_ap","arguments":{"name":"n","a-b":"x","a-b":1}}</tool_call>`},
		{"typed_ap duplicate bracketed declared key", `<tool_call>{"name":"open_typed_ap","arguments":{"name":"n","a]b":"x","a]b":1}}</tool_call>`},
		{"typed_ap wrong value type for extra key", `<tool_call>{"name":"open_typed_ap","arguments":{"name":"n","other":"not-int"}}</tool_call>`},
	}
	for _, tc := range reject {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if g.matches(tc.input) {
				t.Errorf("expected grammar to REJECT %s", tc.input)
			}
		})
	}
}

// TestDecodeStrictArgumentsGuardsFreeFormOpenObjects confirms the boundary
// between GBNF constrained decoding and runtime validation: context-free GBNF
// cannot enforce unbounded uniqueness across unknown keys in pure free-form
// open objects (such as mcp_call_tool.arguments and devcouncil_batch.calls[].args)
// or Unicode-escaped spellings of declared keys, and DecodeStrictArguments
// remains the authoritative runtime gate that rejects all such duplicates.
func TestDecodeStrictArgumentsGuardsFreeFormOpenObjects(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "mcp_call_tool.arguments duplicate arbitrary key",
			raw:  `{"server":"s","tool":"t","arguments":{"k":1,"k":2}}`,
		},
		{
			name: "devcouncil_batch.calls[].args duplicate arbitrary key",
			raw:  `{"calls":[{"tool":"read_file","args":{"x":1,"x":2}}]}`,
		},
		{
			name: "unicode-escaped duplicate declared key",
			raw:  `{"foo":"a","\u0066oo":"b"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := schemaval.DecodeStrictArguments(json.RawMessage(tc.raw)); err == nil {
				t.Errorf("DecodeStrictArguments unexpectedly accepted duplicate keys in %s", tc.raw)
			} else if !strings.Contains(err.Error(), "duplicate key") {
				t.Errorf("DecodeStrictArguments error = %q, want duplicate key error", err.Error())
			}
		})
	}
}

func assertNativeToolHistoryWire(t *testing.T, body map[string]any, wantCallID string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal wire body: %v", err)
	}
	if strings.Contains(string(raw), "<tool_call>") || strings.Contains(string(raw), "<tool_response>") {
		t.Fatalf("native wire payload leaked lowered tool tags:\n%s", raw)
	}
	msgs, _ := body["messages"].([]any)
	var sawAssistantCall, sawToolRole bool
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if mm["role"] == "assistant" && mm["tool_calls"] != nil {
			sawAssistantCall = true
		}
		if mm["role"] == "tool" && mm["tool_call_id"] == wantCallID {
			sawToolRole = true
		}
	}
	if !sawAssistantCall || !sawToolRole {
		t.Fatalf("wire body missing native tool history (assistantCall=%v toolRole=%v): %+v", sawAssistantCall, sawToolRole, msgs)
	}
}

func assertLoweredToolHistoryWire(t *testing.T, body map[string]any, wantToolName, wantResultSubstr string) {
	t.Helper()
	if _, ok := body["tools"]; ok {
		t.Fatalf("text-fallback wire body unexpectedly carried tools: %v", mapKeys(body))
	}
	msgs, _ := body["messages"].([]any)
	var sawCall, sawResult bool
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if mm["role"] == "tool" || mm["tool_calls"] != nil || mm["tool_call_id"] != nil {
			t.Fatalf("text-fallback wire body leaked native tool fields: %+v", mm)
		}
		content, _ := mm["content"].(string)
		if mm["role"] == "assistant" && strings.Contains(content, "<tool_call>") && strings.Contains(content, wantToolName) {
			sawCall = true
		}
		if mm["role"] == "user" && strings.Contains(content, "<tool_response>") && strings.Contains(content, wantResultSubstr) {
			sawResult = true
		}
	}
	if !sawCall || !sawResult {
		t.Fatalf("text-fallback wire body missing lowered tool history (call=%v result=%v): %+v", sawCall, sawResult, msgs)
	}
}

func TestLlamaCPPCompileFailureCategoriesPreserveNativeToolHistory(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	// Build schemas exercising every compile failure category.
	tooManyTools := make([]llm.ToolSchema, maxConstrainedTools+1)
	for i := range tooManyTools {
		tooManyTools[i] = llm.ToolSchema{
			Name:        fmt.Sprintf("tool_%03d", i),
			InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`),
		}
	}

	// >maxGrammarRules (2048) grammar rules while staying <=64 tools and <128 KiB.
	manyRulesTools := make([]llm.ToolSchema, 60)
	for i := range manyRulesTools {
		var props strings.Builder
		props.WriteString(`{"type":"object","additionalProperties":false,"properties":{`)
		for j := range 38 {
			if j > 0 {
				props.WriteByte(',')
			}
			fmt.Fprintf(&props, `"p%d":{"type":"string"}`, j)
		}
		props.WriteString(`}}`)
		manyRulesTools[i] = llm.ToolSchema{
			Name:        fmt.Sprintf("rtool_%02d", i),
			InputSchema: json.RawMessage(props.String()),
		}
	}

	// >maxGrammarBytes (128 KiB) compiled grammar while staying <=64 tools and <=2048 rules.
	var bigEnum strings.Builder
	bigEnum.WriteString(`{"type":"object","properties":{"v":{"type":"string","enum":[`)
	longVal := strings.Repeat("a", 2048)
	for i := range 72 {
		if i > 0 {
			bigEnum.WriteByte(',')
		}
		fmt.Fprintf(&bigEnum, `"%02d_%s"`, i, longVal)
	}
	bigEnum.WriteString(`]}}}`)
	oversizedGrammarTools := []llm.ToolSchema{
		{
			Name:        "huge_enum_tool",
			Description: "Exceeds maxGrammarBytes",
			InputSchema: json.RawMessage(bigEnum.String()),
		},
	}

	cases := []struct {
		name       string
		tools      []llm.ToolSchema
		wantReason string
	}{
		{
			name: "unsupported $ref",
			tools: []llm.ToolSchema{{
				Name:        "ref_tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/foo"}}}`),
			}},
			wantReason: "could not be compiled",
		},
		{
			name: "unsupported pattern",
			tools: []llm.ToolSchema{{
				Name:        "pattern_tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string","pattern":"^[a-z]+$"}}}`),
			}},
			wantReason: "could not be compiled",
		},
		{
			name:       "tool count limit",
			tools:      tooManyTools,
			wantReason: "complexity limit",
		},
		{
			name:       "rule count limit",
			tools:      manyRulesTools,
			wantReason: "rule count exceeds",
		},
		{
			name:       "grammar byte limit",
			tools:      oversizedGrammarTools,
			wantReason: "exceeds limit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					captured = nil
					_ = json.Unmarshal(raw, &captured)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			history := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call_prev", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
					},
					Provenance: &llm.AssistantProvenance{Provider: "local", Model: model},
				},
				{
					Role: llm.RoleUser,
					Content: []llm.ContentBlock{
						llm.ToolResultBlock{ToolCallID: "call_prev", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
					},
				},
			}

			prepared, _ := llm.PrepareHistoryFor(history, a, model)
			resp := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared,
				Tools:          tc.tools,
				ResponseFormat: rf,
			})
			if _, ok := captured["grammar"]; ok {
				t.Fatalf("compile failure request unexpectedly carried grammar: %v", mapKeys(captured))
			}
			if _, ok := captured["tools"]; !ok {
				t.Fatalf("compile failure omitted native wire tools: %v", mapKeys(captured))
			}
			if _, ok := captured["response_format"]; !ok {
				t.Fatalf("compile failure omitted response_format: %v", mapKeys(captured))
			}
			assertNativeToolHistoryWire(t, captured, "call_prev")
			if resp.Decoding.ResponseFormatOmitted != "" {
				t.Fatalf("ResponseFormatOmitted = %q, want empty in native mode", resp.Decoding.ResponseFormatOmitted)
			}
			if !strings.Contains(resp.Decoding.ConstrainedToolsSkipped, tc.wantReason) {
				t.Fatalf("ConstrainedToolsSkipped = %q, want substring %q", resp.Decoding.ConstrainedToolsSkipped, tc.wantReason)
			}
		})
	}
}

func TestLlamaCPPNoToolCallsMultiTurnPreservesNativeToolHistory(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "summary",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}}}`),
		},
	}

	turn1Frame, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{
			"delta":         map[string]any{"content": "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>"},
			"finish_reason": "stop",
		}},
	})

	var bodies []map[string]any
	var callsCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			n := callsCount.Add(1)
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			bodies = append(bodies, body)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", turn1Frame)
				return
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"summary\\\":\\\"done\\\"}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	tools := sampleCodingTools()
	history := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
	}

	// Turn 1: constrained turn returns a tool call.
	prepared1, _ := llm.PrepareHistoryFor(history, a, model)
	resp1 := settle(t, a, llm.Request{
		Model:    model,
		System:   "Be helpful.",
		Messages: prepared1,
		Tools:    tools,
	})
	toolCalls := resp1.Message.ToolCalls()
	if len(toolCalls) != 1 {
		t.Fatalf("turn 1 tool calls = %+v, want 1", toolCalls)
	}

	// Turn 2: NoToolCalls turn with prior tool history must use native tool roles.
	history = append(history,
		resp1.Message,
		llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{
					ToolCallID: toolCalls[0].ID,
					Content:    []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}},
				},
			},
		},
	)
	prepared2, _ := llm.PrepareHistoryFor(history, a, model)
	resp2 := settle(t, a, llm.Request{
		Model:          model,
		System:         "Be helpful.",
		Messages:       prepared2,
		Tools:          tools,
		NoToolCalls:    true,
		ResponseFormat: rf,
	})
	if len(bodies) != 2 {
		t.Fatalf("sent %d requests, want 2", len(bodies))
	}
	if _, ok := bodies[1]["grammar"]; ok {
		t.Fatalf("NoToolCalls turn unexpectedly carried grammar: %v", mapKeys(bodies[1]))
	}
	if bodies[1]["tool_choice"] != "none" {
		t.Fatalf("NoToolCalls turn tool_choice = %v, want \"none\"", bodies[1]["tool_choice"])
	}
	if _, ok := bodies[1]["response_format"]; !ok {
		t.Fatalf("NoToolCalls turn omitted response_format: %v", mapKeys(bodies[1]))
	}
	assertNativeToolHistoryWire(t, bodies[1], string(toolCalls[0].ID))
	if resp2.Decoding.ResponseFormatOmitted != "" {
		t.Fatalf("ResponseFormatOmitted = %q, want empty", resp2.Decoding.ResponseFormatOmitted)
	}
}

func TestLlamaCPPMidSessionGrammarRejectionMultiTurnRestoresNativeToolHistory(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}}}`),
		},
	}

	turn1Frame, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{
			"delta":         map[string]any{"content": "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>"},
			"finish_reason": "stop",
		}},
	})

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var bodies []map[string]any
			var chatCalls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					n := chatCalls.Add(1)
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					bodies = append(bodies, body)
					if n == 1 {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", turn1Frame)
						return
					}
					if _, hasGrammar := body["grammar"]; hasGrammar {
						http.Error(w, `{"error":"failed to parse grammar"}`, status)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if n == 3 {
						// Turn 2 retry returns another native tool call.
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b.go\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"))
						return
					}
					_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"{\"summary\":\"all done\"}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			tools := sampleCodingTools()
			history := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
			}

			// Turn 1: succeeds with grammar and produces a tool call.
			prepared1, _ := llm.PrepareHistoryFor(history, a, model)
			resp1 := settle(t, a, llm.Request{
				Model:    model,
				System:   "Be helpful.",
				Messages: prepared1,
				Tools:    tools,
			})
			calls1 := resp1.Message.ToolCalls()
			if len(calls1) != 1 || calls1[0].Name != "read_file" {
				t.Fatalf("turn 1 calls = %+v, want 1 read_file call", calls1)
			}

			// Turn 2: mid-session grammar rejection with prior tool history.
			history = append(history,
				resp1.Message,
				llm.Message{
					Role: llm.RoleUser,
					Content: []llm.ContentBlock{
						llm.ToolResultBlock{
							ToolCallID: calls1[0].ID,
							Content:    []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}},
						},
					},
				},
			)
			prepared2, _ := llm.PrepareHistoryFor(history, a, model)
			resp2 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared2,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 3 {
				t.Fatalf("after turn 2, sent %d requests, want 3 (turn 1 + turn 2 initial + turn 2 retry)", len(bodies))
			}

			// Turn 2 initial attempt: grammar + lowered history.
			if _, ok := bodies[1]["grammar"]; !ok {
				t.Fatalf("turn 2 initial attempt missing grammar")
			}
			assertLoweredToolHistoryWire(t, bodies[1], "read_file", "package main")

			// Turn 2 retry: native wire tools, response_format, and native tool roles.
			if _, ok := bodies[2]["grammar"]; ok {
				t.Fatalf("turn 2 retry unexpectedly carried grammar")
			}
			if _, ok := bodies[2]["tools"]; !ok {
				t.Fatalf("turn 2 retry missing native wire tools")
			}
			if _, ok := bodies[2]["response_format"]; !ok {
				t.Fatalf("turn 2 retry missing response_format")
			}
			assertNativeToolHistoryWire(t, bodies[2], string(calls1[0].ID))
			if resp2.Decoding.ResponseFormatOmitted != "" {
				t.Fatalf("turn 2 ResponseFormatOmitted = %q, want empty", resp2.Decoding.ResponseFormatOmitted)
			}
			if !strings.Contains(resp2.Decoding.ConstrainedToolsSkipped, "grammar") {
				t.Fatalf("turn 2 ConstrainedToolsSkipped = %q, want grammar rejection notice", resp2.Decoding.ConstrainedToolsSkipped)
			}

			calls2 := resp2.Message.ToolCalls()
			if len(calls2) != 1 || calls2[0].ID != "call_2" {
				t.Fatalf("turn 2 calls = %+v, want call_2", calls2)
			}

			// Turn 3: rejection stays latched; no retry, native tools + native tool roles.
			history = append(history,
				resp2.Message,
				llm.Message{
					Role: llm.RoleUser,
					Content: []llm.ContentBlock{
						llm.ToolResultBlock{
							ToolCallID: calls2[0].ID,
							Content:    []llm.ContentBlock{llm.TextBlock{Text: "package b\n"}},
						},
					},
				},
			)
			prepared3, _ := llm.PrepareHistoryFor(history, a, model)
			_ = settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       prepared3,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 4 {
				t.Fatalf("after turn 3, sent %d requests, want 4 (no extra retry)", len(bodies))
			}
			if _, ok := bodies[3]["grammar"]; ok {
				t.Fatalf("turn 3 unexpectedly sent grammar after latch")
			}
			if _, ok := bodies[3]["tools"]; !ok {
				t.Fatalf("turn 3 missing native wire tools")
			}
			if _, ok := bodies[3]["response_format"]; !ok {
				t.Fatalf("turn 3 missing response_format")
			}
			assertNativeToolHistoryWire(t, bodies[3], "call_2")
		})
	}
}

func TestLlamaCPPTextToolFallbackOnlyMultiTurnStaysInFallback(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "completion-only-llama"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object"}`),
		},
	}

	history := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: model},
		},
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
			},
		},
	}

	newFallbackAdapter := func(baseURL string) *Adapter {
		a := New(Config{BaseURL: baseURL, SupportsTools: true, AssumeModelServed: true}, nil)
		a.cacheRuntime(RuntimeLlamaCPP, Dimensions{}, false)
		a.dimMu.Lock()
		a.dims = map[string]dimEntry{
			model: {
				dims: Dimensions{Source: SourceLlamaCPP, CapabilitiesKnown: true, SupportsCompletion: true, SupportsTools: false, ContextWindow: 32768},
				at:   a.now(),
			},
		}
		a.dimMu.Unlock()
		return a
	}

	t.Run("compile failure stays in ToolModeTextFallback with lowered history", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			captured = nil
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()

		a := newFallbackAdapter(srv.URL + "/v1")
		if !a.RequiresTextOnlyToolHistory(context.Background(), model) {
			t.Fatal("RequiresTextOnlyToolHistory() = false for TextToolFallbackOnly model")
		}
		prepared, _ := llm.PrepareHistoryFor(history, a, model)
		_ = settle(t, a, llm.Request{
			Model:    model,
			System:   "Be helpful.",
			Messages: prepared,
			Tools: []llm.ToolSchema{{
				Name:        "ref_tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/foo"}}}`),
			}},
			ResponseFormat: rf,
		})
		if _, ok := captured["grammar"]; ok {
			t.Fatalf("compile failure unexpectedly sent grammar")
		}
		if _, ok := captured["response_format"]; ok {
			t.Fatalf("TextToolFallbackOnly unexpectedly sent response_format")
		}
		assertLoweredToolHistoryWire(t, captured, "read_file", "package main")
		msgs, _ := captured["messages"].([]any)
		sys, _ := msgs[0].(map[string]any)
		if content, _ := sys["content"].(string); !strings.Contains(content, "Available tools:") {
			t.Fatalf("system prompt missing formatFallbackToolsPrompt: %q", content)
		}
	})

	t.Run("mid-session grammar rejection stays in ToolModeTextFallback with lowered history", func(t *testing.T) {
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			bodies = append(bodies, body)
			if _, hasGrammar := body["grammar"]; hasGrammar {
				http.Error(w, `{"error":"grammar not supported"}`, http.StatusUnprocessableEntity)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()

		a := newFallbackAdapter(srv.URL + "/v1")
		prepared, _ := llm.PrepareHistoryFor(history, a, model)
		_ = settle(t, a, llm.Request{
			Model:          model,
			System:         "Be helpful.",
			Messages:       prepared,
			Tools:          sampleCodingTools(),
			ResponseFormat: rf,
		})
		if len(bodies) != 2 {
			t.Fatalf("sent %d requests, want 2", len(bodies))
		}
		if _, ok := bodies[1]["grammar"]; ok {
			t.Fatalf("retry unexpectedly carried grammar")
		}
		if _, ok := bodies[1]["response_format"]; ok {
			t.Fatalf("TextToolFallbackOnly retry unexpectedly sent response_format")
		}
		assertLoweredToolHistoryWire(t, bodies[1], "read_file", "package main")
		msgs, _ := bodies[1]["messages"].([]any)
		sys, _ := msgs[0].(map[string]any)
		if content, _ := sys["content"].(string); !strings.Contains(content, "Available tools:") {
			t.Fatalf("retry system prompt missing formatFallbackToolsPrompt: %q", content)
		}
	})
}

func TestLlamaCPPRequestTextOnlyToolHistoryPrecheckAndCacheReuse(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"

	unsupportedTools := []llm.ToolSchema{
		{
			Name:        "complex_tool",
			Description: "Uses unsupported $ref keyword",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/foo"}}}`),
		},
	}
	compilableTools := sampleCodingTools()
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			bodies = append(bodies, body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	ctx := context.Background()

	// Uncompilable tools: pre-check returns false, does not latch grammarRejected,
	// and reuses constrainedCache inside Stream without recompiling.
	reqUnsupported := llm.Request{Model: model, Tools: unsupportedTools, ResponseFormat: rf}
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, a, reqUnsupported) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest() = true for uncompilable tools, want false")
	}
	if a.isGrammarRejected() {
		t.Fatal("compile failure unexpectedly latched grammarRejected")
	}
	compilationsAfterPrecheck := a.constrainedCache.compilations
	if compilationsAfterPrecheck != 1 {
		t.Fatalf("compilations after precheck = %d, want 1", compilationsAfterPrecheck)
	}

	// NoToolCalls and empty tools return false on native-capable llama.cpp.
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, a, llm.Request{Model: model, Tools: compilableTools, NoToolCalls: true}) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(NoToolCalls) = true, want false")
	}
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, a, llm.Request{Model: model}) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(empty tools) = true, want false")
	}

	// Multi-turn history with uncompilable tools stays structured (role:"tool") alongside native wire tools + response_format.
	history := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "call_1", Name: "complex_tool", Arguments: json.RawMessage(`{"x":"ok"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "result body"}}},
		}},
	}
	msgs1, _ := llm.FilterReplayHistoryFor(history, a, model).LowerToolHistoryForRequest(ctx, a, reqUnsupported)
	_ = settle(t, a, llm.Request{
		Model:          model,
		System:         "Be helpful.",
		Messages:       msgs1,
		Tools:          unsupportedTools,
		ResponseFormat: rf,
	})
	if a.constrainedCache.compilations != compilationsAfterPrecheck {
		t.Fatalf("Stream recompiled cached failure: got %d compilations, want %d", a.constrainedCache.compilations, compilationsAfterPrecheck)
	}
	if len(bodies) != 1 {
		t.Fatalf("got %d requests, want 1", len(bodies))
	}
	if _, ok := bodies[0]["grammar"]; ok {
		t.Fatalf("compile failure unexpectedly sent grammar: %v", mapKeys(bodies[0]))
	}
	if _, ok := bodies[0]["tools"]; !ok {
		t.Fatalf("compile failure omitted native wire tools: %v", mapKeys(bodies[0]))
	}
	if _, ok := bodies[0]["response_format"]; !ok {
		t.Fatalf("compile failure omitted response_format: %v", mapKeys(bodies[0]))
	}
	var sawToolRole, sawLowered bool
	if wireMsgs, ok := bodies[0]["messages"].([]any); ok {
		for _, m := range wireMsgs {
			mm, _ := m.(map[string]any)
			if mm["role"] == "tool" {
				sawToolRole = true
			}
			if content, _ := mm["content"].(string); strings.Contains(content, "<tool_call>") || strings.Contains(content, "<tool_response>") {
				sawLowered = true
			}
		}
	}
	if !sawToolRole {
		t.Fatalf("expected structured role:tool history on compile failure: %+v", bodies[0]["messages"])
	}
	if sawLowered {
		t.Fatalf("unexpected lowered <tool_call>/<tool_response> text alongside native tools: %+v", bodies[0]["messages"])
	}

	// Because compile failures are NOT latched, a subsequent turn with compilable tools
	// compiles cleanly, lowers history, and sends grammar in ToolModeTextFallback.
	reqCompilable := llm.Request{Model: model, Tools: compilableTools}
	if !llm.RequiresTextOnlyToolHistoryForRequest(ctx, a, reqCompilable) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest() = false for compilable tools after earlier compile failure, want true")
	}
	compilationsAfterCompilable := a.constrainedCache.compilations
	msgs2, _ := llm.FilterReplayHistoryFor(history, a, model).LowerToolHistoryForRequest(ctx, a, reqCompilable)
	_ = settle(t, a, llm.Request{
		Model:    model,
		System:   "Be helpful.",
		Messages: msgs2,
		Tools:    compilableTools,
	})
	if a.constrainedCache.compilations != compilationsAfterCompilable {
		t.Fatalf("Stream recompiled cached grammar: got %d compilations, want %d", a.constrainedCache.compilations, compilationsAfterCompilable)
	}
	if _, ok := bodies[1]["grammar"]; !ok {
		t.Fatalf("subsequent compilable turn missing grammar: %v", mapKeys(bodies[1]))
	}
	if _, ok := bodies[1]["tools"]; ok {
		t.Fatalf("subsequent compilable turn unexpectedly sent native wire tools: %v", mapKeys(bodies[1]))
	}
}

func TestLlamaCPPMidSessionGrammarRejectionKeepsRetryInTextFallbackThenSwitchesToNative(t *testing.T) {
	t.Setenv(ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}}}`),
		},
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var bodies []map[string]any
			var chatCalls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					n := chatCalls.Add(1)
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					bodies = append(bodies, body)
					if _, hasGrammar := body["grammar"]; hasGrammar {
						http.Error(w, `{"error":"failed to parse grammar"}`, status)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if n == 2 {
						// Mid-session retry stays in ToolModeTextFallback and emits a text <tool_call>.
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}\n</tool_call>"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
						return
					}
					_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"{\"summary\":\"done\"}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			tools := sampleCodingTools()
			ctx := context.Background()

			// Multi-turn history already has a prior tool call and result.
			history := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
				}},
			}

			// Turn 2: history is lowered before Stream; server rejects grammar with 400/422.
			req2 := llm.Request{Model: model, Tools: tools, ResponseFormat: rf}
			lowered2, _ := llm.FilterReplayHistoryFor(history, a, model).LowerToolHistoryForRequest(ctx, a, req2)
			resp2 := settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       lowered2,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 2 {
				t.Fatalf("turn 2 sent %d requests, want 2 (initial + retry)", len(bodies))
			}
			// Initial attempt had grammar + text-fallback.
			if _, ok := bodies[0]["grammar"]; !ok {
				t.Fatalf("turn 2 initial attempt missing grammar: %v", mapKeys(bodies[0]))
			}
			// Immediate retry must strip grammar, stay in ToolModeTextFallback (formatFallbackToolsPrompt, no wire tools),
			// and still latch grammarRejected for turn 3.
			if _, ok := bodies[1]["grammar"]; ok {
				t.Fatalf("turn 2 retry unexpectedly carried grammar: %v", mapKeys(bodies[1]))
			}
			if _, ok := bodies[1]["tools"]; ok {
				t.Fatalf("turn 2 retry mixed native wire tools with already-lowered history: %v", mapKeys(bodies[1]))
			}
			retryMsgs, _ := bodies[1]["messages"].([]any)
			if len(retryMsgs) == 0 {
				t.Fatalf("turn 2 retry had no messages")
			}
			sysMsg, _ := retryMsgs[0].(map[string]any)
			if sysContent, _ := sysMsg["content"].(string); sysMsg["role"] != "system" || !strings.Contains(sysContent, "<tool_call>") {
				t.Fatalf("turn 2 retry missing formatFallbackToolsPrompt in system message: %+v", sysMsg)
			}
			calls := resp2.Message.ToolCalls()
			if len(calls) != 1 || calls[0].Name != "read_file" {
				t.Fatalf("turn 2 retry tool calls = %+v, want 1 read_file call recovered from text fallback", calls)
			}
			if llm.RequiresTextOnlyToolHistoryForRequest(ctx, a, req2) {
				t.Fatal("RequiresTextOnlyToolHistoryForRequest() = true after grammar rejection was latched")
			}

			// Turn 3: latched rejection skips lowering and runs cleanly in ToolModeNative with role:"tool" + response_format.
			history = append(history,
				resp2.Message,
				llm.Message{
					Role: llm.RoleUser,
					Content: []llm.ContentBlock{
						llm.ToolResultBlock{
							ToolCallID: calls[0].ID,
							Content:    []llm.ContentBlock{llm.TextBlock{Text: "package b\n"}},
						},
					},
				},
			)
			msgs3, _ := llm.FilterReplayHistoryFor(history, a, model).LowerToolHistoryForRequest(ctx, a, req2)
			_ = settle(t, a, llm.Request{
				Model:          model,
				System:         "Be helpful.",
				Messages:       msgs3,
				Tools:          tools,
				ResponseFormat: rf,
			})
			if len(bodies) != 3 {
				t.Fatalf("turn 3 sent %d total requests, want 3", len(bodies))
			}
			if _, ok := bodies[2]["grammar"]; ok {
				t.Fatalf("turn 3 unexpectedly carried grammar: %v", mapKeys(bodies[2]))
			}
			if _, ok := bodies[2]["tools"]; !ok {
				t.Fatalf("turn 3 missing native wire tools: %v", mapKeys(bodies[2]))
			}
			if _, ok := bodies[2]["response_format"]; !ok {
				t.Fatalf("turn 3 missing response_format: %v", mapKeys(bodies[2]))
			}
			var sawToolRole, sawLowered bool
			if msgs3Wire, ok := bodies[2]["messages"].([]any); ok {
				for _, m := range msgs3Wire {
					mm, _ := m.(map[string]any)
					if mm["role"] == "tool" {
						sawToolRole = true
					}
					if content, _ := mm["content"].(string); strings.Contains(content, "<tool_call>") || strings.Contains(content, "<tool_response>") {
						sawLowered = true
					}
				}
			}
			if !sawToolRole {
				t.Fatalf("turn 3 did not send structured role:tool history: %+v", bodies[2]["messages"])
			}
			if sawLowered {
				t.Fatalf("turn 3 unexpectedly sent lowered text history in ToolModeNative: %+v", bodies[2]["messages"])
			}
		})
	}
}
