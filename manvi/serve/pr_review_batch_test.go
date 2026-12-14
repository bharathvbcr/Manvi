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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	batchbedrock "github.com/bharathvbcr/Manvi/manvi/batch/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

type fakeBatchS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	deleted []string
}

func newFakeBatchS3() *fakeBatchS3 {
	return &fakeBatchS3{objects: map[string][]byte{}}
}

func (m *fakeBatchS3) put(bucket, key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[bucket+"/"+strings.TrimLeft(key, "/")] = append([]byte(nil), data...)
}

func (m *fakeBatchS3) get(bucket, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.objects[bucket+"/"+strings.TrimLeft(key, "/")]
	return v, ok
}

func (m *fakeBatchS3) handler() http.Handler {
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
				bp := bucket + "/"
				for fullKey := range m.objects {
					if !strings.HasPrefix(fullKey, bp) {
						continue
					}
					k := strings.TrimPrefix(fullKey, bp)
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

type fakeBedrockBatchControl struct {
	mu          sync.Mutex
	jobs        map[string]*fakeBedrockJob
	createCalls int
}

type fakeBedrockJob struct {
	JobARN    string `json:"jobArn"`
	JobName   string `json:"jobName"`
	ModelID   string `json:"modelId"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	InputURI  string `json:"-"`
	OutputURI string `json:"-"`
}

func newFakeBedrockBatchControl() *fakeBedrockBatchControl {
	return &fakeBedrockBatchControl{jobs: map[string]*fakeBedrockJob{}}
}

func (m *fakeBedrockBatchControl) setStatus(arn, status, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[arn]; ok {
		j.Status = status
		j.Message = msg
	}
}

func (m *fakeBedrockBatchControl) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			m.mu.Lock()
			defer m.mu.Unlock()
			m.createCalls++
			var req struct {
				JobName         string `json:"jobName"`
				ModelID         string `json:"modelId"`
				InputDataConfig struct {
					S3 struct {
						S3URI string `json:"s3Uri"`
					} `json:"s3InputDataConfig"`
				} `json:"inputDataConfig"`
				OutputDataConfig struct {
					S3 struct {
						S3URI string `json:"s3Uri"`
					} `json:"s3OutputDataConfig"`
				} `json:"outputDataConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			arn := fmt.Sprintf("arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/%s-%d", req.JobName, m.createCalls)
			m.jobs[arn] = &fakeBedrockJob{
				JobARN:    arn,
				JobName:   req.JobName,
				ModelID:   req.ModelID,
				Status:    batchbedrock.StatusSubmitted,
				InputURI:  req.InputDataConfig.S3.S3URI,
				OutputURI: req.OutputDataConfig.S3.S3URI,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"jobArn": arn})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
			rawARN := strings.TrimPrefix(r.URL.Path, "/model-invocation-job/")
			arn, err := url.PathUnescape(rawARN)
			if err != nil {
				arn = rawARN
			}
			m.mu.Lock()
			j, ok := m.jobs[arn]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(j)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestPRBatchRecordIDRoundTrip(t *testing.T) {
	headSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	recID, err := FormatPRBatchRecordID("acme/widget", 42, headSHA, "security-auditor-1")
	if err != nil {
		t.Fatalf("FormatPRBatchRecordID: %v", err)
	}
	want := "acme/widget#42:" + headSHA + ":security-auditor-1"
	if recID != want {
		t.Fatalf("record_id = %q, want %q", recID, want)
	}
	parsed, err := ParsePRBatchRecordID(recID)
	if err != nil {
		t.Fatalf("ParsePRBatchRecordID: %v", err)
	}
	if parsed.Owner != "acme" || parsed.Repo != "widget" || parsed.PullNumber != 42 || parsed.HeadSHA != headSHA || parsed.PersonaID != "security-auditor-1" {
		t.Fatalf("unexpected parsed key: %+v", parsed)
	}
}

func TestPRReviewSyncStillRejectsBatchTier(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	mod := &PRReviewModule{}
	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   1,
		Personas: []PRReviewPersona{
			{ID: "p1", Persona: "sec", InferenceTier: llm.ServiceTierBatch},
			{ID: "p2", Persona: "cor", InferenceTier: llm.ServiceTierBatch},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{
		ID:     "sync-batch-reject",
		Op:     OpWorkReviewPR,
		Params: paramsRaw,
	})
	if resps[0].OK {
		t.Fatalf("expected synchronous work.review.pr to reject batch tier")
	}
	if resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
		t.Fatalf("expected E_BAD_REQUEST, got %+v", resps[0].Error)
	}
}

func TestPRReviewBatchPartialCompletionPerPRBudgetAndCrashResume(t *testing.T) {
	repoDir, baseSHA, head1SHA, head2SHA := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	s3Mock := newFakeBatchS3()
	s3Srv := httptest.NewServer(s3Mock.handler())
	defer s3Srv.Close()

	bedrockMock := newFakeBedrockBatchControl()
	bedrockSrv := httptest.NewServer(bedrockMock.handler())
	defer bedrockSrv.Close()

	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "batch-state")
	ledger1Path := filepath.Join(tmpDir, "ledger-pr1.json")
	ledger2Path := filepath.Join(tmpDir, "ledger-pr2.json")
	model := bedrock.DefaultModel

	batchCfg := batchbedrock.Config{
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
	}

	mod1 := &PRReviewModule{
		Deps: PRReviewDeps{
			SigningKeyID: "batch-test-signer",
			SigningKey:   priv,
			BatchConfig:  batchCfg,
		},
	}

	submitParams, err := json.Marshal(PRReviewBatchSubmitParams{
		JobName: "coalesced-pr-job-1",
		Model:   model,
		Items: []PRReviewParams{
			{
				CheckoutPath: repoDir,
				BaseSHA:      baseSHA,
				HeadSHA:      head1SHA,
				Repository:   "acme/alpha",
				PullNumber:   10,
				Personas: []PRReviewPersona{
					{ID: "sec-1", Persona: "security-auditor", Model: model, InferenceTier: llm.ServiceTierBatch},
					{ID: "cor-1", Persona: "correctness-reviewer", Model: model, InferenceTier: llm.ServiceTierBatch},
				},
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					LedgerPath:      ledger1Path,
				},
			},
			{
				CheckoutPath: repoDir,
				BaseSHA:      baseSHA,
				HeadSHA:      head2SHA,
				Repository:   "acme/beta",
				PullNumber:   20,
				Personas: []PRReviewPersona{
					{ID: "sec-1", Persona: "security-auditor", Model: model, InferenceTier: llm.ServiceTierBatch},
					{ID: "cor-1", Persona: "correctness-reviewer", Model: model, InferenceTier: llm.ServiceTierFlex},
				},
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					LedgerPath:      ledger2Path,
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	submitResps := roundTrip(t, Options{Modules: []Module{mod1}}, Request{
		ID:     "batch-sub-1",
		Op:     OpWorkReviewPRBatchSubmit,
		Params: submitParams,
	})
	if !submitResps[0].OK {
		t.Fatalf("work.review.pr.batch.submit failed: %+v", submitResps[0].Error)
	}
	var subRes PRReviewBatchSubmitResult
	if err := json.Unmarshal(submitResps[0].Result, &subRes); err != nil {
		t.Fatalf("unmarshal submit result: %v", err)
	}
	if subRes.PRCount != 2 || subRes.RecordCount != 4 {
		t.Fatalf("expected PRCount=2 RecordCount=4, got %+v", subRes)
	}
	if bedrockMock.createCalls != 1 {
		t.Fatalf("expected 1 coalesced Bedrock Batch job submission, got %d", bedrockMock.createCalls)
	}

	// Verify both PR ledgers have durable in-flight batch reservations before completion.
	l1, err := budget.Open(context.Background(), ledger1Path, 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	s1Before, err := l1.Snapshot(context.Background())
	if err != nil || len(s1Before.InFlight) != 1 || s1Before.InFlight[0].ServiceTier != llm.ServiceTierBatch {
		t.Fatalf("unexpected PR1 ledger before settlement: %+v (err=%v)", s1Before, err)
	}

	// Stage PartiallyCompleted output JSONL in mock S3:
	// - acme/alpha#10 succeeds on both personas (1000 in / 200 out + 1500 in / 300 out)
	// - acme/beta#20 fails on sec-1 (error record) and succeeds on cor-1 (500 in / 100 out)
	recA1, _ := FormatPRBatchRecordID("acme/alpha", 10, head1SHA, "sec-1")
	recA2, _ := FormatPRBatchRecordID("acme/alpha", 10, head1SHA, "cor-1")
	recB1, _ := FormatPRBatchRecordID("acme/beta", 20, head2SHA, "sec-1")
	recB2, _ := FormatPRBatchRecordID("acme/beta", 20, head2SHA, "cor-1")

	outJSONL := strings.Join([]string{
		fmt.Sprintf(`{"recordId":%q,"modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Alpha sec OK\",\"findings\":[{\"id\":\"s1\",\"severity\":\"major\",\"path\":\"a.go\",\"line\":3,\"summary\":\"Check return value\"}]}"}],"stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200}}}`, recA1),
		fmt.Sprintf(`{"recordId":%q,"modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Alpha cor OK\",\"findings\":[]}"}],"stop_reason":"end_turn","usage":{"input_tokens":1500,"output_tokens":300}}}`, recA2),
		fmt.Sprintf(`{"recordId":%q,"error":{"errorCode":400,"errorMessage":"model response malformed"}}`, recB1),
		fmt.Sprintf(`{"recordId":%q,"modelOutput":{"content":[{"type":"text","text":"{\"summary\":\"Beta cor OK\",\"findings\":[]}"}],"stop_reason":"end_turn","usage":{"input_tokens":500,"output_tokens":100}}}`, recB2),
	}, "\n") + "\n"

	s3Mock.put("devcouncil-batch", "out/coalesced-pr-job-1/results.jsonl.out", []byte(outJSONL))
	bedrockMock.setStatus(subRes.JobARN, batchbedrock.StatusPartiallyCompleted, "1 of 4 records failed")

	// Simulate process restart: fresh PRReviewModule instance pointing at same StateDir.
	mod2 := &PRReviewModule{
		Deps: PRReviewDeps{
			SigningKeyID: "batch-test-signer",
			SigningKey:   priv,
			BatchConfig:  batchCfg,
		},
	}
	resumeParams, _ := json.Marshal(PRReviewBatchResumeParams{})
	resumeResps := roundTrip(t, Options{Modules: []Module{mod2}}, Request{
		ID:     "batch-resume-1",
		Op:     OpWorkReviewPRBatchResume,
		Params: resumeParams,
	})
	if !resumeResps[0].OK {
		t.Fatalf("work.review.pr.batch.resume failed: %+v", resumeResps[0].Error)
	}
	var resumeRes PRReviewBatchResumeResult
	if err := json.Unmarshal(resumeResps[0].Result, &resumeRes); err != nil {
		t.Fatalf("unmarshal resume result: %v", err)
	}
	if len(resumeRes.Jobs) != 1 || !resumeRes.Jobs[0].Done {
		t.Fatalf("expected 1 completed resumed job, got %+v", resumeRes.Jobs)
	}
	job := resumeRes.Jobs[0]
	if job.Status != batchbedrock.StatusPartiallyCompleted {
		t.Fatalf("job status = %q, want PartiallyCompleted", job.Status)
	}
	if len(job.PRResults) != 2 {
		t.Fatalf("expected 2 PR results, got %d", len(job.PRResults))
	}

	// Verify PR1 (acme/alpha#10) succeeded with valid Ed25519 signature and exact batch-rate settlement.
	pr1 := job.PRResults[0]
	if !pr1.OK || pr1.Result == nil {
		t.Fatalf("expected PR1 to succeed, got %+v", pr1)
	}
	if pr1.Result.SigningPublicKey != base64.StdEncoding.EncodeToString(pub) {
		t.Fatalf("unexpected signing public key")
	}
	signersDir := filepath.Join(repoDir, ".devcouncil")
	if err := os.MkdirAll(signersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	signersJSON, _ := json.Marshal(map[string]any{
		"signers": []map[string]string{
			{"key_id": "batch-test-signer", "public_key": base64.StdEncoding.EncodeToString(pub)},
		},
	})
	if err := os.WriteFile(filepath.Join(signersDir, "review_signers.json"), signersJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	signers, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}
	if err := pr1.Result.ReviewRecord.VerifySignature(signers); err != nil {
		t.Fatalf("PR1 ReviewRecord signature verification failed: %v", err)
	}
	if pr1.Result.Budget.InferenceTier != llm.ServiceTierBatch {
		t.Fatalf("PR1 budget tier = %q, want batch", pr1.Result.Budget.InferenceTier)
	}
	if pr1.Result.Budget.InputTokens != 2500 || pr1.Result.Budget.OutputTokens != 500 {
		t.Fatalf("PR1 tokens = (%d,%d), want (2500,500)", pr1.Result.Budget.InputTokens, pr1.Result.Budget.OutputTokens)
	}

	// Compute exact expected batch-rate charge from pricing_catalog.json for PR1 and PR2.
	prices, ok := bedrock.PriceOf(model)
	if !ok {
		t.Fatalf("missing price for default model %s", model)
	}
	wantPR1Charge, err := prices.Charge(llm.Usage{InputTokens: 2500, OutputTokens: 500, ServiceTier: llm.ServiceTierBatch})
	if err != nil {
		t.Fatal(err)
	}
	wantPR2Charge, err := prices.Charge(llm.Usage{InputTokens: 500, OutputTokens: 100, ServiceTier: llm.ServiceTierBatch})
	if err != nil {
		t.Fatal(err)
	}

	if pr1.Result.Budget.SettledNanoUSD != wantPR1Charge {
		t.Fatalf("PR1 settled = %d, want %d (exact batch rate)", pr1.Result.Budget.SettledNanoUSD, wantPR1Charge)
	}

	// Verify PR2 (acme/beta#20) failed cleanly in isolation without leaking cost into PR1.
	pr2 := job.PRResults[1]
	if pr2.OK {
		t.Fatalf("expected PR2 to fail due to failed persona record, got OK=true")
	}
	if !strings.Contains(pr2.Error, "malformed") {
		t.Fatalf("expected PR2 error to mention malformed record, got %q", pr2.Error)
	}
	if pr2.Result == nil || pr2.Result.Budget.SettledNanoUSD != wantPR2Charge {
		t.Fatalf("PR2 settled = %+v, want %d", pr2.Result, wantPR2Charge)
	}

	// Verify ledger files on disk settled independently with zero cross-PR leakage.
	s1After, err := l1.Snapshot(context.Background())
	if err != nil || s1After.SpentNanoUSD != wantPR1Charge || len(s1After.InFlight) != 0 {
		t.Fatalf("PR1 ledger mismatch: %+v (want %d)", s1After, wantPR1Charge)
	}
	l2, err := budget.Open(context.Background(), ledger2Path, 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	s2After, err := l2.Snapshot(context.Background())
	if err != nil || s2After.SpentNanoUSD != wantPR2Charge || len(s2After.InFlight) != 0 {
		t.Fatalf("PR2 ledger mismatch: %+v (want %d)", s2After, wantPR2Charge)
	}

	// Re-polling after restart must NOT double-charge either ledger.
	pollParams, _ := json.Marshal(PRReviewBatchPollParams{JobARN: subRes.JobARN})
	rePollResps := roundTrip(t, Options{Modules: []Module{mod2}}, Request{
		ID:     "batch-repoll-1",
		Op:     OpWorkReviewPRBatchPoll,
		Params: pollParams,
	})
	if !rePollResps[0].OK {
		t.Fatalf("re-poll failed: %+v", rePollResps[0].Error)
	}
	s1RePoll, _ := l1.Snapshot(context.Background())
	if s1RePoll.SpentNanoUSD != wantPR1Charge || s1RePoll.Settled != 1 {
		t.Fatalf("re-poll double-charged PR1 ledger: %+v", s1RePoll)
	}
}

func TestServeContractDeclaresPRReviewBatchAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}

	batchOps := []string{
		OpWorkReviewPRBatchSubmit,
		OpWorkReviewPRBatchPoll,
		OpWorkReviewPRBatchResume,
	}
	batchTypes := []string{
		"PRReviewParams",
		"PRReviewResult",
		"PRReviewBatchSubmitParams",
		"PRReviewBatchSubmitResult",
		"PRReviewBatchPollParams",
		"PRReviewBatchPollResult",
		"PRReviewBatchResumeParams",
		"PRReviewBatchResumeResult",
	}

	if os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		for _, op := range batchOps {
			if !strings.Contains(strings.Join(committed.Ops.Optional, "\n"), op) {
				committed.Ops.Optional = append(committed.Ops.Optional, op)
			}
			committed.Operations[op] = contractOperations[op]
			committed.UnknownRequestFields[op] = unknownRequestFieldsReject
		}
		// Sort Ops.Optional to match currentContract ordering.
		for i := 0; i < len(committed.Ops.Optional); i++ {
			for j := i + 1; j < len(committed.Ops.Optional); j++ {
				if committed.Ops.Optional[j] < committed.Ops.Optional[i] {
					committed.Ops.Optional[i], committed.Ops.Optional[j] = committed.Ops.Optional[j], committed.Ops.Optional[i]
				}
			}
		}
		for _, typName := range batchTypes {
			typ, ok := contractTypes[typName]
			if !ok || typ == nil {
				t.Fatalf("contractTypes missing %q", typName)
			}
			committed.Types[typName] = describeType(typ)
		}
		want := encodeContract(t, committed)
		if err := os.WriteFile(contractPath, want, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}

	for _, op := range batchOps {
		found := false
		for _, opt := range committed.Ops.Optional {
			if opt == op {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s must be in ops.optional", op)
		}
		for _, alw := range committed.Ops.Always {
			if alw == op {
				t.Errorf("%s must not be in ops.always", op)
			}
		}
		if committed.Operations[op] != contractOperations[op] {
			t.Errorf("operations[%s] = %+v, want %+v", op, committed.Operations[op], contractOperations[op])
		}
		if committed.UnknownRequestFields[op] != unknownRequestFieldsReject {
			t.Errorf("unknown_request_fields[%s] = %q, want %q", op, committed.UnknownRequestFields[op], unknownRequestFieldsReject)
		}
	}
	for _, typName := range batchTypes {
		typ, ok := contractTypes[typName]
		if !ok || typ == nil {
			t.Fatalf("contractTypes missing %q", typName)
		}
		wantJSON, _ := json.Marshal(describeType(typ))
		gotJSON, _ := json.Marshal(committed.Types[typName])
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("type %s in %s does not match Go type definition", typName, contractPath)
		}
	}

	// Verify strict protocol 1 additive-only compatibility against baseline.
	baseRaw, err := os.ReadFile(protocol1BaselinePath)
	if err != nil {
		t.Fatal(err)
	}
	var baseline serveContract
	if err := json.Unmarshal(baseRaw, &baseline); err != nil {
		t.Fatal(err)
	}
	if errs := checkProtocol1Additive(baseline, committed); len(errs) > 0 {
		t.Fatalf("protocol 1 additive check failed:\n%s", strings.Join(errs, "\n"))
	}
}
