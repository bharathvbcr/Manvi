package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// PromptOptions is what the assembled prompt has to match.
type PromptOptions struct {
	// Provider selects provider-specific scaffolding.
	Provider string
	// Tools, when non-nil, is the live tools.Registry from which the
	// CapabilitySurface (offered tools, active groups, write permissions) is
	// derived directly.
	Tools *tools.Registry
	// CoreOnly narrows the derived tool surface to CoreSchemas when Tools is set.
	CoreOnly bool
	// Surface, when non-nil, overrides the derived CapabilitySurface directly.
	Surface prompt.CapabilitySurface
	// TaskToolsOffered reports whether the task-lifecycle tools are in the set
	// the model can see. When they are not, the prompt must not tell it to use
	// them: naming a tool that is not offered spends tokens teaching the model
	// to reach for something that does not exist, and a refusal it cannot act
	// on is worse than silence.
	TaskToolsOffered bool
	// BatchOffered reports whether devcouncil_batch is in the offered set, by
	// the same rule as TaskToolsOffered: the operating contract tells the
	// model to batch only when there is a batch tool to call.
	BatchOffered bool
	// DynamicTools reports whether the offered set can grow during the turn.
	//
	// It changes what is true about an unlisted tool, which the tool contract
	// otherwise states flatly: without dynamic loading a tool that is not
	// listed does not exist and naming it wastes a step, and with it the tool
	// exists and there is a call that fetches it. A model told the first while
	// the second is true does not decline — it substitutes the nearest listed
	// tool, which is the failure llm.local.core_tools_only was measured
	// producing (0/32 on tasks needing an omitted tool, never once declining).
	DynamicTools bool
	// ActiveGroups names the tool groups the model can actually reach this
	// turn, from tools.Registry.ActiveGroups. Guidance for a group the model
	// does not hold is context spent on a capability that is not there.
	ActiveGroups []string
	// CodeMapAvailable reports whether the code graph can actually be reached
	// this turn: the navigation tools are held or can be activated, and an
	// index and a binary exist behind them.
	//
	// All three have to be true and any one of them can be false
	// independently, which is why this is a resolved answer rather than
	// something the prompt infers from the group list.
	CodeMapAvailable bool
	// DocLookupAvailable reports whether this harness can reach documentation
	// at all — which, absent an MCP server that provides it, it cannot: there
	// is no first-party fetch, and a shell `curl` without a lease is refused
	// by name.
	//
	// Instructing a model to consult current documentation when nothing here
	// can fetch any is not harmless advice. It is an instruction whose only
	// available compliance is to recall something and present it as checked.
	DocLookupAvailable bool
	// Areas is the repository's own shape, from the code map, used to orient
	// the model instead of asking it to go and discover the layout.
	Areas []repomap.AreaSummary
	// Instructions is the project's instructions section, read once for the
	// turn by resolveTurnInputs through the repository's gated reader. Nil
	// means there is none, or it could not be read; InstructionNotices says
	// which. Every place that lists the prompt's sources reads this, so none of
	// them touches the file.
	Instructions prompt.Source
	// InstructionNotices are the faults of that read, surfaced with the
	// assembly's own faults.
	InstructionNotices []string
	// Skills is the repository's skills listing, resolved once for the turn by
	// skillsForPrompt beside the project instructions. Nil means there are no
	// skills to list, or none could be read; SkillNotices says which.
	Skills prompt.Source
	// SkillNotices are the faults of that resolution, surfaced with the
	// assembly's own faults.
	SkillNotices []string
	// SpecSources are the sections of the harness spec the session runs with,
	// resolved once for the turn by resolveTurnInputs. They are never Essential
	// and sit at Order 60 or later, so a spec cannot displace a fixed section
	// and is the first thing a budget drops. Nil means no spec applies;
	// SpecNotices says why when one was named.
	SpecSources []prompt.Source
	// SpecNotices are the faults of that resolution.
	SpecNotices []string
}

// assemblePromptReported builds the system prompt and keeps the account of how
// it was built. It is the only assembly path: the string-only wrappers that
// sent faults to stderr were retired with the line-mode face.
//
// The Report has always been computed and always been thrown away: the faults
// went to stderr, which is invisible under this face's alternate screen and is
// not part of any session. So a turn whose hypothesis and hardening guidance
// had been displaced by an oversized instructions file looked, in the log and
// in every resumed session, exactly like one that carried them — and the
// evidence trail could not explain the difference in behaviour.
func assemblePromptReported(reg *flags.Registry, opts PromptOptions) (string, prompt.Report, []string) {
	pReg, surface, regFaults := promptRegistry(reg, opts)
	budget := promptTokenBudget(reg, opts.Provider)
	text, report := pReg.Compile(surface, budget)
	faults := append(regFaults, reportFaults(report)...)
	faults = append(faults, opts.InstructionNotices...)
	faults = append(faults, opts.SkillNotices...)
	return text, report, append(faults, opts.SpecNotices...)
}

// reportFaults extracts actionable prompt faults (failed contributors, budget
// drops, empty contributions) from report while ignoring intentional capability
// or provider omissions recorded in Report.Omitted.
func reportFaults(report prompt.Report) []string {
	var faults []string
	for _, f := range report.Failed {
		faults = append(faults, fmt.Sprintf("%q is missing from the prompt: %s", f.Source, f.Reason))
	}
	for _, o := range report.Omitted {
		if prompt.IsCapabilityOmission(o) {
			continue
		}
		faults = append(faults, fmt.Sprintf("%q is missing from the prompt: %s", o.Source, o.Reason))
	}
	return faults
}

// recordPromptAssembly writes what a turn's prompt actually carried into the
// session log.
//
// Failure to record is returned rather than swallowed. This is the event that
// explains a turn behaving unlike the prompt an operator believes it sent, and
// a log missing it is a log that will be read as though the prompt were whole.
//
// text is the exact system prompt the report describes. Its digest is recorded
// beside the section list because the list cannot show a changed byte, and a
// changed byte is what makes a provider's prefix cache go cold.
func recordPromptAssembly(log *session.Log, report prompt.Report, text string, budget int, spec specIdentity) error {
	if log == nil {
		return nil
	}
	sum := sha256.Sum256([]byte(text))
	data := session.PromptAssembledData{
		Tokens: report.Tokens, Budget: budget, Digest: hex.EncodeToString(sum[:]),
		SpecName: spec.Name, SpecDigest: spec.Digest,
	}
	for _, in := range report.Included {
		data.Included = append(data.Included, in.Name)
	}
	// Three lists, because they mean different things: Omitted holds sections
	// the budget refused, Failed holds contributors that broke, and Overrun
	// holds essential sections kept past the budget, which the model did see.
	// Flattening them would lose which happened.
	for _, group := range [][]prompt.Omitted{report.Omitted, report.Failed} {
		for _, o := range group {
			data.Dropped = append(data.Dropped, o.Name+": "+o.Reason)
		}
	}
	for _, o := range report.Overrun {
		data.Overrun = append(data.Overrun, o.Name+": "+o.Reason)
	}
	_, err := log.Append(session.PromptAssembled, data)
	return err
}

// promptTokenBudget is how many estimated tokens the system prompt may spend
// before non-essential sections start being dropped.
//
// It is a share of the model's declared context window rather than a constant,
// because the number only means anything relative to what the model has: 3,000
// tokens of preamble is rounding error on a frontier context and a tenth of a
// small local one. Zero means unbounded, which is what a frontier provider
// gets — there the prompt has never been the scarce resource, and a budget
// that never binds is a number to maintain for nothing.
//
// The share is deliberately generous. This is a backstop against a section
// growing without bound — in practice project-instructions, which is whatever
// AGENTS.md happens to say — not a lever for shaving the fixed sections, which
// is what the compact density is for. A budget tight enough to bite on a
// healthy prompt would drop guidance on every turn and report a fault every
// time, which trains an operator to ignore the report.
func promptTokenBudget(reg *flags.Registry, provider string) int {
	if provider != local.Name {
		return 0
	}
	window, _, err := reg.Int(flags.LLMLocalContextWindow)
	if err != nil || window <= 0 {
		return 0
	}
	return window / promptBudgetShare
}

// promptBudgetShare is the divisor in promptTokenBudget: the system prompt may
// use up to one part in this many of the context window. At the default 32,768
// window that is 4,096 tokens, against a full prompt of roughly 900.
const promptBudgetShare = 8

// surfaceFromToolRegistry derives a prompt.Surface directly from a live
// tools.Registry so prompt compilation is structurally aligned with the exact
// tools, groups, and write permissions offered to the model.
func surfaceFromToolRegistry(pipeline *tools.Registry, provider string, density prompt.Density, coreOnly, readOnly bool) prompt.Surface {
	if pipeline == nil {
		return prompt.NewSurface(provider, density, nil, nil, !readOnly)
	}
	schemas := pipeline.Schemas()
	if coreOnly {
		schemas = pipeline.CoreSchemas()
	}
	toolNames := make([]string, 0, len(schemas))
	offered := make(map[string]bool, len(schemas))
	for _, s := range schemas {
		toolNames = append(toolNames, s.Name)
		offered[s.Name] = true
	}
	canWrite := false
	if !readOnly {
		for _, summary := range pipeline.ListSummaries() {
			if offered[summary.Name] && !summary.ReadOnly {
				canWrite = true
				break
			}
		}
	}
	return prompt.NewSurface(provider, density, toolNames, pipeline.ActiveGroups(), canWrite)
}

// capabilitySurfaceForOptions resolves the CapabilitySurface for a turn from
// opts.Surface, opts.Tools, or legacy PromptOptions fields.
func capabilitySurfaceForOptions(reg *flags.Registry, opts PromptOptions) prompt.CapabilitySurface {
	density := prompt.DensityFull
	if guidanceRouterEnabled(reg, opts.Provider) {
		density = prompt.DensityCompact
	}
	if opts.Surface != nil {
		return opts.Surface
	}
	var base prompt.Surface
	if opts.Tools != nil {
		base = surfaceFromToolRegistry(opts.Tools, opts.Provider, density, opts.CoreOnly, false)
	} else {
		var toolNames []string
		if opts.TaskToolsOffered {
			toolNames = append(toolNames, taskCheckoutTool, "devcouncil_next_task")
		}
		if opts.BatchOffered {
			toolNames = append(toolNames, "devcouncil_batch")
		}
		if opts.DynamicTools {
			toolNames = append(toolNames, "devcouncil_search_tools", tools.ActivateToolName)
		}
		base = prompt.NewSurface(opts.Provider, density, toolNames, opts.ActiveGroups, true)
	}
	// Preserve explicit option flags when tests or callers override them beside
	// or without a live registry.
	if opts.TaskToolsOffered && !base.HasTool(taskCheckoutTool) {
		if base.Tools == nil {
			base.Tools = make(map[string]bool)
		}
		base.Tools[taskCheckoutTool] = true
		base.Tools["devcouncil_next_task"] = true
	}
	if opts.BatchOffered && !base.HasTool("devcouncil_batch") {
		if base.Tools == nil {
			base.Tools = make(map[string]bool)
		}
		base.Tools["devcouncil_batch"] = true
	}
	if opts.DynamicTools {
		if base.Tools == nil {
			base.Tools = make(map[string]bool)
		}
		base.Tools["devcouncil_search_tools"] = true
		base.Tools[tools.ActivateToolName] = true
	}
	if len(opts.ActiveGroups) > 0 {
		if base.Groups == nil {
			base.Groups = make(map[string]bool)
		}
		for _, g := range opts.ActiveGroups {
			base.Groups[strings.ToLower(g)] = true
		}
	}
	if opts.DocLookupAvailable {
		if base.Groups == nil {
			base.Groups = make(map[string]bool)
		}
		base.Groups[tools.GroupWeb] = true
	}
	if opts.CodeMapAvailable {
		if base.Tools == nil {
			base.Tools = make(map[string]bool)
		}
		base.Tools[codeMapCapabilityMarker] = true
	}
	return base
}

// codeMapCapabilityMarker is a capability key representing a live code map
// (index + binary + reachable nav tools).
const codeMapCapabilityMarker = "capability:code_map"

// promptSources returns the active prompt.Sources for a turn, derived from the
// shared declarative prompt.Registry. Kept for callers and tests that inspect
// active sections directly.
func promptSources(reg *flags.Registry, opts PromptOptions) []prompt.Source {
	pReg, surface, _ := promptRegistry(reg, opts)
	_, report := pReg.Compile(surface, 0)
	included := make(map[string]bool, len(report.Included))
	for _, in := range report.Included {
		included[in.Name] = true
	}
	// Reconstruct active sources deterministically from the compiled registry.
	var out []prompt.Source
	for _, d := range defaultPromptDescriptors(reg, opts) {
		if !included[d.Name] {
			continue
		}
		text := d.Text
		if d.Render != nil {
			text = d.Render(surface)
		}
		out = append(out, prompt.Static(d.Name, d.Order, d.Essential, text))
	}
	if opts.Instructions != nil {
		out = append(out, opts.Instructions)
	}
	if opts.Skills != nil {
		out = append(out, opts.Skills)
	}
	out = append(out, opts.SpecSources...)
	return out
}

// defaultPromptDescriptors declares the default system prompt catalog.
// The five rigid behavioral scaffolds (codebase-review, mode-guidance,
// problem-deconstruction, hardening-stress-testing, inquiry-impact) are no
// longer compiled by default; they ship as optional workspace skill templates
// in promptskills.go.
func defaultPromptDescriptors(reg *flags.Registry, opts PromptOptions) []prompt.SectionDescriptor {
	posture, _, _ := reg.String(flags.HarnessPosture)
	descs := []prompt.SectionDescriptor{
		{
			Name:      "identity",
			Order:     10,
			Essential: true,
			Text: "You are a builder agent inside MANVI (DevCouncil harness).\n\n" +
				"Work through the native devcouncil_* tools. They are the only way to read or write\n" +
				"files here, and every write passes a policy gate before it lands.",
		},
		{
			Name:      "operating-contract",
			Order:     12,
			Essential: true,
			Render: func(s prompt.CapabilitySurface) string {
				return operatingContractSection(s.HasTool("devcouncil_batch"))
			},
		},
		{
			Name:      "environment",
			Order:     15,
			Essential: true,
			Providers: []string{local.Name},
			Render:    func(prompt.CapabilitySurface) string { return environmentSection() },
		},
		{
			Name:      "posture",
			Order:     20,
			Essential: true,
			Render: func(s prompt.CapabilitySurface) string {
				text := fmt.Sprintf("Posture: %s.", posture)
				effect := flags.DescribePosture(posture)
				if !effect.Relaxed {
					return text
				}
				text += "\n" + effect.Notice
				if s.Density() == prompt.DensityFull {
					text += "\n" +
						"A relaxed posture is not permission to widen what you were asked to do: it\n" +
						"means the operator, not the gate, is the only thing left checking."
				}
				return text
			},
		},
		{
			Name:           "grounding-docs",
			Order:          23,
			Essential:      false,
			RequiresGroups: []string{tools.GroupWeb},
			Render: func(s prompt.CapabilitySurface) string {
				if s.Density() == prompt.DensityCompact {
					return "Grounding:\n" +
						"Check current documentation rather than relying on memory."
				}
				return "Grounding:\n" +
					"When working with a language, library, or framework, check its current documentation\n" +
					"rather than relying on memory or intuition. Recall of an API is a guess about the\n" +
					"version in front of you; the documentation is the version in front of you."
			},
		},
		{
			Name:          "devmap-grounding",
			Order:         24,
			Essential:     false,
			RequiresTools: []string{codeMapCapabilityMarker},
			Render: func(s prompt.CapabilitySurface) string {
				if s.Density() == prompt.DensityCompact {
					return "Dev map:\n" +
						"Use the repository dev map for structured symbol navigation rather than guessing\n" +
						"at paths."
				}
				return "Dev map:\n" +
					"This repository has a code index. Use the dev map and code intelligence for structured\n" +
					"navigation and exact symbol relationships rather than guessing at paths or grepping for\n" +
					"names you expect to exist."
			},
		},
		{
			Name:           "nav-guidance",
			Order:          26,
			Essential:      false,
			RequiresTools:  []string{codeMapCapabilityMarker},
			RequiresGroups: []string{tools.GroupNav},
			Text: "Dev map navigation:\n" +
				"  - devcouncil_code answers from the code graph: explore (definitions with callers\n" +
				"    and callees), impact (what depends on it), trace (how A reaches B) and affected\n" +
				"    (which tests reach it). Ask it before grep for \"who calls this\", \"what\n" +
				"    breaks\" and \"which tests cover this\".\n" +
				"  - The graph is built from an index that can be stale. When it disagrees with\n" +
				"    the file you just read, the file wins.",
		},
		{
			Name:           "subagent-guidance",
			Order:          27,
			Essential:      false,
			RequiresGroups: []string{tools.GroupSubagent},
			Text: "Delegating to sub-agents:\n" +
				"  - Give each child one scoped instruction and the context to act on it; a child\n" +
				"    does not see this conversation.\n" +
				"  - A child cannot dispatch children, so do not plan a tree.\n" +
				"  - Read what each child returned before acting on it. An empty summary is a\n" +
				"    failure, not a silent success.",
		},
		{
			Name:      "tasks",
			Order:     30,
			Essential: true,
			Render: func(s prompt.CapabilitySurface) string {
				if !s.HasTool(taskCheckoutTool) {
					return "There is no task to check out here. Read, edit and run commands directly;\n" +
						"the gate judges each write on its own."
				}
				if s.Density() == prompt.DensityCompact {
					return "Tasks: devcouncil_next_task lists planned work. Check a task out only if it is\n" +
						"listed there — task ids cannot be invented. If the work is not a planned task,\n" +
						"read, edit and run commands directly."
				}
				return "Tasks: devcouncil_next_task lists planned work. Check a task out only if it is\n" +
					"listed there — task ids cannot be invented, and inventing one is refused. If the\n" +
					"work you were asked to do is not a planned task, do not look for one and do not\n" +
					"check one out: read, edit and run commands directly. The gate judges each write\n" +
					"on its own in that case."
			},
		},
		{
			Name:      "policy",
			Order:     40,
			Essential: true,
			Text: "A blocked write is not a reason to try another path to the same file — in\n" +
				"particular, do not write through the shell what the write tool refused. Say what\n" +
				"was blocked and why, and let the operator decide.",
		},
		{
			Name:      "tool-contract",
			Order:     45,
			Essential: true,
			Providers: []string{local.Name},
			Render: func(s prompt.CapabilitySurface) string {
				dynamic := s.HasTool("devcouncil_search_tools") && s.HasTool(tools.ActivateToolName)
				return toolContractSection(dynamic, s.HasTool(codeMapCapabilityMarker))
			},
		},
		{
			Name:          "tool-discovery",
			Order:         46,
			Essential:     true,
			RequiresTools: []string{"devcouncil_search_tools", tools.ActivateToolName},
			Text:          toolDiscoverySection(),
		},
		{
			Name:      "working-method",
			Order:     50,
			Essential: false,
			Providers: []string{local.Name},
			Text:      workingMethodSection(),
		},
	}
	if len(opts.Areas) > 0 {
		areas := opts.Areas
		descs = append(descs, prompt.SectionDescriptor{
			Name:      "repo-orientation",
			Order:     21,
			Essential: false,
			Render: func(s prompt.CapabilitySurface) string {
				return repoOrientationSection(areas, s.Density())
			},
		})
	}
	return descs
}

// promptRegistry constructs the shared declarative prompt.Registry and its
// derived CapabilitySurface for a turn.
func promptRegistry(reg *flags.Registry, opts PromptOptions) (*prompt.Registry, prompt.CapabilitySurface, []string) {
	pReg := prompt.NewRegistry()
	surface := capabilitySurfaceForOptions(reg, opts)
	var faults []string
	for _, d := range defaultPromptDescriptors(reg, opts) {
		if err := pReg.Register(d); err != nil {
			faults = append(faults, fmt.Sprintf("%q was not registered: %v", d.Name, err))
		}
	}
	for _, src := range []prompt.Source{opts.Instructions, opts.Skills} {
		if src == nil {
			continue
		}
		if err := pReg.AddSource(src); err != nil {
			faults = append(faults, fmt.Sprintf("%q was not registered: %v", src.Name(), err))
		}
	}
	for _, src := range opts.SpecSources {
		if src == nil {
			continue
		}
		if err := pReg.AddSource(src); err != nil {
			faults = append(faults, fmt.Sprintf("%q was not registered: %v", src.Name(), err))
		}
	}
	return pReg, surface, faults
}

// projectInstructionFiles are the files the project's own instructions are read
// from, in order: the first that exists, is not empty and is allowed is used.
var projectInstructionFiles = []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"}

// maxProjectInstructionBytes bounds the instructions file on every provider.
// A budget bounds it only where there is one (a local model); a frontier
// provider has none, and an unbounded read there was an unbounded prompt, paid
// for on every turn. 256 KiB is about sixty-four thousand tokens, far past any
// instructions file anyone reads. A larger file is refused with its size rather
// than truncated, because half the rules reads as all of them; the reader
// enforces the bound against the opened descriptor, not against a stat.
const maxProjectInstructionBytes = 256 * 1024

// projectInstructionsSource reads the project's instructions through read, the
// repository's own contained reader (devcouncil.RepoReaderAt over the project
// root): the read gate, a pinned path that never follows a link, regular files
// only, one name for the file, and the size bound above. It was a bare
// os.ReadFile of the working directory, which followed a symbolic link to a
// credential outside the repository into the system prompt and blocked forever
// on a FIFO.
//
// What happens to a file that is refused is decided here once. The turn runs
// without that file and the notices say why, the way a rejected skill is
// reported: the operator learns of it through the prompt-fault path, and a
// repository cannot fail a turn by planting a bad file. The next candidate is
// still tried, so a repository that links AGENTS.md to CLAUDE.md (a link is
// refused, as for a skill) gets the real file. A file that is absent or has
// only whitespace is not a fault. A cancelled read is not a verdict on the
// file: it ends the search and is reported as what it is.
//
// It reads the files, so it is called once per turn, by resolveTurnInputs; the
// source it returns travels in PromptOptions.
func projectInstructionsSource(read harness.ReadFunc, budget int) (prompt.Source, []string) {
	var notices []string
	for _, name := range projectInstructionFiles {
		data, err := read(name, maxProjectInstructionBytes)
		switch {
		case err == nil:
			if len(bytes.TrimSpace(data)) == 0 {
				continue
			}
			body := boundProjectInstructions(strings.TrimSpace(string(data)), budget)
			return prompt.Static(projectInstructionsName, 35, false,
				fmt.Sprintf("Project instructions (%s):\n%s", name, body)), notices
		case errors.Is(err, fs.ErrNotExist):
			continue
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			return nil, append(notices, fmt.Sprintf("project instructions were not read this turn, so none are in the prompt: %v", err))
		default:
			notices = append(notices, fmt.Sprintf("project instructions: %s was not read and is not in the prompt: %v", name, err))
		}
	}
	return nil, notices
}

// projectInstructionShare is the fraction of the prompt budget this file may
// occupy: one over this, so 2 means half.
//
// It exists because assembly is a single greedy pass in section order and this
// section sits at 35, ahead of the four that carry hypotheses, hardening,
// inquiry and working method at 42 through 50. An instructions file large
// enough to fit and large enough to exhaust what remains therefore displaced
// exactly those four — silently, since the report went to stderr, which is
// invisible under the TUI's alternate screen.
//
// Bounding this rather than reordering the sections is the deliberate half of
// the fix. The operator's own instructions are more specific to the task than
// any generic guidance here, so they should not be the first thing dropped;
// what they should not be able to do is take everything else with them.
const projectInstructionShare = 2

// boundProjectInstructions trims the instructions file to its share of the
// budget, on a line boundary, and says that it did.
//
// Cut at a line rather than at a character because half a sentence of a rule is
// worse than no rule: it reads as a complete instruction that happens to be
// wrong. The marker is not decoration — an operator whose instructions stop
// being followed needs to know the file is too long for the window rather than
// concluding the model ignores them.
func boundProjectInstructions(body string, budget int) string {
	if budget <= 0 {
		// No budget means an unbounded prompt, which is what every non-local
		// provider gets. Nothing here is scarce, so nothing is cut.
		return body
	}
	limit := budget / projectInstructionShare
	if prompt.EstimateTokens(body) <= limit {
		return body
	}
	var kept strings.Builder
	spent := 0
	for line := range strings.Lines(body) {
		cost := prompt.EstimateTokens(line)
		if spent+cost > limit {
			break
		}
		kept.WriteString(line)
		spent += cost
	}
	return strings.TrimRight(kept.String(), "\n") +
		fmt.Sprintf("\n\n[this instructions file was cut here: it exceeds %d tokens, which is "+
			"half the system-prompt budget on this model. The rest was not sent. Shorten it, or "+
			"the guidance after it in the prompt is what pays for the excess]", limit)
}

// assembleSections registers every source, assembles, and names every source
// whose content did not reach the prompt.
//
// The test is "did this source's content arrive", not "does the Report mention
// it". Comparing what was registered against Report.Included answers the
// question directly, and stays correct if the Report grows new reasons; an
// essential section kept past the budget is in Included (and in Report.Overrun,
// not Omitted), so it is not reported missing.
func assembleSections(sources []prompt.Source, maxTokens int) (string, prompt.Report, []string) {
	a := prompt.New()
	a.MaxTokens = maxTokens
	var faults, registered []string
	for _, src := range sources {
		if err := a.Add(src); err != nil {
			// Add refuses a duplicate or unnamed source, which makes the
			// report ambiguous about which contributor produced what. That is
			// a programming error, but it was being discarded seven times over
			// and would have cost a whole section without a word.
			faults = append(faults, fmt.Sprintf("%q was not registered: %v", src.Name(), err))
			continue
		}
		registered = append(registered, src.Name())
	}

	text, report := a.Assemble()

	arrived := make(map[string]bool, len(report.Included))
	for _, in := range report.Included {
		arrived[in.Source] = true
	}
	for _, name := range registered {
		if arrived[name] {
			continue
		}
		faults = append(faults, fmt.Sprintf("%q is missing from the prompt: %s", name, whyMissing(report, name)))
	}
	return text, report, faults
}

// whyMissing recovers the Report's own account of a source that did not
// arrive. A reason the assembler already worked out is more use than one this
// function invents, and the fallback exists only so a source that vanished for
// a reason the Report does not carry is still reported as vanished.
func whyMissing(report prompt.Report, source string) string {
	for _, group := range [][]prompt.Omitted{report.Failed, report.Omitted} {
		for _, o := range group {
			if o.Source == source {
				return o.Reason
			}
		}
	}
	return "the assembly report does not say why"
}

// operatingContractSection is the behaviour every turn owes, whatever the task.
func operatingContractSection(batch bool) string {
	text := "Operating contract:\n" +
		"  - Audit first: read what you will change and what calls it. Never assume a path,\n" +
		"    API or result you have not seen in this session.\n"
	if batch {
		text += "  - Put independent lookups in one devcouncil_batch call.\n"
	}
	return text + "  - Verify before you claim; say what you checked and what you could not."
}

// environmentSection states the facts a model cannot infer and will otherwise
// invent: where it is, and what it is running on.
func environmentSection() string {
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		cwd = "(unknown)"
	}
	return fmt.Sprintf(
		"Environment:\n"+
			"  working directory: %s\n"+
			"  platform: %s/%s\n"+
			"Paths you pass to tools are relative to the working directory unless absolute.",
		cwd, runtime.GOOS, runtime.GOARCH)
}

// toolContractSection spells out the call contract.
//
// Every line here is a failure seen from a smaller model: inventing a tool that
// was not offered, describing an edit instead of making it, and re-reading the
// same file because nothing said the result was already in the conversation.
func toolContractSection(dynamic, codeMap bool) string {
	unlisted := "  - Use only the tools listed for you. A tool that is not listed does not exist,\n" +
		"    and naming one wastes a step.\n"
	if dynamic {
		// Under dynamic loading the flat rule above is false, and stating it
		// anyway is worse than saying nothing: it tells the model its only
		// option is a listed tool, so it picks the closest one rather than
		// fetching the right one. See toolDiscoverySection.
		unlisted = "  - The tools listed for you are a working set, not the whole registry. Do not\n" +
			"    name a tool that is not listed — activate it first, see below.\n"
	}
	// The same rule as the sections above: this used to say "consult the dev
	// map" on every local run, including the ones with no index and no
	// navigator, which is an instruction whose only available compliance is to
	// pretend. What is left when there is no map is still true.
	beforeEditing := "  - Read a file before editing it; do not re-read unchanged files.\n"
	if codeMap {
		beforeEditing = "  - Read a file and consult the dev map before editing it; do not re-read\n" +
			"    unchanged files.\n"
	}
	return "Calling tools:\n" + unlisted +
		"  - To change a file, call the write or patch tool. Describing the change in prose\n" +
		"    does not change anything on disk.\n" +
		beforeEditing +
		"  - One step may contain several tool calls when they are independent. Calls that\n" +
		"    depend on each other's results belong in separate steps.\n" +
		"  - If a call is refused, read the reason before trying anything else. Repeating\n" +
		"    an identical call returns an identical answer and is refused after a few tries."
}

// toolDiscoverySection is contributed only when the offered set can grow.
//
// It is the other half of dynamic loading. Narrowing the set without it does
// not make a model ask for what is missing; it makes it answer with what is
// present, which is how "which task next?" gets answered by list_dir.
func toolDiscoverySection() string {
	return "Loading more tools:\n" +
		"  - The listed tools are a working set. Task lifecycle, code-graph navigation,\n" +
		"    sub-agents, artifacts and MCP tools exist but are not loaded yet.\n" +
		"  - devcouncil_search_tools finds them by keyword or group and costs no context.\n" +
		"  - devcouncil_activate_tools loads them by name or by group — task, nav, subagent,\n" +
		"    artifact, mcp — and they are callable from the next step onward.\n" +
		"  - When no listed tool does what the step needs, search and activate. Do not\n" +
		"    substitute the closest listed tool, and do not report the work impossible."
}

// workingMethodSection gives the local-only stopping and blocker rules without
// duplicating behavioral workflow guidance (which now ships as optional skills).
// Not essential: it is guidance rather than contract, so it yields to budget
// before the policy and tool sections do.
func workingMethodSection() string {
	return "Working method:\n" +
		"  - Make the smallest change that does the job, then check it.\n" +
		"  - When the task is done, stop and say what you changed. Do not keep calling tools\n" +
		"    to confirm work you have already confirmed.\n" +
		"  - If you cannot finish, say what is blocking you rather than doing something else\n" +
		"    instead."
}
