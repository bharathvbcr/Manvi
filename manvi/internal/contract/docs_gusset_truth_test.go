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
			name:    "no_gate_calls_gusset",
			pattern: regexp.MustCompile(`(?i)no\s+policy\s+gate\s+calls\s+the\s+gusset|not\s+used\s+for\s+policy\s+matching|gusset-check` + "`?" + `(?:</code>)?\s+only\b`),
			reason:  "manvi serve's host policy gates ask the linked Gusset engine",
		},
		{
			name:    "fnmatch_on_every_platform",
			pattern: regexp.MustCompile(`(?i)fnmatch[^\n.]*\bon\s+every\s+platform`),
			reason:  "manvi serve in a cgo macOS or Linux build asks Gusset, not Go's fnmatch",
		},
		{
			name:    "250ms_fallback",
			pattern: regexp.MustCompile(`(?i)250(?:\s|&nbsp;)*ms\b[^\n.]*fnmatch`),
			reason:  "an engine that cannot answer is a denial; there is no 250 ms fallback to fnmatch",
		},
		{
			name:    "gusset_makes_every_policy_decision",
			pattern: regexp.MustCompile(`(?i)(?:engine|gusset)[^\n.]*(?:makes|answers)\s+every\s+policy\s+pattern`),
			reason:  "only manvi serve's host gates ask Gusset; the command-line gate and builds without the archive ask Go's fnmatch",
		},
		{
			name:    "fnmatch_fallback",
			pattern: regexp.MustCompile(`(?i)(?:falls?\s+back\s+to\s+(?:go'?s\s+)?` + "`?" + `fnmatch|fnmatch` + "`?" + `\s+fallback)`),
			reason:  "a build uses one matcher throughout; a gate Gusset cannot answer denies instead of asking fnmatch",
		},
		{
			name:    "policy_matching_runs_on_dc_glob",
			pattern: regexp.MustCompile(`(?i)policy\s+matching\s+runs\s+on\s+its\s+dc-glob\s+engine`),
			reason:  "that is true of manvi serve in a cgo macOS or Linux build only",
		},
		{
			name:    "pattern_questions_go_to_gusset",
			pattern: regexp.MustCompile(`(?i)pattern\s+questions\s+go\s+to\s+the\s+gusset\s+engine`),
			reason:  "only manvi serve's do, and only in a cgo macOS or Linux build",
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
// retired claims: that no policy gate asks Gusset, that every gate does, or that
// a gate Gusset cannot answer falls back to fnmatch.
func TestDocsContainNoStaleGussetPolicyClaims(t *testing.T) {
	for _, relPath := range gussetGuardedDocs {
		body := readDoc(t, filepath.Join(docRoot, filepath.FromSlash(relPath)))
		for _, finding := range checkNoStaleGussetProse(relPath, body) {
			t.Error(finding)
		}
	}

	t.Run("catches_drifted_prose_outside_generated_blocks", func(t *testing.T) {
		drifted := strings.Join([]string{
			"Go's fnmatch decides policy questions on every platform.",
			"No policy gate calls the Gusset engine.",
			"A question unanswered within 250 ms falls back to fnmatch.",
			"The Gusset engine makes every policy pattern decision.",
		}, "\n")
		got := checkNoStaleGussetProse("synthetic.md", drifted)
		joined := strings.Join(got, "\n")
		for _, want := range []string{"no_gate_calls_gusset", "fnmatch_on_every_platform", "250ms_fallback", "gusset_makes_every_policy_decision", "fnmatch_fallback"} {
			if !strings.Contains(joined, want) {
				t.Errorf("expected rule %q to fire on synthetic drifted prose, got: %v", want, got)
			}
		}
	})
}
