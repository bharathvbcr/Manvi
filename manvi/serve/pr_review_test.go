package serve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	batchbedrock "github.com/bharathvbcr/Manvi/manvi/batch/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// encodeConverseFrame encodes one AWS EventStream message carrying a
// ConverseStream event: string headers :message-type, :event-type and
// :content-type, then the JSON payload.
func encodeConverseFrame(t *testing.T, eventType string, payload []byte) []byte {
	t.Helper()
	var headers bytes.Buffer
	for _, h := range [][2]string{{":message-type", "event"}, {":event-type", eventType}, {":content-type", "application/json"}} {
		headers.WriteByte(byte(len(h[0])))
		headers.WriteString(h[0])
		headers.WriteByte(7) // string value type
		_ = binary.Write(&headers, binary.BigEndian, uint16(len(h[1])))
		headers.WriteString(h[1])
	}
	totalLen := uint32(12 + headers.Len() + len(payload) + 4)
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, totalLen)
	_ = binary.Write(&buf, binary.BigEndian, uint32(headers.Len()))
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(buf.Bytes()))
	buf.Write(headers.Bytes())
	buf.Write(payload)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(buf.Bytes()))
	return buf.Bytes()
}

func makeTestGitRepo(t *testing.T) (repoDir, baseSHA, head1SHA, head2SHA string) {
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
	if err := os.WriteFile(filepath.Join(resolved, "a.go"), []byte("package main\n\nfunc A() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resolved, "b.go"), []byte("package main\n\nfunc B() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(resolved, "a.go"), []byte("package main\n\nfunc A() int { return 10 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "-m", "change a")
	head1SHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(resolved, "b.go"), []byte("package main\n\nfunc B() int { return 20 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "b.go")
	runGit("commit", "-m", "change b")
	head2SHA = runGit("rev-parse", "HEAD")

	return resolved, baseSHA, head1SHA, head2SHA
}

type recordedBedrockCall struct {
	System []struct {
		Text string `json:"text"`
	} `json:"system"`
	ServiceTier struct {
		Type string `json:"type"`
	} `json:"serviceTier"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"messages"`
	ToolConfig *struct {
		Tools []any `json:"tools"`
	} `json:"toolConfig"`
}

func startFakeBedrock(t *testing.T, responder func(callIdx int, body recordedBedrockCall) string) (*httptest.Server, *[]recordedBedrockCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []recordedBedrockCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed recordedBedrockCall
		_ = json.Unmarshal(raw, &parsed)
		mu.Lock()
		idx := len(calls)
		calls = append(calls, parsed)
		mu.Unlock()

		reply := responder(idx, parsed)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		textDelta, _ := json.Marshal(map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": reply},
		})
		frames := [][]byte{
			encodeConverseFrame(t, "messageStart", []byte(`{"role":"assistant"}`)),
			encodeConverseFrame(t, "contentBlockDelta", textDelta),
			encodeConverseFrame(t, "messageStop", []byte(`{"stopReason":"end_turn"}`)),
			encodeConverseFrame(t, "metadata", []byte(`{"usage":{"inputTokens":150,"outputTokens":60},"serviceTier":{"type":"flex"}}`)),
		}
		for _, f := range frames {
			_, _ = w.Write(f)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type fakeAutoFixChecker struct {
	verdict string
	called  bool
}

func (f *fakeAutoFixChecker) VerifyPaths(_ context.Context, _ []string, _ string, _ devcouncil.Baseline) devcouncil.PathReport {
	f.called = true
	return devcouncil.PathReport{Verdict: f.verdict}
}

func (f *fakeAutoFixChecker) ExistingPaths(paths []string) (present, missing []string) {
	return paths, nil
}

func TestPRReviewMultiPersonaSignedAndMetered(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// Commit trusted signer in .devcouncil/review_signers.json for verification.
	signersDir := filepath.Join(repoDir, ".devcouncil")
	if err := os.MkdirAll(signersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	signersJSON, _ := json.Marshal(map[string]any{
		"signers": []map[string]string{
			{"key_id": "test-pr-signer", "public_key": base64.StdEncoding.EncodeToString(pub)},
		},
	})
	if err := os.WriteFile(filepath.Join(signersDir, "review_signers.json"), signersJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	srv, calls := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx == 0 {
			return `{"summary":"Security OK","findings":[{"id":"sec-1","severity":"major","path":"a.go","line":3,"summary":"Validate return value bounds"}]}`
		}
		return `{"summary":"Correctness note","findings":[{"id":"cor-1","severity":"nit","path":"a.go","line":3,"summary":"Document magic constant 10"}]}`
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
			SigningKeyID: "test-pr-signer",
			SigningKey:   priv,
		},
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   42,
		DevMapSlices: []PRDevMapSlice{{Path: "a.go", ImpactedSymbols: []string{"A"}, AffectedTests: []string{"TestA"}}},
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000, // $5
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{
		ID:     "rev-1",
		Op:     OpWorkReviewPR,
		Params: paramsRaw,
	})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}

	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, got false")
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 isolated Bedrock calls, got %d", len(*calls))
	}
	for i, c := range *calls {
		if c.ServiceTier.Type != llm.ServiceTierFlex {
			t.Errorf("call %d service_tier = %q, want %q", i, c.ServiceTier.Type, llm.ServiceTierFlex)
		}
		if len(c.Messages) != 1 {
			t.Errorf("call %d had %d messages, want 1 isolated message", i, len(c.Messages))
		}
		if c.ToolConfig != nil && len(c.ToolConfig.Tools) != 0 {
			t.Errorf("call %d exposed %d tools, want 0 (read-only)", i, len(c.ToolConfig.Tools))
		}
	}

	// Verify Ed25519 signature and dc.ReviewRecord invariants.
	if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("isolation probe = %q, want %q", res.ReviewRecord.Isolation.Probe, dc.IsolationPassed)
	}
	completed := 0
	for _, r := range res.ReviewRecord.Reviewers {
		if r.Status == dc.ReviewerCompleted {
			completed++
		}
	}
	if completed < dc.MinIndependentReviewers {
		t.Fatalf("completed reviewers = %d, want >= %d", completed, dc.MinIndependentReviewers)
	}
	trusted, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}
	if err := res.ReviewRecord.VerifySignature(trusted); err != nil {
		t.Fatalf("VerifySignature failed: %v", err)
	}
	if res.Budget.SettledCalls != 2 || res.Budget.SettledNanoUSD <= 0 {
		t.Fatalf("unexpected budget settlement: %+v", res.Budget)
	}
	if len(res.Comments) != 2 {
		t.Fatalf("expected 2 inline comments, got %d", len(res.Comments))
	}
}

func TestPRReviewIncrementalDiffSkipsUnchangedFiles(t *testing.T) {
	repoDir, baseSHA, head1SHA, head2SHA := makeTestGitRepo(t)
	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"Looks good","findings":[]}`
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
		CheckoutPath:    repoDir,
		BaseSHA:         baseSHA,
		HeadSHA:         head2SHA,
		LastReviewedSHA: head1SHA,
		DevMapSlices: []PRDevMapSlice{
			{Path: "a.go", ImpactedSymbols: []string{"A"}},
			{Path: "b.go", ImpactedSymbols: []string{"B"}},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "inc-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.IncrementalFromSHA != head1SHA {
		t.Fatalf("incremental_from_sha = %q, want %q", res.IncrementalFromSHA, head1SHA)
	}
	if !slices.Equal(res.FilesReviewed, []string{"b.go"}) {
		t.Fatalf("files_reviewed = %v, want [b.go]", res.FilesReviewed)
	}
	if !slices.Equal(res.FilesSkipped, []string{"a.go"}) {
		t.Fatalf("files_skipped = %v, want [a.go]", res.FilesSkipped)
	}
	if len(*calls) != 2 || strings.Contains((*calls)[0].Messages[0].Content[0].Text, "func A()") {
		t.Fatalf("expected incremental prompt to omit unchanged a.go diff")
	}
}

func TestPRReviewBudgetExhaustedFailsClosed(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"should not run","findings":[]}`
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

	// 1 nano-USD is below any reservation bound -> zero provider calls admitted.
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "bud-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if resps[0].OK {
		t.Fatalf("expected budget failure, got OK")
	}
	if resps[0].Error == nil || resps[0].Error.Code != ErrBudgetExceeded {
		t.Fatalf("expected %s, got %+v", ErrBudgetExceeded, resps[0].Error)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected 0 unbudgeted Bedrock calls, got %d", len(*calls))
	}
}

func TestPRReviewOptInAutoFixVerifiedAndSkipsFork(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	checker := &fakeAutoFixChecker{verdict: devcouncil.VerdictPassed}
	srv, _ := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx < 2 {
			return `{"summary":"Found bug","findings":[{"id":"bug-1","severity":"major","path":"a.go","line":3,"summary":"Return 42 instead of 10"}]}`
		}
		return "--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n package main\n \n-func A() int { return 10 }\n+func A() int { return 42 }\n"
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
			NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) {
				return checker, nil
			},
			Devmap: func(string) DevmapClient { return &fakeDevmap{} },
		},
	}

	// Non-fork auto-fix succeeds and verifies in isolated worktree.
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true, IsFork: false},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "af-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr auto-fix failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.AutoFix == nil || !res.AutoFix.Verified || !strings.Contains(res.AutoFix.PatchDiff, "return 42") {
		t.Fatalf("expected verified auto-fix patch, got %+v", res.AutoFix)
	}
	if !checker.called {
		t.Fatalf("expected dcverify checker to run on isolated auto-fix worktree")
	}
	// Original checkout must remain unmodified!
	origBytes, _ := os.ReadFile(filepath.Join(repoDir, "a.go"))
	if !strings.Contains(string(origBytes), "return 10") {
		t.Fatalf("original checkout was mutated: %s", string(origBytes))
	}

	// Fork PR must skip auto-fix safely.
	forkParamsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true, IsFork: true},
	})
	forkResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "af-fork", Op: OpWorkReviewPR, Params: forkParamsRaw})
	if !forkResps[0].OK {
		t.Fatalf("fork review failed: %+v", forkResps[0].Error)
	}
	var forkRes PRReviewResult
	if err := json.Unmarshal(forkResps[0].Result, &forkRes); err != nil {
		t.Fatal(err)
	}
	if forkRes.AutoFix == nil || forkRes.AutoFix.Verified || !strings.Contains(forkRes.AutoFix.SkippedReason, "fork") {
		t.Fatalf("expected fork auto-fix skip, got %+v", forkRes.AutoFix)
	}
}

type stubBatchS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	deleted []string
}

func newStubBatchS3() *stubBatchS3 {
	return &stubBatchS3{objects: map[string][]byte{}}
}

func (s *stubBatchS3) put(bucket, key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[bucket+"/"+strings.TrimLeft(key, "/")] = append([]byte(nil), data...)
}

func (s *stubBatchS3) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

func (s *stubBatchS3) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trimmed := strings.TrimLeft(r.URL.Path, "/")
		parts := strings.SplitN(trimmed, "/", 2)
		bucket := parts[0]
		key := ""
		if len(parts) == 2 {
			key = parts[1]
		}
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			s.put(bucket, key, body)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if r.URL.Query().Get("list-type") == "2" {
				prefix := r.URL.Query().Get("prefix")
				s.mu.Lock()
				type content struct {
					Key string `xml:"Key"`
				}
				type listResp struct {
					XMLName     xml.Name  `xml:"ListBucketResult"`
					IsTruncated bool      `xml:"IsTruncated"`
					Contents    []content `xml:"Contents"`
				}
				var resp listResp
				bucketPrefix := bucket + "/"
				for fullKey := range s.objects {
					if !strings.HasPrefix(fullKey, bucketPrefix) {
						continue
					}
					k := strings.TrimPrefix(fullKey, bucketPrefix)
					if strings.HasPrefix(k, prefix) {
						resp.Contents = append(resp.Contents, content{Key: k})
					}
				}
				s.mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				_ = xml.NewEncoder(w).Encode(resp)
				return
			}
			s.mu.Lock()
			data, ok := s.objects[bucket+"/"+strings.TrimLeft(key, "/")]
			s.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			s.mu.Lock()
			fullKey := bucket + "/" + strings.TrimLeft(key, "/")
			delete(s.objects, fullKey)
			s.deleted = append(s.deleted, fullKey)
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

type stubBatchBedrock struct {
	mu          sync.Mutex
	jobs        map[string]*batchbedrock.JobInfo
	createCalls int
}

func newStubBatchBedrock() *stubBatchBedrock {
	return &stubBatchBedrock{jobs: map[string]*batchbedrock.JobInfo{}}
}

func (b *stubBatchBedrock) setStatus(jobARN, status, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if j, ok := b.jobs[jobARN]; ok {
		j.Status = status
		j.Message = msg
	}
}

func (b *stubBatchBedrock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			b.mu.Lock()
			defer b.mu.Unlock()
			b.createCalls++
			var req struct {
				JobName          string `json:"jobName"`
				ModelID          string `json:"modelId"`
				OutputDataConfig struct {
					S3OutputDataConfig struct {
						S3URI string `json:"s3Uri"`
					} `json:"s3OutputDataConfig"`
				} `json:"outputDataConfig"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			arn := fmt.Sprintf("arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/%s-%d", req.JobName, b.createCalls)
			b.jobs[arn] = &batchbedrock.JobInfo{
				JobARN:  arn,
				JobName: req.JobName,
				ModelID: req.ModelID,
				Status:  batchbedrock.StatusSubmitted,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"jobArn": arn})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
			rawARN := strings.TrimPrefix(r.URL.Path, "/model-invocation-job/")
			arn, err := url.PathUnescape(rawARN)
			if err != nil {
				arn = rawARN
			}
			b.mu.Lock()
			info, ok := b.jobs[arn]
			b.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(info)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestPRReviewSyncRejectsBatchTier(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"should not run","findings":[]}`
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
			{ID: "sec-1", Persona: "security", InferenceTier: llm.ServiceTierBatch},
			{ID: "cor-1", Persona: "correctness", InferenceTier: llm.ServiceTierBatch},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "sync-batch", Op: OpWorkReviewPR, Params: paramsRaw})
	if resps[0].OK {
		t.Fatalf("expected synchronous work.review.pr to reject batch tier, got OK")
	}
	if resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
		t.Fatalf("expected %s, got %+v", ErrBadRequest, resps[0].Error)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected 0 Bedrock calls when batch tier rejected, got %d", len(*calls))
	}
}

func TestPRReviewBatchSubmitPollSettleAndSign(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signersDir := filepath.Join(repoDir, ".devcouncil")
	if err := os.MkdirAll(signersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	signersJSON, _ := json.Marshal(map[string]any{
		"signers": []map[string]string{
			{"key_id": "test-batch-signer", "public_key": base64.StdEncoding.EncodeToString(pub)},
		},
	})
	if err := os.WriteFile(filepath.Join(signersDir, "review_signers.json"), signersJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	s3Stub := newStubBatchS3()
	s3Srv := httptest.NewServer(s3Stub.handler())
	t.Cleanup(s3Srv.Close)

	bedrockStub := newStubBatchBedrock()
	bedrockSrv := httptest.NewServer(bedrockStub.handler())
	t.Cleanup(bedrockSrv.Close)

	stateDir := filepath.Join(t.TempDir(), "batch-state")
	ledgerPath := filepath.Join(t.TempDir(), "batch-ledger.json")

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			SigningKeyID: "test-batch-signer",
			SigningKey:   priv,
			BatchConfig: &batchbedrock.Config{
				Region:          "us-east-1",
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				Bucket:          "manvi-pr-batch-test",
				InputPrefix:     "pr-review/in",
				OutputPrefix:    "pr-review/out",
				RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
				StateDir:        stateDir,
				AccessKeyID:     "AKIAEXAMPLE",
				SecretAccessKey: "secret-example-key",
				HTTPClient:      s3Srv.Client(),
				Now:             func() time.Time { return time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC) },
			},
		},
	}

	// Unbudgeted batch submit must fail closed.
	unbudgetedRaw, _ := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 0},
	})
	unbResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "b-unb", Op: OpWorkReviewPRBatchSubmit, Params: unbudgetedRaw})
	if unbResps[0].OK || unbResps[0].Error == nil || unbResps[0].Error.Code != ErrBadRequest {
		t.Fatalf("expected fail-closed E_BAD_REQUEST on zero budget, got %+v", unbResps[0])
	}

	// Submit batch review with positive budget.
	submitRaw, _ := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   99,
		DevMapSlices: []PRDevMapSlice{{Path: "a.go", ImpactedSymbols: []string{"A"}}},
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			LedgerPath:      ledgerPath,
		},
	})
	subResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "b-sub", Op: OpWorkReviewPRBatchSubmit, Params: submitRaw})
	if !subResps[0].OK {
		t.Fatalf("work.review.pr.batch.submit failed: %+v", subResps[0].Error)
	}
	var subRes PRReviewBatchSubmitResult
	if err := json.Unmarshal(subResps[0].Result, &subRes); err != nil {
		t.Fatal(err)
	}
	if !subRes.OK || subRes.JobARN == "" || subRes.RecordCount != 2 || subRes.ReservedNanoUSD <= 0 {
		t.Fatalf("unexpected submit result: %+v", subRes)
	}
	if s3Stub.count() != 1 {
		t.Fatalf("expected 1 uploaded input JSONL in S3, got %d", s3Stub.count())
	}

	// Poll while InProgress -> Done=false.
	bedrockStub.setStatus(subRes.JobARN, batchbedrock.StatusInProgress, "")
	pollRaw, _ := json.Marshal(PRReviewBatchPollParams{JobARN: subRes.JobARN})
	poll1Resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "b-poll-1", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})
	if !poll1Resps[0].OK {
		t.Fatalf("poll 1 failed: %+v", poll1Resps[0].Error)
	}
	var poll1 PRReviewBatchPollResult
	if err := json.Unmarshal(poll1Resps[0].Result, &poll1); err != nil {
		t.Fatal(err)
	}
	if poll1.Done || poll1.Status != batchbedrock.StatusInProgress {
		t.Fatalf("expected InProgress Done=false, got %+v", poll1)
	}

	// Upload stub batch output JSONL and mark Completed.
	outLines := strings.Join([]string{
		`{"recordId":"security-auditor-1","modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Batch security OK\",\"findings\":[{\"id\":\"sec-b1\",\"severity\":\"major\",\"path\":\"a.go\",\"line\":3,\"summary\":\"Check bounds in A()\"}]}"}],"stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200}}}`,
		`{"recordId":"correctness-reviewer-1","modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Batch correctness OK\",\"findings\":[{\"id\":\"cor-b1\",\"severity\":\"nit\",\"path\":\"a.go\",\"line\":3,\"summary\":\"Add doc comment for A()\"}]}"}],"stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200}}}`,
	}, "\n") + "\n"
	s3Stub.put("manvi-pr-batch-test", "pr-review/out/"+subRes.JobName+"/output.jsonl.out", []byte(outLines))
	bedrockStub.setStatus(subRes.JobARN, batchbedrock.StatusCompleted, "")

	poll2Resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "b-poll-2", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})
	if !poll2Resps[0].OK {
		t.Fatalf("poll 2 failed: %+v", poll2Resps[0].Error)
	}
	var poll2 PRReviewBatchPollResult
	if err := json.Unmarshal(poll2Resps[0].Result, &poll2); err != nil {
		t.Fatal(err)
	}
	if !poll2.Done || !poll2.OK || poll2.Review == nil || !poll2.Review.OK {
		t.Fatalf("expected completed OK batch review, got %+v", poll2)
	}
	if poll2.Review.Budget.InferenceTier != llm.ServiceTierBatch {
		t.Fatalf("expected inference_tier=batch, got %q", poll2.Review.Budget.InferenceTier)
	}
	if len(poll2.Review.Comments) != 2 {
		t.Fatalf("expected 2 inline comments, got %d", len(poll2.Review.Comments))
	}

	// Verify Ed25519 signature against trusted signer.
	trusted, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := poll2.Review.ReviewRecord.VerifySignature(trusted); err != nil {
		t.Fatalf("VerifySignature failed: %v", err)
	}

	// Verify S3 objects were cleaned up.
	if s3Stub.count() != 0 {
		t.Fatalf("expected S3 objects cleaned up after completion, %d remain", s3Stub.count())
	}

	// Verify budget settled at 0.50x on-demand batch rates.
	prices, ok := bedrock.PriceOf(subRes.Model)
	if !ok {
		t.Fatalf("PriceOf(%q) missing", subRes.Model)
	}
	batchChargePerRecord, err := prices.Charge(llm.Usage{InputTokens: 1000, OutputTokens: 200, ServiceTier: llm.ServiceTierBatch})
	if err != nil {
		t.Fatal(err)
	}
	stdChargePerRecord, err := prices.Charge(llm.Usage{InputTokens: 1000, OutputTokens: 200, ServiceTier: llm.ServiceTierDefault})
	if err != nil {
		t.Fatal(err)
	}
	wantBatchTotal := 2 * batchChargePerRecord
	if poll2.Review.Budget.SettledNanoUSD != wantBatchTotal {
		t.Fatalf("settled batch spend = %d, want %d (std=%d)", poll2.Review.Budget.SettledNanoUSD, wantBatchTotal, 2*stdChargePerRecord)
	}
	if wantBatchTotal*2 != 2*stdChargePerRecord {
		t.Fatalf("expected batch rate (%d) to be 0.50x on-demand (%d)", wantBatchTotal, 2*stdChargePerRecord)
	}

	// Idempotent re-poll must not double charge or fail on deleted S3 objects.
	poll3Resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "b-poll-3", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})
	if !poll3Resps[0].OK {
		t.Fatalf("idempotent re-poll failed: %+v", poll3Resps[0].Error)
	}
	ledgerCheck, err := budget.Open(context.Background(), ledgerPath, 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ledgerCheck.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.SpentNanoUSD != wantBatchTotal || len(snap.InFlight) != 0 {
		t.Fatalf("unexpected ledger snapshot after idempotent re-poll: %+v", snap)
	}
}

func TestPRReviewBatchFailureReleasesBudget(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	s3Stub := newStubBatchS3()
	s3Srv := httptest.NewServer(s3Stub.handler())
	t.Cleanup(s3Srv.Close)

	bedrockStub := newStubBatchBedrock()
	bedrockSrv := httptest.NewServer(bedrockStub.handler())
	t.Cleanup(bedrockSrv.Close)

	stateDir := filepath.Join(t.TempDir(), "batch-state-fail")
	ledgerPath := filepath.Join(t.TempDir(), "batch-ledger-fail.json")

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			BatchConfig: &batchbedrock.Config{
				Region:          "us-east-1",
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				Bucket:          "manvi-pr-batch-fail",
				InputPrefix:     "in",
				OutputPrefix:    "out",
				RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
				StateDir:        stateDir,
				AccessKeyID:     "AKIAEXAMPLE",
				SecretAccessKey: "secret-example-key",
				HTTPClient:      s3Srv.Client(),
			},
		},
	}

	submitRaw, _ := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			LedgerPath:      ledgerPath,
		},
	})
	subResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "bf-sub", Op: OpWorkReviewPRBatchSubmit, Params: submitRaw})
	if !subResps[0].OK {
		t.Fatalf("submit failed: %+v", subResps[0].Error)
	}
	var subRes PRReviewBatchSubmitResult
	_ = json.Unmarshal(subResps[0].Result, &subRes)

	bedrockStub.setStatus(subRes.JobARN, batchbedrock.StatusFailed, "internal bedrock error")
	pollRaw, _ := json.Marshal(PRReviewBatchPollParams{JobARN: subRes.JobARN})
	pollResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "bf-poll", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})
	if !pollResps[0].OK {
		t.Fatalf("poll RPC failed: %+v", pollResps[0].Error)
	}
	var pollRes PRReviewBatchPollResult
	_ = json.Unmarshal(pollResps[0].Result, &pollRes)
	if !pollRes.Done || pollRes.OK || pollRes.Status != batchbedrock.StatusFailed {
		t.Fatalf("expected Done=true OK=false Status=Failed, got %+v", pollRes)
	}

	// Verify reservation was released with zero spend.
	ledger, err := budget.Open(context.Background(), ledgerPath, 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.SpentNanoUSD != 0 || len(snap.InFlight) != 0 {
		t.Fatalf("expected released batch budget with 0 spend and 0 in-flight, got %+v", snap)
	}
}

func TestPRReviewBatchCrashRecoveryResumePending(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	s3Stub := newStubBatchS3()
	s3Srv := httptest.NewServer(s3Stub.handler())
	t.Cleanup(s3Srv.Close)

	bedrockStub := newStubBatchBedrock()
	bedrockSrv := httptest.NewServer(bedrockStub.handler())
	t.Cleanup(bedrockSrv.Close)

	stateDir := filepath.Join(t.TempDir(), "batch-state-resume")
	ledgerPath := filepath.Join(t.TempDir(), "batch-ledger-resume.json")
	newBatchCfg := func() *batchbedrock.Config {
		return &batchbedrock.Config{
			Region:          "us-east-1",
			BedrockEndpoint: bedrockSrv.URL,
			S3Endpoint:      s3Srv.URL,
			Bucket:          "manvi-pr-batch-resume",
			InputPrefix:     "in",
			OutputPrefix:    "out",
			RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
			StateDir:        stateDir,
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret-example-key",
			HTTPClient:      s3Srv.Client(),
		}
	}

	// Process 1 submits the batch job and exits before completion.
	mod1 := &PRReviewModule{Deps: PRReviewDeps{BatchConfig: newBatchCfg()}}
	submitRaw, _ := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		PullNumber:   101,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			LedgerPath:      ledgerPath,
		},
	})
	subResps := roundTrip(t, Options{Modules: []Module{mod1}}, Request{ID: "br-sub", Op: OpWorkReviewPRBatchSubmit, Params: submitRaw})
	if !subResps[0].OK {
		t.Fatalf("submit failed: %+v", subResps[0].Error)
	}
	var subRes PRReviewBatchSubmitResult
	_ = json.Unmarshal(subResps[0].Result, &subRes)

	// AWS completes the job while process is down.
	outLines := strings.Join([]string{
		`{"recordId":"security-auditor-1","modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Recovered security OK\",\"findings\":[]}"}],"stop_reason":"end_turn","usage":{"input_tokens":500,"output_tokens":100}}}`,
		`{"recordId":"correctness-reviewer-1","modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Recovered correctness OK\",\"findings\":[]}"}],"stop_reason":"end_turn","usage":{"input_tokens":500,"output_tokens":100}}}`,
	}, "\n") + "\n"
	s3Stub.put("manvi-pr-batch-resume", "out/"+subRes.JobName+"/output.jsonl.out", []byte(outLines))
	bedrockStub.setStatus(subRes.JobARN, batchbedrock.StatusCompleted, "")

	// Process 2 starts fresh and resumes pending checkpoints via Worker.ResumePending.
	mod2 := &PRReviewModule{Deps: PRReviewDeps{BatchConfig: newBatchCfg()}}
	resumed, err := mod2.ResumePending(context.Background())
	if err != nil {
		t.Fatalf("ResumePending failed: %v", err)
	}
	if len(resumed) != 1 || !resumed[0].Done || !resumed[0].OK || resumed[0].Review == nil {
		t.Fatalf("unexpected resumed results: %+v", resumed)
	}
	if s3Stub.count() != 0 {
		t.Fatalf("expected S3 cleanup on ResumePending, %d objects remain", s3Stub.count())
	}

	// Polling via RPC after ResumePending returns the cached completed review without duplicate charges.
	pollRaw, _ := json.Marshal(PRReviewBatchPollParams{JobARN: subRes.JobARN})
	pollResps := roundTrip(t, Options{Modules: []Module{mod2}}, Request{ID: "br-poll", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})
	if !pollResps[0].OK {
		t.Fatalf("post-resume poll failed: %+v", pollResps[0].Error)
	}
	var pollRes PRReviewBatchPollResult
	_ = json.Unmarshal(pollResps[0].Result, &pollRes)
	if !pollRes.Done || !pollRes.OK || pollRes.Review == nil {
		t.Fatalf("unexpected post-resume poll result: %+v", pollRes)
	}

	ledger, err := budget.Open(context.Background(), ledgerPath, 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Settled != 1 || snap.SpentNanoUSD != resumed[0].Review.Budget.SettledNanoUSD {
		t.Fatalf("expected exactly 1 settled batch charge without duplicates, got %+v", snap)
	}
}
