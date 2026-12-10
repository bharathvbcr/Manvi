package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
)

// skillsSectionOrder places the skills listing after every guidance section
// (the last of which sits at 50) and after the project instructions at 35.
// The listing is non-Essential, so under budget pressure it is the first thing
// the assembler drops, ahead of every Essential section.
const skillsSectionOrder = 60

// skillsSourceName and projectInstructionsName are the names of the two sources
// the per-turn resolution adds to the prompt, named once so the names a spec may
// not reuse are the names the sources have.
const (
	skillsSourceName        = "skills"
	projectInstructionsName = "project-instructions"
)

// skillsBudgetShare is the divisor on the prompt's token budget: the listing
// may take one part in this many of it. A repository with many skills must not
// be able to crowd out the rules, so the listing is bounded rather than
// trusted to fit.
const skillsBudgetShare = 4

// skillLoader is what the prompt needs from the skills owner. One production
// implementation: *devcouncil.Registry, the same reader devcouncil_load_skill
// answers from, so the names listed here are the names it accepts.
type skillLoader interface {
	LoadSkills(ctx context.Context) (harness.SkillSet, error)
	// NoteListedSkills tells the loader which names this prompt carries, so a
	// refusal of an unknown name can offer the ones it does not.
	NoteListedSkills(names []string)
}

// skillsForPrompt resolves a turn's skills listing once, for both faces.
//
// It returns the source to register, nil when there is nothing to list, and the
// notices to surface through the prompt-fault path: each rejected skill with
// its reason, the counts past the loader's bounds, and a failed load. A failed
// load, a cancelled one included, is a single notice and never an empty
// section: the turn runs without a listing and says so.
//
// budgetTokens is the prompt's token budget, zero for an unbounded prompt, in
// which case only the loader's own hard caps apply.
func skillsForPrompt(ctx context.Context, loader skillLoader, budgetTokens int) (prompt.Source, []string) {
	unread := func(err error) (prompt.Source, []string) {
		loader.NoteListedSkills(nil)
		return nil, []string{fmt.Sprintf("skills could not be read, so none are listed this turn: %v", err)}
	}
	if err := ctx.Err(); err != nil {
		return unread(err)
	}
	set, err := loader.LoadSkills(ctx)
	if err == nil {
		// A read cut short by cancellation can come back as a short list.
		err = ctx.Err()
	}
	if err != nil {
		return unread(err)
	}
	var notices []string
	for _, r := range set.Rejected {
		notices = append(notices, fmt.Sprintf("skill %q was rejected and is not listed: %s", r.Name, r.Reason))
	}
	if set.RejectedOmitted > 0 {
		notices = append(notices, fmt.Sprintf("%d more skill directories were rejected and are not named here", set.RejectedOmitted))
	}
	if set.NotExamined > 0 {
		notices = append(notices, fmt.Sprintf("%d skill directories past the limit of %d were not examined; the listing is a prefix",
			set.NotExamined, harness.MaxSkills))
	}
	if set.ListingCut {
		notices = append(notices, fmt.Sprintf("the skills directory holds more than %d entries; only the first %d were considered, so the listing may be missing skills",
			harness.MaxSkillDirEntries, harness.MaxSkillDirEntries))
	}
	limit := 0
	if budgetTokens > 0 {
		limit = budgetTokens / skillsBudgetShare
	}
	listing, ok := harness.RenderSkills(set.Skills, limit)
	if !ok {
		loader.NoteListedSkills(nil)
		if len(set.Skills) > 0 {
			notices = append(notices, fmt.Sprintf("%d skills exist but the listing does not fit in %d tokens; none are listed",
				len(set.Skills), limit))
		}
		return nil, notices
	}
	loader.NoteListedSkills(listing.Listed)
	return prompt.Static(skillsSourceName, skillsSectionOrder, false, listing.Text), notices
}

// noticeOnce reports a standing condition once rather than on every turn.
//
// Both faces resolve the skills listing every turn, and a rejected skill is the
// same on turn two as on turn one, so printing each notice each turn buries the
// one turn where something changed. It keeps the digest of the last notice set,
// sorted so the order of discovery cannot matter, and passes a set through only
// when it differs from that one. An empty set is remembered too, so a condition
// that clears and comes back is reported again. The zero value is ready.
type noticeOnce struct {
	last [sha256.Size]byte
	seen bool
}

// fresh returns notices when the set differs from the last one passed, and nil
// when it is unchanged.
func (n *noticeOnce) fresh(notices []string) []string {
	sorted := append([]string(nil), notices...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	if n.seen && sum == n.last {
		return nil
	}
	n.last, n.seen = sum, true
	return notices
}

// OptionalBehavioralSkillTemplates returns the five optional behavioral
// workflow templates that were removed from the default compiled system prompt.
// Workspaces that want these workflows can install them under .agents/skills/
// (via WriteBehavioralSkillTemplates) so they load on demand through
// skillsForPrompt and devcouncil_load_skill instead of inflating every turn.
func OptionalBehavioralSkillTemplates() []harness.Skill {
	return []harness.Skill{
		{
			Name:        "codebase-review",
			Description: "Systematic codebase review and core reuse guidance before implementing changes.",
			Body: "Systematic Review & Core Reuse:\n" +
				"Upon initiating any project, systematically review the codebase to comprehend existing\n" +
				"functions, registries, and features. Construct upon them as a deliberate core.\n" +
				"Strictly avoid duplication, parallel abstractions, and bloat: extend existing seams\n" +
				"rather than standing up duplicate implementations.",
		},
		{
			Name:        "mode-guidance",
			Description: "Workflow guidance for pair programming vs autonomous YOLO execution posture.",
			Body: "Pair Programming & Guidance:\n" +
				"Collaborate transparently with the user. Clearly communicate rationale for non-obvious changes,\n" +
				"design tradeoffs, and verification evidence. For underspecified requirements, formulate structured plans.\n\n" +
				"YOLO Autonomous Mode:\n" +
				"Move fast with decisive, autonomous execution. Take initiative to explore, discover files,\n" +
				"test hypotheses, and create structured artifacts. When options are ambiguous, proceed with the recommended default.",
		},
		{
			Name:        "problem-deconstruction",
			Description: "Deconstruct problems, formulate hypotheses, and characterize baseline behavior with tests first.",
			Body: "Problem Deconstruction & Hypotheses:\n" +
				"Before implementation, deconstruct problems and formulate explicit hypotheses.\n" +
				"Verify completeness by identifying and resolving all gaps.\n" +
				"Break it before you fix it: characterize baseline behavior with tests before modifying code,\n" +
				"and maintain clean persistent artifacts under .devcouncil/artifacts/.",
		},
		{
			Name:        "hardening-stress-testing",
			Description: "Maximal hardening, boundary validation, and adversarial stress-testing workflow.",
			Body: "Hardening & Adversarial Stress-Testing:\n" +
				"Guarantee universality and resilience by applying maximal hardening measures: validate boundaries,\n" +
				"fail closed, bound timeouts and retries, and propagate cancellation. Rigorously stress-test and\n" +
				"adversarially probe the solution (empty, nil, boundary, concurrent, and error inputs) to disrupt\n" +
				"existing logic and confirm robustness prior to deployment.",
		},
		{
			Name:        "inquiry-impact",
			Description: "Clarify user intent and surface architectural trade-offs early on complex or UI tasks.",
			Body: "Inquiry & Decision Impact:\n" +
				"Prioritize inquiry and clarify the impact of decisions before undertaking complex tasks\n" +
				"or designing the UI for collaborative applications. Clarify user intent and surface\n" +
				"architectural trade-offs early.",
		},
	}
}

// LookupBehavioralSkillTemplate returns one optional behavioral skill template by name.
func LookupBehavioralSkillTemplate(name string) (harness.Skill, bool) {
	for _, s := range OptionalBehavioralSkillTemplates() {
		if s.Name == name {
			return s, true
		}
	}
	return harness.Skill{}, false
}

// RenderBehavioralSkillTemplate formats a skill template as a SKILL.md document
// compatible with harness.LoadSkills.
func RenderBehavioralSkillTemplate(s harness.Skill) string {
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s\n", s.Name, s.Description, strings.TrimSpace(s.Body))
}

// WriteBehavioralSkillTemplates writes the named optional behavioral skill
// templates (or all five when names is empty) into skillsDir/<name>/SKILL.md
// so they can be discovered and loaded via skillsForPrompt and devcouncil_load_skill.
func WriteBehavioralSkillTemplates(skillsDir string, names ...string) error {
	templates := OptionalBehavioralSkillTemplates()
	if len(names) > 0 {
		selected := make([]harness.Skill, 0, len(names))
		for _, name := range names {
			s, ok := LookupBehavioralSkillTemplate(name)
			if !ok {
				return fmt.Errorf("unknown behavioral skill template %q", name)
			}
			selected = append(selected, s)
		}
		templates = selected
	}
	for _, s := range templates {
		dir := filepath.Join(skillsDir, s.Name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, harness.SkillFile), []byte(RenderBehavioralSkillTemplate(s)), 0o600); err != nil {
			return err
		}
	}
	return nil
}
