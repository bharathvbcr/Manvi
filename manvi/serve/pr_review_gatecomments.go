package serve

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
)

// PRCommentSourceGate marks an inline comment made from the gate report Manvi
// computed for the review. A comment with no source is a reviewer's.
const PRCommentSourceGate = "pr_gate"

// prGatePersona signs the gate's comments, where a reviewer's carry its persona.
// It is not DevCouncil's name: Manvi runs that gate's code itself, without every
// check DevCouncil's own run on the pull request may make.
const prGatePersona = "manvi-checks"

// maxPRGateListedFindings bounds the gate findings named in the summary, and so
// the inline comments made from them.
const maxPRGateListedFindings = 20

// prGateListed splits the gate's own findings, blocking ones first, into those
// to list and how many are left over. External SARIF findings are only counted:
// the scanner that made them has already reported them where it runs.
func prGateListed(gate prgate.Report) (listed []prgate.FindingItem, more, external int) {
	for _, f := range gate.Findings {
		if f.GapType == prSARIFGapType {
			external++
			continue
		}
		listed = append(listed, f)
	}
	slices.SortStableFunc(listed, func(a, b prgate.FindingItem) int {
		switch {
		case a.Blocking == b.Blocking:
			return 0
		case a.Blocking:
			return -1
		default:
			return 1
		}
	})
	if len(listed) > maxPRGateListedFindings {
		more = len(listed) - maxPRGateListedFindings
		listed = listed[:maxPRGateListedFindings]
	}
	return listed, more, external
}

// prGateSummarySection says in the review's summary what the gate Manvi ran
// found. The gate ran on every review, but its findings reached only the
// reviewers' prompt and the structured report, so a review no model took part
// in showed a reader nothing. A pull request may also have a gate run by
// DevCouncil, with more checks and its own answer, so this one is never called
// DevCouncil's. evidence_redacted is never copied here.
func prGateSummarySection(gate prgate.Report) string {
	listed, more, external := prGateListed(gate)
	var b strings.Builder
	fmt.Fprintf(&b, "Checks Manvi ran itself for this review: %s", prGateText(gate.Outcome, 64))
	if gate.ErrorCode != "" {
		fmt.Fprintf(&b, " (%s)", prGateText(gate.ErrorCode, 128))
	}
	fmt.Fprintf(&b, ", %d blocking and %d advisory finding(s), %d check(s) degraded. A separate DevCouncil gate on the pull request may run more and decides on its own.",
		gate.Summary.BlockingFindings, gate.Summary.AdvisoryFindings, gate.Summary.Degraded)
	if len(listed) > 0 {
		b.WriteString("\n")
	}
	for _, f := range listed {
		b.WriteString("\n- ")
		if path := prGateText(f.Path, 512); path != "" {
			if f.Line > 0 {
				path = fmt.Sprintf("%s:%d", path, f.Line)
			}
			fmt.Fprintf(&b, "`%s` ", path)
		}
		b.WriteString(prGateText(f.GapType, 128))
		if f.Blocking {
			b.WriteString(" (blocking)")
		}
		fmt.Fprintf(&b, ": %s", prGateText(f.Message, 512))
	}
	if more > 0 {
		fmt.Fprintf(&b, "\n- %d more not listed", more)
	}
	if external > 0 {
		fmt.Fprintf(&b, "\n\n%d finding(s) from external scanners are in this review's JSON report and not listed here.", external)
	}
	return b.String()
}

// prGateComments places the listed findings on the lines they name, where the
// diff has those lines. A comment on a line outside the diff is refused by the
// host and would take the rest of the review with it, so those findings stay in
// the summary alone.
func prGateComments(gate prgate.Report, diff string) []PRInlineComment {
	listed, _, _ := prGateListed(gate)
	if len(listed) == 0 {
		return nil
	}
	type place struct {
		path string
		line int
		gap  string
	}
	anchors := prDiffAnchors(diff)
	seen := map[place]bool{}
	var out []PRInlineComment
	for _, f := range listed {
		at := place{f.Path, f.Line, f.GapType}
		// An untouched caller is not a proved break: it is for the summary, and
		// for a reviewer to make a finding of.
		if _, shown := anchors[f.Path][f.Line]; !shown || prIsCallerFinding(f) || seen[at] || checkPRReviewRepoPath(f.Path) != nil {
			continue
		}
		seen[at] = true
		severity := dc.SeverityMajor
		switch {
		case f.Blocking:
			severity = dc.SeverityBlocker
		case strings.EqualFold(f.Severity, "low"):
			severity = dc.SeverityNit
		}
		gap := prGateText(f.GapType, 128)
		out = append(out, PRInlineComment{
			Path:     f.Path,
			Line:     f.Line,
			Side:     "RIGHT",
			Severity: string(severity),
			Persona:  prGatePersona,
			Category: gap,
			Source:   PRCommentSourceGate,
			Body:     fmt.Sprintf("**[%s · %s]** %s: %s", prGatePersona, severity, gap, prGateText(f.Message, 1024)),
		})
	}
	return out
}

// prMergeComments puts the review's comments in the order a host should post
// them, as it may post only so many: the most severe first and, of two alike, a
// reviewer's before the gate's, because the summary lists the gate's too.
func prMergeComments(gate, reviewers []PRInlineComment) []PRInlineComment {
	rank := map[string]int{string(dc.SeverityBlocker): 0, string(dc.SeverityMajor): 1}
	of := func(c PRInlineComment) int {
		if r, ok := rank[c.Severity]; ok {
			return r
		}
		return len(rank)
	}
	all := slices.Concat(reviewers, gate)
	slices.SortStableFunc(all, func(a, b PRInlineComment) int { return cmp.Compare(of(a), of(b)) })
	return all
}

// prGateText is gate text on one line and unable to close a code span. A path,
// and a message quoting one, is text the pull request wrote.
func prGateText(s string, maxLen int) string {
	return sanitizeReviewSingleLine(strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "`", "'"), maxLen)
}
