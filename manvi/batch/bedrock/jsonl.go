// Package bedrock implements a durable, crash-resilient AWS Bedrock Batch
// inference worker.
//
// Unlike synchronous ConverseStream/InvokeModelWithResponseStream calls in
// manvi/llm/bedrock, AWS Bedrock Batch jobs run asynchronously for minutes or
// hours. This package encodes llm.Request batches into S3 JSONL files, submits
// CreateModelInvocationJob requests, persists durable local job checkpoints,
// resumes polling after process restarts, decodes output JSONL into
// llm.Response records, cleans up staged S3 objects, and settles final spend
// at batch tier rates in manvi/llm/budget.
package bedrock

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	llmbedrock "github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

// BatchItem is one prompt request to include in a Bedrock Batch JSONL input file.
type BatchItem struct {
	RecordID string      `json:"record_id"`
	Request  llm.Request `json:"request"`
}

// BatchResult is one decoded record from a Bedrock Batch output JSONL file.
type BatchResult struct {
	RecordID string        `json:"record_id"`
	Response *llm.Response `json:"response,omitempty"`
	Error    string        `json:"error,omitempty"`
}

type batchInputRecord struct {
	RecordID   string          `json:"recordId"`
	ModelInput json.RawMessage `json:"modelInput"`
}

// EncodeJSONL encodes items into AWS Bedrock Batch input JSONL format, using
// the Anthropic-on-Bedrock request schema for each record's modelInput.
func EncodeJSONL(model string, items []BatchItem) ([]byte, error) {
	if len(items) == 0 {
		return nil, errors.New("batch/bedrock: at least one batch item is required")
	}
	cap, ok := llmbedrock.Capability(model)
	if !ok {
		return nil, fmt.Errorf("batch/bedrock: unknown or invalid model %q", model)
	}
	var buf bytes.Buffer
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		recID := strings.TrimSpace(item.RecordID)
		if recID == "" {
			recID = fmt.Sprintf("rec-%06d", i+1)
		}
		if seen[recID] {
			return nil, fmt.Errorf("batch/bedrock: duplicate record_id %q", recID)
		}
		seen[recID] = true

		req := item.Request
		if req.Model == "" {
			req.Model = model
		}
		if err := cap.Validate(req); err != nil {
			return nil, fmt.Errorf("batch/bedrock: item %q: %w", recID, err)
		}
		maxTokens := req.MaxTokens
		if maxTokens <= 0 {
			maxTokens = 8192
			if cap.MaxOutputTokens > 0 && maxTokens > cap.MaxOutputTokens {
				maxTokens = cap.MaxOutputTokens
			}
		}
		modelInput, err := llmbedrock.EncodeAnthropicBedrockBody(req, maxTokens)
		if err != nil {
			return nil, fmt.Errorf("batch/bedrock: encode item %q: %w", recID, err)
		}
		line, err := json.Marshal(batchInputRecord{
			RecordID:   recID,
			ModelInput: json.RawMessage(modelInput),
		})
		if err != nil {
			return nil, fmt.Errorf("batch/bedrock: marshal record %q: %w", recID, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

type batchOutputRecord struct {
	RecordID    string            `json:"recordId"`
	ModelOutput *anthropicOutput  `json:"modelOutput,omitempty"`
	Error       *batchOutputError `json:"error,omitempty"`
}

type batchOutputError struct {
	ErrorCode    int    `json:"errorCode,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
}

type anthropicOutput struct {
	Content    []anthropicOutputBlock `json:"content"`
	StopReason string                 `json:"stop_reason"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type anthropicOutputBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Thinking string          `json:"thinking,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
}

// DecodeOutputJSONL parses a Bedrock Batch output JSONL payload into
// BatchResult records with llm.Response values tagged with ServiceTier "batch".
func DecodeOutputJSONL(model string, raw []byte) ([]BatchResult, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	var results []BatchResult
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec batchOutputRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("batch/bedrock: parse output JSONL line %d: %w", lineNo, err)
		}
		if rec.Error != nil {
			msg := rec.Error.ErrorMessage
			if msg == "" {
				msg = fmt.Sprintf("error code %d", rec.Error.ErrorCode)
			}
			results = append(results, BatchResult{
				RecordID: rec.RecordID,
				Error:    msg,
			})
			continue
		}
		if rec.ModelOutput == nil {
			results = append(results, BatchResult{
				RecordID: rec.RecordID,
				Error:    "missing modelOutput in batch record",
			})
			continue
		}
		resp := decodeAnthropicOutput(model, rec.ModelOutput)
		results = append(results, BatchResult{
			RecordID: rec.RecordID,
			Response: &resp,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("batch/bedrock: scan output JSONL: %w", err)
	}
	return results, nil
}

func decodeAnthropicOutput(model string, out *anthropicOutput) llm.Response {
	var content []llm.ContentBlock
	hasToolUse := false
	for _, blk := range out.Content {
		switch blk.Type {
		case "thinking":
			if blk.Thinking != "" {
				content = append(content, llm.ReasoningBlock{Text: blk.Thinking})
			}
		case "text":
			content = append(content, llm.TextBlock{Text: blk.Text})
		case "tool_use":
			hasToolUse = true
			args := bytes.TrimSpace(blk.Input)
			if len(args) == 0 {
				args = []byte("{}")
			}
			content = append(content, llm.ToolCallBlock{
				ID:        llm.CallID(blk.ID),
				Name:      blk.Name,
				Arguments: json.RawMessage(args),
			})
		}
	}

	reason := mapBatchStopReason(out.StopReason, hasToolUse)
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
				Provider: llmbedrock.Name,
				Model:    model,
			},
		},
		StopReason: reason,
		Usage:      usage,
	}
}

func mapBatchStopReason(raw string, hasToolUse bool) llm.StopReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "refusal":
		return llm.StopRefusal
	case "":
		if hasToolUse {
			return llm.StopToolUse
		}
		return llm.StopEndTurn
	default:
		return llm.StopOther
	}
}
