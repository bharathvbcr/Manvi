package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	llmbedrock "github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Config configures a durable Bedrock Batch Worker.
type Config struct {
	Region          string
	BedrockEndpoint string
	S3Endpoint      string
	Bucket          string
	InputPrefix     string
	OutputPrefix    string
	RoleARN         string
	StateDir        string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Resolver        *credentials.Resolver
	HTTPClient      *http.Client
	Ledger          *budget.Ledger
	PollInterval    time.Duration
	Now             func() time.Time
}

// PollResult is the outcome of one polling step for a Bedrock Batch job.
type PollResult struct {
	Checkpoint Checkpoint
	Results    []BatchResult
	Done       bool
}

// Worker submits, checkpoints, resumes, polls, cleans up, and settles AWS
// Bedrock Batch jobs without blocking synchronous CLI invocations.
type Worker struct {
	cfg    Config
	client *awsClient
	store  *CheckpointStore
	now    func() time.Time
}

// NewWorker creates a durable Bedrock Batch worker backed by cfg.StateDir.
func NewWorker(cfg Config) (*Worker, error) {
	store, err := NewCheckpointStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 15 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Worker{
		cfg:    cfg,
		client: newAWSClient(cfg),
		store:  store,
		now:    now,
	}, nil
}

// Store returns the underlying durable CheckpointStore.
func (w *Worker) Store() *CheckpointStore { return w.store }

// Submit encodes items into S3 JSONL, reserves batch-tier budget (if a Ledger
// is configured), calls CreateModelInvocationJob, binds the job ARN to the
// durable budget reservation, and writes a local Checkpoint before returning.
// Submit never blocks waiting for AWS to finish executing the batch job.
func (w *Worker) Submit(ctx context.Context, jobName, model string, items []BatchItem) (Checkpoint, error) {
	jobName = strings.TrimSpace(jobName)
	if jobName == "" {
		return Checkpoint{}, errors.New("batch/bedrock: jobName is required")
	}
	if strings.TrimSpace(w.cfg.Bucket) == "" {
		return Checkpoint{}, errors.New("batch/bedrock: S3 bucket is required")
	}
	if strings.TrimSpace(w.cfg.RoleARN) == "" {
		return Checkpoint{}, errors.New("batch/bedrock: IAM role ARN is required")
	}

	jsonlBytes, err := EncodeJSONL(model, items)
	if err != nil {
		return Checkpoint{}, err
	}

	var attemptID uint64
	var reservedNano int64
	if w.cfg.Ledger != nil {
		reservedNano, err = estimateBatchReservation(model, items)
		if err != nil {
			return Checkpoint{}, err
		}
		attemptID, err = w.cfg.Ledger.ReserveBatch(ctx, budget.BatchReserveRequest{
			Provider:      llmbedrock.Name,
			Model:         model,
			ServiceTier:   llm.ServiceTierBatch,
			AmountNanoUSD: reservedNano,
		})
		if err != nil {
			return Checkpoint{}, fmt.Errorf("batch/bedrock: reserve batch budget: %w", err)
		}
	}

	inPrefix := strings.Trim(w.cfg.InputPrefix, "/")
	outPrefix := strings.Trim(w.cfg.OutputPrefix, "/")
	inputKey := path.Join(inPrefix, jobName, "input.jsonl")
	outputPrefix := strings.TrimRight(path.Join(outPrefix, jobName), "/") + "/"
	inputURI := fmt.Sprintf("s3://%s/%s", w.cfg.Bucket, inputKey)
	outputURI := fmt.Sprintf("s3://%s/%s", w.cfg.Bucket, outputPrefix)

	if err := w.client.PutObject(ctx, w.cfg.Bucket, inputKey, jsonlBytes); err != nil {
		if w.cfg.Ledger != nil && attemptID != 0 {
			_ = w.cfg.Ledger.ReleaseBatch(ctx, attemptID)
		}
		return Checkpoint{}, fmt.Errorf("batch/bedrock: upload input JSONL: %w", err)
	}

	jobARN, err := w.client.CreateModelInvocationJob(ctx, createJobRequest{
		JobName: jobName,
		RoleARN: w.cfg.RoleARN,
		ModelID: model,
		InputDataConfig: jobInputDataCfg{
			S3InputDataConfig: jobS3Config{S3URI: inputURI},
		},
		OutputDataConfig: jobOutputDataCfg{
			S3OutputDataConfig: jobS3Config{S3URI: outputURI},
		},
	})
	if err != nil {
		_ = w.client.DeleteObject(ctx, w.cfg.Bucket, inputKey)
		if w.cfg.Ledger != nil && attemptID != 0 {
			_ = w.cfg.Ledger.ReleaseBatch(ctx, attemptID)
		}
		return Checkpoint{}, fmt.Errorf("batch/bedrock: create model invocation job: %w", err)
	}

	if w.cfg.Ledger != nil && attemptID != 0 {
		if err := w.cfg.Ledger.AcceptBatch(ctx, attemptID, jobARN); err != nil {
			return Checkpoint{}, fmt.Errorf("batch/bedrock: accept batch budget reservation: %w", err)
		}
	}

	ts := w.now().UTC()
	cp := Checkpoint{
		JobName:         jobName,
		JobARN:          jobARN,
		Model:           model,
		InputURI:        inputURI,
		OutputURI:       outputURI,
		InputBucket:     w.cfg.Bucket,
		InputKey:        inputKey,
		OutputBucket:    w.cfg.Bucket,
		OutputPrefix:    outputPrefix,
		BudgetAttemptID: attemptID,
		ReservedNanoUSD: reservedNano,
		Status:          StatusSubmitted,
		RecordCount:     len(items),
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}
	if err := w.store.Save(cp); err != nil {
		return Checkpoint{}, fmt.Errorf("batch/bedrock: save checkpoint: %w", err)
	}
	return cp, nil
}

// PollOnce reloads the checkpoint for jobARN, queries GetModelInvocationJob,
// and if the job has reached a terminal state downloads and decodes S3 output
// JSONL into llm.Response records, settles batch spend in budget.Ledger, and
// cleans up staged S3 objects.
func (w *Worker) PollOnce(ctx context.Context, jobARN string) (PollResult, error) {
	cp, err := w.store.Load(jobARN)
	if err != nil {
		return PollResult{}, fmt.Errorf("batch/bedrock: load checkpoint: %w", err)
	}

	info, err := w.client.GetModelInvocationJob(ctx, cp.JobARN)
	if err != nil {
		return PollResult{Checkpoint: cp}, fmt.Errorf("batch/bedrock: get model invocation job: %w", err)
	}

	cp.Status = info.Status
	cp.Message = info.Message
	cp.UpdatedAt = w.now().UTC()
	if err := w.store.Save(cp); err != nil {
		return PollResult{Checkpoint: cp}, err
	}

	if !IsTerminalStatus(cp.Status) {
		return PollResult{Checkpoint: cp, Done: false}, nil
	}

	var results []BatchResult
	var outputKeys []string
	if cp.Status == StatusCompleted || cp.Status == StatusPartiallyCompleted {
		keys, err := w.client.ListObjects(ctx, cp.OutputBucket, cp.OutputPrefix)
		if err != nil {
			return PollResult{Checkpoint: cp}, fmt.Errorf("batch/bedrock: list output objects: %w", err)
		}
		outputKeys = keys
		for _, key := range keys {
			if !strings.HasSuffix(key, ".jsonl.out") && !strings.HasSuffix(key, ".jsonl") {
				continue
			}
			raw, err := w.client.GetObject(ctx, cp.OutputBucket, key)
			if err != nil {
				return PollResult{Checkpoint: cp}, fmt.Errorf("batch/bedrock: download output %s: %w", key, err)
			}
			part, err := DecodeOutputJSONL(cp.Model, raw)
			if err != nil {
				return PollResult{Checkpoint: cp}, fmt.Errorf("batch/bedrock: decode output %s: %w", key, err)
			}
			results = append(results, part...)
		}
	}

	if w.cfg.Ledger != nil && cp.BudgetAttemptID != 0 && !cp.BudgetResolved {
		if err := w.settleCheckpointBudget(ctx, &cp, results); err != nil {
			return PollResult{Checkpoint: cp, Results: results}, err
		}
	}

	if !cp.CleanedUp {
		var cleanupErr error
		if cp.InputBucket != "" && cp.InputKey != "" {
			cleanupErr = errors.Join(cleanupErr, w.client.DeleteObject(ctx, cp.InputBucket, cp.InputKey))
		}
		for _, key := range outputKeys {
			cleanupErr = errors.Join(cleanupErr, w.client.DeleteObject(ctx, cp.OutputBucket, key))
		}
		if cleanupErr != nil {
			return PollResult{Checkpoint: cp, Results: results}, fmt.Errorf("batch/bedrock: cleanup staged S3 objects: %w", cleanupErr)
		}
		cp.CleanedUp = true
	}

	cp.UpdatedAt = w.now().UTC()
	if err := w.store.Save(cp); err != nil {
		return PollResult{Checkpoint: cp, Results: results}, err
	}
	return PollResult{
		Checkpoint: cp,
		Results:    results,
		Done:       true,
	}, nil
}

func (w *Worker) settleCheckpointBudget(ctx context.Context, cp *Checkpoint, results []BatchResult) error {
	if cp.Status == StatusFailed || cp.Status == StatusExpired || cp.Status == StatusStopped {
		if len(results) == 0 {
			if err := w.cfg.Ledger.ReleaseBatch(ctx, cp.BudgetAttemptID); err != nil {
				return fmt.Errorf("batch/bedrock: release batch budget: %w", err)
			}
			cp.BudgetResolved = true
			return nil
		}
	}

	prices, ok := llmbedrock.PriceOf(cp.Model)
	if !ok {
		if err := w.cfg.Ledger.RetainBatch(ctx, cp.BudgetAttemptID, -1); err != nil {
			return fmt.Errorf("batch/bedrock: retain unpriced batch budget: %w", err)
		}
		cp.BudgetResolved = true
		return nil
	}

	var totalCharge int64
	for i := range results {
		if results[i].Response == nil {
			continue
		}
		u := &results[i].Response.Usage
		if u.ServiceTier == "" {
			u.ServiceTier = llm.ServiceTierBatch
		}
		charge, err := prices.Charge(*u)
		if err != nil {
			return fmt.Errorf("batch/bedrock: price record %q: %w", results[i].RecordID, err)
		}
		u.SettledCostNanoUSD = charge
		u.PricingSource = budget.PricingSourceManviBudget
		totalCharge += charge
	}

	if err := w.cfg.Ledger.SettleBatch(ctx, cp.BudgetAttemptID, totalCharge); err != nil {
		return fmt.Errorf("batch/bedrock: settle batch budget: %w", err)
	}
	cp.SettledNanoUSD = totalCharge
	cp.BudgetResolved = true
	return nil
}

// ResumePending reloads all pending checkpoints from StateDir (surviving
// process restarts) and polls each once.
func (w *Worker) ResumePending(ctx context.Context) ([]PollResult, error) {
	pending, err := w.store.ListPending()
	if err != nil {
		return nil, err
	}
	out := make([]PollResult, 0, len(pending))
	for _, cp := range pending {
		res, err := w.PollOnce(ctx, cp.JobARN)
		if err != nil {
			return out, err
		}
		out = append(out, res)
	}
	return out, nil
}

// PollUntilDone polls jobARN at cfg.PollInterval until the job reaches a
// terminal state and settles, or ctx is cancelled.
func (w *Worker) PollUntilDone(ctx context.Context, jobARN string) (PollResult, error) {
	for {
		res, err := w.PollOnce(ctx, jobARN)
		if err != nil || res.Done {
			return res, err
		}
		timer := time.NewTimer(w.cfg.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return res, ctx.Err()
		case <-timer.C:
		}
	}
}

func estimateBatchReservation(model string, items []BatchItem) (int64, error) {
	prices, ok := llmbedrock.PriceOf(model)
	if !ok {
		return 0, fmt.Errorf("batch/bedrock: no price for model %q; batch job cannot be metered", model)
	}
	cap, ok := llmbedrock.Capability(model)
	if !ok || cap.ContextWindow <= 0 {
		return 0, fmt.Errorf("batch/bedrock: unknown capability for model %q", model)
	}
	var total int64
	for _, item := range items {
		raw, err := json.Marshal(item.Request)
		if err != nil {
			return 0, fmt.Errorf("batch/bedrock: size item %q: %w", item.RecordID, err)
		}
		promptBound := min(len(raw)+budget.PromptOverheadTokens, cap.ContextWindow)
		outputBound := item.Request.MaxTokens
		if outputBound <= 0 {
			outputBound = 8192
			if cap.MaxOutputTokens > 0 && outputBound > cap.MaxOutputTokens {
				outputBound = cap.MaxOutputTokens
			}
		}
		amt, err := prices.ReserveForTier(llm.ServiceTierBatch, promptBound, outputBound)
		if err != nil {
			return 0, fmt.Errorf("batch/bedrock: reserve item %q: %w", item.RecordID, err)
		}
		total += amt
	}
	return total, nil
}
