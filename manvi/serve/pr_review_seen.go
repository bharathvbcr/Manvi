package serve

import (
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
)

// maxPRSeenGateCodes is how many kinds of gate gap the summary names.
const maxPRSeenGateCodes = 6

// prSeenSection says in the review's text which codebase checks did not run.
// Only the summary reaches a pull request, so a part reported in the JSON alone
// is missing there without a word. The wording is Manvi's own: a tool's reason
// can hold a path of the host's. It is empty when everything ran.
func prSeenSection(params PRReviewParams, scope prDiffScope, gate prgate.Report, callers prCallerView, dm PRDevMapContext, ver PRReviewVerification) string {
	var gaps []string
	if !params.DisableDevMap {
		const what = "callers, dependent code and affected tests from the DevMap index: "
		switch scope.Impact.report.Status {
		case PRDevMapImpactUsed:
		case PRDevMapImpactNotConfigured:
			gaps = append(gaps, what+"DevMap is not set up here")
		case PRDevMapImpactFailed:
			gaps = append(gaps, what+"DevMap could not answer")
		default:
			gaps = append(gaps, what+"its index does not describe the reviewed commit and change")
		}
		if scope.Impact.report.Status == PRDevMapImpactUsed {
			const check = "whether callers of changed declarations were updated: DevMap's check "
			switch {
			case callers.notRun != "":
				gaps = append(gaps, check+"did not run")
			case callers.gap == prCallersRenamedFile:
				gaps = append(gaps, check+"does not see a signature that changed in a file the change also renames")
			case callers.gap != "":
				gaps = append(gaps, check+"covered only part of the change")
			}
			if callers.routesUnread {
				gaps = append(gaps, "whether every reader of a changed API route was updated: DevMap could not read all of them")
			}
			for _, part := range []struct {
				what string
				part *PRDevMapContextPart
			}{
				{"code that depends on the change", dm.Dependents}, {"similar code elsewhere", &dm.Clones},
				{"call paths between changed symbols", dm.Traces}, {"code the change leaves unused", dm.Dead}, {"recent commits to the same code", dm.Suspects},
			} {
				if part.part != nil && part.part.Status == PRDevMapImpactFailed {
					gaps = append(gaps, part.what+": DevMap could not answer")
				}
			}
		}
	}
	if !params.DisableDevCouncil {
		var codes []string
		for _, d := range gate.Degraded {
			if code := prGateText(d.Code, 64); code != "" && !slices.Contains(codes, code) {
				codes = append(codes, code)
			}
		}
		if n := len(codes) - maxPRSeenGateCodes; n > 0 {
			codes = append(codes[:maxPRSeenGateCodes], "and more")
		}
		if len(codes) > 0 {
			gaps = append(gaps, "part of the gate's checks: "+strings.Join(codes, ", "))
		}
	}
	for _, c := range ver.Checks {
		if c.Status == PRCheckNotRun && c.Kind == "tool" {
			gaps = append(gaps, prGateText(c.Name, 64)+": not available")
		}
	}
	if len(gaps) == 0 {
		return ""
	}
	return "\n\nNot part of this review:\n- " + strings.Join(gaps, "\n- ")
}
