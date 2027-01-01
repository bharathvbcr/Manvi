package serve

import (
	"context"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
)

func prReviewContainsRedactionMarker(s string) bool {
	return strings.Contains(s, "[REDACTED") ||
		strings.Contains(s, "[withheld-secret-path]") ||
		strings.Contains(s, "… (")
}

// scrubPRReviewText runs dc-redact on a single PR review egress field.
// On error it returns a message naming only the field, never echoing raw text
// or secrets.
func scrubPRReviewText(ctx context.Context, scrubber *dcredact.Scrubber, field, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	scrubbed, err := scrubber.Scrub(ctx, text)
	if err != nil {
		return "", fmt.Errorf("scrub %s: %w", field, err)
	}
	return scrubbed, nil
}

// scrubPRReviewFindingsAndComments scrubs all dc.ReviewFinding and
// PRInlineComment egress fields fail-closed through dcScrubber before
// ReviewRecord signing, persistence, or returning PRReviewResult.
//
// When scrubbing mutates a finding path/location or emits a redaction marker:
//   - ReviewFinding.Location is withheld (cleared to "").
//   - The corresponding PRInlineComment is dropped to match
//     DevCouncil's ScrubbingGitHubClient path-withholding behavior.
func scrubPRReviewFindingsAndComments(
	ctx context.Context,
	scrubber *dcredact.Scrubber,
	recordFindings []dc.ReviewFinding,
	inlineComments []PRInlineComment,
) ([]dc.ReviewFinding, []PRInlineComment, error) {
	for i := range recordFindings {
		summary, err := scrubPRReviewText(ctx, scrubber, "review finding summary", recordFindings[i].Summary)
		if err != nil {
			return nil, nil, err
		}
		recordFindings[i].Summary = sanitizeReviewText(summary, 1024)

		if recordFindings[i].Quote != "" {
			quote, err := scrubPRReviewText(ctx, scrubber, "review finding quote", recordFindings[i].Quote)
			if err != nil {
				return nil, nil, err
			}
			recordFindings[i].Quote = sanitizeReviewQuote(quote, 1024)
		}

		if recordFindings[i].Note != "" {
			note, err := scrubPRReviewText(ctx, scrubber, "review finding note", recordFindings[i].Note)
			if err != nil {
				return nil, nil, err
			}
			recordFindings[i].Note = sanitizeReviewText(note, 1024)
		}

		if recordFindings[i].Location != "" {
			loc, err := scrubPRReviewText(ctx, scrubber, "review finding location", recordFindings[i].Location)
			if err != nil {
				return nil, nil, err
			}
			if loc != recordFindings[i].Location || prReviewContainsRedactionMarker(loc) {
				recordFindings[i].Location = ""
			} else {
				recordFindings[i].Location = loc
			}
		}

		if recordFindings[i].SuggestedPatch != "" {
			patch, err := scrubPRReviewText(ctx, scrubber, "review finding suggested_patch", recordFindings[i].SuggestedPatch)
			if err != nil {
				return nil, nil, err
			}
			if patch != recordFindings[i].SuggestedPatch || prReviewContainsRedactionMarker(patch) {
				recordFindings[i].SuggestedPatch = ""
			} else {
				recordFindings[i].SuggestedPatch = sanitizeReviewSuggestedPatch(patch, maxPRSuggestedPatchBytes)
			}
		}
	}

	if len(inlineComments) == 0 {
		return recordFindings, inlineComments, nil
	}

	kept := make([]PRInlineComment, 0, len(inlineComments))
	for _, ic := range inlineComments {
		scrubbedPath, err := scrubPRReviewText(ctx, scrubber, "inline comment path", ic.Path)
		if err != nil {
			return nil, nil, err
		}
		if scrubbedPath == "" || scrubbedPath != ic.Path || prReviewContainsRedactionMarker(scrubbedPath) || checkPRReviewRepoPath(scrubbedPath) != nil {
			continue
		}
		ic.Path = scrubbedPath

		body, err := scrubPRReviewText(ctx, scrubber, "inline comment body", ic.Body)
		if err != nil {
			return nil, nil, err
		}
		ic.Body = body

		if ic.Quote != "" {
			quote, err := scrubPRReviewText(ctx, scrubber, "inline comment quote", ic.Quote)
			if err != nil {
				return nil, nil, err
			}
			ic.Quote = sanitizeReviewQuote(quote, 1024)
		}

		if ic.SuggestedPatch != "" {
			patch, err := scrubPRReviewText(ctx, scrubber, "inline comment suggested_patch", ic.SuggestedPatch)
			if err != nil {
				return nil, nil, err
			}
			if patch != ic.SuggestedPatch || prReviewContainsRedactionMarker(patch) {
				ic.SuggestedPatch = ""
			} else {
				ic.SuggestedPatch = sanitizeReviewSuggestedPatch(patch, maxPRSuggestedPatchBytes)
			}
		}

		kept = append(kept, ic)
	}
	if len(kept) == 0 {
		kept = nil
	}
	return recordFindings, kept, nil
}

// scrubPRReviewDiffScopePaths scrubs changed/omitted/skipped file paths in
// diffScope so secret-bearing filenames cannot leak in PRReviewResult or
// signed attestations. Any path mutated by scrubbing is replaced with
// "[withheld-secret-path]".
func scrubPRReviewDiffScopePaths(ctx context.Context, scrubber *dcredact.Scrubber, scope *prDiffScope) error {
	if scope == nil {
		return nil
	}
	scrubPath := func(field, p string) (string, error) {
		if p == "" {
			return "", nil
		}
		sp, err := scrubPRReviewText(ctx, scrubber, field, p)
		if err != nil {
			return "", err
		}
		if sp != p || prReviewContainsRedactionMarker(sp) {
			return "[withheld-secret-path]", nil
		}
		return sp, nil
	}
	for i := range scope.FilesReviewed {
		sp, err := scrubPath("reviewed file path", scope.FilesReviewed[i])
		if err != nil {
			return err
		}
		scope.FilesReviewed[i] = sp
	}
	for i := range scope.FilesSkipped {
		sp, err := scrubPath("skipped file path", scope.FilesSkipped[i])
		if err != nil {
			return err
		}
		scope.FilesSkipped[i] = sp
	}
	for i := range scope.FilesOmitted {
		sp, err := scrubPath("omitted file path", scope.FilesOmitted[i].Path)
		if err != nil {
			return err
		}
		scope.FilesOmitted[i].Path = sp
	}
	return nil
}

// scrubPRReviewVerification scrubs deterministic verification check output
// excerpts, reasons, and targets fail-closed through dcScrubber.
func scrubPRReviewVerification(ctx context.Context, scrubber *dcredact.Scrubber, v *PRReviewVerification) error {
	if v == nil {
		return nil
	}
	for i := range v.Checks {
		chk := &v.Checks[i]
		if chk.OutputExcerpt != "" {
			out, err := scrubPRReviewText(ctx, scrubber, "verification check output", chk.OutputExcerpt)
			if err != nil {
				return err
			}
			chk.OutputExcerpt = out
		}
		if chk.Reason != "" {
			reason, err := scrubPRReviewText(ctx, scrubber, "verification check reason", chk.Reason)
			if err != nil {
				return err
			}
			chk.Reason = reason
		}
		for j := range chk.Targets {
			if chk.Targets[j] == "" {
				continue
			}
			target, err := scrubPRReviewText(ctx, scrubber, "verification check target", chk.Targets[j])
			if err != nil {
				return err
			}
			if target != chk.Targets[j] || prReviewContainsRedactionMarker(target) {
				chk.Targets[j] = "[withheld-secret-path]"
			} else {
				chk.Targets[j] = target
			}
		}
	}
	return nil
}

// scrubPRAutoFixResult scrubs all text and path fields of PRAutoFixResult
// fail-closed through dcScrubber before returning PRReviewResult.
func scrubPRAutoFixResult(ctx context.Context, scrubber *dcredact.Scrubber, af *PRAutoFixResult) error {
	if af == nil {
		return nil
	}
	if af.PatchDiff != "" {
		diff, err := scrubPRReviewText(ctx, scrubber, "auto-fix patch diff", af.PatchDiff)
		if err != nil {
			return err
		}
		af.PatchDiff = diff
	}
	if af.VerifySummary != "" {
		vs, err := scrubPRReviewText(ctx, scrubber, "auto-fix verify summary", af.VerifySummary)
		if err != nil {
			return err
		}
		af.VerifySummary = vs
	}
	if af.CommitMessage != "" {
		cm, err := scrubPRReviewText(ctx, scrubber, "auto-fix commit message", af.CommitMessage)
		if err != nil {
			return err
		}
		af.CommitMessage = cm
	}
	if af.SkippedReason != "" {
		sr, err := scrubPRReviewText(ctx, scrubber, "auto-fix skipped reason", af.SkippedReason)
		if err != nil {
			return err
		}
		af.SkippedReason = sr
	}
	if len(af.FilesChanged) > 0 {
		kept := make([]string, 0, len(af.FilesChanged))
		for _, p := range af.FilesChanged {
			sp, err := scrubPRReviewText(ctx, scrubber, "auto-fix changed path", p)
			if err != nil {
				return err
			}
			if sp == "" || sp != p || prReviewContainsRedactionMarker(sp) || checkPRReviewRepoPath(sp) != nil {
				continue
			}
			kept = append(kept, sp)
		}
		af.FilesChanged = kept
	}
	return nil
}

// scrubPRReviewWalkthrough scrubs all overview, file path, and summary fields
// of PRReviewWalkthrough fail-closed through dcScrubber before returning
// PRReviewResult.
func scrubPRReviewWalkthrough(ctx context.Context, scrubber *dcredact.Scrubber, w *PRReviewWalkthrough) error {
	if w == nil {
		return nil
	}
	if w.Overview != "" {
		ov, err := scrubPRReviewText(ctx, scrubber, "walkthrough overview", w.Overview)
		if err != nil {
			return err
		}
		w.Overview = sanitizeReviewText(ov, 2048)
	}
	for i := range w.Files {
		f := &w.Files[i]
		if f.Path != "" {
			sp, err := scrubPRReviewText(ctx, scrubber, "walkthrough file path", f.Path)
			if err != nil {
				return err
			}
			if sp != f.Path || prReviewContainsRedactionMarker(sp) {
				f.Path = "[withheld-secret-path]"
			} else {
				f.Path = sp
			}
		}
		if f.Summary != "" {
			sum, err := scrubPRReviewText(ctx, scrubber, "walkthrough file summary", f.Summary)
			if err != nil {
				return err
			}
			f.Summary = sanitizeReviewText(sum, 1024)
		}
	}
	return nil
}
