package bedrock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

var _ llm.BatchProvider = (*Adapter)(nil)

type batchInputRecord struct {
	RecordID   string          `json:"recordId"`
	ModelInput json.RawMessage `json:"modelInput"`
}

type batchOutputRecord struct {
	RecordID    string            `json:"recordId"`
	ModelOutput *batchModelOutput `json:"modelOutput,omitempty"`
	Error       *batchRecordError `json:"error,omitempty"`
}

type batchRecordError struct {
	ErrorCode    int    `json:"errorCode,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
}

type batchModelOutput struct {
	Content    []batchContentBlock `json:"content"`
	StopReason string              `json:"stop_reason"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type batchContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
}

type anthropicBatchBody struct {
	AnthropicVersion string         `json:"anthropic_version"`
	MaxTokens        int            `json:"max_tokens"`
	System           string         `json:"system,omitempty"`
	Messages         []batchMessage `json:"messages"`
	Tools            []batchTool    `json:"tools,omitempty"`
	Temperature      *float64       `json:"temperature,omitempty"`
	TopP             *float64       `json:"top_p,omitempty"`
	TopK             *int           `json:"top_k,omitempty"`
	StopSequences    []string       `json:"stop_sequences,omitempty"`
	OutputConfig     map[string]any `json:"output_config,omitempty"`
	Thinking         map[string]any `json:"thinking,omitempty"`
}

type batchMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type batchTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// SubmitBatch stages JSONL inputs to S3 with s3.Client.PutObject and starts an
// AWS Bedrock batch inference job via bedrock.Client.CreateModelInvocationJob.
func (a *Adapter) SubmitBatch(ctx context.Context, req llm.BatchRequest) (llm.BatchJob, error) {
	cap, ok := a.Capability(req.Model)
	if !ok {
		return llm.BatchJob{}, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", req.Model, Models())
	}
	if len(req.Items) == 0 {
		return llm.BatchJob{}, errors.New("bedrock: batch request requires at least one item")
	}
	roleARN := strings.TrimSpace(req.RoleARN)
	if roleARN == "" {
		roleARN = strings.TrimSpace(a.cfg.BatchRoleARN)
	}
	if roleARN == "" {
		return llm.BatchJob{}, errors.New("bedrock: batch request requires role_arn")
	}
	inBucket, inKey, err := parseS3URI(req.InputURI)
	if err != nil || inKey == "" {
		return llm.BatchJob{}, fmt.Errorf("bedrock: invalid batch input_uri %q: %w", req.InputURI, err)
	}
	if _, _, err := parseS3URI(req.OutputURI); err != nil {
		return llm.BatchJob{}, fmt.Errorf("bedrock: invalid batch output_uri %q: %w", req.OutputURI, err)
	}

	var buf bytes.Buffer
	for i, item := range req.Items {
		itemReq := item.Request
		if itemReq.Model == "" {
			itemReq.Model = req.Model
		}
		if err := cap.Validate(itemReq); err != nil {
			return llm.BatchJob{}, fmt.Errorf("bedrock: batch item %d (%q): %w", i, item.RecordID, err)
		}
		recordID := strings.TrimSpace(item.RecordID)
		if recordID == "" {
			recordID = fmt.Sprintf("rec-%06d", i+1)
		}
		maxTokens := a.AppliedMaxTokens(itemReq)
		modelInput, err := encodeBatchModelInput(itemReq, maxTokens)
		if err != nil {
			return llm.BatchJob{}, fmt.Errorf("bedrock: encode batch item %q: %w", recordID, err)
		}
		line, err := json.Marshal(batchInputRecord{
			RecordID:   recordID,
			ModelInput: modelInput,
		})
		if err != nil {
			return llm.BatchJob{}, fmt.Errorf("bedrock: marshal batch record %q: %w", recordID, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}

	_, brClient, s3Client, err := a.ensureClients(ctx)
	if err != nil {
		return llm.BatchJob{}, err
	}

	if _, err := s3Client.PutObject(withAttemptCounter(ctx), &s3.PutObjectInput{
		Bucket:      aws.String(inBucket),
		Key:         aws.String(inKey),
		Body:        bytes.NewReader(buf.Bytes()),
		ContentType: aws.String("application/jsonl"),
	}); err != nil {
		return llm.BatchJob{}, fmt.Errorf("bedrock: upload batch input to %s: %w", req.InputURI, err)
	}

	jobName := strings.TrimSpace(req.JobName)
	if jobName == "" {
		jobName = fmt.Sprintf("manvi-batch-%d", a.now().UnixNano())
	}

	out, err := brClient.CreateModelInvocationJob(withAttemptCounter(ctx), &bedrock.CreateModelInvocationJobInput{
		JobName: aws.String(jobName),
		ModelId: aws.String(req.Model),
		RoleArn: aws.String(roleARN),
		InputDataConfig: &bedrocktypes.ModelInvocationJobInputDataConfigMemberS3InputDataConfig{
			Value: bedrocktypes.ModelInvocationJobS3InputDataConfig{
				S3Uri: aws.String(req.InputURI),
			},
		},
		OutputDataConfig: &bedrocktypes.ModelInvocationJobOutputDataConfigMemberS3OutputDataConfig{
			Value: bedrocktypes.ModelInvocationJobS3OutputDataConfig{
				S3Uri: aws.String(req.OutputURI),
			},
		},
	})
	if err != nil {
		return llm.BatchJob{}, fmt.Errorf("bedrock: create batch job: %w", err)
	}

	return llm.BatchJob{
		ID:        aws.ToString(out.JobArn),
		Status:    llm.BatchStatusSubmitted,
		Model:     req.Model,
		InputURI:  req.InputURI,
		OutputURI: req.OutputURI,
	}, nil
}

// GetBatch queries the status of an AWS Bedrock batch inference job via
// bedrock.Client.GetModelInvocationJob.
func (a *Adapter) GetBatch(ctx context.Context, jobID string) (llm.BatchJob, error) {
	if strings.TrimSpace(jobID) == "" {
		return llm.BatchJob{}, errors.New("bedrock: jobID is required")
	}
	_, brClient, _, err := a.ensureClients(ctx)
	if err != nil {
		return llm.BatchJob{}, err
	}
	out, err := brClient.GetModelInvocationJob(withAttemptCounter(ctx), &bedrock.GetModelInvocationJobInput{
		JobIdentifier: aws.String(jobID),
	})
	if err != nil {
		return llm.BatchJob{}, fmt.Errorf("bedrock: get batch job %q: %w", jobID, err)
	}

	var inputURI, outputURI string
	if inCfg, ok := out.InputDataConfig.(*bedrocktypes.ModelInvocationJobInputDataConfigMemberS3InputDataConfig); ok {
		inputURI = aws.ToString(inCfg.Value.S3Uri)
	}
	if outCfg, ok := out.OutputDataConfig.(*bedrocktypes.ModelInvocationJobOutputDataConfigMemberS3OutputDataConfig); ok {
		outputURI = aws.ToString(outCfg.Value.S3Uri)
	}

	return llm.BatchJob{
		ID:        aws.ToString(out.JobArn),
		Status:    mapBatchStatus(out.Status),
		Model:     aws.ToString(out.ModelId),
		InputURI:  inputURI,
		OutputURI: outputURI,
		Message:   aws.ToString(out.Message),
	}, nil
}

// FetchBatchResults downloads batch output JSONL object(s) from S3 via
// s3.Client.GetObject (listing with ListObjectsV2 when OutputURI is a prefix)
// and decodes each record into llm.BatchResult with aggregated batch usage.
func (a *Adapter) FetchBatchResults(ctx context.Context, job llm.BatchJob) (llm.BatchResult, error) {
	bucket, key, err := parseS3URI(job.OutputURI)
	if err != nil {
		return llm.BatchResult{}, fmt.Errorf("bedrock: invalid batch output_uri %q: %w", job.OutputURI, err)
	}
	_, _, s3Client, err := a.ensureClients(ctx)
	if err != nil {
		return llm.BatchResult{}, err
	}

	var keys []string
	if key == "" || strings.HasSuffix(key, "/") || (!strings.HasSuffix(key, ".jsonl") && !strings.HasSuffix(key, ".jsonl.out")) {
		listOut, err := s3Client.ListObjectsV2(withAttemptCounter(ctx), &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket),
			Prefix: aws.String(key),
		})
		if err != nil {
			return llm.BatchResult{}, fmt.Errorf("bedrock: list batch outputs in %s: %w", job.OutputURI, err)
		}
		for _, obj := range listOut.Contents {
			k := aws.ToString(obj.Key)
			if strings.HasSuffix(k, ".jsonl.out") || strings.HasSuffix(k, ".jsonl") {
				keys = append(keys, k)
			}
		}
	} else {
		keys = []string{key}
	}

	res := llm.BatchResult{
		Job: job,
		Usage: llm.Usage{
			ServiceTier: llm.ServiceTierBatch,
		},
	}

	for _, objKey := range keys {
		getOut, err := s3Client.GetObject(withAttemptCounter(ctx), &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(objKey),
		})
		if err != nil {
			return llm.BatchResult{}, fmt.Errorf("bedrock: download batch output s3://%s/%s: %w", bucket, objKey, err)
		}
		err = decodeBatchOutputStream(getOut.Body, job.Model, &res)
		_ = getOut.Body.Close()
		if err != nil {
			return llm.BatchResult{}, fmt.Errorf("bedrock: decode batch output s3://%s/%s: %w", bucket, objKey, err)
		}
	}

	return res, nil
}

func decodeBatchOutputStream(r io.Reader, model string, res *llm.BatchResult) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec batchOutputRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return fmt.Errorf("invalid JSONL record: %w", err)
		}
		item := llm.BatchResultItem{RecordID: rec.RecordID}
		if rec.Error != nil && (rec.Error.ErrorMessage != "" || rec.Error.ErrorCode != 0) {
			item.Error = fmt.Sprintf("error %d: %s", rec.Error.ErrorCode, rec.Error.ErrorMessage)
			res.Items = append(res.Items, item)
			continue
		}
		if rec.ModelOutput != nil {
			resp := decodeBatchModelOutput(rec.ModelOutput, model)
			item.Response = &resp
			res.Usage.InputTokens += resp.Usage.InputTokens
			res.Usage.OutputTokens += resp.Usage.OutputTokens
			res.Usage.CacheReadTokens += resp.Usage.CacheReadTokens
			res.Usage.CacheWriteTokens += resp.Usage.CacheWriteTokens
		}
		res.Items = append(res.Items, item)
	}
	return scanner.Err()
}

func decodeBatchModelOutput(out *batchModelOutput, model string) llm.Response {
	var content []llm.ContentBlock
	for _, b := range out.Content {
		switch b.Type {
		case "text":
			content = append(content, llm.TextBlock{Text: b.Text})
		case "thinking":
			content = append(content, llm.ReasoningBlock{Text: b.Thinking, Signature: b.Signature})
		case "tool_use":
			args := b.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			content = append(content, llm.ToolCallBlock{
				ID:        llm.CallID(b.ID),
				Name:      b.Name,
				Arguments: args,
			})
		}
	}
	usage := llm.Usage{
		InputTokens:      out.Usage.InputTokens + out.Usage.CacheReadInputTokens + out.Usage.CacheCreationInputTokens,
		OutputTokens:     out.Usage.OutputTokens,
		CacheReadTokens:  out.Usage.CacheReadInputTokens,
		CacheWriteTokens: out.Usage.CacheCreationInputTokens,
		ServiceTier:      llm.ServiceTierBatch,
	}
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    model,
			},
		},
		StopReason: mapBatchStopReason(out.StopReason),
		Usage:      usage,
	}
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

func mapBatchStatus(s bedrocktypes.ModelInvocationJobStatus) llm.BatchJobStatus {
	switch s {
	case bedrocktypes.ModelInvocationJobStatusSubmitted:
		return llm.BatchStatusSubmitted
	case bedrocktypes.ModelInvocationJobStatusValidating:
		return llm.BatchStatusValidating
	case bedrocktypes.ModelInvocationJobStatusScheduled:
		return llm.BatchStatusScheduled
	case bedrocktypes.ModelInvocationJobStatusInProgress:
		return llm.BatchStatusInProgress
	case bedrocktypes.ModelInvocationJobStatusCompleted:
		return llm.BatchStatusCompleted
	case bedrocktypes.ModelInvocationJobStatusPartiallyCompleted:
		return llm.BatchStatusPartiallyCompleted
	case bedrocktypes.ModelInvocationJobStatusFailed:
		return llm.BatchStatusFailed
	case bedrocktypes.ModelInvocationJobStatusStopping:
		return llm.BatchStatusStopping
	case bedrocktypes.ModelInvocationJobStatusStopped:
		return llm.BatchStatusStopped
	case bedrocktypes.ModelInvocationJobStatusExpired:
		return llm.BatchStatusExpired
	default:
		return llm.BatchJobStatus(strings.ToLower(string(s)))
	}
}

func parseS3URI(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", err
	}
	if u.Scheme != "s3" || u.Host == "" {
		return "", "", errors.New("expected s3://bucket/key URI")
	}
	return u.Host, strings.TrimPrefix(u.Path, "/"), nil
}

func encodeBatchModelInput(req llm.Request, maxTokens int) ([]byte, error) {
	msgs := make([]batchMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := string(m.Role)
		if role == string(llm.RoleSystem) {
			continue
		}
		var blocks []any
		for _, blk := range m.Content {
			switch b := blk.(type) {
			case llm.TextBlock:
				blocks = append(blocks, map[string]any{"type": "text", "text": b.Text})
			case llm.ToolCallBlock:
				var input any = map[string]any{}
				if len(b.Arguments) > 0 {
					_ = json.Unmarshal(b.Arguments, &input)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    string(b.ID),
					"name":  b.Name,
					"input": input,
				})
			case llm.ToolResultBlock:
				var textParts []string
				for _, tb := range b.Content {
					if t, ok := tb.(llm.TextBlock); ok {
						textParts = append(textParts, t.Text)
					}
				}
				blocks = append(blocks, map[string]any{
					"type":        "tool_result",
					"tool_use_id": string(b.ToolCallID),
					"content":     strings.Join(textParts, "\n"),
					"is_error":    b.IsError,
				})
			case llm.ImageBlock:
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": b.MediaType,
						"data":       base64.StdEncoding.EncodeToString(b.Data),
					},
				})
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
		}
		msgs = append(msgs, batchMessage{Role: role, Content: blocks})
	}

	var tools []batchTool
	if !req.NoToolCalls {
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, batchTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: schema,
			})
		}
	}

	body := anthropicBatchBody{
		AnthropicVersion: AnthropicBedrockVersion,
		MaxTokens:        maxTokens,
		System:           req.System,
		Messages:         msgs,
		Tools:            tools,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		TopK:             req.TopK,
		StopSequences:    req.Stop,
	}
	if req.Effort != "" {
		body.OutputConfig = map[string]any{"effort": req.Effort}
		body.Thinking = map[string]any{
			"type":          "enabled",
			"budget_tokens": thinkingBudgetForEffort(req.Effort, maxTokens),
		}
	}
	return json.Marshal(body)
}
