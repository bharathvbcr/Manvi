package devcouncil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcverify"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/rpcworker"
)

// rigorClient runs the Rust verifier over a diff via DevCouncil's shared v2
// dcverify.Client, injecting Manvi's scrubbed process-group runner and
// multi-file Lean deadline model.
type rigorClient struct {
	Binary  string
	Timeout time.Duration
	// Root is the repository root, passed to the verifier so absolute LCOV
	// paths (llvm-cov and grcov emit those) reduce to the repo-relative form
	// the diff uses. Without it every such file reported as unmeasured.
	Root string
}

// Type aliases to DevCouncil's generated v2 dcverify wire types so Manvi
// carries no duplicate wire structs.
type (
	Finding       = dcverify.Finding
	CoverageGap   = dcverify.CoverageGap
	FileSubstance = dcverify.FileSubstance
	Substance     = dcverify.Substance
)

const (
	// maxRigorHealthOutput bounds the identity reply, which is one small
	// object; anything larger is not an honest answer to "who are you".
	maxRigorHealthOutput = 64 << 10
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

// client builds a DevCouncil v2 dcverify.Client wired with Manvi's scrubbed
// process-group runner and multi-file Lean deadline calculation.
func (c rigorClient) client() *dcverify.Client {
	cl := dcverify.New(c.Binary, c.Root)
	cl.Timeout = c.Timeout
	cl.HealthTimeout = 10 * time.Second
	cl.HealthMaxOutput = maxRigorHealthOutput
	cl.TimeoutFunc = func(command, stdin string) time.Duration {
		if command == "health" {
			return 10 * time.Second
		}
		d, _ := c.deadline(stdin)
		return d
	}
	cl.Runner = func(ctx context.Context, req dcverify.ExecRequest) dcverify.ExecResult {
		res := runProc(ctx, procSpec{
			argv:        append([]string{req.Binary}, req.Args...),
			stdin:       strings.NewReader(req.Stdin),
			env:         childenv.Inherit(),
			timeout:     req.Timeout,
			stdoutLimit: req.StdoutLimit,
			stderrLimit: req.StderrLimit,
		})
		return dcverify.ExecResult{
			Stdout:           res.stdout,
			Stderr:           res.stderr,
			StdoutOverflowed: res.stdoutNote != "",
			TimedOut:         res.timedOut,
			Err:              res.err,
		}
	}
	return cl
}

// run feeds a diff to the verifier and returns its findings.
//
// An unparseable diff is an error rather than an empty result, and the caller
// turns that into a named degradation. The distinction is the whole contract:
// an empty finding list means these gates ran and found nothing.
func (c rigorClient) run(ctx context.Context, diff string, planned []string, coverage string) (*dcverify.Result, error) {
	if c.Binary == "" {
		return nil, dcverify.ErrNoBinary
	}
	timeout, lean := c.deadline(diff)
	res, used, err := c.runViaWorker(ctx, diff, planned, coverage)
	if !used {
		res, err = c.client().Check(ctx, dcverify.Request{
			Diff:         diff,
			Planned:      planned,
			CoveragePath: coverage,
		})
	}
	if err != nil {
		if errors.Is(err, dcverify.ErrTimeout) && lean != nil && lean.files > 0 {
			return nil, &leanBoundError{bound: timeout, exceeds: *lean}
		}
		return nil, err
	}
	return res, nil
}

// available reports whether the verifier can be reached, by asking it to
// identify itself rather than by the absence of an error.
func (c rigorClient) available(ctx context.Context) error {
	if used, err := c.availableViaWorker(ctx); used {
		return err
	}
	cl := c.client()
	var procErr error
	baseRunner := cl.Runner
	cl.Runner = func(ctx context.Context, req dcverify.ExecRequest) dcverify.ExecResult {
		res := baseRunner(ctx, req)
		procErr = res.Err
		return res
	}
	if err := cl.Available(ctx); err != nil {
		return err
	}
	if procErr != nil {
		return fmt.Errorf("%s health failed: %w", c.Binary, procErr)
	}
	return nil
}

// runViaWorker executes a dcverify check over the persistent `dcverify serve`
// worker while keeping dcverify.Client's wire decoding and validation intact.
// Returns (result, true, err) when the persistent worker handled the request,
// or (nil, false, nil) when the binary does not support `dcverify serve` and
// the caller should fall back to per-invocation CLI execution.
func (c rigorClient) runViaWorker(ctx context.Context, diff string, planned []string, coverage string) (*dcverify.Result, bool, error) {
	var unsupported bool
	cl := c.client()
	cl.Runner = func(callCtx context.Context, req dcverify.ExecRequest) dcverify.ExecResult {
		runCtx := callCtx
		var cancel context.CancelFunc
		if req.Timeout > 0 {
			runCtx, cancel = context.WithTimeout(callCtx, req.Timeout)
			defer cancel()
		}
		sup, ok, timedOut := getRigorSupervisor(runCtx, c.Binary, c.Root)
		if timedOut {
			return dcverify.ExecResult{TimedOut: true, Err: context.DeadlineExceeded}
		}
		if !ok {
			unsupported = true
			return dcverify.ExecResult{Err: rpcworker.ErrUnsupported}
		}
		params := map[string]any{
			"diff": req.Stdin,
		}
		if c.Root != "" {
			params["root"] = c.Root
		}
		if len(planned) > 0 {
			params["planned"] = planned
		}
		if coverage != "" {
			params["coverage"] = coverage
		}
		raw, err := sup.Call(runCtx, "check", params)
		if err != nil {
			if errors.Is(err, rpcworker.ErrUnsupported) {
				unsupported = true
				return dcverify.ExecResult{Err: err}
			}
			if errors.Is(err, context.DeadlineExceeded) && callCtx.Err() == nil {
				// Tear down the worker's entire process group (including any
				// wedged Lean kernel child processes) and let the next call
				// start a clean worker.
				sup.KillAndRestart()
				return dcverify.ExecResult{TimedOut: true, Err: err}
			}
			if errors.Is(err, rpcworker.ErrFrameTooLarge) {
				return dcverify.ExecResult{StdoutOverflowed: true, Err: err}
			}
			var rpcErr *rpcworker.RPCError
			if errors.As(err, &rpcErr) {
				return dcverify.ExecResult{Stderr: []byte(rpcErr.Message), Err: err}
			}
			return dcverify.ExecResult{Err: err}
		}
		if req.StdoutLimit > 0 && len(raw) > req.StdoutLimit {
			return dcverify.ExecResult{StdoutOverflowed: true, Err: fmt.Errorf("verifier output exceeded %d bytes", req.StdoutLimit)}
		}
		return dcverify.ExecResult{Stdout: raw}
	}

	res, err := cl.Check(ctx, dcverify.Request{
		Diff:         diff,
		Planned:      planned,
		CoveragePath: coverage,
	})
	if unsupported {
		return nil, false, nil
	}
	return res, true, err
}

// availableViaWorker executes a dcverify health check over the persistent
// `dcverify serve` worker, returning (true, err) if handled or (false, nil)
// if the binary does not support persistent worker mode.
func (c rigorClient) availableViaWorker(ctx context.Context) (bool, error) {
	probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
	defer probeCancel()
	sup, ok, timedOut := getRigorSupervisor(probeCtx, c.Binary, c.Root)
	if timedOut {
		return true, dcverify.ErrTimeout
	}
	if !ok {
		return false, nil
	}

	var unsupported bool
	cl := c.client()
	cl.Runner = func(callCtx context.Context, req dcverify.ExecRequest) dcverify.ExecResult {
		runCtx := callCtx
		var cancel context.CancelFunc
		if req.Timeout > 0 {
			runCtx, cancel = context.WithTimeout(callCtx, req.Timeout)
			defer cancel()
		}
		raw, err := sup.Call(runCtx, "health", map[string]any{})
		if err != nil {
			if errors.Is(err, rpcworker.ErrUnsupported) {
				unsupported = true
				return dcverify.ExecResult{Err: err}
			}
			if errors.Is(err, context.DeadlineExceeded) && callCtx.Err() == nil {
				sup.KillAndRestart()
				return dcverify.ExecResult{TimedOut: true, Err: err}
			}
			return dcverify.ExecResult{Err: err}
		}
		if req.StdoutLimit > 0 && len(raw) > req.StdoutLimit {
			return dcverify.ExecResult{StdoutOverflowed: true, Err: fmt.Errorf("health reply exceeded %d bytes", req.StdoutLimit)}
		}
		return dcverify.ExecResult{Stdout: raw}
	}

	err := cl.Available(ctx)
	if unsupported {
		return false, nil
	}
	return true, err
}

// VerifierAvailable reports whether the rigor gates can run, by asking the
// binary to identify itself. It is exported so `harness doctor` reports the
// same fact the verifier will act on, rather than a second opinion.
func VerifierAvailable(ctx context.Context, binary string) error {
	return rigorClient{Binary: binary}.available(ctx)
}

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
func gapsFrom(taskID string, result *dcverify.Result) ([]Gap, []NextAction) {
	var gaps []Gap
	var actions []NextAction

	// Severity travels with Blocking so a gap cannot say "high" while claiming
	// not to block, or the reverse. An agent reads one field and a human reads
	// the other, and the two disagreeing is a report that tells them different
	// things about whether the work is finished.
	const coverageSeverity = "medium"

	for i, f := range result.Findings {
		blocking := f.Severity == dcverify.SeverityBlocking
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

	cov := result.Coverage()
	for _, path := range cov.Unmeasured {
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

	for _, g := range cov.Gaps {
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

	if s := result.Substance; s.Judged && s.Low {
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
