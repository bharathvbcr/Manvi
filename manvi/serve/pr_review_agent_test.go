package serve

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	sesslog "github.com/bharathvbcr/Manvi/manvi/session"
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
}

func (g *fakePRReviewGrepClient) Search(_ context.Context, req dcgrep.Request) (*dcgrep.Result, error) {
	g.mu.Lock()
	g.queries = append(g.queries, req.Pattern)
	g.mu.Unlock()
	return &dcgrep.Result{
		OK: true,
		Matches: []dcgrep.Match{
			{Path: "a.go", LineNumber: 4, Line: "func A() int { return 2 }"},
		},
	}, nil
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
			Messages   []json.RawMessage `json:"messages"`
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
			NewBedrock:   func() llm.Provider { return fakeBedrockProvider(srv) },
			GrepClient:   func(string) PRReviewGrepClient { return fakeGrep },
			Store:        fakeStore,
			SessionStore: sessStore,
		},
		noGateRigor: true,
	}

	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head,
		TaskID:         "TASK-42",
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 2_000_000_000},
	})
	if rpcErr != nil {
		t.Fatalf("RunPRReview rpcErr: %+v", rpcErr)
	}
	if !res.OK {
		t.Fatalf("review not OK: %s; reviewers=%+v", res.Summary, res.ReviewRecord.Reviewers)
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
