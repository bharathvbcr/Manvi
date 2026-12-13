package bedrock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// BatchConfig configures AWS S3 staging and Bedrock control-plane endpoints
// for asynchronous Bedrock Batch inference jobs.
type BatchConfig struct {
	// ControlPlaneEndpoint overrides https://bedrock.{region}.amazonaws.com.
	ControlPlaneEndpoint string
	// S3Endpoint overrides https://s3.{region}.amazonaws.com (path-style URLs).
	S3Endpoint string
	// S3Bucket is the bucket used for staging JSONL input and reading output.
	S3Bucket string
	// InputPrefix is the S3 key prefix for uploaded input JSONL files.
	// Defaults to "manvi-batch/input/".
	InputPrefix string
	// OutputPrefix is the S3 key prefix for Bedrock batch outputs.
	// Defaults to "manvi-batch/output/".
	OutputPrefix string
	// RoleARN is the IAM role ARN passed to CreateModelInvocationJob.
	RoleARN string
	// JobNamePrefix optionally prefixes generated batch job names.
	// Defaults to "manvi-batch".
	JobNamePrefix string
}

var _ llm.BatchProvider = (*Adapter)(nil)

func (a *Adapter) controlPlaneEndpoint() string {
	if ep := strings.TrimRight(strings.TrimSpace(a.cfg.Batch.ControlPlaneEndpoint), "/"); ep != "" {
		return ep
	}
	return fmt.Sprintf("https://bedrock.%s.amazonaws.com", a.region)
}

func (a *Adapter) s3Endpoint() string {
	if ep := strings.TrimRight(strings.TrimSpace(a.cfg.Batch.S3Endpoint), "/"); ep != "" {
		return ep
	}
	return fmt.Sprintf("https://s3.%s.amazonaws.com", a.region)
}

func (a *Adapter) newS3Client(contentType string) *transport.Client {
	client := transport.New(Name, a.s3Endpoint(), func() (http.Header, error) {
		h := http.Header{}
		if contentType != "" {
			h.Set("Content-Type", contentType)
		}
		return h, nil
	})
	client.RequestIDHeader = "x-amz-request-id"
	client.Retry = a.client.Retry
	if a.client.HTTP != nil {
		client.HTTP = a.client.HTTP
	}
	client.SignRequest = func(req *http.Request, payload []byte) error {
		return a.authorizeServiceRequest(req, payload, "s3")
	}
	return client
}

type batchInputRecord struct {
	RecordID   string          `json:"recordId"`
	ModelInput json.RawMessage `json:"modelInput"`
}

const maxBatchControlPlaneResponseBytes = 4 << 20

type createBatchJobRequest struct {
	JobName          string                `json:"jobName"`
	ModelID          string                `json:"modelId"`
	RoleARN          string                `json:"roleArn"`
	InputDataConfig  batchInputDataConfig  `json:"inputDataConfig"`
	OutputDataConfig batchOutputDataConfig `json:"outputDataConfig"`
}

type batchInputDataConfig struct {
	S3InputDataConfig batchS3InputDataConfig `json:"s3InputDataConfig"`
}

type batchS3InputDataConfig struct {
	S3InputFormat string `json:"s3InputFormat,omitempty"`
	S3URI         string `json:"s3Uri"`
}

type batchOutputDataConfig struct {
	S3OutputDataConfig batchS3OutputDataConfig `json:"s3OutputDataConfig"`
}

type batchS3OutputDataConfig struct {
	S3URI string `json:"s3Uri"`
}

type createBatchJobResponse struct {
	JobARN string `json:"jobArn"`
}

type getBatchJobResponse struct {
	JobARN           string                `json:"jobArn"`
	JobName          string                `json:"jobName"`
	ModelID          string                `json:"modelId"`
	Status           string                `json:"status"`
	Message          string                `json:"message"`
	OutputDataConfig batchOutputDataConfig `json:"outputDataConfig"`
}

// SubmitBatch stages items as a JSONL file in S3 (signed with SigV4 service
// "s3" using single-encoded paths) and submits a Bedrock CreateModelInvocationJob
// request (signed with SigV4 service "bedrock").
func (a *Adapter) SubmitBatch(ctx context.Context, items []llm.BatchItem) (llm.BatchJobInfo, error) {
	if len(items) == 0 {
		return llm.BatchJobInfo{}, errors.New("bedrock: batch requires at least one item")
	}
	bucket := strings.TrimSpace(a.cfg.Batch.S3Bucket)
	if bucket == "" {
		return llm.BatchJobInfo{}, errors.New("bedrock: batch S3Bucket is required")
	}
	roleARN := strings.TrimSpace(a.cfg.Batch.RoleARN)
	if roleARN == "" {
		return llm.BatchJobInfo{}, errors.New("bedrock: batch RoleARN is required")
	}

	modelID := strings.TrimSpace(items[0].Request.Model)
	if modelID == "" {
		return llm.BatchJobInfo{}, errors.New("bedrock: batch item missing model")
	}

	var jsonlBuf bytes.Buffer
	for i, item := range items {
		if strings.TrimSpace(item.Request.Model) != modelID {
			return llm.BatchJobInfo{}, fmt.Errorf("bedrock: batch items must target one model (got %q and %q)", modelID, item.Request.Model)
		}
		cap, ok := a.Capability(item.Request.Model)
		if !ok {
			return llm.BatchJobInfo{}, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", item.Request.Model, Models())
		}
		if err := cap.Validate(item.Request); err != nil {
			return llm.BatchJobInfo{}, err
		}
		maxTokens := a.AppliedMaxTokens(item.Request)
		bodyBytes, err := encodeAnthropicBedrockBody(item.Request, maxTokens)
		if err != nil {
			return llm.BatchJobInfo{}, fmt.Errorf("bedrock: encode batch item %d: %w", i, err)
		}
		recID := item.RecordID
		if recID == "" {
			recID = fmt.Sprintf("record-%06d", i)
		}
		line, err := json.Marshal(batchInputRecord{
			RecordID:   recID,
			ModelInput: json.RawMessage(bodyBytes),
		})
		if err != nil {
			return llm.BatchJobInfo{}, fmt.Errorf("bedrock: marshal batch record %q: %w", recID, err)
		}
		jsonlBuf.Write(line)
		jsonlBuf.WriteByte('\n')
	}

	jobPrefix := strings.TrimSpace(a.cfg.Batch.JobNamePrefix)
	if jobPrefix == "" {
		jobPrefix = "manvi-batch"
	}
	stamp := a.now().UTC().Format("20060102T150405Z")
	jobName := fmt.Sprintf("%s-%s", jobPrefix, stamp)

	inputPrefix := strings.TrimLeft(strings.TrimSpace(a.cfg.Batch.InputPrefix), "/")
	if inputPrefix == "" {
		inputPrefix = "manvi-batch/input/"
	}
	if !strings.HasSuffix(inputPrefix, "/") {
		inputPrefix += "/"
	}
	inputKey := inputPrefix + jobName + ".jsonl"

	outputPrefix := strings.TrimLeft(strings.TrimSpace(a.cfg.Batch.OutputPrefix), "/")
	if outputPrefix == "" {
		outputPrefix = "manvi-batch/output/"
	}
	if !strings.HasSuffix(outputPrefix, "/") {
		outputPrefix += "/"
	}
	outputURI := fmt.Sprintf("s3://%s/%s", bucket, outputPrefix)

	// 1. Stage JSONL input to S3 with single-encoded SigV4 signing.
	s3Path := buildS3Path(bucket, inputKey)
	s3Client := a.newS3Client("application/jsonl")
	putResp, err := s3Client.Put(ctx, s3Path, jsonlBuf.Bytes())
	if err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: upload batch input to s3://%s/%s: %w", bucket, inputKey, err)
	}
	_, _ = io.Copy(io.Discard, putResp.Body)
	_ = putResp.Body.Close()

	// 2. Submit CreateModelInvocationJob to Bedrock control plane.
	createReq := createBatchJobRequest{
		JobName: jobName,
		ModelID: modelID,
		RoleARN: roleARN,
		InputDataConfig: batchInputDataConfig{
			S3InputDataConfig: batchS3InputDataConfig{
				S3InputFormat: "JSONL",
				S3URI:         fmt.Sprintf("s3://%s/%s", bucket, inputKey),
			},
		},
		OutputDataConfig: batchOutputDataConfig{
			S3OutputDataConfig: batchS3OutputDataConfig{
				S3URI: outputURI,
			},
		},
	}
	cpClient := a.newJSONClient(a.controlPlaneEndpoint(), "bedrock")
	cpResp, err := cpClient.Post(ctx, "/model-invocation-job", createReq)
	if err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: create model invocation job: %w", err)
	}
	defer func() { _ = cpResp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(cpResp.Body, maxBatchControlPlaneResponseBytes))
	if err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: read create job response: %w", err)
	}
	var created createBatchJobResponse
	if err := json.Unmarshal(raw, &created); err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: decode create job response: %w", err)
	}
	if created.JobARN == "" {
		return llm.BatchJobInfo{}, errors.New("bedrock: create job response missing jobArn")
	}

	return llm.BatchJobInfo{
		JobID:          created.JobARN,
		Status:         llm.BatchJobSubmitted,
		Model:          modelID,
		OutputLocation: outputURI,
	}, nil
}

// GetBatchJob polls Bedrock control-plane GetModelInvocationJob for jobID.
func (a *Adapter) GetBatchJob(ctx context.Context, jobID string) (llm.BatchJobInfo, error) {
	if strings.TrimSpace(jobID) == "" {
		return llm.BatchJobInfo{}, errors.New("bedrock: batch jobID is required")
	}
	cpClient := a.newJSONClient(a.controlPlaneEndpoint(), "bedrock")
	path := "/model-invocation-job/" + url.PathEscape(jobID)
	resp, err := cpClient.Get(ctx, path)
	if err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: get model invocation job: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBatchControlPlaneResponseBytes))
	if err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: read get job response: %w", err)
	}
	var got getBatchJobResponse
	if err := json.Unmarshal(raw, &got); err != nil {
		return llm.BatchJobInfo{}, fmt.Errorf("bedrock: decode get job response: %w", err)
	}
	id := got.JobARN
	if id == "" {
		id = jobID
	}
	return llm.BatchJobInfo{
		JobID:          id,
		Status:         mapBatchStatus(got.Status),
		Model:          got.ModelID,
		OutputLocation: got.OutputDataConfig.S3OutputDataConfig.S3URI,
		FailureMessage: got.Message,
	}, nil
}

// ReadBatchResults downloads the completed JSONL output from S3 (signed with
// SigV4 service "s3" using single-encoded paths) and parses each record into a
// settled llm.BatchResult.
func (a *Adapter) ReadBatchResults(ctx context.Context, job llm.BatchJobInfo) ([]llm.BatchResult, error) {
	outputURI := strings.TrimSpace(job.OutputLocation)
	model := job.Model
	if outputURI == "" {
		if job.JobID == "" {
			return nil, errors.New("bedrock: batch job missing output location and job ID")
		}
		refreshed, err := a.GetBatchJob(ctx, job.JobID)
		if err != nil {
			return nil, err
		}
		outputURI = strings.TrimSpace(refreshed.OutputLocation)
		if model == "" {
			model = refreshed.Model
		}
	}
	bucket, key, err := parseS3URI(outputURI)
	if err != nil {
		return nil, err
	}

	s3Client := a.newS3Client("")
	resp, err := s3Client.Get(ctx, buildS3Path(bucket, key))
	if err != nil {
		return nil, fmt.Errorf("bedrock: download batch output %s: %w", outputURI, err)
	}
	defer func() { _ = resp.Body.Close() }()

	return parseBatchOutputJSONL(resp.Body, model)
}

func mapBatchStatus(raw string) llm.BatchJobStatus {
	switch raw {
	case "Submitted", "Validating", "Scheduled":
		return llm.BatchJobSubmitted
	case "InProgress":
		return llm.BatchJobInProgress
	case "Completed", "PartiallyCompleted":
		return llm.BatchJobCompleted
	case "Failed", "Expired":
		return llm.BatchJobFailed
	case "Stopping", "Stopped":
		return llm.BatchJobStopped
	default:
		return llm.BatchJobInProgress
	}
}

func parseS3URI(uri string) (bucket, key string, err error) {
	trimmed := strings.TrimSpace(uri)
	if !strings.HasPrefix(trimmed, "s3://") {
		return "", "", fmt.Errorf("bedrock: invalid S3 URI %q", uri)
	}
	rest := strings.TrimPrefix(trimmed, "s3://")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash == len(rest)-1 {
		return "", "", fmt.Errorf("bedrock: S3 URI %q missing bucket or key", uri)
	}
	return rest[:slash], rest[slash+1:], nil
}

func buildS3Path(bucket, key string) string {
	parts := strings.Split(strings.TrimLeft(key, "/"), "/")
	escaped := make([]string, 0, len(parts)+1)
	escaped = append(escaped, url.PathEscape(bucket))
	for _, p := range parts {
		escaped = append(escaped, url.PathEscape(p))
	}
	return "/" + strings.Join(escaped, "/")
}

type batchOutputRecord struct {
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

func parseBatchOutputJSONL(r io.Reader, model string) ([]llm.BatchResult, error) {
	scanner := bufio.NewScanner(r)
	// Allow large model responses up to 16 MiB per JSONL record.
	scanner.Buffer(make([]byte, 64*1024), 16<<20)

	var results []llm.BatchResult
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec batchOutputRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("bedrock: parse batch output line %d: %w", lineNum, err)
		}
		if rec.Error != nil {
			msg := rec.Error.ErrorMessage
			if msg == "" {
				msg = fmt.Sprintf("error code %d", rec.Error.ErrorCode)
			}
			results = append(results, llm.BatchResult{
				RecordID: rec.RecordID,
				Error:    msg,
			})
			continue
		}
		if rec.ModelOutput == nil {
			results = append(results, llm.BatchResult{
				RecordID: rec.RecordID,
				Error:    "missing modelOutput",
			})
			continue
		}

		var content []llm.ContentBlock
		hasToolUse := false
		for _, blk := range rec.ModelOutput.Content {
			switch blk.Type {
			case "thinking":
				if blk.Thinking != "" {
					content = append(content, llm.ReasoningBlock{Text: blk.Thinking})
				}
			case "text":
				if blk.Text != "" {
					content = append(content, llm.TextBlock{Text: blk.Text})
				}
			case "tool_use":
				hasToolUse = true
				args := blk.Input
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				content = append(content, llm.ToolCallBlock{
					ID:        llm.CallID(blk.ID),
					Name:      blk.Name,
					Arguments: args,
				})
			}
		}

		reason := mapStopReason(rec.ModelOutput.StopReason)
		if rec.ModelOutput.StopReason == "" {
			if hasToolUse {
				reason = llm.StopToolUse
			} else {
				reason = llm.StopEndTurn
			}
		}
		u := rec.ModelOutput.Usage
		usage := llm.Usage{
			InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CacheReadInputTokens,
			CacheWriteTokens: u.CacheCreationInputTokens,
			ServiceTier:      llm.ServiceTierBatch,
		}
		results = append(results, llm.BatchResult{
			RecordID: rec.RecordID,
			Response: llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: content,
					Provenance: &llm.AssistantProvenance{
						Provider: Name,
						Model:    model,
					},
				},
				StopReason: reason,
				Usage:      usage,
			},
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("bedrock: scan batch output: %w", err)
	}
	return results, nil
}
