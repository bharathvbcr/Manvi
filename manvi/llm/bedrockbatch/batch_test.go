package bedrockbatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awssigv4"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestEncodeBatchJSONLIncludesCacheControl(t *testing.T) {
	encoded, err := EncodeBatchJSONL(bedrock.DefaultModel, []Record{
		{
			RecordID: "rec-1",
			Request: llm.Request{
				System: "You are a code reviewer.",
				Tools: []llm.ToolSchema{
					{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
					{Name: "grep", Description: "Search code", InputSchema: json.RawMessage(`{"type":"object"}`)},
				},
				Messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Review file A"}}},
					{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Looks good"}}},
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Now review file B"}}},
				},
				MaxTokens:   512,
				ServiceTier: llm.ServiceTierFlex, // must be stripped from batch modelInput
			},
		},
	})
	if err != nil {
		t.Fatalf("EncodeBatchJSONL: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(string(encoded.JSONL)), "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d JSONL lines, want 1", len(lines))
	}

	var parsed struct {
		RecordID   string `json:"recordId"`
		ModelInput struct {
			AnthropicVersion string `json:"anthropic_version"`
			MaxTokens        int    `json:"max_tokens"`
			ServiceTier      string `json:"serviceTier"`
			System           []struct {
				Type         string            `json:"type"`
				Text         string            `json:"text"`
				CacheControl map[string]string `json:"cache_control"`
			} `json:"system"`
			Tools []struct {
				Name         string            `json:"name"`
				CacheControl map[string]string `json:"cache_control"`
			} `json:"tools"`
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		} `json:"modelInput"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &parsed); err != nil {
		t.Fatalf("unmarshal line: %v", err)
	}
	if parsed.RecordID != "rec-1" {
		t.Fatalf("recordId = %q, want rec-1", parsed.RecordID)
	}
	if parsed.ModelInput.ServiceTier != "" {
		t.Fatalf("batch modelInput unexpectedly carried serviceTier=%q", parsed.ModelInput.ServiceTier)
	}
	if len(parsed.ModelInput.System) != 1 || parsed.ModelInput.System[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("system block missing ephemeral cache_control: %+v", parsed.ModelInput.System)
	}
	if len(parsed.ModelInput.Tools) != 2 || parsed.ModelInput.Tools[0].CacheControl != nil || parsed.ModelInput.Tools[1].CacheControl["type"] != "ephemeral" {
		t.Fatalf("expected cache_control only on last tool: %+v", parsed.ModelInput.Tools)
	}
	// Both user messages in the 3-message history should carry rolling cache_control.
	if cc, _ := parsed.ModelInput.Messages[0].Content[0]["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("first user message missing rolling cache_control: %+v", parsed.ModelInput.Messages[0])
	}
	if cc, _ := parsed.ModelInput.Messages[2].Content[0]["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("last user message missing rolling cache_control: %+v", parsed.ModelInput.Messages[2])
	}
}

func TestJobClientEndToEndLifecycleSigV4AndBudgetSettlement(t *testing.T) {
	const (
		jobARN     = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/batch-001"
		modelID    = "anthropic.claude-3-7-sonnet-20250219-v1:0"
		inputKey   = "batches/job 1/input.jsonl"
		outputFile = "batches/job 1/output/input.jsonl.out"
	)
	fixedNow := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	creds := awssigv4.Credentials{
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
	}

	var (
		uploadedJSONL []byte
		s3PutAuth     string
		s3PutCanonURI string
		getJobAuth    string
		getJobCanon   string
		stoppedJob    bool
	)

	// Output JSONL with 2 records: 1 text+cache hit, 1 tool_use.
	outputJSONL := strings.Join([]string{
		`{"recordId":"rec-1","modelOutput":{"content":[{"type":"text","text":"File A clean"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"cache_read_input_tokens":800,"cache_creation_input_tokens":100,"output_tokens":40}}}`,
		`{"recordId":"rec-2","modelOutput":{"content":[{"type":"tool_use","id":"call_1","name":"report","input":{"ok":true}}],"stop_reason":"tool_use","usage":{"input_tokens":200,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":60}}}`,
	}, "\n") + "\n"

	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			s3PutAuth = r.Header.Get("Authorization")
			s3PutCanonURI = awssigv4.CanonicalURI(r.URL, "s3")
			var err error
			uploadedJSONL, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read S3 PUT body: %v", err)
			}
			// Verify S3 SigV4 signature matches single-encoded URI.
			verifyReq, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
			verifyReq.Header.Set("Content-Type", r.Header.Get("Content-Type"))
			awssigv4.Sign(verifyReq, uploadedJSONL, creds, "us-east-1", "s3", fixedNow)
			if verifyReq.Header.Get("Authorization") != s3PutAuth {
				t.Errorf("S3 PUT SigV4 mismatch:\ngot:  %s\nwant: %s", s3PutAuth, verifyReq.Header.Get("Authorization"))
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<ListBucketResult><Contents><Key>`+outputFile+`</Key></Contents></ListBucketResult>`)

		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, outputJSONL)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s3Srv.Close()

	bedrockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			body, _ := io.ReadAll(r.Body)
			// Verify Bedrock control-plane SigV4 signature.
			verifyReq, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
			verifyReq.Header.Set("Content-Type", r.Header.Get("Content-Type"))
			verifyReq.Header.Set("Accept", r.Header.Get("Accept"))
			awssigv4.Sign(verifyReq, body, creds, "us-east-1", "bedrock", fixedNow)
			if verifyReq.Header.Get("Authorization") != r.Header.Get("Authorization") {
				t.Errorf("Bedrock CreateModelInvocationJob SigV4 mismatch:\ngot:  %s\nwant: %s", r.Header.Get("Authorization"), verifyReq.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jobArn":"`+jobARN+`"}`)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.EscapedPath(), "/model-invocation-job/"):
			getJobAuth = r.Header.Get("Authorization")
			getJobCanon = awssigv4.CanonicalURI(r.URL, "bedrock")
			verifyReq, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
			verifyReq.Header.Set("Accept", r.Header.Get("Accept"))
			awssigv4.Sign(verifyReq, nil, creds, "us-east-1", "bedrock", fixedNow)
			if verifyReq.Header.Get("Authorization") != getJobAuth {
				t.Errorf("Bedrock GetModelInvocationJob SigV4 mismatch:\ngot:  %s\nwant: %s", getJobAuth, verifyReq.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"jobArn":"`+jobARN+`",
				"jobName":"pr-review-batch",
				"modelId":"`+modelID+`",
				"status":"Completed",
				"inputDataConfig":{"s3InputDataConfig":{"s3Uri":"s3://my-bucket/`+inputKey+`"}},
				"outputDataConfig":{"s3OutputDataConfig":{"s3Uri":"s3://my-bucket/batches/job 1/output/"}}
			}`)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.EscapedPath(), "/stop"):
			stoppedJob = true
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{}`)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bedrockSrv.Close()

	ledger, err := budget.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), 10_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}

	client := NewJobClient(Config{
		Region:          "us-east-1",
		BedrockEndpoint: bedrockSrv.URL,
		S3Endpoint:      s3Srv.URL,
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
		HTTPClient:      s3Srv.Client(),
		Now:             func() time.Time { return fixedNow },
		Authorizer:      ledger,
	})

	job, err := client.SubmitJob(context.Background(), JobInput{
		JobName:      "pr-review-batch",
		ModelID:      modelID,
		InputBucket:  "my-bucket",
		InputKey:     inputKey,
		OutputBucket: "my-bucket",
		OutputPrefix: "batches/job 1/output/",
		Records: []Record{
			{
				RecordID: "rec-1",
				Request: llm.Request{
					System:    "Verify file",
					MaxTokens: 256,
					Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Check A"}}}},
				},
			},
			{
				RecordID: "rec-2",
				Request: llm.Request{
					System:    "Verify file",
					MaxTokens: 256,
					Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Check B"}}}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	if job.JobARN != jobARN {
		t.Fatalf("JobARN = %q, want %q", job.JobARN, jobARN)
	}
	if job.BudgetAttemptID == 0 {
		t.Fatal("expected non-zero BudgetAttemptID after SubmitJob")
	}
	if len(uploadedJSONL) == 0 || !strings.Contains(string(uploadedJSONL), `"cache_control":{"type":"ephemeral"}`) {
		t.Fatalf("uploaded JSONL missing cache_control: %s", string(uploadedJSONL))
	}
	if !strings.Contains(s3PutCanonURI, "job%201") || strings.Contains(s3PutCanonURI, "%2520") {
		t.Fatalf("expected single-encoded S3 URI, got %q", s3PutCanonURI)
	}

	// Verify budget reservation is in-flight at the 50% batch tier rate.
	snapBefore, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snapBefore.InFlight) != 1 || snapBefore.InFlight[0].ReservedNanoUSD <= 0 {
		t.Fatalf("expected 1 in-flight batch reservation, got %+v", snapBefore)
	}

	// Poll status via GetModelInvocationJob (verifies double-encoded ARN URI).
	polled, err := client.GetModelInvocationJob(context.Background(), job.JobARN)
	if err != nil {
		t.Fatalf("GetModelInvocationJob: %v", err)
	}
	if polled.Status != StatusCompleted || !polled.Status.Terminal() {
		t.Fatalf("polled status = %q, want Completed", polled.Status)
	}
	if !strings.Contains(getJobCanon, "%253A") || !strings.Contains(getJobCanon, "%252F") {
		t.Fatalf("expected double-encoded Bedrock ARN canonical URI, got %q", getJobCanon)
	}

	// Carry BudgetAttemptID from persisted Job and fetch/settle results.
	polled.BudgetAttemptID = job.BudgetAttemptID
	results, err := client.FetchResults(context.Background(), polled)
	if err != nil {
		t.Fatalf("FetchResults: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].RecordID != "rec-1" || results[0].Response.StopReason != llm.StopEndTurn {
		t.Fatalf("unexpected result[0]: %+v", results[0])
	}
	if results[0].Response.Usage.InputTokens != 1000 || results[0].Response.Usage.CacheReadTokens != 800 || results[0].Response.Usage.CacheWriteTokens != 100 || results[0].Response.Usage.OutputTokens != 40 {
		t.Fatalf("unexpected result[0] usage: %+v", results[0].Response.Usage)
	}
	if results[1].RecordID != "rec-2" || results[1].Response.StopReason != llm.StopToolUse {
		t.Fatalf("unexpected result[1]: %+v", results[1])
	}

	// Batch rates for claude-3-7-sonnet: input=1500, output=7500, cache_write=1875, cache_read=150.
	// rec-1: 100*1500 + 800*150 + 100*1875 + 40*7500 = 150000 + 120000 + 187500 + 300000 = 757500
	// rec-2: 200*1500 + 60*7500 = 300000 + 450000 = 750000
	// total = 1,507,500 nano-USD
	const wantTotal int64 = 1_507_500
	snapAfter, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot after settle: %v", err)
	}
	if len(snapAfter.InFlight) != 0 || snapAfter.Settled != 1 || snapAfter.SpentNanoUSD != wantTotal {
		t.Fatalf("after settle: in_flight=%d settled=%d spent=%d, want 0/1/%d",
			len(snapAfter.InFlight), snapAfter.Settled, snapAfter.SpentNanoUSD, wantTotal)
	}
	if results[0].Response.Usage.SettledCostNanoUSD != 757_500 || results[1].Response.Usage.SettledCostNanoUSD != 750_000 {
		t.Fatalf("unexpected per-record settled costs: %d, %d",
			results[0].Response.Usage.SettledCostNanoUSD, results[1].Response.Usage.SettledCostNanoUSD)
	}

	// Verify StopModelInvocationJob.
	if err := client.StopModelInvocationJob(context.Background(), job.JobARN); err != nil {
		t.Fatalf("StopModelInvocationJob: %v", err)
	}
	if !stoppedJob {
		t.Fatal("expected StopModelInvocationJob to hit /stop endpoint")
	}
}

func TestSubmitJobRefundsUnbilledRejectionAndFailsClosedWithoutBatchPrice(t *testing.T) {
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer s3Srv.Close()

	bedrockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"message":"ThrottlingException"}`)
	}))
	defer bedrockSrv.Close()

	ledger, err := budget.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), 10_000_000_000)
	if err != nil {
		t.Fatal(err)
	}

	client := NewJobClient(Config{
		Region:          "us-east-1",
		BedrockEndpoint: bedrockSrv.URL,
		S3Endpoint:      s3Srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		RoleARN:         "arn:aws:iam::123456789012:role/BedrockBatchRole",
		HTTPClient:      s3Srv.Client(),
		Authorizer:      ledger,
	})

	// 1. Model without batch pricing must fail closed before uploading or calling Bedrock.
	_, err = client.SubmitJob(context.Background(), JobInput{
		JobName:      "unpriced",
		ModelID:      "anthropic.claude-unpriced-99-v1:0",
		InputBucket:  "b",
		InputKey:     "in.jsonl",
		OutputBucket: "b",
		OutputPrefix: "out/",
		Records: []Record{{
			RecordID: "r1",
			Request:  llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}}},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "no \"batch\" tier price") {
		t.Fatalf("expected fail-closed batch price error, got %v", err)
	}

	// 2. HTTP 429 from CreateModelInvocationJob refunds reservation immediately.
	_, err = client.SubmitJob(context.Background(), JobInput{
		JobName:      "throttled",
		ModelID:      bedrock.DefaultModel,
		InputBucket:  "b",
		InputKey:     "in.jsonl",
		OutputBucket: "b",
		OutputPrefix: "out/",
		Records: []Record{{
			RecordID: "r1",
			Request:  llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}}},
		}},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected APIError 429, got %v", err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.InFlight) != 0 || snap.RetainedNanoUSD != 0 || snap.RefusedAttempts != 1 {
		t.Fatalf("expected refunded 429 reservation, got %+v", snap)
	}
}
