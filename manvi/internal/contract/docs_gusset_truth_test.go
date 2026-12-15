package contract

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type staleGussetClaim struct {
	name    string
	pattern *regexp.Regexp
	reason  string
}

var (
	reGeneratedBlock = regexp.MustCompile(`(?s)<!-- BEGIN GENERATED: [A-Za-z0-9_-]+ -->.*?<!-- END GENERATED: [A-Za-z0-9_-]+ -->`)
	staleGussetRules = []staleGussetClaim{
		{
			name:    "engine_unavailable",
			pattern: regexp.MustCompile(`(?i)\b(?:path\.)?engine_unavailable\b`),
			reason:  "production policy gates do not call Gusset and cannot return path.engine_unavailable",
		},
		{
			name:    "250ms_fallback",
			pattern: regexp.MustCompile(`(?i)250(?:\s|&nbsp;)*ms\b[^\n.]*fnmatch`),
			reason:  "Go's fnmatch runs all policy matching directly; there is no 250 ms Gusset fallback",
		},
		{
			name:    "gusset_makes_every_policy_decision",
			pattern: regexp.MustCompile(`(?i)(?:engine|gusset)[^\n.]*(?:makes|answers)\s+every\s+policy\s+pattern`),
			reason:  "Go's fnmatch decides every policy pattern question on every platform",
		},
		{
			name:    "fnmatch_fallback",
			pattern: regexp.MustCompile(`(?i)(?:falls?\s+back\s+to\s+(?:go'?s\s+)?` + "`?" + `fnmatch|fnmatch` + "`?" + `\s+fallback)`),
			reason:  "Go's fnmatch is the sole production policy matcher, not a fallback",
		},
		{
			name:    "policy_matching_runs_on_dc_glob",
			pattern: regexp.MustCompile(`(?i)policy\s+matching\s+runs\s+on\s+its\s+dc-glob\s+engine`),
			reason:  "policy matching runs in Go's fnmatch on every platform",
		},
		{
			name:    "pattern_questions_go_to_gusset",
			pattern: regexp.MustCompile(`(?i)pattern\s+questions\s+go\s+to\s+the\s+gusset\s+engine`),
			reason:  "policy pattern questions are decided by Go's fnmatch in both cgo and CGO_ENABLED=0 builds",
		},
	}
	gussetGuardedDocs = []string{
		"README.md",
		"CONTRIBUTING.md",
		"docs/ARCHITECTURE.md",
		"docs/TRADE_OFFS.md",
		"docs/PHILOSOPHY.md",
		"docs/COMPONENTS_AND_HARNESS.md",
		"docs/04-visual-architecture-guide.html",
	}
)

func checkNoStaleGussetProse(path, content string) []string {
	freeForm := reGeneratedBlock.ReplaceAllString(content, "")
	var findings []string
	for _, rule := range staleGussetRules {
		if loc := rule.pattern.FindString(freeForm); loc != "" {
			findings = append(findings, path+": stale Gusset claim ("+rule.name+") matched "+loc+" — "+rule.reason)
		}
	}
	return findings
}

// TestDocsContainNoStaleGussetPolicyClaims guards free-form prose outside
// generated markers across the seven architecture/overview documents against
// retired claims that Gusset executes policy matching, returns
// path.engine_unavailable, or falls back to fnmatch after 250 ms.
func TestDocsContainNoStaleGussetPolicyClaims(t *testing.T) {
	for _, relPath := range gussetGuardedDocs {
		body := readDoc(t, filepath.Join(docRoot, filepath.FromSlash(relPath)))
		for _, finding := range checkNoStaleGussetProse(relPath, body) {
			t.Error(finding)
		}
	}

	t.Run("catches_drifted_prose_outside_generated_blocks", func(t *testing.T) {
		drifted := strings.Join([]string{
			"If the engine cannot answer mid-decision the result is path.engine_unavailable.",
			"A question unanswered within 250 ms falls back to fnmatch.",
			"The Gusset engine makes every policy pattern decision.",
		}, "\n")
		got := checkNoStaleGussetProse("synthetic.md", drifted)
		joined := strings.Join(got, "\n")
		for _, want := range []string{"engine_unavailable", "250ms_fallback", "gusset_makes_every_policy_decision", "fnmatch_fallback"} {
			if !strings.Contains(joined, want) {
				t.Errorf("expected rule %q to fire on synthetic drifted prose, got: %v", want, got)
			}
		}
	})
}
