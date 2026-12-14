package serve

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	batchbedrock "github.com/bharathvbcr/Manvi/manvi/batch/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// PRReviewBatchSubmitParams are the wire parameters for work.review.pr.batch.submit.
type PRReviewBatchSubmitParams struct {
	CheckoutPath    string                 `json:"checkout_path"`
	BaseSHA         string                 `json:"base_sha"`
	HeadSHA         string                 `json:"head_sha"`
	LastReviewedSHA string                 `json:"last_reviewed_sha,omitempty"`
	Repository      string                 `json:"repository,omitempty"`
	PullNumber      int                    `json:"pull_number,omitempty"`
	TaskID          string                 `json:"task_id,omitempty"`
	DevMapSlices    []PRDevMapSlice        `json:"devmap_slices,omitempty"`
	Personas        []PRReviewPersona      `json:"personas,omitempty"`
	BudgetEnvelope  PRReviewBudgetEnvelope `json:"budget_envelope"`
	Rubric          *dc.ReviewRubric       `json:"rubric,omitempty"`
	AutoFix         *PRReviewAutoFixConfig `json:"auto_fix,omitempty"`
}

// PRReviewBatchSubmitResult is the structured answer from work.review.pr.batch.submit.
type PRReviewBatchSubmitResult struct {
	OK                 bool     `json:"ok"`
	JobARN             string   `json:"job_arn"`
	JobName            string   `json:"job_name"`
	Status             string   `json:"status"`
	Model              string   `json:"model"`
	RecordCount        int      `json:"record_count"`
	ReservedNanoUSD    int64    `json:"reserved_nano_usd"`
	ReviewedHeadSHA    string   `json:"reviewed_head_sha"`
	IncrementalFromSHA string   `json:"incremental_from_sha,omitempty"`
	FilesReviewed      []string `json:"files_reviewed,omitempty"`
	FilesSkipped       []string `json:"files_skipped,omitempty"`
}

// PRReviewBatchPollParams are the wire parameters for work.review.pr.batch.poll.
type PRReviewBatchPollParams struct {
	JobARN string `json:"job_arn"`
}

// PRReviewBatchPollResult is the structured answer from work.review.pr.batch.poll.
type PRReviewBatchPollResult struct {
	OK      bool            `json:"ok"`
	JobARN  string          `json:"job_arn"`
	Status  string          `json:"status"`
	Done    bool            `json:"done"`
	Message string          `json:"message,omitempty"`
	Review  *PRReviewResult `json:"review,omitempty"`
}

// prReviewBatchMeta is the durable sidecar metadata persisted alongside the
// batch/bedrock Checkpoint so polling and crash recovery can reconstruct the
// Ed25519-signed dc.ReviewRecord without re-reading the original RPC request.
type prReviewBatchMeta struct {
	JobARN               string                   `json:"job_arn"`
	JobName              string                   `json:"job_name"`
	Model                string                   `json:"model"`
	CheckoutPath         string                   `json:"checkout_path"`
	BaseSHA              string                   `json:"base_sha"`
	HeadSHA              string                   `json:"head_sha"`
	LastReviewedSHA      string                   `json:"last_reviewed_sha,omitempty"`
	Repository           string                   `json:"repository,omitempty"`
	PullNumber           int                      `json:"pull_number,omitempty"`
	TaskID               string                   `json:"task_id"`
	Rubric               dc.ReviewRubric          `json:"rubric"`
	Personas             []PRReviewPersona        `json:"personas"`
	IncrementalFromSHA   string                   `json:"incremental_from_sha,omitempty"`
	FilesReviewed        []string                 `json:"files_reviewed,omitempty"`
	FilesSkipped         []string                 `json:"files_skipped,omitempty"`
	IsolationVerified    bool                     `json:"isolation_verified"`
	BudgetCeilingNanoUSD int64                    `json:"budget_ceiling_nano_usd"`
	LedgerPath           string                   `json:"ledger_path,omitempty"`
	AutoFix              *PRReviewAutoFixConfig   `json:"auto_fix,omitempty"`
	CompletedResult      *PRReviewBatchPollResult `json:"completed_result,omitempty"`
}

func prReviewBatchMetaPath(stateDir, jobARN string) string {
	sum := sha256.Sum256([]byte(jobARN))
	return filepath.Join(stateDir, "meta-"+hex.EncodeToString(sum[:12])+".json")
}

func savePRReviewBatchMeta(stateDir string, meta prReviewBatchMeta) error {
	if strings.TrimSpace(stateDir) == "" {
		return errors.New("batch state directory is required")
	}
	if strings.TrimSpace(meta.JobARN) == "" {
		return errors.New("batch metadata missing job_arn")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create batch state dir: %w", err)
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal batch review metadata: %w", err)
	}
	f, err := os.CreateTemp(stateDir, ".meta-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp batch review metadata: %w", err)
	}
	tmpName := f.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("write batch review metadata: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync batch review metadata: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close batch review metadata: %w", err)
	}
	target := prReviewBatchMetaPath(stateDir, meta.JobARN)
	// #nosec G703 -- target is derived from a fixed-length hex hash inside stateDir.
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("rename batch review metadata: %w", err)
	}
	return syncdir.Dir(stateDir)
}

func loadPRReviewBatchMeta(stateDir, jobARN string) (prReviewBatchMeta, error) {
	if strings.TrimSpace(stateDir) == "" {
		return prReviewBatchMeta{}, errors.New("batch state directory is required")
	}
	// #nosec G304 G703 -- path is derived from a fixed-length hex hash inside stateDir.
	raw, err := os.ReadFile(prReviewBatchMetaPath(stateDir, jobARN))
	if err != nil {
		return prReviewBatchMeta{}, err
	}
	var meta prReviewBatchMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return prReviewBatchMeta{}, fmt.Errorf("decode batch review metadata: %w", err)
	}
	return meta, nil
}

func generateBatchJobName(pullNumber int, headSHA string) string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	shortSHA := headSHA
	if len(shortSHA) > 8 {
		shortSHA = shortSHA[:8]
	}
	if pullNumber > 0 {
		return fmt.Sprintf("pr-review-%d-%s-%s", pullNumber, shortSHA, hex.EncodeToString(rnd[:]))
	}
	return fmt.Sprintf("pr-review-%s-%s", shortSHA, hex.EncodeToString(rnd[:]))
}

func (m *PRReviewModule) handleReviewPRBatchSubmit(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchSubmitParams
	if err := decodeParams(raw, OpWorkReviewPRBatchSubmit, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}

	if m.Deps.BatchConfig == nil {
		return nil, &Error{
			Code:    ErrDependency,
			Message: "bedrock batch worker is not configured (set MANVI_BEDROCK_BATCH_BUCKET, MANVI_BEDROCK_BATCH_ROLE_ARN, and MANVI_BEDROCK_BATCH_STATE_DIR)",
		}
	}

	root, rootErr := canonicalRepoRoot(ctx, "checkout_path", params.CheckoutPath)
	if rootErr != nil {
		return nil, rootErr
	}
	if !isPRReviewSHA40(params.BaseSHA) || !isPRReviewSHA40(params.HeadSHA) {
		return nil, badRequest("base_sha and head_sha must be 40-hex commit SHAs")
	}
	if params.LastReviewedSHA != "" && !isPRReviewSHA40(params.LastReviewedSHA) {
		return nil, badRequest("last_reviewed_sha must be a 40-hex commit SHA")
	}
	if params.BudgetEnvelope.MaxSpendNanoUSD <= 0 {
		return nil, badRequest("budget_envelope.max_spend_nano_usd must be positive; unbudgeted batch reviews are refused")
	}

	personas := params.Personas
	if len(personas) == 0 {
		personas = defaultPRReviewPersonas()
		for i := range personas {
			personas[i].InferenceTier = llm.ServiceTierBatch
		}
	} else {
		copied := make([]PRReviewPersona, len(personas))
		copy(copied, personas)
		personas = copied
	}
	if len(personas) < dc.MinIndependentReviewers {
		return nil, badRequest("at least %d independent personas are required (got %d)", dc.MinIndependentReviewers, len(personas))
	}
	if len(personas) > maxPRReviewPersonas {
		return nil, badRequest("too many personas (%d > %d)", len(personas), maxPRReviewPersonas)
	}

	seenIDs := make(map[string]bool, len(personas))
	batchModel := ""
	for i := range personas {
		p := &personas[i]
		p.ID = strings.TrimSpace(p.ID)
		p.Persona = strings.TrimSpace(p.Persona)
		if p.ID == "" {
			p.ID = fmt.Sprintf("persona-%d", i+1)
		}
		if seenIDs[p.ID] {
			return nil, badRequest("duplicate persona id %q: independent reviewers need distinct ids", p.ID)
		}
		seenIDs[p.ID] = true
		if p.Persona == "" {
			p.Persona = p.ID
		}
		p.Model = strings.TrimSpace(p.Model)
		if p.Model == "" {
			p.Model = bedrock.DefaultModel
		}
		if batchModel == "" {
			batchModel = p.Model
		} else if p.Model != batchModel {
			return nil, badRequest("all personas in a Bedrock batch job must use the same model (%q vs %q)", batchModel, p.Model)
		}
		tier := strings.ToLower(strings.TrimSpace(p.InferenceTier))
		if tier == "" {
			tier = llm.ServiceTierBatch
		}
		if tier != llm.ServiceTierBatch {
			return nil, badRequest("persona %q inference_tier %q must be %q for %s", p.ID, p.InferenceTier, llm.ServiceTierBatch, OpWorkReviewPRBatchSubmit)
		}
		p.InferenceTier = tier
		if p.MaxTokens <= 0 {
			p.MaxTokens = defaultPRReviewMaxTokens
		}
		if strings.TrimSpace(p.SystemPrompt) == "" {
			p.SystemPrompt = fmt.Sprintf("You are an independent read-only reviewer (%s). Return ONLY JSON {\"summary\":\"...\",\"findings\":[{\"id\":\"...\",\"severity\":\"blocker|major|nit\",\"path\":\"...\",\"line\":1,\"summary\":\"...\"}]}.", p.Persona)
		}
	}

	timeout := m.Deps.Timeout
	if timeout <= 0 {
		timeout = defaultPRReviewTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Compute incremental DevMap diff scope.
	diffScope, err := buildPRDiffScope(runCtx, root, params.BaseSHA, params.HeadSHA, params.LastReviewedSHA, params.DevMapSlices)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("compute review diff scope: %v", err)}
	}

	rubric := resolvePRRubric(params.Rubric)
	taskID := strings.TrimSpace(params.TaskID)
	if taskID == "" {
		if params.PullNumber > 0 {
			taskID = fmt.Sprintf("pr-%d", params.PullNumber)
		} else {
			taskID = "pr-review"
		}
	}

	// Build isolated single-turn read-only persona prompts for batch JSONL.
	promptParams := PRReviewParams{
		CheckoutPath:    root,
		BaseSHA:         params.BaseSHA,
		HeadSHA:         params.HeadSHA,
		LastReviewedSHA: params.LastReviewedSHA,
		Repository:      params.Repository,
		PullNumber:      params.PullNumber,
		TaskID:          taskID,
		DevMapSlices:    params.DevMapSlices,
		Personas:        personas,
		BudgetEnvelope:  params.BudgetEnvelope,
		Rubric:          params.Rubric,
		AutoFix:         params.AutoFix,
	}

	items := make([]batchbedrock.BatchItem, 0, len(personas))
	isolationVerified := true
	for _, persona := range personas {
		userPrompt := buildIsolatedPersonaPrompt(persona, rubric, promptParams, diffScope)
		req := llm.Request{
			Model:       persona.Model,
			System:      persona.SystemPrompt,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: userPrompt}}}},
			Tools:       nil,
			MaxTokens:   persona.MaxTokens,
			NoToolCalls: true,
			ServiceTier: llm.ServiceTierBatch,
		}
		if len(req.Messages) != 1 || len(req.Tools) != 0 || !req.NoToolCalls {
			isolationVerified = false
		}
		items = append(items, batchbedrock.BatchItem{
			RecordID: persona.ID,
			Request:  req,
		})
	}

	jobName := generateBatchJobName(params.PullNumber, params.HeadSHA)
	workerCfg := *m.Deps.BatchConfig
	ledgerPath := strings.TrimSpace(params.BudgetEnvelope.LedgerPath)
	if workerCfg.Ledger == nil {
		if ledgerPath == "" {
			if err := os.MkdirAll(workerCfg.StateDir, 0o700); err != nil {
				return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("create batch state dir: %v", err)}
			}
			ledgerPath = filepath.Join(workerCfg.StateDir, "ledger-"+jobName+".json")
		}
		ledger, err := budget.Open(runCtx, ledgerPath, params.BudgetEnvelope.MaxSpendNanoUSD)
		if err != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("open batch budget ledger: %v", err)}
		}
		workerCfg.Ledger = ledger
	}

	worker, err := batchbedrock.NewWorker(workerCfg)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}

	cp, err := worker.Submit(runCtx, jobName, batchModel, items)
	if err != nil {
		if errors.Is(err, budget.ErrExhausted) {
			return nil, &Error{
				Code:    ErrBudgetExceeded,
				Message: fmt.Sprintf("batch budget ceiling (%d nano-USD) exhausted: %v", params.BudgetEnvelope.MaxSpendNanoUSD, err),
			}
		}
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("submit bedrock batch review: %v", err)}
	}

	meta := prReviewBatchMeta{
		JobARN:               cp.JobARN,
		JobName:              cp.JobName,
		Model:                cp.Model,
		CheckoutPath:         root,
		BaseSHA:              params.BaseSHA,
		HeadSHA:              params.HeadSHA,
		LastReviewedSHA:      params.LastReviewedSHA,
		Repository:           params.Repository,
		PullNumber:           params.PullNumber,
		TaskID:               taskID,
		Rubric:               rubric,
		Personas:             personas,
		IncrementalFromSHA:   diffScope.IncrementalFromSHA,
		FilesReviewed:        diffScope.FilesReviewed,
		FilesSkipped:         diffScope.FilesSkipped,
		IsolationVerified:    isolationVerified,
		BudgetCeilingNanoUSD: params.BudgetEnvelope.MaxSpendNanoUSD,
		LedgerPath:           ledgerPath,
		AutoFix:              params.AutoFix,
	}
	if err := savePRReviewBatchMeta(workerCfg.StateDir, meta); err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("persist batch review metadata: %v", err)}
	}

	return PRReviewBatchSubmitResult{
		OK:                 true,
		JobARN:             cp.JobARN,
		JobName:            cp.JobName,
		Status:             cp.Status,
		Model:              cp.Model,
		RecordCount:        cp.RecordCount,
		ReservedNanoUSD:    cp.ReservedNanoUSD,
		ReviewedHeadSHA:    params.HeadSHA,
		IncrementalFromSHA: diffScope.IncrementalFromSHA,
		FilesReviewed:      diffScope.FilesReviewed,
		FilesSkipped:       diffScope.FilesSkipped,
	}, nil
}

func (m *PRReviewModule) handleReviewPRBatchPoll(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchPollParams
	if err := decodeParams(raw, OpWorkReviewPRBatchPoll, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if m.Deps.BatchConfig == nil {
		return nil, &Error{
			Code:    ErrDependency,
			Message: "bedrock batch worker is not configured",
		}
	}
	jobARN := strings.TrimSpace(params.JobARN)
	if jobARN == "" {
		return nil, badRequest("job_arn is required")
	}

	timeout := m.Deps.Timeout
	if timeout <= 0 {
		timeout = defaultPRReviewTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, rpcErr := m.pollBatchJob(runCtx, jobARN)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return res, nil
}

func (m *PRReviewModule) pollBatchJob(ctx context.Context, jobARN string) (PRReviewBatchPollResult, *Error) {
	stateDir := m.Deps.BatchConfig.StateDir
	meta, err := loadPRReviewBatchMeta(stateDir, jobARN)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PRReviewBatchPollResult{}, badRequest("unknown batch job_arn %q", jobARN)
		}
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("load batch review metadata: %v", err)}
	}
	if meta.CompletedResult != nil {
		return *meta.CompletedResult, nil
	}

	workerCfg := *m.Deps.BatchConfig
	ledger := workerCfg.Ledger
	if ledger == nil {
		if strings.TrimSpace(meta.LedgerPath) == "" {
			return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: "batch review metadata missing ledger_path"}
		}
		var openErr error
		ledger, openErr = budget.Open(ctx, meta.LedgerPath, meta.BudgetCeilingNanoUSD)
		if openErr != nil {
			return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("open batch budget ledger: %v", openErr)}
		}
		workerCfg.Ledger = ledger
	}

	worker, err := batchbedrock.NewWorker(workerCfg)
	if err != nil {
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}

	pollRes, err := worker.PollOnce(ctx, jobARN)
	if err != nil {
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("poll bedrock batch job: %v", err), Retryable: true}
	}
	if !pollRes.Done {
		return PRReviewBatchPollResult{
			OK:      true,
			JobARN:  jobARN,
			Status:  pollRes.Checkpoint.Status,
			Done:    false,
			Message: pollRes.Checkpoint.Message,
		}, nil
	}

	return m.finalizeBatchPoll(ctx, stateDir, meta, ledger, pollRes)
}

func (m *PRReviewModule) finalizeBatchPoll(
	ctx context.Context,
	stateDir string,
	meta prReviewBatchMeta,
	ledger *budget.Ledger,
	pollRes batchbedrock.PollResult,
) (PRReviewBatchPollResult, *Error) {
	byRecord := make(map[string]batchbedrock.BatchResult, len(pollRes.Results))
	for _, r := range pollRes.Results {
		byRecord[r.RecordID] = r
	}

	var (
		reviewerRuns   = make([]dc.ReviewerRun, 0, len(meta.Personas))
		recordFindings []dc.ReviewFinding
		inlineComments []PRInlineComment
		summaries      []string
		totalInTok     int
		totalOutTok    int
		completedCount int
	)
	seenFindingKey := make(map[string]bool)

	for _, persona := range meta.Personas {
		br, ok := byRecord[persona.ID]
		if !ok || br.Error != "" || br.Response == nil {
			errMsg := br.Error
			if errMsg == "" {
				if pollRes.Checkpoint.Message != "" {
					errMsg = fmt.Sprintf("batch job %s: %s", pollRes.Checkpoint.Status, pollRes.Checkpoint.Message)
				} else {
					errMsg = fmt.Sprintf("batch job %s produced no response for persona %s", pollRes.Checkpoint.Status, persona.ID)
				}
			}
			reviewerRuns = append(reviewerRuns, dc.ReviewerRun{
				ID:      persona.ID,
				Persona: persona.Persona,
				Model:   persona.Model,
				Status:  dc.ReviewerFailed,
				Error:   truncateReviewText(errMsg, 512),
			})
			continue
		}

		var textBuf strings.Builder
		for _, blk := range br.Response.Message.Content {
			if tb, ok := blk.(llm.TextBlock); ok {
				textBuf.WriteString(tb.Text)
			}
		}
		parsedSummary, parsedFindings := parsePersonaResponse(persona.Persona, textBuf.String())
		totalInTok += br.Response.Usage.InputTokens
		totalOutTok += br.Response.Usage.OutputTokens
		completedCount++
		if parsedSummary != "" {
			summaries = append(summaries, fmt.Sprintf("[%s] %s", persona.Persona, parsedSummary))
		}
		reviewerRuns = append(reviewerRuns, dc.ReviewerRun{
			ID:      persona.ID,
			Persona: persona.Persona,
			Model:   persona.Model,
			Status:  dc.ReviewerCompleted,
		})

		for _, f := range parsedFindings {
			key := fmt.Sprintf("%s:%d:%s", f.Path, f.Line, strings.ToLower(strings.TrimSpace(f.Summary)))
			if seenFindingKey[key] {
				continue
			}
			seenFindingKey[key] = true
			fid := fmt.Sprintf("f-%d", len(recordFindings)+1)
			loc := f.Path
			if f.Path != "" && f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
			}
			recordFindings = append(recordFindings, dc.ReviewFinding{
				ID:         fid,
				Severity:   f.Severity,
				Summary:    truncateReviewText(f.Summary, 1024),
				Location:   loc,
				Resolution: dc.ResolutionOpen,
			})
			if f.Path != "" && checkPRReviewRepoPath(f.Path) == nil {
				line := f.Line
				if line <= 0 {
					line = 1
				}
				inlineComments = append(inlineComments, PRInlineComment{
					Path:     f.Path,
					Line:     line,
					Side:     "RIGHT",
					Severity: string(f.Severity),
					Persona:  f.Persona,
					Body:     fmt.Sprintf("**[%s · %s]** %s", f.Persona, f.Severity, f.Summary),
				})
			}
		}
	}

	isoProbe := dc.IsolationPassed
	isoDetail := "Each reviewer executed in a fresh single-turn read-only Bedrock Batch JSONL record with zero shared deliberation history and no write tools."
	if !meta.IsolationVerified {
		isoProbe = dc.IsolationFailed
		isoDetail = "Isolation invariant check failed."
	}
	critSum := sha256.Sum256([]byte("pr-review:" + meta.BaseSHA + ".." + meta.HeadSHA))
	subjSum := sha256.Sum256([]byte(meta.HeadSHA))
	record := dc.ReviewRecord{
		Schema:                dc.ReviewRecordSchema,
		TaskID:                meta.TaskID,
		AcceptanceCriterionID: "pr-multi-persona-review",
		SubjectHash:           "commit-sha256:" + hex.EncodeToString(subjSum[:]),
		CriterionSHA256:       hex.EncodeToString(critSum[:]),
		Harness:               "manvi-serve-batch",
		Rubric:                meta.Rubric,
		Isolation: dc.ReviewIsolation{
			Probe:  isoProbe,
			Detail: isoDetail,
		},
		Reviewers: reviewerRuns,
		Findings:  recordFindings,
	}

	keyID, privKey, pubKeyB64, keyErr := m.signingKey()
	if keyErr != nil {
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("review signing key: %v", keyErr)}
	}
	if err := record.Sign(keyID, privKey); err != nil {
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("sign review record: %v", err)}
	}
	if err := record.Validate(); err != nil {
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("validate review record: %v", err)}
	}

	// Optional opt-in auto-fix workflow runs in an isolated read-write worktree
	// after batch findings return (never on fork PRs).
	var autoFixRes *PRAutoFixResult
	if meta.AutoFix != nil && meta.AutoFix.Enabled && completedCount >= dc.MinIndependentReviewers {
		var baseProvider llm.Provider
		if m.Deps.NewBedrock != nil {
			baseProvider = m.Deps.NewBedrock()
		} else {
			baseProvider = bedrock.New(bedrock.Config{}, nil)
		}
		meteredProvider := &budget.Provider{
			Inner:  baseProvider,
			Ledger: ledger,
			TaskID: meta.TaskID,
		}
		afParams := PRReviewParams{
			CheckoutPath: meta.CheckoutPath,
			BaseSHA:      meta.BaseSHA,
			HeadSHA:      meta.HeadSHA,
			Repository:   meta.Repository,
			PullNumber:   meta.PullNumber,
			TaskID:       meta.TaskID,
			Personas:     meta.Personas,
			AutoFix:      meta.AutoFix,
		}
		afRes, afIn, afOut := m.runAutoFix(ctx, meta.CheckoutPath, afParams, meteredProvider, inlineComments)
		totalInTok += afIn
		totalOutTok += afOut
		autoFixRes = afRes
	}

	var snap budget.Snapshot
	if ledger != nil {
		var snapErr error
		snap, snapErr = ledger.Snapshot(ctx)
		if snapErr != nil {
			return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("read budget ledger snapshot: %v", snapErr)}
		}
	}

	overallSummary := fmt.Sprintf("Completed %d/%d independent batch reviewer personas on %d file(s) (%d finding(s)).",
		completedCount, len(meta.Personas), len(meta.FilesReviewed), len(recordFindings))
	if len(summaries) > 0 {
		overallSummary += "\n\n" + strings.Join(summaries, "\n")
	}

	jobSucceeded := pollRes.Checkpoint.Status == batchbedrock.StatusCompleted ||
		pollRes.Checkpoint.Status == batchbedrock.StatusPartiallyCompleted
	reviewOK := jobSucceeded && completedCount >= dc.MinIndependentReviewers

	reviewRes := PRReviewResult{
		OK:                 reviewOK,
		ReviewRecord:       record,
		SigningPublicKey:   pubKeyB64,
		Comments:           inlineComments,
		Summary:            overallSummary,
		ReviewedHeadSHA:    meta.HeadSHA,
		IncrementalFromSHA: meta.IncrementalFromSHA,
		FilesReviewed:      meta.FilesReviewed,
		FilesSkipped:       meta.FilesSkipped,
		Budget: PRReviewBudgetSummary{
			CeilingNanoUSD:  meta.BudgetCeilingNanoUSD,
			SettledNanoUSD:  snap.SpentNanoUSD,
			RetainedNanoUSD: snap.RetainedNanoUSD,
			SettledCalls:    snap.Settled,
			InputTokens:     totalInTok,
			OutputTokens:    totalOutTok,
			InferenceTier:   llm.ServiceTierBatch,
		},
		AutoFix: autoFixRes,
	}

	final := PRReviewBatchPollResult{
		OK:      reviewOK,
		JobARN:  meta.JobARN,
		Status:  pollRes.Checkpoint.Status,
		Done:    true,
		Message: pollRes.Checkpoint.Message,
		Review:  &reviewRes,
	}
	meta.CompletedResult = &final
	if err := savePRReviewBatchMeta(stateDir, meta); err != nil {
		return PRReviewBatchPollResult{}, &Error{Code: ErrInternal, Message: fmt.Sprintf("save completed batch review result: %v", err)}
	}
	return final, nil
}

// ResumePending reloads all pending Bedrock Batch checkpoints from StateDir
// via Worker.ResumePending (surviving process restarts), settles budget
// reservations, cleans up S3 objects, and finalizes any completed reviews.
func (m *PRReviewModule) ResumePending(ctx context.Context) ([]PRReviewBatchPollResult, error) {
	if m.Deps.BatchConfig == nil {
		return nil, nil
	}
	stateDir := strings.TrimSpace(m.Deps.BatchConfig.StateDir)
	if stateDir == "" {
		return nil, nil
	}
	store, err := batchbedrock.NewCheckpointStore(stateDir)
	if err != nil {
		return nil, err
	}
	pending, err := store.ListPending()
	if err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return nil, nil
	}

	// If a shared ledger is configured on BatchConfig, or all pending jobs share
	// a single ledger file, invoke Worker.ResumePending directly.
	sharedLedger := m.Deps.BatchConfig.Ledger
	var commonLedgerPath string
	var commonCeiling int64
	singleLedger := sharedLedger != nil
	metas := make(map[string]prReviewBatchMeta, len(pending))
	if !singleLedger {
		singleLedger = true
		for _, cp := range pending {
			meta, mErr := loadPRReviewBatchMeta(stateDir, cp.JobARN)
			if mErr != nil {
				singleLedger = false
				continue
			}
			metas[cp.JobARN] = meta
			if commonLedgerPath == "" {
				commonLedgerPath = meta.LedgerPath
				commonCeiling = meta.BudgetCeilingNanoUSD
			} else if meta.LedgerPath != commonLedgerPath {
				singleLedger = false
			}
		}
		if commonLedgerPath == "" {
			singleLedger = false
		}
	}

	if singleLedger {
		workerCfg := *m.Deps.BatchConfig
		if sharedLedger == nil {
			var openErr error
			sharedLedger, openErr = budget.Open(ctx, commonLedgerPath, commonCeiling)
			if openErr != nil {
				return nil, openErr
			}
		}
		workerCfg.Ledger = sharedLedger
		worker, err := batchbedrock.NewWorker(workerCfg)
		if err != nil {
			return nil, err
		}
		pollResults, err := worker.ResumePending(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]PRReviewBatchPollResult, 0, len(pollResults))
		for _, pr := range pollResults {
			if !pr.Done {
				out = append(out, PRReviewBatchPollResult{
					OK:      true,
					JobARN:  pr.Checkpoint.JobARN,
					Status:  pr.Checkpoint.Status,
					Done:    false,
					Message: pr.Checkpoint.Message,
				})
				continue
			}
			meta, ok := metas[pr.Checkpoint.JobARN]
			if !ok {
				var mErr error
				meta, mErr = loadPRReviewBatchMeta(stateDir, pr.Checkpoint.JobARN)
				if mErr != nil {
					return out, mErr
				}
			}
			final, rpcErr := m.finalizeBatchPoll(ctx, stateDir, meta, sharedLedger, pr)
			if rpcErr != nil {
				return out, rpcErr
			}
			out = append(out, final)
		}
		return out, nil
	}

	// Multiple distinct per-job ledgers: poll each pending checkpoint with its
	// own durable ledger so spend ceilings remain isolated per PR.
	out := make([]PRReviewBatchPollResult, 0, len(pending))
	for _, cp := range pending {
		res, rpcErr := m.pollBatchJob(ctx, cp.JobARN)
		if rpcErr != nil {
			return out, rpcErr
		}
		out = append(out, res)
	}
	return out, nil
}
