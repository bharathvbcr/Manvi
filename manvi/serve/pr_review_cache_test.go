package serve

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

type recordedConverseCacheCall struct {
	Model  string
	System []struct {
		Text       string `json:"text,omitempty"`
		CachePoint *struct {
			Type string `json:"type"`
		} `json:"cachePoint,omitempty"`
	} `json:"system"`
	ServiceTier struct {
		Type string `json:"type"`
	} `json:"serviceTier"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Text       string `json:"text,omitempty"`
			CachePoint *struct {
				Type string `json:"type"`
			} `json:"cachePoint,omitempty"`
		} `json:"content"`
	} `json:"messages"`
	ToolConfig *struct {
		Tools []any `json:"tools"`
	} `json:"toolConfig"`
}

func makeLargeDiffTestGitRepo(t *testing.T) (repoDir, baseSHA, headSHA string) {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = resolved
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "--quiet")
	if err := os.WriteFile(filepath.Join(resolved, "large.go"), []byte("package main\n\nfunc Base() int { return 0 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	// Generate > 5 KB diff so shared prefix exceeds minPRReviewCachePrefixBytes (4096).
	var sb strings.Builder
	sb.WriteString("package main\n\n")
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&sb, "func ComputedValue%03d(x int) int { return x*2 + %d }\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(resolved, "large.go"), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "large.go")
	runGit("commit", "-m", "large change")
	headSHA = runGit("rev-parse", "HEAD")
	return resolved, baseSHA, headSHA
}

func startCacheRecordingBedrock(t *testing.T, responder func(callIdx int, body recordedConverseCacheCall) (reply string, usage map[string]any, statusCode int)) (*httptest.Server, *[]recordedConverseCacheCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []recordedConverseCacheCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		var parsed recordedConverseCacheCall
		_ = json.Unmarshal(raw, &parsed)
		parsed.Model = r.URL.Path

		mu.Lock()
		idx := len(calls)
		calls = append(calls, parsed)
		mu.Unlock()

		reply, usageMap, statusCode := responder(idx, parsed)
		if statusCode != 0 && statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(`{"message":"injected failure"}`))
			return
		}
		if usageMap == nil {
			usageMap = map[string]any{"inputTokens": 200, "outputTokens": 50}
		}
		metaBytes, _ := json.Marshal(map[string]any{
			"usage":       usageMap,
			"serviceTier": map[string]any{"type": "flex"},
		})
		textDelta, _ := json.Marshal(map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": reply},
		})
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		frames := [][]byte{
			encodeConverseFrame(t, "messageStart", []byte(`{"role":"assistant"}`)),
			encodeConverseFrame(t, "contentBlockDelta", textDelta),
			encodeConverseFrame(t, "messageStop", []byte(`{"stopReason":"end_turn"}`)),
			encodeConverseFrame(t, "metadata", metaBytes),
		}
		for _, f := range frames {
			_, _ = w.Write(f)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestPRReviewSharedPrefixAndCacheBreakpoint(t *testing.T) {
	t.Run("large diff with shared model emits cachePoint and byte-identical prefix", func(t *testing.T) {
		repoDir, baseSHA, headSHA := makeLargeDiffTestGitRepo(t)
		srv, calls := startCacheRecordingBedrock(t, func(_ int, _ recordedConverseCacheCall) (string, map[string]any, int) {
			return `{"summary":"ok","findings":[]}`, nil, http.StatusOK
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock: func() llm.Provider {
					return bedrock.New(bedrock.Config{
						Region:          "us-east-1",
						Endpoint:        srv.URL,
						AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
						SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
						HTTPClient:      srv.Client(),
					}, nil)
				},
			},
		}

		personas := []PRReviewPersona{
			{ID: "p1", Persona: "security-auditor", SystemPrompt: "Audit security boundaries.", Model: bedrock.DefaultModel},
			{ID: "p2", Persona: "correctness-reviewer", SystemPrompt: "Check logic invariants.", Model: bedrock.DefaultModel},
			{ID: "p3", Persona: "perf-reviewer", SystemPrompt: "Check hot-path allocations.", Model: bedrock.DefaultModel},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			Repository:     "acme/widget",
			PullNumber:     7,
			Personas:       personas,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "cache-1", Op: OpWorkReviewPR, Params: paramsRaw})
		if !resps[0].OK {
			t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
		}
		if len(*calls) != 3 {
			t.Fatalf("expected 3 calls, got %d", len(*calls))
		}

		wantSystem := (*calls)[0].System[0].Text
		wantPrefix := (*calls)[0].Messages[0].Content[0].Text
		for _, p := range personas {
			if strings.Contains(wantPrefix, p.Persona) || strings.Contains(wantPrefix, p.SystemPrompt) {
				t.Fatalf("shared prefix must not contain persona %q instructions", p.Persona)
			}
		}

		seenPersonas := map[string]bool{}
		for i, c := range *calls {
			if len(c.System) != 1 || c.System[0].Text != wantSystem {
				t.Fatalf("call %d system differed from shared system prompt", i)
			}
			if len(c.Messages) != 1 {
				t.Fatalf("call %d messages len = %d, want 1", i, len(c.Messages))
			}
			blocks := c.Messages[0].Content
			if len(blocks) != 3 {
				t.Fatalf("call %d content blocks = %d, want 3 ([sharedPrefix, cachePoint, personaSuffix])", i, len(blocks))
			}
			if blocks[0].Text != wantPrefix {
				t.Fatalf("call %d shared prefix block is not byte-identical to call 0", i)
			}
			if blocks[1].CachePoint == nil || blocks[1].CachePoint.Type != "default" {
				t.Fatalf("call %d block[1] = %+v, want cachePoint default", i, blocks[1])
			}
			if blocks[2].CachePoint != nil || !strings.Contains(blocks[2].Text, "Persona: ") {
				t.Fatalf("call %d block[2] = %+v, want persona instructions after breakpoint", i, blocks[2])
			}
			for _, p := range personas {
				if strings.Contains(blocks[2].Text, p.SystemPrompt) {
					seenPersonas[p.ID] = true
				}
			}
		}
		if len(seenPersonas) != 3 {
			t.Fatalf("expected all 3 personas' instructions after breakpoint, saw %v", seenPersonas)
		}
	})

	t.Run("small diff omits cachePoint to avoid cache write surcharge", func(t *testing.T) {
		repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
		srv, calls := startCacheRecordingBedrock(t, func(_ int, _ recordedConverseCacheCall) (string, map[string]any, int) {
			return `{"summary":"ok","findings":[]}`, nil, http.StatusOK
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock: func() llm.Provider {
					return bedrock.New(bedrock.Config{
						Region:          "us-east-1",
						Endpoint:        srv.URL,
						AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
						SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
						HTTPClient:      srv.Client(),
					}, nil)
				},
			},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        baseSHA,
			HeadSHA:        head1SHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "small-1", Op: OpWorkReviewPR, Params: paramsRaw})
		if !resps[0].OK {
			t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
		}
		for i, c := range *calls {
			for j, b := range c.Messages[0].Content {
				if b.CachePoint != nil {
					t.Fatalf("small diff call %d block %d unexpectedly emitted cachePoint", i, j)
				}
			}
		}
	})

	t.Run("distinct models omit cachePoint because cache is not shared", func(t *testing.T) {
		repoDir, baseSHA, headSHA := makeLargeDiffTestGitRepo(t)
		srv, calls := startCacheRecordingBedrock(t, func(_ int, _ recordedConverseCacheCall) (string, map[string]any, int) {
			return `{"summary":"ok","findings":[]}`, nil, http.StatusOK
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock: func() llm.Provider {
					return bedrock.New(bedrock.Config{
						Region:          "us-east-1",
						Endpoint:        srv.URL,
						AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
						SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
						HTTPClient:      srv.Client(),
					}, nil)
				},
			},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath: repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Personas: []PRReviewPersona{
				{ID: "p1", Persona: "sec", Model: "anthropic.claude-3-7-sonnet-20250219-v1:0"},
				{ID: "p2", Persona: "cor", Model: "anthropic.claude-3-5-sonnet-20241022-v2:0"},
			},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "distinct-1", Op: OpWorkReviewPR, Params: paramsRaw})
		if !resps[0].OK {
			t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
		}
		for i, c := range *calls {
			for j, b := range c.Messages[0].Content {
				if b.CachePoint != nil {
					t.Fatalf("distinct-model call %d block %d unexpectedly emitted cachePoint", i, j)
				}
			}
		}
	})
}

func extractPersonaNameFromConverse(call recordedConverseCacheCall) string {
	if len(call.Messages) == 0 {
		return ""
	}
	for _, blk := range call.Messages[0].Content {
		for _, line := range strings.Split(blk.Text, "\n") {
			if after, found := strings.CutPrefix(line, "Persona: "); found {
				return strings.TrimSpace(after)
			}
		}
	}
	return ""
}

func TestPRReviewCacheWarmingWaveAndBoundedParallelFanout(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)

	var (
		p0Done      atomic.Bool
		p0Violated  atomic.Bool
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		wave2Ready  = make(chan struct{})
		wave2Once   sync.Once
		wave2Arriv  atomic.Int32
	)

	const numPersonas = 6
	personas := make([]PRReviewPersona, numPersonas)
	for i := 0; i < numPersonas; i++ {
		personas[i] = PRReviewPersona{
			ID:           fmt.Sprintf("rev-%d", i),
			Persona:      fmt.Sprintf("persona-%d", i),
			SystemPrompt: fmt.Sprintf("Review as persona-%d", i),
			Model:        bedrock.DefaultModel,
		}
	}

	srv, _ := startCacheRecordingBedrock(t, func(_ int, body recordedConverseCacheCall) (string, map[string]any, int) {
		name := extractPersonaNameFromConverse(body)
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}

		if name == "persona-0" {
			// Simulate Wave 1 latency so any premature Wave 2 start would be caught.
			time.Sleep(30 * time.Millisecond)
			p0Done.Store(true)
		} else {
			if !p0Done.Load() {
				p0Violated.Store(true)
			}
			// Synchronize at least 2 concurrent Wave 2 workers to prove parallelism.
			if wave2Arriv.Add(1) >= 2 {
				wave2Once.Do(func() { close(wave2Ready) })
			}
			select {
			case <-wave2Ready:
			case <-time.After(2 * time.Second):
			}
			// Deliberately make earlier personas finish slower so deterministic ordering is proven.
			if name == "persona-1" {
				time.Sleep(40 * time.Millisecond)
			}
		}

		reply := fmt.Sprintf(`{"summary":"ok from %s","findings":[{"id":"f-%s","severity":"nit","path":"a.go","line":3,"summary":"note from %s"}]}`, name, name, name)
		return reply, map[string]any{"inputTokens": 100, "outputTokens": 20}, http.StatusOK
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
		},
	}
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		Personas:       personas,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "fanout-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}

	if p0Violated.Load() {
		t.Fatal("Wave 2 persona started before Wave 1 persona-0 completed")
	}
	peak := maxInFlight.Load()
	if peak < 2 {
		t.Fatalf("peak concurrency = %d, want >= 2 (parallel Wave 2)", peak)
	}
	if peak > defaultPRReviewConcurrency {
		t.Fatalf("peak concurrency = %d, exceeded bound %d", peak, defaultPRReviewConcurrency)
	}

	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, reviewers=%+v", res.ReviewRecord.Reviewers)
	}
	if len(res.ReviewRecord.Reviewers) != numPersonas {
		t.Fatalf("reviewers len = %d, want %d", len(res.ReviewRecord.Reviewers), numPersonas)
	}
	for i := 0; i < numPersonas; i++ {
		wantID := fmt.Sprintf("rev-%d", i)
		wantPersona := fmt.Sprintf("persona-%d", i)
		if res.ReviewRecord.Reviewers[i].ID != wantID {
			t.Fatalf("reviewers[%d].ID = %q, want %q (deterministic order)", i, res.ReviewRecord.Reviewers[i].ID, wantID)
		}
		if res.Comments[i].Persona != wantPersona {
			t.Fatalf("comments[%d].Persona = %q, want %q (deterministic order)", i, res.Comments[i].Persona, wantPersona)
		}
		if !strings.Contains(res.ReviewRecord.Findings[i].Summary, wantPersona) {
			t.Fatalf("findings[%d].Summary = %q, want %q (deterministic order)", i, res.ReviewRecord.Findings[i].Summary, wantPersona)
		}
	}
}

func TestPRReviewPersona1FailureStillRunsRemainingPersonas(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	srv, _ := startCacheRecordingBedrock(t, func(_ int, body recordedConverseCacheCall) (string, map[string]any, int) {
		name := extractPersonaNameFromConverse(body)
		if name == "persona-0" {
			return "", nil, http.StatusBadRequest
		}
		return fmt.Sprintf(`{"summary":"completed %s","findings":[]}`, name), map[string]any{"inputTokens": 100, "outputTokens": 20}, http.StatusOK
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
		},
	}
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Personas: []PRReviewPersona{
			{ID: "rev-0", Persona: "persona-0", Model: bedrock.DefaultModel},
			{ID: "rev-1", Persona: "persona-1", Model: bedrock.DefaultModel},
			{ID: "rev-2", Persona: "persona-2", Model: bedrock.DefaultModel},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "p1-fail", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true when 2/3 personas complete (>= %d), reviewers=%+v", dc.MinIndependentReviewers, res.ReviewRecord.Reviewers)
	}
	if res.ReviewRecord.Reviewers[0].Status != dc.ReviewerFailed {
		t.Fatalf("reviewers[0].Status = %q, want %q", res.ReviewRecord.Reviewers[0].Status, dc.ReviewerFailed)
	}
	if res.ReviewRecord.Reviewers[1].Status != dc.ReviewerCompleted || res.ReviewRecord.Reviewers[2].Status != dc.ReviewerCompleted {
		t.Fatalf("expected personas 1 and 2 completed, got %+v", res.ReviewRecord.Reviewers)
	}
}

func TestPRReviewBudgetCacheSettlementAndCeiling(t *testing.T) {
	repoDir, baseSHA, headSHA := makeLargeDiffTestGitRepo(t)
	var callNum atomic.Int32
	srv, _ := startCacheRecordingBedrock(t, func(_ int, _ recordedConverseCacheCall) (string, map[string]any, int) {
		n := callNum.Add(1)
		if n == 1 {
			// Persona 1 warms cache: 2000 cacheWrite + 100 uncached input + 50 output.
			return `{"summary":"warmed","findings":[]}`, map[string]any{
				"inputTokens":           100,
				"outputTokens":          50,
				"cacheWriteInputTokens": 2000,
				"cacheReadInputTokens":  0,
			}, http.StatusOK
		}
		// Personas 2..4 read cache: 2000 cacheRead + 100 uncached input + 50 output.
		return `{"summary":"hit","findings":[]}`, map[string]any{
			"inputTokens":           100,
			"outputTokens":          50,
			"cacheWriteInputTokens": 0,
			"cacheReadInputTokens":  2000,
		}, http.StatusOK
	})

	const model = "anthropic.claude-3-7-sonnet-20250219-v1:0"
	const ceiling int64 = 5_000_000_000

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
		},
	}

	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Personas: []PRReviewPersona{
			{ID: "p1", Persona: "sec", Model: model},
			{ID: "p2", Persona: "cor", Model: model},
			{ID: "p3", Persona: "perf", Model: model},
			{ID: "p4", Persona: "ops", Model: model},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: ceiling},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "budget-cache", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Budget.SettledCalls != 4 {
		t.Fatalf("SettledCalls = %d, want 4", res.Budget.SettledCalls)
	}
	if res.Budget.CacheWriteTokens != 2000 {
		t.Fatalf("CacheWriteTokens = %d, want 2000", res.Budget.CacheWriteTokens)
	}
	if res.Budget.CacheReadTokens != 6000 {
		t.Fatalf("CacheReadTokens = %d, want 6000", res.Budget.CacheReadTokens)
	}
	// Flex rates for anthropic.claude-3-7-sonnet-20250219-v1:0:
	// input=2250, output=11250, cache_write=2813, cache_read=225.
	// Wave 1: 100*2250 + 2000*2813 + 50*11250 = 225_000 + 5_626_000 + 562_500 = 6_413_500
	// Wave 2 (x3): 3 * (100*2250 + 2000*225 + 50*11250) = 3 * (225_000 + 450_000 + 562_500) = 3_712_500
	// Total = 10_126_000 nano-USD (vs uncached 4*(2100*2250 + 50*11250) = 21_150_000 nano-USD).
	const wantSettled int64 = 10_126_000
	if res.Budget.SettledNanoUSD != wantSettled {
		t.Fatalf("SettledNanoUSD = %d, want %d", res.Budget.SettledNanoUSD, wantSettled)
	}
	if res.Budget.SettledNanoUSD > ceiling {
		t.Fatalf("SettledNanoUSD %d exceeded ceiling %d", res.Budget.SettledNanoUSD, ceiling)
	}
}
