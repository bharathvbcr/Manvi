package bedrock

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestSigV4S3SingleEncodedVsBedrockDoubleEncoded(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	payload := []byte(`{"recordId":"r1"}`)

	s3Req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, "https://s3.us-east-1.amazonaws.com/my-bucket/batch/my%20file%3A1.jsonl", nil)
	if err != nil {
		t.Fatal(err)
	}
	signSigV4(s3Req, payload, "AKIAEXAMPLE", "secret-example-key", "", "us-east-1", "s3", now)

	bedrockReq, err := http.NewRequestWithContext(context.Background(), http.MethodPut, "https://s3.us-east-1.amazonaws.com/my-bucket/batch/my%20file%3A1.jsonl", nil)
	if err != nil {
		t.Fatal(err)
	}
	signSigV4(bedrockReq, payload, "AKIAEXAMPLE", "secret-example-key", "", "us-east-1", "bedrock", now)

	// Recompute expected S3 signature with single-encoded canonical URI to verify
	// signSigV4 did NOT double-encode "%20" or "%3A" for service == "s3".
	s3Auth := s3Req.Header.Get("Authorization")
	if !strings.Contains(s3Auth, "Credential=AKIAEXAMPLE/20261212/us-east-1/s3/aws4_request") {
		t.Fatalf("unexpected S3 auth header: %q", s3Auth)
	}
	if !strings.Contains(bedrockReq.Header.Get("Authorization"), "Credential=AKIAEXAMPLE/20261212/us-east-1/bedrock/aws4_request") {
		t.Fatalf("unexpected Bedrock auth header: %q", bedrockReq.Header.Get("Authorization"))
	}

	// Verify exact signature against manual single-encoded canonical request for S3.
	canonicalHeaders, signedHeaders := buildCanonicalHeaders(s3Req)
	canonicalReq := strings.Join([]string{
		http.MethodPut,
		"/my-bucket/batch/my%20file%3A1.jsonl",
		"",
		canonicalHeaders,
		signedHeaders,
		sha256Hex(payload),
	}, "\n")
	scope := "20261212/us-east-1/s3/aws4_request"
	strToSign := strings.Join([]string{"AWS4-HMAC-SHA256", "20261212T150000Z", scope, sha256Hex([]byte(canonicalReq))}, "\n")
	kDate := hmacSHA256([]byte("AWS4secret-example-key"), "20261212")
	kRegion := hmacSHA256(kDate, "us-east-1")
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	wantSig := hmacHex(kSigning, strToSign)
	if !strings.HasSuffix(s3Auth, "Signature="+wantSig) {
		t.Fatalf("S3 signature mismatch:\ngot:  %s\nwant suffix: Signature=%s", s3Auth, wantSig)
	}
}

func hmacHex(key []byte, data string) string {
	b := hmacSHA256(key, data)
	const hexChars = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = hexChars[v>>4]
		out[i*2+1] = hexChars[v&0x0f]
	}
	return string(out)
}

func TestBatchSubmitPollReadAndBudgetSettlement(t *testing.T) {
	const (
		bucket  = "manvi-reviews"
		roleARN = "arn:aws:iam::123456789012:role/BedrockBatchRole"
		jobARN  = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/job-42"
		outKey  = "manvi-batch/output/job-42/output.jsonl"
		modelID = "global.anthropic.claude-3-7-sonnet-20250219-v1:0"
	)

	var (
		mu               sync.Mutex
		uploadedPath     string
		uploadedJSONL    []byte
		uploadedS3Header string
		downloadedPath   string
		downloadS3Header string
		createJobBody    map[string]any
		createHeader     string
		getJobHeader     string
		pollCount        atomic.Int32
	)

	outputJSONL := strings.Join([]string{
		`{"recordId":"pr-1","modelOutput":{"content":[{"type":"thinking","thinking":"analyzing pr-1"},{"type":"text","text":"LGTM"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":20,"cache_creation_input_tokens":10}}}`,
		`{"recordId":"pr-2","modelOutput":{"content":[{"type":"tool_use","id":"toolu_9","name":"comment","input":{"line":12}}],"stop_reason":"tool_use","usage":{"input_tokens":200,"output_tokens":60}}}`,
	}, "\n") + "\n"

	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			uploadedPath = r.URL.EscapedPath()
			uploadedS3Header = r.Header.Get("Authorization")
			uploadedJSONL, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			downloadedPath = r.URL.EscapedPath()
			downloadS3Header = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/jsonl")
			_, _ = io.WriteString(w, outputJSONL)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			mu.Lock()
			createHeader = r.Header.Get("Authorization")
			_ = json.Unmarshal(raw, &createJobBody)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"jobArn":"`+jobARN+`"}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
			n := pollCount.Add(1)
			mu.Lock()
			getJobHeader = r.Header.Get("Authorization")
			mu.Unlock()
			status := "InProgress"
			if n >= 2 {
				status = "Completed"
			}
			_, _ = io.WriteString(w, `{"jobArn":"`+jobARN+`","modelId":"`+modelID+`","status":"`+status+`","outputDataConfig":{"s3OutputDataConfig":{"s3Uri":"s3://`+bucket+`/`+outKey+`"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cpSrv.Close()

	adapter := New(Config{
		Region:          "us-east-1",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      s3Srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC) },
		Batch: BatchConfig{
			ControlPlaneEndpoint: cpSrv.URL,
			S3Endpoint:           s3Srv.URL,
			S3Bucket:             bucket,
			RoleARN:              roleARN,
		},
	}, nil)

	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}

	items := []llm.BatchItem{
		{
			RecordID: "pr-1",
			Request: llm.Request{
				Model:    modelID,
				Effort:   "high",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Review PR 1"}}}},
			},
		},
		{
			RecordID: "pr-2",
			Request: llm.Request{
				Model:    modelID,
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Review PR 2"}}}},
			},
		},
	}

	job, err := metered.SubmitBatch(context.Background(), items)
	if err != nil {
		t.Fatalf("SubmitBatch failed: %v", err)
	}
	if job.JobID != jobARN || job.Status != llm.BatchJobSubmitted {
		t.Fatalf("unexpected job info: %+v", job)
	}

	const (
		wantS3Scope      = "/20261212/us-east-1/s3/aws4_request"
		wantBedrockScope = "/20261212/us-east-1/bedrock/aws4_request"
	)

	// Verify S3 upload JSONL and SigV4 service "s3".
	mu.Lock()
	if !strings.HasPrefix(uploadedPath, "/"+bucket+"/manvi-batch/input/") {
		t.Fatalf("unexpected uploaded S3 path: %q", uploadedPath)
	}
	if !strings.Contains(uploadedS3Header, wantS3Scope) {
		t.Fatalf("unexpected S3 PUT signature header: %q", uploadedS3Header)
	}
	if !strings.Contains(createHeader, wantBedrockScope) {
		t.Fatalf("unexpected control-plane POST signature header: %q", createHeader)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(uploadedJSONL)))
	var lines []map[string]any
	for scanner.Scan() {
		var row map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			t.Fatalf("invalid uploaded JSONL line: %v", err)
		}
		lines = append(lines, row)
	}
	mu.Unlock()
	if len(lines) != 2 {
		t.Fatalf("uploaded %d JSONL records, want 2", len(lines))
	}
	firstInput, _ := lines[0]["modelInput"].(map[string]any)
	thinking, _ := firstInput["thinking"].(map[string]any)
	outputCfg, _ := firstInput["output_config"].(map[string]any)
	if thinking["type"] != "adaptive" || outputCfg["effort"] != "high" {
		t.Fatalf("first batch record missing thinking/effort: %#v", firstInput)
	}

	// Poll until completed.
	poll1, err := metered.GetBatchJob(context.Background(), job.JobID)
	if err != nil {
		t.Fatalf("GetBatchJob #1: %v", err)
	}
	if poll1.Status != llm.BatchJobInProgress {
		t.Fatalf("poll1 status = %q, want in_progress", poll1.Status)
	}
	poll2, err := metered.GetBatchJob(context.Background(), job.JobID)
	if err != nil {
		t.Fatalf("GetBatchJob #2: %v", err)
	}
	if poll2.Status != llm.BatchJobCompleted {
		t.Fatalf("poll2 status = %q, want completed", poll2.Status)
	}
	mu.Lock()
	if !strings.Contains(getJobHeader, wantBedrockScope) {
		t.Fatalf("unexpected GetModelInvocationJob signature header: %q", getJobHeader)
	}
	mu.Unlock()

	// Read and settle batch results.
	results, err := metered.ReadBatchResults(context.Background(), poll2)
	if err != nil {
		t.Fatalf("ReadBatchResults failed: %v", err)
	}
	mu.Lock()
	if downloadedPath != "/"+bucket+"/"+outKey {
		t.Fatalf("downloaded S3 path = %q, want /%s/%s", downloadedPath, bucket, outKey)
	}
	if !strings.Contains(downloadS3Header, wantS3Scope) {
		t.Fatalf("unexpected S3 GET signature header: %q", downloadS3Header)
	}
	mu.Unlock()

	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	// Record 1 batch cost:
	// claude-3-7-sonnet batch rates: input=1500, output=7500, cache_write=1875, cache_read=150
	// 100*1500 + 20*150 + 10*1875 + 50*7500 = 150000 + 3000 + 18750 + 375000 = 546750
	if results[0].Response.Usage.ServiceTier != llm.ServiceTierBatch || results[0].Response.Usage.SettledCostNanoUSD != 546_750 {
		t.Fatalf("unexpected result[0] usage: %+v", results[0].Response.Usage)
	}
	// Record 2 batch cost: 200*1500 + 60*7500 = 300000 + 450000 = 750000
	if results[1].Response.Usage.ServiceTier != llm.ServiceTierBatch || results[1].Response.Usage.SettledCostNanoUSD != 750_000 {
		t.Fatalf("unexpected result[1] usage: %+v", results[1].Response.Usage)
	}
	if results[1].Response.StopReason != llm.StopToolUse {
		t.Fatalf("result[1] StopReason = %q, want tool_use", results[1].Response.StopReason)
	}

	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("ledger.Snapshot: %v", err)
	}
	if snap.SpentNanoUSD != 546_750+750_000 || len(snap.InFlight) != 0 {
		t.Fatalf("unexpected ledger snapshot: spent=%d in_flight=%d", snap.SpentNanoUSD, len(snap.InFlight))
	}
}
