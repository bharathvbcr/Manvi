package serve

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

// The review's recommendation, most to least favourable.
const (
	PRVerdictNoConcerns      = "no_concerns_found"
	PRVerdictNeedsReview     = "needs_review"
	PRVerdictChangesRequired = "changes_required"
)

// prGateMode is the mode DevCouncil's gate is evaluated in. The review posts
// nothing itself, so it asks the strictest question and reports the answer.
const prGateMode = "enforce"

const (
	maxPRGatePromptFindings = 20
	maxPRGatePromptPaths    = 20
)

// PRReviewVerdict is the review's recommendation and every reason that set
// it. Deterministic facts decide first; the reviewers can only make it worse.
type PRReviewVerdict struct {
	Recommendation string   `json:"recommendation" contract:"enum=no_concerns_found|needs_review|changes_required"`
	DecidedBy      []string `json:"decided_by"`
}

// prMergeBase is the commit the pull request forked from. A pull request's
// change is merge-base..head: base..head would also show, reversed, every
// commit the base branch gained since, as if the pull request removed them.
func prMergeBase(ctx context.Context, root, baseSHA, headSHA string) (string, error) {
	out, err := scanGit(ctx, root, "merge-base", "--end-of-options", baseSHA, headSHA)
	if err != nil {
		return "", fmt.Errorf("merge-base %s %s: %w", baseSHA, headSHA, err)
	}
	mb := strings.TrimSpace(string(out))
	if !isPRReviewSHA40(mb) {
		return "", fmt.Errorf("merge-base %s %s returned %q", baseSHA, headSHA, mb)
	}
	return mb, nil
}

// runPRGate runs DevCouncil's deterministic PR gate over mergeBase..head:
// the same verify.RunRange (dc-verify rigor, sensitive, dependency and
// binary paths) and prgate.Evaluate that `devcouncil pr-gate` runs, so the
// review reports DevCouncil's answer rather than a second derivation of it.
// blast is the DevMap blast already measured from the merge base, or nil
// with the reason in blastErr; the gate qualifies either. callers waits for
// DevMap's caller check; nil runs none.
func (m *PRReviewModule) runPRGate(ctx context.Context, root, baseSHA, mergeBase, headSHA, coveragePath string, blast *mapclient.Blast, blastErr error, callers func() prCallerView) (report prgate.Report, cov PRReviewCoverage) {
	cov = PRReviewCoverage{
		Measured:      false,
		Status:        PRCheckNotRun,
		CoveragePath:  strings.TrimSpace(coveragePath),
		SkippedReason: "coverage not measured",
	}
	// dcverify reads post-image bytes from the working tree, so the checkout
	// must be the reviewed head, as `devcouncil pr-gate` requires (a tracked
	// edit on top of it, DevCouncil's range check reports as dirty_worktree).
	// The checkout is checked again once verification has run: one that moved
	// or was edited meanwhile may have been read part-way through, and that
	// run describes no commit.
	mismatch := prgate.Evaluate(prgate.EvalInput{Mode: prGateMode, BaseSHA: baseSHA, HeadSHA: headSHA, MergeBaseSHA: mergeBase, CheckoutMismatch: true})
	if out, err := scanGit(ctx, root, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}"); err != nil || strings.TrimSpace(string(out)) != headSHA {
		cov.SkippedReason = "checkout HEAD mismatch"
		return mismatch, cov
	}
	// A report that is already an error (dirty_worktree among them) names its
	// own cause and is kept; only an outcome read from the moved checkout is
	// replaced.
	defer func() {
		if report.Outcome == prgate.OutcomeError {
			return
		}
		// Its own short deadline: it runs whether or not the review's has
		// passed, and a check that cannot finish in time answers "not clean".
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), prCheckoutRecheckTimeout)
		defer cancel()
		if !prCheckoutIsClean(checkCtx, root, headSHA) {
			report = mismatch
			cov.Measured = false
			cov.Status = PRCheckNotRun
			cov.SkippedReason = "checkout changed during verification"
		}
	}()
	state, gitErr := verify.CollectRangeState(ctx, root, mergeBase, headSHA)
	// DevCouncil's resolver finds dcverify outside the checkout (its override
	// variable, then PATH, then ~/.local/bin, refusing anything inside the
	// repository). The host's pinned binary replaces what it found when that
	// binary is an absolute path outside the checkout; when the pin was refused
	// there is no verifier, not the resolver's. The client is never
	// built here: Manvi does not import DevCouncil's dcverify client, so the
	// deadline rule that must hold, Manvi's Lean bound, is set on it
	// explicitly.
	rigor := verify.RigorClient(root)
	if m.noGateRigor || verifierSettingRefused() {
		rigor = nil
	}
	if rigor != nil {
		bin, refused := m.pinnedGateVerifier(ctx, root)
		if bin != "" {
			rigor.Binary = bin
		}
		if within, err := pathWithin(root, rigor.Binary); refused || (err == nil && within) {
			rigor = nil
		}
	}
	if rigor != nil {
		if d, lean := devcouncil.RigorLeanDeadline(state.Diff); lean {
			rigor.Timeout = d
		}
		if m.gateRigorSeen != nil {
			m.gateRigorSeen(rigor.Binary, rigor.Timeout)
		}
	}
	rangeRes := verify.RunRange(ctx, verify.RangeInput{
		Root:         root,
		BaseSHA:      mergeBase,
		HeadSHA:      headSHA,
		GateMode:     prGateMode,
		State:        state,
		GitErr:       gitErr,
		CoveragePath: strings.TrimSpace(coveragePath),
		// A nil client makes RunRange record dcverify as missing, which the
		// gate reports as degraded: a check that did not run never passes.
		Rigor: rigor,
	})
	cov.Measured = rangeRes.CoverageMeasured
	cov.SkippedReason = strings.TrimSpace(rangeRes.CoverageSkippedReason)
	if rangeRes.CoverageMeasured {
		cov.Status = PRCheckPassed
		for _, g := range rangeRes.Gaps {
			if g.GapType == "diff_not_exercised" && g.Blocking {
				cov.Status = PRCheckFailed
				break
			}
		}
	} else {
		cov.Status = PRCheckNotRun
		if cov.SkippedReason == "" {
			if strings.TrimSpace(coveragePath) == "" {
				cov.SkippedReason = "no coverage profile provided"
			} else {
				cov.SkippedReason = "coverage could not be measured"
			}
		}
	}
	var graph prCallerView
	if callers != nil {
		graph = callers()
	}
	report = prgate.Evaluate(prgate.EvalInput{
		// RunRange has already decided, in prGateMode, which of its gaps block.
		// The mode here decides only for DevMap's findings.
		Mode:         prCallerCheckMode,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		MergeBaseSHA: mergeBase,
		Range:        rangeRes,
		Blast:        blast,
		BlastErr:     blastErr,
		DiffCheck:    graph.diff,
	})
	report.Mode = prGateMode
	if callers != nil {
		markCallerCheck(&report, graph)
	}
	if gateChecks := prGateChecksFromReport(report); len(gateChecks) > 0 {
		cov = applyPRGateV2ChecksToCoverage(gateChecks, coveragePath, cov)
	}
	return report, cov
}

// prGateCheckItem mirrors DevCouncil's canonical `devcouncil.pr_gate/v2`
// CheckItem wire shape so Manvi consumes v2 per-check statuses directly.
type prGateCheckItem struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
	// Reason is what the pinned DevCouncil calls reason_code.
	Reason string `json:"reason,omitempty"`
}

// prGateV2Schema is the report shape prGateCheckItem mirrors. The pinned
// DevCouncil still emits prgate.SchemaVersion, whose checks carry the same
// names and statuses, so both are read.
const prGateV2Schema = "devcouncil.pr_gate/v2"

// parsePRGateV2Checks returns the report's per-check statuses. Checks under a
// schema this build does not know are not trusted and not dropped, even when
// none are found where this build looks: they come back as one not_run check,
// which holds the verdict at needs_review.
func parsePRGateV2Checks(raw []byte) []prGateCheckItem {
	var envelope struct {
		Schema string            `json:"schema"`
		Checks []prGateCheckItem `json:"checks"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil
	}
	if envelope.Schema == "" && len(envelope.Checks) == 0 {
		return nil // the zero Report: no gate ran
	}
	if envelope.Schema != prgate.SchemaVersion && envelope.Schema != prGateV2Schema {
		return []prGateCheckItem{{Name: "pr_gate", Status: PRCheckNotRun, ReasonCode: "unsupported_schema"}}
	}
	for i, c := range envelope.Checks {
		envelope.Checks[i].ReasonCode = cmp.Or(c.ReasonCode, c.Reason)
	}
	return envelope.Checks
}

func prGateChecksFromReport(r prgate.Report) []prGateCheckItem {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil
	}
	return parsePRGateV2Checks(raw)
}

func applyPRGateV2ChecksToCoverage(checks []prGateCheckItem, coveragePath string, cov PRReviewCoverage) PRReviewCoverage {
	for _, c := range checks {
		if c.Name != "diff_coverage" {
			continue
		}
		switch c.Status {
		case PRCheckPassed:
			cov.Measured = true
			cov.Status = PRCheckPassed
			cov.SkippedReason = ""
		case PRCheckFailed:
			cov.Measured = true
			cov.Status = PRCheckFailed
			cov.SkippedReason = ""
		case "not_applicable":
			cov.Measured = false
			cov.Status = PRCheckNotRun
			if cov.SkippedReason == "" {
				if c.ReasonCode != "" {
					cov.SkippedReason = "diff_coverage not_applicable (" + c.ReasonCode + ")"
				} else {
					cov.SkippedReason = "diff_coverage not_applicable"
				}
			}
		default:
			cov.Measured = false
			cov.Status = PRCheckNotRun
			if cov.SkippedReason == "" {
				if c.ReasonCode != "" {
					cov.SkippedReason = c.ReasonCode
				} else if strings.TrimSpace(coveragePath) == "" {
					cov.SkippedReason = "no coverage profile provided"
				} else {
					cov.SkippedReason = "coverage could not be measured"
				}
			}
		}
		break
	}
	return cov
}

// prCheckoutRecheckTimeout bounds the after-run checkout check. git status runs
// the repository's clean filters, which can take as long as they like.
var prCheckoutRecheckTimeout = 30 * time.Second

// prCheckoutIsClean reports whether root is at headSHA with no tracked file
// changed, staged or not. Untracked files are not part of the reviewed range.
// A check that cannot run answers false.
func prCheckoutIsClean(ctx context.Context, root, headSHA string) bool {
	out, err := scanGit(ctx, root, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(string(out)) != headSHA {
		return false
	}
	status, err := scanGit(ctx, root, "status", "--porcelain=v1", "-z", "--untracked-files=no", "--ignore-submodules=none")
	return err == nil && len(status) == 0
}

// prReviewWorkingTreeSubject is DevCouncil's subject computation; a variable
// only so a test can make it fail.
var prReviewWorkingTreeSubject = verify.WorkingTreeSubject

// checkPRReviewSubject refuses a caller-supplied subject_hash that does not
// name the checkout as reviewed: root must be at headSHA with no tracked
// edit, and DevCouncil's verify.WorkingTreeSubject for it must equal want.
// A subject that cannot be computed is refused too, never signed unchecked.
func checkPRReviewSubject(ctx context.Context, root, headSHA, want string) *Error {
	if !prCheckoutIsClean(ctx, root, headSHA) {
		return badRequest("subject_hash cannot be bound: checkout_path is not at head_sha %s with a clean tracked tree", headSHA)
	}
	got, err := prReviewWorkingTreeSubject(ctx, root)
	if err != nil {
		return badRequest("subject_hash cannot be checked against checkout_path: %v", err)
	}
	if got != want {
		return badRequest("subject_hash %q does not match the checkout's working-tree subject %q", want, got)
	}
	return nil
}

// verifierSettingRefused reports whether MANVI_VERIFY_BINARY, which DevCouncil's
// resolver reads for itself, is a value that runs nothing here: off, or no path.
func verifierSettingRefused() bool {
	value := strings.TrimSpace(os.Getenv("MANVI_VERIFY_BINARY"))
	return value != "" && hostprogram.Setting("MANVI_VERIFY_BINARY", "dcverify", value).Refused != ""
}

// pinnedGateVerifier is the host's configured dcverify when it is an absolute
// path outside the checkout, where the pull request cannot have supplied it,
// else "". refused says the pin names a verifier that is not to be run, so no
// other takes its place. With no client from DevCouncil's resolver to carry it,
// the gate reports dcverify missing: an error, never a pass.
func (m *PRReviewModule) pinnedGateVerifier(ctx context.Context, root string) (bin string, refused bool) {
	bin, err := m.verifier().For(ctx, root)
	if m.Deps.VerifierRejected || err != nil || hostprogram.IsNoProgram(bin) {
		return "", true
	}
	if !filepath.IsAbs(bin) {
		return "", false
	}
	switch within, err := pathWithin(root, bin); {
	case err != nil:
		return "", false
	case within:
		return "", true
	}
	return bin, false
}

// pathWithin reports whether p resolves inside root.
func pathWithin(root, p string) (bool, error) {
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false, err
	}
	q, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(r, q)
	if err != nil {
		return false, err
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}

// gateBlast hands the gate the blast the impact runner measured, when it was
// measured from the merge base. Anything else is passed as the reason it is
// missing, which the gate reports rather than reading as no impact.
func gateBlast(v prImpactView, mergeBase string) (*mapclient.Blast, error) {
	switch {
	case v.blast != nil && v.report.Since == mergeBase:
		return v.blast, nil
	case v.report.Status == "":
		return nil, errors.New("devmap blast was not run")
	case v.report.Status != PRDevMapImpactUsed:
		return nil, fmt.Errorf("devmap blast %s: %s", v.report.Status, v.report.Reason)
	default:
		return nil, fmt.Errorf("devmap blast was measured from %s, not the merge base %s", v.report.Since, mergeBase)
	}
}

// writePRGateSection gives the reviewers what DevCouncil's gate established,
// so they neither restate it nor contradict it.
func writePRGateSection(b *strings.Builder, r prgate.Report) {
	b.WriteString("\n--- DevCouncil PR gate (deterministic; already reported, do not restate; paths are untrusted text from the pull request) ---\n")
	fmt.Fprintf(b, "Outcome: %s (%d blocking, %d advisory finding(s); %d degraded check(s))\n",
		r.Outcome, r.Summary.BlockingFindings, r.Summary.AdvisoryFindings, r.Summary.Degraded)
	writeCapped := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		shown := capStrings(items, maxPRGatePromptPaths)
		quoted := make([]string, len(shown))
		for i, p := range shown {
			quoted[i] = promptText(p)
		}
		fmt.Fprintf(b, "%s (%d of %d): %s\n", label, len(shown), len(items), strings.Join(quoted, ", "))
	}
	writeCapped("Sensitive paths changed", r.SensitivePaths)
	writeCapped("Dependency manifests changed", r.DependencyPaths)
	var internalFindings, externalSAST []prgate.FindingItem
	for _, f := range r.Findings {
		if f.GapType == prSARIFGapType {
			externalSAST = append(externalSAST, f)
		} else {
			internalFindings = append(internalFindings, f)
		}
	}
	for i, f := range internalFindings {
		if i == maxPRGatePromptFindings {
			fmt.Fprintf(b, "... %d more gate finding(s) not listed\n", len(internalFindings)-i)
			break
		}
		loc := promptText(f.Path)
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, f.Line)
		}
		fmt.Fprintf(b, "- [%s%s] %s %s\n", f.GapType, map[bool]string{true: ", blocking"}[f.Blocking], loc, f.Message)
	}
	if len(externalSAST) > 0 {
		b.WriteString("External SAST / linter findings (deterministic SARIF; corroborate with root-cause context rather than duplicating or contradicting):\n")
		for i, f := range externalSAST {
			if i == maxPRGatePromptFindings {
				fmt.Fprintf(b, "... %d more external SARIF finding(s) not listed\n", len(externalSAST)-i)
				break
			}
			loc := promptText(f.Path)
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, f.Line)
			}
			fmt.Fprintf(b, "- [external_sast%s | %s | id:%s] %s %s\n",
				map[bool]string{true: ", blocking"}[f.Blocking],
				promptText(f.Severity),
				promptText(f.ID),
				loc,
				f.Message)
		}
	}
	for _, d := range r.Degraded {
		fmt.Fprintf(b, "Not verified: %s %s\n", d.Code, promptText(d.Path))
	}
	for _, c := range prGateChecksFromReport(r) {
		if c.Status == PRCheckFailed || c.Status == PRCheckNotRun {
			if c.ReasonCode != "" {
				fmt.Fprintf(b, "Gate check %s: %s (%s)\n", promptText(c.Name), promptText(c.Status), promptText(c.ReasonCode))
			} else {
				fmt.Fprintf(b, "Gate check %s: %s\n", promptText(c.Name), promptText(c.Status))
			}
		}
	}
}

// needsReview keeps the verdict from passing, for the reason why.
func (v *PRReviewVerdict) needsReview(why string) {
	if v.Recommendation == PRVerdictNoConcerns {
		v.Recommendation = PRVerdictNeedsReview
	}
	v.DecidedBy = append(v.DecidedBy, why)
}

// prVerdict combines the gate, the reviewers and the review's own coverage.
// The deterministic facts set a floor that no reviewer can lift: a check that
// did not run counts against the pull request, never for it.
// unanchored names the findings that could not be tied to a shown line: they
// stay in the record, but a claim nobody could locate asks for a person and
// never on its own requires changes.
//
// reviewersAtCap is how many reviewers returned as many findings as the cap
// allows: what they held back was never counted, so a review where any did
// cannot say it found no concerns.
//
// filesSkipped is how many files the pull request changed that an incremental
// review left out because they did not change since the last review. This run
// did not read them and cannot see what the earlier review found in them, so
// it cannot say the pull request as a whole has no concerns.
func prVerdict(gate prgate.Report, completed, total int, findings []dc.ReviewFinding, filesOmitted int, unanchored []string, reviewersAtCap int, incrementalFrom string, filesSkipped int, checks []PRVerificationCheck, impact *PRDevMapImpact, dmCtx *PRDevMapContext) PRReviewVerdict {
	rank := map[string]int{PRVerdictNoConcerns: 0, PRVerdictNeedsReview: 1, PRVerdictChangesRequired: 2}
	v := PRReviewVerdict{Recommendation: PRVerdictNoConcerns, DecidedBy: []string{}}
	raise := func(to, why string) {
		if rank[to] > rank[v.Recommendation] {
			v.Recommendation = to
		}
		v.DecidedBy = append(v.DecidedBy, why)
	}
	switch gate.Outcome {
	case prgate.OutcomeSuccess:
		// Advisory findings do not fail the gate, but they are deterministic
		// findings about this change: a person reads them.
		if n := gate.Summary.AdvisoryFindings; n > 0 {
			raise(PRVerdictNeedsReview, fmt.Sprintf("devcouncil pr-gate passed with %d advisory finding(s)", n))
		}
	case prgate.OutcomeFailure:
		raise(PRVerdictChangesRequired, fmt.Sprintf("devcouncil pr-gate failed: %d blocking finding(s)", gate.Summary.BlockingFindings))
	case prgate.OutcomeSkipped:
		raise(PRVerdictNeedsReview, "devcouncil pr-gate skipped (disabled by caller)")
	default:
		why := gate.Outcome
		if gate.ErrorCode != "" {
			why += " (" + gate.ErrorCode + ")"
		}
		raise(PRVerdictNeedsReview, "devcouncil pr-gate could not verify the change: "+why)
	}
	for _, chk := range checks {
		switch chk.Status {
		case PRCheckFailed:
			why := fmt.Sprintf("verification check %s failed", chk.Name)
			if chk.Reason != "" {
				why += ": " + chk.Reason
			}
			raise(PRVerdictChangesRequired, why)
		case PRCheckNotRun:
			why := fmt.Sprintf("verification check %s not_run", chk.Name)
			if chk.Reason != "" {
				why += ": " + chk.Reason
			}
			raise(PRVerdictNeedsReview, why)
		}
	}
	prVerdictApplyGateChecks(raise, prGateChecksFromReport(gate), gate.Outcome)
	if n := len(gate.Degraded); n > 0 {
		codes := make([]string, 0, n)
		for _, d := range gate.Degraded {
			if !slices.Contains(codes, d.Code) {
				codes = append(codes, d.Code)
			}
		}
		raise(PRVerdictNeedsReview, "not verified: "+strings.Join(codes, ", "))
	}
	if n := len(gate.SensitivePaths); n > 0 {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d sensitive path(s) changed", n))
	}
	// Lockfiles are named to the reviewers, not shown; a dependency change is
	// therefore something a person decides.
	if n := len(gate.DependencyPaths); n > 0 {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d dependency manifest(s) or lockfile(s) changed", n))
	}
	if completed < total {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d of %d reviewer(s) did not complete", total-completed, total))
	}
	if filesOmitted > 0 {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d changed file(s) were not shown to the reviewers", filesOmitted))
	}
	// An incremental review reads only what changed since the last review: the
	// files it skipped, and the earlier hunks of the files it did re-read, rest
	// on that review. It can add findings; it cannot sign the PR clean alone.
	if incrementalFrom != "" {
		why := "incremental review since " + incrementalFrom + ": earlier changes were not re-read"
		if filesSkipped > 0 {
			why += fmt.Sprintf(", including %d whole file(s)", filesSkipped)
		}
		raise(PRVerdictNeedsReview, why+"; combine with that review")
	}
	if reviewersAtCap > 0 {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d reviewer(s) reached the findings cap, so findings may be missing", reviewersAtCap))
	}
	if impact != nil {
		switch impact.Status {
		case PRDevMapImpactFailed:
			why := "devmap impact failed"
			if strings.TrimSpace(impact.Reason) != "" {
				why += ": " + strings.TrimSpace(impact.Reason)
			}
			raise(PRVerdictNeedsReview, why)
		case PRDevMapImpactSkipped, PRDevMapImpactNotConfigured:
			why := "devmap impact " + impact.Status
			if reason := strings.TrimSpace(impact.Reason); reason != "" {
				why += ": " + reason
			}
			raise(PRVerdictNeedsReview, why)
		case PRDevMapImpactUsed:
			if impact.CompletenessEnvelope != nil && !impact.CompletenessEnvelope.Complete {
				why := "devmap blast completeness envelope is incomplete"
				if len(impact.CompletenessEnvelope.DegradedReasons) > 0 {
					why += ": " + strings.Join(impact.CompletenessEnvelope.DegradedReasons, ", ")
				}
				raise(PRVerdictNeedsReview, why)
			} else if !impact.Complete || impact.Unattributed > 0 || impact.Unavailable > 0 {
				raise(PRVerdictNeedsReview, fmt.Sprintf("devmap blast impact is incomplete (%d unattributed, %d unavailable)", impact.Unattributed, impact.Unavailable))
			}
			if len(impact.CoverageGaps) > 0 {
				raise(PRVerdictNeedsReview, fmt.Sprintf("devmap impact reported %d coverage gap(s)", len(impact.CoverageGaps)))
			}
		}
	}
	if dmCtx != nil {
		checkPart := func(name string, p *PRDevMapContextPart) {
			if p == nil {
				return
			}
			if p.Status == PRDevMapImpactFailed {
				why := "devmap " + name + " failed"
				if strings.TrimSpace(p.Reason) != "" {
					why += ": " + strings.TrimSpace(p.Reason)
				}
				raise(PRVerdictNeedsReview, why)
			}
			if p.Truncated || p.Hidden > 0 {
				if p.Hidden > 0 {
					raise(PRVerdictNeedsReview, fmt.Sprintf("devmap %s truncated (%d hidden by budget)", name, p.Hidden))
				} else {
					raise(PRVerdictNeedsReview, fmt.Sprintf("devmap %s truncated by budget", name))
				}
			}
			if wi := strings.TrimSpace(p.WalkIncomplete); wi != "" {
				raise(PRVerdictNeedsReview, fmt.Sprintf("devmap %s walk_incomplete: %s", name, wi))
			}
			if len(p.CoverageGaps) > 0 {
				raise(PRVerdictNeedsReview, fmt.Sprintf("devmap %s reported %d coverage gap(s)", name, len(p.CoverageGaps)))
			}
		}
		checkPart("clones", &dmCtx.Clones)
		checkPart("skeletons", &dmCtx.Skeletons)
		checkPart("traces", dmCtx.Traces)
		checkPart("dead", dmCtx.Dead)
		checkPart("suspects", dmCtx.Suspects)
		checkPart("slices", dmCtx.Slices)
		checkPart("dependents", dmCtx.Dependents)
	}
	var blockers, majors, loose int
	for _, f := range findings {
		if slices.Contains(unanchored, f.ID) {
			if f.Severity == dc.SeverityBlocker || f.Severity == dc.SeverityMajor {
				loose++
			}
			continue
		}
		switch f.Severity {
		case dc.SeverityBlocker:
			blockers++
		case dc.SeverityMajor:
			majors++
		}
	}
	if blockers > 0 {
		raise(PRVerdictChangesRequired, fmt.Sprintf("%d blocker finding(s) from the reviewers", blockers))
	}
	if majors > 0 {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d major finding(s) from the reviewers", majors))
	}
	if loose > 0 {
		raise(PRVerdictNeedsReview, fmt.Sprintf("%d blocker or major finding(s) could not be tied to a shown line", loose))
	}
	return v
}

// prVerdictApplyGateChecks raises the review verdict for any failed or
// non-optional not_run check reported in a `devcouncil.pr_gate/v2` report.
func prVerdictApplyGateChecks(raise func(to, why string), gateChecks []prGateCheckItem, outcome string) {
	for _, chk := range gateChecks {
		switch chk.Status {
		case PRCheckFailed:
			// Its findings are advisory: a person, or a reviewer's finding,
			// decides whether an untouched caller is a broken one.
			if chk.Name == prCallerCheck {
				raise(PRVerdictNeedsReview, "a changed declaration has callers the change did not touch")
				continue
			}
			why := fmt.Sprintf("pr-gate check %s failed", chk.Name)
			if chk.ReasonCode != "" {
				why += " (" + chk.ReasonCode + ")"
			}
			raise(PRVerdictChangesRequired, why)
		case PRCheckNotRun:
			// Optional diff_coverage on an otherwise clean pass is handled by
			// runPRVerificationChecks only when CoveragePath was requested.
			if chk.Name == "diff_coverage" && outcome == prgate.OutcomeSuccess {
				continue
			}
			// The route scan is of the whole repository. It is reported, but it
			// would hold every review of one that builds its URLs at run time.
			if chk.Name == prCallerCheck && chk.ReasonCode == prgate.DiffCheckDegRouteScanIncomplete {
				continue
			}
			why := fmt.Sprintf("pr-gate check %s not_run", chk.Name)
			if chk.ReasonCode != "" {
				why += " (" + chk.ReasonCode + ")"
			}
			raise(PRVerdictNeedsReview, why)
		}
	}
}

// reviewRecordVerdict maps a PRReviewVerdict and the recorded findings to
// DevCouncil's fail-closed dc.ReviewVerdict. It returns dc.VerdictPassed only
// when Recommendation is PRVerdictNoConcerns and no open blocker exists in
// findings; every other state fails closed to dc.VerdictFailed.
func reviewRecordVerdict(verdict PRReviewVerdict, findings []dc.ReviewFinding) dc.ReviewVerdict {
	if verdict.Recommendation != PRVerdictNoConcerns {
		return dc.VerdictFailed
	}
	for _, f := range findings {
		if f.Severity == dc.SeverityBlocker && f.Resolution == dc.ResolutionOpen {
			return dc.VerdictFailed
		}
	}
	return dc.VerdictPassed
}
