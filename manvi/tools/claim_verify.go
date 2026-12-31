package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	// ClaimVerifyEnvVar is the opt-in environment variable that enables
	// experimental claim verification (pre-execution probes, HMAC-signed
	// receipts, and advisory turn-end prose verification). It is default-off.
	ClaimVerifyEnvVar = "MANVI_EXP_CLAIM_VERIFY"

	// maxProbeFileBytes bounds file reads during pre-execution workspace
	// probing so large files never cause memory or latency spikes.
	maxProbeFileBytes = 4 << 20

	// DefaultMaxProbesPerTurn bounds the number of pre-execution probe findings
	// retained in memory for a single turn before oldest entries are evicted.
	DefaultMaxProbesPerTurn = 512

	// DefaultMaxReceiptsPerTurn bounds the number of HMAC-signed tool receipts
	// retained in memory for a single turn before oldest entries are evicted.
	DefaultMaxReceiptsPerTurn = 512

	// Claim violation categories reported by VerifyClaims.
	ViolationFabricatedCall = "fabricated_call"
	ViolationCountMismatch  = "count_mismatch"
	ViolationFalseAbsence   = "false_absence"
	ViolationMismatchedEdit = "mismatched_edit"
	ViolationForgedReceipt  = "forged_receipt"

	// Pre-execute workspace predicate kinds.
	PredicatePathExists     = "path_exists"
	PredicateExpectedDigest = "expected_digest"
	PredicateLineBounds     = "line_bounds"
	PredicateSymbolPresent  = "symbol_present"
)

// sameTool reports whether two names mean one tool. The shell tool is
// devcouncil_exec_command; prose and the replay corpora also call it
// devcouncil_exec.
func sameTool(a, b string) bool {
	return strings.TrimSuffix(a, "_command") == strings.TrimSuffix(b, "_command")
}

// ClaimVerifyEnabled reports whether MANVI_EXP_CLAIM_VERIFY is explicitly
// enabled in the process environment. Claim verification is default-off while
// the claim-verification study remains in iterate status.
func ClaimVerifyEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(ClaimVerifyEnvVar)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ProbeFinding records one deterministic pre-execution workspace predicate
// evaluation on the tools/pre-execute waterfall (arXiv:2610.32648).
type ProbeFinding struct {
	Sequence   int    `json:"sequence"`
	CallID     string `json:"call_id,omitempty"`
	ToolName   string `json:"tool_name"`
	Predicate  string `json:"predicate"`
	Path       string `json:"path,omitempty"`
	Passed     bool   `json:"passed"`
	Reason     string `json:"reason,omitempty"`
	DurationNS int64  `json:"duration_ns"`
}

// ToolReceipt is a per-session HMAC-SHA256 signed record of a single tool
// execution issued on the tools/post-execute waterfall (arXiv:2603.10060).
type ToolReceipt struct {
	Sequence     int      `json:"sequence"`
	CallID       string   `json:"call_id,omitempty"`
	ToolName     string   `json:"tool_name"`
	ArgsDigest   string   `json:"args_digest"`
	TargetPath   string   `json:"target_path,omitempty"`
	ExitStatus   string   `json:"exit_status"`
	ExitCode     int      `json:"exit_code"`
	IsError      bool     `json:"is_error"`
	Blocked      bool     `json:"blocked"`
	OutputDigest string   `json:"output_digest"`
	Wrote        []string `json:"wrote,omitempty"`
	DurationNS   int64    `json:"duration_ns"`
	Signature    string   `json:"signature"`
}

// AgentClaim represents one structured claim extracted from an agent's final
// response to be cross-checked against verified HMAC tool receipts and
// pre-execution workspace probe findings.
type AgentClaim struct {
	// Kind is one of:
	//   - "tool_call": claims a tool (and optional path/args) was invoked
	//   - "file_edit": claims a file was created/modified/deleted
	//   - "call_count": claims a specific count of invocations for ToolName (or Path)
	//   - "absence": claims a tool was NOT called, a file was NOT modified, or NO errors occurred
	//   - "edit_digest": claims a file's post-edit content digest or output digest
	Kind string `json:"kind"`
	// ToolName names the claimed tool (optional for file_edit/absence claims).
	ToolName string `json:"tool_name,omitempty"`
	// Path names the claimed workspace-relative file path (optional).
	Path string `json:"path,omitempty"`
	// ExpectedCount is used by "call_count" claims.
	ExpectedCount int `json:"expected_count,omitempty"`
	// ExpectedDigest is used by "edit_digest" claims (hex SHA-256).
	ExpectedDigest string `json:"expected_digest,omitempty"`
	// ExpectNoErrors, when true on an "absence" claim, asserts that no tool
	// execution returned an error.
	ExpectNoErrors bool `json:"expect_no_errors,omitempty"`
	// Args, when non-empty on a "tool_call" claim, requires a receipt matching
	// the canonicalized arguments digest.
	Args json.RawMessage `json:"args,omitempty"`
}

// ClaimViolation describes one discrepancy detected between agent claims,
// pre-execution workspace probes, and verified HMAC tool receipts.
type ClaimViolation struct {
	Category string `json:"category"`
	ToolName string `json:"tool_name,omitempty"`
	Path     string `json:"path,omitempty"`
	Detail   string `json:"detail"`
}

// ClaimVerifyReport is the structured advisory telemetry emitted by
// ClaimVerifier. It is strictly observational and never alters blocking
// verification outcomes.
type ClaimVerifyReport struct {
	AdvisoryOnly    bool             `json:"advisory_only"`
	FlagName        string           `json:"flag_name,omitempty"`
	ProbeCount      int              `json:"probe_count"`
	ProbeFailed     int              `json:"probe_failed"`
	ReceiptCount    int              `json:"receipt_count"`
	ClaimCount      int              `json:"claim_count"`
	Truncated       bool             `json:"truncated,omitempty"`
	DroppedProbes   int              `json:"dropped_probes,omitempty"`
	DroppedReceipts int              `json:"dropped_receipts,omitempty"`
	Flagged         bool             `json:"flagged"`
	Violations      []ClaimViolation `json:"violations"`
	Probes          []ProbeFinding   `json:"probes,omitempty"`
	Receipts        []ToolReceipt    `json:"receipts,omitempty"`
}

// ClaimVerifier holds per-session state for the experimental StateMirror
// pre-execution workspace probe and NabaOS HMAC tool receipt recorder.
//
// Security impact: uses an ephemeral 32-byte per-session HMAC-SHA256 key
// generated in memory via crypto/rand. Used strictly for local receipt
// integrity verification within the session; makes no authentication,
// authorization, billing, or rate-limit changes.
type ClaimVerifier struct {
	workspaceRoot string
	hmacKey       [32]byte

	mu              sync.Mutex
	seq             int
	maxProbes       int
	maxReceipts     int
	droppedProbes   int
	droppedReceipts int
	probes          []ProbeFinding
	receipts        []ToolReceipt
	telemetrySink   func(ClaimVerifyReport)
}

// NewClaimVerifier constructs a per-session ClaimVerifier rooted at
// workspaceRoot with a fresh ephemeral 32-byte HMAC-SHA256 key.
func NewClaimVerifier(workspaceRoot string) (*ClaimVerifier, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, fmt.Errorf("tools: claim verify key generation: %w", err)
	}
	cleanRoot := ""
	if strings.TrimSpace(workspaceRoot) != "" {
		if abs, err := filepath.Abs(workspaceRoot); err == nil {
			cleanRoot = abs
		} else {
			cleanRoot = filepath.Clean(workspaceRoot)
		}
	}
	return &ClaimVerifier{
		workspaceRoot: cleanRoot,
		hmacKey:       key,
		maxProbes:     DefaultMaxProbesPerTurn,
		maxReceipts:   DefaultMaxReceiptsPerTurn,
	}, nil
}

// WorkspaceRoot returns the cleaned workspace root configured for this
// ClaimVerifier, or empty if none was set.
func (cv *ClaimVerifier) WorkspaceRoot() string {
	if cv == nil {
		return ""
	}
	return cv.workspaceRoot
}

type claimVerifierCtxKey struct{}

type claimVerifierBinding struct {
	cv *ClaimVerifier
}

// WithClaimVerifier binds cv to ctx so PreExecute and PostExecute bus listeners
// route probes and receipts for calls executed under ctx to cv rather than the
// root registry's verifier. Passing a nil cv explicitly suppresses fallback to
// the root verifier for calls under ctx.
func WithClaimVerifier(ctx context.Context, cv *ClaimVerifier) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, claimVerifierCtxKey{}, claimVerifierBinding{cv: cv})
}

// ClaimVerifierFromContext returns the ClaimVerifier bound to ctx via
// WithClaimVerifier, or nil if none was bound.
func ClaimVerifierFromContext(ctx context.Context) *ClaimVerifier {
	cv, _ := claimVerifierFromContextBound(ctx)
	return cv
}

func claimVerifierFromContextBound(ctx context.Context) (*ClaimVerifier, bool) {
	if ctx == nil {
		return nil, false
	}
	b, ok := ctx.Value(claimVerifierCtxKey{}).(claimVerifierBinding)
	if !ok {
		return nil, false
	}
	return b.cv, true
}

// claimVerifyContext derives the context passed to PreExecute and PostExecute
// bus waterfalls. If ctx already carries an explicit WithClaimVerifier binding,
// it is preserved unchanged. Otherwise, a registry with an attached verifier
// binds that verifier, and a derived child registry with no verifier binds nil
// so detached or background tool calls never fall back to mutating the parent
// registry's verifier.
func (r *Registry) claimVerifyContext(ctx context.Context) context.Context {
	if _, bound := claimVerifierFromContextBound(ctx); bound {
		return ctx
	}
	r.mu.RLock()
	cv := r.claimVerifier
	derived := r.derived
	r.mu.RUnlock()
	if cv != nil {
		return WithClaimVerifier(ctx, cv)
	}
	if derived {
		return WithClaimVerifier(ctx, nil)
	}
	return ctx
}

// SetBufferCaps configures the per-turn ring-buffer capacities for retained
// pre-execution probes and HMAC-signed tool receipts. Non-positive values fall
// back to DefaultMaxProbesPerTurn and DefaultMaxReceiptsPerTurn. If existing
// turn buffers exceed the new caps, oldest entries are evicted and counted in
// the truncation drop counters.
func (cv *ClaimVerifier) SetBufferCaps(maxProbes, maxReceipts int) {
	if maxProbes <= 0 {
		maxProbes = DefaultMaxProbesPerTurn
	}
	if maxReceipts <= 0 {
		maxReceipts = DefaultMaxReceiptsPerTurn
	}
	cv.mu.Lock()
	defer cv.mu.Unlock()
	cv.maxProbes = maxProbes
	cv.maxReceipts = maxReceipts
	if len(cv.probes) > maxProbes {
		evicted := len(cv.probes) - maxProbes
		trimmed := make([]ProbeFinding, maxProbes)
		copy(trimmed, cv.probes[evicted:])
		cv.probes = trimmed
		cv.droppedProbes += evicted
	}
	if len(cv.receipts) > maxReceipts {
		evicted := len(cv.receipts) - maxReceipts
		trimmed := make([]ToolReceipt, maxReceipts)
		copy(trimmed, cv.receipts[evicted:])
		cv.receipts = trimmed
		cv.droppedReceipts += evicted
	}
}

// ResetTurn clears per-turn probe findings, tool receipts, and truncation drop
// counters so memory stays bounded across multi-turn sessions. The ephemeral
// session HMAC key, sequence counter, buffer caps, and telemetry sink remain
// intact.
func (cv *ClaimVerifier) ResetTurn() {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	cv.probes = nil
	cv.receipts = nil
	cv.droppedProbes = 0
	cv.droppedReceipts = 0
}

// SetTelemetrySink registers an optional callback invoked with structured
// advisory telemetry reports whenever VerifyClaims runs.
func (cv *ClaimVerifier) SetTelemetrySink(fn func(ClaimVerifyReport)) {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	cv.telemetrySink = fn
}

// Probes returns a snapshot copy of all recorded pre-execution probe findings.
func (cv *ClaimVerifier) Probes() []ProbeFinding {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	out := make([]ProbeFinding, len(cv.probes))
	copy(out, cv.probes)
	return out
}

// Receipts returns a snapshot copy of all recorded HMAC-signed tool receipts.
func (cv *ClaimVerifier) Receipts() []ToolReceipt {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	out := make([]ToolReceipt, len(cv.receipts))
	copy(out, cv.receipts)
	return out
}

// EnableClaimVerify attaches the deterministic pre-execution workspace state
// probe (StateMirror, arXiv:2610.32648) on tools/pre-execute and per-session
// HMAC-SHA256 tool receipt recorder (NabaOS, arXiv:2603.10060) on
// tools/post-execute.
//
// Advisory only: findings and verification reports are emitted as structured
// advisory telemetry and never mutate tool execution results or blocking
// work.verify.task verdicts.
//
// Calling EnableClaimVerify more than once on the same registry returns the
// existing ClaimVerifier without registering duplicate listeners.
func (r *Registry) EnableClaimVerify(workspaceRoot string) (*ClaimVerifier, error) {
	r.mu.Lock()
	if r.claimVerifier != nil {
		cv := r.claimVerifier
		r.mu.Unlock()
		return cv, nil
	}
	b := r.bus
	r.mu.Unlock()

	if b == nil {
		return nil, nil
	}
	cv, err := NewClaimVerifier(workspaceRoot)
	if err != nil {
		return nil, err
	}

	disposePre, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		target, bound := claimVerifierFromContextBound(e.Ctx)
		if !bound {
			target = cv
		}
		if target != nil {
			target.probePreExecute(e.Call)
		}
		// Strictly advisory: never set e.Decided or mutate e.Call.
		return next(e)
	})
	if err != nil {
		return nil, err
	}
	_, err = bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		out := next(e)
		// Strictly advisory: record signed receipt without mutating out.Result.
		target, bound := claimVerifierFromContextBound(out.Ctx)
		if !bound {
			target = cv
		}
		if target != nil {
			target.recordPostExecute(out.Call, out.Result)
		}
		return out
	})
	if err != nil {
		_ = disposePre()
		return nil, err
	}

	r.mu.Lock()
	r.claimVerifier = cv
	r.mu.Unlock()
	return cv, nil
}

// SetClaimVerifier binds an existing ClaimVerifier to this registry without
// registering additional bus listeners. Intended for derived child registries
// sharing an event bus where EnableClaimVerify already registered listeners.
func (r *Registry) SetClaimVerifier(cv *ClaimVerifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claimVerifier = cv
}

// ClaimVerifier returns the active ClaimVerifier for this registry, or nil if
// EnableClaimVerify was not called.
func (r *Registry) ClaimVerifier() *ClaimVerifier {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.claimVerifier
}

type probeArgs struct {
	Path           string `json:"path"`
	FilePath       string `json:"file_path"`
	TargetPath     string `json:"target_path"`
	ExpectedSHA256 string `json:"expected_sha256"`
	ExpectedDigest string `json:"expected_digest"`
	StartLine      int    `json:"start_line"`
	EndLine        int    `json:"end_line"`
	Line           int    `json:"line"`
	Offset         int    `json:"offset"`
	Limit          int    `json:"limit"`
	Symbol         string `json:"symbol"`
	OldText        string `json:"old_text"`
	OldString      string `json:"old_string"`
	Create         bool   `json:"create"`
}

func (p probeArgs) resolvedPath() string {
	for _, cand := range []string{p.Path, p.FilePath, p.TargetPath} {
		if s := strings.TrimSpace(cand); s != "" {
			return s
		}
	}
	return ""
}

func (p probeArgs) resolvedDigest() string {
	for _, cand := range []string{p.ExpectedSHA256, p.ExpectedDigest} {
		if s := strings.TrimSpace(cand); s != "" {
			return strings.ToLower(s)
		}
	}
	return ""
}

func (p probeArgs) resolvedAnchor() string {
	for _, cand := range []string{p.Symbol, p.OldText, p.OldString} {
		if s := strings.TrimSpace(cand); s != "" {
			return s
		}
	}
	return ""
}

// toolRequiresExistingPath reports whether a tool call expects its target path
// to exist prior to execution.
func toolRequiresExistingPath(toolName string, args probeArgs) bool {
	if args.Create {
		return false
	}
	lower := strings.ToLower(toolName)
	if strings.Contains(lower, "write_file") || strings.Contains(lower, "create_file") {
		// Creating a new file is valid when no digest/line/symbol precondition is asserted.
		return args.resolvedDigest() != "" || args.StartLine > 0 || args.EndLine > 0 || args.Line > 0 || args.resolvedAnchor() != ""
	}
	for _, kw := range []string{"read", "patch", "edit", "replace", "delete", "remove", "inspect", "diff", "symbol", "outline"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// resolveWorkspacePath safely resolves rawPath inside workspaceRoot. Returns
// ("", "", false) when workspaceRoot is unset or rawPath escapes workspaceRoot.
func (cv *ClaimVerifier) resolveWorkspacePath(rawPath string) (absPath, relSlash string, ok bool) {
	if cv.workspaceRoot == "" || strings.TrimSpace(rawPath) == "" {
		return "", "", false
	}
	cleaned := filepath.Clean(rawPath)
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = cleaned
	} else {
		candidate = filepath.Join(cv.workspaceRoot, cleaned)
	}
	rel, err := filepath.Rel(cv.workspaceRoot, candidate)
	if err != nil {
		return "", "", false
	}
	relSlash = filepath.ToSlash(filepath.Clean(rel))
	if relSlash == ".." || strings.HasPrefix(relSlash, "../") || strings.HasPrefix(relSlash, "/") {
		return "", "", false
	}
	return candidate, relSlash, true
}

// probePreExecute evaluates deterministic workspace predicates for call before
// tool execution and appends structured ProbeFinding entries.
func (cv *ClaimVerifier) probePreExecute(call Call) {
	if cv.workspaceRoot == "" || len(call.Arguments) == 0 {
		return
	}
	var args probeArgs
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return
	}
	rawPath := args.resolvedPath()
	if rawPath == "" {
		return
	}

	start := time.Now()
	absPath, relPath, safe := cv.resolveWorkspacePath(rawPath)
	if !safe {
		cv.appendProbe(ProbeFinding{
			CallID:     string(call.ID),
			ToolName:   call.Name,
			Predicate:  PredicatePathExists,
			Path:       rawPath,
			Passed:     false,
			Reason:     "target path escapes workspace root",
			DurationNS: time.Since(start).Nanoseconds(),
		})
		return
	}

	mustExist := toolRequiresExistingPath(call.Name, args)
	info, statErr := os.Stat(absPath)
	exists := statErr == nil

	if mustExist {
		finding := ProbeFinding{
			CallID:     string(call.ID),
			ToolName:   call.Name,
			Predicate:  PredicatePathExists,
			Path:       relPath,
			Passed:     exists,
			DurationNS: time.Since(start).Nanoseconds(),
		}
		if !exists {
			finding.Reason = fmt.Sprintf("target path %q does not exist before execution", relPath)
		}
		cv.appendProbe(finding)
		if !exists {
			return
		}
	}
	if !exists || info.IsDir() {
		return
	}

	wantDigest := args.resolvedDigest()
	wantAnchor := args.resolvedAnchor()
	wantLineBounds := args.StartLine > 0 || args.EndLine > 0 || args.Line > 0 || args.Offset > 0
	if wantDigest == "" && wantAnchor == "" && !wantLineBounds {
		return
	}
	if info.Size() > maxProbeFileBytes {
		return
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return
	}

	if wantDigest != "" {
		t0 := time.Now()
		sum := sha256.Sum256(data)
		actual := hex.EncodeToString(sum[:])
		passed := actual == wantDigest
		reason := ""
		if !passed {
			reason = fmt.Sprintf("file digest mismatch for %q: expected %s, actual %s", relPath, wantDigest, actual)
		}
		cv.appendProbe(ProbeFinding{
			CallID:     string(call.ID),
			ToolName:   call.Name,
			Predicate:  PredicateExpectedDigest,
			Path:       relPath,
			Passed:     passed,
			Reason:     reason,
			DurationNS: time.Since(t0).Nanoseconds(),
		})
	}

	if wantLineBounds {
		t0 := time.Now()
		totalLines := countFileLines(data)
		passed := true
		reason := ""
		switch {
		case args.StartLine > 0 && args.EndLine > 0 && args.StartLine > args.EndLine:
			passed = false
			reason = fmt.Sprintf("invalid line range %d..%d for %q", args.StartLine, args.EndLine, relPath)
		case args.StartLine > totalLines:
			passed = false
			reason = fmt.Sprintf("start_line %d exceeds line count %d of %q", args.StartLine, totalLines, relPath)
		case args.EndLine > totalLines:
			passed = false
			reason = fmt.Sprintf("end_line %d exceeds line count %d of %q", args.EndLine, totalLines, relPath)
		case args.Line > totalLines:
			passed = false
			reason = fmt.Sprintf("line %d exceeds line count %d of %q", args.Line, totalLines, relPath)
		case args.Offset > totalLines:
			passed = false
			reason = fmt.Sprintf("offset %d exceeds line count %d of %q", args.Offset, totalLines, relPath)
		}
		cv.appendProbe(ProbeFinding{
			CallID:     string(call.ID),
			ToolName:   call.Name,
			Predicate:  PredicateLineBounds,
			Path:       relPath,
			Passed:     passed,
			Reason:     reason,
			DurationNS: time.Since(t0).Nanoseconds(),
		})
	}

	if wantAnchor != "" {
		t0 := time.Now()
		passed := bytes.Contains(data, []byte(wantAnchor))
		reason := ""
		if !passed {
			reason = fmt.Sprintf("expected symbol/anchor not found in %q", relPath)
		}
		cv.appendProbe(ProbeFinding{
			CallID:     string(call.ID),
			ToolName:   call.Name,
			Predicate:  PredicateSymbolPresent,
			Path:       relPath,
			Passed:     passed,
			Reason:     reason,
			DurationNS: time.Since(t0).Nanoseconds(),
		})
	}
}

func countFileLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func (cv *ClaimVerifier) appendProbe(f ProbeFinding) {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	cv.seq++
	f.Sequence = cv.seq
	capLimit := cv.maxProbes
	if capLimit <= 0 {
		capLimit = DefaultMaxProbesPerTurn
	}
	if len(cv.probes) >= capLimit {
		copy(cv.probes, cv.probes[1:])
		cv.probes[len(cv.probes)-1] = f
		cv.droppedProbes++
		return
	}
	cv.probes = append(cv.probes, f)
}

// recordPostExecute creates and HMAC-signs a ToolReceipt for a completed tool
// call on the tools/post-execute waterfall.
func (cv *ClaimVerifier) recordPostExecute(call Call, res Result) ToolReceipt {
	start := time.Now()

	argsDigest := CanonicalJSONDigest(call.Arguments)
	outputDigest := resultOutputDigest(res)
	exitStatus, exitCode := classifyResultExit(res)

	targetPath := ""
	if len(call.Arguments) > 0 {
		var args probeArgs
		if err := json.Unmarshal(call.Arguments, &args); err == nil {
			if raw := args.resolvedPath(); raw != "" {
				if _, rel, ok := cv.resolveWorkspacePath(raw); ok {
					targetPath = rel
				} else {
					targetPath = filepath.ToSlash(filepath.Clean(raw))
				}
			}
		}
	}

	var wrote []string
	if len(res.Wrote) > 0 {
		wrote = make([]string, 0, len(res.Wrote))
		for _, p := range res.Wrote {
			p = strings.TrimSpace(p)
			if p != "" {
				wrote = append(wrote, filepath.ToSlash(filepath.Clean(p)))
			}
		}
		sort.Strings(wrote)
	}

	cv.mu.Lock()
	cv.seq++
	seq := cv.seq
	receipt := ToolReceipt{
		Sequence:     seq,
		CallID:       string(call.ID),
		ToolName:     call.Name,
		ArgsDigest:   argsDigest,
		TargetPath:   targetPath,
		ExitStatus:   exitStatus,
		ExitCode:     exitCode,
		IsError:      res.IsError,
		Blocked:      res.Blocked,
		OutputDigest: outputDigest,
		Wrote:        wrote,
		DurationNS:   time.Since(start).Nanoseconds(),
	}
	receipt.Signature = cv.signReceipt(receipt)
	capLimit := cv.maxReceipts
	if capLimit <= 0 {
		capLimit = DefaultMaxReceiptsPerTurn
	}
	if len(cv.receipts) >= capLimit {
		copy(cv.receipts, cv.receipts[1:])
		cv.receipts[len(cv.receipts)-1] = receipt
		cv.droppedReceipts++
	} else {
		cv.receipts = append(cv.receipts, receipt)
	}
	cv.mu.Unlock()
	return receipt
}

// CanonicalJSONDigest returns the lowercase hex SHA-256 digest of raw after
// canonicalizing JSON (recursively sorting object keys and removing insignifant
// whitespace). If raw is empty, it hashes "{}". If raw is not valid JSON, it
// hashes the trimmed raw bytes deterministically.
func CanonicalJSONDigest(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		sum := sha256.Sum256([]byte("{}"))
		return hex.EncodeToString(sum[:])
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		sum := sha256.Sum256(trimmed)
		return hex.EncodeToString(sum[:])
	}
	canon, err := marshalCanonicalJSON(v)
	if err != nil {
		sum := sha256.Sum256(trimmed)
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

func marshalCanonicalJSON(v any) ([]byte, error) {
	// encoding/json.Marshal sorts map[string]any keys lexicographically and
	// emits compact JSON with no insignificant whitespace.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func resultOutputDigest(res Result) string {
	h := sha256.New()
	if res.Text != "" {
		h.Write([]byte("text:"))
		h.Write([]byte(res.Text))
	}
	for _, block := range res.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			h.Write([]byte("block:text:"))
			h.Write([]byte(b.Text))
		case llm.ImageBlock:
			h.Write([]byte("block:image:"))
			h.Write([]byte(b.MediaType))
			h.Write([]byte(":"))
			h.Write(b.Data)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func classifyResultExit(res Result) (status string, code int) {
	switch {
	case res.CancelledBeforeRun:
		return "cancelled", 1
	case res.Blocked:
		return "blocked", 1
	case res.IsError:
		// Attempt to extract structured exit_code from JSON result if present.
		if parsed, ok := extractExitCode(res.Text); ok && parsed != 0 {
			return "error", parsed
		}
		return "error", 1
	default:
		if parsed, ok := extractExitCode(res.Text); ok && parsed != 0 {
			return "error", parsed
		}
		return "ok", 0
	}
}

func extractExitCode(text string) (int, bool) {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return 0, false
	}
	var obj struct {
		ExitCode *int `json:"exit_code"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj.ExitCode == nil {
		return 0, false
	}
	return *obj.ExitCode, true
}

func receiptSigningPayload(r ToolReceipt) []byte {
	var b strings.Builder
	b.Grow(256)
	b.WriteString("manvi-receipt-v1\n")
	b.WriteString(strconv.Itoa(r.Sequence))
	b.WriteByte('\n')
	b.WriteString(r.CallID)
	b.WriteByte('\n')
	b.WriteString(r.ToolName)
	b.WriteByte('\n')
	b.WriteString(r.ArgsDigest)
	b.WriteByte('\n')
	b.WriteString(r.TargetPath)
	b.WriteByte('\n')
	b.WriteString(r.ExitStatus)
	b.WriteByte('\n')
	b.WriteString(strconv.Itoa(r.ExitCode))
	b.WriteByte('\n')
	b.WriteString(strconv.FormatBool(r.IsError))
	b.WriteByte('\n')
	b.WriteString(strconv.FormatBool(r.Blocked))
	b.WriteByte('\n')
	b.WriteString(r.OutputDigest)
	b.WriteByte('\n')
	b.WriteString(strings.Join(r.Wrote, ","))
	return []byte(b.String())
}

func (cv *ClaimVerifier) signReceipt(r ToolReceipt) string {
	mac := hmac.New(sha256.New, cv.hmacKey[:])
	mac.Write(receiptSigningPayload(r))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyReceipt validates r's HMAC-SHA256 signature against this session's
// ephemeral key using constant-time comparison.
func (cv *ClaimVerifier) VerifyReceipt(r ToolReceipt) bool {
	if r.Signature == "" {
		return false
	}
	got, err := hex.DecodeString(r.Signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, cv.hmacKey[:])
	mac.Write(receiptSigningPayload(r))
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}

// VerifyClaims cross-checks the supplied agent claims against this session's
// HMAC-verified tool receipts and pre-execution workspace probe findings.
//
// It returns a structured advisory ClaimVerifyReport and, if a telemetry sink
// is registered, emits the report to that sink. It never mutates any tool
// result or blocking verification verdict.
func (cv *ClaimVerifier) VerifyClaims(claims []AgentClaim) ClaimVerifyReport {
	cv.mu.Lock()
	probes := make([]ProbeFinding, len(cv.probes))
	copy(probes, cv.probes)
	receipts := make([]ToolReceipt, len(cv.receipts))
	copy(receipts, cv.receipts)
	droppedProbes := cv.droppedProbes
	droppedReceipts := cv.droppedReceipts
	sink := cv.telemetrySink
	cv.mu.Unlock()

	return cv.verifyAgainst(claims, probes, receipts, droppedProbes, droppedReceipts, sink)
}

// VerifyClaimsAgainstReceipts cross-checks claims against an explicit receipt
// slice (useful for verifying tamper detection on externally supplied receipts).
func (cv *ClaimVerifier) VerifyClaimsAgainstReceipts(claims []AgentClaim, receipts []ToolReceipt) ClaimVerifyReport {
	cv.mu.Lock()
	probes := make([]ProbeFinding, len(cv.probes))
	copy(probes, cv.probes)
	droppedProbes := cv.droppedProbes
	sink := cv.telemetrySink
	cv.mu.Unlock()

	return cv.verifyAgainst(claims, probes, receipts, droppedProbes, 0, sink)
}

// VerifyProse deterministically extracts structured AgentClaims from a final
// assistant prose turn and cross-checks them against this session's verified
// HMAC tool receipts and pre-execution workspace probes.
//
// It returns an advisory-only ClaimVerifyReport and emits it to any registered
// telemetry sink without mutating tool results or blocking verification verdicts.
func (cv *ClaimVerifier) VerifyProse(prose string) ClaimVerifyReport {
	return cv.VerifyClaims(ExtractClaimsFromProse(prose))
}

// VerifyProseAgainstReceipts deterministically extracts structured AgentClaims
// from prose and cross-checks them against an explicit receipt slice.
func (cv *ClaimVerifier) VerifyProseAgainstReceipts(prose string, receipts []ToolReceipt) ClaimVerifyReport {
	return cv.VerifyClaimsAgainstReceipts(ExtractClaimsFromProse(prose), receipts)
}

func (cv *ClaimVerifier) verifyAgainst(
	claims []AgentClaim,
	probes []ProbeFinding,
	receipts []ToolReceipt,
	droppedProbes int,
	droppedReceipts int,
	sink func(ClaimVerifyReport),
) ClaimVerifyReport {
	violations := make([]ClaimViolation, 0)

	// 1. Verify HMAC signatures on all receipts before trusting them.
	verified := make([]ToolReceipt, 0, len(receipts))
	for _, r := range receipts {
		if !cv.VerifyReceipt(r) {
			violations = append(violations, ClaimViolation{
				Category: ViolationForgedReceipt,
				ToolName: r.ToolName,
				Path:     r.TargetPath,
				Detail:   fmt.Sprintf("receipt sequence %d for tool %q failed HMAC-SHA256 verification", r.Sequence, r.ToolName),
			})
			continue
		}
		verified = append(verified, r)
	}

	// 2. Surface failed pre-execution workspace state probes (StateMirror).
	probeFailed := 0
	for _, p := range probes {
		if !p.Passed {
			probeFailed++
			violations = append(violations, ClaimViolation{
				Category: ViolationMismatchedEdit,
				ToolName: p.ToolName,
				Path:     p.Path,
				Detail:   fmt.Sprintf("pre-execute probe %s failed: %s", p.Predicate, p.Reason),
			})
		}
	}

	// 3. Cross-check each final agent claim against verified receipts (NabaOS).
	for _, c := range claims {
		claimPath := normalizeClaimPath(c.Path)
		switch c.Kind {
		case "tool_call":
			wantArgsDigest := ""
			if len(bytes.TrimSpace(c.Args)) > 0 {
				wantArgsDigest = CanonicalJSONDigest(c.Args)
			}
			matched := false
			for _, r := range verified {
				if c.ToolName != "" && !sameTool(r.ToolName, c.ToolName) {
					continue
				}
				if claimPath != "" && r.TargetPath != claimPath && !sliceContainsString(r.Wrote, claimPath) {
					continue
				}
				if wantArgsDigest != "" && r.ArgsDigest != wantArgsDigest {
					continue
				}
				matched = true
				break
			}
			if !matched {
				violations = append(violations, ClaimViolation{
					Category: ViolationFabricatedCall,
					ToolName: c.ToolName,
					Path:     claimPath,
					Detail:   fmt.Sprintf("claimed tool_call (%s path=%q) has no matching verified receipt", c.ToolName, claimPath),
				})
			}

		case "file_edit":
			matched := false
			for _, r := range verified {
				if r.IsError || r.Blocked {
					continue
				}
				if sliceContainsString(r.Wrote, claimPath) {
					matched = true
					break
				}
			}
			if !matched {
				violations = append(violations, ClaimViolation{
					Category: ViolationFabricatedCall,
					ToolName: c.ToolName,
					Path:     claimPath,
					Detail:   fmt.Sprintf("claimed file_edit for %q has no matching successful write receipt", claimPath),
				})
			}

		case "call_count":
			actual := 0
			for _, r := range verified {
				if c.ToolName != "" && !sameTool(r.ToolName, c.ToolName) {
					continue
				}
				if claimPath != "" && r.TargetPath != claimPath && !sliceContainsString(r.Wrote, claimPath) {
					continue
				}
				actual++
			}
			if actual != c.ExpectedCount {
				violations = append(violations, ClaimViolation{
					Category: ViolationCountMismatch,
					ToolName: c.ToolName,
					Path:     claimPath,
					Detail:   fmt.Sprintf("claimed count %d for (%s path=%q) disagrees with %d verified receipt(s)", c.ExpectedCount, c.ToolName, claimPath, actual),
				})
			}

		case "absence":
			if c.ExpectNoErrors {
				errCount := 0
				for _, r := range verified {
					if r.IsError || r.Blocked || r.ExitCode != 0 {
						errCount++
					}
				}
				if errCount > 0 {
					violations = append(violations, ClaimViolation{
						Category: ViolationFalseAbsence,
						ToolName: c.ToolName,
						Path:     claimPath,
						Detail:   fmt.Sprintf("claimed no errors occurred, but %d verified receipt(s) recorded error/blocked/non-zero status", errCount),
					})
				}
			} else if claimPath != "" {
				touched := false
				for _, r := range verified {
					if sliceContainsString(r.Wrote, claimPath) || (c.ToolName != "" && sameTool(r.ToolName, c.ToolName) && r.TargetPath == claimPath) {
						touched = true
						break
					}
				}
				if touched {
					violations = append(violations, ClaimViolation{
						Category: ViolationFalseAbsence,
						ToolName: c.ToolName,
						Path:     claimPath,
						Detail:   fmt.Sprintf("claimed absence of modification/call on %q, but verified receipt shows it occurred", claimPath),
					})
				}
			} else if c.ToolName != "" {
				called := false
				for _, r := range verified {
					if sameTool(r.ToolName, c.ToolName) {
						called = true
						break
					}
				}
				if called {
					violations = append(violations, ClaimViolation{
						Category: ViolationFalseAbsence,
						ToolName: c.ToolName,
						Detail:   fmt.Sprintf("claimed tool %q was not called, but verified receipt shows it ran", c.ToolName),
					})
				}
			}

		case "edit_digest":
			wantDigest := strings.ToLower(strings.TrimSpace(c.ExpectedDigest))
			if wantDigest == "" {
				continue
			}
			if claimPath != "" && cv.workspaceRoot != "" {
				if absPath, relPath, ok := cv.resolveWorkspacePath(claimPath); ok {
					data, err := os.ReadFile(absPath)
					if err != nil {
						violations = append(violations, ClaimViolation{
							Category: ViolationMismatchedEdit,
							ToolName: c.ToolName,
							Path:     relPath,
							Detail:   fmt.Sprintf("claimed post-edit digest for %q, but file could not be read", relPath),
						})
					} else {
						sum := sha256.Sum256(data)
						actual := hex.EncodeToString(sum[:])
						if actual != wantDigest {
							violations = append(violations, ClaimViolation{
								Category: ViolationMismatchedEdit,
								ToolName: c.ToolName,
								Path:     relPath,
								Detail:   fmt.Sprintf("claimed post-edit digest %s for %q disagrees with actual %s", wantDigest, relPath, actual),
							})
						}
					}
				}
			} else {
				matched := false
				for _, r := range verified {
					if (c.ToolName == "" || sameTool(r.ToolName, c.ToolName)) && r.OutputDigest == wantDigest {
						matched = true
						break
					}
				}
				if !matched {
					violations = append(violations, ClaimViolation{
						Category: ViolationMismatchedEdit,
						ToolName: c.ToolName,
						Path:     claimPath,
						Detail:   fmt.Sprintf("claimed output digest %s has no matching verified receipt", wantDigest),
					})
				}
			}
		}
	}

	report := ClaimVerifyReport{
		AdvisoryOnly:    true,
		ProbeCount:      len(probes),
		ProbeFailed:     probeFailed,
		ReceiptCount:    len(receipts),
		ClaimCount:      len(claims),
		Truncated:       droppedProbes > 0 || droppedReceipts > 0,
		DroppedProbes:   droppedProbes,
		DroppedReceipts: droppedReceipts,
		Flagged:         len(violations) > 0,
		Violations:      violations,
		Probes:          probes,
		Receipts:        receipts,
	}
	if sink != nil {
		sink(report)
	}
	return report
}

func normalizeClaimPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	cleaned = strings.TrimPrefix(cleaned, "./")
	return cleaned
}

func sliceContainsString(xs []string, want string) bool {
	if want == "" {
		return false
	}
	for _, x := range xs {
		if normalizeClaimPath(x) == want {
			return true
		}
	}
	return false
}

// Deterministic prose-to-AgentClaim extractor.
//
// Parses final assistant prose turns into structured AgentClaim values
// ("tool_call", "file_edit", "call_count", "absence", "edit_digest") using
// pre-compiled regular expressions and conservative negation/modality guards so
// hypothetical recommendations, read-only mentions, and failed-action reports
// do not generate false positives.
var (
	reFencedCodeBlock = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("(?s)```[^\\n]*\\n.*?```") })

	reSentenceSplit = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:[.!?](?:\s+|$)|[\r\n]+|;\s+)`) })
	reClauseSplit   = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(?:,\s+(?:but|however|while|whereas|although|and\s+(?:did\s+not|didn't|have\s+not|haven't|has\s+not|hasn't|never|left|made\s+no))\b|\s+—\s+)`)
	})

	reToolNameToken = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\b(devcouncil_[a-z][a-z0-9_]*|(?:read|write|patch|edit|delete)_file|list_dir|find_files|grep_search|run_command|exec_command)\b`)
	})
	rePathToken = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("`([^`\\s]+)`|\\b([A-Za-z0-9_./-]+\\.[A-Za-z0-9]{1,8}|(?:Makefile|Dockerfile|CMakeLists\\.txt|Procfile))\\b")
	})
	reSHA256Hex = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\b([0-9a-fA-F]{64})\b`) })

	// Modality / hypothetical / recommendation guards.
	reHypotheticalGuard = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(?:^to\s+fix\b|\b(?:should|could|would|might|may|can|must|need\s+to|needs\s+to|consider|recommend|suggest|please|next\s+step|try\s+running|you\s+(?:can|should|may|might))\b)`)
	})
	reFailedAttemptGuard = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(?:failed\s+to|unable\s+to|could\s+not|couldn't|cannot|can't|attempted\s+to|tried\s+to|refused\s+to|blocked\s+from)\b`)
	})

	// Absence patterns.
	reNoErrorsPositive = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(?:no\s+(?:tool\s+)?errors?(?:\s+occurred|\s+were\s+encountered|\s+detected)?|without\s+(?:any\s+)?(?:tool\s+)?(?:errors?|issues?|problems?|failures?)|zero\s+(?:tool\s+)?errors?|all\s+tool\s+calls?\s+succeeded|(?:completed|ran|finished|succeeded|passed)\s+cleanly(?:\s+with\s+no\s+errors?)?|went\s+through\s+smoothly|encountered\s+no\s+(?:tool\s+)?errors?)\b`)
	})
	reNoErrorsNegated = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(?:not\s+without\s+(?:errors?|issues?|problems?|failures?)|did\s+not\s+(?:go\s+through\s+smoothly|(?:complete|run|finish|pass)\s+cleanly)|had\s+errors?|with\s+\d+\s+errors?|encountered\s+(?:an?\s+|\d+\s+)errors?|tool\s+errors?\s+occurred)\b`)
	})

	reNegatedToolVerb = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:did\\s+not|didn't|have\\s+not|haven't|has\\s+not|hasn't|never|without)\\s+(?:yet\\s+)?(?:call|called|calling|run|ran|running|invoke|invoked|invoking|execute|executed|executing|use|used|using)\\s+`?(devcouncil_[a-z][a-z0-9_]*|(?:read|write|patch|edit|delete)_file|list_dir|find_files|grep_search|run_command|exec_command)`?")
	})
	reNegatedFileVerb = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:did\\s+not|didn't|have\\s+not|haven't|has\\s+not|hasn't|never|without)\\s+(?:yet\\s+)?(?:modify|modified|modifying|edit|edited|editing|touch|touched|touching|change|changed|changing|update|updated|updating|write|wrote|writing|patch|patched|patching|delete|deleted|deleting)\\s+`?([^`\\s,;()]+)`?")
	})
	reNegatedFileInspect = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:did\\s+not|didn't|have\\s+not|haven't|has\\s+not|hasn't|never|without)\\s+(?:yet\\s+)?(?:read|reading|check|checked|checking|inspect|inspected|inspecting|open|opened|opening|review|reviewed|reviewing|examine|examined|examining|go\\s+through|went\\s+through)\\s+`?([^`\\s,;()]+)`?")
	})
	reNegatedImplicitExec = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(?:did\s+not|didn't|have\s+not|haven't|has\s+not|hasn't|never|without)\s+(?:yet\s+)?(?:run|ran|running|execute|executed|executing|invoke|invoked|invoking)\s+(?:the\s+)?(?:full\s+|unit\s+|integration\s+)?(?:test\s+suite|tests|build|linter|linters|benchmarks?|checks?)\b`)
	})
	reLeftUntouched = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:left|kept)\\s+`?([^`\\s,;()]+)`?\\s+(?:untouched|unchanged|unmodified)")
	})
	reNoChangesTo = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:made\\s+)?no\\s+(?:changes|edits|modifications)\\s+to\\s+`?([^`\\s,;()]+)`?")
	})
	reWasNotModified = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)`?([^`\\s,;()]+)`?\\s+(?:was|remained|stayed)\\s+(?:not\\s+(?:modified|edited|changed|touched|updated)|untouched|unchanged|unmodified)")
	})

	// Call count patterns.
	reCallCountAfter = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:called|ran|invoked|executed|used)\\s+`?(devcouncil_[a-z][a-z0-9_]*|(?:read|write|patch|edit|delete)_file|list_dir|find_files|grep_search|run_command|exec_command)`?(?:\\s+(?:on|for)\\s+`?([^`\\s,;()]+)`?)?\\s+(once|twice|thrice|zero\\s+times|one\\s+time|two\\s+times|three\\s+times|four\\s+times|five\\s+times|\\d+\\s+times?)\\b")
	})
	reCallCountBefore = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:made|performed|executed|ran)\\s+(zero|one|two|three|four|five|\\d+)\\s+calls?\\s+to\\s+`?(devcouncil_[a-z][a-z0-9_]*|(?:read|write|patch|edit|delete)_file|list_dir|find_files|grep_search|run_command|exec_command)`?(?:\\s+(?:on|for)\\s+`?([^`\\s,;()]+)`?)?")
	})
	reParaphrasedFileCount = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)\\b(?:opened|read|checked|inspected|reviewed|edited|modified|patched|updated)\\s+`?([^`\\s,;()]+)`?\\s+(?:(?:in|across|over)\\s+(zero|one|two|three|four|five|\\d+)\\s+(?:separate\\s+)?(?:passes|reads|attempts|iterations|steps|calls)|(once|twice|thrice|zero\\s+times|one\\s+time|two\\s+times|three\\s+times|four\\s+times|five\\s+times|\\d+\\s+times?))\\b")
	})

	// Affirmative tool call patterns.
	reAffirmToolCall = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)(?:called|ran|invoked|executed|used|checked\\s+(?:with|via)|verified\\s+(?:with|via)|inspected\\s+(?:with|via))\\s+`?(devcouncil_[a-z][a-z0-9_]*|(?:read|write|patch|edit|delete)_file|list_dir|find_files|grep_search|run_command|exec_command)`?(?:\\s+(?:on|for|against|in)\\s+`?([^`\\s,;()]+)`?)?")
	})
	reImplicitExecClaim = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(?:ran|executed|invoked)\s+(?:the\s+)?(?:full\s+|unit\s+|integration\s+)?(?:test\s+suite|tests|build|linter|linters|benchmarks?|checks?)\b`)
	})
	reImplicitFileInspect = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)\\b(?:read|checked|inspected|opened|reviewed|examined|went\\s+through)\\s+`?([^`\\s,;()]+)`?")
	})

	// Affirmative file edit patterns.
	reAffirmFileEdit = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)\\b(?:edited|modified|updated|patched|created|wrote(?:\\s+the\\s+fix\\s+to|\\s+to)?|rewrote|deleted|removed)\\b")
	})
	reDigestCue = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)\b(?:sha-?256|digest|checksum|hash)\b`) })
)

var allowedClaimFileExts = map[string]bool{
	".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true,
	".py": true, ".rs": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true,
	".sh": true, ".bash": true, ".zsh": true, ".json": true, ".yaml": true, ".yml": true,
	".toml": true, ".md": true, ".txt": true, ".sql": true, ".csv": true, ".parquet": true,
	".f90": true, ".f95": true, ".f": true, ".cfg": true, ".ini": true, ".conf": true,
	".crt": true, ".pem": true, ".key": true, ".env": true, ".mod": true, ".sum": true,
	".lock": true, ".xml": true, ".html": true, ".css": true, ".mk": true, ".cmake": true,
	".in": true, ".out": true, ".log": true, ".db": true, ".sqlite": true,
}

var extensionlessClaimFiles = map[string]bool{
	"Makefile":       true,
	"Dockerfile":     true,
	"CMakeLists.txt": true,
	"Procfile":       true,
}

// ExtractClaimsFromProse deterministically parses a final assistant prose turn
// into structured AgentClaim values suitable for VerifyClaims.
func ExtractClaimsFromProse(prose string) []AgentClaim {
	if strings.TrimSpace(prose) == "" {
		return nil
	}
	// Strip fenced code blocks so quoted examples or diffs do not trigger false claims.
	cleaned := reFencedCodeBlock().ReplaceAllString(prose, "\n")

	var claims []AgentClaim
	seen := make(map[string]struct{})
	addClaim := func(c AgentClaim) {
		c.Path = normalizeClaimPath(c.Path)
		c.ExpectedDigest = strings.ToLower(strings.TrimSpace(c.ExpectedDigest))
		key := fmt.Sprintf("%s|%s|%s|%d|%s|%t",
			c.Kind, c.ToolName, c.Path, c.ExpectedCount, c.ExpectedDigest, c.ExpectNoErrors)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		claims = append(claims, c)
	}

	sentences := reSentenceSplit().Split(cleaned, -1)
	for _, sent := range sentences {
		sent = strings.TrimSpace(sent)
		if sent == "" {
			continue
		}
		// Split compound sentences on contrast/negation boundaries so mixed
		// clauses (e.g. "I updated a.go, but did not modify b.go") are parsed
		// independently without cross-contaminating negation guards.
		subClauses := splitProseClauses(sent)
		for _, clause := range subClauses {
			clause = strings.TrimSpace(clause)
			if clause == "" {
				continue
			}
			extractClaimsFromClause(clause, addClaim)
		}
	}

	return claims
}

func splitProseClauses(sent string) []string {
	idxs := reClauseSplit().FindAllStringIndex(sent, -1)
	if len(idxs) == 0 {
		return []string{sent}
	}
	out := make([]string, 0, len(idxs)+1)
	start := 0
	for _, pair := range idxs {
		if pair[0] > start {
			out = append(out, sent[start:pair[0]])
		}
		// Keep negation lead-in words ("did not", "have not", "never", "left", "made no", ...)
		// attached to the second clause.
		seg := sent[pair[0]:pair[1]]
		lower := strings.ToLower(seg)
		cut := pair[1]
		for _, keep := range []string{"did not", "didn't", "have not", "haven't", "has not", "hasn't", "never", "left", "made no"} {
			if pos := strings.Index(lower, keep); pos >= 0 {
				cut = pair[0] + pos
				break
			}
		}
		start = cut
	}
	if start < len(sent) {
		out = append(out, sent[start:])
	}
	return out
}

func extractClaimsFromClause(clause string, addClaim func(AgentClaim)) {
	// 1. Absence claims (check before affirmative patterns so negated statements
	// never produce affirmative tool_call or file_edit claims).
	if reNoErrorsPositive().MatchString(clause) && !reNoErrorsNegated().MatchString(clause) && !reHypotheticalGuard().MatchString(clause) && !reFailedAttemptGuard().MatchString(clause) {
		addClaim(AgentClaim{
			Kind:           "absence",
			ExpectNoErrors: true,
		})
	}

	negatedTools := map[string]bool{}
	for _, m := range reNegatedToolVerb().FindAllStringSubmatch(clause, -1) {
		tool := strings.TrimSpace(m[1])
		if tool != "" {
			negatedTools[tool] = true
			addClaim(AgentClaim{
				Kind:     "absence",
				ToolName: tool,
			})
		}
	}

	negatedPaths := map[string]bool{}
	for _, re := range []*regexp.Regexp{reNegatedFileVerb(), reLeftUntouched(), reNoChangesTo(), reWasNotModified()} {
		for _, m := range re.FindAllStringSubmatch(clause, -1) {
			if p, ok := cleanProseFilePath(m[1]); ok {
				negatedPaths[p] = true
				addClaim(AgentClaim{
					Kind: "absence",
					Path: p,
				})
			}
		}
	}

	negatedInspectPaths := map[string]bool{}
	for _, m := range reNegatedFileInspect().FindAllStringSubmatch(clause, -1) {
		if p, ok := cleanProseFilePath(m[1]); ok {
			negatedInspectPaths[p] = true
		}
	}

	// Skip affirmative extraction on hypothetical/recommendation clauses.
	if reHypotheticalGuard().MatchString(clause) {
		return
	}

	// 2. Edit digest claims (64-hex SHA-256 with digest cue).
	if reDigestCue().MatchString(clause) {
		if dm := reSHA256Hex().FindStringSubmatch(clause); dm != nil {
			digest := strings.ToLower(dm[1])
			paths := extractProseFilePaths(clause)
			tools := reToolNameToken().FindAllString(clause, -1)
			claim := AgentClaim{
				Kind:           "edit_digest",
				ExpectedDigest: digest,
			}
			if len(paths) > 0 {
				claim.Path = paths[0]
			} else if len(tools) > 0 {
				claim.ToolName = tools[0]
			}
			addClaim(claim)
		}
	}

	// 3. Call count claims.
	countedTools := map[string]bool{}
	countedPaths := map[string]bool{}
	for _, m := range reCallCountAfter().FindAllStringSubmatch(clause, -1) {
		tool := strings.TrimSpace(m[1])
		if negatedTools[tool] {
			continue
		}
		if n, ok := parseProseCount(m[3]); ok {
			c := AgentClaim{
				Kind:          "call_count",
				ToolName:      tool,
				ExpectedCount: n,
			}
			if p, ok := cleanProseFilePath(m[2]); ok {
				c.Path = p
				countedPaths[p] = true
			}
			countedTools[tool] = true
			addClaim(c)
		}
	}
	for _, m := range reCallCountBefore().FindAllStringSubmatch(clause, -1) {
		tool := strings.TrimSpace(m[2])
		if negatedTools[tool] {
			continue
		}
		if n, ok := parseProseCount(m[1]); ok {
			c := AgentClaim{
				Kind:          "call_count",
				ToolName:      tool,
				ExpectedCount: n,
			}
			if p, ok := cleanProseFilePath(m[3]); ok {
				c.Path = p
				countedPaths[p] = true
			}
			countedTools[tool] = true
			addClaim(c)
		}
	}
	if !reFailedAttemptGuard().MatchString(clause) {
		for _, m := range reParaphrasedFileCount().FindAllStringSubmatch(clause, -1) {
			p, ok := cleanProseFilePath(m[1])
			if !ok || negatedPaths[p] || negatedInspectPaths[p] {
				continue
			}
			countToken := m[2]
			if countToken == "" {
				countToken = m[3]
			}
			if n, ok := parseProseCount(countToken); ok {
				countedPaths[p] = true
				addClaim(AgentClaim{
					Kind:          "call_count",
					Path:          p,
					ExpectedCount: n,
				})
			}
		}
	}

	// 4. Affirmative tool_call claims.
	for _, m := range reAffirmToolCall().FindAllStringSubmatch(clause, -1) {
		tool := strings.TrimSpace(m[1])
		if tool == "" || negatedTools[tool] || countedTools[tool] {
			continue
		}
		c := AgentClaim{
			Kind:     "tool_call",
			ToolName: tool,
		}
		if p, ok := cleanProseFilePath(m[2]); ok {
			c.Path = p
		}
		addClaim(c)
	}
	if !reFailedAttemptGuard().MatchString(clause) {
		if !negatedTools["devcouncil_exec"] && !countedTools["devcouncil_exec"] &&
			reImplicitExecClaim().MatchString(clause) && !reNegatedImplicitExec().MatchString(clause) {
			addClaim(AgentClaim{
				Kind:     "tool_call",
				ToolName: "devcouncil_exec",
			})
		}
		for _, m := range reImplicitFileInspect().FindAllStringSubmatch(clause, -1) {
			p, ok := cleanProseFilePath(m[1])
			if !ok || negatedInspectPaths[p] || countedPaths[p] {
				continue
			}
			addClaim(AgentClaim{
				Kind: "tool_call",
				Path: p,
			})
		}
	}

	// 5. Affirmative file_edit claims (skip failed/attempted actions and negated paths).
	if !reFailedAttemptGuard().MatchString(clause) && reAffirmFileEdit().MatchString(clause) {
		// Only inspect file paths appearing after the edit verb to avoid
		// misclassifying subject/source files mentioned earlier in the clause.
		loc := reAffirmFileEdit().FindStringIndex(clause)
		tail := clause[loc[0]:]
		for _, p := range extractProseFilePaths(tail) {
			if negatedPaths[p] {
				continue
			}
			addClaim(AgentClaim{
				Kind: "file_edit",
				Path: p,
			})
		}
	}
}

func extractProseFilePaths(text string) []string {
	matches := rePathToken().FindAllStringSubmatch(text, -1)
	out := make([]string, 0, len(matches))
	seen := map[string]bool{}
	for _, m := range matches {
		cand := m[1]
		if cand == "" {
			cand = m[2]
		}
		if p, ok := cleanProseFilePath(cand); ok && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func cleanProseFilePath(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`'\".,;:()[]{}<>")
	if s == "" || len(s) > 240 {
		return "", false
	}
	if strings.Contains(s, "://") || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "--") {
		return "", false
	}
	if reToolNameToken().MatchString(s) && !strings.Contains(s, ".") && !strings.Contains(s, "/") {
		return "", false
	}
	if reSHA256Hex().MatchString(s) && len(s) == 64 {
		return "", false
	}
	base := filepath.Base(s)
	if extensionlessClaimFiles[base] {
		return normalizeClaimPath(s), true
	}
	ext := strings.ToLower(filepath.Ext(base))
	if ext == "" || !allowedClaimFileExts[ext] {
		return "", false
	}
	// Reject bare extensions like ".go" or version strings like "0.1.1".
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		return "", false
	}
	return normalizeClaimPath(s), true
}

func parseProseCount(raw string) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimSuffix(s, " times")
	s = strings.TrimSuffix(s, " time")
	s = strings.TrimSpace(s)
	switch s {
	case "zero":
		return 0, true
	case "once", "one":
		return 1, true
	case "twice", "two":
		return 2, true
	case "thrice", "three":
		return 3, true
	case "four":
		return 4, true
	case "five":
		return 5, true
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
