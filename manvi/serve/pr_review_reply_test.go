package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

// scriptedStream replays a fixed list of chunks, then settles.
type scriptedStream struct {
	chunks []llm.Chunk
	next   int
	stop   llm.StopReason
}

func (s *scriptedStream) Next() (llm.Chunk, error) {
	if s.next >= len(s.chunks) {
		return llm.Chunk{}, io.EOF
	}
	c := s.chunks[s.next]
	s.next++
	return c, nil
}

func (s *scriptedStream) Response() (llm.Response, error) {
	return llm.Response{StopReason: s.stop, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}

func (*scriptedStream) Close() error { return nil }

type scriptedProvider struct {
	llm.Provider
	chunks []llm.Chunk
}

func (p scriptedProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return &scriptedStream{chunks: p.chunks, stop: llm.StopEndTurn}, nil
}

// A reasoning model streams its thinking as reasoning chunks before the
// answer. Joining every chunk's text put that thinking — prose about the
// code, with its braces — ahead of the JSON, so the parser started at a brace
// in the reasoning: Kimi K3 failed 12 of 12 reviews this way, each one paid for.
func TestReviewerReplyLeavesTheModelsReasoningOut(t *testing.T) {
	answer := `{"summary":"fine","findings":[]}`
	provider := scriptedProvider{chunks: []llm.Chunk{
		{Kind: llm.ChunkReasoning, Text: "I should check `func A() { return 10 }` first; the {id} field matters."},
		{Kind: llm.ChunkText, BlockIndex: 1, Text: answer},
	}}
	text, _, stop, err := invokeMeteredReview(context.Background(), provider, llm.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if text != answer {
		t.Fatalf("reply text = %q, want only the answer %q", text, answer)
	}
	if _, _, err := parsePersonaResponse("p", text); err != nil || reviewerReplyFailure(stop, err) != "" {
		t.Fatalf("the answer did not stand as a review: %v", err)
	}
}

// Replies seen from real models that the first-'{'-to-last-'}' cut rejected,
// each of which carried a complete, valid review.
func TestParsePersonaResponseFindsTheReviewInTheReply(t *testing.T) {
	const review = `{"summary":"one issue","findings":[{"id":"f1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"bounds"}]}`
	cases := map[string]string{
		"bare":                           review,
		"prose with braces before":       "Looking at `func A() { return 1 }` and the {id} field, here is the review:\n" + review,
		"fenced, then prose with braces": "```json\n" + review + "\n```\nNote: the change to `if x { y }` looks deliberate.",
		"an example object before it":    "Format: {\"a\":1}\n" + review,
		"an unclosed brace before it":    "The `if ok {` branch was the concern.\n" + review,
		"an unclosed string in prose":    "It said \"see {x} and then:\n" + review,
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			summary, findings, err := parsePersonaResponse("p", reply)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if summary != "one issue" || len(findings) != 1 || findings[0].Quote != "func A() int { return 10 }" {
				t.Fatalf("got summary %q findings %+v", summary, findings)
			}
		})
	}
}

// Go is indented with tabs, so a quote of a changed Go line carries one. A
// model that writes it raw instead of as \t produces invalid JSON; the tab is
// still the character the model meant, and the anchor needs it exactly.
func TestParsePersonaResponseKeepsRawControlCharactersInStrings(t *testing.T) {
	reply := "{\"summary\":\"two\nlines\",\"findings\":[{\"id\":\"f1\",\"severity\":\"major\",\"path\":\"a.go\",\"line\":3,\"quote\":\"\treturn hiddenPayload()\",\"summary\":\"x\"}]}"
	summary, findings, err := parsePersonaResponse("p", reply)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if summary != "two\nlines" {
		t.Fatalf("summary = %q", summary)
	}
	if len(findings) != 1 || findings[0].Quote != "\treturn hiddenPayload()" {
		t.Fatalf("quote = %+v, want the tab kept", findings)
	}
}

// A reply with no findings list did not answer the question asked. Reading
// it as "no findings" would report an unexamined change as a clean one.
func TestParsePersonaResponseRefusesAReplyWithoutAFindingsList(t *testing.T) {
	for _, reply := range []string{
		`{"summary":"looks fine"}`,
		`{}`,
		`no JSON here at all`,
		`{"summary": "cut off mid`,
	} {
		if _, _, err := parsePersonaResponse("p", reply); err == nil {
			t.Errorf("reply %q stood as a review", reply)
		}
	}
}

// The lane deadline is what ends a request that is stuck; it must never end
// a review the module is still allowed to run. work.review.pr fell under the
// generic one-minute work.* deadline while the module allowed three, and the
// result was "read budget ledger snapshot: context deadline exceeded".
func TestReviewLaneDeadlineOutlastsTheReview(t *testing.T) {
	if got := opDeadline(OpWorkReviewPR); got <= defaultPRReviewTimeout {
		t.Fatalf("lane deadline %v does not outlast the default review timeout %v", got, defaultPRReviewTimeout)
	}
	if got := opDeadline(OpWorkReviewPR); got <= maxPRReviewTimeout {
		t.Fatalf("lane deadline %v does not outlast the longest review %v", got, maxPRReviewTimeout)
	}
	for _, configured := range []time.Duration{0, -time.Second, time.Minute, 10 * time.Hour} {
		got := prReviewTimeout(PRReviewDeps{Timeout: configured})
		if got <= 0 || got > maxPRReviewTimeout {
			t.Errorf("configured %v gave review timeout %v, want (0, %v]", configured, got, maxPRReviewTimeout)
		}
	}
	if got := prReviewTimeout(PRReviewDeps{}); got != defaultPRReviewTimeout {
		t.Errorf("unset timeout = %v, want the default %v", got, defaultPRReviewTimeout)
	}
	// The work lane runs one request at a time; a review there held every
	// board read and write behind it for as long as the reviewers took.
	if lane := laneFor(OpWorkReviewPR); lane == laneFor("work.items.put") {
		t.Errorf("work.review.pr shares lane %q with board writes", lane)
	}
}

// A review that runs out of time still returns what it has: the reviewers
// that did not answer say the deadline ended them, and the spend is read.
func TestATimedOutReviewReportsItsDeadlineAndSpend(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	const timeout = 2 * time.Second
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return bedrock.New(bedrock.Config{
				Region: "us-east-1", Endpoint: srv.URL,
				AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				HTTPClient: srv.Client(),
			}, nil)
		},
		SigningKeyID: "test-pr-signer",
		SigningKey:   priv,
		Timeout:      timeout,
	}}
	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		Repository:     "acme/widget",
		PullNumber:     7,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "rev-timeout", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("a timed-out review returned no result: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.OK {
		t.Fatal("a review whose reviewers never answered reported OK")
	}
	for _, r := range res.ReviewRecord.Reviewers {
		if r.Status != dc.ReviewerFailed || !strings.Contains(r.Error, "deadline") || !strings.Contains(r.Error, timeout.String()) {
			t.Errorf("reviewer %s: status %q error %q, want failed naming the %v deadline", r.ID, r.Status, r.Error, timeout)
		}
	}
	if res.Budget.CeilingNanoUSD != 5_000_000_000 {
		t.Errorf("budget not reported: %+v", res.Budget)
	}
}

// Reviewers are asked at once, so one that stalls past the review's deadline
// does not take the others down with it. Asked one after another, the
// correctness reviewer was only sent its request after the security
// reviewer's stall had spent the whole deadline, and both failed.
func TestAStalledReviewerDoesNotStarveTheOthers(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const timeout = 6 * time.Second
	srv, _ := startFakeBedrock(t, func(_ int, body recordedBedrockCall) string {
		if fakeReviewerSlot(body, 0) == 0 {
			time.Sleep(timeout + 2*time.Second)
		}
		return `{"summary":"ok","findings":[]}`
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return bedrock.New(bedrock.Config{
				Region: "us-east-1", Endpoint: srv.URL,
				AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				HTTPClient: srv.Client(),
			}, nil)
		},
		SigningKeyID: "test-pr-signer",
		SigningKey:   priv,
		Timeout:      timeout,
	}}
	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		Repository:     "acme/widget",
		PullNumber:     7,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "rev-stall", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("review returned no result: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	status := map[string]dc.ReviewerStatus{}
	for _, r := range res.ReviewRecord.Reviewers {
		status[r.Persona] = r.Status
	}
	if status["correctness-reviewer"] != dc.ReviewerCompleted {
		t.Errorf("correctness reviewer %q, want completed: a stalled peer must not spend its deadline", status["correctness-reviewer"])
	}
	if status["security-auditor"] != dc.ReviewerFailed {
		t.Errorf("security reviewer %q, want failed on the deadline", status["security-auditor"])
	}
}

// The default output allowance is the model's own ceiling. At 2048 tokens a
// reasoning model spends the whole allowance thinking and ends at max_tokens
// before writing its JSON, so every default review on one failed.
func TestDefaultReviewerOutputIsTheModelsCeiling(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var maxTokens []int
	var maxTokensMu sync.Mutex
	srv, _ := startFakeBedrock(t, func(_ int, body recordedBedrockCall) string {
		maxTokensMu.Lock()
		maxTokens = append(maxTokens, body.InferenceConfig.MaxTokens)
		maxTokensMu.Unlock()
		return `{"summary":"ok","findings":[]}`
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return bedrock.New(bedrock.Config{
				Region: "us-east-1", Endpoint: srv.URL,
				AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				HTTPClient: srv.Client(),
			}, nil)
		},
		SigningKeyID: "test-pr-signer",
		SigningKey:   priv,
	}}
	model := "us.amazon.ergo-1.0"
	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   8,
		Personas: []PRReviewPersona{
			{ID: "sec", Persona: "security-auditor", Model: model},
			{ID: "cor", Persona: "correctness-reviewer", Model: model},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "rev-tokens", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("review failed: %+v", resps[0].Error)
	}
	capability, ok := bedrock.Capability(model)
	if !ok {
		t.Fatalf("no capability for %s", model)
	}
	if len(maxTokens) != 2 {
		t.Fatalf("got %d calls, want 2", len(maxTokens))
	}
	for i, got := range maxTokens {
		if got != capability.MaxOutputTokens {
			t.Errorf("reviewer %d asked for %d output tokens, want the model's ceiling %d", i, got, capability.MaxOutputTokens)
		}
	}
}

// Bedrock offers Claude no flex tier, so every reviewer of a Claude review on
// flex was refused by the ledger and the review reported each one as a
// "transport failure". It is refused before any reviewer runs, naming the
// model and the tier, and nothing is sent.
func TestAReviewOnATierTheModelLacksIsRefusedUpFront(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	calls := 0
	srv, _ := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		calls++
		return `{"summary":"ok","findings":[]}`
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return bedrock.New(bedrock.Config{
				Region: "us-east-1", Endpoint: srv.URL,
				AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				HTTPClient: srv.Client(),
			}, nil)
		},
	}}
	model := "us.anthropic.claude-haiku-5-5"
	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir, BaseSHA: baseSHA, HeadSHA: head1SHA,
		Personas: []PRReviewPersona{
			{ID: "sec", Persona: "security-auditor", Model: model},
			{ID: "cor", Persona: "correctness-reviewer", Model: model},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "rev-tier", Op: OpWorkReviewPR, Params: paramsRaw})[0]
	if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
		t.Fatalf("review = %+v, want E_BAD_REQUEST", resp)
	}
	if !strings.Contains(resp.Error.Message, model) || !strings.Contains(resp.Error.Message, llm.ServiceTierFlex) {
		t.Errorf("refusal %q does not name the model and the tier", resp.Error.Message)
	}
	if calls != 0 {
		t.Errorf("%d model calls were made; a refused review must make none", calls)
	}
}

// An allowance the model cannot honour is the caller's mistake, refused before
// the gate, DevMap or any reviewer runs. It used to pass normalization and be
// refused per reviewer by the metering layer, so the review spent its gate
// and DevMap work and came back as two failed reviewers rather than a bad
// request.
func TestAnAllowanceAboveTheModelsLimitIsRefusedUpFront(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	var mu sync.Mutex
	calls := 0
	srv, _ := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		mu.Lock()
		calls++
		mu.Unlock()
		return `{"summary":"ok","findings":[]}`
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return bedrock.New(bedrock.Config{
				Region: "us-east-1", Endpoint: srv.URL,
				AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				HTTPClient: srv.Client(),
			}, nil)
		},
	}, noGateRigor: true}
	model := "deepseek.v3.2"
	c, ok := bedrock.Capability(model)
	if !ok || c.MaxOutputTokens <= 0 {
		t.Fatalf("no output limit catalogued for %s", model)
	}
	for _, tc := range []struct {
		name      string
		maxTokens int
	}{
		{"above the limit", c.MaxOutputTokens + 1},
		{"negative", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paramsRaw, err := json.Marshal(PRReviewParams{
				CheckoutPath: repoDir, BaseSHA: baseSHA, HeadSHA: head1SHA,
				Personas: []PRReviewPersona{
					{ID: "sec", Persona: "security-auditor", Model: model, MaxTokens: tc.maxTokens},
					{ID: "cor", Persona: "correctness-reviewer", Model: model},
				},
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			})
			if err != nil {
				t.Fatal(err)
			}
			resp := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "rev-cap", Op: OpWorkReviewPR, Params: paramsRaw})[0]
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("review = %+v, want E_BAD_REQUEST", resp)
			}
			if !strings.Contains(resp.Error.Message, "sec") || !strings.Contains(resp.Error.Message, "max_tokens") {
				t.Errorf("refusal %q does not name the persona and max_tokens", resp.Error.Message)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Errorf("%d model calls were made; a refused review must make none", calls)
	}
}
