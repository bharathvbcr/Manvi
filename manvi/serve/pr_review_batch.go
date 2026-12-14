package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	batchbedrock "github.com/bharathvbcr/Manvi/manvi/batch/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// PRReviewBatchPersona defines one independent read-only reviewer persona for
// asynchronous AWS Bedrock Batch execution.
type PRReviewBatchPersona struct {
	ID            string `json:"id"`
	Persona       string `json:"persona"`
	SystemPrompt  string `json:"system_prompt,omitempty"`
	Model         string `json:"model,omitempty"`
	InferenceTier string `json:"inference_tier,omitempty" contract:"optional,enum=batch"`
	MaxTokens     int    `json:"max_tokens,omitempty"`
}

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
	Personas        []PRReviewBatchPersona `json:"personas,omitempty"`
	BudgetEnvelope  PRReviewBudgetEnvelope `json:"budget_envelope"`
	Rubric          *dc.ReviewRubric       `json:"rubric,omitempty"`
	AutoFix         *PRReviewAutoFixConfig `json:"auto_fix,omitempty"`
}

// PRReviewBatchJobStatus summarizes one submitted AWS Bedrock Batch job.
type PRReviewBatchJobStatus struct {
	JobARN         string   `json:"job_arn"`
	JobName        string   `json:"job_name"`
	Model          string   `json:"model"`
	Status         string   `json:"status"`
	Message        string   `json:"message,omitempty"`
	PersonaIDs     []string `json:"persona_ids"`
	Done           bool     `json:"done"`
	SettledNanoUSD int64    `json:"settled_nano_usd,omitempty"`
	CleanedUp      bool     `json:"cleaned_up,omitempty"`
}

// PRReviewBatchSubmitResult is returned by work.review.pr.batch.submit.
type PRReviewBatchSubmitResult struct {
	OK            bool                     `json:"ok"`
	BatchReviewID string                   `json:"batch_review_id"`
	Jobs          []PRReviewBatchJobStatus `json:"jobs"`
	LedgerPath    string                   `json:"ledger_path"`
	StateDir      string                   `json:"state_dir"`
}

// PRReviewBatchPollParams are the wire parameters for work.review.pr.batch.poll.
type PRReviewBatchPollParams struct {
	BatchReviewID string `json:"batch_review_id"`
}

// PRReviewBatchPollResult is returned by work.review.pr.batch.poll.
type PRReviewBatchPollResult struct {
	OK            bool                     `json:"ok"`
	BatchReviewID string                   `json:"batch_review_id"`
	Done          bool                     `json:"done"`
	Jobs          []PRReviewBatchJobStatus `json:"jobs"`
	Result        *PRReviewResult          `json:"result,omitempty"`
}

// PRReviewBatchResumeParams are the wire parameters for work.review.pr.batch.resume.
type PRReviewBatchResumeParams struct {
	BatchReviewID string `json:"batch_review_id,omitempty"`
}

// PRReviewBatchResumeResult is returned by work.review.pr.batch.resume.
type PRReviewBatchResumeResult struct {
	OK      bool                     `json:"ok"`
	Resumed int                      `json:"resumed"`
	Pending int                      `json:"pending"`
	Jobs    []PRReviewBatchJobStatus `json:"jobs,omitempty"`
}

type batchReviewManifestJob struct {
	JobARN     string   `json:"job_arn"`
	JobName    string   `json:"job_name"`
	Model      string   `json:"model"`
	PersonaIDs []string `json:"persona_ids"`
}

type batchReviewPersonaOutput struct {
	RecordID     string `json:"record_id"`
	Text         string `json:"text,omitempty"`
	Error        string `json:"error,omitempty"`
	InputTokens  int    `json:"input_tokens,omitempty"`
	OutputTokens int    `json:"output_tokens,omitempty"`
}

type batchReviewManifest struct {
	BatchReviewID      string                              `json:"batch_review_id"`
	CreatedAt          time.Time                           `json:"created_at"`
	CheckoutRoot       string                              `json:"checkout_root"`
	JobStateDir        string                              `json:"job_state_dir"`
	LedgerPath         string                              `json:"ledger_path"`
	Params             PRReviewParams                      `json:"params"`
	TaskID             string                              `json:"task_id"`
	Rubric             dc.ReviewRubric                     `json:"rubric"`
	IncrementalFromSHA string                              `json:"incremental_from_sha,omitempty"`
	FilesReviewed      []string                            `json:"files_reviewed,omitempty"`
	FilesSkipped       []string                            `json:"files_skipped,omitempty"`
	IsolationVerified  bool                                `json:"isolation_verified"`
	Jobs               []batchReviewManifestJob            `json:"jobs"`
	PersonaOutputs     map[string]batchReviewPersonaOutput `json:"persona_outputs,omitempty"`
	FinalResult        *PRReviewResult                     `json:"final_result,omitempty"`
}

func (p PRReviewBatchSubmitParams) toPRReviewParams(personas []PRReviewPersona) PRReviewParams {
	return PRReviewParams{
		CheckoutPath:    p.CheckoutPath,
		BaseSHA:         p.BaseSHA,
		HeadSHA:         p.HeadSHA,
		LastReviewedSHA: p.LastReviewedSHA,
		Repository:      p.Repository,
		PullNumber:      p.PullNumber,
		TaskID:          p.TaskID,
		DevMapSlices:    p.DevMapSlices,
		Personas:        personas,
		BudgetEnvelope:  p.BudgetEnvelope,
		Rubric:          p.Rubric,
		AutoFix:         p.AutoFix,
	}
}

func (m *PRReviewModule) validateBatchConfig() *Error {
	if strings.TrimSpace(m.Deps.Batch.Bucket) == "" {
		return &Error{Code: ErrDependency, Message: "bedrock batch S3 bucket is not configured (set MANVI_BEDROCK_BATCH_BUCKET)"}
	}
	if strings.TrimSpace(m.Deps.Batch.RoleARN) == "" {
		return &Error{Code: ErrDependency, Message: "bedrock batch IAM role ARN is not configured (set MANVI_BEDROCK_BATCH_ROLE_ARN)"}
	}
	if strings.TrimSpace(m.Deps.Batch.StateDir) == "" {
		return &Error{Code: ErrDependency, Message: "bedrock batch state directory is not configured (set MANVI_BEDROCK_BATCH_STATE_DIR)"}
	}
	return nil
}

func (m *PRReviewModule) batchStateDir() (string, *Error) {
	dir := strings.TrimSpace(m.Deps.Batch.StateDir)
	if dir == "" {
		return "", &Error{Code: ErrDependency, Message: "bedrock batch state directory is not configured (set MANVI_BEDROCK_BATCH_STATE_DIR)"}
	}
	return filepath.Clean(dir), nil
}

func newBatchReviewID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "prb-" + hex.EncodeToString(raw[:]), nil
}

func isValidBatchReviewID(id string) bool {
	if !strings.HasPrefix(id, "prb-") || len(id) != 28 {
		return false
	}
	for i := 4; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func manifestDirFor(stateDir string) string {
	return filepath.Join(stateDir, "manifests")
}

func manifestPathFor(stateDir, batchReviewID string) string {
	return filepath.Join(manifestDirFor(stateDir), batchReviewID+".json")
}

func saveBatchManifest(stateDir string, mf *batchReviewManifest) error {
	dir := manifestDirFor(stateDir)
	// #nosec G703 -- stateDir is operator-configured and batchReviewID is validated hex.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create batch manifest dir: %w", err)
	}
	raw, err := json.MarshalIndent(mf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal batch manifest: %w", err)
	}
	target := manifestPathFor(stateDir, mf.BatchReviewID)
	f, err := os.CreateTemp(dir, ".manifest-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp batch manifest: %w", err)
	}
	tmpName := f.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("write batch manifest: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync batch manifest: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close batch manifest: %w", err)
	}
	// #nosec G703 -- target is derived from validated batchReviewID inside stateDir.
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("rename batch manifest: %w", err)
	}
	return syncdir.Dir(dir)
}

func loadBatchManifest(stateDir, batchReviewID string) (*batchReviewManifest, error) {
	if !isValidBatchReviewID(batchReviewID) {
		return nil, fmt.Errorf("invalid batch_review_id %q", batchReviewID)
	}
	// #nosec G304 G703 -- batchReviewID is strictly validated hex inside operator stateDir.
	raw, err := os.ReadFile(manifestPathFor(stateDir, batchReviewID))
	if err != nil {
		return nil, err
	}
	var mf batchReviewManifest
	if err := json.Unmarshal(raw, &mf); err != nil {
		return nil, fmt.Errorf("decode batch manifest: %w", err)
	}
	return &mf, nil
}

func listBatchManifests(stateDir string) ([]*batchReviewManifest, error) {
	dir := manifestDirFor(stateDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read batch manifest dir: %w", err)
	}
	var out []*batchReviewManifest
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "prb-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		mf, err := loadBatchManifest(stateDir, id)
		if err != nil {
			return nil, err
		}
		out = append(out, mf)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].BatchReviewID < out[j].BatchReviewID
	})
	return out, nil
}

func (m *PRReviewModule) newBatchWorker(jobStateDir string, ledger *budget.Ledger) (*batchbedrock.Worker, error) {
	cfg := m.Deps.Batch
	cfg.StateDir = jobStateDir
	cfg.Ledger = ledger
	if strings.TrimSpace(cfg.InputPrefix) == "" {
		cfg.InputPrefix = "pr-review/in"
	}
	if strings.TrimSpace(cfg.OutputPrefix) == "" {
		cfg.OutputPrefix = "pr-review/out"
	}
	return batchbedrock.NewWorker(cfg)
}

func batchJobStatusFromCheckpoint(cp batchbedrock.Checkpoint, personaIDs []string) PRReviewBatchJobStatus {
	return PRReviewBatchJobStatus{
		JobARN:         cp.JobARN,
		JobName:        cp.JobName,
		Model:          cp.Model,
		Status:         cp.Status,
		Message:        cp.Message,
		PersonaIDs:     personaIDs,
		Done:           batchbedrock.IsTerminalStatus(cp.Status) && !cp.NeedsResume(),
		SettledNanoUSD: cp.SettledNanoUSD,
		CleanedUp:      cp.CleanedUp,
	}
}

func extractBatchText(resp *llm.Response) string {
	if resp == nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range resp.Message.Content {
		if tb, ok := blk.(llm.TextBlock); ok {
			b.WriteString(tb.Text)
		}
	}
	return b.String()
}

func recordBatchPollOutputs(mf *batchReviewManifest, results []batchbedrock.BatchResult) {
	if len(results) == 0 {
		return
	}
	if mf.PersonaOutputs == nil {
		mf.PersonaOutputs = make(map[string]batchReviewPersonaOutput, len(results))
	}
	for _, r := range results {
		out := batchReviewPersonaOutput{
			RecordID: r.RecordID,
			Error:    r.Error,
		}
		if r.Response != nil {
			out.Text = extractBatchText(r.Response)
			out.InputTokens = r.Response.Usage.InputTokens
			out.OutputTokens = r.Response.Usage.OutputTokens
		}
		mf.PersonaOutputs[r.RecordID] = out
	}
}

func (m *PRReviewModule) handleReviewPRBatchSubmit(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchSubmitParams
	if err := decodeParams(raw, OpWorkReviewPRBatchSubmit, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}

	if cfgErr := m.validateBatchConfig(); cfgErr != nil {
		return nil, cfgErr
	}
	stateDir, dirErr := m.batchStateDir()
	if dirErr != nil {
		return nil, dirErr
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
		return nil, badRequest("budget_envelope.max_spend_nano_usd must be positive; unbudgeted reviews are refused")
	}

	var personas []PRReviewPersona
	if len(params.Personas) == 0 {
		personas = defaultPRReviewPersonas()
		for i := range personas {
			personas[i].InferenceTier = llm.ServiceTierBatch
		}
	} else {
		personas = make([]PRReviewPersona, len(params.Personas))
		for i, bp := range params.Personas {
			personas[i] = PRReviewPersona{
				ID:            bp.ID,
				Persona:       bp.Persona,
				SystemPrompt:  bp.SystemPrompt,
				Model:         bp.Model,
				InferenceTier: bp.InferenceTier,
				MaxTokens:     bp.MaxTokens,
			}
		}
	}

	if len(personas) < dc.MinIndependentReviewers {
		return nil, badRequest("at least %d independent personas are required (got %d)", dc.MinIndependentReviewers, len(personas))
	}
	if len(personas) > maxPRReviewPersonas {
		return nil, badRequest("too many personas (%d > %d)", len(personas), maxPRReviewPersonas)
	}

	seenIDs := make(map[string]bool, len(personas))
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
		if strings.TrimSpace(p.Model) == "" {
			p.Model = bedrock.DefaultModel
		}
		tier := strings.ToLower(strings.TrimSpace(p.InferenceTier))
		if tier == "" {
			tier = llm.ServiceTierBatch
		}
		if tier != llm.ServiceTierBatch {
			return nil, badRequest("persona %q inference_tier %q must be %q", p.ID, p.InferenceTier, llm.ServiceTierBatch)
		}
		p.InferenceTier = tier
		if p.MaxTokens <= 0 {
			p.MaxTokens = defaultPRReviewMaxTokens
		}
		if strings.TrimSpace(p.SystemPrompt) == "" {
			p.SystemPrompt = fmt.Sprintf("You are an independent read-only reviewer (%s). Return ONLY JSON {\"summary\":\"...\",\"findings\":[{\"id\":\"...\",\"severity\":\"blocker|major|nit\",\"path\":\"...\",\"line\":1,\"summary\":\"...\"}]}.", p.Persona)
		}
	}

	prParams := params.toPRReviewParams(personas)

	diffScope, err := buildPRDiffScope(ctx, root, prParams.BaseSHA, prParams.HeadSHA, prParams.LastReviewedSHA, prParams.DevMapSlices)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("compute review diff scope: %v", err)}
	}
	rubric := resolvePRRubric(prParams.Rubric)
	taskID := strings.TrimSpace(prParams.TaskID)
	if taskID == "" {
		if prParams.PullNumber > 0 {
			taskID = fmt.Sprintf("pr-%d", prParams.PullNumber)
		} else {
			taskID = "pr-review"
		}
	}

	// Build isolated persona prompts and group by distinct Bedrock model in deterministic order.
	type modelGroup struct {
		model      string
		items      []batchbedrock.BatchItem
		personaIDs []string
	}
	groupIndex := make(map[string]int)
	var groups []modelGroup
	isolationVerified := true
	for _, persona := range personas {
		userPrompt := buildIsolatedPersonaPrompt(persona, rubric, prParams, diffScope)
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
		idx, ok := groupIndex[persona.Model]
		if !ok {
			idx = len(groups)
			groupIndex[persona.Model] = idx
			groups = append(groups, modelGroup{model: persona.Model})
		}
		groups[idx].items = append(groups[idx].items, batchbedrock.BatchItem{
			RecordID: persona.ID,
			Request:  req,
		})
		groups[idx].personaIDs = append(groups[idx].personaIDs, persona.ID)
	}

	batchReviewID, err := newBatchReviewID()
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("generate batch_review_id: %v", err)}
	}

	// Open a durable budget.Ledger (never an ephemeral os.MkdirTemp directory)
	// so reservations survive across polls and manvi serve restarts.
	ledgerPath := strings.TrimSpace(prParams.BudgetEnvelope.LedgerPath)
	if ledgerPath == "" {
		ledgerPath = filepath.Join(stateDir, "ledgers", batchReviewID+".ledger.json")
	}
	// #nosec G703 -- operator-configured stateDir or explicit ledger path.
	if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o700); err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("create budget ledger dir: %v", err)}
	}
	ledger, err := budget.Open(ctx, ledgerPath, prParams.BudgetEnvelope.MaxSpendNanoUSD)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("open durable budget ledger: %v", err)}
	}

	jobStateDir := filepath.Join(stateDir, "jobs", batchReviewID)
	worker, err := m.newBatchWorker(jobStateDir, ledger)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}

	manifestJobs := make([]batchReviewManifestJob, 0, len(groups))
	jobStatuses := make([]PRReviewBatchJobStatus, 0, len(groups))
	for i, grp := range groups {
		jobName := fmt.Sprintf("%s-m%d", batchReviewID, i+1)
		cp, subErr := worker.Submit(ctx, jobName, grp.model, grp.items)
		if subErr != nil {
			if errors.Is(subErr, budget.ErrExhausted) {
				return nil, &Error{
					Code:    ErrBudgetExceeded,
					Message: fmt.Sprintf("batch budget ceiling (%d nano-USD) exhausted while submitting model %q: %v", prParams.BudgetEnvelope.MaxSpendNanoUSD, grp.model, subErr),
				}
			}
			return nil, &Error{Code: ErrDependency, Message: fmt.Sprintf("submit bedrock batch job for model %q: %v", grp.model, subErr)}
		}
		manifestJobs = append(manifestJobs, batchReviewManifestJob{
			JobARN:     cp.JobARN,
			JobName:    cp.JobName,
			Model:      cp.Model,
			PersonaIDs: grp.personaIDs,
		})
		jobStatuses = append(jobStatuses, batchJobStatusFromCheckpoint(cp, grp.personaIDs))
	}

	nowFn := m.Deps.Batch.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	mf := &batchReviewManifest{
		BatchReviewID:      batchReviewID,
		CreatedAt:          nowFn().UTC(),
		CheckoutRoot:       root,
		JobStateDir:        jobStateDir,
		LedgerPath:         ledgerPath,
		Params:             prParams,
		TaskID:             taskID,
		Rubric:             rubric,
		IncrementalFromSHA: diffScope.IncrementalFromSHA,
		FilesReviewed:      diffScope.FilesReviewed,
		FilesSkipped:       diffScope.FilesSkipped,
		IsolationVerified:  isolationVerified,
		Jobs:               manifestJobs,
	}
	if err := saveBatchManifest(stateDir, mf); err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("persist batch review manifest: %v", err)}
	}

	return PRReviewBatchSubmitResult{
		OK:            true,
		BatchReviewID: batchReviewID,
		Jobs:          jobStatuses,
		LedgerPath:    ledgerPath,
		StateDir:      stateDir,
	}, nil
}

func (m *PRReviewModule) handleReviewPRBatchPoll(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchPollParams
	if err := decodeParams(raw, OpWorkReviewPRBatchPoll, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	stateDir, dirErr := m.batchStateDir()
	if dirErr != nil {
		return nil, dirErr
	}
	batchID := strings.TrimSpace(params.BatchReviewID)
	if !isValidBatchReviewID(batchID) {
		return nil, badRequest("invalid or missing batch_review_id")
	}

	mf, err := loadBatchManifest(stateDir, batchID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, badRequest("unknown batch_review_id %q", batchID)
		}
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("load batch review manifest: %v", err)}
	}

	ledger, err := budget.Open(ctx, mf.LedgerPath, mf.Params.BudgetEnvelope.MaxSpendNanoUSD)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("open durable budget ledger: %v", err)}
	}
	worker, err := m.newBatchWorker(mf.JobStateDir, ledger)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}

	jobStatuses := make([]PRReviewBatchJobStatus, 0, len(mf.Jobs))
	checkpoints := make(map[string]batchbedrock.Checkpoint, len(mf.Jobs))
	allDone := true
	manifestDirty := false

	for _, job := range mf.Jobs {
		cp, loadErr := worker.Store().Load(job.JobARN)
		if loadErr != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("load checkpoint for %s: %v", job.JobARN, loadErr)}
		}
		if cp.NeedsResume() {
			pollRes, pollErr := worker.PollOnce(ctx, job.JobARN)
			if pollErr != nil {
				return nil, &Error{Code: ErrDependency, Message: fmt.Sprintf("poll bedrock batch job %s: %v", job.JobARN, pollErr)}
			}
			cp = pollRes.Checkpoint
			if pollRes.Done && len(pollRes.Results) > 0 {
				recordBatchPollOutputs(mf, pollRes.Results)
				manifestDirty = true
			}
		}
		checkpoints[job.JobARN] = cp
		status := batchJobStatusFromCheckpoint(cp, job.PersonaIDs)
		jobStatuses = append(jobStatuses, status)
		if !status.Done {
			allDone = false
		}
	}

	if manifestDirty {
		if err := saveBatchManifest(stateDir, mf); err != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("update batch review manifest: %v", err)}
		}
	}

	if !allDone {
		return PRReviewBatchPollResult{
			OK:            true,
			BatchReviewID: batchID,
			Done:          false,
			Jobs:          jobStatuses,
		}, nil
	}

	if mf.FinalResult != nil {
		return PRReviewBatchPollResult{
			OK:            true,
			BatchReviewID: batchID,
			Done:          true,
			Jobs:          jobStatuses,
			Result:        mf.FinalResult,
		}, nil
	}

	// Map each persona ID to its job checkpoint so failed/stopped jobs report accurately.
	jobByPersona := make(map[string]batchbedrock.Checkpoint, len(mf.Params.Personas))
	for _, job := range mf.Jobs {
		cp := checkpoints[job.JobARN]
		for _, pid := range job.PersonaIDs {
			jobByPersona[pid] = cp
		}
	}

	outcomes := make([]prPersonaOutcome, len(mf.Params.Personas))
	for i, persona := range mf.Params.Personas {
		out, hasOut := mf.PersonaOutputs[persona.ID]
		cp := jobByPersona[persona.ID]
		if !hasOut || out.Error != "" {
			status := dc.ReviewerFailed
			if cp.Status == batchbedrock.StatusStopped {
				status = dc.ReviewerCancelled
			}
			errMsg := out.Error
			if errMsg == "" {
				if cp.Message != "" {
					errMsg = fmt.Sprintf("batch job %s: %s", cp.Status, cp.Message)
				} else {
					errMsg = fmt.Sprintf("batch job %s produced no output for persona %q", cp.Status, persona.ID)
				}
			}
			outcomes[i] = prPersonaOutcome{
				run: dc.ReviewerRun{
					ID:      persona.ID,
					Persona: persona.Persona,
					Model:   persona.Model,
					Status:  status,
					Error:   truncateReviewText(errMsg, 512),
				},
			}
			continue
		}
		parsedSummary, parsedFindings := parsePersonaResponse(persona.Persona, out.Text)
		outcomes[i] = prPersonaOutcome{
			run: dc.ReviewerRun{
				ID:      persona.ID,
				Persona: persona.Persona,
				Model:   persona.Model,
				Status:  dc.ReviewerCompleted,
			},
			findings:     parsedFindings,
			summary:      parsedSummary,
			inputTokens:  out.InputTokens,
			outputTokens: out.OutputTokens,
		}
	}

	var baseProvider llm.Provider
	if m.Deps.NewBedrock != nil {
		baseProvider = m.Deps.NewBedrock()
	} else {
		baseProvider = bedrock.New(bedrock.Config{}, nil)
	}
	meteredProvider := &budget.Provider{
		Inner:  baseProvider,
		Ledger: ledger,
		TaskID: mf.TaskID,
	}

	diffScope := prDiffScope{
		IncrementalFromSHA: mf.IncrementalFromSHA,
		FilesReviewed:      mf.FilesReviewed,
		FilesSkipped:       mf.FilesSkipped,
	}

	finalRes, assembleErr := m.assemblePRReviewResult(
		ctx,
		mf.CheckoutRoot,
		mf.Params,
		mf.TaskID,
		mf.Rubric,
		diffScope,
		mf.Params.Personas,
		outcomes,
		mf.IsolationVerified,
		ledger,
		meteredProvider,
		llm.ServiceTierBatch,
	)
	if assembleErr != nil {
		return nil, assembleErr
	}

	mf.FinalResult = &finalRes
	if err := saveBatchManifest(stateDir, mf); err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("persist completed batch review manifest: %v", err)}
	}

	return PRReviewBatchPollResult{
		OK:            true,
		BatchReviewID: batchID,
		Done:          true,
		Jobs:          jobStatuses,
		Result:        &finalRes,
	}, nil
}

func (m *PRReviewModule) handleReviewPRBatchResume(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchResumeParams
	if len(raw) > 0 && string(raw) != "null" {
		if err := decodeParams(raw, OpWorkReviewPRBatchResume, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
	}
	stateDir, dirErr := m.batchStateDir()
	if dirErr != nil {
		return nil, dirErr
	}

	var manifests []*batchReviewManifest
	if id := strings.TrimSpace(params.BatchReviewID); id != "" {
		if !isValidBatchReviewID(id) {
			return nil, badRequest("invalid batch_review_id %q", id)
		}
		mf, err := loadBatchManifest(stateDir, id)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, badRequest("unknown batch_review_id %q", id)
			}
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("load batch review manifest: %v", err)}
		}
		manifests = []*batchReviewManifest{mf}
	} else {
		var err error
		manifests, err = listBatchManifests(stateDir)
		if err != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("list batch review manifests: %v", err)}
		}
	}

	var (
		resumed int
		pending int
		jobs    []PRReviewBatchJobStatus
	)
	for _, mf := range manifests {
		ledger, err := budget.Open(ctx, mf.LedgerPath, mf.Params.BudgetEnvelope.MaxSpendNanoUSD)
		if err != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("open durable budget ledger for %s: %v", mf.BatchReviewID, err)}
		}
		worker, err := m.newBatchWorker(mf.JobStateDir, ledger)
		if err != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker for %s: %v", mf.BatchReviewID, err)}
		}

		pollResults, err := worker.ResumePending(ctx)
		if err != nil {
			return nil, &Error{Code: ErrDependency, Message: fmt.Sprintf("resume pending bedrock batch jobs for %s: %v", mf.BatchReviewID, err)}
		}
		if len(pollResults) == 0 {
			continue
		}

		personaByARN := make(map[string][]string, len(mf.Jobs))
		for _, j := range mf.Jobs {
			personaByARN[j.JobARN] = j.PersonaIDs
		}

		dirty := false
		for _, pr := range pollResults {
			resumed++
			if pr.Done && len(pr.Results) > 0 {
				recordBatchPollOutputs(mf, pr.Results)
				dirty = true
			}
			st := batchJobStatusFromCheckpoint(pr.Checkpoint, personaByARN[pr.Checkpoint.JobARN])
			if !st.Done {
				pending++
			}
			jobs = append(jobs, st)
		}
		if dirty {
			if err := saveBatchManifest(stateDir, mf); err != nil {
				return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("save batch manifest %s after resume: %v", mf.BatchReviewID, err)}
			}
		}
	}

	return PRReviewBatchResumeResult{
		OK:      true,
		Resumed: resumed,
		Pending: pending,
		Jobs:    jobs,
	}, nil
}

// ActiveCount returns the number of pending Bedrock Batch checkpoints tracked
// under StateDir (jobs that still need polling, budget settlement, or S3
// cleanup). It is safe to call on a nil receiver or when StateDir is unset or
// does not yet exist on disk.
func (m *PRReviewModule) ActiveCount() int {
	if m == nil {
		return 0
	}
	stateDir := strings.TrimSpace(m.Deps.Batch.StateDir)
	if stateDir == "" {
		return 0
	}
	total := 0
	jobsRoot := filepath.Join(stateDir, "jobs")
	if entries, err := os.ReadDir(jobsRoot); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			store, err := batchbedrock.NewCheckpointStore(filepath.Join(jobsRoot, entry.Name()))
			if err != nil {
				continue
			}
			if pending, err := store.ListPending(); err == nil {
				total += len(pending)
			}
		}
	}
	return total
}
