package bedrock

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

type mockS3 struct {
	mu      sync.Mutex
	objects map[string][]byte // "bucket/key" -> bytes
	deleted []string
}

func newMockS3() *mockS3 {
	return &mockS3{objects: map[string][]byte{}}
}

func (m *mockS3) put(bucket, key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[bucket+"/"+strings.TrimLeft(key, "/")] = append([]byte(nil), data...)
}

func (m *mockS3) get(bucket, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.objects[bucket+"/"+strings.TrimLeft(key, "/")]
	return v, ok
}

func (m *mockS3) handler() http.Handler {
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
			body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20)) // a stored object; 16 MiB is past any this test puts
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

type mockBedrockControl struct {
	mu          sync.Mutex
	failCreate  bool
	jobs        map[string]*JobInfo
	createCalls int
}

func newMockBedrockControl() *mockBedrockControl {
	return &mockBedrockControl{jobs: map[string]*JobInfo{}}
}

func (m *mockBedrockControl) setStatus(jobARN, status, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[jobARN]; ok {
		j.Status = status
		j.Message = msg
	}
}

func (m *mockBedrockControl) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			m.mu.Lock()
			defer m.mu.Unlock()
			m.createCalls++
			if m.failCreate {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"validation error"}`))
				return
			}
			var req createJobRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			arn := fmt.Sprintf("arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/%s-%d", req.JobName, m.createCalls)
			m.jobs[arn] = &JobInfo{
				JobARN:           arn,
				JobName:          req.JobName,
				ModelID:          req.ModelID,
				Status:           StatusSubmitted,
				OutputDataConfig: req.OutputDataConfig,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(createJobResponse{JobARN: arn})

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

func TestBatchWorkerSubmitRecoverAndSettle(t *testing.T) {
	s3Mock := newMockS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()

	bedrockMock := newMockBedrockControl()
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "batch-state")
	ledgerPath := filepath.Join(tmpDir, "ledger.json")

	ledger, err := budget.Open(context.Background(), ledgerPath, 10_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}

	baseCfg := Config{
		Region:          "us-east-1",
		BedrockEndpoint: bedrockSrv.URL,
		S3Endpoint:      s3Srv.URL,
		Bucket:          "devcouncil-batch",
		InputPrefix:     "in",
		OutputPrefix:    "out",
		RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
		StateDir:        stateDir,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      s3Srv.Client(),
		Ledger:          ledger,
		PollInterval:    5 * time.Millisecond,
		Now:             func() time.Time { return time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC) },
	}

	worker1, err := NewWorker(baseCfg)
	if err != nil {
		t.Fatalf("NewWorker 1: %v", err)
	}

	model := "global.anthropic.claude-3-7-sonnet-20250219-v1:0"
	items := []BatchItem{
		{
			RecordID: "pr-42-security",
			Request: llm.Request{
				Model:     model,
				System:    "Security reviewer",
				Effort:    "medium",
				MaxTokens: 4096,
				Messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Audit auth.go"}}},
				},
			},
		},
		{
			RecordID: "pr-42-perf",
			Request: llm.Request{
				Model:     model,
				System:    "Performance reviewer",
				MaxTokens: 2048,
				Messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Audit loop.go"}}},
				},
			},
		},
	}

	cp, err := worker1.Submit(context.Background(), "review-pr-42", model, items)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if cp.JobARN == "" || cp.BudgetAttemptID == 0 || cp.Status != StatusSubmitted {
		t.Fatalf("unexpected checkpoint after Submit: %+v", cp)
	}

	// Verify S3 input JSONL was uploaded with thinking config for effort=medium.
	rawIn, ok := s3Mock.get(cp.InputBucket, cp.InputKey)
	if !ok {
		t.Fatalf("input JSONL missing from mock S3 at %s/%s", cp.InputBucket, cp.InputKey)
	}
	lines := strings.Split(strings.TrimSpace(string(rawIn)), "\n")
	if len(lines) != 2 {
		t.Fatalf("uploaded JSONL has %d lines, want 2", len(lines))
	}
	if !strings.Contains(lines[0], `"thinking":{"type":"enabled","budget_tokens":4095}`) {
		t.Fatalf("expected thinking config in first JSONL record, got %s", lines[0])
	}

	// Verify budget ledger holds a durable in-flight reservation.
	snapBefore, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot before restart: %v", err)
	}
	if len(snapBefore.InFlight) != 1 || !snapBefore.InFlight[0].Durable || snapBefore.InFlight[0].RemoteJobID != cp.JobARN {
		t.Fatalf("unexpected in-flight ledger state: %+v", snapBefore.InFlight)
	}

	// Simulate process restart: open a fresh ledger handle and a fresh Worker instance.
	ledger2, err := budget.Open(context.Background(), ledgerPath, 10_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open 2: %v", err)
	}
	// Reconcile must not reclaim the active batch reservation.
	reclaimed, err := ledger2.Reconcile(context.Background())
	if err != nil || len(reclaimed) != 0 {
		t.Fatalf("Reconcile reclaimed=%+v err=%v, want none", reclaimed, err)
	}

	cfg2 := baseCfg
	cfg2.Ledger = ledger2
	worker2, err := NewWorker(cfg2)
	if err != nil {
		t.Fatalf("NewWorker 2: %v", err)
	}

	// First poll: job is still InProgress.
	bedrockMock.setStatus(cp.JobARN, StatusInProgress, "")
	res1, err := worker2.ResumePending(context.Background())
	if err != nil {
		t.Fatalf("ResumePending 1: %v", err)
	}
	if len(res1) != 1 || res1[0].Done || res1[0].Checkpoint.Status != StatusInProgress {
		t.Fatalf("unexpected first poll result: %+v", res1)
	}

	// Transition job to Completed and stage output JSONL in mock S3.
	outJSONL := strings.Join([]string{
		`{"recordId":"pr-42-security","modelOutput":{"content":[{"type":"thinking","thinking":"checked tokens"},{"type":"text","text":"No vulns found."}],"stop_reason":"end_turn","usage":{"input_tokens":100,"cache_read_input_tokens":200,"cache_creation_input_tokens":0,"output_tokens":50}}}`,
		`{"recordId":"pr-42-perf","modelOutput":{"content":[{"type":"text","text":"Allocations look fine."}],"stop_reason":"end_turn","usage":{"input_tokens":80,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":30}}}`,
	}, "\n") + "\n"
	outputKey := cp.OutputPrefix + "job-output.jsonl.out"
	s3Mock.put(cp.OutputBucket, outputKey, []byte(outJSONL))
	bedrockMock.setStatus(cp.JobARN, StatusCompleted, "")

	// Second poll: downloads output, settles at batch tier rates, cleans up S3.
	res2, err := worker2.ResumePending(context.Background())
	if err != nil {
		t.Fatalf("ResumePending 2: %v", err)
	}
	if len(res2) != 1 || !res2[0].Done {
		t.Fatalf("expected 1 completed poll result, got %+v", res2)
	}
	if len(res2[0].Results) != 2 {
		t.Fatalf("expected 2 decoded results, got %d", len(res2[0].Results))
	}
	for _, r := range res2[0].Results {
		if r.Response == nil || r.Response.Usage.ServiceTier != llm.ServiceTierBatch {
			t.Fatalf("expected batch-tier llm.Response, got %+v", r)
		}
		if r.Response.Usage.PricingSource != budget.PricingSourceManviBudget {
			t.Fatalf("expected PricingSource=%q, got %q", budget.PricingSourceManviBudget, r.Response.Usage.PricingSource)
		}
	}

	// Batch rates for claude-3-7-sonnet: input=1500, cache_read=150, output=7500
	// Record 1: 100*1500 + 200*150 + 50*7500 = 150000 + 30000 + 375000 = 555000
	// Record 2: 80*1500 + 30*7500 = 120000 + 225000 = 345000
	// Total = 900000 nano-USD
	const wantTotal int64 = 900_000
	if res2[0].Checkpoint.SettledNanoUSD != wantTotal {
		t.Fatalf("SettledNanoUSD = %d, want %d", res2[0].Checkpoint.SettledNanoUSD, wantTotal)
	}
	snapAfter, err := ledger2.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot after settle: %v", err)
	}
	if len(snapAfter.InFlight) != 0 || snapAfter.SpentNanoUSD != wantTotal || snapAfter.Settled != 1 {
		t.Fatalf("unexpected ledger after settle: spent=%d settled=%d in_flight=%d",
			snapAfter.SpentNanoUSD, snapAfter.Settled, len(snapAfter.InFlight))
	}

	// Verify staged S3 input and output objects were cleaned up.
	if _, exists := s3Mock.get(cp.InputBucket, cp.InputKey); exists {
		t.Fatal("expected staged S3 input object to be deleted")
	}
	if _, exists := s3Mock.get(cp.OutputBucket, outputKey); exists {
		t.Fatal("expected staged S3 output object to be deleted")
	}

	// Third poll: no pending checkpoints remain.
	res3, err := worker2.ResumePending(context.Background())
	if err != nil {
		t.Fatalf("ResumePending 3: %v", err)
	}
	if len(res3) != 0 {
		t.Fatalf("expected 0 pending checkpoints after completion, got %d", len(res3))
	}
}

func TestBatchWorkerSubmitFailureReleasesBudgetAndCleansS3(t *testing.T) {
	s3Mock := newMockS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()

	bedrockMock := newMockBedrockControl()
	bedrockMock.failCreate = true
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	tmpDir := t.TempDir()
	ledger, err := budget.Open(context.Background(), filepath.Join(tmpDir, "ledger.json"), 10_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}

	w, err := NewWorker(Config{
		Region:          "us-east-1",
		BedrockEndpoint: bedrockSrv.URL,
		S3Endpoint:      s3Srv.URL,
		Bucket:          "devcouncil-batch",
		RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
		StateDir:        filepath.Join(tmpDir, "state"),
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      s3Srv.Client(),
		Ledger:          ledger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	_, err = w.Submit(context.Background(), "failing-job", "anthropic.claude-3-7-sonnet-20250219-v1:0", []BatchItem{
		{
			RecordID: "r1",
			Request: llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			},
		},
	})
	if err == nil {
		t.Fatal("expected Submit to fail when CreateModelInvocationJob returns 400")
	}

	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.InFlight) != 0 || snap.CommittedNanoUSD() != 0 {
		t.Fatalf("expected batch reservation released on submit failure, got %+v", snap)
	}
	s3Mock.mu.Lock()
	remaining := len(s3Mock.objects)
	s3Mock.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected staged S3 input deleted on submit failure, %d objects remain", remaining)
	}
}

func TestBatchWorkerFailedJobReleasesBudgetAndCleansS3(t *testing.T) {
	s3Mock := newMockS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()

	bedrockMock := newMockBedrockControl()
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	tmpDir := t.TempDir()
	ledger, err := budget.Open(context.Background(), filepath.Join(tmpDir, "ledger.json"), 10_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}

	w, err := NewWorker(Config{
		Region:          "us-east-1",
		BedrockEndpoint: bedrockSrv.URL,
		S3Endpoint:      s3Srv.URL,
		Bucket:          "devcouncil-batch",
		RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
		StateDir:        filepath.Join(tmpDir, "state"),
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      s3Srv.Client(),
		Ledger:          ledger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	cp, err := w.Submit(context.Background(), "failed-remote", "anthropic.claude-3-7-sonnet-20250219-v1:0", []BatchItem{
		{
			RecordID: "r1",
			Request: llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	bedrockMock.setStatus(cp.JobARN, StatusFailed, "internal error")
	res, err := w.PollOnce(context.Background(), cp.JobARN)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if !res.Done || res.Checkpoint.Status != StatusFailed || !res.Checkpoint.CleanedUp || !res.Checkpoint.BudgetResolved {
		t.Fatalf("unexpected PollOnce result: %+v", res)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.InFlight) != 0 || snap.CommittedNanoUSD() != 0 {
		t.Fatalf("expected budget released on failed remote job with 0 records, got %+v", snap)
	}
}
