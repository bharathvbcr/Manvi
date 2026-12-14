package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	batchbedrock "github.com/bharathvbcr/Manvi/manvi/batch/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// PRBatchRecordKey is the parsed composite identifier for one persona prompt
// inside a coalesced multi-PR Bedrock Batch JSONL file:
//
//	{owner}/{repo}#{pull_number}:{head_sha}:{persona_id}
type PRBatchRecordKey struct {
	Owner      string
	Repo       string
	Repository string
	PullNumber int
	HeadSHA    string
	PersonaID  string
}

// PRKey returns the per-PR portion `{owner}/{repo}#{pull_number}:{head_sha}`.
func (k PRBatchRecordKey) PRKey() string {
	return fmt.Sprintf("%s#%d:%s", k.Repository, k.PullNumber, k.HeadSHA)
}

// FormatPRBatchRecordID builds the deterministic composite RecordID
// `{owner}/{repo}#{pull_number}:{head_sha}:{persona_id}` used for
// batch/bedrock.EncodeJSONL multiplexing.
func FormatPRBatchRecordID(repository string, pullNumber int, headSHA, personaID string) (string, error) {
	repository = strings.TrimSpace(repository)
	owner, repo, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(repository, "#:") {
		return "", fmt.Errorf("invalid repository %q (expected owner/repo)", repository)
	}
	if pullNumber <= 0 {
		return "", fmt.Errorf("pull_number must be positive (got %d)", pullNumber)
	}
	if !isPRReviewSHA40(headSHA) {
		return "", fmt.Errorf("head_sha %q must be a 40-hex commit SHA", headSHA)
	}
	personaID = strings.TrimSpace(personaID)
	if personaID == "" {
		return "", errors.New("persona_id is required")
	}
	return fmt.Sprintf("%s/%s#%d:%s:%s", owner, repo, pullNumber, headSHA, personaID), nil
}

// ParsePRBatchRecordID parses a composite RecordID produced by FormatPRBatchRecordID.
func ParsePRBatchRecordID(recordID string) (PRBatchRecordKey, error) {
	repoPart, rest, ok := strings.Cut(strings.TrimSpace(recordID), "#")
	if !ok || repoPart == "" || rest == "" {
		return PRBatchRecordKey{}, fmt.Errorf("malformed batch record_id %q: missing '#' delimiter", recordID)
	}
	owner, repo, ok := strings.Cut(repoPart, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return PRBatchRecordKey{}, fmt.Errorf("malformed batch record_id %q: invalid owner/repo %q", recordID, repoPart)
	}
	parts := strings.SplitN(rest, ":", 3)
	if len(parts) != 3 {
		return PRBatchRecordKey{}, fmt.Errorf("malformed batch record_id %q: expected pull_number:head_sha:persona_id", recordID)
	}
	prNum, err := strconv.Atoi(parts[0])
	if err != nil || prNum <= 0 {
		return PRBatchRecordKey{}, fmt.Errorf("malformed batch record_id %q: invalid pull_number %q", recordID, parts[0])
	}
	headSHA := parts[1]
	if !isPRReviewSHA40(headSHA) {
		return PRBatchRecordKey{}, fmt.Errorf("malformed batch record_id %q: invalid head_sha %q", recordID, headSHA)
	}
	personaID := strings.TrimSpace(parts[2])
	if personaID == "" {
		return PRBatchRecordKey{}, fmt.Errorf("malformed batch record_id %q: empty persona_id", recordID)
	}
	return PRBatchRecordKey{
		Owner:      owner,
		Repo:       repo,
		Repository: owner + "/" + repo,
		PullNumber: prNum,
		HeadSHA:    headSHA,
		PersonaID:  personaID,
	}, nil
}

// PRReviewBatchConfig overrides batch/bedrock.Worker S3, IAM, and checkpoint
// state settings for a work.review.pr.batch.* call.
type PRReviewBatchConfig struct {
	Region          string `json:"region,omitempty"`
	BedrockEndpoint string `json:"bedrock_endpoint,omitempty"`
	S3Endpoint      string `json:"s3_endpoint,omitempty"`
	Bucket          string `json:"bucket,omitempty"`
	InputPrefix     string `json:"input_prefix,omitempty"`
	OutputPrefix    string `json:"output_prefix,omitempty"`
	RoleARN         string `json:"role_arn,omitempty"`
	StateDir        string `json:"state_dir,omitempty"`
}

// PRReviewBatchSubmitParams are the wire parameters for work.review.pr.batch.submit.
type PRReviewBatchSubmitParams struct {
	JobName string              `json:"job_name,omitempty"`
	Model   string              `json:"model,omitempty"`
	Batch   PRReviewBatchConfig `json:"batch,omitempty"`
	Items   []PRReviewParams    `json:"items"`
}

// PRBatchItemOutcome is the demultiplexed per-PR result from a coalesced
// Bedrock Batch job (or per-PR rejection when budget reservation fails).
type PRBatchItemOutcome struct {
	Repository string          `json:"repository"`
	PullNumber int             `json:"pull_number"`
	HeadSHA    string          `json:"head_sha"`
	OK         bool            `json:"ok"`
	Error      string          `json:"error,omitempty"`
	Result     *PRReviewResult `json:"result,omitempty"`
}

// PRReviewBatchSubmitResult is the structured answer from work.review.pr.batch.submit.
type PRReviewBatchSubmitResult struct {
	JobARN      string               `json:"job_arn"`
	JobName     string               `json:"job_name"`
	Model       string               `json:"model"`
	Status      string               `json:"status"`
	RecordCount int                  `json:"record_count"`
	PRCount     int                  `json:"pr_count"`
	AcceptedPRs []string             `json:"accepted_prs"`
	RejectedPRs []PRBatchItemOutcome `json:"rejected_prs,omitempty"`
}

// PRReviewBatchPollParams are the wire parameters for work.review.pr.batch.poll.
type PRReviewBatchPollParams struct {
	JobARN string              `json:"job_arn"`
	Batch  PRReviewBatchConfig `json:"batch,omitempty"`
}

// PRReviewBatchResumeParams are the wire parameters for work.review.pr.batch.resume.
type PRReviewBatchResumeParams struct {
	Batch PRReviewBatchConfig `json:"batch,omitempty"`
}

// PRReviewBatchPollResult is the structured answer from work.review.pr.batch.poll.
type PRReviewBatchPollResult struct {
	JobARN    string               `json:"job_arn"`
	JobName   string               `json:"job_name"`
	Model     string               `json:"model"`
	Status    string               `json:"status"`
	Message   string               `json:"message,omitempty"`
	Done      bool                 `json:"done"`
	PRResults []PRBatchItemOutcome `json:"pr_results,omitempty"`
}

// PRReviewBatchResumeResult is the structured answer from work.review.pr.batch.resume.
type PRReviewBatchResumeResult struct {
	Jobs []PRReviewBatchPollResult `json:"jobs"`
}

// prBatchManifest persists per-PR metadata and budget reservations alongside
// batch/bedrock.CheckpointStore so restarts can demultiplex and settle every
// PR in a coalesced Bedrock Batch job without losing or double-charging runs.
type prBatchManifest struct {
	JobARN    string              `json:"job_arn"`
	JobName   string              `json:"job_name"`
	Model     string              `json:"model"`
	CreatedAt time.Time           `json:"created_at"`
	UpdatedAt time.Time           `json:"updated_at"`
	PRs       []prBatchManifestPR `json:"prs"`
}

type prBatchManifestPR struct {
	PRKey              string            `json:"pr_key"`
	Repository         string            `json:"repository"`
	PullNumber         int               `json:"pull_number"`
	BaseSHA            string            `json:"base_sha"`
	HeadSHA            string            `json:"head_sha"`
	TaskID             string            `json:"task_id"`
	Rubric             dc.ReviewRubric   `json:"rubric"`
	IncrementalFromSHA string            `json:"incremental_from_sha,omitempty"`
	FilesReviewed      []string          `json:"files_reviewed,omitempty"`
	FilesSkipped       []string          `json:"files_skipped,omitempty"`
	Personas           []PRReviewPersona `json:"personas"`
	IsolationVerified  bool              `json:"isolation_verified"`
	LedgerPath         string            `json:"ledger_path"`
	MaxSpendNanoUSD    int64             `json:"max_spend_nano_usd"`
	BudgetAttemptID    uint64            `json:"budget_attempt_id"`
	ReservedNanoUSD    int64             `json:"reserved_nano_usd"`
	SettledNanoUSD     int64             `json:"settled_nano_usd,omitempty"`
	BudgetResolved     bool              `json:"budget_resolved,omitempty"`
}

type prBatchManifestStore struct {
	dir string
}

func newPRBatchManifestStore(stateDir string) (*prBatchManifestStore, error) {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return nil, errors.New("batch state_dir is required")
	}
	// #nosec G703 -- operator-configured state directory.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create batch manifest dir: %w", err)
	}
	return &prBatchManifestStore{dir: dir}, nil
}

func (s *prBatchManifestStore) pathFor(jobARN string) string {
	sum := sha256.Sum256([]byte(jobARN))
	return filepath.Join(s.dir, "pr-manifest-"+hex.EncodeToString(sum[:12])+".json")
}

func (s *prBatchManifestStore) Save(manifest prBatchManifest) error {
	if strings.TrimSpace(manifest.JobARN) == "" {
		return errors.New("batch manifest missing job_arn")
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal batch manifest: %w", err)
	}
	target := s.pathFor(manifest.JobARN)
	f, err := os.CreateTemp(s.dir, ".pr-manifest-*.tmp")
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
	// #nosec G703 -- target is derived from fixed-length hex hash inside s.dir.
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("rename batch manifest: %w", err)
	}
	return syncdir.Dir(s.dir)
}

func (s *prBatchManifestStore) Load(jobARN string) (prBatchManifest, error) {
	if strings.TrimSpace(jobARN) == "" {
		return prBatchManifest{}, errors.New("job_arn is required")
	}
	// #nosec G304 G703 -- pathFor hashes jobARN into s.dir.
	raw, err := os.ReadFile(s.pathFor(jobARN))
	if err != nil {
		return prBatchManifest{}, err
	}
	var manifest prBatchManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return prBatchManifest{}, fmt.Errorf("decode batch manifest: %w", err)
	}
	return manifest, nil
}

func (m *PRReviewModule) resolveBatchWorkerConfig(override PRReviewBatchConfig) batchbedrock.Config {
	cfg := m.Deps.BatchConfig
	if v := strings.TrimSpace(override.Region); v != "" {
		cfg.Region = v
	}
	if v := strings.TrimSpace(override.BedrockEndpoint); v != "" {
		cfg.BedrockEndpoint = v
	}
	if v := strings.TrimSpace(override.S3Endpoint); v != "" {
		cfg.S3Endpoint = v
	}
	if v := strings.TrimSpace(override.Bucket); v != "" {
		cfg.Bucket = v
	}
	if v := strings.TrimSpace(override.InputPrefix); v != "" {
		cfg.InputPrefix = v
	}
	if v := strings.TrimSpace(override.OutputPrefix); v != "" {
		cfg.OutputPrefix = v
	}
	if v := strings.TrimSpace(override.RoleARN); v != "" {
		cfg.RoleARN = v
	}
	if v := strings.TrimSpace(override.StateDir); v != "" {
		cfg.StateDir = v
	}
	// Per-PR ledgers are reserved and settled independently per PR manifest entry
	// so multi-PR coalesced batches never leak spend across repositories.
	cfg.Ledger = nil
	return cfg
}

func (m *PRReviewModule) newBatchWorker(cfg batchbedrock.Config) (*batchbedrock.Worker, error) {
	if m.Deps.NewBatchWorker != nil {
		return m.Deps.NewBatchWorker(cfg)
	}
	return batchbedrock.NewWorker(cfg)
}

func (m *PRReviewModule) handleReviewPRBatchSubmit(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchSubmitParams
	if err := decodeParams(raw, OpWorkReviewPRBatchSubmit, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if len(params.Items) == 0 {
		return nil, badRequest("items must contain at least one PR review request")
	}

	workerCfg := m.resolveBatchWorkerConfig(params.Batch)
	if strings.TrimSpace(workerCfg.StateDir) == "" {
		return nil, badRequest("batch.state_dir is required")
	}
	if strings.TrimSpace(workerCfg.Bucket) == "" {
		return nil, badRequest("batch.bucket is required")
	}
	if strings.TrimSpace(workerCfg.RoleARN) == "" {
		return nil, badRequest("batch.role_arn is required")
	}

	worker, err := m.newBatchWorker(workerCfg)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}
	manifestStore, err := newPRBatchManifestStore(workerCfg.StateDir)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: err.Error()}
	}

	targetModel := strings.TrimSpace(params.Model)
	if targetModel == "" {
		targetModel = bedrock.DefaultModel
	}

	timeout := m.Deps.Timeout
	if timeout <= 0 {
		timeout = defaultPRReviewTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type preparedPR struct {
		manifestEntry prBatchManifestPR
		batchItems    []batchbedrock.BatchItem
		ledger        *budget.Ledger
	}

	var (
		prepared    []preparedPR
		rejectedPRs []PRBatchItemOutcome
		seenPRKeys  = make(map[string]bool, len(params.Items))
		ledgersDir  = filepath.Join(workerCfg.StateDir, "ledgers")
	)

	releaseCtx := context.WithoutCancel(ctx)
	releasePrepared := func() {
		for _, p := range prepared {
			if p.ledger != nil && p.manifestEntry.BudgetAttemptID != 0 {
				_ = p.ledger.ReleaseBatch(releaseCtx, p.manifestEntry.BudgetAttemptID)
			}
		}
	}

	for idx, item := range params.Items {
		root, rootErr := canonicalRepoRoot(runCtx, fmt.Sprintf("items[%d].checkout_path", idx), item.CheckoutPath)
		if rootErr != nil {
			releasePrepared()
			return nil, rootErr
		}
		if !isPRReviewSHA40(item.BaseSHA) || !isPRReviewSHA40(item.HeadSHA) {
			releasePrepared()
			return nil, badRequest("items[%d]: base_sha and head_sha must be 40-hex commit SHAs", idx)
		}
		if item.LastReviewedSHA != "" && !isPRReviewSHA40(item.LastReviewedSHA) {
			releasePrepared()
			return nil, badRequest("items[%d]: last_reviewed_sha must be a 40-hex commit SHA", idx)
		}
		if item.BudgetEnvelope.MaxSpendNanoUSD <= 0 {
			releasePrepared()
			return nil, badRequest("items[%d]: budget_envelope.max_spend_nano_usd must be positive", idx)
		}
		if item.PullNumber <= 0 {
			releasePrepared()
			return nil, badRequest("items[%d]: pull_number must be positive", idx)
		}
		repo := strings.TrimSpace(item.Repository)
		if _, err := FormatPRBatchRecordID(repo, item.PullNumber, item.HeadSHA, "probe"); err != nil {
			releasePrepared()
			return nil, badRequest("items[%d]: %v", idx, err)
		}

		prKey := fmt.Sprintf("%s#%d:%s", repo, item.PullNumber, item.HeadSHA)
		if seenPRKeys[prKey] {
			releasePrepared()
			return nil, badRequest("duplicate PR entry %q in batch", prKey)
		}
		seenPRKeys[prKey] = true

		personas := item.Personas
		if len(personas) == 0 {
			personas = defaultPRReviewPersonas()
			for i := range personas {
				personas[i].Model = targetModel
				personas[i].InferenceTier = llm.ServiceTierBatch
			}
		}
		if len(personas) < dc.MinIndependentReviewers {
			releasePrepared()
			return nil, badRequest("items[%d]: at least %d independent personas are required (got %d)", idx, dc.MinIndependentReviewers, len(personas))
		}
		if len(personas) > maxPRReviewPersonas {
			releasePrepared()
			return nil, badRequest("items[%d]: too many personas (%d > %d)", idx, len(personas), maxPRReviewPersonas)
		}

		seenPersonaIDs := make(map[string]bool, len(personas))
		normalizedPersonas := make([]PRReviewPersona, len(personas))
		for i := range personas {
			p := personas[i]
			p.ID = strings.TrimSpace(p.ID)
			p.Persona = strings.TrimSpace(p.Persona)
			if p.ID == "" {
				p.ID = fmt.Sprintf("persona-%d", i+1)
			}
			if seenPersonaIDs[p.ID] {
				releasePrepared()
				return nil, badRequest("items[%d]: duplicate persona id %q", idx, p.ID)
			}
			seenPersonaIDs[p.ID] = true
			if p.Persona == "" {
				p.Persona = p.ID
			}
			if strings.TrimSpace(p.Model) == "" {
				p.Model = targetModel
			}
			if p.Model != targetModel {
				releasePrepared()
				return nil, badRequest("items[%d]: persona %q model %q does not match batch model %q", idx, p.ID, p.Model, targetModel)
			}
			tier := strings.ToLower(strings.TrimSpace(p.InferenceTier))
			if tier == "" {
				tier = llm.ServiceTierBatch
			}
			if tier != llm.ServiceTierBatch && tier != llm.ServiceTierFlex {
				releasePrepared()
				return nil, badRequest("items[%d]: persona %q inference_tier %q must be %q or %q", idx, p.ID, p.InferenceTier, llm.ServiceTierBatch, llm.ServiceTierFlex)
			}
			// Batch execution always settles at batch tier rates.
			p.InferenceTier = llm.ServiceTierBatch
			if p.MaxTokens <= 0 {
				p.MaxTokens = defaultPRReviewMaxTokens
			}
			if strings.TrimSpace(p.SystemPrompt) == "" {
				p.SystemPrompt = fmt.Sprintf("You are an independent read-only reviewer (%s). Return ONLY JSON {\"summary\":\"...\",\"findings\":[{\"id\":\"...\",\"severity\":\"blocker|major|nit\",\"path\":\"...\",\"line\":1,\"summary\":\"...\"}]}.", p.Persona)
			}
			normalizedPersonas[i] = p
		}

		diffScope, err := buildPRDiffScope(runCtx, root, item.BaseSHA, item.HeadSHA, item.LastReviewedSHA, item.DevMapSlices)
		if err != nil {
			releasePrepared()
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("items[%d]: compute review diff scope: %v", idx, err)}
		}
		rubric := resolvePRRubric(item.Rubric)
		taskID := strings.TrimSpace(item.TaskID)
		if taskID == "" {
			taskID = fmt.Sprintf("pr-%d", item.PullNumber)
		}

		var (
			prBatchItems      = make([]batchbedrock.BatchItem, 0, len(normalizedPersonas))
			isolationVerified = true
		)
		for _, persona := range normalizedPersonas {
			recID, err := FormatPRBatchRecordID(repo, item.PullNumber, item.HeadSHA, persona.ID)
			if err != nil {
				releasePrepared()
				return nil, badRequest("items[%d]: %v", idx, err)
			}
			userPrompt := buildIsolatedPersonaPrompt(persona, rubric, item, diffScope)
			req := llm.Request{
				Model:       targetModel,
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
			prBatchItems = append(prBatchItems, batchbedrock.BatchItem{
				RecordID: recID,
				Request:  req,
			})
		}

		ledgerPath := strings.TrimSpace(item.BudgetEnvelope.LedgerPath)
		if ledgerPath == "" {
			// #nosec G703 -- derived inside operator-configured StateDir.
			if err := os.MkdirAll(ledgersDir, 0o700); err != nil {
				releasePrepared()
				return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("create batch ledgers dir: %v", err)}
			}
			sum := sha256.Sum256([]byte(prKey))
			ledgerPath = filepath.Join(ledgersDir, "ledger-"+hex.EncodeToString(sum[:12])+".json")
		}
		ledger, err := budget.Open(runCtx, ledgerPath, item.BudgetEnvelope.MaxSpendNanoUSD)
		if err != nil {
			releasePrepared()
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("items[%d]: open budget ledger: %v", idx, err)}
		}

		reservedNano, err := estimatePRBatchReservation(targetModel, prBatchItems)
		if err != nil {
			releasePrepared()
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("items[%d]: estimate batch budget: %v", idx, err)}
		}
		attemptID, err := ledger.ReserveBatch(runCtx, budget.BatchReserveRequest{
			Provider:      bedrock.Name,
			Model:         targetModel,
			ServiceTier:   llm.ServiceTierBatch,
			AmountNanoUSD: reservedNano,
		})
		if err != nil {
			if errors.Is(err, budget.ErrExhausted) {
				// Isolate budget-exhausted PR so other healthy PRs in the batch proceed.
				rejectedPRs = append(rejectedPRs, PRBatchItemOutcome{
					Repository: repo,
					PullNumber: item.PullNumber,
					HeadSHA:    item.HeadSHA,
					OK:         false,
					Error:      truncateReviewText(err.Error(), 512),
				})
				continue
			}
			releasePrepared()
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("items[%d]: reserve batch budget: %v", idx, err)}
		}

		prepared = append(prepared, preparedPR{
			manifestEntry: prBatchManifestPR{
				PRKey:              prKey,
				Repository:         repo,
				PullNumber:         item.PullNumber,
				BaseSHA:            item.BaseSHA,
				HeadSHA:            item.HeadSHA,
				TaskID:             taskID,
				Rubric:             rubric,
				IncrementalFromSHA: diffScope.IncrementalFromSHA,
				FilesReviewed:      diffScope.FilesReviewed,
				FilesSkipped:       diffScope.FilesSkipped,
				Personas:           normalizedPersonas,
				IsolationVerified:  isolationVerified,
				LedgerPath:         ledgerPath,
				MaxSpendNanoUSD:    item.BudgetEnvelope.MaxSpendNanoUSD,
				BudgetAttemptID:    attemptID,
				ReservedNanoUSD:    reservedNano,
			},
			batchItems: prBatchItems,
			ledger:     ledger,
		})
	}

	if len(prepared) == 0 {
		return nil, &Error{
			Code:    ErrBudgetExceeded,
			Message: fmt.Sprintf("all %d PR(s) in batch exceeded their budget ceilings", len(rejectedPRs)),
		}
	}

	allBatchItems := make([]batchbedrock.BatchItem, 0, len(prepared)*2)
	manifestPRs := make([]prBatchManifestPR, 0, len(prepared))
	acceptedPRs := make([]string, 0, len(prepared))
	for _, p := range prepared {
		allBatchItems = append(allBatchItems, p.batchItems...)
		manifestPRs = append(manifestPRs, p.manifestEntry)
		acceptedPRs = append(acceptedPRs, p.manifestEntry.PRKey)
	}

	jobName := strings.TrimSpace(params.JobName)
	if jobName == "" {
		jobName = fmt.Sprintf("pr-review-batch-%d", time.Now().UTC().UnixNano())
	}

	cp, err := worker.Submit(runCtx, jobName, targetModel, allBatchItems)
	if err != nil {
		releasePrepared()
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("submit bedrock batch job: %v", err)}
	}

	for _, p := range prepared {
		if err := p.ledger.AcceptBatch(runCtx, p.manifestEntry.BudgetAttemptID, cp.JobARN); err != nil {
			return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("accept batch budget for %s: %v", p.manifestEntry.PRKey, err)}
		}
	}

	now := time.Now().UTC()
	manifest := prBatchManifest{
		JobARN:    cp.JobARN,
		JobName:   cp.JobName,
		Model:     targetModel,
		CreatedAt: now,
		UpdatedAt: now,
		PRs:       manifestPRs,
	}
	if err := manifestStore.Save(manifest); err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("save batch manifest: %v", err)}
	}

	return PRReviewBatchSubmitResult{
		JobARN:      cp.JobARN,
		JobName:     cp.JobName,
		Model:       targetModel,
		Status:      cp.Status,
		RecordCount: cp.RecordCount,
		PRCount:     len(prepared),
		AcceptedPRs: acceptedPRs,
		RejectedPRs: rejectedPRs,
	}, nil
}

func (m *PRReviewModule) handleReviewPRBatchPoll(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchPollParams
	if err := decodeParams(raw, OpWorkReviewPRBatchPoll, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	jobARN := strings.TrimSpace(params.JobARN)
	if jobARN == "" {
		return nil, badRequest("job_arn is required")
	}

	workerCfg := m.resolveBatchWorkerConfig(params.Batch)
	if strings.TrimSpace(workerCfg.StateDir) == "" {
		return nil, badRequest("batch.state_dir is required")
	}

	worker, err := m.newBatchWorker(workerCfg)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}
	manifestStore, err := newPRBatchManifestStore(workerCfg.StateDir)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: err.Error()}
	}

	pollRes, err := worker.PollOnce(ctx, jobARN)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("poll bedrock batch job: %v", err)}
	}
	out, demuxErr := m.finalizeBatchPollResult(ctx, manifestStore, pollRes)
	if demuxErr != nil {
		return nil, demuxErr
	}
	return out, nil
}

func (m *PRReviewModule) handleReviewPRBatchResume(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var params PRReviewBatchResumeParams
	if err := decodeParams(raw, OpWorkReviewPRBatchResume, &params, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}

	workerCfg := m.resolveBatchWorkerConfig(params.Batch)
	if strings.TrimSpace(workerCfg.StateDir) == "" {
		return nil, badRequest("batch.state_dir is required")
	}

	worker, err := m.newBatchWorker(workerCfg)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("init bedrock batch worker: %v", err)}
	}
	manifestStore, err := newPRBatchManifestStore(workerCfg.StateDir)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: err.Error()}
	}

	pollResults, err := worker.ResumePending(ctx)
	if err != nil {
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("resume pending bedrock batch jobs: %v", err)}
	}

	jobs := make([]PRReviewBatchPollResult, 0, len(pollResults))
	for _, pr := range pollResults {
		out, demuxErr := m.finalizeBatchPollResult(ctx, manifestStore, pr)
		if demuxErr != nil {
			return nil, demuxErr
		}
		jobs = append(jobs, out)
	}
	return PRReviewBatchResumeResult{Jobs: jobs}, nil
}

func (m *PRReviewModule) finalizeBatchPollResult(ctx context.Context, manifestStore *prBatchManifestStore, pollRes batchbedrock.PollResult) (PRReviewBatchPollResult, *Error) {
	cp := pollRes.Checkpoint
	out := PRReviewBatchPollResult{
		JobARN:  cp.JobARN,
		JobName: cp.JobName,
		Model:   cp.Model,
		Status:  cp.Status,
		Message: cp.Message,
		Done:    pollRes.Done,
	}
	if !pollRes.Done {
		return out, nil
	}

	manifest, err := manifestStore.Load(cp.JobARN)
	if err != nil {
		return out, &Error{Code: ErrInternal, Message: fmt.Sprintf("load batch manifest for %s: %v", cp.JobARN, err)}
	}

	// Index decoded BatchResults by composite RecordID.
	byRecordID := make(map[string]batchbedrock.BatchResult, len(pollRes.Results))
	for _, r := range pollRes.Results {
		byRecordID[r.RecordID] = r
	}

	prices, hasPrice := bedrock.PriceOf(manifest.Model)
	keyID, privKey, pubKeyB64, keyErr := m.signingKey()
	if keyErr != nil {
		return out, &Error{Code: ErrInternal, Message: fmt.Sprintf("review signing key: %v", keyErr)}
	}

	outcomes := make([]PRBatchItemOutcome, 0, len(manifest.PRs))
	manifestDirty := false

	for i := range manifest.PRs {
		pr := &manifest.PRs[i]
		outcome, err := m.demultiplexPRBatchEntry(ctx, cp, manifest.Model, pr, byRecordID, prices, hasPrice, keyID, privKey, pubKeyB64)
		if err != nil {
			return out, &Error{Code: ErrInternal, Message: fmt.Sprintf("demultiplex PR %s: %v", pr.PRKey, err)}
		}
		if pr.BudgetResolved {
			manifestDirty = true
		}
		outcomes = append(outcomes, outcome)
	}

	if manifestDirty {
		manifest.UpdatedAt = time.Now().UTC()
		if err := manifestStore.Save(manifest); err != nil {
			return out, &Error{Code: ErrInternal, Message: fmt.Sprintf("persist settled batch manifest: %v", err)}
		}
	}

	out.PRResults = outcomes
	return out, nil
}

func (m *PRReviewModule) demultiplexPRBatchEntry(
	ctx context.Context,
	cp batchbedrock.Checkpoint,
	model string,
	pr *prBatchManifestPR,
	byRecordID map[string]batchbedrock.BatchResult,
	prices budget.Prices,
	hasPrice bool,
	keyID string,
	privKey []byte,
	pubKeyB64 string,
) (PRBatchItemOutcome, error) {
	type personaBatchOutcome struct {
		run          dc.ReviewerRun
		findings     []personaFinding
		summary      string
		inputTokens  int
		outputTokens int
		chargeNano   int64
	}

	outcomes := make([]personaBatchOutcome, len(pr.Personas))
	var (
		prTotalCharge int64
		anyResponse   bool
		failReasons   []string
	)

	for i, persona := range pr.Personas {
		recID, err := FormatPRBatchRecordID(pr.Repository, pr.PullNumber, pr.HeadSHA, persona.ID)
		if err != nil {
			return PRBatchItemOutcome{}, err
		}
		rec, exists := byRecordID[recID]
		if !exists {
			reason := fmt.Sprintf("missing batch output record for persona %s (job status %s)", persona.ID, cp.Status)
			if cp.Message != "" {
				reason += ": " + cp.Message
			}
			failReasons = append(failReasons, reason)
			outcomes[i] = personaBatchOutcome{
				run: dc.ReviewerRun{
					ID:      persona.ID,
					Persona: persona.Persona,
					Model:   persona.Model,
					Status:  dc.ReviewerFailed,
					Error:   truncateReviewText(reason, 512),
				},
			}
			continue
		}
		if rec.Error != "" || rec.Response == nil {
			reason := rec.Error
			if reason == "" {
				reason = "empty model response in batch output"
			}
			failReasons = append(failReasons, fmt.Sprintf("%s: %s", persona.ID, reason))
			outcomes[i] = personaBatchOutcome{
				run: dc.ReviewerRun{
					ID:      persona.ID,
					Persona: persona.Persona,
					Model:   persona.Model,
					Status:  dc.ReviewerFailed,
					Error:   truncateReviewText(reason, 512),
				},
			}
			continue
		}

		anyResponse = true
		u := rec.Response.Usage
		u.ServiceTier = llm.ServiceTierBatch
		var charge int64
		if hasPrice {
			c, err := prices.Charge(u)
			if err != nil {
				return PRBatchItemOutcome{}, fmt.Errorf("price record %q: %w", recID, err)
			}
			charge = c
			prTotalCharge += c
		}

		text := extractResponseText(rec.Response)
		parsedSummary, parsedFindings, parseErr := parseStrictBatchPersonaResponse(persona.Persona, text)
		if parseErr != nil {
			reason := fmt.Sprintf("malformed persona JSON response: %v", parseErr)
			failReasons = append(failReasons, fmt.Sprintf("%s: %s", persona.ID, reason))
			outcomes[i] = personaBatchOutcome{
				run: dc.ReviewerRun{
					ID:      persona.ID,
					Persona: persona.Persona,
					Model:   persona.Model,
					Status:  dc.ReviewerFailed,
					Error:   truncateReviewText(reason, 512),
				},
				inputTokens:  u.InputTokens,
				outputTokens: u.OutputTokens,
				chargeNano:   charge,
			}
			continue
		}

		outcomes[i] = personaBatchOutcome{
			run: dc.ReviewerRun{
				ID:      persona.ID,
				Persona: persona.Persona,
				Model:   persona.Model,
				Status:  dc.ReviewerCompleted,
			},
			findings:     parsedFindings,
			summary:      parsedSummary,
			inputTokens:  u.InputTokens,
			outputTokens: u.OutputTokens,
			chargeNano:   charge,
		}
	}

	// Settle this PR's own budget.Ledger at exact batch rates without cross-PR leakage.
	ledger, err := budget.Open(ctx, pr.LedgerPath, pr.MaxSpendNanoUSD)
	if err != nil {
		return PRBatchItemOutcome{}, fmt.Errorf("open PR ledger %s: %w", pr.LedgerPath, err)
	}
	if pr.BudgetAttemptID != 0 && !pr.BudgetResolved {
		if !anyResponse && (cp.Status == batchbedrock.StatusFailed || cp.Status == batchbedrock.StatusExpired || cp.Status == batchbedrock.StatusStopped) {
			if err := ledger.ReleaseBatch(ctx, pr.BudgetAttemptID); err != nil {
				return PRBatchItemOutcome{}, fmt.Errorf("release PR batch budget: %w", err)
			}
		} else if !hasPrice {
			if err := ledger.RetainBatch(ctx, pr.BudgetAttemptID, -1); err != nil {
				return PRBatchItemOutcome{}, fmt.Errorf("retain unpriced PR batch budget: %w", err)
			}
		} else {
			if err := ledger.SettleBatch(ctx, pr.BudgetAttemptID, prTotalCharge); err != nil {
				return PRBatchItemOutcome{}, fmt.Errorf("settle PR batch budget: %w", err)
			}
			pr.SettledNanoUSD = prTotalCharge
		}
		pr.BudgetResolved = true
	}

	snap, err := ledger.Snapshot(ctx)
	if err != nil {
		return PRBatchItemOutcome{}, fmt.Errorf("read PR budget ledger snapshot: %w", err)
	}

	var (
		reviewerRuns   = make([]dc.ReviewerRun, 0, len(outcomes))
		recordFindings []dc.ReviewFinding
		inlineComments []PRInlineComment
		summaries      []string
		totalInTok     int
		totalOutTok    int
		completedCount int
	)
	seenFindingKey := make(map[string]bool)
	for _, out := range outcomes {
		reviewerRuns = append(reviewerRuns, out.run)
		totalInTok += out.inputTokens
		totalOutTok += out.outputTokens
		if out.run.Status == dc.ReviewerCompleted {
			completedCount++
			if out.summary != "" {
				summaries = append(summaries, fmt.Sprintf("[%s] %s", out.run.Persona, out.summary))
			}
		}
		for _, f := range out.findings {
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
	isoDetail := "Each reviewer executed in a fresh single-turn read-only Bedrock Batch record with zero shared deliberation history and no write tools."
	if !pr.IsolationVerified {
		isoProbe = dc.IsolationFailed
		isoDetail = "Isolation invariant check failed."
	}
	critSum := sha256.Sum256([]byte("pr-review:" + pr.BaseSHA + ".." + pr.HeadSHA))
	subjSum := sha256.Sum256([]byte(pr.HeadSHA))
	record := dc.ReviewRecord{
		Schema:                dc.ReviewRecordSchema,
		TaskID:                pr.TaskID,
		AcceptanceCriterionID: "pr-multi-persona-review",
		SubjectHash:           "commit-sha256:" + hex.EncodeToString(subjSum[:]),
		CriterionSHA256:       hex.EncodeToString(critSum[:]),
		Harness:               "manvi-serve-batch",
		Rubric:                pr.Rubric,
		Isolation: dc.ReviewIsolation{
			Probe:  isoProbe,
			Detail: isoDetail,
		},
		Reviewers: reviewerRuns,
		Findings:  recordFindings,
	}
	if err := record.Sign(keyID, privKey); err != nil {
		return PRBatchItemOutcome{}, fmt.Errorf("sign review record: %w", err)
	}
	if err := record.Validate(); err != nil {
		return PRBatchItemOutcome{}, fmt.Errorf("validate review record: %w", err)
	}

	prOK := completedCount >= dc.MinIndependentReviewers
	overallSummary := fmt.Sprintf("Completed %d/%d independent reviewer personas via Bedrock Batch on %d file(s) (%d finding(s)).",
		completedCount, len(pr.Personas), len(pr.FilesReviewed), len(recordFindings))
	if len(summaries) > 0 {
		overallSummary += "\n\n" + strings.Join(summaries, "\n")
	}

	reviewRes := &PRReviewResult{
		OK:                 prOK,
		ReviewRecord:       record,
		SigningPublicKey:   pubKeyB64,
		Comments:           inlineComments,
		Summary:            overallSummary,
		ReviewedHeadSHA:    pr.HeadSHA,
		IncrementalFromSHA: pr.IncrementalFromSHA,
		FilesReviewed:      pr.FilesReviewed,
		FilesSkipped:       pr.FilesSkipped,
		Budget: PRReviewBudgetSummary{
			CeilingNanoUSD:  pr.MaxSpendNanoUSD,
			SettledNanoUSD:  snap.SpentNanoUSD,
			RetainedNanoUSD: snap.RetainedNanoUSD,
			SettledCalls:    snap.Settled,
			InputTokens:     totalInTok,
			OutputTokens:    totalOutTok,
			InferenceTier:   llm.ServiceTierBatch,
		},
	}

	errMsg := ""
	if !prOK {
		if len(failReasons) > 0 {
			errMsg = truncateReviewText(strings.Join(failReasons, "; "), 512)
		} else {
			errMsg = fmt.Sprintf("only %d/%d required personas completed", completedCount, dc.MinIndependentReviewers)
		}
	}

	return PRBatchItemOutcome{
		Repository: pr.Repository,
		PullNumber: pr.PullNumber,
		HeadSHA:    pr.HeadSHA,
		OK:         prOK,
		Error:      errMsg,
		Result:     reviewRes,
	}, nil
}

func extractResponseText(resp *llm.Response) string {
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

func parseStrictBatchPersonaResponse(persona, raw string) (string, []personaFinding, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, errors.New("empty response text")
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start < 0 || end <= start {
		return "", nil, errors.New("response did not contain a JSON object")
	}
	trimmed = trimmed[start : end+1]
	var parsed struct {
		Summary  string `json:"summary"`
		Findings []struct {
			ID       string `json:"id"`
			Severity string `json:"severity"`
			Path     string `json:"path"`
			Line     int    `json:"line"`
			Summary  string `json:"summary"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return "", nil, err
	}
	out := make([]personaFinding, 0, len(parsed.Findings))
	for _, f := range parsed.Findings {
		if strings.TrimSpace(f.Summary) == "" {
			continue
		}
		sev := dc.SeverityMajor
		switch strings.ToLower(strings.TrimSpace(f.Severity)) {
		case string(dc.SeverityBlocker):
			sev = dc.SeverityBlocker
		case string(dc.SeverityMajor):
			sev = dc.SeverityMajor
		case string(dc.SeverityNit):
			sev = dc.SeverityNit
		}
		out = append(out, personaFinding{
			ID:       strings.TrimSpace(f.ID),
			Severity: sev,
			Path:     strings.TrimSpace(f.Path),
			Line:     f.Line,
			Summary:  strings.TrimSpace(f.Summary),
			Persona:  persona,
		})
	}
	return strings.TrimSpace(parsed.Summary), out, nil
}

func estimatePRBatchReservation(model string, items []batchbedrock.BatchItem) (int64, error) {
	prices, ok := bedrock.PriceOf(model)
	if !ok {
		return 0, fmt.Errorf("no price for model %q; batch job cannot be metered", model)
	}
	cap, ok := bedrock.Capability(model)
	if !ok || cap.ContextWindow <= 0 {
		return 0, fmt.Errorf("unknown capability for model %q", model)
	}
	var total int64
	for _, item := range items {
		raw, err := json.Marshal(item.Request)
		if err != nil {
			return 0, fmt.Errorf("size item %q: %w", item.RecordID, err)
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
			return 0, fmt.Errorf("reserve item %q: %w", item.RecordID, err)
		}
		total += amt
	}
	return total, nil
}
