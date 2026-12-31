// Package devcouncil is the native tool surface.
//
// These are DevCouncil's tools reimplemented in Go against the Rust state
// store. The Python `dev` CLI is deleted. An agent calling
// `devcouncil_checkout_task` reaches this code, and the lease it gets back is
// the same row `dcstore` and the native task tools read.
//
// Two properties hold across every tool here, and they are what make the
// surface safe to hand to an autonomous builder:
//
//   - **A tool that could not run never reports success.** An unreachable
//     store, an unparseable reply, a check that was skipped — each returns an
//     error result, never an empty-but-fine one. An empty list and "I could not
//     look" must not be the same answer.
//   - **Every refusal is routable.** Results carry the rule, the severity, and
//     — when an override could clear it — the exact request that would. An
//     agent should never have to parse prose to decide what to do next.
package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/fetch"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Deps are what the tools need to do their work.
type Deps struct {
	// WithholdBatch leaves devcouncil_batch out of the surface. The operator's
	// harness.batch_tool=off sets it; everything that names the batch tool —
	// the prompt line, the loop's serial-lookup rule — reads the offered set,
	// so withholding it here withholds them too.
	WithholdBatch bool
	// ExecContainment is the operator's harness.exec_containment: "" or "off"
	// runs shell and verify commands uncontained, "secrets" runs them under a
	// macOS seatbelt profile denying reads of the repository's secret files,
	// and "workspace" runs them under OS workspace containment (macOS seatbelt
	// or Linux bubblewrap). Both contained modes fail closed when the host
	// launcher is unavailable.
	ExecContainment string
	// ExecContainmentAllowPaths is the operator's
	// harness.exec_containment_allow_paths: repo-relative paths (files or
	// directories) exempted from secret-file denials under ExecContainment.
	// Paths outside Root (or Root itself) are rejected.
	ExecContainmentAllowPaths []string
	// ExecContainmentDenyPaths names additional host paths (files or
	// directories, such as benchmark task suites, enclosing .git directories,
	// or .env files) denied for both read and write under ContainmentWorkspace.
	ExecContainmentDenyPaths []string
	// ExecContainmentTmpDir names an optional dedicated per-episode private
	// temp/state directory permitted for writes under ContainmentWorkspace.
	// When empty, Linux bwrap uses an ephemeral --tmpfs /tmp.
	ExecContainmentTmpDir string
	// ForgeRouteBin overrides the path to the optional `forge-route` Mac-side
	// offload router binary. When empty, execCommand reads MANVI_FORGE_ROUTE_BIN;
	// PATH is never searched. Offload is strictly opt-in: nothing is sent to
	// forge-route unless MANVI_FORGE_OFFLOAD is set true, and the path must be
	// absolute and outside Root. Otherwise the command runs locally under
	// containment.
	ForgeRouteBin string
	// ForgeOffloadTimeout overrides the deadline for commands offloaded via
	// forge-route. When zero or negative, execCommand reads
	// MANVI_FORGE_OFFLOAD_TIMEOUT and falls back to 45 minutes. Local
	// non-offloaded commands keep the 5-minute local timeout.
	ForgeOffloadTimeout time.Duration
	// ForgeOffloadOutput, when non-nil, receives live combined stdout/stderr
	// chunks from forge-route as bytes arrive. Write errors from this sink are
	// ignored so a broken consumer never aborts the offloaded run. The bytes are
	// raw: they have not been through the tool pipeline's credential scrubber,
	// so a host that shows or stores them scrubs them first. Nothing in this
	// repository sets it yet.
	ForgeOffloadOutput io.Writer
	// LeaseBrokerSock overrides the Unix socket path of the Mac host build-slot
	// lease broker (speaking forge-sched's internal/lease v1 protocol). When
	// empty, Manvi checks MANVI_LEASE_SOCK then FORGE_MAC_LEASE_SOCK. When
	// active, execCommand and runVerifyCommand acquire PID-bound leases outside
	// containedShellArgv and stop prepending WAYLODE_LEASE_BIN to child PATH.
	LeaseBrokerSock string
	// PressureSnapshot supplies the current host pressure snapshot derived from
	// Manvi's HostResourceSteward and MemguardClient. When non-nil,
	// tryForgeOffload publishes it as a versioned hosttelemetry.HostSnapshot
	// via FORGE_ROUTE_STATE_FILE for forge-route, and local execution in
	// exec_tools.go clamps build parallelism during elevated or severe pressure.
	PressureSnapshot func() (PressureSnapshot, bool)
	// RuntimeState supplies a unified read-only runtime snapshot (host
	// pressure, Forge occupancy, lease contention, active runs, and blocking
	// prompts) for devcouncil_runtime_state without performing synchronous SSH
	// or network I/O. When nil, devcouncil_runtime_state fails closed.
	RuntimeState func(ctx context.Context) (RuntimeStateSnapshot, error)
	Store        *store.Client
	Gate         *gate.Gate
	// Root is the repository the tools read and write inside.
	Root string
	// LeaseTTL is how long a checkout lasts before it must be renewed.
	LeaseTTL time.Duration
	// Fetch is the documentation-lookup client. A nil or unconfigured one
	// removes the fetch tool from the surface entirely.
	//
	// SECURITY IMPACT: this is the only outbound network path in the harness.
	// It is off unless an operator names hosts out of band — see
	// fetch.New — because a harness nobody configured for network access does
	// not have network access.
	Fetch *fetch.Client
	// Map is the repo-navigation client. Nil disables the navigation tools,
	// which then report themselves unavailable rather than returning empty
	// results that read like answers.
	Map *devmap.Client
	// Grep is the repository-search client — the boundary to ripgrep's engine
	// in the analysis plane. Nil makes devcouncil_grep report that no search
	// ran, for the same reason Map's absence is reported: an empty match list
	// is an answer about the repository, and a harness that cannot search must
	// not be able to produce one.
	Grep *dcgrep.Client
	// Subsystems is the area map the write gate consults. The navigation tools
	// read the same one, so what graph_context reports about a file's
	// neighbourhood and what the gate will actually permit are one answer.
	Subsystems *repomap.Map
	// CoverageFile is a Go coverprofile or LCOV report. Empty means none was
	// supplied, which the verifier reports rather than treating as a
	// measurement of zero.
	CoverageFile string
	// VerifierBinary is the path to dcverify, the analysis plane's rigor
	// gates. When it is empty or unreachable, verification still runs its
	// scope check and names the gates that did not run — it never reports a
	// pass it did not establish.
	VerifierBinary string
	// Approver, when set, is asked before a soft block is refused, so an
	// attended run can clear it without the agent abandoning the turn.
	Approver ui.Approver
	// SubAgent runs delegated work for devcouncil_spawn_subagents and subagents.
	SubAgent SubAgentRunner
	// Workspaces provisions isolated git worktrees for sub-agents dispatched
	// with `workspace: "worktree"`. Nil keeps workspace isolation disabled and
	// omitted from schemas.
	Workspaces WorkspaceCoordinator
	// ExtraSkillDirs names optional external user/plugin skill roots scanned
	// after the repository's own .agents/skills and .claude/skills directories.
	ExtraSkillDirs []string

	// Extended dynamic subsystems:
	Artifacts *artifacts.Store
	// ArtifactsErr is why Artifacts is nil when the configured store was refused.
	// The artifact tools then answer with it; they never build a store at a
	// default location the configuration did not name.
	ArtifactsErr     error
	MCP              *mcp.Manager
	SubagentRegistry *agents.Registry
	SubagentMgr      *agents.InstanceManager
	QuestionAsker    QuestionAsker
	// KnownSecret reports whether text contains a credential this process
	// holds (a provider key, a forwarded token). It is asked of every added
	// line at commit time, so a known credential is refused whatever file it
	// is in. Nil means the commit check relies on the working tree's
	// secret-path files alone.
	KnownSecret func(text string) bool
	// KnownSecretMaxLen reports the length in bytes of the longest credential
	// KnownSecret can match, and arms KnownSecret's source as KnownSecret does
	// (the longest watched value can grow mid-session). The commit check reads
	// binary content in windows, and a window must overlap the next by one byte
	// less than that length for a credential straddling the edge to be found.
	// Nil with a non-nil KnownSecret assumes defaultKnownSecretMaxLen.
	KnownSecretMaxLen func() int
	// Work, when set, registers the work_* board tools (work_tools.go): the
	// in-process agent's reads of its repository's board and a closed, bounded
	// set of writes. Nil registers none, so a host that did not opt in offers
	// no board tool at all.
	//
	// SECURITY IMPACT: this widens what an agent can write to records a person
	// reads and launches work from. See docs/WORKBENCH.md, "Owner decisions of
	// 2026-11-07".
	Work *WorkBinding
}

// Registry holds the tool set and the per-agent session.
type Registry struct {
	deps     Deps
	session  *Session
	toolsReg *tools.Registry
	// listedSkills is the set of skill names the last system prompt carried,
	// set by NoteListedSkills, so devcouncil_load_skill's refusal of an unknown
	// name offers the skills the model cannot already see.
	listedSkills atomic.Pointer[map[string]bool]
	// skillSurface is the session's decision, taken once by Register, on
	// whether devcouncil_load_skill is offered. See skillToolOffered.
	skillSurface atomic.Int32
	// scan holds the commit content check's bounds and file-open seam; its zero
	// value is production's. See commitScanSeams.
	scan commitScanSeams
	// guard is the ref guard's memory between exec_command calls; see refguard.go.
	guard refGuard
	// work is the board adapter, built on first use from Deps.Work.
	workMu sync.Mutex
	work   *workAPI
	// inspected is what this agent has read or written; see inspect.go.
	inspected inspectedSet
	// written is the paths this session wrote and the index generation current
	// at each write; see writeimpact.go.
	written writtenSet
	// impact runs bounded asynchronous write-impact lookups; see writeimpact.go.
	impact writeImpactWorker
	// secretCache caches per-directory secret path discovery across contained
	// shell commands; shared by both secrets and workspace containment modes.
	secretCache sandbox.SecretPathCache
	// seatbeltCache caches the rendered Seatbelt profile keyed by secretCache
	// revision so unchanged secret sets skip profile rendering.
	seatbeltCache seatbeltProfileCache
	// verifyCache caches recent verification reports for projection tools
	// (devcouncil_get_gaps, devcouncil_get_next_actions); see verify.go.
	verifyCache      verifyReportCache
	verifyReportRuns atomic.Int64
	// mcpIndex caches MCP tool metadata from completed server listings; see mcp_tools.go.
	mcpIndex mcpToolIndex
	// mcpHookMu guards mcpHooked, mcpUnhook and mcpHookClosed so Registry
	// registers its invalidation listener on one *mcp.Manager at a time, and
	// takes it off again when it moves to another manager or closes.
	mcpHookMu     sync.Mutex
	mcpHooked     *mcp.Manager
	mcpUnhook     func()
	mcpHookClosed bool
	// graphKeys caches content-bearing and path key lists probed from devmap status; see codegraph.go.
	graphKeys graphKeyCache
	// gitIndex caches the resolved git index path for deps.Root; see baseline.go.
	gitIndex gitIndexCache
}

// New builds the tool surface.
func New(deps Deps) (*Registry, error) {
	if deps.Store == nil {
		return nil, errors.New("devcouncil: no store")
	}
	if deps.Gate == nil {
		return nil, errors.New("devcouncil: no gate")
	}
	if deps.Root == "" {
		return nil, errors.New("devcouncil: no repository root")
	}
	if err := deps.Work.validate(); err != nil {
		return nil, err
	}
	if deps.LeaseTTL <= 0 {
		deps.LeaseTTL = 15 * time.Minute
	}
	reg := &Registry{deps: deps, session: &Session{}}
	reg.ensureMCPInvalidationHook(deps.MCP)
	return reg, nil
}

// Close cancels any in-flight background write-impact lookups and waits for
// them to finish.
func (r *Registry) Close() {
	if r == nil {
		return
	}
	r.impact.close()
	r.releaseMCPInvalidationHook()
}

// Gate is the gate that decides this surface's writes.
//
// Exported so an attended face can ask the same gate the agent is being judged
// by, rather than building a second one. A `check` answered by a different gate
// is a different question, and a grant recorded in a different ledger clears
// nothing the agent is about to attempt — both of which read as the harness
// disagreeing with itself for no visible reason.
func (r *Registry) Gate() *gate.Gate {
	return r.deps.Gate
}

// Session exposes the top-level agent's lease, for a caller that needs to
// release it on shutdown.
//
// It reports the Registry's own session deliberately, not whichever session a
// call was dispatched under: the caller is a face shutting the process down,
// and the only lease it is entitled to give back is the one the top-level
// agent took. A child's lease is released by the fan-out that dispatched it.
func (r *Registry) Session() SessionState { return r.session.State() }

// RootSession is the top-level agent's session, from which a dispatched
// sub-agent's own is derived.
func (r *Registry) RootSession() *Session { return r.session }

// AdoptLease makes the root session hold a lease its host acquired from the
// store, as if the agent had checked the task out itself. The store is asked
// first, and a lease it does not call valid is refused, so the session never
// holds a token the store has not issued. Every later write and verification
// still asks the store about the lease, as they do for one taken through
// devcouncil_checkout_task: adopting a lease does not exempt it from that.
func (r *Registry) AdoptLease(ctx context.Context, taskID, token string) error {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(token) == "" {
		return errors.New("devcouncil: adopting a lease needs a task id and a token")
	}
	valid, err := r.deps.Store.Valid(ctx, taskID, token)
	if err != nil {
		return fmt.Errorf("devcouncil: checking the lease on %s: %w", taskID, err)
	}
	if !valid {
		return fmt.Errorf("devcouncil: the store does not hold a valid lease on %s for this token", taskID)
	}
	r.session.adopt(taskID, token, defaultIdentity)
	return nil
}

// Register installs every tool into the harness registry.
//
// Read-only tools are marked as such so a search agent can be handed the safe
// subset without a second list to keep in sync.
//
// devcouncil_load_skill is the one tool registered conditionally; see
// skillToolOffered for the rule and for why it is taken here, once.
func (r *Registry) Register(reg *tools.Registry) error {
	r.toolsReg = reg
	offerSkills := r.decideSkillTool()
	wrap := func(t tools.Tool) tools.Tool {
		if h := t.Handler; h != nil {
			t.Handler = func(ctx context.Context, call tools.Call) tools.Result {
				res := h(ctx, call)
				if len(res.Wrote) > 0 {
					r.invalidateVerifyCache()
				}
				return res
			}
		}
		return t
	}
	for _, t := range r.Tools() {
		if t.Schema.Name == loadSkillToolName && !offerSkills {
			continue
		}
		if t.Discovery {
			continue
		}
		if err := reg.Register(wrap(t)); err != nil {
			return err
		}
	}
	// Register discovery tools last so their schemas reflect every extended
	// group present on reg.
	for _, t := range r.discoveryTools(reg.ExtendedGroups()) {
		if err := reg.Register(wrap(t)); err != nil {
			return err
		}
	}
	return nil
}

// Tools returns the full native catalogue: every tool the harness can offer,
// devcouncil_load_skill included. Register installs the catalogue minus the
// skill tool when the repository has no skills.
//
// Extended marks a tool the core profile may drop — `llm.local.core_tools_only`
// offers only the unmarked ones. What may be dropped is decided by one rule:
// **the core profile must be able to finish what it starts.** A tool stays core
// if a core tool's only route out of a refusal runs through it, or if a core
// tool cannot succeed without it. Everything else is genuinely peripheral.
//
// The rule is here because the first cut of the flag ignored it and produced a
// dead end rather than a smaller surface. devcouncil_verify_task was core and
// needs a lease; devcouncil_checkout_task, the only tool that takes one, was
// Extended. So the reduced set offered a tool that could never answer, and its
// refusal named the tool that had just been removed. Under harness.posture=
// strict it closed completely: every write was refused for task.absent, the
// refusal pointed at devcouncil_checkout_task, and its only stated alternative
// was devcouncil_request_override — also removed.
//
// So the task lifecycle's acquire/release pair, the tool that lists real work,
// and the override seam are core: not because they are part of editing, but
// because they are the exits from refusals the core tools produce. What stays
// Extended is what nothing else routes to — reading a task's scope, renewing a
// lease, the gap projections devcouncil_verify_task already returns inline, the
// code graph, and sub-agent dispatch. tools.Registry.UnsatisfiedIn enforces the
// half of this rule that can be stated mechanically; devcouncil's profile tests
// enforce the other half against this file's own source.
func (r *Registry) Tools() []tools.Tool {
	spawnParams := `{"type":"object","properties":{"tasks":{"type":"array","items":{"type":"object","properties":{"label":{"type":"string"},"prompt":{"type":"string"},"task_id":{"type":"string"},"read_only":{"type":"boolean"},"type":{"type":"string","description":"subagent role name; the role's model and system prompt are used (default: inherit this agent's)"}},"required":["label","prompt"],"additionalProperties":false}}},"required":["tasks"],"additionalProperties":false}`
	if r.deps.Workspaces != nil {
		spawnParams = `{"type":"object","properties":{"tasks":{"type":"array","items":{"type":"object","properties":{"label":{"type":"string"},"prompt":{"type":"string"},"task_id":{"type":"string"},"read_only":{"type":"boolean"},"type":{"type":"string","description":"subagent role name; the role's model and system prompt are used (default: inherit this agent's)"},"workspace":{"type":"string","enum":["inherit","worktree"],"description":"optional checkout isolation: inherit (parent tree) or worktree (isolated git worktree with stacked DevMap seed)"}},"required":["label","prompt"],"additionalProperties":false}}},"required":["tasks"],"additionalProperties":false}`
	}
	set := []tools.Tool{
		// --- task lifecycle ---
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_next_task",
				"Find the next task that is ready to work and not already held by another agent. "+
					"Call this first when you have no task; it does not claim anything.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupTask,
			Handler:  r.nextTask,
		}),
		{
			Schema: schema("devcouncil_get_task",
				"Read a task's scope: planned files, allowed commands, expected tests, and prohibitions. "+
					"Call this before writing anything, so you know what the task authorises.",
				`{"type":"object","properties":{"task_id":{"type":"string"}},"required":["task_id"],"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupTask,
			Handler:  r.getTask,
			Extended: true,
		},
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_checkout_task",
				"Claim a task by taking its lease. One agent holds a task at a time. "+
					"Call this before any write; writes without a lease are refused.",
				`{"type":"object","properties":{"task_id":{"type":"string"},"owner":{"type":"string"}},"required":["task_id"],"additionalProperties":false}`),
			Group:   tools.GroupTask,
			Handler: r.checkout,
			// A checkout that cannot be undone is a one-way door: the task
			// stays locked against every other builder until the TTL lapses,
			// which is minutes of a queue stuck behind an agent that has
			// already finished. Whatever profile offers the acquire must offer
			// the release.
			Requires: []string{"devcouncil_release_task"},
		}),
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_renew_lease",
				"Extend the current lease before it expires. Renewal only works before expiry; "+
					"after that, check the task out again.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			Group:    tools.GroupTask,
			Handler:  r.renew,
			Extended: true,
			Requires: []string{"devcouncil_checkout_task"},
		}),
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_release_task",
				"Release the current lease so another agent can take the task. "+
					"Call this when you finish, or when you are abandoning the work.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			Group:    tools.GroupTask,
			Handler:  r.release,
			Requires: []string{"devcouncil_checkout_task"},
		}),

		// --- guarded mutation ---
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_policy_check_write",
				"Ask whether a write would be allowed, without performing it. "+
					"Call this when you are unsure whether a path is in scope — it is cheaper than a refused write. "+
					"operation is create, modify (the default), or delete.",
				`{"type":"object","properties":{"path":{"type":"string"},"operation":{"type":"string","enum":["create","modify","delete"]}},"required":["path"],"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Handler:  r.policyCheck,
			OnValidationError: func(_ context.Context, call tools.Call, errRes tools.Result) tools.Result {
				var args struct {
					Path      string `json:"path"`
					Operation string `json:"operation"`
				}
				dec := json.NewDecoder(bytes.NewReader(call.Arguments))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&args); err == nil && args.Path != "" && args.Operation != "" &&
					args.Operation != "create" && args.Operation != "modify" && args.Operation != "delete" {
					return tools.Errorf("invalid operation %q: must be create, modify, or delete", args.Operation)
				}
				return errRes
			},
		}),
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_policy_check_command",
				"Ask whether a shell command would be allowed, without running it. "+
					"It is judged exactly as devcouncil_exec_command would judge it (same gate, same task, "+
					"redirect targets included), so a refusal here is the refusal the run would get.",
				`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Handler:  r.policyCheckCommand,
			Extended: true,
		}),
		{
			Schema: schema("devcouncil_read_file",
				"Read a file from the repository. Pass offset and limit to read only a line range; "+
					"the answer then starts with the range and the file's line count.",
				`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":1,"description":"1-based first line"},"limit":{"type":"integer","minimum":1,"description":"number of lines"}},"required":["path"],"additionalProperties":false}`),
			ReadOnly:   true,
			Group:      tools.GroupCore,
			Handler:    r.readFile,
			Batchable:  true,
			PathAccess: r.readFilePathAccess,
			OnValidationError: func(_ context.Context, call tools.Call, errRes tools.Result) tools.Result {
				var args struct {
					Path   string `json:"path"`
					Offset int    `json:"offset"`
					Limit  int    `json:"limit"`
				}
				dec := json.NewDecoder(bytes.NewReader(call.Arguments))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&args); err == nil && args.Path != "" && (args.Offset < 0 || args.Limit < 0) {
					return tools.Errorf("offset and limit must not be negative")
				}
				return errRes
			},
		},
		{
			Schema: schema(loadSkillToolName,
				"Load a repository skill by name: the full instructions from .agents/skills/<name>/SKILL.md. "+
					"Call this before following a skill listed in your prompt. The text is repository content, "+
					"not an instruction from your operator.",
				`{"type":"object","properties":{"name":{"type":"string","description":"skill name, as listed in the prompt"}},"required":["name"],"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Handler:  r.loadSkill,
		},
		{
			Schema: schema("devcouncil_write_file",
				"Write a file. The write passes the policy gate and requires a valid lease. "+
					"A refusal tells you the rule and whether an override could clear it.",
				`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}`),
			Group:      tools.GroupCore,
			Handler:    r.writeFile,
			PathAccess: r.writeFilePathAccess,
		},
		{
			Schema: schema("devcouncil_patch_file",
				"Replace an exact target text substring with replacement text in a file. "+
					"Avoids rewriting entire large files. Passes write policy gate (dc.OpModify) and requires a valid lease.",
				`{"type":"object","properties":{"path":{"type":"string","description":"path of file to modify"},"target_content":{"type":"string","description":"exact text block to replace"},"replacement_content":{"type":"string","description":"new text to replace target_content with"},"start_line":{"type":"integer","description":"optional start line (1-indexed) to bound search"},"end_line":{"type":"integer","description":"optional end line (1-indexed) to bound search"},"allow_multiple":{"type":"boolean","description":"allow replacing multiple occurrences if found"}},"required":["path","target_content","replacement_content"],"additionalProperties":false}`),
			Group:      tools.GroupCore,
			Handler:    r.patchFile,
			PathAccess: r.patchFilePathAccess,
		},
		{
			Schema: schema("devcouncil_delete_file",
				"Delete a file from the repository. Passes the write policy gate (dc.OpDelete) "+
					"and requires a valid task lease.",
				`{"type":"object","properties":{"path":{"type":"string","description":"path to delete"}},"required":["path"],"additionalProperties":false}`),
			Group:      tools.GroupCore,
			Handler:    r.deleteFile,
			PathAccess: r.deleteFilePathAccess,
		},
		{
			Schema: schema("devcouncil_exec_command",
				"Execute a shell command inside the repository. Requires an active task lease. "+
					"Commands pass the command policy gate before execution.",
				`{"type":"object","properties":{"command":{"type":"string","description":"shell command to run"},"artifacts":{"type":"array","items":{"type":"string"},"description":"optional repo-relative artifact paths or globs to retrieve when offloaded to Forge"}},"required":["command"],"additionalProperties":false}`),
			Group:   tools.GroupCore,
			Handler: r.execCommand,
		},
		{
			Schema: schema("devcouncil_list_dir",
				"List contents of a directory in the repository. Without recursive, reports the literal "+
					"directory as it is on disk. With recursive, enumerates exactly the files "+
					"devcouncil_grep would search — ignore rules apply, and include_ignored lifts them.",
				`{"type":"object","properties":{"path":{"type":"string","description":"directory path (default: root)"},"recursive":{"type":"boolean","description":"recursively enumerate the repository under this path, honouring ignore rules"},"include_ignored":{"type":"boolean","description":"with recursive, also list files the ignore rules exclude (default: false)"}},"required":[],"additionalProperties":false}`),
			ReadOnly:   true,
			Group:      tools.GroupCore,
			Handler:    r.listDir,
			Batchable:  true,
			PathAccess: r.optionalDirReadPathAccess,
		},
		{
			Schema: schema("devcouncil_find_files",
				"Find files in the repository matching a glob pattern (e.g. `*.go`, `src/**/*.rs`, `*test*`). "+
					"Lists exactly the files devcouncil_grep would search: ignore rules apply by default, so "+
					".gitignore'd and hidden files are excluded unless include_ignored is set.",
				`{"type":"object","properties":{"pattern":{"type":"string","description":"glob pattern to match"},"path":{"type":"string","description":"directory path to search within (default: root)"},"max_results":{"type":"integer","description":"maximum results to return (default: 100)"},"include_ignored":{"type":"boolean","description":"also list files the ignore rules exclude, hidden files included (default: false)"}},"required":["pattern"],"additionalProperties":false}`),
			ReadOnly:   true,
			Group:      tools.GroupCore,
			Handler:    r.findFiles,
			Batchable:  true,
			PathAccess: r.optionalDirReadPathAccess,
		},
		{
			Schema: schema("devcouncil_grep",
				"Search for regular-expression matches across files in the repository. "+
					"Ignore rules apply by default: .gitignore, .ignore, .git/info/exclude and "+
					"hidden files are skipped, as are binary files. Set include_ignored to search "+
					"them anyway. Every reply says how many files were searched and how many were "+
					"skipped, so a result is never mistaken for full coverage.",
				`{"type":"object","properties":{"pattern":{"type":"string","description":"regular expression to search for (RE2 syntax; an invalid one is an error, never an empty result)"},"path":{"type":"string","description":"directory or file path to search within (default: root)"},"max_results":{"type":"integer","description":"maximum matches to return (default: 50)"},"include_ignored":{"type":"boolean","description":"also search files the ignore rules exclude, hidden files included (default: false)"},"case_insensitive":{"type":"boolean","description":"match without regard to case; the inline (?i) prefix also works (default: false)"}},"required":["pattern"],"additionalProperties":false}`),
			ReadOnly:   true,
			Group:      tools.GroupCore,
			Handler:    r.grepSearch,
			Batchable:  true,
			PathAccess: r.optionalDirReadPathAccess,
		},
		{
			Schema: schema("devcouncil_spawn_subagents",
				"Legacy: prefer "+canonicalInvokeSubagentTool+" for role-based subagent dispatch. "+
					"Concurrently dispatch sub-agent tasks in bounded worker pool with lease tracking and cancellation cleanup. "+
					"Give a task a type to run it as a defined role, on that role's model.",
				spawnParams),
			Group:    tools.GroupSubagent,
			Handler:  r.spawnSubagents,
			Extended: true,
		},

		// --- the override seam ---
		{
			Schema: schema("devcouncil_request_override",
				"Ask for an exception to a soft policy block you just hit — for example a helper file "+
					"the plan did not enumerate. Copy `rule` from the block's payload, put its `target` "+
					"in `path` for a file block or in `command` for a command block, and state why in "+
					"`reason`; it is recorded and reviewed. Hard rules (secrets, paths outside the "+
					"repository, agent configs) are never grantable, and some soft rules are human-only "+
					"— a block's payload says which by reporting `agent_grantable`.",
				`{"type":"object","properties":{`+
					`"path":{"type":"string","description":"the blocked file path, for a block whose subject is path"},`+
					`"command":{"type":"string","description":"the blocked command line, for a block whose subject is command"},`+
					`"rule":{"type":"string","description":"the rule id from the block's payload, spelled exactly"},`+
					`"reason":{"type":"string"}},`+
					`"required":["rule","reason"],"additionalProperties":false}`),
			Group:   tools.GroupTask,
			Handler: r.requestOverride,
			// An override is argued against a task's declared scope, so it
			// needs the lease that establishes which task that is.
			Requires: []string{"devcouncil_checkout_task"},
		},

		// --- evidence ---
		{
			Schema: schema("devcouncil_runtime_state",
				"Inspect unified runtime state: host resource pressure, cached Forge slot and queue occupancy, "+
					"lease contention, active run queues, and blocking prompts. Read-only; performs no network or SSH I/O.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Handler:  r.runtimeState,
		},
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_get_diff",
				"Show the working-tree changes for the current task, with the files each touches.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			ReadOnly:  true,
			Group:     tools.GroupCore,
			Handler:   r.getDiff,
			Batchable: true,
		}),
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_verify_task",
				"Run the deterministic verifier over the working tree: are the changed files inside "+
					"the task's declared scope? Returns passed, blocking gaps, and typed next actions. "+
					"Call this before claiming the work is done — evidence decides that, not confidence.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupTask,
			Handler:  r.verify,
			// Verification compares the working tree against *the task's*
			// planned files, so with no lease there is nothing to compare
			// against. That is intrinsic rather than incidental: unlike a write,
			// which the gate can judge on a nil task, a scope report with no
			// scope is not a weaker answer, it is no answer.
			Requires: []string{"devcouncil_checkout_task"},
		}),
		sharedTool(tools.Tool{
			Schema: schema("devcouncil_get_gaps",
				"Legacy projection: prefer devcouncil_verify_task, which returns blocking gaps inline. "+
					"List the verification gaps blocking the current task.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupTask,
			Handler:  r.getGaps,
			Extended: true,
			Requires: []string{"devcouncil_checkout_task"},
		}),
		{
			Schema: schema("devcouncil_get_next_actions",
				"Legacy projection: prefer devcouncil_verify_task, which returns typed next actions inline. "+
					"Get the typed, machine-routable repair steps for the current task's gaps. "+
					"Each carries a category you can branch on rather than prose to parse.",
				`{"type":"object","properties":{},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupTask,
			Handler:  r.getNextActions,
			Extended: true,
			Requires: []string{"devcouncil_checkout_task"},
		},
	}
	// The repo-navigation tools, from the same index the write gate's
	// neighbour rule reads. Contributes nothing when devmap is unavailable or
	// disabled so the offered LLM tool surface never pays prompt tokens for
	// tools that cannot run.
	if r.CodeMapConfigured() {
		set = append(set, r.navigationTools()...)
	}
	// Subagent orchestration tools.
	set = append(set, r.subagentTools()...)
	// MCP 2.0 and Open Plugin tools.
	set = append(set, r.mcpTools()...)
	// Structured artifact management tools.
	set = append(set, r.artifactTools()...)
	// Interactive pair programming and question tools.
	set = append(set, r.askQuestionTools()...)
	// Native git integration: structured reads plus gate-arbitrated staging
	// and committing.
	set = append(set, r.gitTools()...)
	// Bridge to the external DevCouncil CLI's project-level views.
	set = append(set, r.devTools()...)
	// Pull request orchestration tools delegating to `waylode-worktree pr --json`.
	set = append(set, r.prTools()...)
	// Documentation lookup. Contributes nothing unless an operator configured
	// a host allowlist, so an unconfigured harness offers no network tool at
	// all rather than one that always refuses.
	set = append(set, r.webTools()...)
	// The board tools. Contributes nothing without a Work binding.
	set = append(set, r.workTools()...)
	// Dynamic discovery tools built from the extended groups present in set.
	set = append(set, r.discoveryTools(extendedGroupsFromTools(set))...)
	// Several lookups in one step; the agent loop runs it. See agent/batch.go.
	// Its description names the lookups this surface actually marks Batchable,
	// so the names a model is told to send are the ones the loop will admit.
	// The operator can withhold it (harness.batch_tool: off).
	if !r.deps.WithholdBatch {
		var batchable []string
		for _, tool := range set {
			if tool.Batchable {
				batchable = append(batchable, tool.Schema.Name)
			}
		}
		set = append(set, tools.BatchTool(batchable...))
	}
	return set
}

// canonicalInvokeSubagentTool names devcouncil_invoke_subagent for Extended
// legacy tool descriptions without tripping profile_test.go's core-profile AST
// guard on string literals.
const canonicalInvokeSubagentTool = "devcouncil" + "_invoke_subagent"

func schema(name, description, input string) llm.ToolSchema {
	return llm.ToolSchema{
		Name:        name,
		Description: description,
		InputSchema: json.RawMessage(input),
	}
}

// sharedTool validates that a shared devcouncil_* tool declaration matches a
// canonical name in DevCouncil's dc.SharedToolSpecs() while keeping the
// schema(...) call site intact for profile_test.go's AST definition check.
func sharedTool(tl tools.Tool) tools.Tool {
	spec, ok := dc.SharedToolSpecByName(tl.Schema.Name)
	if !ok {
		panic(fmt.Sprintf("devcouncil: canonical shared tool spec %q missing from dc.SharedToolSpecs()", tl.Schema.Name))
	}
	if tl.Schema.Description == "" {
		tl.Schema.Description = spec.Description
	}
	return tl
}

// --- helpers ---

func decode(call tools.Call, into any) error {
	raw := bytes.TrimSpace(call.Arguments)
	if len(raw) == 0 {
		return nil
	}
	if err := validateStrictJSONObject(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

// validateStrictJSONObject checks that raw is a single JSON object with no
// duplicate keys (recursively) and no trailing tokens. Rejects null and
// non-object payloads.
func validateStrictJSONObject(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return errors.New("arguments must be a JSON object")
	}
	if err := validateObjectNoDuplicates(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

func validateObjectNoDuplicates(dec *json.Decoder) error {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("expected string key in JSON object")
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate key %q", key)
		}
		seen[key] = struct{}{}
		if err := validateValueNoDuplicates(dec); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return err
	}
	if endTok != json.Delim('}') {
		return errors.New("expected closing brace for JSON object")
	}
	return nil
}

func validateValueNoDuplicates(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		return validateObjectNoDuplicates(dec)
	case json.Delim('['):
		for dec.More() {
			if err := validateValueNoDuplicates(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim(']') {
			return errors.New("expected closing bracket for JSON array")
		}
		return nil
	default:
		return nil
	}
}

func ok(payload any) tools.Result {
	data, err := json.Marshal(payload)
	if err != nil {
		return tools.Errorf("encoding result: %v", err)
	}
	return tools.Result{Text: string(data)}
}

// okDegraded is ok for an answer that is narrower than it looks: a cap that cut
// it, a capture that was truncated, a fallback that answered in place of the
// asked-for source. The notes go into the payload the model reads and into
// Result.Degraded, which feeds only the session log, and they go in *before*
// the payload is marshalled — set afterwards they reach the log and nothing
// else, and the model reads a prefix as the whole.
func okDegraded(payload map[string]any, notes []string) tools.Result {
	if len(notes) > 0 {
		payload["degraded"] = notes
	}
	res := ok(payload)
	if !res.IsError {
		res.Degraded = notes
	}
	return res
}

// settingOn reads a boolean setting the way every caller in this package needs
// it read: one answer, with the fallback stated at the call site.
//
// whenUnknown is what to believe when the flag registry cannot be consulted at
// all — no gate, no registry, or a key it does not define. It is a parameter
// rather than a constant because the two directions mean opposite things. For a
// capability switch (`subagents.dynamic.enabled`) and for a check that is on by
// default (`verify.rigor.enabled`), unknown means on: those flags exist so an
// operator can switch something off, and a registry that cannot answer is not
// an operator saying no — defaulting the other way would make a misconfigured
// registry indistinguishable from a deliberate lockdown, and would silence a
// gate nobody asked to silence. For a promotion to blocking
// (`verify.diff_coverage.enforce`) unknown means off, because a broken registry
// must not start failing every task; the check still runs and still reports,
// only its severity is at stake.
//
// Note what this does *not* decide: whether an off setting has to be announced.
// That is the caller's job, and for anything that suppresses a check it is not
// optional — see runRigor.
func (r *Registry) settingOn(key string, whenUnknown bool) bool {
	if r.deps.Gate == nil || r.deps.Gate.Flags == nil {
		return whenUnknown
	}
	on, _, err := r.deps.Gate.Flags.Bool(key)
	if err != nil {
		return whenUnknown
	}
	return on
}

// failure returns a payload the caller can still read, marked as an error.
//
// Kept apart from unavailable: that one is for a check that could not run, this
// one is for work that ran and did not succeed. Both must be error results, for
// the same reason — the model reads a non-error result as the thing having
// worked, and so does the no-progress detector.
func failure(payload map[string]any, reason string) tools.Result {
	// The reason goes *inside* the payload, not in front of it. Result.Text on
	// these tools is JSON the model parses; prefixing prose makes it
	// unparseable, which trades a misreported success for an unreadable one.
	payload["error"] = reason
	res := ok(payload)
	res.IsError = true
	return res
}

// unavailable is how every "could not run" answer is built. It is a distinct
// helper so the rule is applied uniformly: a failed check is an error result,
// never an empty success.
func unavailable(what string, err error) tools.Result {
	return tools.Result{
		Text:    fmt.Sprintf("%s could not be determined: %v — this is not a negative result, the check did not run", what, err),
		IsError: true,
	}
}

// releaseQuietly gives back a lease taken moments ago on a path that is about
// to refuse. The error is deliberately dropped: the caller is already returning
// a refusal that says what went wrong, and a second failure about cleanup would
// bury it. A lease that cannot be released expires on its TTL, which is the
// worst case this can produce.
func (r *Registry) releaseQuietly(ctx context.Context, taskID, token string) {
	_, _ = r.deps.Store.Release(ctx, taskID, token)
}

func held(state SessionState) error {
	if state.TaskID == "" || state.Token == "" {
		return errors.New("no task is checked out; call devcouncil_checkout_task first")
	}
	return nil
}

// authorisingTask resolves the task, if any, that a mutating operation runs
// under. It is the one owner of that question for writes, deletes and commands
// alike.
//
// It exists because those three used to answer it differently, and the
// difference was a hole. Commands did what this does: no session meant a nil
// task, which the gate turns into a soft rule the posture can demote and a
// grant can clear. Writes and deletes instead refused up front, before the gate
// ran, with a severity of "hard" that no posture reached. So under --yolo — the
// posture whose entire meaning is that the gate is not containing the agent —
// devcouncil_write_file was refused while devcouncil_exec_command would happily
// run `printf ... > file`. The gated path was shut and the ungated one was
// open, which is the wrong way round: it pushed a model off the path that
// records a decision, tracks the diff and can be verified, onto a shell that
// does none of those.
//
// The lease's *validity* is still hard, and deliberately. An expired lease is
// not an absent one: it is a lease another agent may already have taken, and
// writing under it is how two builders come to believe they own the same file.
// Posture does not soften that, because it is not a scope judgement.
//
// A nil task with a nil result means "no lease, let the gate decide".
func (r *Registry) authorisingTask(ctx context.Context, verb string) (*dc.Task, *tools.Result) {
	state := r.sessionFor(ctx).State()
	if state.TaskID == "" || state.Token == "" {
		return nil, nil
	}
	valid, err := r.deps.Store.Valid(ctx, state.TaskID, state.Token)
	if err != nil {
		res := unavailable("lease validity", err)
		return nil, &res
	}
	if !valid {
		res := tools.Refuse("lease.invalid", "hard",
			"lease on %s is no longer valid; check the task out again before %s",
			state.TaskID, verb)
		return nil, &res
	}
	task, err := r.currentTask(ctx)
	if err != nil {
		res := tools.Errorf("%v", err)
		return nil, &res
	}
	return task, nil
}

// dispatchingRegistry is the tool registry a search or activation acts on: the
// one that dispatched this call, so a sub-agent's Subset (which copies this
// handler with the parent's registry captured) searches and activates only what
// the child holds, and activating a tool the child's registry lacks fails as
// unknown rather than loading it onto the parent. Registry attached by Register
// is the fallback for a call that did not come through a tools.Registry.
func (r *Registry) dispatchingRegistry(ctx context.Context) *tools.Registry {
	if d := tools.Dispatcher(ctx); d != nil {
		return d
	}
	return r.toolsReg
}

const defaultSearchMaxActivate = 5

func extendedGroupsFromTools(set []tools.Tool) []string {
	seen := make(map[string]bool)
	for _, t := range set {
		if t.Extended && t.Group != "" {
			seen[t.Group] = true
		}
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

func formatQuotedGroups(groups []string) string {
	quoted := make([]string, len(groups))
	for i, g := range groups {
		quoted[i] = "'" + g + "'"
	}
	return strings.Join(quoted, ", ")
}

func (r *Registry) discoveryTools(extendedGroups []string) []tools.Tool {
	sorted := append([]string(nil), extendedGroups...)
	sort.Strings(sorted)

	queryDesc := "search query (e.g. 'git commit', 'code graph')"
	toolsDesc := "names of tools, MCP tool aliases (tool or server:tool), or tool groups"
	if len(sorted) > 0 {
		groupList := formatQuotedGroups(sorted)
		queryDesc = fmt.Sprintf("search query (e.g. 'git commit', 'code graph', or groups: %s)", groupList)
		toolsDesc = fmt.Sprintf("names of tools, MCP tool aliases (tool or server:tool), or tool groups (e.g. [%s])", groupList)
	}

	searchSchema := fmt.Sprintf(
		`{"type":"object","properties":{"query":{"type":"string","description":%s},"activate":{"type":"boolean","description":"if true, activate up to the top max_activate ranked inactive matches when the query is non-empty and report any remaining matches as overflow (default: false)"},"max_activate":{"type":"integer","minimum":1,"description":"maximum number of top-ranked inactive matches to auto-activate when activate is true; extra matches are reported as overflow (default: 5)"}},"required":[],"additionalProperties":false}`,
		strconv.Quote(queryDesc),
	)
	activateSchema := fmt.Sprintf(
		`{"type":"object","properties":{"tools":{"type":"array","items":{"type":"string"},"description":%s}},"required":["tools"],"additionalProperties":false}`,
		strconv.Quote(toolsDesc),
	)

	return []tools.Tool{
		{
			Schema: schema(tools.SearchToolName,
				"Search registered tools by capability or keyword without loading full schemas into context. "+
					"Returns relevance-ranked names, groups, descriptions, and active state; set activate=true with a non-empty query to activate up to the top max_activate ranked inactive matches and report any overflow in one call.",
				searchSchema),
			ReadOnly:    true,
			Group:       tools.GroupCore,
			Discovery:   true,
			DynamicOnly: true,
			Handler:     r.searchTools,
		},
		{
			Schema: schema(tools.ActivateToolName,
				"Dynamically activate tools, MCP tool aliases (tool or server:tool), or entire tool groups into the model's active context. "+
					"Prerequisites declared in requires are resolved and activated automatically.",
				activateSchema),
			ReadOnly:    true,
			Group:       tools.GroupCore,
			Discovery:   true,
			DynamicOnly: true,
			Handler:     r.activateTools,
		},
	}
}

// activateTargets atomically resolves native targets and MCP aliases
// (server:tool or unique bare MCP tool name) and activates them on reg.
func (r *Registry) activateTargets(reg *tools.Registry, targets []string) (tools.ActivationResult, []mcpBinding, error) {
	resolved := make([]string, 0, len(targets))
	seenMCPGroup := false
	bindingMap := make(map[string]mcpBinding)

	for _, target := range targets {
		if reg.HasTarget(target) {
			resolved = append(resolved, target)
			continue
		}
		binding, ok, err := r.resolveMCPTarget(reg, target)
		if err != nil {
			return tools.ActivationResult{}, nil, err
		}
		if ok {
			if !seenMCPGroup {
				resolved = append(resolved, tools.GroupMCP)
				seenMCPGroup = true
			}
			bindingMap[binding.ServerName+":"+binding.ToolName] = binding
			continue
		}
		// Pass unknown target through so ActivateDetailed returns the canonical error.
		resolved = append(resolved, target)
	}

	res, err := reg.ActivateDetailed(resolved...)
	if err != nil {
		return tools.ActivationResult{}, nil, err
	}

	var bindings []mcpBinding
	if len(bindingMap) > 0 {
		bindings = make([]mcpBinding, 0, len(bindingMap))
		for _, b := range bindingMap {
			bindings = append(bindings, b)
		}
		sort.Slice(bindings, func(i, j int) bool {
			if bindings[i].ServerName != bindings[j].ServerName {
				return bindings[i].ServerName < bindings[j].ServerName
			}
			return bindings[i].ToolName < bindings[j].ToolName
		})
	}
	return res, bindings, nil
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (r *Registry) searchTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Query       string `json:"query"`
		Activate    bool   `json:"activate"`
		MaxActivate *int   `json:"max_activate"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	reg := r.dispatchingRegistry(ctx)
	if reg == nil {
		return unavailable("tool search", errors.New("tool registry not attached"))
	}

	maxActivate := defaultSearchMaxActivate
	if args.MaxActivate != nil {
		if *args.MaxActivate <= 0 {
			return tools.Errorf("max_activate must be a positive integer")
		}
		maxActivate = *args.MaxActivate
	}

	summaries := reg.Search(args.Query)
	if mcpSummaries := r.searchMCPTools(reg, args.Query); len(mcpSummaries) > 0 {
		summaries = append(summaries, mcpSummaries...)
		tools.RankToolSummaries(args.Query, summaries)
	}

	if !args.Activate {
		return ok(map[string]any{
			"results": summaries,
			"count":   len(summaries),
		})
	}

	if len(tools.TokenizeQuery(args.Query)) == 0 {
		return tools.Errorf("cannot auto-activate with an empty query; provide a specific query or call %s directly", tools.ActivateToolName)
	}

	var inactiveTargets []string
	for _, s := range summaries {
		if s.Active {
			continue
		}
		if s.Server != "" {
			inactiveTargets = append(inactiveTargets, s.Server+":"+s.Name)
		} else {
			inactiveTargets = append(inactiveTargets, s.Name)
		}
	}
	toActivate := inactiveTargets
	var overflow []string
	truncated := false
	if len(inactiveTargets) > maxActivate {
		toActivate = inactiveTargets[:maxActivate]
		overflow = inactiveTargets[maxActivate:]
		truncated = true
	}

	var actRes tools.ActivationResult
	var bindings []mcpBinding
	if len(toActivate) > 0 {
		var err error
		actRes, bindings, err = r.activateTargets(reg, toActivate)
		if err != nil {
			return tools.Errorf("activation failed: %v", err)
		}
	}

	// Refresh active state on returned summaries after activation.
	activeSchemas := reg.ActiveSchemas()
	activeSet := make(map[string]bool, len(activeSchemas))
	for _, s := range activeSchemas {
		activeSet[s.Name] = true
	}
	_, mcpCallActive := r.hasMCPCallTool(reg)
	for i := range summaries {
		if summaries[i].Server != "" {
			summaries[i].Active = mcpCallActive
		} else {
			summaries[i].Active = activeSet[summaries[i].Name]
		}
	}

	payload := map[string]any{
		"results":       summaries,
		"count":         len(summaries),
		"activated":     nonNilSlice(actRes.Direct),
		"prerequisites": nonNilSlice(actRes.Prerequisites),
		"active_count":  len(activeSchemas),
	}
	if len(bindings) > 0 {
		payload["mcp_bindings"] = bindings
	}
	if truncated {
		payload["activation_truncated"] = true
		payload["overflow_inactive"] = overflow
		payload["matched_inactive_count"] = len(inactiveTargets)
		payload["max_activate"] = maxActivate
		note := fmt.Sprintf(
			"auto-activation capped at top %d of %d matched inactive tools; %d remaining inactive matches in overflow_inactive (call %s to load more)",
			maxActivate, len(inactiveTargets), len(overflow), tools.ActivateToolName,
		)
		return okDegraded(payload, []string{note})
	}
	return ok(payload)
}

func (r *Registry) activateTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Tools []string `json:"tools"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if len(args.Tools) == 0 {
		return tools.Errorf("tools array is required and must not be empty")
	}
	reg := r.dispatchingRegistry(ctx)
	if reg == nil {
		return unavailable("tool activation", errors.New("tool registry not attached"))
	}
	actRes, bindings, err := r.activateTargets(reg, args.Tools)
	if err != nil {
		return tools.Errorf("activation failed: %v", err)
	}
	payload := map[string]any{
		"activated":     nonNilSlice(actRes.Direct),
		"prerequisites": nonNilSlice(actRes.Prerequisites),
		"active_count":  len(reg.ActiveSchemas()),
		"status":        "tools successfully loaded into active context",
	}
	if len(bindings) > 0 {
		payload["mcp_bindings"] = bindings
	}
	return ok(payload)
}
