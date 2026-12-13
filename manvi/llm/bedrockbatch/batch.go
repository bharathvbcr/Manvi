// Package bedrockbatch implements a zero-SDK AWS Bedrock Batch Inference client
// for asynchronous multi-prompt jobs.
//
// Unlike package bedrock (which is strictly synchronous and request-scoped over
// InvokeModelWithResponseStream), bedrockbatch uploads JSONL inputs to Amazon
// S3, manages Bedrock control-plane ModelInvocationJob lifecycles
// (CreateModelInvocationJob, GetModelInvocationJob, StopModelInvocationJob),
// downloads and decodes output JSONL into llm.Response values, and reserves and
// settles aggregate spend through budget.Authorizer at the "batch" tier rate.
package bedrockbatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awssigv4"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// BatchTier is the pricing catalog tier key used for Bedrock batch inference.
const BatchTier = "batch"

const defaultMaxTokens = 8192

// JobStatus mirrors AWS Bedrock ModelInvocationJobStatus values.
type JobStatus string

const (
	StatusSubmitted          JobStatus = "Submitted"
	StatusInProgress         JobStatus = "InProgress"
	StatusCompleted          JobStatus = "Completed"
	StatusFailed             JobStatus = "Failed"
	StatusStopping           JobStatus = "Stopping"
	StatusStopped            JobStatus = "Stopped"
	StatusPartiallyCompleted JobStatus = "PartiallyCompleted"
	StatusExpired            JobStatus = "Expired"
	StatusValidating         JobStatus = "Validating"
	StatusScheduled          JobStatus = "Scheduled"
)

// Terminal reports whether the batch job has reached a final state.
func (s JobStatus) Terminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusStopped, StatusPartiallyCompleted, StatusExpired:
		return true
	default:
		return false
	}
}

// Config configures a Bedrock Batch JobClient.
type Config struct {
	Region          string
	BedrockEndpoint string
	S3Endpoint      string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	RoleARN         string
	HTTPClient      *http.Client
	Now             func() time.Time
	// Authorizer optionally meters aggregate batch spend at the "batch" tier rate.
	Authorizer budget.Authorizer
}

// JobClient manages asynchronous AWS Bedrock batch inference jobs over raw HTTP
// signed with AWS SigV4 (no external AWS SDK).
type JobClient struct {
	region          string
	bedrockEndpoint string
	s3Endpoint      string
	cfg             Config
	httpClient      *http.Client
	now             func() time.Time
	auth            budget.Authorizer
}

// NewJobClient constructs a JobClient from cfg.
func NewJobClient(cfg Config) *JobClient {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if region == "" {
		region = bedrock.DefaultRegion
	}
	bedrockEP := strings.TrimRight(strings.TrimSpace(cfg.BedrockEndpoint), "/")
	if bedrockEP == "" {
		bedrockEP = fmt.Sprintf("https://bedrock.%s.amazonaws.com", region)
	}
	s3EP := strings.TrimRight(strings.TrimSpace(cfg.S3Endpoint), "/")
	if s3EP == "" {
		s3EP = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &JobClient{
		region:          region,
		bedrockEndpoint: bedrockEP,
		s3Endpoint:      s3EP,
		cfg:             cfg,
		httpClient:      httpClient,
		now:             now,
		auth:            cfg.Authorizer,
	}
}

// Record is one prompt entry in a batch JSONL upload.
type Record struct {
	RecordID string      `json:"record_id"`
	Request  llm.Request `json:"request"`
}

// JobInput describes a batch job to upload and submit.
type JobInput struct {
	JobName                string
	ModelID                string
	InputBucket            string
	InputKey               string
	OutputBucket           string
	OutputPrefix           string
	RoleARN                string
	Records                []Record
	TimeoutDurationInHours int
}

// Job represents a persisted or live Bedrock batch inference job. All fields
// are JSON-serializable so jobs can be resumed across process restarts.
type Job struct {
	JobARN            string    `json:"job_arn"`
	JobName           string    `json:"job_name,omitempty"`
	ModelID           string    `json:"model_id"`
	Status            JobStatus `json:"status"`
	Message           string    `json:"message,omitempty"`
	InputS3URI        string    `json:"input_s3_uri,omitempty"`
	OutputS3URI       string    `json:"output_s3_uri,omitempty"`
	SubmitTime        time.Time `json:"submit_time,omitempty"`
	EndTime           time.Time `json:"end_time,omitempty"`
	BudgetAttemptID   uint64    `json:"budget_attempt_id,omitempty"`
	OutputBoundTokens int       `json:"output_bound_tokens,omitempty"`
}

// RecordResult is one decoded record from Bedrock's batch output JSONL.
type RecordResult struct {
	RecordID string       `json:"record_id"`
	Response llm.Response `json:"response"`
	Error    string       `json:"error,omitempty"`
}

// APIError is returned when S3 or Bedrock control plane answers with a non-2xx
// HTTP status.
type APIError struct {
	Service string
	Status  int
	Body    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("bedrockbatch %s: http %d: %s", e.Service, e.Status, strings.TrimSpace(e.Body))
}

func isUnbilledStatus(status int) bool {
	switch status {
	case 400, 401, 403, 404, 413, 429, 529:
		return true
	}
	return false
}

func (c *JobClient) resolveCredentials() (awssigv4.Credentials, error) {
	accessKey := strings.TrimSpace(c.cfg.AccessKeyID)
	if accessKey == "" {
		accessKey = strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
	}
	secretKey := strings.TrimSpace(c.cfg.SecretAccessKey)
	if secretKey == "" {
		secretKey = strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
	}
	sessionToken := strings.TrimSpace(c.cfg.SessionToken)
	if sessionToken == "" {
		sessionToken = strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN"))
	}
	if accessKey == "" || secretKey == "" {
		return awssigv4.Credentials{}, errors.New("bedrockbatch: missing AWS credentials (set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY)")
	}
	return awssigv4.Credentials{
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		SessionToken:    sessionToken,
	}, nil
}

// EncodedBatch holds the serialized JSONL payload along with per-record sizing
// bounds used for aggregate batch budget reservation.
type EncodedBatch struct {
	JSONL            []byte
	RecordPromptLen  []int
	RecordOutputCaps []int
}

// EncodeBatchJSONL encodes records into AWS Bedrock batch inference JSONL format.
// Each record's modelInput is encoded via bedrock.EncodeAnthropicBody so prompt
// caching (cache_control) breakpoints are preserved.
func EncodeBatchJSONL(modelID string, records []Record) (EncodedBatch, error) {
	if len(records) == 0 {
		return EncodedBatch{}, errors.New("bedrockbatch: at least one record is required")
	}
	cap, ok := bedrock.Capability(modelID)
	if !ok {
		return EncodedBatch{}, fmt.Errorf("bedrockbatch: unknown or invalid model %q", modelID)
	}

	var buf bytes.Buffer
	promptLens := make([]int, 0, len(records))
	outputCaps := make([]int, 0, len(records))

	for i, rec := range records {
		recID := strings.TrimSpace(rec.RecordID)
		if recID == "" {
			recID = fmt.Sprintf("rec-%06d", i+1)
		}
		req := rec.Request
		if req.Model == "" {
			req.Model = modelID
		}
		// Batch records do not carry a synchronous serviceTier inside modelInput.
		req.ServiceTier = ""
		if err := cap.Validate(req); err != nil {
			return EncodedBatch{}, fmt.Errorf("bedrockbatch: record %q: %w", recID, err)
		}
		maxTokens := req.MaxTokens
		if maxTokens <= 0 {
			maxTokens = defaultMaxTokens
			if cap.MaxOutputTokens > 0 && maxTokens > cap.MaxOutputTokens {
				maxTokens = cap.MaxOutputTokens
			}
		}
		modelInput, err := bedrock.EncodeAnthropicBody(req, maxTokens)
		if err != nil {
			return EncodedBatch{}, fmt.Errorf("bedrockbatch: encode record %q: %w", recID, err)
		}
		line, err := json.Marshal(struct {
			RecordID   string          `json:"recordId"`
			ModelInput json.RawMessage `json:"modelInput"`
		}{
			RecordID:   recID,
			ModelInput: json.RawMessage(modelInput),
		})
		if err != nil {
			return EncodedBatch{}, fmt.Errorf("bedrockbatch: marshal line %q: %w", recID, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')

		promptBound := min(len(modelInput)+budget.PromptOverheadTokens, cap.ContextWindow)
		promptLens = append(promptLens, promptBound)
		outputCaps = append(outputCaps, maxTokens)
	}

	return EncodedBatch{
		JSONL:            buf.Bytes(),
		RecordPromptLen:  promptLens,
		RecordOutputCaps: outputCaps,
	}, nil
}

// SubmitJob uploads input.Records as JSONL to S3, reserves aggregate batch
// budget (when an Authorizer is configured) at the "batch" tier rate, and calls
// CreateModelInvocationJob on the Bedrock control plane.
func (c *JobClient) SubmitJob(ctx context.Context, input JobInput) (Job, error) {
	if ctx == nil {
		return Job{}, errors.New("bedrockbatch: context required")
	}
	if strings.TrimSpace(input.JobName) == "" {
		return Job{}, errors.New("bedrockbatch: job name required")
	}
	if strings.TrimSpace(input.ModelID) == "" {
		return Job{}, errors.New("bedrockbatch: model ID required")
	}
	if strings.TrimSpace(input.InputBucket) == "" || strings.TrimSpace(input.InputKey) == "" {
		return Job{}, errors.New("bedrockbatch: input S3 bucket and key required")
	}
	if strings.TrimSpace(input.OutputBucket) == "" || strings.TrimSpace(input.OutputPrefix) == "" {
		return Job{}, errors.New("bedrockbatch: output S3 bucket and prefix required")
	}
	roleARN := strings.TrimSpace(input.RoleARN)
	if roleARN == "" {
		roleARN = strings.TrimSpace(c.cfg.RoleARN)
	}
	if roleARN == "" {
		return Job{}, errors.New("bedrockbatch: IAM role ARN required")
	}

	encoded, err := EncodeBatchJSONL(input.ModelID, input.Records)
	if err != nil {
		return Job{}, err
	}

	var attemptID uint64
	var totalOutputBound int
	for _, out := range encoded.RecordOutputCaps {
		totalOutputBound += out
	}

	if c.auth != nil {
		batchPrices, ok := bedrock.PriceOfTier(input.ModelID, BatchTier)
		if !ok {
			return Job{}, fmt.Errorf("bedrockbatch: no %q tier price for model %q; failing closed", BatchTier, input.ModelID)
		}
		var totalReserve int64
		var totalPromptBound int
		for i := range encoded.RecordPromptLen {
			r, err := batchPrices.Reserve(encoded.RecordPromptLen[i], encoded.RecordOutputCaps[i])
			if err != nil {
				return Job{}, fmt.Errorf("bedrockbatch: reserve record %d: %w", i, err)
			}
			totalReserve += r
			totalPromptBound += encoded.RecordPromptLen[i]
		}
		attemptID, err = c.auth.Reserve(ctx, budget.ReserveRequest{
			Provider:      bedrock.Name,
			Model:         input.ModelID,
			AmountNanoUSD: totalReserve,
			PromptTokens:  totalPromptBound,
			OutputTokens:  totalOutputBound,
		})
		if err != nil {
			return Job{}, err
		}
	}

	if err := c.PutObject(ctx, input.InputBucket, input.InputKey, encoded.JSONL, "application/jsonl"); err != nil {
		if c.auth != nil && attemptID > 0 {
			_ = c.auth.TransportResult(ctx, attemptID, transport.AttemptResult{State: transport.AttemptNotSent}, true)
		}
		return Job{}, fmt.Errorf("bedrockbatch: upload input JSONL: %w", err)
	}

	inputURI := fmt.Sprintf("s3://%s/%s", input.InputBucket, strings.TrimPrefix(input.InputKey, "/"))
	outputPrefix := strings.TrimPrefix(input.OutputPrefix, "/")
	if !strings.HasSuffix(outputPrefix, "/") {
		outputPrefix += "/"
	}
	outputURI := fmt.Sprintf("s3://%s/%s", input.OutputBucket, outputPrefix)

	jobARN, err := c.CreateModelInvocationJob(ctx, createJobRequest{
		JobName: input.JobName,
		ModelID: input.ModelID,
		RoleARN: roleARN,
		InputDataConfig: jobInputDataConfig{
			S3InputDataConfig: s3InputDataConfig{
				S3InputFormat: "JSONL",
				S3URI:         inputURI,
			},
		},
		OutputDataConfig: jobOutputDataConfig{
			S3OutputDataConfig: s3OutputDataConfig{
				S3URI: outputURI,
			},
		},
		TimeoutDurationInHours: input.TimeoutDurationInHours,
	})
	if err != nil {
		if c.auth != nil && attemptID > 0 {
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				_ = c.auth.TransportResult(ctx, attemptID, transport.AttemptResult{
					State:  transport.AttemptRejected,
					Status: apiErr.Status,
				}, isUnbilledStatus(apiErr.Status))
			} else {
				_ = c.auth.TransportResult(ctx, attemptID, transport.AttemptResult{
					State: transport.AttemptUnknown,
				}, false)
			}
		}
		return Job{}, err
	}

	if c.auth != nil && attemptID > 0 {
		if err := c.auth.TransportResult(ctx, attemptID, transport.AttemptResult{
			State:  transport.AttemptAccepted,
			Status: http.StatusOK,
		}, false); err != nil {
			return Job{}, err
		}
	}

	return Job{
		JobARN:            jobARN,
		JobName:           input.JobName,
		ModelID:           input.ModelID,
		Status:            StatusSubmitted,
		InputS3URI:        inputURI,
		OutputS3URI:       outputURI,
		SubmitTime:        c.now(),
		BudgetAttemptID:   attemptID,
		OutputBoundTokens: totalOutputBound,
	}, nil
}

// --- Bedrock Control Plane API ---

type createJobRequest struct {
	JobName                string              `json:"jobName"`
	ModelID                string              `json:"modelId"`
	RoleARN                string              `json:"roleArn"`
	InputDataConfig        jobInputDataConfig  `json:"inputDataConfig"`
	OutputDataConfig       jobOutputDataConfig `json:"outputDataConfig"`
	TimeoutDurationInHours int                 `json:"timeoutDurationInHours,omitempty"`
}

type jobInputDataConfig struct {
	S3InputDataConfig s3InputDataConfig `json:"s3InputDataConfig"`
}

type s3InputDataConfig struct {
	S3InputFormat string `json:"s3InputFormat,omitempty"`
	S3URI         string `json:"s3Uri"`
}

type jobOutputDataConfig struct {
	S3OutputDataConfig s3OutputDataConfig `json:"s3OutputDataConfig"`
}

type s3OutputDataConfig struct {
	S3URI string `json:"s3Uri"`
}

// CreateModelInvocationJob calls POST /model-invocation-job on the Bedrock
// control plane and returns the created job ARN.
func (c *JobClient) CreateModelInvocationJob(ctx context.Context, payload createJobRequest) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("bedrockbatch: marshal CreateModelInvocationJob: %w", err)
	}
	respBody, err := c.doBedrockJSON(ctx, http.MethodPost, "/model-invocation-job", body)
	if err != nil {
		return "", err
	}
	var out struct {
		JobARN string `json:"jobArn"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		return "", fmt.Errorf("bedrockbatch: decode CreateModelInvocationJob response: %w", err)
	}
	if out.JobARN == "" {
		return "", errors.New("bedrockbatch: CreateModelInvocationJob returned empty jobArn")
	}
	return out.JobARN, nil
}

// GetModelInvocationJob polls GET /model-invocation-job/{jobIdentifier} on the
// Bedrock control plane.
func (c *JobClient) GetModelInvocationJob(ctx context.Context, jobARN string) (Job, error) {
	if strings.TrimSpace(jobARN) == "" {
		return Job{}, errors.New("bedrockbatch: jobARN required")
	}
	path := "/model-invocation-job/" + url.PathEscape(jobARN)
	respBody, err := c.doBedrockJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Job{}, err
	}
	var raw struct {
		JobARN           string              `json:"jobArn"`
		JobName          string              `json:"jobName"`
		ModelID          string              `json:"modelId"`
		Status           JobStatus           `json:"status"`
		Message          string              `json:"message"`
		InputDataConfig  jobInputDataConfig  `json:"inputDataConfig"`
		OutputDataConfig jobOutputDataConfig `json:"outputDataConfig"`
		SubmitTime       *time.Time          `json:"submitTime"`
		EndTime          *time.Time          `json:"endTime"`
	}
	if err := json.Unmarshal(respBody, &raw); err != nil {
		return Job{}, fmt.Errorf("bedrockbatch: decode GetModelInvocationJob response: %w", err)
	}
	job := Job{
		JobARN:      raw.JobARN,
		JobName:     raw.JobName,
		ModelID:     raw.ModelID,
		Status:      raw.Status,
		Message:     raw.Message,
		InputS3URI:  raw.InputDataConfig.S3InputDataConfig.S3URI,
		OutputS3URI: raw.OutputDataConfig.S3OutputDataConfig.S3URI,
	}
	if job.JobARN == "" {
		job.JobARN = jobARN
	}
	if raw.SubmitTime != nil {
		job.SubmitTime = *raw.SubmitTime
	}
	if raw.EndTime != nil {
		job.EndTime = *raw.EndTime
	}
	return job, nil
}

// StopModelInvocationJob calls POST /model-invocation-job/{jobIdentifier}/stop
// on the Bedrock control plane.
func (c *JobClient) StopModelInvocationJob(ctx context.Context, jobARN string) error {
	if strings.TrimSpace(jobARN) == "" {
		return errors.New("bedrockbatch: jobARN required")
	}
	path := "/model-invocation-job/" + url.PathEscape(jobARN) + "/stop"
	_, err := c.doBedrockJSON(ctx, http.MethodPost, path, nil)
	return err
}

func (c *JobClient) doBedrockJSON(ctx context.Context, method, escapedPath string, payload []byte) ([]byte, error) {
	creds, err := c.resolveCredentials()
	if err != nil {
		return nil, err
	}
	fullURL := c.bedrockEndpoint + escapedPath
	var bodyReader io.Reader
	if len(payload) > 0 {
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if len(payload) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	awssigv4.Sign(req, payload, creds, c.region, "bedrock", c.now())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Service: "bedrock",
			Status:  resp.StatusCode,
			Body:    string(respBytes),
		}
	}
	return respBytes, nil
}

// --- Amazon S3 REST API (SigV4 single-encoded URI) ---

func escapeS3Key(key string) string {
	key = strings.TrimPrefix(key, "/")
	if key == "" {
		return ""
	}
	parts := strings.Split(key, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// PutObject uploads body to s3://{bucket}/{key} using single-encoded S3 SigV4.
func (c *JobClient) PutObject(ctx context.Context, bucket, key string, body []byte, contentType string) error {
	creds, err := c.resolveCredentials()
	if err != nil {
		return err
	}
	fullURL := fmt.Sprintf("%s/%s/%s", c.s3Endpoint, url.PathEscape(bucket), escapeS3Key(key))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, fullURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	awssigv4.Sign(req, body, creds, c.region, "s3", c.now())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &APIError{Service: "s3", Status: resp.StatusCode, Body: string(respBytes)}
	}
	return nil
}

// GetObject downloads s3://{bucket}/{key} using single-encoded S3 SigV4.
func (c *JobClient) GetObject(ctx context.Context, bucket, key string) ([]byte, error) {
	creds, err := c.resolveCredentials()
	if err != nil {
		return nil, err
	}
	fullURL := fmt.Sprintf("%s/%s/%s", c.s3Endpoint, url.PathEscape(bucket), escapeS3Key(key))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	awssigv4.Sign(req, nil, creds, c.region, "s3", c.now())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{Service: "s3", Status: resp.StatusCode, Body: string(respBytes)}
	}
	return respBytes, nil
}

// ListObjects lists object keys under prefix in bucket via S3 ListObjectsV2.
func (c *JobClient) ListObjects(ctx context.Context, bucket, prefix string) ([]string, error) {
	creds, err := c.resolveCredentials()
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("list-type", "2")
	if prefix != "" {
		q.Set("prefix", strings.TrimPrefix(prefix, "/"))
	}
	fullURL := fmt.Sprintf("%s/%s?%s", c.s3Endpoint, url.PathEscape(bucket), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	awssigv4.Sign(req, nil, creds, c.region, "s3", c.now())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{Service: "s3", Status: resp.StatusCode, Body: string(respBytes)}
	}
	var listResp struct {
		Contents []struct {
			Key string `xml:"Key"`
		} `xml:"Contents"`
	}
	if err := xml.Unmarshal(respBytes, &listResp); err != nil {
		return nil, fmt.Errorf("bedrockbatch: parse S3 ListObjectsV2 XML: %w", err)
	}
	keys := make([]string, 0, len(listResp.Contents))
	for _, item := range listResp.Contents {
		if item.Key != "" {
			keys = append(keys, item.Key)
		}
	}
	return keys, nil
}

// --- Output JSONL decoding & budget settlement ---

// ParseS3URI splits an "s3://bucket/key" URI into bucket and key/prefix.
func ParseS3URI(uri string) (bucket, key string, err error) {
	if !strings.HasPrefix(uri, "s3://") {
		return "", "", fmt.Errorf("bedrockbatch: invalid S3 URI %q", uri)
	}
	rest := strings.TrimPrefix(uri, "s3://")
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 {
		return "", "", fmt.Errorf("bedrockbatch: invalid S3 URI %q", uri)
	}
	return rest[:idx], rest[idx+1:], nil
}

// DecodeBatchJSONL parses Bedrock batch inference output JSONL into
// RecordResult values with llm.Response populated for each successful record.
func DecodeBatchJSONL(modelID string, data []byte) ([]RecordResult, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)

	var results []RecordResult
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var raw struct {
			RecordID    string `json:"recordId"`
			ModelOutput *struct {
				Content []struct {
					Type     string          `json:"type"`
					Text     string          `json:"text"`
					Thinking string          `json:"thinking"`
					ID       string          `json:"id"`
					Name     string          `json:"name"`
					Input    json.RawMessage `json:"input"`
				} `json:"content"`
				StopReason string `json:"stop_reason"`
				Usage      struct {
					InputTokens              int `json:"input_tokens"`
					OutputTokens             int `json:"output_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"modelOutput"`
			Error *struct {
				ErrorCode    int    `json:"errorCode"`
				ErrorMessage string `json:"errorMessage"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return nil, fmt.Errorf("bedrockbatch: decode output JSONL line: %w", err)
		}
		res := RecordResult{RecordID: raw.RecordID}
		if raw.Error != nil {
			res.Error = fmt.Sprintf("code %d: %s", raw.Error.ErrorCode, raw.Error.ErrorMessage)
			results = append(results, res)
			continue
		}
		if raw.ModelOutput == nil {
			res.Error = "missing modelOutput"
			results = append(results, res)
			continue
		}

		var blocks []llm.ContentBlock
		for _, blk := range raw.ModelOutput.Content {
			switch blk.Type {
			case "text":
				blocks = append(blocks, llm.TextBlock{Text: blk.Text})
			case "thinking":
				blocks = append(blocks, llm.ReasoningBlock{Text: blk.Thinking})
			case "tool_use":
				args := blk.Input
				if len(bytes.TrimSpace(args)) == 0 {
					args = json.RawMessage(`{}`)
				}
				blocks = append(blocks, llm.ToolCallBlock{
					ID:        llm.CallID(blk.ID),
					Name:      blk.Name,
					Arguments: args,
				})
			}
		}

		usage := llm.Usage{
			InputTokens:      raw.ModelOutput.Usage.InputTokens + raw.ModelOutput.Usage.CacheReadInputTokens + raw.ModelOutput.Usage.CacheCreationInputTokens,
			OutputTokens:     raw.ModelOutput.Usage.OutputTokens,
			CacheReadTokens:  raw.ModelOutput.Usage.CacheReadInputTokens,
			CacheWriteTokens: raw.ModelOutput.Usage.CacheCreationInputTokens,
		}
		res.Response = llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: blocks,
				Provenance: &llm.AssistantProvenance{
					Provider: bedrock.Name,
					Model:    modelID,
				},
			},
			StopReason: mapBatchStopReason(raw.ModelOutput.StopReason),
			Usage:      usage,
		}
		results = append(results, res)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("bedrockbatch: scan output JSONL: %w", err)
	}
	return results, nil
}

func mapBatchStopReason(raw string) llm.StopReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "refusal":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

// FetchResults downloads the output JSONL files for job from S3, decodes them
// into RecordResult values, and settles aggregate spend through c.auth at the
// "batch" tier rate when job.BudgetAttemptID is set.
func (c *JobClient) FetchResults(ctx context.Context, job Job) ([]RecordResult, error) {
	bucket, keyOrPrefix, err := ParseS3URI(job.OutputS3URI)
	if err != nil {
		return nil, err
	}

	var keys []string
	if strings.HasSuffix(keyOrPrefix, ".jsonl.out") || strings.HasSuffix(keyOrPrefix, ".jsonl") {
		keys = []string{keyOrPrefix}
	} else {
		listed, err := c.ListObjects(ctx, bucket, keyOrPrefix)
		if err != nil {
			return nil, fmt.Errorf("bedrockbatch: list output objects: %w", err)
		}
		for _, k := range listed {
			if strings.HasSuffix(k, ".jsonl.out") || strings.HasSuffix(k, ".jsonl") {
				keys = append(keys, k)
			}
		}
	}

	var all []RecordResult
	for _, k := range keys {
		data, err := c.GetObject(ctx, bucket, k)
		if err != nil {
			return nil, fmt.Errorf("bedrockbatch: get output object %q: %w", k, err)
		}
		recs, err := DecodeBatchJSONL(job.ModelID, data)
		if err != nil {
			return nil, err
		}
		all = append(all, recs...)
	}

	if c.auth != nil && job.BudgetAttemptID > 0 {
		batchPrices, ok := bedrock.PriceOfTier(job.ModelID, BatchTier)
		if !ok {
			_ = c.auth.Retain(ctx, budget.RetainRequest{
				AttemptID:    job.BudgetAttemptID,
				Provider:     bedrock.Name,
				Model:        job.ModelID,
				BoundNanoUSD: -1,
			})
			return all, fmt.Errorf("bedrockbatch: no %q tier price for model %q; reservation retained", BatchTier, job.ModelID)
		}

		var aggUsage llm.Usage
		var totalCharge int64
		for i := range all {
			if all[i].Error != "" {
				continue
			}
			u := all[i].Response.Usage
			charge, err := batchPrices.Charge(u)
			if err != nil {
				_ = c.auth.Retain(ctx, budget.RetainRequest{
					AttemptID:    job.BudgetAttemptID,
					Provider:     bedrock.Name,
					Model:        job.ModelID,
					BoundNanoUSD: -1,
				})
				return all, fmt.Errorf("bedrockbatch: price record %q: %w; reservation retained", all[i].RecordID, err)
			}
			all[i].Response.Usage.SettledCostNanoUSD = charge
			all[i].Response.Usage.PricingSource = budget.PricingSourceManviBudget
			totalCharge += charge
			aggUsage.InputTokens += u.InputTokens
			aggUsage.OutputTokens += u.OutputTokens
			aggUsage.CacheReadTokens += u.CacheReadTokens
			aggUsage.CacheWriteTokens += u.CacheWriteTokens
			aggUsage.CacheWrite1hTokens += u.CacheWrite1hTokens
			aggUsage.ReasoningTokens += u.ReasoningTokens
		}

		if _, err := c.auth.Settle(ctx, budget.SettleRequest{
			AttemptID:     job.BudgetAttemptID,
			Provider:      bedrock.Name,
			Model:         job.ModelID,
			Usage:         aggUsage,
			ChargeNanoUSD: totalCharge,
		}); err != nil {
			return all, fmt.Errorf("bedrockbatch: settle batch budget: %w", err)
		}
	}

	return all, nil
}
