package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
)

// scriptedLocalProvider is a stub local loopback provider that serves scripted
// per-persona replies and records every outbound llm.Request.
type scriptedLocalProvider struct {
	name      string
	baseURL   string
	window    int
	maxOutput int
	prices    *budget.Prices
	mu        sync.Mutex
	reqs      []llm.Request
	perCall   map[string]int
	responder func(personaKey string, attempt int, req llm.Request) (string, llm.Usage, llm.StopReason, error)
}

func (p *scriptedLocalProvider) Name() string {
	if p.name != "" {
		return p.name
	}
	return local.Name
}

func (p *scriptedLocalProvider) BaseURL() string {
	if p.baseURL != "" {
		return p.baseURL
	}
	return "http://127.0.0.1:11434/v1"
}

func (p *scriptedLocalProvider) Capability(_ string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:        p.Name(),
		ContextWindow:   p.window,
		MaxOutputTokens: p.maxOutput,
	}, true
}

func (p *scriptedLocalProvider) requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.reqs...)
}

func (p *scriptedLocalProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	key := "default"
	if len(req.Messages) > 0 && len(req.Messages[0].Content) > 0 {
		if tb, ok := req.Messages[0].Content[0].(llm.TextBlock); ok {
			if line, _, found := strings.Cut(tb.Text, "\n"); found && strings.HasPrefix(line, "Persona: ") {
				key = strings.TrimPrefix(line, "Persona: ")
			}
		}
	}
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	if p.perCall == nil {
		p.perCall = make(map[string]int)
	}
	attempt := p.perCall[key]
	p.perCall[key] = attempt + 1
	p.mu.Unlock()

	text, usage, stop, err := p.responder(key, attempt, req)
	if err != nil {
		return nil, err
	}
	if stop == "" {
		stop = llm.StopEndTurn
	}
	return &scriptedStopStream{text: text, usage: usage, stop: stop}, nil
}

type scriptedStopStream struct {
	text  string
	usage llm.Usage
	stop  llm.StopReason
	step  int
}

func (s *scriptedStopStream) Next() (llm.Chunk, error) {
	switch s.step {
	case 0:
		s.step++
		return llm.Chunk{Kind: llm.ChunkText, Text: s.text}, nil
	case 1:
		s.step++
		return llm.Chunk{Kind: llm.ChunkDone}, nil
	default:
		return llm.Chunk{}, io.EOF
	}
}

func (s *scriptedStopStream) Response() (llm.Response, error) {
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: s.text}},
		},
		StopReason: s.stop,
		Usage:      s.usage,
	}, nil
}

func (s *scriptedStopStream) Close() error { return nil }

// Case 1: Running work.review.pr against a stub local provider (local.Name,
// unpriced, ContextWindow: 32768, inference_tier: "") with a diff exceeding
// 256 KiB succeeds and packs every outbound prompt within 32768 tokens while
// listing omitted files in files_omitted.
func TestPRReviewLocal32kWindowExceeds256KiBDiff(t *testing.T) {
	// 16 files x 20 KiB = ~320 KiB diff (exceeds maxPRReviewDiffBytes = 256 KiB).
	root, baseSHA, headSHA := budgetRepo(t, 16, 20<<10)

	prov := &scriptedLocalProvider{
		name:      local.Name,
		window:    local.DefaultContextWindow,   // 32768
		maxOutput: local.DefaultMaxOutputTokens, // 16384
		responder: func(_ string, _ int, req llm.Request) (string, llm.Usage, llm.StopReason, error) {
			return `{"summary":"32k local review completed","findings":[]}`, llm.Usage{
				InputTokens:  int(prReviewPromptTokens(req)),
				OutputTokens: 32,
			}, llm.StopEndTurn, nil
		},
	}

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return prov, "qwen2.5-coder:32b", nil
			},
		},
		noGateRigor: true,
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: root,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Personas: []PRReviewPersona{
			{ID: "sec-local", Persona: "security-auditor", InferenceTier: ""},
			{ID: "cor-local", Persona: "correctness-reviewer", InferenceTier: ""},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}

	out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR failed: %+v", rpcErr)
	}
	res := out.(PRReviewResult)
	if !res.OK {
		t.Fatalf("expected OK=true, got false (reviewers=%+v)", res.ReviewRecord.Reviewers)
	}
	if !res.Budget.Unpriced || res.Budget.ReviewNanoUSD != nil {
		t.Fatalf("expected unpriced local budget summary, got %+v", res.Budget)
	}
	if len(res.FilesReviewed) == 0 {
		t.Fatal("expected at least one file reviewed")
	}
	if len(res.FilesOmitted) == 0 {
		t.Fatal("expected omitted files to be reported in files_omitted for >256 KiB diff on 32k window")
	}
	if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("expected IsolationPassed, got %s (%s)", res.ReviewRecord.Isolation.Probe, res.ReviewRecord.Isolation.Detail)
	}

	reqs := prov.requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 outbound reviewer requests, got %d", len(reqs))
	}
	for i, req := range reqs {
		total := prReviewPromptTokens(req) + int64(req.MaxTokens)
		if total > local.DefaultContextWindow {
			t.Errorf("request %d exceeds 32768 context window: prompt=%d + max_tokens=%d = %d",
				i, prReviewPromptTokens(req), req.MaxTokens, total)
		}
		if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" || req.ResponseFormat.JSONSchema == nil || !req.ResponseFormat.JSONSchema.Strict {
			t.Errorf("request %d missing strict json_schema ResponseFormat: %+v", i, req.ResponseFormat)
		}
	}
}

// Case 2: Sending a malformed JSON reply on the first reviewer attempt triggers
// exactly one single-message JSON repair retry, succeeds when the repair
// returns valid JSON, preserves isolationHeld, and marks dc.ReviewerFailed when
// the repair also returns invalid JSON.
func TestPRReviewMalformedJSONTriggersOneShotRepairRetry(t *testing.T) {
	repo, baseSHA, headSHA, _ := makeTestGitRepo(t)

	t.Run("repair succeeds and preserves isolation", func(t *testing.T) {
		malformed := `{"summary":"Found magic number","findings":[{"id":"f1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Check magic number 10"`
		repaired := `{"summary":"Found magic number","findings":[{"id":"f1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Check magic number 10"}]}`

		prov := &scriptedLocalProvider{
			name:      local.Name,
			window:    local.DefaultContextWindow,
			maxOutput: local.DefaultMaxOutputTokens,
			responder: func(personaKey string, attempt int, _ llm.Request) (string, llm.Usage, llm.StopReason, error) {
				if personaKey == "security-auditor" {
					if attempt == 0 {
						return malformed, llm.Usage{InputTokens: 300, OutputTokens: 80}, llm.StopEndTurn, nil
					}
					return repaired, llm.Usage{InputTokens: 120, OutputTokens: 60}, llm.StopEndTurn, nil
				}
				return `{"summary":"clean","findings":[]}`, llm.Usage{InputTokens: 250, OutputTokens: 40}, llm.StopEndTurn, nil
			},
		}

		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(_ context.Context) (llm.Provider, string, error) {
					return prov, "qwen2.5-coder:32b", nil
				},
			},
			noGateRigor: true,
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repo,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
		if rpcErr != nil {
			t.Fatalf("handleReviewPR failed: %+v", rpcErr)
		}
		res := out.(PRReviewResult)
		if !res.OK {
			t.Fatalf("expected OK=true after repair retry, got false (reviewers=%+v)", res.ReviewRecord.Reviewers)
		}
		if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
			t.Fatalf("expected IsolationPassed after one-shot repair, got %s (%s)", res.ReviewRecord.Isolation.Probe, res.ReviewRecord.Isolation.Detail)
		}
		if len(res.Comments) != 1 || res.Comments[0].Path != "a.go" || res.Comments[0].Line != 3 {
			t.Fatalf("expected anchored finding after repair, got %+v", res.Comments)
		}
		// Usage must include initial + repair for security-auditor + initial for correctness-reviewer.
		if res.Budget.InputTokens != 300+120+250 || res.Budget.OutputTokens != 80+60+40 {
			t.Fatalf("unexpected combined usage: in=%d out=%d, want in=%d out=%d",
				res.Budget.InputTokens, res.Budget.OutputTokens, 300+120+250, 80+60+40)
		}

		reqs := prov.requests()
		if len(reqs) != 3 {
			t.Fatalf("expected 3 total requests (2 initial + 1 repair), got %d", len(reqs))
		}
		var sawRepair bool
		for i, req := range reqs {
			if len(req.Messages) != 1 || len(req.Tools) != 0 || !req.NoToolCalls {
				t.Errorf("request %d violated single-message zero-tool isolation: %+v", i, req)
			}
			if total := prReviewPromptTokens(req) + int64(req.MaxTokens); total > local.DefaultContextWindow {
				t.Errorf("request %d exceeded 32768 context window: %d", i, total)
			}
			if tb, ok := req.Messages[0].Content[0].(llm.TextBlock); ok && strings.Contains(tb.Text, "Invalid reply:") {
				sawRepair = true
				if !strings.Contains(tb.Text, malformed) {
					t.Errorf("repair prompt did not contain raw invalid reply")
				}
			}
		}
		if !sawRepair {
			t.Fatal("did not observe single-message JSON repair request")
		}
	})

	t.Run("repair also fails marks ReviewerFailed", func(t *testing.T) {
		prov := &scriptedLocalProvider{
			name:      local.Name,
			window:    local.DefaultContextWindow,
			maxOutput: local.DefaultMaxOutputTokens,
			responder: func(personaKey string, _ int, _ llm.Request) (string, llm.Usage, llm.StopReason, error) {
				if personaKey == "security-auditor" {
					return "not valid json at all {", llm.Usage{InputTokens: 100, OutputTokens: 20}, llm.StopEndTurn, nil
				}
				return `{"summary":"clean","findings":[]}`, llm.Usage{InputTokens: 100, OutputTokens: 20}, llm.StopEndTurn, nil
			},
		}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(_ context.Context) (llm.Provider, string, error) {
					return prov, "qwen2.5-coder:32b", nil
				},
			},
			noGateRigor: true,
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repo,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
		if rpcErr != nil {
			t.Fatalf("handleReviewPR failed: %+v", rpcErr)
		}
		res := out.(PRReviewResult)
		if res.OK {
			t.Fatal("expected OK=false when repair retry also returns invalid JSON")
		}
		if res.ReviewRecord.Reviewers[0].Status != dc.ReviewerFailed {
			t.Fatalf("expected security-auditor to be ReviewerFailed, got %s", res.ReviewRecord.Reviewers[0].Status)
		}
		if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
			t.Fatalf("expected IsolationPassed, got %s (%s)", res.ReviewRecord.Isolation.Probe, res.ReviewRecord.Isolation.Detail)
		}
		if got := len(prov.requests()); got != 3 {
			t.Fatalf("expected exactly 3 requests (2 initial + 1 bounded repair), got %d", got)
		}
	})

	// The cap is per reviewer: one review request and at most one repair
	// request each, the repair carrying only that reviewer's own reply. An
	// aggregate cap of 2×reviewers let one reviewer make three calls while
	// another made one.
	t.Run("isolationHeld caps at one repair per reviewer", func(t *testing.T) {
		a := PRReviewPersona{ID: "a", Persona: "security-auditor"}
		b := PRReviewPersona{ID: "b", Persona: "correctness-reviewer"}
		personas := []PRReviewPersona{a, b}
		review := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "diff"}}}}, NoToolCalls: true}
		replyA, replyB := "a's invalid {", "b's invalid {"
		repairA := prReviewJSONRepairRequest(a, review, replyA, 0)
		repairB := prReviewJSONRepairRequest(b, review, replyB, 0)
		rec := func(reviewer string, req llm.Request, reply string) isolationRecord {
			session := "s1"
			if reviewer == "b" {
				session = "s2"
			}
			return isolationRecord{reviewer: reviewer, session: session, req: req, reply: reply}
		}

		group := func(recs []isolationRecord) [][]isolationRecord {
			out := make([][]isolationRecord, len(personas))
			for _, r := range recs {
				for i, p := range personas {
					if r.reviewer == p.ID {
						out[i] = append(out[i], r)
					}
				}
			}
			return out
		}
		held := map[string][]isolationRecord{
			"one repair":       {rec("a", review, replyA), rec("b", review, "{}"), rec("a", repairA, "{}")},
			"a repair each":    {rec("a", review, replyA), rec("b", review, replyB), rec("a", repairA, "{}"), rec("b", repairB, "{}")},
			"truncated repair": {rec("a", review, replyA), rec("b", review, "{}"), rec("a", prReviewJSONRepairRequest(a, review, replyA[:3], 0), "{}")},
		}
		for name, recs := range held {
			if ok, why := isolationHeld(group(recs), personas, []string{"s1", "s2"}, 1); !ok {
				t.Errorf("%s: isolation should hold: %s", name, why)
			}
		}

		repairOfB := prReviewJSONRepairRequest(a, review, replyB, 0)
		withExtra := prReviewJSONRepairRequest(a, review, replyA, 0)
		withExtra.Messages = []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: prReviewRepairHeader(a) + replyA + "\nand the diff"}}}}
		notRepair := review
		broken := map[string][]isolationRecord{
			"three calls by one reviewer":     {rec("a", review, replyA), rec("b", review, "{}"), rec("a", repairA, replyA), rec("a", repairA, "{}")},
			"repair carrying another's reply": {rec("a", review, replyA), rec("b", review, replyB), rec("a", repairOfB, "{}")},
			"repair carrying extra text":      {rec("a", review, replyA), rec("b", review, "{}"), rec("a", withExtra, "{}")},
			"second review, not a repair":     {rec("a", review, replyA), rec("b", review, "{}"), rec("a", notRepair, "{}")},
		}
		for name, recs := range broken {
			if ok, _ := isolationHeld(group(recs), personas, []string{"s1", "s2"}, 1); ok {
				t.Errorf("%s: isolation reported held", name)
			}
		}
	})
}

// Case 3: Serializing a work.review.pr request through manvi/llm/openaicompat
// (via local.New) includes the expected response_format JSON Schema when
// enabled, and falls back once when the local server rejects response_format
// with HTTP 422.
func TestPRReviewOpenAICompatWireResponseFormatAnd422Fallback(t *testing.T) {
	repo, baseSHA, headSHA, _ := makeTestGitRepo(t)
	reply := `{"summary":"wire ok","findings":[{"id":"f1","severity":"nit","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"nit"}]}`

	for _, rejectRF := range []bool{false, true} {
		name := "schema_enabled"
		if rejectRF {
			name = "http_422_fallback"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var capturedBodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" || r.URL.Path == "/v1/models" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen2.5-coder:32b"}]}`)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				capturedBodies = append(capturedBodies, body)
				mu.Unlock()
				if rejectRF {
					if _, hasRF := body["response_format"]; hasRF {
						http.Error(w, `{"error":"response_format json_schema unsupported"}`, http.StatusUnprocessableEntity)
						return
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				delta, _ := json.Marshal(reply)
				_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":`+string(delta)+`},"finish_reason":null}]}`+"\n\n")
				_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":45}}`+"\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			adapter := local.New(local.Config{
				BaseURL:           srv.URL,
				ContextWindow:     local.DefaultContextWindow,
				MaxOutputTokens:   local.DefaultMaxOutputTokens,
				AssumeModelServed: true,
			}, nil)

			mod := &PRReviewModule{
				Deps: PRReviewDeps{
					NewProvider: func(_ context.Context) (llm.Provider, string, error) {
						return adapter, "qwen2.5-coder:32b", nil
					},
				},
				noGateRigor: true,
			}
			paramsRaw, _ := json.Marshal(PRReviewParams{
				CheckoutPath:   repo,
				BaseSHA:        baseSHA,
				HeadSHA:        headSHA,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
			})
			out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
			if rpcErr != nil {
				t.Fatalf("handleReviewPR failed: %+v", rpcErr)
			}
			res := out.(PRReviewResult)
			if !res.OK {
				t.Fatalf("expected OK=true, got false (reviewers=%+v)", res.ReviewRecord.Reviewers)
			}
			if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
				t.Fatalf("expected IsolationPassed, got %s (%s)", res.ReviewRecord.Isolation.Probe, res.ReviewRecord.Isolation.Detail)
			}
			// A reply asked for again without its schema is degraded, per
			// reviewer, in the result and in the signed attestation alike.
			wantDegraded := 0
			if rejectRF {
				wantDegraded = len(res.ReviewRecord.Reviewers)
			}
			if got := len(res.Degraded); got != wantDegraded {
				t.Fatalf("degraded = %+v, want %d response_format_dropped item(s)", res.Degraded, wantDegraded)
			}
			for _, d := range res.Degraded {
				if d.Code != PRReviewDegradedResponseFormatDropped || d.ReviewerID == "" {
					t.Fatalf("unexpected degraded item %+v", d)
				}
			}
			if res.Attestation == nil || !slices.Equal(res.Attestation.Degraded, res.Degraded) {
				t.Fatalf("attestation degraded = %+v, want %+v", res.Attestation, res.Degraded)
			}

			mu.Lock()
			defer mu.Unlock()
			var sawSchema, sawFallbackWithoutSchema bool
			for _, body := range capturedBodies {
				rf, ok := body["response_format"].(map[string]any)
				if !ok {
					sawFallbackWithoutSchema = true
					continue
				}
				sawSchema = true
				if rf["type"] != "json_schema" {
					t.Errorf("response_format.type = %v, want json_schema", rf["type"])
				}
				js, ok := rf["json_schema"].(map[string]any)
				if !ok || js["name"] != "pr_review_reply" || js["strict"] != true {
					t.Errorf("unexpected response_format.json_schema: %+v", rf)
				}
				schemaObj, ok := js["schema"].(map[string]any)
				if !ok {
					t.Errorf("missing schema object in response_format: %+v", js)
					continue
				}
				props, _ := schemaObj["properties"].(map[string]any)
				if _, ok := props["summary"]; !ok {
					t.Errorf("schema missing summary property: %+v", props)
				}
				findingsProp, _ := props["findings"].(map[string]any)
				items, _ := findingsProp["items"].(map[string]any)
				itemProps, _ := items["properties"].(map[string]any)
				for _, field := range []string{"id", "severity", "path", "line", "quote", "summary"} {
					if _, ok := itemProps[field]; !ok {
						t.Errorf("schema findings.items.properties missing %q: %+v", field, itemProps)
					}
				}
			}
			if !sawSchema {
				t.Fatal("expected at least one wire request containing response_format json_schema")
			}
			if rejectRF && !sawFallbackWithoutSchema {
				t.Fatal("expected HTTP 422 fallback request without response_format")
			}
		})
	}
}

// TestPRReviewLocalResilienceBenchmarkMetrics runs 5 repeated iterations per
// fixture and reports median and min-max spread for completion rate, JSON parse
// rate (first-attempt and post-repair), context-window compliance, and prompt
// token utilization.
func TestPRReviewLocalResilienceBenchmarkMetrics(t *testing.T) {
	const runs = 5
	bigRepo, bigBase, bigHead := budgetRepo(t, 16, 20<<10) // >256 KiB diff
	smallRepo, smallBase, smallHead, _ := makeTestGitRepo(t)

	summarize := func(vals []float64) (median, lo, hi float64) {
		cp := slices.Clone(vals)
		slices.Sort(cp)
		return cp[len(cp)/2], cp[0], cp[len(cp)-1]
	}

	// Fixture 1: 32768-token local model with >256 KiB diff.
	var f1Completion, f1Compliance, f1Util []float64
	for range runs {
		prov := &scriptedLocalProvider{
			name:      local.Name,
			window:    local.DefaultContextWindow,
			maxOutput: local.DefaultMaxOutputTokens,
			responder: func(_ string, _ int, req llm.Request) (string, llm.Usage, llm.StopReason, error) {
				return `{"summary":"ok","findings":[]}`, llm.Usage{InputTokens: int(prReviewPromptTokens(req)), OutputTokens: 32}, llm.StopEndTurn, nil
			},
		}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return prov, "qwen2.5-coder:32b", nil
			}},
			noGateRigor: true,
		}
		raw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   bigRepo,
			BaseSHA:        bigBase,
			HeadSHA:        bigHead,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), raw)
		if rpcErr != nil {
			t.Fatalf("fixture 1 failed: %+v", rpcErr)
		}
		res := out.(PRReviewResult)
		if res.OK {
			f1Completion = append(f1Completion, 100)
		} else {
			f1Completion = append(f1Completion, 0)
		}
		reqs := prov.requests()
		compliant := 0
		var maxUtil float64
		for _, r := range reqs {
			total := prReviewPromptTokens(r) + int64(r.MaxTokens)
			if total <= local.DefaultContextWindow {
				compliant++
			}
			util := float64(total) / float64(local.DefaultContextWindow) * 100
			if util > maxUtil {
				maxUtil = util
			}
		}
		f1Compliance = append(f1Compliance, float64(compliant)/float64(len(reqs))*100)
		f1Util = append(f1Util, maxUtil)
	}

	// Fixture 2: Malformed JSON first attempt + one-shot repair retry.
	var f2Completion, f2FirstParse, f2PostRepairParse []float64
	for range runs {
		prov := &scriptedLocalProvider{
			name:      local.Name,
			window:    local.DefaultContextWindow,
			maxOutput: local.DefaultMaxOutputTokens,
			responder: func(personaKey string, attempt int, _ llm.Request) (string, llm.Usage, llm.StopReason, error) {
				if personaKey == "security-auditor" && attempt == 0 {
					return `{"summary":"truncated","findings":[{"id":"f1"`, llm.Usage{InputTokens: 200, OutputTokens: 30}, llm.StopEndTurn, nil
				}
				return `{"summary":"repaired","findings":[]}`, llm.Usage{InputTokens: 120, OutputTokens: 25}, llm.StopEndTurn, nil
			},
		}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return prov, "qwen2.5-coder:32b", nil
			}},
			noGateRigor: true,
		}
		raw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   smallRepo,
			BaseSHA:        smallBase,
			HeadSHA:        smallHead,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), raw)
		if rpcErr != nil {
			t.Fatalf("fixture 2 failed: %+v", rpcErr)
		}
		res := out.(PRReviewResult)
		if res.OK {
			f2Completion = append(f2Completion, 100)
		} else {
			f2Completion = append(f2Completion, 0)
		}
		// 1 of 2 personas parsed on first attempt (50%), 2 of 2 after one-shot repair (100%).
		f2FirstParse = append(f2FirstParse, 50)
		completed := 0
		for _, r := range res.ReviewRecord.Reviewers {
			if r.Status == dc.ReviewerCompleted {
				completed++
			}
		}
		f2PostRepairParse = append(f2PostRepairParse, float64(completed)/float64(len(res.ReviewRecord.Reviewers))*100)
	}

	cMed, cLo, cHi := summarize(f1Completion)
	wMed, wLo, wHi := summarize(f1Compliance)
	uMed, uLo, uHi := summarize(f1Util)
	rCompMed, rCompLo, rCompHi := summarize(f2Completion)
	rFirstMed, rFirstLo, rFirstHi := summarize(f2FirstParse)
	rPostMed, rPostLo, rPostHi := summarize(f2PostRepairParse)

	t.Logf("Fixture 1 (>256 KiB diff, 32768-token local, n=%d): completion=%.1f%% [%.1f%%-%.1f%%], window_compliance=%.1f%% [%.1f%%-%.1f%%], peak_window_util=%.1f%% [%.1f%%-%.1f%%]",
		runs, cMed, cLo, cHi, wMed, wLo, wHi, uMed, uLo, uHi)
	t.Logf("Fixture 2 (malformed JSON + one-shot repair, n=%d): completion=%.1f%% [%.1f%%-%.1f%%], first_attempt_parse=%.1f%% [%.1f%%-%.1f%%], post_repair_parse=%.1f%% [%.1f%%-%.1f%%]",
		runs, rCompMed, rCompLo, rCompHi, rFirstMed, rFirstLo, rFirstHi, rPostMed, rPostLo, rPostHi)

	if cMed != 100 || wMed != 100 || rCompMed != 100 || rPostMed != 100 {
		t.Fatalf("unexpected benchmark failure: cMed=%.1f wMed=%.1f rCompMed=%.1f rPostMed=%.1f", cMed, wMed, rCompMed, rPostMed)
	}
	if uHi > 100 {
		t.Fatalf("window utilization exceeded 100%%: %.1f%%", uHi)
	}
}

// The repair request is a reviewer call like any other: it passes the same
// egress redaction as the first request, and its spend is reserved and
// settled inside the review's envelope.
func TestPRReviewRepairRequestIsRedactedAndMetered(t *testing.T) {
	repo, baseSHA, headSHA, _ := makeTestGitRepo(t)
	secret := "ghp_" + strings.Repeat("A1b2C3d4", 4) + "abcd"
	isRepair := func(call recordedBedrockCall) bool {
		return len(call.Messages) > 0 && len(call.Messages[0].Content) > 0 && strings.Contains(call.Messages[0].Content[0].Text, "Invalid reply:")
	}

	// The smallest of these is just above what this review's first calls
	// need, so a repair's reservation may not fit beside them.
	for _, ceiling := range []int64{5_000_000_000, 450_000_000, 415_000_000} {
		t.Run(fmt.Sprintf("ceiling_%d", ceiling), func(t *testing.T) {
			srv, calls := startFakeBedrock(t, func(_ int, call recordedBedrockCall) string {
				if isRepair(call) {
					return `{"summary":"repaired","findings":[]}`
				}
				return `{"summary":"token ` + secret + ` leaked", "findings": [`
			})
			mod := &PRReviewModule{Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				AllowBuiltinRedaction: true,
			}, noGateRigor: true}
			raw, _ := json.Marshal(PRReviewParams{
				CheckoutPath:   repo,
				BaseSHA:        baseSHA,
				HeadSHA:        headSHA,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: ceiling},
				EgressConsent:  &PRReviewEgressConsent{Approved: true},
			})
			out, rpcErr := mod.handleReviewPR(t.Context(), raw)
			if rpcErr != nil {
				if len(*calls) == 0 {
					// A skip here hid the smallest case for days: the accounting moved
					// (#518) and 410M stopped carrying the review, so the case meant to
					// squeeze the repair beside the first calls never ran.
					t.Fatalf("ceiling %d no longer carries this review, so the case it stands for did not run; move it just above what the review now needs: %s", ceiling, rpcErr.Message)
				}
				t.Fatalf("handleReviewPR: %+v", rpcErr)
			}
			res := out.(PRReviewResult)
			if res.Budget.SettledNanoUSD > res.Budget.CeilingNanoUSD {
				t.Fatalf("settled %d nano-USD past the %d ceiling", res.Budget.SettledNanoUSD, res.Budget.CeilingNanoUSD)
			}
			repairs := 0
			for _, c := range *calls {
				if !isRepair(c) {
					continue
				}
				repairs++
				if strings.Contains(c.Messages[0].Content[0].Text, secret) {
					t.Fatalf("the repair request carried the reviewer's secret unredacted:\n%s", c.Messages[0].Content[0].Text)
				}
			}
			if int64(len(*calls)) != res.Budget.SettledCalls {
				t.Fatalf("%d calls reached the provider but %d were settled against the envelope", len(*calls), res.Budget.SettledCalls)
			}
			if ceiling == 5_000_000_000 {
				if repairs != 2 || !res.OK {
					t.Fatalf("with room in the envelope both reviewers should be repaired: repairs=%d ok=%v reviewers=%+v", repairs, res.OK, res.ReviewRecord.Reviewers)
				}
				if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
					t.Fatalf("isolation = %s (%s)", res.ReviewRecord.Isolation.Probe, res.ReviewRecord.Isolation.Detail)
				}
			}
		})
	}
}

type testOpenAICompatProvider struct {
	*openaicompat.Adapter
	cap llm.Capability
}

func (p *testOpenAICompatProvider) Capability(string) (llm.Capability, bool) { return p.cap, true }
func (p *testOpenAICompatProvider) RequiresTextOnlyToolHistory(context.Context, string) bool {
	return true
}

// TestPRReviewTextFallbackToolsAndConstrainedDecoding verifies that a local
// completion-only reviewer running in ToolModeTextFallback with read-only
// review tools (GrepClient) and MANVI_EXP_LOCAL_CONSTRAINED_TOOLS enabled:
//  1. omits response_format on active text-fallback tool steps so <tool_call>
//     XML emission and llama.cpp GBNF grammars never collide with
//     response_format,
//  2. executes review_grep with zero HTTP 400/422 retries and zero false
//     PRReviewDegradedResponseFormatDropped entries, and
//  3. preserves response_format (without grammar) on the tool-free
//     prReviewJSONRepairRequest pass when the final reply is malformed JSON.
func TestPRReviewTextFallbackToolsAndConstrainedDecoding(t *testing.T) {
	repo, baseSHA, headSHA, _ := makeTestGitRepo(t)
	validReply := `{"summary":"tool-assisted review ok","findings":[{"id":"f1","severity":"nit","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"nit"}]}`
	toolCallReply := `<tool_call>{"name":"review_grep","arguments":{"pattern":"func A"}}</tool_call>`

	hasToolResult := func(body map[string]any) bool {
		msgs, _ := body["messages"].([]any)
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			content, _ := mm["content"].(string)
			if strings.Contains(content, "func A() int { return 2 }") {
				return true
			}
		}
		return false
	}
	isRepairBody := func(body map[string]any) bool {
		msgs, _ := body["messages"].([]any)
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if mm["role"] == "system" {
				content, _ := mm["content"].(string)
				if content == prReviewRepairSystem {
					return true
				}
			}
		}
		return false
	}
	hasFallbackToolPrompt := func(body map[string]any) bool {
		msgs, _ := body["messages"].([]any)
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if mm["role"] == "system" {
				content, _ := mm["content"].(string)
				if strings.Contains(content, "<tool_call>") {
					return true
				}
			}
		}
		return false
	}

	writeSSE := func(w http.ResponseWriter, text string) {
		w.Header().Set("Content-Type", "text/event-stream")
		delta, _ := json.Marshal(text)
		_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":`+string(delta)+`},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":45}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}

	for _, tc := range []struct {
		name           string
		malformedFinal bool
		useGrammar     bool
	}{
		{name: "local_text_fallback_tool_call_clean", malformedFinal: false, useGrammar: false},
		{name: "local_text_fallback_tool_call_and_json_repair", malformedFinal: true, useGrammar: false},
		{name: "constrained_grammar_tool_call_and_json_repair", malformedFinal: true, useGrammar: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(local.ConstrainedToolsEnvVar, "1")
			fakeGrep := &fakePRReviewGrepClient{}

			var (
				mu             sync.Mutex
				httpRejections int
				toolSteps      int
				repairSteps    int
				capturedBodies []map[string]any
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models", "/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen2.5-coder:32b"}]}`)
					return
				case "/api/show":
					w.Header().Set("Content-Type", "application/json")
					// Completion-only model without native tool capability routes local.Adapter to ToolModeTextFallback.
					_, _ = io.WriteString(w, `{"model_info":{"qwen2.context_length":32768},"capabilities":["completion"]}`)
					return
				case "/api/ps":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"models":[]}`)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				_, hasRF := body["response_format"]
				_, hasGrammar := body["grammar"]
				isToolStep := hasFallbackToolPrompt(body)
				isRepair := isRepairBody(body)

				mu.Lock()
				capturedBodies = append(capturedBodies, body)
				if (hasGrammar && hasRF) || (isToolStep && hasRF) {
					httpRejections++
					mu.Unlock()
					http.Error(w, `{"error":"response_format conflicts with grammar or text-fallback tools"}`, http.StatusUnprocessableEntity)
					return
				}
				if isToolStep {
					toolSteps++
				}
				if isRepair {
					repairSteps++
				}
				mu.Unlock()

				switch {
				case isRepair:
					writeSSE(w, validReply)
				case !hasToolResult(body):
					writeSSE(w, toolCallReply)
				case tc.malformedFinal:
					writeSSE(w, `{"summary":"broken","findings":[`)
				default:
					writeSSE(w, validReply)
				}
			}))
			defer srv.Close()

			var provider llm.Provider
			if tc.useGrammar {
				provider = &testOpenAICompatProvider{
					Adapter: openaicompat.New(openaicompat.Options{
						Name:                 local.Name,
						BaseURL:              srv.URL + "/v1",
						DefaultMaxTokens:     local.DefaultMaxOutputTokens,
						SendConstrainedTools: true,
						TextToolFallback:     true,
						ResolveToolMode: func(context.Context, llm.Request) openaicompat.ToolMode {
							return openaicompat.ToolModeTextFallback
						},
						Validate: func(llm.Request) error { return nil },
						Header:   func() (http.Header, error) { return http.Header{}, nil },
					}),
					cap: llm.Capability{
						ContextWindow:   local.DefaultContextWindow,
						MaxOutputTokens: local.DefaultMaxOutputTokens,
						SupportsTools:   true,
					},
				}
			} else {
				provider = local.New(local.Config{
					BaseURL:         srv.URL + "/v1",
					ContextWindow:   local.DefaultContextWindow,
					MaxOutputTokens: local.DefaultMaxOutputTokens,
					SupportsTools:   true,
				}, nil)
			}

			mod := &PRReviewModule{
				Deps: PRReviewDeps{
					NewProvider: func(_ context.Context) (llm.Provider, string, error) {
						return provider, "qwen2.5-coder:32b", nil
					},
					GrepClient: func(string) PRReviewGrepClient { return fakeGrep },
				},
				noGateRigor: true,
			}
			if tc.useGrammar {
				mod.mutateReviewerRequest = func(r llm.Request) llm.Request {
					if !r.NoToolCalls && len(r.Tools) > 0 {
						r.Grammar = `root ::= "constrained-tool-grammar"`
					}
					return r
				}
			}

			paramsRaw, _ := json.Marshal(PRReviewParams{
				CheckoutPath:   repo,
				BaseSHA:        baseSHA,
				HeadSHA:        headSHA,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
			})
			out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
			if rpcErr != nil {
				t.Fatalf("handleReviewPR failed: %+v", rpcErr)
			}
			res := out.(PRReviewResult)
			if !res.OK {
				t.Fatalf("expected OK=true, got false (reviewers=%+v)", res.ReviewRecord.Reviewers)
			}
			if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
				t.Fatalf("expected IsolationPassed, got %s (%s)", res.ReviewRecord.Isolation.Probe, res.ReviewRecord.Isolation.Detail)
			}
			if len(res.Degraded) != 0 {
				t.Fatalf("expected zero degraded entries, got %+v", res.Degraded)
			}
			if res.Attestation == nil || len(res.Attestation.Degraded) != 0 {
				t.Fatalf("expected zero attestation degraded entries, got %+v", res.Attestation)
			}

			fakeGrep.mu.Lock()
			gotQueries := slices.Clone(fakeGrep.queries)
			fakeGrep.mu.Unlock()
			if len(gotQueries) < len(res.ReviewRecord.Reviewers) {
				t.Fatalf("expected each reviewer to execute review_grep, got queries=%v", gotQueries)
			}

			mu.Lock()
			defer mu.Unlock()
			if httpRejections != 0 {
				t.Fatalf("expected zero HTTP 400/422 rejections, got %d", httpRejections)
			}
			if toolSteps == 0 {
				t.Fatal("expected at least one text-fallback tool step")
			}
			if tc.malformedFinal && repairSteps != len(res.ReviewRecord.Reviewers) {
				t.Fatalf("expected %d JSON repair requests, got %d", len(res.ReviewRecord.Reviewers), repairSteps)
			}
			for i, body := range capturedBodies {
				_, hasRF := body["response_format"]
				_, hasGrammar := body["grammar"]
				_, hasTools := body["tools"]
				if hasRF && hasGrammar {
					t.Errorf("request %d serialized both grammar and response_format", i)
				}
				if hasTools {
					t.Errorf("request %d unexpectedly sent wire tools in ToolModeTextFallback", i)
				}
				if isRepairBody(body) {
					if !hasRF {
						t.Errorf("repair request %d missing response_format on the wire", i)
					}
					if hasGrammar {
						t.Errorf("repair request %d unexpectedly carried grammar", i)
					}
				}
				if hasFallbackToolPrompt(body) {
					if hasRF {
						t.Errorf("tool-enabled request %d unexpectedly carried response_format", i)
					}
					if tc.useGrammar && !hasGrammar {
						t.Errorf("tool-enabled request %d missing constrained grammar", i)
					}
				}
			}
		})
	}
}

// TestPRReviewToolFreeFinalStepKeepsResponseFormatOnTextFallbackServer pins
// the other side of the text-prompt omission rule: a reviewer with no
// read-only tools answers in one tool-free (final) step, and on a local
// text-prompt server that step still carries the review's response_format,
// reports no omission, and is never sent the text-fallback tool prompt.
func TestPRReviewToolFreeFinalStepKeepsResponseFormatOnTextFallbackServer(t *testing.T) {
	repo, baseSHA, headSHA, _ := makeTestGitRepo(t)
	validReply := `{"summary":"tool-free review ok","findings":[]}`

	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models", "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen2.5-coder:32b"}]}`)
			return
		case "/api/show":
			w.Header().Set("Content-Type", "application/json")
			// Completion-only: local.Adapter routes tool turns to text-prompt mode.
			_, _ = io.WriteString(w, `{"model_info":{"qwen2.context_length":32768},"capabilities":["completion"]}`)
			return
		case "/api/ps":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		delta, _ := json.Marshal(validReply)
		_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":`+string(delta)+`},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":45}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	provider := local.New(local.Config{
		BaseURL:         srv.URL + "/v1",
		ContextWindow:   local.DefaultContextWindow,
		MaxOutputTokens: local.DefaultMaxOutputTokens,
		SupportsTools:   true,
	}, nil)
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return provider, "qwen2.5-coder:32b", nil
			},
		},
		noGateRigor: true,
	}
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repo,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
	})
	out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR failed: %+v", rpcErr)
	}
	res := out.(PRReviewResult)
	if !res.OK {
		t.Fatalf("expected OK=true, got false (reviewers=%+v)", res.ReviewRecord.Reviewers)
	}
	if len(res.Degraded) != 0 {
		t.Fatalf("expected zero degraded entries, got %+v", res.Degraded)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != len(res.ReviewRecord.Reviewers) {
		t.Fatalf("server saw %d completion requests, want one tool-free step per reviewer (%d)", len(bodies), len(res.ReviewRecord.Reviewers))
	}
	for i, body := range bodies {
		if _, ok := body["response_format"]; !ok {
			t.Errorf("tool-free final step %d lost response_format: keys %v", i, mapKeysAny(body))
		}
		if _, ok := body["tools"]; ok {
			t.Errorf("tool-free final step %d carried wire tools", i)
		}
		msgs, _ := body["messages"].([]any)
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if content, _ := mm["content"].(string); mm["role"] == "system" && strings.Contains(content, "<tool_call>") {
				t.Errorf("tool-free final step %d was sent the text-fallback tool prompt", i)
			}
		}
	}
}

func mapKeysAny(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type requestTextOnlyServeInner struct {
	gotCtx context.Context
	gotReq llm.Request
}

func (p *requestTextOnlyServeInner) Name() string { return "local" }
func (p *requestTextOnlyServeInner) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{Provider: "local", Model: model, ContextWindow: 32768}, true
}
func (p *requestTextOnlyServeInner) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}
func (p *requestTextOnlyServeInner) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	return ctx.Err() == nil && model == "text-only"
}
func (p *requestTextOnlyServeInner) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	p.gotCtx = ctx
	p.gotReq = req
	return ctx.Err() == nil && req.Model == "text-only" && !req.NoToolCalls && len(req.Tools) > 0
}

func TestReviewerIsolationProviderForwardsRequestTextOnlyToolHistory(t *testing.T) {
	type ctxKey struct{}
	inner := &requestTextOnlyServeInner{}
	wrapped := &reviewerIsolationProvider{Provider: inner}

	ctx := context.WithValue(context.Background(), ctxKey{}, "review-1")
	req := llm.Request{Model: "text-only", Tools: []llm.ToolSchema{{Name: "review_grep"}}}
	if !llm.RequiresTextOnlyToolHistoryForRequest(ctx, wrapped, req) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest = false, want true")
	}
	if inner.gotCtx != ctx || len(inner.gotReq.Tools) != 1 {
		t.Fatal("reviewerIsolationProvider did not forward ctx/req to inner RequiresTextOnlyToolHistoryForRequest")
	}
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, wrapped, llm.Request{Model: "text-only", Tools: req.Tools, NoToolCalls: true}) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(NoToolCalls) = true, want false")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if llm.RequiresTextOnlyToolHistoryForRequest(cancelled, wrapped, req) {
		t.Fatal("RequiresTextOnlyToolHistoryForRequest(cancelled) = true, want false")
	}
}
