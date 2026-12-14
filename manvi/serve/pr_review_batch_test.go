package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	batchbedrock "github.com/bharathvbcr/Manvi/manvi/batch/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

type mockBatchS3 struct {
	mu      sync.Mutex
	objects map[string][]byte // "bucket/key" -> bytes
	deleted []string
}

func newMockBatchS3() *mockBatchS3 {
	return &mockBatchS3{objects: map[string][]byte{}}
}

func (m *mockBatchS3) put(bucket, key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[bucket+"/"+strings.TrimLeft(key, "/")] = append([]byte(nil), data...)
}

func (m *mockBatchS3) get(bucket, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.objects[bucket+"/"+strings.TrimLeft(key, "/")]
	return v, ok
}

func (m *mockBatchS3) objectCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}

func (m *mockBatchS3) handler() http.Handler {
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
			body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			m.put(bucket, key, body)
			w.WriteHeader(http.StatusOK)

		case http.MethodGet:
			if r.URL.Query().Get("list-type") == "2" {
				prefix := r.URL.Query().Get("prefix")
				m.mu.Lock()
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
				for fullKey := range m.objects {
					if !strings.HasPrefix(fullKey, bucketPrefix) {
						continue
					}
					k := strings.TrimPrefix(fullKey, bucketPrefix)
					if strings.HasPrefix(k, prefix) {
						resp.Contents = append(resp.Contents, content{Key: k})
					}
				}
				m.mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				_ = xml.NewEncoder(w).Encode(resp)
				return
			}
			data, ok := m.get(bucket, key)
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)

		case http.MethodDelete:
			m.mu.Lock()
			fullKey := bucket + "/" + strings.TrimLeft(key, "/")
			delete(m.objects, fullKey)
			m.deleted = append(m.deleted, fullKey)
			m.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

type mockBatchBedrockJob struct {
	JobARN           string `json:"jobArn"`
	JobName          string `json:"jobName"`
	ModelID          string `json:"modelId"`
	Status           string `json:"status"`
	Message          string `json:"message,omitempty"`
	OutputDataConfig struct {
		S3OutputDataConfig struct {
			S3URI string `json:"s3Uri"`
		} `json:"s3OutputDataConfig"`
	} `json:"outputDataConfig"`
}

type mockBatchBedrockControl struct {
	mu          sync.Mutex
	jobs        map[string]*mockBatchBedrockJob
	createCalls int
}

func newMockBatchBedrockControl() *mockBatchBedrockControl {
	return &mockBatchBedrockControl{jobs: map[string]*mockBatchBedrockJob{}}
}

func (m *mockBatchBedrockControl) setStatus(jobARN, status, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[jobARN]; ok {
		j.Status = status
		j.Message = msg
	}
}

func (m *mockBatchBedrockControl) outputPrefix(jobARN string) (bucket, prefix string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[jobARN]
	if j == nil {
		return "", ""
	}
	u := strings.TrimPrefix(j.OutputDataConfig.S3OutputDataConfig.S3URI, "s3://")
	b, p, _ := strings.Cut(u, "/")
	return b, p
}

func (m *mockBatchBedrockControl) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var req struct {
				JobName          string `json:"jobName"`
				RoleARN          string `json:"roleArn"`
				ModelID          string `json:"modelId"`
				OutputDataConfig struct {
					S3OutputDataConfig struct {
						S3URI string `json:"s3Uri"`
					} `json:"s3OutputDataConfig"`
				} `json:"outputDataConfig"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			m.mu.Lock()
			m.createCalls++
			arn := fmt.Sprintf("arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/%s-%d", req.JobName, m.createCalls)
			m.jobs[arn] = &mockBatchBedrockJob{
				JobARN:           arn,
				JobName:          req.JobName,
				ModelID:          req.ModelID,
				Status:           batchbedrock.StatusSubmitted,
				OutputDataConfig: req.OutputDataConfig,
			}
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"jobArn": arn})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
			rawARN := strings.TrimPrefix(r.URL.Path, "/model-invocation-job/")
			arn, err := url.PathUnescape(rawARN)
			if err != nil {
				arn = rawARN
			}
			m.mu.Lock()
			info, ok := m.jobs[arn]
			m.mu.Unlock()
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

func makeBatchTestDeps(t *testing.T, s3Srv, bedrockSrv *httptest.Server, stateDir string, priv ed25519.PrivateKey) PRReviewDeps {
	t.Helper()
	return PRReviewDeps{
		SigningKeyID: "test-batch-signer",
		SigningKey:   priv,
		Batch: batchbedrock.Config{
			Region:          "us-east-1",
			BedrockEndpoint: bedrockSrv.URL,
			S3Endpoint:      s3Srv.URL,
			Bucket:          "devcouncil-batch-bucket",
			RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
			StateDir:        stateDir,
			AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			HTTPClient:      s3Srv.Client(),
			Now:             func() time.Time { return time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC) },
		},
	}
}

func installTestReviewSigner(t *testing.T, repoDir string) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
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
	return pub, priv
}

func TestPRReviewBatchSubmitPollRestartResumeAndSettle(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	_, priv := installTestReviewSigner(t, repoDir)

	s3Mock := newMockBatchS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()

	bedrockMock := newMockBatchBedrockControl()
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	stateDir := filepath.Join(t.TempDir(), "batch-state")
	mod1 := &PRReviewModule{Deps: makeBatchTestDeps(t, s3Srv, bedrockSrv, stateDir, priv)}

	// Before submit, ActiveCount is 0 and StateDir has not been created.
	if got := mod1.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount before submit = %d, want 0", got)
	}

	const model = "anthropic.claude-3-7-sonnet-20250219-v1:0"
	submitRaw, err := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   99,
		Personas: []PRReviewBatchPersona{
			{
				ID:            "sec-1",
				Persona:       "security-auditor",
				Model:         model,
				InferenceTier: llm.ServiceTierBatch,
				MaxTokens:     1024,
			},
			{
				ID:            "cor-1",
				Persona:       "correctness-reviewer",
				Model:         model,
				InferenceTier: llm.ServiceTierBatch,
				MaxTokens:     1024,
			},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Submit batch review.
	subResp := roundTrip(t, Options{Modules: []Module{mod1}}, Request{
		ID:     "sub-1",
		Op:     OpWorkReviewPRBatchSubmit,
		Params: submitRaw,
	})[0]
	if !subResp.OK {
		t.Fatalf("work.review.pr.batch.submit failed: %+v", subResp.Error)
	}
	var subRes PRReviewBatchSubmitResult
	if err := json.Unmarshal(subResp.Result, &subRes); err != nil {
		t.Fatalf("unmarshal submit result: %v", err)
	}
	if !subRes.OK || subRes.BatchReviewID == "" || len(subRes.Jobs) != 1 {
		t.Fatalf("unexpected submit result: %+v", subRes)
	}
	jobARN := subRes.Jobs[0].JobARN
	if !strings.HasPrefix(subRes.LedgerPath, stateDir) {
		t.Fatalf("expected durable ledger under %s, got %s", stateDir, subRes.LedgerPath)
	}
	if got := mod1.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after submit = %d, want 1", got)
	}
	if got := CombineBackgroundActivity(nil, nil, nil, nil, mod1)(); got != 1 {
		t.Fatalf("CombineBackgroundActivity = %d, want 1", got)
	}

	// 2. Poll while job is InProgress.
	bedrockMock.setStatus(jobARN, batchbedrock.StatusInProgress, "")
	pollRaw, _ := json.Marshal(PRReviewBatchPollParams{BatchReviewID: subRes.BatchReviewID})
	poll1 := roundTrip(t, Options{Modules: []Module{mod1}}, Request{
		ID:     "poll-1",
		Op:     OpWorkReviewPRBatchPoll,
		Params: pollRaw,
	})[0]
	if !poll1.OK {
		t.Fatalf("in-progress poll failed: %+v", poll1.Error)
	}
	var pollRes1 PRReviewBatchPollResult
	if err := json.Unmarshal(poll1.Result, &pollRes1); err != nil {
		t.Fatal(err)
	}
	if pollRes1.Done || pollRes1.Result != nil || len(pollRes1.Jobs) != 1 || pollRes1.Jobs[0].Status != batchbedrock.StatusInProgress {
		t.Fatalf("unexpected in-progress poll result: %+v", pollRes1)
	}

	// 3. Simulate manvi serve restart: brand new PRReviewModule with same StateDir.
	mod2 := &PRReviewModule{Deps: makeBatchTestDeps(t, s3Srv, bedrockSrv, stateDir, priv)}
	if got := mod2.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after restart = %d, want 1", got)
	}

	// Stage output JSONL in mock S3 and mark job Completed.
	outBucket, outPrefix := bedrockMock.outputPrefix(jobARN)
	secReply, _ := json.Marshal(map[string]any{
		"summary": "Security checked",
		"findings": []map[string]any{
			{"id": "s1", "severity": "major", "path": "a.go", "line": 3, "summary": "Validate output bounds"},
		},
	})
	corReply, _ := json.Marshal(map[string]any{
		"summary": "Correctness checked",
		"findings": []map[string]any{
			{"id": "c1", "severity": "nit", "path": "a.go", "line": 3, "summary": "Document constant 10"},
		},
	})
	rec1, _ := json.Marshal(map[string]any{
		"recordId": "sec-1",
		"modelOutput": map[string]any{
			"content":     []map[string]any{{"type": "text", "text": string(secReply)}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 100, "output_tokens": 50},
		},
	})
	rec2, _ := json.Marshal(map[string]any{
		"recordId": "cor-1",
		"modelOutput": map[string]any{
			"content":     []map[string]any{{"type": "text", "text": string(corReply)}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 80, "output_tokens": 30},
		},
	})
	s3Mock.put(outBucket, outPrefix+"output.jsonl.out", []byte(string(rec1)+"\n"+string(rec2)+"\n"))
	bedrockMock.setStatus(jobARN, batchbedrock.StatusCompleted, "")

	// 4. Call work.review.pr.batch.resume after restart.
	resumeResp := roundTrip(t, Options{Modules: []Module{mod2}}, Request{
		ID:     "res-1",
		Op:     OpWorkReviewPRBatchResume,
		Params: json.RawMessage(`{}`),
	})[0]
	if !resumeResp.OK {
		t.Fatalf("work.review.pr.batch.resume failed: %+v", resumeResp.Error)
	}
	var resumeRes PRReviewBatchResumeResult
	if err := json.Unmarshal(resumeResp.Result, &resumeRes); err != nil {
		t.Fatal(err)
	}
	if !resumeRes.OK || resumeRes.Resumed != 1 || resumeRes.Pending != 0 {
		t.Fatalf("unexpected resume result: %+v", resumeRes)
	}
	if got := mod2.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after resume completion = %d, want 0", got)
	}
	// Verify S3 staged input & output objects were cleaned up.
	if s3Mock.objectCount() != 0 {
		t.Fatalf("expected 0 remaining S3 objects after cleanup, got %d", s3Mock.objectCount())
	}

	// 5. Terminal poll returns signed PRReviewResult with 50% batch-tier settlement.
	poll2 := roundTrip(t, Options{Modules: []Module{mod2}}, Request{
		ID:     "poll-2",
		Op:     OpWorkReviewPRBatchPoll,
		Params: pollRaw,
	})[0]
	if !poll2.OK {
		t.Fatalf("terminal poll failed: %+v", poll2.Error)
	}
	var pollRes2 PRReviewBatchPollResult
	if err := json.Unmarshal(poll2.Result, &pollRes2); err != nil {
		t.Fatal(err)
	}
	if !pollRes2.Done || pollRes2.Result == nil || !pollRes2.Result.OK {
		t.Fatalf("expected completed PRReviewResult, got %+v", pollRes2)
	}

	res := pollRes2.Result
	if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("isolation probe = %q, want %q", res.ReviewRecord.Isolation.Probe, dc.IsolationPassed)
	}
	trusted, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}
	if err := res.ReviewRecord.VerifySignature(trusted); err != nil {
		t.Fatalf("VerifySignature failed: %v", err)
	}
	if len(res.Comments) != 2 {
		t.Fatalf("expected 2 inline comments, got %d", len(res.Comments))
	}

	// Claude 3.7 Sonnet batch tier rates: input=1500, output=7500 nano-USD/token.
	// Total: (100+80)*1500 + (50+30)*7500 = 270000 + 600000 = 870000 nano-USD.
	const wantSettled int64 = 870_000
	if res.Budget.SettledNanoUSD != wantSettled || res.Budget.SettledCalls != 1 || res.Budget.InferenceTier != llm.ServiceTierBatch {
		t.Fatalf("unexpected batch budget summary: %+v (want settled=%d calls=1 tier=batch)", res.Budget, wantSettled)
	}

	// Verify durable ledger on disk has 0 in-flight and exact settled spend.
	ledger, err := budget.Open(context.Background(), subRes.LedgerPath, 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.InFlight) != 0 || snap.SpentNanoUSD != wantSettled || snap.Settled != 1 {
		t.Fatalf("unexpected durable ledger snapshot: %+v", snap)
	}

	// 6. Idempotent poll after completion returns cached signed result.
	poll3 := roundTrip(t, Options{Modules: []Module{mod2}}, Request{
		ID:     "poll-3",
		Op:     OpWorkReviewPRBatchPoll,
		Params: pollRaw,
	})[0]
	if !poll3.OK {
		t.Fatalf("idempotent poll failed: %+v", poll3.Error)
	}
}

func TestPRReviewBatchMultiModelGroupsJobsAndMergesFindings(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	_, priv := installTestReviewSigner(t, repoDir)

	s3Mock := newMockBatchS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()

	bedrockMock := newMockBatchBedrockControl()
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	stateDir := filepath.Join(t.TempDir(), "batch-multi")
	mod := &PRReviewModule{Deps: makeBatchTestDeps(t, s3Srv, bedrockSrv, stateDir, priv)}

	const (
		modelA = "anthropic.claude-3-7-sonnet-20250219-v1:0"
		modelB = "anthropic.claude-3-5-haiku-20241022-v1:0"
	)
	submitRaw, _ := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Personas: []PRReviewBatchPersona{
			{ID: "p-sonnet", Persona: "security-auditor", Model: modelA, InferenceTier: llm.ServiceTierBatch},
			{ID: "p-haiku", Persona: "correctness-reviewer", Model: modelB, InferenceTier: llm.ServiceTierBatch},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})

	subResp := roundTrip(t, Options{Modules: []Module{mod}}, Request{
		ID:     "multi-sub",
		Op:     OpWorkReviewPRBatchSubmit,
		Params: submitRaw,
	})[0]
	if !subResp.OK {
		t.Fatalf("multi-model submit failed: %+v", subResp.Error)
	}
	var subRes PRReviewBatchSubmitResult
	if err := json.Unmarshal(subResp.Result, &subRes); err != nil {
		t.Fatal(err)
	}
	if len(subRes.Jobs) != 2 {
		t.Fatalf("expected 2 Bedrock jobs (one per model), got %d", len(subRes.Jobs))
	}
	if subRes.Jobs[0].Model != modelA || subRes.Jobs[1].Model != modelB {
		t.Fatalf("unexpected job models: %+v", subRes.Jobs)
	}
	if got := mod.ActiveCount(); got != 2 {
		t.Fatalf("ActiveCount = %d, want 2", got)
	}

	// Complete job 1 while job 2 stays InProgress.
	job1ARN := subRes.Jobs[0].JobARN
	job2ARN := subRes.Jobs[1].JobARN
	b1, p1 := bedrockMock.outputPrefix(job1ARN)
	r1Reply, _ := json.Marshal(map[string]any{
		"summary":  "Sonnet finding",
		"findings": []map[string]any{{"id": "f1", "severity": "blocker", "path": "a.go", "line": 3, "summary": "Critical issue from Sonnet"}},
	})
	rec1, _ := json.Marshal(map[string]any{
		"recordId": "p-sonnet",
		"modelOutput": map[string]any{
			"content":     []map[string]any{{"type": "text", "text": string(r1Reply)}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 100, "output_tokens": 40},
		},
	})
	s3Mock.put(b1, p1+"out.jsonl.out", append(rec1, '\n'))
	bedrockMock.setStatus(job1ARN, batchbedrock.StatusCompleted, "")
	bedrockMock.setStatus(job2ARN, batchbedrock.StatusInProgress, "")

	pollRaw, _ := json.Marshal(PRReviewBatchPollParams{BatchReviewID: subRes.BatchReviewID})
	poll1 := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "m-poll-1", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})[0]
	if !poll1.OK {
		t.Fatalf("poll 1 failed: %+v", poll1.Error)
	}
	var pr1 PRReviewBatchPollResult
	_ = json.Unmarshal(poll1.Result, &pr1)
	if pr1.Done || pr1.Result != nil {
		t.Fatalf("expected Done=false while job 2 in progress, got %+v", pr1)
	}
	if got := mod.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after job 1 completed = %d, want 1", got)
	}

	// Now complete job 2.
	b2, p2 := bedrockMock.outputPrefix(job2ARN)
	r2Reply, _ := json.Marshal(map[string]any{
		"summary":  "Haiku finding",
		"findings": []map[string]any{{"id": "f2", "severity": "nit", "path": "a.go", "line": 1, "summary": "Style nit from Haiku"}},
	})
	rec2, _ := json.Marshal(map[string]any{
		"recordId": "p-haiku",
		"modelOutput": map[string]any{
			"content":     []map[string]any{{"type": "text", "text": string(r2Reply)}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 100, "output_tokens": 20},
		},
	})
	s3Mock.put(b2, p2+"out.jsonl.out", append(rec2, '\n'))
	bedrockMock.setStatus(job2ARN, batchbedrock.StatusCompleted, "")

	poll2 := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "m-poll-2", Op: OpWorkReviewPRBatchPoll, Params: pollRaw})[0]
	if !poll2.OK {
		t.Fatalf("poll 2 failed: %+v", poll2.Error)
	}
	var pr2 PRReviewBatchPollResult
	_ = json.Unmarshal(poll2.Result, &pr2)
	if !pr2.Done || pr2.Result == nil || !pr2.Result.OK {
		t.Fatalf("expected merged PRReviewResult, got %+v", pr2)
	}
	if len(pr2.Result.Comments) != 2 || len(pr2.Result.ReviewRecord.Reviewers) != 2 {
		t.Fatalf("expected 2 merged findings and 2 reviewers, got comments=%d reviewers=%d",
			len(pr2.Result.Comments), len(pr2.Result.ReviewRecord.Reviewers))
	}
	if pr2.Result.Budget.SettledCalls != 2 {
		t.Fatalf("expected 2 settled batch calls, got %d", pr2.Result.Budget.SettledCalls)
	}
	if got := mod.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after all jobs complete = %d, want 0", got)
	}
	if s3Mock.objectCount() != 0 {
		t.Fatalf("expected 0 remaining S3 objects, got %d", s3Mock.objectCount())
	}
	trusted, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := pr2.Result.ReviewRecord.VerifySignature(trusted); err != nil {
		t.Fatalf("merged ReviewRecord signature verification failed: %v", err)
	}
}

func TestPRReviewBatchGuardrailsConfigAndBudget(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	s3Mock := newMockBatchS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()
	bedrockMock := newMockBatchBedrockControl()
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	validParamsRaw, _ := json.Marshal(PRReviewBatchSubmitParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})

	cases := []struct {
		name     string
		cfg      batchbedrock.Config
		params   json.RawMessage
		wantCode string
	}{
		{
			name: "missing S3 bucket",
			cfg: batchbedrock.Config{
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
				StateDir:        filepath.Join(t.TempDir(), "s1"),
			},
			params:   validParamsRaw,
			wantCode: ErrDependency,
		},
		{
			name: "missing IAM role ARN",
			cfg: batchbedrock.Config{
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				Bucket:          "bucket",
				StateDir:        filepath.Join(t.TempDir(), "s2"),
			},
			params:   validParamsRaw,
			wantCode: ErrDependency,
		},
		{
			name: "missing StateDir",
			cfg: batchbedrock.Config{
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				Bucket:          "bucket",
				RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
			},
			params:   validParamsRaw,
			wantCode: ErrDependency,
		},
		{
			name: "non-positive budget ceiling",
			cfg: batchbedrock.Config{
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				Bucket:          "bucket",
				RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
				StateDir:        filepath.Join(t.TempDir(), "s3"),
			},
			params: func() json.RawMessage {
				raw, _ := json.Marshal(PRReviewBatchSubmitParams{
					CheckoutPath:   repoDir,
					BaseSHA:        baseSHA,
					HeadSHA:        head1SHA,
					BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 0},
				})
				return raw
			}(),
			wantCode: ErrBadRequest,
		},
		{
			name: "exhausted budget ceiling fails closed",
			cfg: batchbedrock.Config{
				BedrockEndpoint: bedrockSrv.URL,
				S3Endpoint:      s3Srv.URL,
				Bucket:          "bucket",
				RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
				StateDir:        filepath.Join(t.TempDir(), "s4"),
				AccessKeyID:     "AKIAEXAMPLE",
				SecretAccessKey: "secret",
				HTTPClient:      s3Srv.Client(),
			},
			params: func() json.RawMessage {
				raw, _ := json.Marshal(PRReviewBatchSubmitParams{
					CheckoutPath:   repoDir,
					BaseSHA:        baseSHA,
					HeadSHA:        head1SHA,
					BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1},
				})
				return raw
			}(),
			wantCode: ErrBudgetExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mod := &PRReviewModule{Deps: PRReviewDeps{Batch: tc.cfg}}
			resp := roundTrip(t, Options{Modules: []Module{mod}}, Request{
				ID:     "guard",
				Op:     OpWorkReviewPRBatchSubmit,
				Params: tc.params,
			})[0]
			if resp.OK {
				t.Fatalf("expected error %s, got OK", tc.wantCode)
			}
			if resp.Error == nil || resp.Error.Code != tc.wantCode {
				t.Fatalf("error = %+v, want code %s", resp.Error, tc.wantCode)
			}
		})
	}

	if bedrockMock.createCalls != 0 {
		t.Fatalf("expected 0 AWS Bedrock jobs created on refused submits, got %d", bedrockMock.createCalls)
	}
	if s3Mock.objectCount() != 0 {
		t.Fatalf("expected 0 S3 objects staged on refused submits, got %d", s3Mock.objectCount())
	}

	// Verify synchronous work.review.pr still refuses batch tier.
	syncBatchRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Personas: []PRReviewPersona{
			{ID: "p1", Persona: "sec", InferenceTier: llm.ServiceTierBatch},
			{ID: "p2", Persona: "cor", InferenceTier: llm.ServiceTierBatch},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	syncResp := roundTrip(t, Options{Modules: []Module{&PRReviewModule{}}}, Request{
		ID:     "sync-rejects-batch",
		Op:     OpWorkReviewPR,
		Params: syncBatchRaw,
	})[0]
	if syncResp.OK || syncResp.Error == nil || syncResp.Error.Code != ErrBadRequest {
		t.Fatalf("expected synchronous work.review.pr to reject batch tier with %s, got %+v", ErrBadRequest, syncResp)
	}
}
