package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// rigorClient runs the Rust verifier over a diff.
//
// The same process boundary as the store, for the same reason: the analysis
// plane is Rust because these gates are CPU-bound, deterministic text work, and
// joining the two languages with cgo would cost the static binary the execution
// plane was chosen for.
type rigorClient struct {
	Binary  string
	Timeout time.Duration
	// Root is the repository root, passed to the verifier so absolute LCOV
	// paths (llvm-cov and grcov emit those) reduce to the repo-relative form
	// the diff uses. Without it every such file reported as unmeasured.
	Root string
}

// Finding is one rigor result.
type Finding struct {
	Gate     string `json:"gate"`
	Severity string `json:"severity"`
	// Strength is how the gate knows ("proven", "observed", or "derived").
	// A pre-strength v1 verifier leaves it empty, which validateRigorResult
	// refuses with an explicit capability-mismatch error.
	Strength string `json:"strength"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	// Evidence identifies what triggered the finding. For a secret finding it
	// is the shape and a length, never the value: a report that quoted the key
	// would copy it into the evidence trail and the session log, which is what
	// the gate exists to prevent.
	Evidence string `json:"evidence"`
	Message  string `json:"message"`
}

// CoverageGap is added lines no test executed.
type CoverageGap struct {
	Path           string `json:"path"`
	AddedLines     int    `json:"added_lines"`
	UncoveredLines []int  `json:"uncovered_lines"`
}

// FileSubstance is one file's share of the substance measurement.
type FileSubstance struct {
	Path             string `json:"path"`
	AddedLines       int    `json:"added_lines"`
	SubstantiveLines int    `json:"substantive_lines"`
}

// Substance is how much of the diff is new work.
type Substance struct {
	AddedLines       int             `json:"added_lines"`
	SubstantiveLines int             `json:"substantive_lines"`
	Trivial          int             `json:"trivial"`
	Moved            int             `json:"moved"`
	Repeated         int             `json:"repeated"`
	Generated        int             `json:"generated"`
	Judged           bool            `json:"judged"`
	Low              bool            `json:"low"`
	Files            []FileSubstance `json:"files"`
}

// rigorResult is what the verifier returns.
type rigorResult struct {
	OK                    bool          `json:"ok"`
	Error                 string        `json:"error"`
	SchemaVersion         *int          `json:"schema_version,omitempty"`
	Files                 int           `json:"files"`
	StubASTParsedFiles    int           `json:"stub_ast_parsed_files"`
	RunnerHijackChecked   bool          `json:"runner_hijack_checked"`
	LeanTCBChecked        bool          `json:"lean_tcb_checked"`
	InScope               []string      `json:"in_scope"`
	Orphans               []string      `json:"orphans"`
	UntouchedPlanned      []string      `json:"untouched_planned"`
	Findings              []Finding     `json:"findings"`
	CoverageUnmeasured    []string      `json:"coverage_unmeasured"`
	CoverageGaps          []CoverageGap `json:"coverage_gaps"`
	CoverageSkippedByType []string      `json:"coverage_skipped_by_type"`
	Substance             *Substance    `json:"substance"`
	StubASTDegraded       []string      `json:"stub_ast_degraded"`
}

// BinaryScanSkippedMarker is what dcverify writes between a path and its
// reason when the secret scan could not read a binary file. It mirrors
// rust/dc-verify/src/bin/dcverify.rs (BINARY_SCAN_SKIPPED).
const BinaryScanSkippedMarker = ": secret scan skipped ("

// SplitDegraded separates StubASTDegraded into the files the stub checks read
// with the weaker line checks and the binary files the secret scan could not
// read.
func SplitDegraded(entries []string) (stub, binaryScan []string) {
	for _, entry := range entries {
		if strings.Contains(entry, BinaryScanSkippedMarker) {
			binaryScan = append(binaryScan, entry)
		} else {
			stub = append(stub, entry)
		}
	}
	return stub, binaryScan
}

// maxRigorOutput bounds the reply. Findings are one per added line at worst, so
// a large but legitimate result is possible; an unbounded read is not.
const (
	maxRigorOutput = 16 << 20
	// maxRigorHealthOutput bounds the identity reply, which is one small
	// object; anything larger is not an honest answer to "who are you".
	maxRigorHealthOutput = 64 << 10
	// maxRigorStderr bounds diagnostics, which travel on an error string.
	maxRigorStderr = 64 << 10
	// rigorStderrEchoLimit bounds how much of the verifier's stderr an error carries.
	rigorStderrEchoLimit = 512
	// maxPatchReadBytes bounds how large a file patchFile will pull into
	// memory for a read-modify-write.
	maxPatchReadBytes = 64 << 20
)

// Lean kernel deadline model. dc-proc's lean_kernel.rs applies the per-step
// timeout to each child process separately. For one .lean file a check runs, in
// order: a libdir probe (capped at min(step, 10s)), one bounded compile for each
// staged in-tree local import (at most MAX_STAGED_LOCAL_MODULES = 64, the
// "Stage and compile any unbuilt in-tree .lean dependencies" loop), then the
// Lean compile, the `#print axioms` driver and `lean4checker --fresh` (steps
// 1-3 there). dc-verify's rigor.rs repeats that whole sequence once per .lean
// file in the diff. The deadline here must cover that work, not one step.
const (
	defaultRigorTimeout      = 30 * time.Second
	defaultLeanKernelStep    = 180 * time.Second
	minLeanKernelStep        = 50 * time.Millisecond
	maxLeanKernelStep        = 600 * time.Second
	leanKernelSequentialRuns = 3
	leanKernelLibdirProbe    = 10 * time.Second
	leanKernelMaxStaged      = 64
	leanKernelMargin         = 60 * time.Second
	minLeanRigorTimeout      = 240 * time.Second
	// defaultLeanRigorCap bounds the whole Lean deadline whatever the diff
	// and the step say. The worst case grows with files x staged imports x
	// step (one file at the 180s default is already 12,070s), and an
	// unbounded wait on a wedged verifier holds the turn and its lease for
	// as long as the arithmetic says. A check that reaches the cap is
	// reported as one that could not run (leanBoundError), never as a pass.
	defaultLeanRigorCap = 45 * time.Minute
)

// leanRigorCap is defaultLeanRigorCap as a variable so a test can drive the
// cap without waiting 45 minutes. Nothing else assigns it.
var leanRigorCap = defaultLeanRigorCap

// leanKernelStep mirrors dc-proc's configured_lean_kernel_timeout
// (lean_kernel.rs): DC_LEAN_KERNEL_TIMEOUT_MS clamped to 50ms..600s, 180s when
// unset or not an unsigned decimal. dc-proc parses with raw.trim().parse::<u64>(),
// and Rust's integer FromStr accepts exactly one leading '+', which Go's
// ParseUint does not, so that one sign is stripped here ("+300000" is 300s,
// "++300000" and "+-1" are the default).
func leanKernelStep() time.Duration {
	raw := strings.TrimPrefix(strings.TrimSpace(os.Getenv("DC_LEAN_KERNEL_TIMEOUT_MS")), "+")
	if raw == "" {
		return defaultLeanKernelStep
	}
	ms, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return defaultLeanKernelStep
	}
	switch {
	case ms < uint64(minLeanKernelStep/time.Millisecond):
		return minLeanKernelStep
	case ms > uint64(maxLeanKernelStep/time.Millisecond):
		return maxLeanKernelStep
	default:
		return time.Duration(ms) * time.Millisecond
	}
}

// leanBound describes the Lean work a deadline was computed from, so a timeout
// can say what it was a bound on.
type leanBound struct {
	files          int
	importsPerFile int
}

// leanBoundError is a dcverify timeout under a Lean-derived deadline. It is an
// error, so it reaches runRigor's did-not-run path: a check that was cut off is
// not a check that passed, and not an ordinary finding either.
type leanBoundError struct {
	bound   time.Duration
	exceeds leanBound
}

func (e *leanBoundError) Error() string {
	return fmt.Sprintf("could not run: the Lean check exceeded its %s bound (%d files, up to %d local imports each)",
		humanBound(e.bound), e.exceeds.files, e.exceeds.importsPerFile)
}

func humanBound(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d-minute", d/time.Minute)
	}
	return d.Round(time.Millisecond).String()
}

// leanFilesInDiff counts the distinct .lean paths a unified diff names, from its
// "diff --git" and "+++" headers. Deleted and renamed files are counted too: the
// count is an upper bound on what dc-verify can check, never a lower one.
func leanFilesInDiff(diff string) int {
	seen := map[string]struct{}{}
	add := func(path string) {
		path = strings.Trim(strings.TrimSpace(path), "\"")
		if strings.HasSuffix(path, ".lean") {
			seen[path] = struct{}{}
		}
	}
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			if i := strings.LastIndex(line, " b/"); i >= 0 {
				add(line[i+3:])
			}
		case strings.HasPrefix(line, "+++ b/"):
			add(strings.TrimPrefix(line, "+++ b/"))
		}
	}
	return len(seen)
}

// deadline is the dcverify deadline for one diff. An explicit Timeout wins.
// With DC_VERIFY_LEAN_KERNEL on (auto or require, the only values dcverify
// accepts: dc-verify's rigor.rs fails closed on anything else, so 1 and true do
// not widen the deadline) it is computed from the work the check will run: per
// .lean file in the diff, probe + (3 + staged local imports) x step, summed over
// files, plus a 60s margin, never under 240s and never over leanRigorCap.
// Otherwise it is 30s.
//
// The staged-import count is not read from the tree. Counting them from here
// would be a second copy of dc-proc's staging rule (the header grammar, the
// search bases around the spec path, the libdir skip, the symlink and size
// refusals), and a copy that drifts is a deadline that is silently wrong. The
// bound used is the cap dc-proc itself enforces, 64 per file, which is sound for
// every tree and pessimistic for most. The cap on the total is what keeps that
// from meaning an unbounded wait.
//
// DevCouncil's dcverify.Client.effectiveTimeout is unexported and budgets one
// step plus 60s, so it cannot be called from here; the step clamp is pinned
// against its table in rigor_hijack_test.go instead.
func (c rigorClient) deadline(diff string) (time.Duration, *leanBound) {
	if c.Timeout > 0 {
		return c.Timeout, nil
	}
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("DC_VERIFY_LEAN_KERNEL")))
	if mode != "auto" && mode != "require" {
		return defaultRigorTimeout, nil
	}
	files := leanFilesInDiff(diff)
	step := leanKernelStep()
	perFile := min(step, leanKernelLibdirProbe) + (leanKernelSequentialRuns+leanKernelMaxStaged)*step
	limit := leanRigorCap
	want := limit
	if files <= int(limit/perFile) {
		want = max(time.Duration(files)*perFile+leanKernelMargin, minLeanRigorTimeout)
	}
	return min(want, limit), &leanBound{files: files, importsPerFile: leanKernelMaxStaged}
}

// RigorLeanDeadline is the dcverify deadline Manvi allows for one diff when
// the Lean kernel is on, and false when it is off. A caller that hands
// DevCouncil's dcverify client to DevCouncil code (the PR gate's
// verify.RunRange) sets the client's Timeout to it: left at zero, that client
// budgets one Lean step plus 60s, and a check of several Lean files is killed
// mid-sequence. With the kernel off the client's own default stands; Manvi's
// shorter one is sized for a task's diff, not a pull request's.
func RigorLeanDeadline(diff string) (time.Duration, bool) {
	d, lean := rigorClient{}.deadline(diff)
	return d, lean != nil
}

// run feeds a diff to the verifier and returns its findings.
//
// An unparseable diff is an error rather than an empty result, and the caller
// turns that into a named degradation. The distinction is the whole contract:
// an empty finding list means these gates ran and found nothing.
func (c rigorClient) run(ctx context.Context, diff string, planned []string, coverage string) (*rigorResult, error) {
	if c.Binary == "" {
		return nil, errors.New("no dcverify binary configured")
	}
	encodedPlanned, err := encodePlanned(planned)
	if err != nil {
		return nil, err
	}
	timeout, lean := c.deadline(diff)
	// Planned paths are newline-separated so one containing a comma or a space
	// survives the boundary intact.
	args := []string{"check", "--planned", encodedPlanned}
	if coverage != "" {
		args = append(args, "--coverage", coverage)
	}
	if c.Root != "" {
		args = append(args, "--root", c.Root)
	}
	// Capped during the copy, not checked after it: a verifier gone rogue on
	// a large diff used to be able to allocate the whole result before the
	// bound was ever consulted.
	res := runProc(ctx, procSpec{
		argv: append([]string{c.Binary}, args...), stdin: strings.NewReader(diff), env: childenv.Inherit(),
		timeout: timeout, stdoutLimit: maxRigorOutput, stderrLimit: maxRigorStderr,
	})
	if res.timedOut {
		if lean != nil && lean.files > 0 {
			return nil, &leanBoundError{bound: timeout, exceeds: *lean}
		}
		return nil, fmt.Errorf("verifier timed out after %s", timeout)
	}
	if res.stdoutNote != "" {
		return nil, fmt.Errorf("verifier produced more than %d bytes", maxRigorOutput)
	}
	runErr := res.err

	var out rigorResult
	if err := json.Unmarshal(bytes.TrimSpace(res.stdout), &out); err != nil {
		// Neither stream is echoed whole. The verifier reads a diff that may
		// hold a credential, and what it printed instead of JSON is not known
		// to be free of it; the error reaches the agent and the JSON report.
		// A bounded head of stderr stays, because that is where the verifier's
		// own diagnostics (a panic message) go, and the sizes say the rest.
		if runErr != nil {
			return nil, fmt.Errorf("verifier failed: %w (stderr, %d bytes: %s)", runErr, len(res.stderr), boundedHead(res.stderr, rigorStderrEchoLimit))
		}
		return nil, fmt.Errorf("verifier returned unparseable output: %w (%d bytes on stdout)", err, len(res.stdout))
	}
	if !out.OK {
		reason := out.Error
		if reason == "" {
			reason = "no reason given"
		}
		return nil, errors.New(reason)
	}
	if out.SchemaVersion != nil && *out.SchemaVersion != rigorSchemaVersion {
		return nil, fmt.Errorf("%s check reply speaks schema %d, this harness speaks %d",
			c.Binary, *out.SchemaVersion, rigorSchemaVersion)
	}
	if out.Substance == nil {
		return nil, fmt.Errorf(
			"the verifier at %s returned no substance measurement (missing v1 capability %q); "+
				"it predates the substance gate. Rebuild dcverify (`cargo build -p dc-verify --bin dcverify`) "+
				"or point MANVI_VERIFY_BINARY at a newer binary",
			c.Binary, "substance")
	}
	if err := validateRigorResult(&out, coverage != ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// encodePlanned renders the planned paths for the `--planned` flag, which
// separates them by newline.
//
// A path containing a line break cannot be represented: dcverify splits
// `--planned` with `value.lines()`, which would silently split one path into
// two patterns and misclassify planned files as orphans.
func encodePlanned(planned []string) (string, error) {
	for _, path := range planned {
		if strings.ContainsAny(path, "\n\r") {
			return "", fmt.Errorf(
				"planned path %q contains a line break, which the verifier's path list cannot carry",
				path)
		}
	}
	return strings.Join(planned, "\n"), nil
}

// boundedHead is the first limit bytes of b, trimmed and cut on a rune
// boundary, marked when it was cut.
func boundedHead(b []byte, limit int) string {
	b = bytes.TrimSpace(b)
	if len(b) <= limit {
		return string(b)
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut]) + "…"
}

// validateRigorResult refuses a reply that said ok but violates wire invariants.
func validateRigorResult(out *rigorResult, coverageMeasured bool) error {
	for _, finding := range out.Findings {
		switch finding.Gate {
		case "stub_detection", "secret_scan", "assert_free_test", "skipped_test", "runner_hijack", "lean_tcb", "stub_allowed":
		default:
			return fmt.Errorf(
				"verifier reported a finding from gate %q, which this client cannot map to a gap",
				finding.Gate)
		}
		switch finding.Severity {
		case "blocking", "advisory":
		default:
			return fmt.Errorf("finding from %s carries severity %q, which is neither %q nor %q",
				finding.Gate, finding.Severity, "blocking", "advisory")
		}
		switch finding.Strength {
		case "proven", "observed", "derived":
		default:
			if finding.Strength == "" {
				return fmt.Errorf(
					"finding from %s carries no strength (missing v1 capability %q); "+
						"the verifier predates finding strength — rebuild dcverify (`cargo build -p dc-verify --bin dcverify`) "+
						"or point MANVI_VERIFY_BINARY at a newer binary",
					finding.Gate, "strength")
			}
			return fmt.Errorf(
				"finding from %s carries strength %q, which is none of %q, %q, %q",
				finding.Gate, finding.Strength, "proven", "observed", "derived")
		}
		if err := safefile.ValidRepoPath(finding.Path); err != nil {
			return fmt.Errorf("finding path: %w", err)
		}
		if finding.Line < 1 {
			return fmt.Errorf("finding in %s carries line number %d, which names no line",
				finding.Path, finding.Line)
		}
	}

	if out.Files < 0 {
		return fmt.Errorf("verifier reported %d files, which is not a count", out.Files)
	}
	if out.StubASTParsedFiles < 0 || out.StubASTParsedFiles > out.Files {
		return fmt.Errorf("verifier reported %d parsed files for a diff of %d files",
			out.StubASTParsedFiles, out.Files)
	}

	if out.Substance == nil {
		return fmt.Errorf("verifier returned no substance measurement (missing v1 capability %q)", "substance")
	}
	s := *out.Substance
	if s.AddedLines < 0 || s.SubstantiveLines < 0 {
		return fmt.Errorf("substance reports %d added and %d substantive lines, which are not counts",
			s.AddedLines, s.SubstantiveLines)
	}
	if sum := s.SubstantiveLines + s.Trivial + s.Moved + s.Repeated + s.Generated; sum != s.AddedLines {
		return fmt.Errorf(
			"substance classes sum to %d but the diff added %d lines "+
				"(substantive %d, trivial %d, moved %d, repeated %d, generated %d); "+
				"every added line must fall in exactly one class or the ratio means nothing",
			sum, s.AddedLines, s.SubstantiveLines, s.Trivial, s.Moved, s.Repeated, s.Generated)
	}
	if s.Low && !s.Judged {
		return fmt.Errorf(
			"substance reports low on an unjudged diff; a diff too small to judge " +
				"has no ratio to be under a threshold")
	}
	for _, f := range s.Files {
		if err := safefile.ValidRepoPath(f.Path); err != nil {
			return fmt.Errorf("substance path: %w", err)
		}
		if f.SubstantiveLines > f.AddedLines {
			return fmt.Errorf("substance reports %d substantive of %d added lines in %s",
				f.SubstantiveLines, f.AddedLines, f.Path)
		}
	}
	if total := len(out.InScope) + len(out.Orphans); total != out.Files {
		return fmt.Errorf(
			"verifier counted %d files but classified %d (%d in scope, %d orphaned); "+
				"every changed file belongs to exactly one of the two",
			out.Files, total, len(out.InScope), len(out.Orphans))
	}
	for label, paths := range map[string][]string{
		"in-scope":          out.InScope,
		"orphan":            out.Orphans,
		"unmeasured":        out.CoverageUnmeasured,
		"type-skipped":      out.CoverageSkippedByType,
		"untouched planned": out.UntouchedPlanned,
	} {
		for _, path := range paths {
			if err := safefile.ValidRepoPath(path); err != nil {
				return fmt.Errorf("%s path: %w", label, err)
			}
		}
	}

	if !coverageMeasured && len(out.CoverageGaps) > 0 {
		return fmt.Errorf(
			"verifier reported %d coverage gaps without a coverage profile; nothing was "+
				"measured, so nothing could be found uncovered", len(out.CoverageGaps))
	}
	for _, gap := range out.CoverageGaps {
		if err := safefile.ValidRepoPath(gap.Path); err != nil {
			return fmt.Errorf("coverage gap path: %w", err)
		}
		if gap.AddedLines < 1 {
			return fmt.Errorf("coverage gap in %s reports %d added lines, so there was nothing to cover",
				gap.Path, gap.AddedLines)
		}
		if len(gap.UncoveredLines) == 0 {
			return fmt.Errorf("coverage gap in %s lists no uncovered line, so it is not a gap", gap.Path)
		}
		if len(gap.UncoveredLines) > gap.AddedLines {
			return fmt.Errorf(
				"coverage gap in %s reports %d uncovered lines out of %d added; a covered "+
					"proportion above one is not a measurement",
				gap.Path, len(gap.UncoveredLines), gap.AddedLines)
		}
		for _, line := range gap.UncoveredLines {
			if line < 1 {
				return fmt.Errorf("coverage gap in %s names line %d, which names no line", gap.Path, line)
			}
		}
	}
	return nil
}

// requiredRigorV1Capabilities are the additive v1 capabilities required when
// `dcverify health` advertises its capabilities array.
var requiredRigorV1Capabilities = []string{"strength", "substance"}

type rigorHealthReply struct {
	OK                     bool     `json:"ok"`
	Error                  string   `json:"error,omitempty"`
	ID                     string   `json:"id,omitempty"`
	Component              string   `json:"component,omitempty"`
	Version                string   `json:"version,omitempty"`
	Verifier               string   `json:"verifier"`
	SchemaVersion          *int     `json:"schema_version"`
	EvidenceSchemaVersions []int    `json:"evidence_schema_versions,omitempty"`
	Capabilities           []string `json:"capabilities,omitempty"`
}

// available reports whether the verifier can be reached, by asking it to
// identify itself rather than by the absence of an error.
func (c rigorClient) available(ctx context.Context) error {
	if c.Binary == "" {
		return errors.New("no dcverify binary configured")
	}
	res := runProc(ctx, procSpec{
		argv: []string{c.Binary, "health"}, env: childenv.Inherit(), timeout: 10 * time.Second,
		stdoutLimit: maxRigorHealthOutput, stderrLimit: maxRigorStderr,
	})
	switch {
	case res.timedOut:
		return fmt.Errorf("%s health timed out", c.Binary)
	case res.err != nil:
		return res.err
	case res.stdoutNote != "":
		return fmt.Errorf("%s health replied with more than %d bytes", c.Binary, maxRigorHealthOutput)
	}
	out := res.stdout
	var health rigorHealthReply
	if err := json.Unmarshal(bytes.TrimSpace(out), &health); err != nil {
		return fmt.Errorf("unparseable health reply: %w", err)
	}
	if !health.OK || health.Verifier != "dc-verify" {
		return fmt.Errorf("%s identified itself as %q, not %q", c.Binary, health.Verifier, "dc-verify")
	}
	if health.SchemaVersion == nil {
		return fmt.Errorf("%s reported no schema_version, so this harness cannot tell whether it speaks schema %d",
			c.Binary, rigorSchemaVersion)
	}
	if *health.SchemaVersion != rigorSchemaVersion {
		return fmt.Errorf("%s speaks schema %d, this harness speaks %d",
			c.Binary, *health.SchemaVersion, rigorSchemaVersion)
	}
	if health.Capabilities != nil {
		var missing []string
		for _, req := range requiredRigorV1Capabilities {
			if !slices.Contains(health.Capabilities, req) {
				missing = append(missing, req)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf(
				"%s speaks schema %d but is missing required v1 capabilities %v; "+
					"rebuild dcverify (`cargo build -p dc-verify --bin dcverify`) or point MANVI_VERIFY_BINARY at a newer binary",
				c.Binary, rigorSchemaVersion, missing)
		}
	}
	return nil
}

// VerifierAvailable reports whether the rigor gates can run, by asking the
// binary to identify itself. It is exported so `harness doctor` reports the
// same fact the verifier will act on, rather than a second opinion.
func VerifierAvailable(ctx context.Context, binary string) error {
	return rigorClient{Binary: binary}.available(ctx)
}

// rigorSchemaVersion must match dcverify's. A mismatch is refused rather than
// decoded through the wrong shape.
const rigorSchemaVersion = 1

// gapsFrom turns rigor findings into the typed gaps and next actions the rest
// of the surface already routes on, so an agent does not learn a second
// vocabulary for the same kind of answer.
//
// A coverage finding is reported and never blocks. This took an
// enforceCoverage argument, carrying verify.diff_coverage.enforce, until
// DevCouncil retired that key (f7f427b) as one nothing read: the only caller
// resolved it to its default on every run, so the parameter had exactly one
// reachable value and promising the other was the whole defect. What is
// *reported* never depended on it — what was measured is a fact about the run
// rather than a policy choice — so only the consequence is fixed here.
func gapsFrom(taskID string, result *rigorResult) ([]Gap, []NextAction) {
	var gaps []Gap
	var actions []NextAction

	// Severity travels with Blocking so a gap cannot say "high" while claiming
	// not to block, or the reverse. An agent reads one field and a human reads
	// the other, and the two disagreeing is a report that tells them different
	// things about whether the work is finished.
	const coverageSeverity = "medium"

	for i, f := range result.Findings {
		blocking := f.Severity == "blocking"
		severity := "medium"
		if blocking {
			severity = "high"
		}
		gap := Gap{
			ID:       fmt.Sprintf("GAP-%s-%s-%d", taskID, strings.ToUpper(f.Gate), i+1),
			Type:     f.Gate,
			Severity: severity,
			Blocking: blocking,
			File:     f.Path,
			Detail:   fmt.Sprintf("%s:%d — %s (%s)", f.Path, f.Line, f.Message, f.Evidence),
		}
		gaps = append(gaps, gap)

		action := NextAction{
			GapID: gap.ID, Category: dc.CategoryForGapType(dc.GapTypeForRigorGate(f.Gate)),
			File: f.Path, Blocking: blocking,
			Tool: "devcouncil_read_file", Arguments: map[string]any{"path": f.Path},
			Action: dc.RigorActionText(f.Gate, f.Path, f.Line, f.Message),
		}
		actions = append(actions, action)
	}

	for _, path := range result.CoverageUnmeasured {
		gap := Gap{
			ID:       fmt.Sprintf("GAP-%s-COVERAGE-UNMEASURED-%s", taskID, strings.ReplaceAll(path, "/", "-")),
			Type:     "diff_coverage",
			Severity: coverageSeverity,
			// Not blocking. Unmeasured is a statement about the harness's
			// inputs — no coverage data was supplied — rather than about the
			// change, and blocking on it would stop every task until coverage
			// collection is wired up. It is reported, always, so the
			// distinction between "covered" and "never measured" survives.
			//
			// If a blocking coverage gate is ever wanted, it belongs in
			// dcverify with the gate itself, reached by finding the binary,
			// and not behind a host-side flag that leaves the gate running
			// exactly as before.
			Blocking: false,
			File:     path,
			Detail: fmt.Sprintf("%s changed but no coverage data was supplied; "+
				"this is not evidence the added lines ran", path),
		}
		gaps = append(gaps, gap)
		actions = append(actions, NextAction{
			GapID: gap.ID, Category: "diff_coverage", File: path, Blocking: false,
			Action: fmt.Sprintf("Characterize baseline behavior: Run the tests with coverage and confirm the added lines in %s execute across edge conditions.", path),
		})
	}

	for _, g := range result.CoverageGaps {
		gap := Gap{
			ID:       fmt.Sprintf("GAP-%s-COVERAGE-%s", taskID, strings.ReplaceAll(g.Path, "/", "-")),
			Type:     "diff_coverage",
			Severity: coverageSeverity,
			Blocking: false,
			File:     g.Path,
			Detail: fmt.Sprintf("%d of %d added lines in %s were not executed by any test (lines %v)",
				len(g.UncoveredLines), g.AddedLines, g.Path, g.UncoveredLines),
		}
		gaps = append(gaps, gap)
		actions = append(actions, NextAction{
			GapID: gap.ID, Category: "diff_coverage", File: g.Path, Blocking: false,
			Action: fmt.Sprintf("Stress-test and harden: Add adversarial tests exercising uncovered lines %v of %s.", g.UncoveredLines, g.Path),
		})
	}

	if s := result.Substance; s != nil && s.Judged && s.Low {
		gap := Gap{
			ID:       fmt.Sprintf("GAP-%s-SUBSTANCE", taskID),
			Type:     "low_substance",
			Severity: "low",
			Blocking: false,
			Detail: fmt.Sprintf(
				"%d of %d added lines are new work (trivial %d, moved %d, repeated %d, generated %d); "+
					"the rest is structure, relocation, repetition or generated output",
				s.SubstantiveLines, s.AddedLines, s.Trivial, s.Moved, s.Repeated, s.Generated),
		}
		gaps = append(gaps, gap)
		actions = append(actions, NextAction{
			GapID:    gap.ID,
			Category: dc.CategoryForGapType("low_substance"),
			Blocking: false,
			Action: "Check that the change does what the task asked. This is the expected shape " +
				"for a refactor, a file move or a dependency refresh — if that is what this is, " +
				"the measurement is describing it correctly and there is nothing to fix.",
		})
	}

	return gaps, actions
}
