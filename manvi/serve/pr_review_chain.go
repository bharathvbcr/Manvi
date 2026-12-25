package serve

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

const (
	// maxPRReviewChainDepth is how many reviews in a row may rest on the one
	// before them. After that the whole pull request is read again, so nothing a
	// reviewer missed stays unread for the life of a long pull request.
	maxPRReviewChainDepth = 5
	// maxPRCarriedFindings keeps a chain's findings, with every reviewer at its
	// cap, inside the thousand one review record may hold.
	maxPRCarriedFindings = 1000 - maxPRReviewPersonas*maxPRReviewerFindings
	// maxPRListedCarried bounds the carried findings named in the summary.
	maxPRListedCarried = 20
	// prCarriedNotePrefix opens the note of a finding an earlier review made.
	prCarriedNotePrefix = "Carried from the review of "
	// prEarlierReasonPrefix opens a reason an earlier review gave for asking for
	// a person that this run could not settle.
	prEarlierReasonPrefix = "the review of "
)

// PRPriorReview is an earlier review of the same pull request, as
// work.review.pr returned it. The three parts are needed together: the record
// holds the findings, the attestation says what that review did and did not
// read, and the attestation cannot be checked without the gate report.
type PRPriorReview struct {
	ReviewRecord dc.ReviewRecord     `json:"review_record"`
	Attestation  PRReviewAttestation `json:"attestation"`
	PRGate       prgate.Report       `json:"pr_gate"`
}

// PRReviewChain says what became of the earlier review a caller gave.
type PRReviewChain struct {
	// Used is true when files that review read in full, and that have not
	// changed since, were not read again.
	Used bool `json:"used"`
	// FallbackReason says why it was not used. Nothing was then left to it, and
	// this is a full review only when reviewers ran.
	FallbackReason string `json:"fallback_reason,omitempty"`
	PriorHeadSHA   string `json:"prior_head_sha,omitempty"`
	// Depth is how many reviews this one rests on, one after another.
	Depth int `json:"depth,omitempty"`
	// CarriedFindings counts the findings the earlier review left open that are
	// in this review's record.
	CarriedFindings int `json:"carried_findings,omitempty"`
}

// prReviewChain is one run's use of an earlier review. A nil one is a run that
// was given none.
type prReviewChain struct {
	report  PRReviewChain
	prior   *PRPriorReview
	carried []prCarriedFinding
	// ids are the carried findings' ids in this review's record.
	ids []string
}

// prCarriedFinding is an open finding of the earlier review and where it is now.
type prCarriedFinding struct {
	finding  dc.ReviewFinding
	path     string
	line     int
	anchored bool
}

func (c *prReviewChain) used() bool { return c != nil && c.report.Used }

// open is the carried findings, none without a chain.
func (c *prReviewChain) open() []prCarriedFinding {
	if c == nil {
		return nil
	}
	return c.carried
}

// giveUp turns the run back into a full review. Reasons are this file's own
// words: the earlier review's text is untrusted until its signature is checked,
// and the reason is shown to people.
func (c *prReviewChain) giveUp(why string) {
	c.report = PRReviewChain{FallbackReason: why}
	c.carried = nil
}

// prReviewScope is the diff scope of the review params ask for: a chained one
// when they carry an earlier review that can be relied on, otherwise what
// last_reviewed_sha asks for. An earlier review that cannot be relied on is
// never an error and never the weaker incremental review: the whole pull
// request is reviewed.
func (m *PRReviewModule) prReviewScope(ctx context.Context, root, mergeBase string, params PRReviewParams, slicesIn []PRDevMapSlice, impact prImpactRunner, egress *redact.Provider) (prDiffScope, *prReviewChain, error) {
	if params.PriorReview == nil && params.PriorReviewError == "" {
		scope, err := buildPRDiffScope(ctx, root, mergeBase, params.HeadSHA, params.LastReviewedSHA, slicesIn, impact)
		return scope, nil, err
	}
	chain := &prReviewChain{prior: params.PriorReview}
	why := sanitizeReviewSingleLine(params.PriorReviewError, 256)
	if why == "" {
		why = m.prPriorReviewRefusal(ctx, root, mergeBase, params)
	}
	if why == "" {
		a := chain.prior.Attestation
		chain.report = PRReviewChain{Used: true, PriorHeadSHA: a.HeadSHA, Depth: a.ChainDepth + 1}
		var scope prDiffScope
		if scope, why = chain.scope(ctx, root, mergeBase, params.HeadSHA, slicesIn, impact, egress); why == "" {
			return scope, chain, nil
		}
	}
	chain.giveUp(why)
	scope, err := buildPRDiffScope(ctx, root, mergeBase, params.HeadSHA, "", slicesIn, impact)
	return scope, chain, err
}

// prPriorReviewRefusal is why the earlier review in params cannot stand in for
// reading anything again, or "". Everything it says is checked against this
// module's own key first; what is compared after that is signed.
func (m *PRReviewModule) prPriorReviewRefusal(ctx context.Context, root, mergeBase string, params PRReviewParams) string {
	record, a, gate := params.PriorReview.ReviewRecord, params.PriorReview.Attestation, params.PriorReview.PRGate

	keyID, key, _, err := m.signingKey()
	if err != nil || len(m.Deps.SigningKey) != ed25519.PrivateKeySize || keyID == PRReviewEphemeralKeyID {
		return "this host has no review signing key of its own to check it with"
	}
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return "this host has no review signing key of its own to check it with"
	}
	signers, err := dc.NewReviewSigners(map[string]ed25519.PublicKey{keyID: pub})
	if err != nil {
		return "this host has no review signing key of its own to check it with"
	}
	// Both signatures are needed. The attestation covers the record's signature
	// as a string, so a record whose findings were edited around it still
	// matches the attestation.
	if record.Validate() != nil || record.VerifySignature(signers) != nil {
		return "its review record is not one this host signed, or was changed since"
	}
	if VerifyPRReviewAttestation(a, record.Signature, gate, pub) != nil {
		return "its attestation is not one this host signed, or it or the gate report was changed since"
	}

	switch {
	case strings.TrimSpace(params.Repository) == "" || params.PullNumber <= 0:
		return "this review names no repository and pull request to match it to"
	case a.Repository != params.Repository || a.PullNumber != params.PullNumber:
		return "it is a review of another pull request"
	case a.AcceptanceCriterionID != cmp.Or(params.AcceptanceCriterionID, defaultPRReviewCriterionID) ||
		params.CriterionSHA256 != "" && a.CriterionSHA256 != params.CriterionSHA256:
		return "it answered another acceptance criterion"
	case a.MergeBaseSHA != mergeBase:
		return "the pull request's merge base has changed since"
	case !isPRReviewSHA40(a.HeadSHA) || strings.EqualFold(a.HeadSHA, params.HeadSHA):
		return "it is a review of this same commit"
	}
	if _, err := scanGit(ctx, root, "cat-file", "-e", a.HeadSHA+"^{commit}"); err != nil {
		return "the commit it reviewed is not in this checkout"
	}

	incomplete := func(o PRFileOmission) bool {
		// A withheld name cannot be compared, so whether that file was read
		// cannot be told.
		return prReviewIncomplete([]PRFileOmission{o}) > 0 || prReviewContainsRedactionMarker(o.Path)
	}
	loose := func(f dc.ReviewFinding) bool {
		return prSerious(f) && slices.Contains(a.UnanchoredFindings, f.ID)
	}
	switch {
	case a.Redaction != "dcredact":
		return "it was redacted without dcredact"
	case len(record.Reviewers) < dc.MinIndependentReviewers || record.CompletedReviewers() != len(record.Reviewers) ||
		record.Isolation.Probe != dc.IsolationPassed || a.ReviewKind != "":
		return "its independent reviewers did not all complete"
	case slices.ContainsFunc(a.FilesOmitted, incomplete):
		return "its reviewers were not shown the whole change"
	case slices.ContainsFunc(record.Findings, loose):
		return "it has a blocker or major finding tied to no line"
	case a.FindingsOverCap > 0 || a.ReviewersAtCap > 0:
		return "its reviewers reached their findings cap"
	case len(a.Degraded) > 0:
		return "it ran with less than it asked for"
	case a.IncrementalFromSHA != "" && a.ChainDepth == 0:
		return "it was itself an incremental review that rests on another"
	case a.ChainDepth < 0 || a.ChainDepth >= maxPRReviewChainDepth:
		return fmt.Sprintf("%d reviews in a row already rest on one another, so a full one is due", maxPRReviewChainDepth)
	case len(record.Findings) > maxPRCarriedFindings:
		return "it holds more findings than one review can carry"
	}
	return ""
}

// scope is the chained review's diff scope: every changed file but those the
// earlier review read in full and that are the same now. It answers with why
// the whole pull request has to be reviewed instead, or "".
func (c *prReviewChain) scope(ctx context.Context, root, mergeBase, headSHA string, slicesIn []PRDevMapSlice, impact prImpactRunner, egress *redact.Provider) (prDiffScope, string) {
	const unread = "what changed since could not be read"
	unchanged, unnamed, err := prUnchangedSince(ctx, root, mergeBase, c.report.PriorHeadSHA, headSHA)
	switch {
	case err != nil:
		return prDiffScope{}, unread
	case unnamed:
		return prDiffScope{}, "a file changed since was put back, removed again or renamed, so the new diff does not name it"
	}
	// A file that review named but did not show, a binary or a lockfile, is
	// named again: it was not read, so there is no reading to rest on.
	for _, o := range c.prior.Attestation.FilesOmitted {
		delete(unchanged, o.Path)
	}
	scope, err := buildPRDiffScopeSince(ctx, root, mergeBase, headSHA, prScopeStart{sha: c.report.PriorHeadSHA, unchanged: unchanged}, slicesIn, impact)
	if err != nil {
		return prDiffScope{}, unread
	}
	// Reviewers handed no diff review nothing, and their silence would be signed
	// as a second reading.
	if scope.DiffText == "" {
		return prDiffScope{}, "nothing its reviewers could read has changed since"
	}
	if why := c.carry(ctx, scope, egress); why != "" {
		return prDiffScope{}, why
	}
	return scope, ""
}

// prUnchangedSince is the files the pull request already changed at priorHead
// that have the same content and mode at headSHA. With the same merge base,
// their whole change is the one priorHead had. Renames are not followed, so
// both names of one count as changed.
//
// unnamed is true when a file has changed since and is not among the ones the
// pull request now changes: it was put back as the base has it, added and
// removed again, or renamed. No diff names such a file, so reviewers would not
// learn that what it did for the unread files, a guard for one, is gone.
func prUnchangedSince(ctx context.Context, root, mergeBase, priorHead, headSHA string) (unchanged map[string]bool, unnamed bool, err error) {
	before, _, err := gitChangedPaths(ctx, root, mergeBase, priorHead)
	if err != nil {
		return nil, false, err
	}
	now, refused, err := gitChangedPaths(ctx, root, mergeBase, headSHA)
	if err != nil {
		return nil, false, err
	}
	out, err := scanGit(ctx, root, "diff-tree", "-r", "-z", "--name-only", "--no-renames", "--ignore-submodules=none", "--end-of-options", priorHead, headSHA)
	if err != nil {
		return nil, false, err
	}
	unchanged = make(map[string]bool, len(before))
	for _, p := range before {
		unchanged[p] = true
	}
	named := make(map[string]bool, len(now)+len(refused))
	for _, p := range slices.Concat(now, refused) {
		named[p] = true
	}
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" && !named[p] {
			return nil, true, nil
		}
		delete(unchanged, p)
	}
	return unchanged, false, nil
}

// carry finds where each open finding of the earlier review is now. A finding
// in a file that is not read again is where it was. One in a file that is has
// to be found by its quote, and a blocker or major finding that cannot be is
// not taken for fixed: moving or rewording the line loses the quote too, so the
// whole pull request is reviewed again.
func (c *prReviewChain) carry(ctx context.Context, scope prDiffScope, egress *redact.Provider) string {
	record, a := c.prior.ReviewRecord, c.prior.Attestation
	at := make([]prCarriedFinding, 0, len(record.Findings))
	reread := map[string]bool{}
	for _, f := range record.Findings {
		f.Resolution = dc.ResolutionOpen
		if !strings.HasPrefix(f.Note, prCarriedNotePrefix) {
			f.Note = strings.TrimSpace(prCarriedNotePrefix + a.HeadSHA + ". " + f.Note)
		}
		path, line := prFindingLocation(f.Location)
		cf := prCarriedFinding{finding: f, path: path, line: line}
		cf.anchored = path != "" && line > 0 && !slices.Contains(a.UnanchoredFindings, f.ID)
		if cf.anchored && !slices.Contains(scope.FilesSkipped, path) {
			reread[path] = true
		}
		at = append(at, cf)
	}

	// Reviewers quote the redacted diff, so a quote is looked for in one. All of
	// a file's change is searched, not only what fitted the prompt.
	var b strings.Builder
	for _, section := range scope.packSections {
		for _, f := range section {
			if reread[f.path] {
				b.WriteString(f.text)
			}
		}
	}
	diff := b.String()
	redacted, scrubErr := egress.ScrubText(ctx, diff)
	place := prPlacerAfterScrub(prDiffAnchors(diff), diff, redacted, scrubErr)
	for i := range at {
		cf := &at[i]
		if cf.anchored && reread[cf.path] {
			if cf.line, cf.anchored = place.locate(cf.path, cf.line, cf.finding.Quote); cf.anchored {
				cf.finding.Location = sanitizeReviewSingleLine(fmt.Sprintf("%s:%d", cf.path, cf.line), 1024)
			}
		}
		if !cf.anchored && prSerious(cf.finding) {
			return "the code a blocker or major finding of it quotes is no longer there to be found"
		}
	}
	c.carried, c.report.CarriedFindings = at, len(at)
	return ""
}

// configurationChange is why reviewers set up as these are cannot rest on what
// the earlier ones read, or "". It is asked once the reviewers are known.
func (c *prReviewChain) configurationChange(ctx context.Context, root, mergeBase, rubricSHA256 string, personas []PRReviewPersona) string {
	record, a := c.prior.ReviewRecord, c.prior.Attestation
	if record.Rubric.SHA256 != rubricSHA256 {
		return "the review rubric has changed since"
	}
	learnings := ""
	switch lv, err := loadPRReviewLearningsAt(ctx, root, mergeBase, nil); {
	case err != nil:
		return "the review learnings could not be read"
	case lv != nil:
		learnings = lv.Summary.SHA256
	}
	if a.LearningsSHA256 != learnings {
		return "the review learnings have changed since"
	}
	same := len(record.Reviewers) == len(personas)
	for _, p := range personas {
		same = same && slices.ContainsFunc(record.Reviewers, func(r dc.ReviewerRun) bool {
			return r.ID == p.ID && r.Persona == p.Persona && r.Model == p.Model
		})
	}
	if !same {
		return "the reviewers or their models have changed since"
	}
	return ""
}

// complete reports whether this review and the ones it rests on read the whole
// change between them, with nothing about the change since left unknown. The
// reviewers have to have read it, and DevMap has to have placed every changed line:
// an unread file that calls changed code is only brought back into scope when
// DevMap names it, and a DevMap that did not run names nothing.
func (c *prReviewChain) complete(kind PRReviewKind, impact PRDevMapImpact) bool {
	return c.used() && kind == PRReviewKindAgent &&
		impact.Status == PRDevMapImpactUsed && !prDevMapImpactIncompleteOrFailed(impact)
}

// prSettledReason matches the reasons in an earlier verdict that this run
// decides afresh for the whole pull request: the gate, the checks, the paths
// that changed, and the findings, which are carried one by one.
var prSettledReason = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(devcouncil pr-gate |pr-gate check |verification check |not verified: |\d+ sensitive path\(s\) |\d+ dependency manifest\(s\) |\d+ (blocker|major) finding\(s\) from the reviewers$|chained review since )`)
})

// decide adds the chain's own part to a verdict. A complete chain only says what
// it rests on. What made the earlier review ask for a person and is not settled
// here, such as DevMap context its reviewers were shown cut short, still does:
// the files it was about were not read again.
func (c *prReviewChain) decide(v *PRReviewVerdict, complete bool, kind PRReviewKind, skipped int) {
	switch {
	case c == nil:
	case complete:
		v.DecidedBy = append(v.DecidedBy, fmt.Sprintf("chained review since %s: %d unchanged file(s) rest on the signed review of that commit, %d finding(s) carried, depth %d",
			c.report.PriorHeadSHA, skipped, c.report.CarriedFindings, c.report.Depth))
		for _, why := range c.prior.Attestation.Verdict.DecidedBy {
			switch {
			case prSettledReason().MatchString(why):
			case strings.HasPrefix(why, prEarlierReasonPrefix):
				v.needsReview(why)
			default:
				v.needsReview(prEarlierReasonPrefix + c.report.PriorHeadSHA + " asked for a person: " + why)
			}
		}
	case !c.used() && kind != PRReviewKindAgent:
		// What the earlier review left open is in no record of this one, and only
		// reviewers can say it is gone.
		v.needsReview("the earlier review was not used, and no reviewer read the whole change in its place")
	}
}

// attest signs what a complete chain rests on. The fields stay unset otherwise,
// so an ordinary review's attestation is what it was, and a chain that is not
// complete is not one a later review can rest on.
func (c *prReviewChain) attest(a *PRReviewAttestation, complete bool) {
	if !complete {
		return
	}
	a.PriorRecordSignature = c.prior.ReviewRecord.Signature
	a.ChainDepth = c.report.Depth
	a.CarriedFindings = c.report.CarriedFindings
}

// recordNote says in the signed record, which is stored without the
// attestation, that this run did not read everything it speaks for.
func (c *prReviewChain) recordNote(skipped int) string {
	if !c.used() {
		return ""
	}
	return fmt.Sprintf(" This run read what changed since commit %s: %d unchanged file(s) rest on the signed review of that commit, and %d finding(s) are carried from it. The reviewers were not shown those findings.",
		c.report.PriorHeadSHA, skipped, c.report.CarriedFindings)
}

// result is the chain as returned, or nil when no earlier review was given.
func (c *prReviewChain) result() *PRReviewChain {
	if c == nil {
		return nil
	}
	r := c.report
	return &r
}

// summarySection tells the summary's reader what was not read again and what
// was carried. A carried finding gets no inline comment, because the earlier
// review placed one, so it is named here. findings are the record's, redacted.
// An earlier review that was not used makes this one full only when reviewers
// read the change.
func (c *prReviewChain) summarySection(kind PRReviewKind, findings []dc.ReviewFinding, skipped int) string {
	switch {
	case c == nil:
		return ""
	case !c.report.Used && kind != PRReviewKindAgent:
		return "\n\nThe earlier review was not used and no reviewer read the change, so a full review is still to come: " + c.report.FallbackReason + "."
	case !c.report.Used:
		return "\n\nThe earlier review was not used, so this is a full review: " + c.report.FallbackReason + "."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nChained to the signed review of `%s`: %d unchanged file(s) were not read again, and %d finding(s) it left open are carried.",
		c.report.PriorHeadSHA, skipped, c.report.CarriedFindings)
	listed := 0
	for _, f := range findings {
		if !slices.Contains(c.ids, f.ID) {
			continue
		}
		if listed == maxPRListedCarried {
			fmt.Fprintf(&b, "\n- %d more not listed", len(c.ids)-listed)
			break
		}
		if listed == 0 {
			b.WriteString("\n")
		}
		listed++
		b.WriteString("\n- ")
		if f.Location != "" {
			fmt.Fprintf(&b, "`%s` ", prGateText(f.Location, 512))
		}
		fmt.Fprintf(&b, "%s: %s", f.Severity, prGateText(f.Summary, 512))
	}
	return b.String()
}

// add puts the carried findings in a record that has none of its own, for the
// routes no reviewer runs on.
func (c *prReviewChain) add(findings []dc.ReviewFinding, unanchored []string) ([]dc.ReviewFinding, []string) {
	for _, cf := range c.open() {
		cf.finding.ID = fmt.Sprintf("f-%d", len(findings)+1)
		findings = append(findings, cf.finding)
		c.ids = append(c.ids, cf.finding.ID)
		if !cf.anchored {
			unanchored = append(unanchored, cf.finding.ID)
		}
	}
	return findings, unanchored
}

// prSerious reports whether f is a blocker or major finding.
func prSerious(f dc.ReviewFinding) bool {
	return f.Severity == dc.SeverityBlocker || f.Severity == dc.SeverityMajor
}

// prFindingLocation reads the path and line of a recorded finding's location.
func prFindingLocation(loc string) (string, int) {
	at := strings.LastIndexByte(loc, ':')
	if at < 0 {
		return loc, 0
	}
	line, err := strconv.Atoi(loc[at+1:])
	if err != nil || line <= 0 {
		return loc, 0
	}
	return loc[:at], line
}
