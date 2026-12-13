package prreview

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/gitrev"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgateapp"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Runner implements prgateapp.ReviewRunner inside Manvi, running at least two
// independent read-only Bedrock reviewer personas (flex/batch tier), metering
// every attempt through budget.Ledger, signing dc.ReviewRecord with Ed25519,
// and optionally running verified opt-in auto-fix commits.
type Runner struct {
	cfg          Config
	serviceTier  string
	model        string
	autoFixModel string
	personas     []PersonaSpec
	reviewedSHAs *ReviewedSHACache
	verifier     PatchVerifier
}

// NewRunner validates cfg and constructs a Stage 2 ReviewRunner.
func NewRunner(cfg Config) (*Runner, error) {
	tier := strings.ToLower(strings.TrimSpace(cfg.BedrockConfig.ServiceTier))
	if tier == "" {
		tier = bedrock.TierFlex
	}
	if !bedrock.IsCostTiered(tier) {
		return nil, fmt.Errorf("prreview: bedrock service tier %q is not cost-tiered (must be %q or %q)", tier, bedrock.TierFlex, bedrock.TierBatch)
	}
	cfg.BedrockConfig.ServiceTier = tier

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = bedrock.DefaultModel
	}
	autoFixModel := strings.TrimSpace(cfg.AutoFixModel)
	if autoFixModel == "" {
		autoFixModel = model
	}

	personas := cfg.Personas
	if len(personas) == 0 {
		personas = DefaultPersonas(model)
	}
	if len(personas) < dc.MinIndependentReviewers {
		return nil, fmt.Errorf("prreview: at least %d independent reviewer personas required, got %d", dc.MinIndependentReviewers, len(personas))
	}
	seenIDs := make(map[string]bool, len(personas))
	for i := range personas {
		if strings.TrimSpace(personas[i].ID) == "" || strings.TrimSpace(personas[i].Persona) == "" {
			return nil, fmt.Errorf("prreview: persona[%d] requires non-empty id and persona", i)
		}
		if seenIDs[personas[i].ID] {
			return nil, fmt.Errorf("prreview: duplicate persona id %q", personas[i].ID)
		}
		seenIDs[personas[i].ID] = true
		if strings.TrimSpace(personas[i].Model) == "" {
			personas[i].Model = model
		}
	}

	if strings.TrimSpace(cfg.LedgerPath) == "" || !filepath.IsAbs(cfg.LedgerPath) {
		return nil, fmt.Errorf("prreview: LedgerPath %q must be an absolute path", cfg.LedgerPath)
	}
	if cfg.PerPRLimitNanoUSD <= 0 {
		cfg.PerPRLimitNanoUSD = DefaultPerPRLimitNanoUSD
	}
	if cfg.DailyLimitNanoUSD <= 0 {
		cfg.DailyLimitNanoUSD = DefaultDailyLimitNanoUSD
	}
	if strings.TrimSpace(cfg.SigningKeyID) == "" || len(cfg.SigningPrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("prreview: valid Ed25519 signing key and key ID are required")
	}
	if cfg.MaxContextBytes <= 0 {
		cfg.MaxContextBytes = DefaultMaxContextBytes
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 4 * time.Minute
	}

	verifier := cfg.PatchVerifier
	if verifier == nil {
		verifier = &DefaultPatchVerifier{
			DCVerifyBin: cfg.DCVerifyBin,
			DevMapBin:   cfg.DevMapBin,
		}
	}

	return &Runner{
		cfg:          cfg,
		serviceTier:  tier,
		model:        model,
		autoFixModel: autoFixModel,
		personas:     personas,
		reviewedSHAs: NewReviewedSHACache(maxTrackedPRs),
		verifier:     verifier,
	}, nil
}

// ServiceTier returns the validated cost-tiered AWS Bedrock inference tier.
func (r *Runner) ServiceTier() string { return r.serviceTier }

// RunReview executes Stage 2 multi-persona review and optional opt-in auto-fix.
func (r *Runner) RunReview(ctx context.Context, req prgateapp.ReviewRequest) (prgateapp.ReviewResult, error) {
	// Fail-closed metered admission gate.
	if !req.Entitlement.Allowed || !req.Entitlement.MeteredReview {
		return prgateapp.ReviewResult{
			Skipped:    true,
			SkipReason: "metered_entitlement_required",
		}, nil
	}

	runCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()

	// Enforce hard per-PR and daily spend ceilings via Manvi's budget ledger.
	// Key RunID by pull request (not head SHA) so repeated pushes share the per-PR cap.
	perPRCap := r.cfg.PerPRLimitNanoUSD
	if req.Entitlement.MaxSpendNanoUSD > 0 && req.Entitlement.MaxSpendNanoUSD < perPRCap {
		perPRCap = req.Entitlement.MaxSpendNanoUSD
	}
	runID := fmt.Sprintf("%s/%s#%d", req.Owner, req.Repo, req.PullNumber)
	ledger, err := budget.OpenWithLimits(runCtx, r.cfg.LedgerPath, budget.Limits{
		LifetimeNanoUSD: r.cfg.LifetimeLimitNanoUSD,
		DailyNanoUSD:    r.cfg.DailyLimitNanoUSD,
		RunNanoUSD:      perPRCap,
		RunID:           runID,
		Now:             r.cfg.Now,
	})
	if err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: open budget ledger: %w", err)
	}

	var innerProvider llm.Provider
	if r.cfg.ProviderFactory != nil {
		innerProvider, err = r.cfg.ProviderFactory(r.serviceTier)
		if err != nil {
			return prgateapp.ReviewResult{}, fmt.Errorf("prreview: build provider: %w", err)
		}
	} else {
		innerProvider = bedrock.New(r.cfg.BedrockConfig, nil)
	}
	meteredProvider := &budget.Provider{
		Inner:  innerProvider,
		Ledger: ledger,
		TaskID: runID,
	}

	// Determine previous head SHA for incremental re-push diffing.
	prevHead := req.PreviousHeadSHA
	if !gitrev.IsSHA40(prevHead) {
		prevHead = r.reviewedSHAs.Get(req.Owner, req.Repo, req.PullNumber)
	}

	// Clone/fetch untrusted PR checkout in an isolated ephemeral directory with
	// strict allowlisted env and immediate credential purge before checkout.
	checkout, err := prepareIsolatedCheckout(runCtx, req.CloneURL, req.InstallToken, req.BaseSHA, req.HeadSHA, prevHead)
	if err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: isolated checkout: %w", err)
	}
	defer checkout.cleanup()

	slice, err := BuildReviewSlice(
		runCtx,
		checkout.repoDir,
		checkout.gitEnv,
		checkout.baseEnv,
		req.BaseSHA,
		req.HeadSHA,
		prevHead,
		r.cfg.DevMapBin,
		req.Stage1Report.Blast,
		r.cfg.MaxContextBytes,
	)
	if err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: build review slice: %w", err)
	}

	userPrompt := slice.FormatPrompt()

	// Execute each independent read-only persona in a fresh isolated context.
	reviewerRuns := make([]dc.ReviewerRun, 0, len(r.personas))
	var rawFindings []parsedFinding
	var personaSummaries []string

	for _, p := range r.personas {
		out, pErr := r.runOnePersona(runCtx, meteredProvider, p, userPrompt)
		if pErr != nil {
			reviewerRuns = append(reviewerRuns, dc.ReviewerRun{
				ID:      p.ID,
				Persona: p.Persona,
				Model:   p.Model,
				Status:  dc.ReviewerFailed,
				Error:   truncateText(pErr.Error(), 300),
			})
			continue
		}
		reviewerRuns = append(reviewerRuns, dc.ReviewerRun{
			ID:      p.ID,
			Persona: p.Persona,
			Model:   p.Model,
			Status:  dc.ReviewerCompleted,
		})
		if s := strings.TrimSpace(out.Summary); s != "" {
			personaSummaries = append(personaSummaries, fmt.Sprintf("- **%s**: %s", p.Persona, s))
		}
		for _, f := range out.Findings {
			f.Persona = p.Persona
			rawFindings = append(rawFindings, f)
		}
	}

	completedCount := 0
	for _, rr := range reviewerRuns {
		if rr.Status == dc.ReviewerCompleted {
			completedCount++
		}
	}
	if completedCount < dc.MinIndependentReviewers {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: only %d/%d independent personas completed (minimum %d required)", completedCount, len(r.personas), dc.MinIndependentReviewers)
	}

	// Deduplicate findings and scrub every text field fail-closed through dcredact.
	deduped := deduplicateFindings(rawFindings)
	dcFindings := make([]dc.ReviewFinding, 0, len(deduped))
	inlineComments := make([]prgateapp.PullRequestReviewComment, 0, len(deduped))
	hasBlocker := false

	for idx, f := range deduped {
		scrubbedSummary, err := req.Scrubber.Scrub(runCtx, f.Summary)
		if err != nil {
			return prgateapp.ReviewResult{}, fmt.Errorf("prreview: redact finding summary: %w", err)
		}
		commentText := f.Comment
		if strings.TrimSpace(commentText) == "" {
			commentText = f.Summary
		}
		scrubbedComment, err := req.Scrubber.Scrub(runCtx, commentText)
		if err != nil {
			return prgateapp.ReviewResult{}, fmt.Errorf("prreview: redact inline comment: %w", err)
		}

		sev := normalizeSeverity(f.Severity)
		if sev == dc.SeverityBlocker {
			hasBlocker = true
		}
		loc := ""
		if f.Path != "" && gitrev.CheckRepoPath(f.Path) == nil {
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
				inlineComments = append(inlineComments, prgateapp.PullRequestReviewComment{
					Path: f.Path,
					Line: f.Line,
					Side: "RIGHT",
					Body: fmt.Sprintf("**[%s | %s]** %s", sev, f.Persona, scrubbedComment),
				})
			} else {
				loc = f.Path
			}
		}
		dcFindings = append(dcFindings, dc.ReviewFinding{
			ID:         fmt.Sprintf("f-%03d", idx+1),
			Severity:   sev,
			Summary:    truncateText(scrubbedSummary, 1024),
			Location:   loc,
			Resolution: dc.ResolutionOpen,
		})
	}

	// Build and Ed25519-sign the dc.ReviewRecord.
	rubricSum := sha256.Sum256([]byte(DefaultRubricText))
	ac := dc.AcceptanceCriterion{
		ID:          fmt.Sprintf("pr-%d-review", req.PullNumber),
		Method:      dc.VerifyLLMReview,
		Description: fmt.Sprintf("Multi-persona security and correctness review for %s/%s#%d at %s", req.Owner, req.Repo, req.PullNumber, req.HeadSHA),
	}
	subjectSum := sha256.Sum256([]byte(req.HeadSHA + "\x00" + slice.DiffRange))
	record := dc.ReviewRecord{
		Schema:                dc.ReviewRecordSchema,
		TaskID:                fmt.Sprintf("pr-%s-%s-%d", req.Owner, req.Repo, req.PullNumber),
		AcceptanceCriterionID: ac.ID,
		SubjectHash:           "tree-sha256:" + hex.EncodeToString(subjectSum[:]),
		CriterionSHA256:       dc.CriterionDigest(ac),
		Harness:               HarnessName,
		Rubric: dc.ReviewRubric{
			Path:   DefaultRubricPath,
			SHA256: hex.EncodeToString(rubricSum[:]),
		},
		Isolation: dc.ReviewIsolation{
			Probe:  dc.IsolationPassed,
			Detail: fmt.Sprintf("%d independent read-only personas invoked with NoToolCalls=true and isolated contexts on Bedrock %s tier", completedCount, r.serviceTier),
		},
		Reviewers: reviewerRuns,
		Findings:  dcFindings,
	}
	if err := record.Sign(r.cfg.SigningKeyID, r.cfg.SigningPrivateKey); err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: sign review record: %w", err)
	}
	if err := record.Validate(); err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: validate signed review record: %w", err)
	}

	// Optional opt-in auto-fix on non-fork PRs when entitled and enabled.
	var autoFixSHA string
	if r.cfg.AutoFixEnabled && req.Entitlement.AutoFixAllowed && !req.IsFork && strings.TrimSpace(req.HeadRef) != "" && len(dcFindings) > 0 {
		if sha, fixErr := r.runOptInAutoFix(runCtx, meteredProvider, checkout, req, slice, dcFindings); fixErr == nil && sha != "" {
			autoFixSHA = sha
		}
	}

	// Read authoritative settled spend from the budget ledger.
	snap, err := ledger.Snapshot(runCtx)
	if err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: snapshot budget ledger: %w", err)
	}
	settledNanoUSD := snap.Runs[runID].SpentNanoUSD

	// Assemble scrubbed PR review summary.
	var summaryBuf strings.Builder
	fmt.Fprintf(&summaryBuf, "### Manvi Multi-Persona PR Review (`%s` tier)\n\n", r.serviceTier)
	if slice.Incremental {
		fmt.Fprintf(&summaryBuf, "- **Diff scope**: incremental re-push (`%s`)\n", slice.DiffRange)
	} else {
		fmt.Fprintf(&summaryBuf, "- **Diff scope**: `%s`\n", slice.DiffRange)
	}
	fmt.Fprintf(&summaryBuf, "- **Independent reviewers**: %d completed (`key_id: %s`)\n", completedCount, record.KeyID)
	fmt.Fprintf(&summaryBuf, "- **Findings**: %d\n", len(dcFindings))
	if autoFixSHA != "" {
		fmt.Fprintf(&summaryBuf, "- **Verified auto-fix commit**: `%s` (awaiting human review and merge)\n", autoFixSHA)
	}
	if len(personaSummaries) > 0 {
		summaryBuf.WriteString("\n")
		summaryBuf.WriteString(strings.Join(personaSummaries, "\n"))
	}
	scrubbedSummary, err := req.Scrubber.Scrub(runCtx, summaryBuf.String())
	if err != nil {
		return prgateapp.ReviewResult{}, fmt.Errorf("prreview: redact review summary: %w", err)
	}

	// Record reviewed head SHA only after the review succeeds end-to-end.
	r.reviewedSHAs.Set(req.Owner, req.Repo, req.PullNumber, req.HeadSHA)

	event := "COMMENT"
	if hasBlocker {
		event = "REQUEST_CHANGES"
	}
	return prgateapp.ReviewResult{
		Record:           &record,
		Summary:          scrubbedSummary,
		Event:            event,
		Comments:         inlineComments,
		AutoFixCommitSHA: autoFixSHA,
		SettledNanoUSD:   settledNanoUSD,
	}, nil
}

type personaOutput struct {
	Summary  string          `json:"summary"`
	Findings []parsedFinding `json:"findings"`
}

type parsedFinding struct {
	Persona  string `json:"-"`
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Summary  string `json:"summary"`
	Comment  string `json:"comment"`
}

func (r *Runner) runOnePersona(ctx context.Context, provider llm.Provider, p PersonaSpec, userPrompt string) (personaOutput, error) {
	req := llm.Request{
		Model:       p.Model,
		System:      p.SystemPrompt,
		MaxTokens:   DefaultPersonaMaxTokens,
		NoToolCalls: true,
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: userPrompt},
				},
			},
		},
	}
	stream, err := provider.Stream(ctx, req)
	if err != nil {
		return personaOutput{}, err
	}
	defer func() { _ = stream.Close() }()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return personaOutput{}, err
		}
	}
	resp, err := stream.Response()
	if err != nil {
		return personaOutput{}, err
	}
	text := extractResponseText(resp)
	return parsePersonaOutput(text)
}

func extractResponseText(resp llm.Response) string {
	var parts []string
	for _, blk := range resp.Message.Content {
		if tb, ok := blk.(llm.TextBlock); ok {
			parts = append(parts, tb.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func parsePersonaOutput(raw string) (personaOutput, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return personaOutput{}, errors.New("empty persona response")
	}
	// Strip optional markdown code fences around JSON output.
	if start := strings.Index(trimmed, "{"); start >= 0 {
		if end := strings.LastIndex(trimmed, "}"); end > start {
			trimmed = trimmed[start : end+1]
		}
	}
	var out personaOutput
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return personaOutput{}, fmt.Errorf("decode persona JSON: %w", err)
	}
	return out, nil
}

func normalizeSeverity(raw string) dc.FindingSeverity {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "blocker", "critical", "high":
		return dc.SeverityBlocker
	case "major", "medium":
		return dc.SeverityMajor
	default:
		return dc.SeverityNit
	}
}

func deduplicateFindings(in []parsedFinding) []parsedFinding {
	seen := make(map[string]bool, len(in))
	out := make([]parsedFinding, 0, len(in))
	for _, f := range in {
		f.Summary = strings.TrimSpace(f.Summary)
		if f.Summary == "" {
			continue
		}
		key := fmt.Sprintf("%s:%d:%s", strings.TrimSpace(f.Path), f.Line, strings.ToLower(f.Summary))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Summary < out[j].Summary
	})
	return out
}

func truncateText(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}
