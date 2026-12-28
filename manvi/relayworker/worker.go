// Package relayworker implements the dedicated Manvi PR review worker that
// polls `gitpulse-relay` for metered `work.review.pr` jobs, executes
// `serve.PRReviewModule` (`work.review.pr`) with pinned `dcredact` redaction,
// signed `budget_envelope`, and explicit `egress_consent`, and submits the
// Ed25519-signed `dc.ReviewRecord` completion back to `gitpulse-relay`.
//
// Security and isolation invariants:
//   - Credential isolation: Manvi workers hold LLM provider credentials and
//     NEVER hold or accept GitHub installation tokens (`GITHUB_TOKEN` /
//     `GH_TOKEN` are rejected at startup).
//   - Untrusted PR safety: `run_affected_tests` is always false,
//     `required_checks` is always empty, `AllowVerificationExec` is always
//     false, and `auto_fix` is always nil.
//   - Egress & redaction fail-closed: pinned `dcredact` binary is mandatory
//     (`RequireRedactBinary: true`, `AllowBuiltinRedaction: false`), and every
//     non-loopback job requires `egress_consent` with `approved: true` and an
//     exact endpoint class (`aws_bedrock` or `anthropic_api`).
//   - Budget fail-closed: every job requires `budget_envelope.max_spend_nano_usd > 0`
//     and a non-empty `budget_envelope.envelope_token`.
//   - Timeout separation: workers run with the 20m `work.review.pr` budget,
//     isolated from `devcouncil-app`'s 5m deterministic PR gate worker pool.
package relayworker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	// HeaderAppTimestamp carries the Unix timestamp (seconds) covered by the HMAC.
	HeaderAppTimestamp = "X-DevCouncil-Timestamp"
	// HeaderAppSignature carries `sha256=<hex>` HMAC-SHA256 over the canonical request.
	HeaderAppSignature = "X-DevCouncil-Signature"

	// DefaultClaimPath is the HMAC-authenticated relay endpoint polled by
	// Manvi workers to claim the next queued metered review job.
	DefaultClaimPath = "/v1/pr-gate/review-queue/claim"
	// DefaultCompletePath is the HMAC-authenticated relay endpoint where Manvi
	// workers post signed `dc.ReviewRecord` completions.
	DefaultCompletePath = "/v1/pr-gate/review-queue/complete"

	// ReviewCallbackSchema matches DevCouncil's `prgateapp.ReviewCallbackSchema`.
	ReviewCallbackSchema = "devcouncil.pr_gate.review_callback/v1"

	// DefaultReviewTimeout matches Manvi's 20m work.review.pr review budget.
	DefaultReviewTimeout = 20 * time.Minute
	// DefaultPollInterval is how often the worker polls gitpulse-relay when idle.
	DefaultPollInterval = 5 * time.Second

	maxMappedSnippetBytes = 16 << 10
)

// BudgetEnvelope carries the metered spend ceiling and signed envelope token
// authorized by `gitpulse-relay`.
type BudgetEnvelope struct {
	MaxSpendNanoUSD int64  `json:"max_spend_nano_usd"`
	EnvelopeToken   string `json:"envelope_token"`
	RunID           string `json:"run_id,omitempty"`
}

// EgressConsent carries explicit third-party LLM egress consent.
type EgressConsent struct {
	Approved bool   `json:"approved"`
	Provider string `json:"provider"`
}

// ReviewJob is the wire payload claimed from `gitpulse-relay` (matching
// DevCouncil's `prgateapp.ReviewDispatchRequest`). It never carries GitHub
// installation tokens.
type ReviewJob struct {
	Schema                 string                `json:"schema"`
	JobID                  string                `json:"job_id"`
	InstallationID         int64                 `json:"installation_id"`
	CheckRunID             int64                 `json:"check_run_id"`
	Owner                  string                `json:"owner"`
	Repo                   string                `json:"repo"`
	PullNumber             int                   `json:"pull_number"`
	BaseSHA                string                `json:"base_sha"`
	HeadSHA                string                `json:"head_sha"`
	LastReviewedSHA        string                `json:"last_reviewed_sha,omitempty"`
	HeadRef                string                `json:"head_ref,omitempty"`
	IsCrossRepository      bool                  `json:"is_cross_repository"`
	Title                  string                `json:"title,omitempty"`
	Description            string                `json:"description,omitempty"`
	CheckoutPath           string                `json:"checkout_path,omitempty"`
	CheckoutLeaseToken     string                `json:"checkout_lease_token,omitempty"`
	CheckoutLeaseExpiresAt string                `json:"checkout_lease_expires_at,omitempty"`
	DevMapSlices           []serve.PRDevMapSlice `json:"devmap_slices,omitempty"`
	InternalReviewSlice    *devmap.SlicePRResult `json:"internal_review_slice,omitempty"`
	BudgetEnvelope         BudgetEnvelope        `json:"budget_envelope"`
	EgressConsent          EgressConsent         `json:"egress_consent"`
	CallbackURL            string                `json:"callback_url,omitempty"`
	DispatchedAt           string                `json:"dispatched_at,omitempty"`
}

// ReviewCompletion is the HMAC-signed completion payload submitted back to
// `gitpulse-relay` (and forwarded to `devcouncil-app`'s `/callbacks/manvi-review`).
type ReviewCompletion struct {
	Schema             string   `json:"schema"`
	JobID              string   `json:"job_id"`
	InstallationID     int64    `json:"installation_id"`
	CheckRunID         int64    `json:"check_run_id"`
	Owner              string   `json:"owner"`
	Repo               string   `json:"repo"`
	PullNumber         int      `json:"pull_number"`
	BaseSHA            string   `json:"base_sha"`
	HeadSHA            string   `json:"head_sha"`
	IncrementalFromSHA string   `json:"incremental_from_sha,omitempty"`
	FilesReviewed      []string `json:"files_reviewed,omitempty"`
	// What the review left out. FilesReviewed names a file whose diff was cut,
	// so without these the server would start the next review from here and the
	// rest of that file would never be read.
	FilesOmitted          []serve.PRFileOmission `json:"files_omitted,omitempty"`
	FilesSkipped          []string               `json:"files_skipped,omitempty"`
	FindingsOverCap       int                    `json:"findings_over_cap,omitempty"`
	ReviewersAtCap        int                    `json:"reviewers_at_cap,omitempty"`
	ReviewRecord          dc.ReviewRecord        `json:"review_record"`
	Summary               string                 `json:"summary,omitempty"`
	VerdictRecommendation string                 `json:"verdict_recommendation,omitempty"`
	Redaction             string                 `json:"redaction,omitempty"`
	Error                 string                 `json:"error,omitempty"`
}

// ComputeRelaySignature computes the canonical HMAC-SHA256 signature matching
// DevCouncil's `prgateapp.ComputeAppServiceSignature`:
//
//	sha256=<hex(HMAC-SHA256(secret, method "\n" path "\n" timestamp "\n" hex(sha256(body))))>
func ComputeRelaySignature(secret, method, path, timestamp string, body []byte) string {
	bodySum := sha256.Sum256(body)
	canonical := method + "\n" + path + "\n" + timestamp + "\n" + hex.EncodeToString(bodySum[:])
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyRelaySignature verifies a canonical HMAC-SHA256 signature in constant time.
func VerifyRelaySignature(secret, method, path, timestamp string, body []byte, sigHeader string) bool {
	if secret == "" || timestamp == "" {
		return false
	}
	expected := ComputeRelaySignature(secret, method, path, timestamp, body)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(sigHeader)))
}

// CheckCredentialIsolation enforces that the Manvi worker process holds zero
// GitHub credentials in its environment.
func CheckCredentialIsolation(getenv func(string) string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, forbidden := range []string{"GITHUB_TOKEN", "GH_TOKEN", "DEVCOUNCIL_APP_PRIVATE_KEY_FILE"} {
		if strings.TrimSpace(getenv(forbidden)) != "" {
			return fmt.Errorf("credential isolation violation: %s must not be set in Manvi worker environment", forbidden)
		}
	}
	return nil
}

// ValidateJob enforces fail-closed invariants on a claimed ReviewJob before
// any LLM call is made.
func ValidateJob(job ReviewJob) error {
	if strings.TrimSpace(job.Owner) == "" || strings.TrimSpace(job.Repo) == "" {
		return errors.New("review job requires owner and repo")
	}
	if !isSHA40(job.BaseSHA) || !isSHA40(job.HeadSHA) {
		return errors.New("review job requires 40-hex base_sha and head_sha")
	}
	if job.BudgetEnvelope.MaxSpendNanoUSD <= 0 {
		return errors.New("review job requires positive budget_envelope.max_spend_nano_usd")
	}
	if strings.TrimSpace(job.BudgetEnvelope.EnvelopeToken) == "" {
		return errors.New("review job requires non-empty budget_envelope.envelope_token")
	}
	if !job.EgressConsent.Approved {
		return errors.New("review job requires egress_consent.approved == true")
	}
	switch strings.TrimSpace(job.EgressConsent.Provider) {
	case serve.PRReviewEndpointAWSBedrock, serve.PRReviewEndpointAnthropicAPI, serve.PRReviewEndpointLoopback:
	default:
		return fmt.Errorf("review job egress_consent.provider %q must be aws_bedrock, anthropic_api, or loopback", job.EgressConsent.Provider)
	}
	return nil
}

// MapSliceToDevMapSlices converts a ReviewJob's pre-mapped DevMapSlices and/or
// raw InternalReviewSlice into `[]serve.PRDevMapSlice` for `PRReviewParams.DevMapSlices`.
func MapSliceToDevMapSlices(job ReviewJob) []serve.PRDevMapSlice {
	if len(job.DevMapSlices) > 0 && job.InternalReviewSlice == nil {
		out := make([]serve.PRDevMapSlice, len(job.DevMapSlices))
		copy(out, job.DevMapSlices)
		return out
	}
	byPath := make(map[string]*serve.PRDevMapSlice)
	ensure := func(path string) *serve.PRDevMapSlice {
		p := strings.TrimSpace(path)
		if p == "" {
			return nil
		}
		if existing, ok := byPath[p]; ok {
			return existing
		}
		entry := &serve.PRDevMapSlice{Path: p}
		byPath[p] = entry
		return entry
	}
	appendSnippet := func(entry *serve.PRDevMapSlice, block string) {
		block = strings.TrimSpace(block)
		if entry == nil || block == "" || len(entry.Snippet) >= maxMappedSnippetBytes {
			return
		}
		sep := ""
		if entry.Snippet != "" {
			sep = "\n\n"
		}
		rem := maxMappedSnippetBytes - len(entry.Snippet) - len(sep)
		if rem <= 0 {
			return
		}
		if len(block) > rem {
			block = block[:rem]
		}
		entry.Snippet += sep + block
	}

	for _, s := range job.DevMapSlices {
		entry := ensure(s.Path)
		if entry == nil {
			continue
		}
		entry.ImpactedSymbols = append(entry.ImpactedSymbols, s.ImpactedSymbols...)
		entry.Callers = append(entry.Callers, s.Callers...)
		entry.AffectedTests = append(entry.AffectedTests, s.AffectedTests...)
		appendSnippet(entry, s.Snippet)
	}

	if slice := job.InternalReviewSlice; slice != nil {
		for _, sym := range slice.Symbols {
			entry := ensure(sym.FilePath)
			if entry == nil {
				continue
			}
			if name := strings.TrimSpace(sym.QualifiedName); name != "" {
				entry.ImpactedSymbols = append(entry.ImpactedSymbols, name)
			}
			appendSnippet(entry, sym.Body)
		}
		for _, hunk := range slice.Hunks {
			entry := ensure(hunk.FilePath)
			if entry == nil {
				continue
			}
			appendSnippet(entry, hunk.Patch)
		}
		for _, caller := range slice.Callers {
			entry := ensure(caller.FilePath)
			if entry == nil {
				continue
			}
			label := strings.TrimSpace(caller.QualifiedName)
			if label == "" {
				label = caller.FilePath
			}
			entry.Callers = append(entry.Callers, label)
		}
	}

	if len(byPath) == 0 {
		return nil
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]serve.PRDevMapSlice, 0, len(paths))
	for _, p := range paths {
		entry := byPath[p]
		entry.ImpactedSymbols = dedupSorted(entry.ImpactedSymbols)
		entry.Callers = dedupSorted(entry.Callers)
		entry.AffectedTests = dedupSorted(entry.AffectedTests)
		out = append(out, *entry)
	}
	return out
}

// RelayQueue abstracts claiming jobs from and submitting completions to `gitpulse-relay`.
type RelayQueue interface {
	ClaimJob(ctx context.Context) (*ReviewJob, bool, error)
	SubmitCompletion(ctx context.Context, completion ReviewCompletion) error
}

// HTTPRelayClient communicates with `gitpulse-relay` over HTTPS (or loopback
// HTTP in tests) using canonical HMAC-SHA256 signatures.
type HTTPRelayClient struct {
	BaseURL      string
	ClaimPath    string
	CompletePath string
	WorkerSecret string
	WorkerID     string
	HTTPClient   *http.Client
	Now          func() time.Time
}

func (c *HTTPRelayClient) resolveEndpoint(path, defaultPath string) (string, string, error) {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return "", "", errors.New("relay URL is not configured")
	}
	if !strings.HasPrefix(base, "https://") && !prgate.IsLoopbackHTTPURL(base) {
		return "", "", errors.New("relay URL must use https://")
	}
	if strings.TrimSpace(c.WorkerSecret) == "" {
		return "", "", errors.New("relay worker HMAC secret is not configured")
	}
	p := strings.TrimSpace(path)
	if p == "" {
		p = defaultPath
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return base + p, p, nil
}

func (c *HTTPRelayClient) doSignedPost(ctx context.Context, endpoint, path string, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ts := strconv.FormatInt(nowFn().Unix(), 10)
	sig := ComputeRelaySignature(strings.TrimSpace(c.WorkerSecret), http.MethodPost, path, ts, payload)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "manvi-review-worker")
	req.Header.Set(HeaderAppTimestamp, ts)
	req.Header.Set(HeaderAppSignature, sig)

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return client.Do(req)
}

// ClaimJob polls `gitpulse-relay` for the next metered review job.
// Returns (nil, false, nil) on HTTP 204 No Content.
func (c *HTTPRelayClient) ClaimJob(ctx context.Context) (*ReviewJob, bool, error) {
	endpoint, path, err := c.resolveEndpoint(c.ClaimPath, DefaultClaimPath)
	if err != nil {
		return nil, false, err
	}
	body, err := json.Marshal(map[string]string{
		"worker_id": strings.TrimSpace(c.WorkerID),
	})
	if err != nil {
		return nil, false, err
	}
	resp, err := c.doSignedPost(ctx, endpoint, path, body)
	if err != nil {
		return nil, false, fmt.Errorf("claim review job: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, false, fmt.Errorf("read claim response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("claim review job failed (HTTP %d)", resp.StatusCode)
	}
	var job ReviewJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, false, fmt.Errorf("decode claimed review job: %w", err)
	}
	return &job, true, nil
}

// SubmitCompletion posts the signed ReviewCompletion back to `gitpulse-relay`.
func (c *HTTPRelayClient) SubmitCompletion(ctx context.Context, completion ReviewCompletion) error {
	endpoint, path, err := c.resolveEndpoint(c.CompletePath, DefaultCompletePath)
	if err != nil {
		return err
	}
	if completion.Schema == "" {
		completion.Schema = ReviewCallbackSchema
	}
	payload, err := json.Marshal(completion)
	if err != nil {
		return fmt.Errorf("marshal review completion: %w", err)
	}
	resp, err := c.doSignedPost(ctx, endpoint, path, payload)
	if err != nil {
		return fmt.Errorf("submit review completion: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &RelayStatusError{
			Op:         "submit review completion",
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	return nil
}

// CheckoutPreparer prepares a read-only checkout directory for a ReviewJob
// without using GitHub installation tokens (e.g. from a pre-staged workspace
// or read-only mirror).
type CheckoutPreparer func(ctx context.Context, job ReviewJob) (checkoutPath string, cleanup func(), err error)

// WorkerConfig configures a dedicated Manvi PR review worker.
type WorkerConfig struct {
	Queue           RelayQueue
	Module          *serve.PRReviewModule
	PrepareCheckout CheckoutPreparer
	PollInterval    time.Duration
	ReviewTimeout   time.Duration
	Cleanup         func()
	// Logf receives one line for each relay failure the worker retries, gives
	// up on, or would otherwise pass over. Nil is log.Printf.
	Logf func(format string, args ...any)
}

// Worker claims metered `work.review.pr` jobs from `gitpulse-relay`, runs
// `serve.PRReviewModule.RunPRReview` with strict read-only, budget, egress,
// and `dcredact` invariants, and submits signed completions back to the relay.
type Worker struct {
	cfg       WorkerConfig
	closeOnce sync.Once
}

// Close releases resources owned by the worker (such as WarmDevmapPool and
// helper clients). It is safe to call more than once.
func (w *Worker) Close() error {
	if w == nil {
		return nil
	}
	w.closeOnce.Do(func() {
		if w.cfg.Cleanup != nil {
			w.cfg.Cleanup()
		}
	})
	return nil
}

// Module returns the worker's configured PRReviewModule.
func (w *Worker) Module() *serve.PRReviewModule {
	if w == nil {
		return nil
	}
	return w.cfg.Module
}

// HasCheckoutPreparer reports whether the worker has a CheckoutPreparer wired.
func (w *Worker) HasCheckoutPreparer() bool {
	return w != nil && w.cfg.PrepareCheckout != nil
}

// NewWorker validates WorkerConfig and enforces mandatory security invariants
// on the underlying `serve.PRReviewModule` (pinned `dcredact`, no builtin
// redaction fallback, no verification command execution, 20m review timeout).
func NewWorker(cfg WorkerConfig) (*Worker, error) {
	if cfg.Module == nil {
		return nil, errors.New("PRReviewModule is required")
	}
	if strings.TrimSpace(cfg.Module.Deps.RedactBinary) == "" && cfg.Module.Deps.RedactScrubber == nil {
		return nil, errors.New("pinned dcredact binary is required for Manvi relay worker (fail-closed)")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.ReviewTimeout <= 0 {
		cfg.ReviewTimeout = DefaultReviewTimeout
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}

	// Enforce immutable security invariants on PRReviewModule.Deps:
	//   - Fail-closed pinned dcredact redaction (no builtin fallback).
	//   - Never execute untrusted repository tests or required checks.
	//   - 20m review budget isolated from deterministic pr-gate (5m).
	cfg.Module.Deps.RequireRedactBinary = true
	cfg.Module.Deps.AllowBuiltinRedaction = false
	cfg.Module.Deps.AllowVerificationExec = false
	cfg.Module.Deps.Timeout = cfg.ReviewTimeout

	return &Worker{cfg: cfg}, nil
}

// BuildPRReviewParams maps a validated ReviewJob into `serve.PRReviewParams`
// while enforcing untrusted PR safety (`RunAffectedTests: false`,
// `RequiredChecks: nil`, `AutoFix: nil`).
func BuildPRReviewParams(job ReviewJob, checkoutPath string) serve.PRReviewParams {
	runTests := false
	lastReviewedSHA := strings.TrimSpace(job.LastReviewedSHA)
	if !isSHA40(lastReviewedSHA) {
		lastReviewedSHA = ""
	}
	return serve.PRReviewParams{
		CheckoutPath:    checkoutPath,
		BaseSHA:         job.BaseSHA,
		HeadSHA:         job.HeadSHA,
		LastReviewedSHA: lastReviewedSHA,
		Repository:      job.Owner + "/" + job.Repo,
		PullNumber:      job.PullNumber,
		Title:           job.Title,
		Description:     job.Description,
		DevMapSlices:    MapSliceToDevMapSlices(job),
		BudgetEnvelope: serve.PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: job.BudgetEnvelope.MaxSpendNanoUSD,
			RunID:           job.BudgetEnvelope.RunID,
			EnvelopeToken:   job.BudgetEnvelope.EnvelopeToken,
		},
		EgressConsent: &serve.PRReviewEgressConsent{
			Approved: job.EgressConsent.Approved,
			Provider: strings.TrimSpace(job.EgressConsent.Provider),
		},
		RunAffectedTests: &runTests,
		RequiredChecks:   nil,
		AutoFix:          nil,
	}
}

// ExecuteJob validates job, prepares the read-only checkout, executes
// `work.review.pr`, and constructs the ReviewCompletion containing the signed
// `dc.ReviewRecord`.
func (w *Worker) ExecuteJob(ctx context.Context, job ReviewJob) ReviewCompletion {
	comp := ReviewCompletion{
		Schema:         ReviewCallbackSchema,
		JobID:          job.JobID,
		InstallationID: job.InstallationID,
		CheckRunID:     job.CheckRunID,
		Owner:          job.Owner,
		Repo:           job.Repo,
		PullNumber:     job.PullNumber,
		BaseSHA:        job.BaseSHA,
		HeadSHA:        job.HeadSHA,
	}

	if err := ValidateJob(job); err != nil {
		comp.Error = err.Error()
		return comp
	}

	// A worker that prepares its own checkout never reviews a path the relay
	// names: checkout_path is relay input, and honouring it would let a job
	// point the review (and the excerpts it sends to the model) at any
	// directory on this host. Only a worker with no preparer falls back to it.
	checkoutPath := strings.TrimSpace(job.CheckoutPath)
	var cleanup func()
	if w.cfg.PrepareCheckout != nil {
		// Fetching an untrusted repository is bounded like the review itself,
		// so a stalled remote cannot hold the worker (and its claim) forever.
		prepCtx, prepCancel := context.WithTimeout(ctx, w.cfg.ReviewTimeout)
		p, fn, err := w.cfg.PrepareCheckout(prepCtx, job)
		prepCancel()
		if err != nil {
			comp.Error = fmt.Sprintf("prepare checkout: %v", err)
			return comp
		}
		checkoutPath = p
		cleanup = fn
	}
	if cleanup != nil {
		defer cleanup()
	}
	if checkoutPath == "" {
		comp.Error = "review job has no checkout_path and no CheckoutPreparer is configured"
		return comp
	}

	reviewCtx, cancel := context.WithTimeout(ctx, w.cfg.ReviewTimeout)
	defer cancel()

	params := BuildPRReviewParams(job, checkoutPath)
	// Building the DevMap index writes into the checkout, so it is asked for
	// only in one this worker prepared. Without a preparer the path came from
	// the relay, and a build would write into a directory the relay chose.
	params.RefreshDevMapIndex = w.cfg.PrepareCheckout != nil
	res, reviewErr := w.cfg.Module.RunPRReview(reviewCtx, params)
	if reviewErr != nil {
		comp.Error = reviewErr.Message
		return comp
	}

	comp.ReviewRecord = res.ReviewRecord
	comp.IncrementalFromSHA = res.IncrementalFromSHA
	comp.FilesReviewed = res.FilesReviewed
	comp.FilesOmitted, comp.FilesSkipped = res.FilesOmitted, res.FilesSkipped
	comp.FindingsOverCap, comp.ReviewersAtCap = res.FindingsOverCap, res.ReviewersAtCap
	comp.Summary = res.Summary
	comp.Redaction = res.Redaction
	if res.Verdict != nil {
		comp.VerdictRecommendation = res.Verdict.Recommendation
	}
	if comp.Redaction != "dcredact" {
		comp.Error = fmt.Sprintf("expected dcredact redaction, got %q", comp.Redaction)
	}
	return comp
}

// ProcessOne claims at most one job from the relay queue, executes
// `work.review.pr`, and submits the completion, retrying a relay that may
// recover. Returns (true, nil) if a job was processed, or (false, nil) if the
// queue was empty. Cancelling ctx stops the review but not the submission.
func (w *Worker) ProcessOne(ctx context.Context) (bool, error) {
	if w.cfg.Queue == nil {
		return false, errors.New("relay queue is not configured")
	}
	job, ok, err := w.cfg.Queue.ClaimJob(ctx)
	if err != nil || !ok || job == nil {
		return false, err
	}
	comp := w.ExecuteJob(ctx, *job)
	return true, w.submitCompletion(ctx, comp)
}

// Run polls `gitpulse-relay` until ctx is cancelled. A job in hand then still
// has its completion submitted before Run returns, within submitDeadline.
func (w *Worker) Run(ctx context.Context) error {
	lastClaimErr := ""
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		processed, err := w.ProcessOne(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// submitCompletion logs its own failures. A failed claim repeats
			// every poll while the relay is down, so it is logged when it changes.
			if !processed && err.Error() != lastClaimErr {
				lastClaimErr = err.Error()
				w.cfg.Logf("claim from the relay failed, still polling: %v", err)
			}
			// Back off briefly on transient relay errors.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(w.cfg.PollInterval):
			}
			continue
		}
		lastClaimErr = ""
		if processed {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(w.cfg.PollInterval):
		}
	}
}

func isSHA40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func dedupSorted(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; !ok {
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// ValidateCallbackURL verifies that an optional callback URL uses HTTPS (or
// loopback HTTP in tests).
func ValidateCallbackURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid callback URL %q", raw)
	}
	if u.Scheme == "https" || prgate.IsLoopbackHTTPURL(raw) {
		return nil
	}
	return fmt.Errorf("callback URL %q must use https://", raw)
}
