package serve

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	sesslog "github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type fakePRReviewStore struct {
	mu       sync.Mutex
	acquired []string
	released []string
	appended []dc.ReviewRecord
}

func (s *fakePRReviewStore) Acquire(_ context.Context, req store.AcquireRequest) (*store.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquired = append(s.acquired, req.TaskID+":"+req.Owner)
	return &store.Lease{ID: "lease-id-1", TaskID: req.TaskID, Owner: req.Owner, Token: "lease-tok-1"}, nil
}

func (s *fakePRReviewStore) Release(_ context.Context, taskID, token string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = append(s.released, taskID+":"+token)
	return true, nil
}

func (s *fakePRReviewStore) ReviewAppend(_ context.Context, record dc.ReviewRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appended = append(s.appended, record)
	return int64(len(s.appended)), nil
}

type fakePRReviewGrepClient struct {
	mu      sync.Mutex
	queries []string
	matches []dcgrep.Match
}

func (g *fakePRReviewGrepClient) Search(_ context.Context, req dcgrep.Request) (*dcgrep.Result, error) {
	g.mu.Lock()
	g.queries = append(g.queries, req.Pattern)
	matches := g.matches
	g.mu.Unlock()
	if len(matches) == 0 {
		matches = []dcgrep.Match{
			{Path: "a.go", LineNumber: 4, Line: "func A() int { return 2 }"},
		}
	}
	return &dcgrep.Result{
		OK:      true,
		Matches: matches,
	}, nil
}

type fakePRReviewDevmapClient struct {
	outlineJSON []byte
	impactJSON  []byte
}

func (d *fakePRReviewDevmapClient) Status(_ context.Context) (*mapclient.Status, error) {
	return &mapclient.Status{}, nil
}

func (d *fakePRReviewDevmapClient) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	if q.Kind == "outline" {
		return mapclient.AdvancedResult{Data: d.outlineJSON}, nil
	}
	return mapclient.AdvancedResult{Data: d.impactJSON}, nil
}

func TestPRReviewAgentSessionStoreLeaseAndReadOnlyTools(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	fakeStore := &fakePRReviewStore{}
	fakeGrep := &fakePRReviewGrepClient{}
	sessStore := sesslog.NewStore(t.TempDir())

	var (
		mu             sync.Mutex
		seenTools      []string
		sawToolResults int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		var payload struct {
			Messages   []jsontext.Value `json:"messages"`
			ToolConfig struct {
				Tools []struct {
					ToolSpec struct {
						Name string `json:"name"`
					} `json:"toolSpec"`
				} `json:"tools"`
			} `json:"toolConfig"`
		}
		_ = json.Unmarshal(raw, &payload)

		mu.Lock()
		for _, td := range payload.ToolConfig.Tools {
			seenTools = append(seenTools, td.ToolSpec.Name)
		}
		if len(payload.Messages) > 1 && strings.Contains(string(raw), "func A() int { return 2 }") {
			sawToolResults++
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		if len(payload.Messages) == 1 {
			frames := [][]byte{
				encodeConverseFrame(t, "messageStart", []byte(`{"role":"assistant"}`)),
				encodeConverseFrame(t, "contentBlockStart", []byte(`{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"call-grep-1","name":"review_grep"}}}`)),
				encodeConverseFrame(t, "contentBlockDelta", []byte(`{"contentBlockIndex":0,"delta":{"toolUse":{"input":"{\"pattern\":\"func A\"}"}}}`)),
				encodeConverseFrame(t, "contentBlockStop", []byte(`{"contentBlockIndex":0}`)),
				encodeConverseFrame(t, "messageStop", []byte(`{"stopReason":"tool_use"}`)),
				encodeConverseFrame(t, "metadata", []byte(`{"usage":{"inputTokens":120,"outputTokens":30},"serviceTier":{"type":"flex"}}`)),
			}
			for _, f := range frames {
				_, _ = w.Write(f)
			}
			return
		}
		textDelta, _ := json.Marshal(map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": `{"summary":"Verified func A via review_grep.","findings":[]}`},
		})
		frames := [][]byte{
			encodeConverseFrame(t, "messageStart", []byte(`{"role":"assistant"}`)),
			encodeConverseFrame(t, "contentBlockDelta", textDelta),
			encodeConverseFrame(t, "messageStop", []byte(`{"stopReason":"end_turn"}`)),
			encodeConverseFrame(t, "metadata", []byte(`{"usage":{"inputTokens":160,"outputTokens":40},"serviceTier":{"type":"flex"}}`)),
		}
		for _, f := range frames {
			_, _ = w.Write(f)
		}
	}))
	t.Cleanup(srv.Close)

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
			AllowBuiltinRedaction: true,
			GrepClient:            func(string) PRReviewGrepClient { return fakeGrep },
			Store:                 fakeStore,
			SessionStore:          sessStore,
		},
		noGateRigor: true,
	}

	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head,
		TaskID:         "TASK-42",
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if rpcErr != nil {
		t.Fatalf("RunPRReview rpcErr: %+v", rpcErr)
	}
	if !res.OK {
		t.Fatalf("review not OK: %s; reviewers=%+v", res.Summary, res.ReviewRecord.Reviewers)
	}
	if res.ReviewRecord.Harness != "manvi-serve" {
		t.Fatalf("ReviewRecord.Harness = %q, want manvi-serve", res.ReviewRecord.Harness)
	}
	if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("expected Isolation.Probe=%s, got %+v", dc.IsolationPassed, res.ReviewRecord.Isolation)
	}
	if len(res.SessionIDs) < dc.MinIndependentReviewers {
		t.Fatalf("session_ids = %v, want >= %d", res.SessionIDs, dc.MinIndependentReviewers)
	}
	seenIDs := make(map[string]struct{}, len(res.SessionIDs))
	for _, sid := range res.SessionIDs {
		if _, dup := seenIDs[sid]; dup {
			t.Fatalf("duplicate persona session ID %q", sid)
		}
		seenIDs[sid] = struct{}{}
		loaded, _, err := sessStore.Load(sid)
		if err != nil {
			t.Fatalf("load session %q from store: %v", sid, err)
		}
		if loaded.Len() == 0 {
			t.Fatalf("session %q persisted with 0 entries", sid)
		}
	}

	if res.LeaseID != "lease-id-1" {
		t.Fatalf("lease_id = %q, want lease-id-1", res.LeaseID)
	}
	if len(fakeStore.acquired) != 1 || len(fakeStore.released) != 1 {
		t.Fatalf("expected 1 acquire and 1 release, got acquired=%v released=%v", fakeStore.acquired, fakeStore.released)
	}
	if res.StoreReviewID != 1 || len(fakeStore.appended) != 1 {
		t.Fatalf("expected signed dc.ReviewRecord persisted via ReviewAppend, got store_review_id=%d appended=%d", res.StoreReviewID, len(fakeStore.appended))
	}
	if fakeStore.appended[0].Signature == "" {
		t.Fatalf("persisted dc.ReviewRecord is missing Ed25519 signature")
	}

	fakeGrep.mu.Lock()
	grepCount := len(fakeGrep.queries)
	fakeGrep.mu.Unlock()
	if grepCount < dc.MinIndependentReviewers {
		t.Fatalf("expected each persona to invoke review_grep via agent.Loop, got %d calls", grepCount)
	}

	mu.Lock()
	toolsCopy := append([]string(nil), seenTools...)
	resultsCount := sawToolResults
	mu.Unlock()
	if resultsCount < dc.MinIndependentReviewers {
		t.Fatalf("expected scrubbed review_grep tool results to reach provider on step 2 for each persona, got %d", resultsCount)
	}
	if len(toolsCopy) == 0 {
		t.Fatal("expected read-only review_grep tool to be offered to reviewer personas")
	}
	for _, name := range toolsCopy {
		if !strings.HasPrefix(name, "review_") {
			t.Fatalf("non-read-only tool %q exposed to reviewer persona", name)
		}
	}
}

func TestPRReviewToolsFilterSecretPathsAndScrubOutput(t *testing.T) {
	const fakeAWSKey = "AKIAIOSFODNN7EXAMPLE"
	grepClient := &fakePRReviewGrepClient{
		matches: []dcgrep.Match{
			{Path: ".env", LineNumber: 1, Line: "DB_PASS=supersecret"},
			{Path: "keys/server.pem", LineNumber: 1, Line: "-----BEGIN PRIVATE KEY-----"},
			{Path: "pkg/config.go", LineNumber: 12, Line: "key := \"" + fakeAWSKey + "\""},
		},
	}
	devmapClient := &fakePRReviewDevmapClient{
		outlineJSON: []byte(`{"path":"pkg/config.go","symbols":["Load"],"note":"` + fakeAWSKey + `"}`),
		impactJSON:  []byte(`{"symbol":"Load","callers":[{"path":".env","line":1},{"path":"pkg/main.go","line":9,"snippet":"` + fakeAWSKey + `"}]}`),
	}

	dcScrubber := &dcredact.Scrubber{}
	reg, _ := buildPRReviewToolRegistry(bus.New(), grepClient, devmapClient, dcScrubber, nil)
	ctx := context.Background()

	// 1. review_grep refuses secret path argument directly.
	res := reg.Run(ctx, tools.Call{Name: toolReviewGrep, Arguments: []byte(`{"pattern":"secret","path":".env"}`)})
	if !res.IsError || !strings.Contains(res.Text, "secret-path") {
		t.Fatalf("expected review_grep to refuse .env path, got %+v", res)
	}

	// 2. review_grep drops secret-path matches and scrubs remaining matches via dcredact.
	res = reg.Run(ctx, tools.Call{Name: toolReviewGrep, Arguments: []byte(`{"pattern":"key"}`)})
	if res.IsError {
		t.Fatalf("review_grep failed: %s", res.Text)
	}
	if strings.Contains(res.Text, ".env") || strings.Contains(res.Text, "server.pem") || strings.Contains(res.Text, "DB_PASS") {
		t.Fatalf("secret path leaked through review_grep:\n%s", res.Text)
	}
	if strings.Contains(res.Text, fakeAWSKey) {
		t.Fatalf("AWS key not scrubbed from review_grep output:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "pkg/config.go") {
		t.Fatalf("expected non-secret match in review_grep output:\n%s", res.Text)
	}

	// 3. review_devmap_outline refuses secret path and scrubs non-secret outline.
	res = reg.Run(ctx, tools.Call{Name: toolReviewDevmapOutline, Arguments: []byte(`{"path":".env"}`)})
	if !res.IsError || !strings.Contains(res.Text, "secret-path") {
		t.Fatalf("expected review_devmap_outline to refuse .env path, got %+v", res)
	}
	res = reg.Run(ctx, tools.Call{Name: toolReviewDevmapOutline, Arguments: []byte(`{"path":"pkg/config.go"}`)})
	if res.IsError || strings.Contains(res.Text, fakeAWSKey) {
		t.Fatalf("review_devmap_outline should succeed and scrub AWS key, got %+v", res)
	}

	// 4. review_devmap_impact filters out secret-path entries and scrubs output.
	res = reg.Run(ctx, tools.Call{Name: toolReviewDevmapImpact, Arguments: []byte(`{"since":"0123456789abcdef0123456789abcdef01234567"}`)})
	if res.IsError {
		t.Fatalf("review_devmap_impact failed: %s", res.Text)
	}
	if strings.Contains(res.Text, ".env") {
		t.Fatalf("secret path leaked through review_devmap_impact:\n%s", res.Text)
	}
	if strings.Contains(res.Text, fakeAWSKey) {
		t.Fatalf("AWS key not scrubbed from review_devmap_impact output:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "pkg/main.go") {
		t.Fatalf("expected non-secret caller in review_devmap_impact output:\n%s", res.Text)
	}

	// 5. Fail closed when dcredact errors (RequireBinary with nil client).
	failingReg, _ := buildPRReviewToolRegistry(bus.New(), grepClient, devmapClient, &dcredact.Scrubber{RequireBinary: true}, nil)
	res = failingReg.Run(ctx, tools.Call{Name: toolReviewGrep, Arguments: []byte(`{"pattern":"key"}`)})
	if !res.IsError || !strings.Contains(res.Text, "dcredact") {
		t.Fatalf("expected fail-closed error when dcredact fails, got %+v", res)
	}
}

func TestPRReviewBudgetReservationScalesWithMaxSteps(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	oneStepCap := reserveFor(t, 4096) * 3 // comfortably covers 2 reviewers * 1 step, but not 2 reviewers * 6 steps

	mod1, _ := reviewModuleWith(t, nil)
	mod1.Deps.MaxReviewerSteps = 1
	resp1 := reviewRaw(t, mod1, PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: oneStepCap},
	})
	if !resp1.OK {
		t.Fatalf("1-step review should fit oneStepCap (%d), got error: %+v", oneStepCap, resp1.Error)
	}

	mod6, _ := reviewModuleWith(t, nil)
	mod6.Deps.MaxReviewerSteps = 6
	resp6 := reviewRaw(t, mod6, PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: oneStepCap},
	})
	if resp6.OK || resp6.Error == nil || resp6.Error.Code != ErrBudgetExceeded {
		t.Fatalf("6-step review should fail budget reservation against 1-step cap (%d), got OK=%v err=%+v", oneStepCap, resp6.OK, resp6.Error)
	}
}

func TestPRReviewRequiresEgressConsentForNonLocalProviders(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	mod, calls := reviewModuleWith(t, nil)

	_, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		// EgressConsent deliberately omitted.
	})
	if rpcErr == nil {
		t.Fatal("expected refusal when egress_consent is missing for non-local provider")
	}
	if !strings.Contains(rpcErr.Message, "egress_consent") {
		t.Fatalf("unexpected error: %+v", rpcErr)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected 0 provider calls when egress consent is refused, got %d", len(*calls))
	}

	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if rpcErr != nil || !res.OK {
		t.Fatalf("expected success with egress_consent.approved=true, got res.OK=%v err=%+v", res.OK, rpcErr)
	}
}
