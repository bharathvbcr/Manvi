package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// WorkspacePaths carries the resolved repository root and process working
// directory so prompt sections can state accurately how relative tool paths
// resolve.
type WorkspacePaths struct {
	RepoRoot   string
	WorkingDir string
}

func currentWorkspacePaths(repoRoot string) WorkspacePaths {
	root := strings.TrimSpace(repoRoot)
	if root == "" {
		root = projectRoot()
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return WorkspacePaths{
		RepoRoot:   root,
		WorkingDir: cwd,
	}
}

// PromptOptions is what the assembled prompt has to match.
type PromptOptions struct {
	// Provider selects provider-specific scaffolding.
	Provider string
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
	// ArtifactToolsOffered reports whether the artifact tools are in the
	// offered set. Any prompt guidance mentioning persistent artifacts is
	// gated on this so a model without artifact tools is not told to write
	// them.
	ArtifactToolsOffered bool
	// SubagentToolsOffered reports whether the subagent dispatch tools are in
	// the offered set. Gated alongside GroupSubagent because core_tools_only
	// narrows the offered schemas without removing the group from ActiveGroups.
	SubagentToolsOffered bool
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
	// AvailableExtendedGroups names the registered Extended tool groups that
	// dynamic discovery can load on demand, from tools.Registry.ExtendedGroups.
	AvailableExtendedGroups []string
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
	// Workspace carries the repository root and working directory for path
	// resolution guidance.
	Workspace WorkspacePaths
	// NavTools holds the active offered GroupNav tool schemas used to generate
	// nav-guidance deterministically without drifting from registered tools.
	NavTools []llm.ToolSchema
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
	text, report, faults := assembleSections(promptSources(reg, opts), promptTokenBudget(reg, opts.Provider))
	faults = append(faults, opts.InstructionNotices...)
	faults = append(faults, opts.SkillNotices...)
	return text, report, append(faults, opts.SpecNotices...)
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

// promptSources lists the sections a turn's prompt is built from, in the order
// they are contributed. Order within the prompt is the Section.Order field, not
// this slice — see prompt.Assemble.
func promptSources(reg *flags.Registry, opts PromptOptions) []prompt.Source {
	return promptRouter(reg, opts).Sources()
}

// promptRouter builds the routed prompt for a turn.
//
// There is one definition of every section here, and the router picks the
// wording. What stood here before was two branches — one per state of
// llm.local.guidance_router — holding the same twelve sections at two lengths,
// which is the duplication this repo refuses everywhere else. It had already
// drifted: the compact branch dropped mode-guidance entirely, so turning the
// router on silently took away the pair-programming and YOLO guidance rather
// than shortening it. A single list cannot lose a section that way.
func promptRouter(reg *flags.Registry, opts PromptOptions) *prompt.Router {
	provider := opts.Provider
	posture, _, _ := reg.String(flags.HarnessPosture)

	density := prompt.DensityFull
	if guidanceRouterEnabled(reg, provider) {
		density = prompt.DensityCompact
	}
	r := prompt.NewRouter(prompt.RouterConfig{
		Density:      density,
		Provider:     provider,
		ActiveGroups: opts.ActiveGroups,
	})

	// Essential is the line between what the model must be told and what makes
	// it work better. Identity, posture, the task rules, the policy rule and
	// the tool contract are the first: a model that has lost the policy section
	// to a budget is a model that will try the write the gate refused. The
	// working method, the review and hardening guidance, and whatever the
	// project's own instructions file says are the second — worth sending, not
	// worth sending in place of a rule.
	// Identity and the policy rule are the same at either density: both are
	// already as short as they can be said, and shortening a rule is how a rule
	// stops being followed.
	r.Vary("identity", 10, true, func(prompt.RouterConfig) string {
		return "You are a builder agent inside MANVI (DevCouncil harness).\n\n" +
			"Work through the native devcouncil_* tools. They are the only way to read or write\n" +
			"files here, and every write passes a policy gate before it lands."
	})

	r.Vary("posture", 20, true, func(cfg prompt.RouterConfig) string {
		text := fmt.Sprintf("Posture: %s.", posture)
		effect := flags.DescribePosture(posture)
		if !effect.Relaxed {
			return text
		}
		text += "\n" + effect.Notice
		if cfg.Density == prompt.DensityFull {
			text += "\n" +
				"A relaxed posture is not permission to widen what you were asked to do: it\n" +
				"means the operator, not the gate, is the only thing left checking."
		}
		return text
	})

	// The operating contract: what every turn does regardless of the task,
	// short enough to be essential. Each line is a behaviour the harness also
	// enforces or measures somewhere — the overwrite guard refuses an unread
	// file, the loop notes serial lookups — so the prompt states a rule the
	// model will meet, not a wish. The batch line follows the tool, like every
	// other line that names one.
	r.Vary("operating-contract", 12, true, func(prompt.RouterConfig) string {
		return operatingContractSection(opts.BatchOffered)
	})

	r.Vary("codebase-review", 22, false, func(prompt.RouterConfig) string {
		return "Systematic Review & Core Reuse: Review existing code; Strictly avoid duplication and extend seams."
	})

	// This was one section telling the model to do two things it could not
	// necessarily do: check current documentation, and navigate by the dev map.
	// Neither capability is guaranteed — there is no first-party fetch in this
	// harness at all, and the code-graph tools are Extended, so on a dynamic
	// surface they are not offered until something activates them, and even
	// then they need an index and a binary. The section shipped unconditionally
	// in both densities, so the ordinary local run was instructed to use tools
	// it did not hold and to consult sources it could not reach.
	//
	// PromptOptions already states the rule this breaks — "naming a tool that is
	// not offered spends tokens teaching the model to reach for something that
	// does not exist" — and already applies it to the task tools. Split in two
	// and gated the same way, so each half appears exactly when the thing it
	// names is real.
	if opts.DocLookupAvailable {
		r.Vary("grounding-docs", 23, false, func(cfg prompt.RouterConfig) string {
			if cfg.Density == prompt.DensityCompact {
				return "Grounding:\n" +
					"Check current documentation rather than relying on memory."
			}
			return "Grounding:\n" +
				"When working with a language, library, or framework, check its current documentation\n" +
				"rather than relying on memory or intuition. Recall of an API is a guess about the\n" +
				"version in front of you; the documentation is the version in front of you."
		})
	}

	if opts.CodeMapAvailable {
		r.Vary("devmap-grounding", 24, false, func(cfg prompt.RouterConfig) string {
			if cfg.Density == prompt.DensityCompact {
				return "Dev map:\n" +
					"Use the repository dev map for structured symbol navigation rather than guessing\n" +
					"at paths."
			}
			return "Dev map:\n" +
				"This repository has a code index. Use the dev map and code intelligence for structured\n" +
				"navigation and exact symbol relationships rather than guessing at paths or grepping for\n" +
				"names you expect to exist."
		})
	}

	// The shape of the repository, supplied rather than requested.
	//
	// The section above used to tell the model to go and find the structure;
	// this hands it over. It costs a few dozen tokens and removes the round
	// trips a model otherwise spends discovering that a repository has a policy
	// layer and where it lives.
	if len(opts.Areas) > 0 {
		r.Vary("repo-orientation", 21, false, func(cfg prompt.RouterConfig) string {
			return repoOrientationSection(opts.Areas, cfg.Density)
		})
	}

	// Kept in both densities. Which of these two the model is reading is the
	// difference between it asking before acting and it acting alone, and a
	// shorter prompt is not worth getting that backwards.
	r.Vary("mode-guidance", 25, false, func(prompt.RouterConfig) string {
		if posture == flags.PostureYolo {
			if opts.ArtifactToolsOffered {
				return "YOLO Autonomous Mode: Execute decisively, record artifacts if needed, and pick defaults when ambiguous."
			}
			return "YOLO Autonomous Mode: Execute decisively and pick defaults when ambiguous."
		}
		return "Pair Programming & Guidance: State rationale, tradeoffs, and verification evidence; plan underspecified work."
	})

	r.Vary("tasks", 30, true, func(cfg prompt.RouterConfig) string {
		if !opts.TaskToolsOffered {
			// The task tools are not in this model's set, so there is nothing
			// to check out and nothing to look for.
			return "There is no task to check out here. Read, edit and run commands directly;\n" +
				"the gate judges each write on its own."
		}
		if cfg.Density == prompt.DensityCompact {
			return "Tasks: devcouncil_next_task lists planned work. Check a task out only if it is\n" +
				"listed there — task ids cannot be invented. If the work is not a planned task,\n" +
				"read, edit and run commands directly."
		}
		return "Tasks: devcouncil_next_task lists planned work. Check a task out only if it is\n" +
			"listed there — task ids cannot be invented, and inventing one is refused. If the\n" +
			"work you were asked to do is not a planned task, do not look for one and do not\n" +
			"check one out: read, edit and run commands directly. The gate judges each write\n" +
			"on its own in that case."
	})

	r.Vary("policy", 40, true, func(prompt.RouterConfig) string {
		return "A blocked write is not a reason to try another path to the same file — in\n" +
			"particular, do not write through the shell what the write tool refused. Say what\n" +
			"was blocked and why, and let the operator decide."
	})

	r.Vary("problem-deconstruction", 42, false, func(prompt.RouterConfig) string {
		return "Problem Deconstruction & Hypotheses: State hypotheses and characterize baseline behavior with tests first."
	})

	r.Vary("hardening-stress-testing", 43, false, func(prompt.RouterConfig) string {
		return "Hardening & Adversarial Stress-Testing: Validate boundaries, fail closed, bound timeouts, propagate cancellation, and probe edge cases."
	})

	r.Vary("inquiry-impact", 44, false, func(prompt.RouterConfig) string {
		return "Inquiry & Decision Impact: Clarify intent and trade-offs before complex changes."
	})

	// Local-only, in both densities. These three answer questions a local model
	// asks and a frontier one does not — what the environment is, what the tool
	// contract requires literally, how to proceed when unsure — and they are
	// the sections whose absence shows up as malformed calls rather than as
	// worse judgement.
	onLocal := prompt.WhenProvider(local.Name)
	r.Vary("environment", 15, true, func(prompt.RouterConfig) string { return environmentSection(opts.Workspace) }, onLocal)
	if anchor := workspacePathsAnchorSection(opts.Workspace); anchor != "" {
		r.Vary("workspace-paths", 16, true, func(prompt.RouterConfig) string { return anchor })
	}
	r.Vary("tool-contract", 45, true, func(prompt.RouterConfig) string {
		return toolContractSection(opts.DynamicTools, opts.CodeMapAvailable)
	}, onLocal)
	if opts.DynamicTools {
		// Essential, and not only for local. The offered set is smaller than
		// the registry whenever this is on, and a model that does not know the
		// rest can be fetched reaches for the nearest listed tool instead of
		// the right one.
		r.Vary("tool-discovery", 46, true, func(prompt.RouterConfig) string {
			return toolDiscoverySection(opts.AvailableExtendedGroups)
		})
	}
	r.Vary("working-method", 50, false,
		func(prompt.RouterConfig) string { return workingMethodSection() }, onLocal)

	// Guidance that follows capability. These sections cost nothing on a turn
	// where their tools are not loaded, and appear on the turn the model
	// activates the group — which is exactly when it needs them and has not
	// been told anything about how the tools behave.
	//
	// The existence hint lives in tool-discovery, not here, and that split is
	// load-bearing: gating the hint on the same condition would mean a model
	// could only learn a group exists after activating it, which it would
	// never do.
	// Gated on the capability as well as on the group. "Active group" and
	// "offered tool" are different questions and core_tools_only is where they
	// diverge: it narrows the schemas the model receives and leaves the group
	// list alone, so this section named devcouncil_graph_query to a model that
	// had not been given it.
	navGuidance := func(prompt.RouterConfig) string {
		return navGuidanceSection(opts.NavTools)
	}
	if opts.CodeMapAvailable {
		r.Vary("nav-guidance", 26, false, navGuidance, prompt.WhenGroupActive(tools.GroupNav))
	}

	if opts.SubagentToolsOffered {
		r.Vary("subagent-guidance", 27, false, func(prompt.RouterConfig) string {
			return "Delegating to sub-agents:\n" +
				"  - Give each child one scoped instruction and the context to act on it; a child\n" +
				"    does not see this conversation.\n" +
				"  - A child cannot dispatch children, so do not plan a tree.\n" +
				"  - Read what each child returned before acting on it. An empty summary is a\n" +
				"    failure, not a silent success."
		}, prompt.WhenGroupActive(tools.GroupSubagent))
	}

	// The project's own instructions are the one section with no bound on their
	// size: AGENTS.md is whatever the repo wrote. It is not Essential for that
	// reason — a file that grew past the budget must lose to the rules, not
	// push them out.
	if opts.Instructions != nil {
		r.Add(opts.Instructions)
	}
	if opts.Skills != nil {
		r.Add(opts.Skills)
	}
	// Last, so a spec's section is the final thing registered as well as the
	// final thing ordered. The assembler refuses a name already registered, so
	// a spec section that reuses a fixed name loses to it.
	for _, src := range opts.SpecSources {
		r.Add(src)
	}
	return r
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
func environmentSection(wp WorkspacePaths) string {
	repoRoot := strings.TrimSpace(wp.RepoRoot)
	if repoRoot == "" {
		repoRoot = projectRoot()
	}
	cwd := strings.TrimSpace(wp.WorkingDir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			cwd = wd
		} else {
			cwd = "(unknown)"
		}
	}
	return fmt.Sprintf(
		"Environment:\n"+
			"  repository root: %s\n"+
			"  working directory: %s\n"+
			"  platform: %s/%s\n"+
			"Relative paths passed to file and code-graph tools resolve against the repository root unless absolute.",
		repoRoot, cwd, runtime.GOOS, runtime.GOARCH)
}

// workspacePathsAnchorSection returns a compact path-anchor line for all
// providers when the process working directory differs from the repository root.
func workspacePathsAnchorSection(wp WorkspacePaths) string {
	repoRoot := strings.TrimSpace(wp.RepoRoot)
	cwd := strings.TrimSpace(wp.WorkingDir)
	if repoRoot == "" || cwd == "" || sameWorkspacePath(repoRoot, cwd) {
		return ""
	}
	if rel, inside := relativeWithin(repoRoot, cwd); inside && rel != "." {
		return fmt.Sprintf(
			"Workspace paths: repository root is %s (launched in subdirectory %s). "+
				"Relative paths passed to file and code-graph tools resolve against the repository root unless absolute.",
			filepath.Clean(repoRoot), rel)
	}
	return fmt.Sprintf(
		"Workspace paths: repository root is %s (launched from %s). "+
			"Relative paths passed to file and code-graph tools resolve against the repository root unless absolute.",
		filepath.Clean(repoRoot), filepath.Clean(cwd))
}

func sameWorkspacePath(a, b string) bool {
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(real)
		}
		return filepath.Clean(p)
	}
	return resolve(a) == resolve(b)
}

// navGuidanceSection builds deterministic navigation guidance directly from the
// active GroupNav tool schemas so prompt guidance cannot drift from registered
// code-graph tools and remains byte-identical for prefix caching.
func navGuidanceSection(navTools []llm.ToolSchema) string {
	var b strings.Builder
	b.WriteString("Dev map navigation:\n")
	if len(navTools) == 0 {
		b.WriteString("  - Use the active devmap navigation tools before grep for symbol and dependency queries.\n")
	} else {
		sorted := make([]llm.ToolSchema, 0, len(navTools))
		seen := make(map[string]bool, len(navTools))
		for _, t := range navTools {
			name := strings.TrimSpace(t.Name)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			sorted = append(sorted, t)
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
		for _, t := range sorted {
			kinds := extractSchemaKindEnum(t.InputSchema)
			summary := conciseToolSummary(t.Description)
			b.WriteString("  - ")
			b.WriteString(t.Name)
			if len(kinds) > 0 {
				b.WriteString(" (kinds: ")
				b.WriteString(strings.Join(kinds, ", "))
				b.WriteString(")")
			}
			if summary != "" {
				b.WriteString(": ")
				b.WriteString(summary)
			}
			b.WriteByte('\n')
		}
	}
	b.WriteString("  - The graph is built from an index that can be stale. When it disagrees with\n" +
		"    the file you just read, the file wins.")
	return b.String()
}

func extractSchemaKindEnum(raw json.RawMessage) []string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var doc struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Properties.Kind.Enum) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(doc.Properties.Kind.Enum))
	out := make([]string, 0, len(doc.Properties.Kind.Enum))
	for _, k := range doc.Properties.Kind.Enum {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

func conciseToolSummary(desc string) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(desc)), " ")
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, ". "); idx >= 0 {
		return s[:idx+1]
	}
	return s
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
func toolDiscoverySection(extendedGroups []string) string {
	seen := make(map[string]bool, len(extendedGroups))
	groups := make([]string, 0, len(extendedGroups))
	for _, g := range extendedGroups {
		g = strings.TrimSpace(g)
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		groups = append(groups, g)
	}
	sort.Strings(groups)

	groupList := "git, task, nav, subagent, artifact, mcp"
	if len(groups) > 0 {
		groupList = strings.Join(groups, ", ")
	}
	return "Loading more tools:\n" +
		"  - The listed tools are a working set. Additional extended tool groups exist\n" +
		"    (" + groupList + ") but are not loaded yet.\n" +
		"  - devcouncil_search_tools finds them by keyword or group and costs no context\n" +
		"    (pass activate=true with a non-empty query to activate up to the top max_activate\n" +
		"    ranked inactive matches and report any overflow in one call).\n" +
		"  - devcouncil_activate_tools loads them by name, MCP tool alias, or group — " + groupList + " —\n" +
		"    and they are callable from the next step onward.\n" +
		"  - When no listed tool does what the step needs, search and activate. Do not\n" +
		"    substitute the closest listed tool, and do not report the work impossible."
}

// workingMethodSection gives the shape of a turn and, importantly, its end.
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
