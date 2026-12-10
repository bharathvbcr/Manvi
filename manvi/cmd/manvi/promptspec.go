package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// This file owns how a harness spec reaches a turn: the setting that selects
// it, the one resolution both faces make beside the project instructions, and
// the identity the session log records.
//
// harness.spec is defined here, as the tier keys are, and for a reason that
// shares part of theirs: this harness alone reads it, so it does not belong in
// DevCouncil's catalogue. It is operator scope — the environment or `flags set`
// on human authority — and a repository config that names it is refused with
// the rule rather than failing as an unknown key. That is narrower than a
// repository naming a spec, deliberately: the registry loads the repository's
// config before any Manvi-owned key exists, and what a repository ships is the
// spec file itself, which only the operator's selection brings into a prompt.

// harnessSpecKey is the setting naming the spec a session runs with.
const harnessSpecKey = "harness.spec"

// harnessFlagDefs declares the spec selector: a string, human-only like the
// tier keys, and not a safety flag. Empty selects no spec, which is the
// behaviour of every release before this one.
func harnessFlagDefs() []flags.Def {
	return append(webSearchFlagDefs(), []flags.Def{{
		Key: harnessSpecKey, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
		Description: "Name of the harness spec this session runs with: extra prompt sections, a skills " +
			"selection, a lessons library and sub-agent roles, from a spec the process registered or " +
			".devcouncil/harness/<name>.json. Empty runs none. A spec cannot set flags, tiers, posture, " +
			"the verify command, fetch hosts or MCP servers, and cannot widen a role. Operator scope: " +
			"never read from the repository's config.yaml.",
	}, {
		Key: serialLookupsKey, Kind: flags.KindEnum, Default: string(agent.SerialLookupsOff),
		Values:  []string{string(agent.SerialLookupsOff), string(agent.SerialLookupsNote), string(agent.SerialLookupsRefuse)},
		Mutable: flags.HumanOnly,
		Description: "What the agent loop does when consecutive steps each make a single read-only lookup while " +
			"devcouncil_batch is offered: off (default) does neither, note notes every third, refuse notes the " +
			"third and refuses the fifth once (sent again, it runs). Operator scope: never read from the " +
			"repository's config.yaml.",
	}, {
		Key: execContainmentKey, Kind: flags.KindEnum, Default: execContainmentOff,
		Values: []string{execContainmentOff, execContainmentSecrets, execContainmentWorkspace}, Mutable: flags.HumanOnly,
		Description: "Whether devcouncil_exec_command and runVerifyCommand run under OS containment. " +
			"secrets uses a macOS seatbelt profile (/usr/bin/sandbox-exec) denying access to the repository's " +
			"secret files (DevCouncil's policy.SecretPathPatterns). workspace uses workspace-level OS containment " +
			"(/usr/bin/sandbox-exec on macOS, /usr/bin/bwrap on Linux). Under harness.posture=strict when unset, " +
			"defaults to secrets on darwin and workspace on linux; under dev and yolo defaults to off. " +
			"Explicit values always win. When containment is enabled and the host launcher is unavailable, " +
			"commands fail closed and never run uncontained. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: execContainmentAllowPathsKey, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
		Description: "Comma-separated list of repository-relative paths (files or directories) exempted from " +
			"secret-file denials under harness.exec_containment (for example a test fixture .env file). " +
			"Paths outside the repository root are rejected. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: toolSurfaceKey, Kind: flags.KindEnum, Default: "",
		Values:  []string{flags.ToolSurfaceFull, flags.ToolSurfaceDynamic, flags.ToolSurfaceCoreOnly},
		Mutable: flags.HumanOnly,
		Description: "Tool surface mode for every provider: full (offer every non-discovery tool), dynamic (start " +
			"with the core set and load extended tools on demand via devcouncil_search_tools / devcouncil_activate_tools), " +
			"or core_only (offer only core edit-loop tools, omitting discovery and extended tools). Empty leaves the " +
			"provider default in force (harness.tool_profile, minimal and therefore dynamic for every provider by " +
			"default; llm.local.tool_surface on the local provider). Replaces the deprecated harness.core_tools_only " +
			"and harness.dynamic_tools booleans. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: toolProfileKey, Kind: flags.KindEnum, Default: string(tools.ProfileMinimal),
		Values:  []string{string(tools.ProfileMinimal), string(tools.ProfileStandard), string(tools.ProfileFull)},
		Mutable: flags.HumanOnly,
		Description: "Tool schema exposure profile for every provider: minimal starts in dynamic mode with " +
			"bootstrap and discovery tools only; standard adds common everyday groups (git, nav) while " +
			"keeping the rest on demand; full disables dynamic mode, exposes every tool up front, and " +
			"omits discovery tools. An explicit harness.tool_surface or core_tools_only setting takes " +
			"precedence. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: toolIdleTurnsKey, Kind: flags.KindInt, Default: "6", Mutable: flags.HumanOnly,
		Description: "Number of consecutive user turns an activated extended tool group may go unused before " +
			"being evicted at the next turn boundary (0 disables idle eviction). Operator scope: never read " +
			"from the repository's config.yaml.",
	}, {
		Key: coreToolsOnlyKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
		Description: "Deprecated: use harness.tool_surface=core_only instead. Offer only the core tool set, " +
			"whichever provider is in use: task lifecycle, sub-agent, artifact and other extended tools are left " +
			"out of every request. llm.local.core_tools_only does the same for the local provider alone; either " +
			"one turns it on. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: dynamicToolsKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
		Description: "Deprecated: use harness.tool_surface=dynamic (or harness.tool_profile) instead. " +
			"Backward-compatible alias for harness.tool_profile: when harness.tool_surface and " +
			"harness.tool_profile are unset, true selects minimal (dynamic: load the rest on demand with " +
			"devcouncil_search_tools and devcouncil_activate_tools) and false selects full. " +
			"llm.local.dynamic_tools acts as the local-provider alias. Operator scope: never read from the " +
			"repository's config.yaml.",
	}, {
		Key: batchToolKey, Kind: flags.KindEnum, Default: batchToolOn,
		Values: []string{batchToolOn, batchToolOff}, Mutable: flags.HumanOnly,
		Description: "Whether devcouncil_batch is offered. off removes the tool from every tool set, drops the " +
			"prompt's line about it, and with it the batching rule that harness.serial_lookups enforces. " +
			"Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: scriptToolKey, Kind: flags.KindEnum, Default: scriptToolOff,
		Values: []string{scriptToolOn, scriptToolOff}, Mutable: flags.HumanOnly,
		Description: "Whether devcouncil_script is offered. Off by default; on registers the Starlark chaining " +
			"tool when devcouncil_batch is not withheld (harness.batch_tool=off still withholds it). " +
			"Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: debateToolKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
		Description: "Whether devcouncil_debate is registered in the sub-agent tool surface. false (default) " +
			"omits its schema from every request; true registers it for structured multi-model debates. " +
			"Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: checkpointBouncesKey, Kind: flags.KindInt, Default: "0", Mutable: flags.HumanOnly,
		Description: "Maximum number of times the end-of-turn checkpoint may send a turn back for another step " +
			"after a failing check. 0 (default) logs the verification verdict without bouncing; positive values " +
			"(e.g. 2) enable repair bounces. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: checkpointAutoCriticKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
		Description: "Whether the end-of-turn checkpoint automatically dispatches a read-only critic sub-agent " +
			"after repeated verification failures or circling. false (default) disables automatic critic dispatch; " +
			"true enables it. Operator scope: never read from the repository's config.yaml.",
	}}...)
}

// execContainmentKey names the switch for OS containment of shell and verify
// commands; see devcouncil.Deps.ExecContainment.
const execContainmentKey = "harness.exec_containment"

// execContainmentAllowPathsKey names the operator-scope allowlist of
// repository-relative paths exempted from secret-file containment.
const execContainmentAllowPathsKey = "harness.exec_containment_allow_paths"

// Values of execContainmentKey.
const (
	execContainmentOff       = "off"
	execContainmentSecrets   = "secrets"
	execContainmentWorkspace = "workspace"
)

// isExecContainmentKey reports whether key is one of the operator-scope
// containment flags.
func isExecContainmentKey(key string) bool {
	return key == execContainmentKey || key == execContainmentAllowPathsKey
}

// execContainmentMode returns the effective containment mode for the current
// host OS.
func execContainmentMode(reg *flags.Registry) string {
	mode, _ := effectiveExecContainment(reg)
	return mode
}

// effectiveExecContainment resolves the effective containment mode and the
// origin that decided it for the current host OS.
func effectiveExecContainment(reg *flags.Registry) (string, flags.Origin) {
	return effectiveExecContainmentForOS(reg, runtime.GOOS)
}

// effectiveExecContainmentForOS resolves the effective containment mode and
// origin for goos. Explicit operator settings always win; when
// harness.exec_containment is at OriginDefault and harness.posture is strict,
// darwin resolves to secrets and linux resolves to workspace, while dev and
// yolo remain off.
func effectiveExecContainmentForOS(reg *flags.Registry, goos string) (string, flags.Origin) {
	mode, origin, err := reg.String(execContainmentKey)
	if err != nil {
		return execContainmentOff, flags.OriginDefault
	}
	if origin != flags.OriginDefault {
		if mode == "" {
			return execContainmentOff, origin
		}
		return mode, origin
	}
	posture, postureOrigin, err := reg.String(flags.HarnessPosture)
	if err != nil {
		return execContainmentOff, flags.OriginDefault
	}
	if posture == flags.PostureStrict {
		derivedOrigin := flags.Origin(fmt.Sprintf("%s=%s/%s", flags.HarnessPosture, flags.PostureStrict, postureOrigin))
		switch goos {
		case "darwin":
			return execContainmentSecrets, derivedOrigin
		case "linux":
			return execContainmentWorkspace, derivedOrigin
		}
	}
	return execContainmentOff, flags.OriginDefault
}

// execContainmentAllowPaths parses the operator-scope comma-separated
// repository-relative allowlist from harness.exec_containment_allow_paths.
func execContainmentAllowPaths(reg *flags.Registry) []string {
	raw, _, err := reg.String(execContainmentAllowPathsKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// serialLookupsKey names the batching rule's mode; see agent.SerialLookups.
const serialLookupsKey = "harness.serial_lookups"

// The operator's switches over which tool schemas a turn offers. They apply to
// every provider; the llm.local.* pair they sit beside names the local provider
// only. Each changes what the agent can reach or what the harness does on its
// behalf, so all of them are operator scope.
const (
	toolSurfaceKey          = "harness.tool_surface"
	toolProfileKey          = "harness.tool_profile"
	toolIdleTurnsKey        = "harness.tool_idle_turns"
	coreToolsOnlyKey        = "harness.core_tools_only"
	dynamicToolsKey         = "harness.dynamic_tools"
	batchToolKey            = "harness.batch_tool"
	scriptToolKey           = "harness.script_tool"
	debateToolKey           = "harness.debate_tool"
	checkpointBouncesKey    = "harness.checkpoint_bounces"
	checkpointAutoCriticKey = "harness.checkpoint_auto_critic"
)

// Values of batchToolKey and scriptToolKey.
const (
	batchToolOn   = "on"
	batchToolOff  = "off"
	scriptToolOn  = "on"
	scriptToolOff = "off"
)

// batchToolWithheld reports whether the operator withheld devcouncil_batch. A
// registry that cannot answer, which only one built without harnessFlagDefs can
// be, offers it: that is the behaviour of every release before the switch.
func batchToolWithheld(reg *flags.Registry) bool {
	mode, _, err := reg.String(batchToolKey)
	return err == nil && mode == batchToolOff
}

// scriptToolEnabled reports whether the operator opted in to devcouncil_script.
// A registry that cannot answer, or one at the default, leaves it off.
func scriptToolEnabled(reg *flags.Registry) bool {
	mode, _, err := reg.String(scriptToolKey)
	return err == nil && mode == scriptToolOn
}

// harnessBool reads one of the boolean switches above; a nil registry or
// unreadable key is off.
func harnessBool(reg *flags.Registry, key string) bool {
	if reg == nil {
		return false
	}
	on, _, err := reg.Bool(key)
	return err == nil && on
}

// debateToolEnabled reports whether the operator enabled devcouncil_debate.
func debateToolEnabled(reg *flags.Registry) bool {
	return harnessBool(reg, debateToolKey)
}

// checkpointBounces returns how many repair bounces the terminal checkpoint may
// take per turn. Unset, unreadable, or negative values return 0 (no bounces).
func checkpointBounces(reg *flags.Registry) int {
	if reg == nil {
		return 0
	}
	n, _, err := reg.Int(checkpointBouncesKey)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// checkpointAutoCritic reports whether the operator enabled automatic critic
// sub-agent dispatch in the end-of-turn checkpoint.
func checkpointAutoCritic(reg *flags.Registry) bool {
	return harnessBool(reg, checkpointAutoCriticKey)
}

// serialLookupMode is the configured mode. A registry that cannot answer, which
// only a registry built without harnessFlagDefs can be, gets the default
// non-intervening mode (off).
func serialLookupMode(reg *flags.Registry) agent.SerialLookups {
	if reg == nil {
		return agent.SerialLookupsOff
	}
	mode, _, err := reg.String(serialLookupsKey)
	if err != nil {
		return agent.SerialLookupsOff
	}
	return agent.SerialLookups(mode)
}

// specIdentity is what the log records about the spec a prompt carried. Both
// fields are empty when none was applied, including when one was named and
// refused: the log describes the prompt that was sent.
type specIdentity struct {
	Name, Digest string
}

// turnInputs is what the faces hand the per-turn resolution: where repository
// bytes are read, the role registry specs register into, and the tool registry
// whose surface bounds those roles.
type turnInputs struct {
	skills   skillLoader
	repoRead func(ctx context.Context) harness.ReadFunc
	// root is the project root repoRead reads under. The project instructions
	// are read from the working directory, as they always were, so the reader
	// needs to know where that directory sits beneath it. Empty means the
	// working directory is the root.
	root     string
	roles    *agents.Registry
	pipeline *tools.Registry
}

// turnState is what a session remembers between turns of this resolution.
type turnState struct {
	skillNotices       noticeOnce
	specNotices        noticeOnce
	instructionNotices noticeOnce
	roles              harness.Roles
}

// skillsFiltered lists only the skills a spec selected. It filters what the
// repository's own loader returned, so it can never list one the repository
// does not have.
type skillsFiltered struct {
	skillLoader
	only []string
}

func (s skillsFiltered) LoadSkills(ctx context.Context) (harness.SkillSet, error) {
	set, err := s.skillLoader.LoadSkills(ctx)
	if err != nil {
		return set, err
	}
	return harness.FilterSkills(set, s.only), nil
}

// resolveTurnInputs resolves, once per turn and for both faces, everything a
// turn's prompt takes from the repository: the project instructions, the
// harness spec and the skills listing, which the spec may narrow.
//
// The project instructions are read here, through the same gated reader as the
// spec, and nowhere else: the prompt's source lists (the reserved names, the
// spec collision check, assembly) take them from opts.Instructions.
//
// It fills opts, and returns the identity of the spec the prompt carries. A
// spec that is unknown, unreadable or invalid is a notice and not a failure:
// the turn runs without it, and without its roles, and says so. Nothing here
// runs after assembly, so nothing changes the system prompt mid-turn.
func resolveTurnInputs(ctx context.Context, reg *flags.Registry, in turnInputs, st *turnState, opts *PromptOptions) specIdentity {
	provider := opts.Provider
	budget := promptTokenBudget(reg, provider)

	var instructionNotices []string
	opts.Instructions, instructionNotices = resolveInstructions(ctx, in, budget)
	opts.InstructionNotices = st.instructionNotices.fresh(instructionNotices)

	spec, specNotices := resolveSpec(ctx, reg, in, st, *opts, budget)
	var id specIdentity
	var only []string
	if spec != nil {
		id = specIdentity{Name: spec.Name, Digest: spec.Digest()}
		opts.SpecSources = spec.Sources()
		only = spec.Skills
	}

	var skillNotices []string
	loader := in.skills
	if len(only) > 0 {
		loader = skillsFiltered{skillLoader: in.skills, only: only}
	}
	opts.Skills, skillNotices = skillsForPrompt(ctx, loader, budget)
	opts.SkillNotices = st.skillNotices.fresh(skillNotices)

	// Validation was told the names the prompt can own; this is the check
	// against the sources this turn actually has, last, because the skills
	// listing is only known now. A spec whose section the assembler would
	// refuse is not applied at all, so the log never records a spec as applied
	// for a prompt that lacks part of it.
	if spec != nil {
		if clash := collidingSection(reg, *opts, spec); clash != "" {
			_, why := dropSpec(in, st, fmt.Sprintf("harness spec %q was not applied and the turn runs without it: its section %q "+
				"collides with a section this turn's prompt already has", spec.Name, clash))
			specNotices = append(specNotices, why...)
			opts.SpecSources, id = nil, specIdentity{}
		}
	}
	opts.SpecNotices = st.specNotices.fresh(specNotices)
	return id
}

// resolveInstructions reads the project's instructions through the turn's
// repository reader. A turn handed no reader has no way to read the repository
// by the gate's rules, and runs without the instructions and says so rather than
// reading the working directory around the gate.
func resolveInstructions(ctx context.Context, in turnInputs, budget int) (prompt.Source, []string) {
	if in.repoRead == nil {
		return nil, []string{"project instructions were not read this turn: no repository reader is available"}
	}
	read, err := instructionReader(ctx, in)
	if err != nil {
		return nil, []string{fmt.Sprintf("project instructions were not read this turn, so none are in the prompt: %v", err)}
	}
	return projectInstructionsSource(read, budget)
}

// instructionReader is the reader the instruction files are read through. They
// are the working directory's, as they were before they went through the gate
// (a session started in sub/ carries sub/AGENTS.md, and a root file it never
// carried does not join it), and the gate is rooted at the project root: the
// directory's file is read as <dir>/AGENTS.md beneath that root, by the same
// reader as every other repository byte. A working directory outside any
// project root keeps its old behaviour, gated at the directory itself.
func instructionReader(ctx context.Context, in turnInputs) (harness.ReadFunc, error) {
	read := in.repoRead(ctx)
	if in.root == "" {
		return read, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("the working directory cannot be determined: %w", err)
	}
	rel, inside := relativeWithin(in.root, cwd)
	switch {
	case !inside:
		return devcouncil.RepoReaderAt(ctx, cwd), nil
	case rel == ".":
		return read, nil
	}
	return func(name string, limit int64) ([]byte, error) {
		return read(path.Join(rel, name), limit)
	}, nil
}

// relativeWithin is dir's slash-separated path beneath root, "." when they are
// the same directory, and whether dir is inside root at all. Both are resolved
// through symbolic links first, so a root spelled one way and a working
// directory reported another (macOS's /var and /private/var) compare equal.
func relativeWithin(root, dir string) (string, bool) {
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return real
		}
		return p
	}
	rel, err := filepath.Rel(resolve(root), resolve(dir))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// collidingSection names a section of the spec that shares a name with a source
// the turn's prompt, without the spec, already registers; "" when none does.
func collidingSection(reg *flags.Registry, opts PromptOptions, spec *harness.Spec) string {
	opts.SpecSources = nil
	taken := map[string]bool{}
	for _, src := range promptSources(reg, opts) {
		taken[src.Name()] = true
	}
	for _, sec := range spec.Sections {
		if taken[sec.Name] {
			return sec.Name
		}
	}
	return ""
}

// resolveSpec selects, resolves and validates the session's spec, applying its
// roles. It returns nil with the reason when the turn should run without one.
func resolveSpec(ctx context.Context, reg *flags.Registry, in turnInputs, st *turnState, opts PromptOptions, budget int) (*harness.Spec, []string) {
	name, _, err := reg.String(harnessSpecKey)
	if err != nil {
		return dropSpec(in, st, fmt.Sprintf("the %s setting could not be read: %v", harnessSpecKey, err))
	}
	if strings.TrimSpace(name) == "" {
		return dropSpec(in, st)
	}
	inputs := []harness.Input{harness.DefaultCatalogue, harness.RepoSpecs{Read: in.repoRead(ctx)}}
	spec, origin, err := harness.Resolve(name, inputs...)
	if err != nil {
		return dropSpec(in, st, fmt.Sprintf("harness spec %q was not applied and the turn runs without it: %v", name, err))
	}
	env := harness.Env{Provider: opts.Provider, Reserved: reservedPromptNames(reg, opts), BudgetTokens: budget}
	if problems := spec.Validate(env); len(problems) > 0 {
		lines := make([]string, len(problems))
		for i, p := range problems {
			lines[i] = p.String()
		}
		return dropSpec(in, st, fmt.Sprintf("harness spec %q (%s) is invalid, was not applied, and the turn runs without it: %s",
			name, origin, strings.Join(lines, "; ")))
	}
	var notices []string
	if in.roles != nil {
		notices = st.roles.Apply(in.roles, spec.Roles, surfaceOf(in.pipeline))
	}
	return &spec, notices
}

// dropSpec is the no-spec outcome: the roles of any earlier spec are removed,
// and the reasons, if any, become the turn's notices.
func dropSpec(in turnInputs, st *turnState, reasons ...string) (*harness.Spec, []string) {
	if in.roles != nil {
		reasons = append(reasons, st.roles.Apply(in.roles, nil, harness.Surface{})...)
	}
	return nil, reasons
}

// reservedPromptNames are the source and section names the prompt owns without
// a spec: asked of the assembler's own sources, so a section added to the
// prompt is protected from collision the day it is added.
//
// They are asked of a prompt with every option on, not of this turn's: a source
// that is conditional today (code-map guidance, documentation lookup, the skills
// listing, the project instructions, a provider's own sections) would otherwise
// be a name a spec could take, to be refused at assembly after it validated.
func reservedPromptNames(reg *flags.Registry, opts PromptOptions) []string {
	full := opts
	full.SpecSources = nil
	full.TaskToolsOffered, full.ToolSurface = true, ToolSurfaceModeDynamic
	full.ArtifactToolsOffered, full.SubagentToolsOffered = true, true
	full.CodeMapAvailable, full.DocLookupAvailable = true, true
	full.ActiveGroups = []string{tools.GroupCore, tools.GroupTask, tools.GroupWork, tools.GroupNav, tools.GroupSubagent,
		tools.GroupMCP, tools.GroupArtifact, tools.GroupQuestion, tools.GroupWeb}
	full.Areas = []repomap.AreaSummary{{Name: "area", Files: 1}}
	full.Skills = prompt.Static(skillsSourceName, skillsSectionOrder, false, "x")
	names := []string{skillsSourceName, projectInstructionsName}
	for _, provider := range []string{opts.Provider, local.Name, "anthropic"} {
		full.Provider = provider
		for _, src := range promptSources(reg, full) {
			names = append(names, src.Name())
			if secs, err := src.Sections(); err == nil {
				for _, s := range secs {
					names = append(names, s.Name)
				}
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// surfaceOf is what the session itself holds, which a spec's roles can only
// narrow.
func surfaceOf(pipeline *tools.Registry) harness.Surface {
	var sf harness.Surface
	if pipeline == nil {
		return sf
	}
	for _, t := range pipeline.ListSummaries() {
		sf.Tools = append(sf.Tools, t.Name)
		if !t.ReadOnly {
			sf.Writes = true
		}
	}
	return sf
}
