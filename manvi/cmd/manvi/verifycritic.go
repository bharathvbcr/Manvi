package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// criticBuildTimeout bounds resolving the provider and model for the critic.
const criticBuildTimeout = 30 * time.Second

// criticRuntime is a sub-agent runner attached to a provider and a tool
// registry, plus the role definition the critic runs under.
type criticRuntime struct {
	runner *subAgentRunner
	def    agents.Definition
	// scrubber holds this process's own credentials, removed from a request
	// that leaves the machine. Nil in a runtime a test builds.
	scrubber *credentials.Scrubber
}

// serveCritic is the serve.VerifyCritic `manvi serve` hands the verification
// op. It runs the critic through the same sub-agent runner every other child
// goes through, with ReadOnly forced: RunSubAgent removes every tool that is
// not read-only from the child's registry rather than asking the model to
// leave them alone, so a critic that tries to write finds no such tool.
//
// The runtime it holds is the provider, model, role and a base tool surface built
// once from the sidecar's project root. Per Judge, the sub-agent runner rebuilds
// through Registry.ForWorktree the native tools that read the worktree: the file,
// git, code-graph (devmap), grep, artifact-store and MCP-manager clients, rooted
// at the verification's worktree. That is all that is per-worktree. The base's
// non-native host tools are carried over by MergeMissingFromExcluding, which
// skips every native tool name so a parent-rooted one is never pulled back in.
// Still taken from the sidecar's root and shared with the base: the policy gate's rules (the copy shares the Flags,
// Ledger, Subsystems and Matcher pointers; only the command allowlist slice is
// copied and Root replaced), the plugin tools the base registry carries
// (MergeMissingFromExcluding), and Deps.Subsystems, the repository map the navigation and
// reuse tools consult (navigate.go, reuse.go). Re-rooting those is not done here.
type serveCritic struct {
	mu      sync.Mutex
	runtime *criticRuntime
	// egress redacts every request to a model that is not on this machine,
	// resolved per Judge for the worktree being judged and never cached.
	egress serve.ModelEgress
	// build resolves the runtime on first use. A field so a test can supply a
	// scripted provider and registry without standing up a harness.
	build func(context.Context) (*criticRuntime, error)
}

// newServeCritic never fails. The host serves the board, the code graph, the
// harness and scans besides verification, so a tier profile or model this
// binary cannot run must not stop it starting: it degrades the one op that
// needs the critic instead. The runtime is built on the first verification,
// where buildRunEnv refuses the profile with the error `manvi run` gives.
func newServeCritic(reg *flags.Registry) *serveCritic {
	return &serveCritic{build: func(ctx context.Context) (*criticRuntime, error) { return buildCriticRuntime(ctx, reg) }}
}

// get builds the runtime once it succeeds. A failure is not cached: a provider
// that was unreachable a minute ago may not be now, and caching the error would
// make every later verification degraded until the host restarted.
func (c *serveCritic) get(ctx context.Context) (*criticRuntime, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runtime != nil {
		return c.runtime, nil
	}
	runtime, err := c.build(ctx)
	if err != nil {
		return nil, err
	}
	c.runtime = runtime
	return runtime, nil
}

// Judge runs one read-only critic turn over worktree, which must be the
// canonical top of a git work tree (serve.CanonicalWorktree). A critic with no
// worktree, or one that fails that check, is refused: running it would read
// whatever directory the process is in, which is a different repository from the
// one being verified.
func (c *serveCritic) Judge(ctx context.Context, worktree, prompt string, criteria int) (string, error) {
	if !filepath.IsAbs(worktree) || filepath.Clean(worktree) != worktree {
		return "", fmt.Errorf("the critic needs the clean absolute worktree it is judging, got %q", worktree)
	}
	runtime, err := c.get(ctx)
	if err != nil {
		return "", err
	}
	// Defence in depth: serve resolved this root before it claimed the job, but
	// the critic is what reads it, so it asks the same canonical-root question
	// itself. A path that is missing, or whose resolved target is not the top
	// of a git work tree (the filesystem root among them), is never judged.
	// A path that is a link to a work tree is the work tree: it is resolved first
	// and the resolved root is what is checked and read (serve itself refuses a
	// symlinked worktree, so only another caller of Judge can pass one).
	resolved, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", fmt.Errorf("the critic will not judge %q: %w", worktree, err)
	}
	checkCtx, cancelCheck := context.WithTimeout(ctx, criticBuildTimeout)
	root, err := serve.CanonicalWorktree(checkCtx, resolved)
	cancelCheck()
	if err != nil {
		return "", fmt.Errorf("the critic will not judge %q: %w", worktree, err)
	}
	req := devcouncil.SubAgentRequest{Label: "verify-critic", Prompt: strings.TrimSpace(prompt), WorktreePath: root}
	// The role's own placement, prompt and surface, read-only whatever the role
	// says: the same policy the checkpoint critic runs under.
	devcouncil.ApplyRole(&req, runtime.def, true)
	req.SystemPrompt, _ = assembleVerifyCriticPrompt(runtime.def.SystemPrompt, criteria)
	// A verdict goes to the advisor tier. Without a tier the child inherits the
	// session's model, which is the tier profile bypassed.
	req.Tier = agents.Route(runtime.def, true, true, 1)
	egress := c.egress
	if own := runtime.scrubber; own != nil {
		egress.Credentials = own
		egress.Rearm = func() { armScrubber(own, nil) }
	}
	// Guarded where each child is placed, so a tier, fallback or escalation
	// onto another provider is held to the same rule as the first.
	runner := runtime.runner.guarded(func(ctx context.Context, p llm.Provider, prompt string) (llm.Provider, string, error) {
		guarded, err := egress.Guard(ctx, root, p)
		if err != nil {
			return nil, "", err
		}
		if _, redacted := guarded.(*redact.Provider); redacted {
			prompt = serve.RedactionNote + serve.CutPartialDiffLine(prompt)
		}
		return guarded, prompt, nil
	})
	result, err := runner.RunSubAgent(ctx, req)
	if err != nil {
		return "", serve.ExplainEgress(err)
	}
	return result.Summary, nil
}

const criticRoleName = "critic"

// buildCriticRuntime assembles the provider, model and base tool surface the
// critic runs on, using the same resolution `manvi run` uses. The base surface
// is the parent the per-worktree one is built from; see serveCritic for exactly
// what each Judge rebuilds for its worktree and what stays shared with it.
func buildCriticRuntime(ctx context.Context, reg *flags.Registry) (*criticRuntime, error) {
	ctx, cancel := context.WithTimeout(ctx, criticBuildTimeout)
	defer cancel()
	def, ok := agents.NewRegistry().Get(criticRoleName)
	if !ok {
		return nil, fmt.Errorf("the built-in %q role is not registered", criticRoleName)
	}
	native, pipeline, err := nativeToolsWith(ctx, reg, nil)
	if err != nil {
		return nil, err
	}
	// The provider, tier profile, model and effort checks are buildRunEnv's, the
	// one owner `manvi run` and `manvi reflect` build through, so a bad profile
	// is refused here with the same error and the critic is placed on the
	// advisor tier rather than the session's model.
	env, err := buildRunEnv(ctx, io.Discard, reg, pipeline)
	if err != nil {
		return nil, err
	}
	runner, _ := harnessFor(pipeline)
	if runner == nil {
		return nil, errors.New("the harness built no sub-agent runner")
	}
	runner.attach(env.subAgentConfig(reg, pipeline, native, &subAgentMeter{}, coreToolsOnly(reg, env.provider.Name())))
	return &criticRuntime{runner: runner, def: def, scrubber: env.scrubber}, nil
}

// assembleVerifyCriticPrompt builds the verification critic's system prompt
// through prompt.Assembler so the role prompt and per-criterion verdict
// contract are tracked as named, ordered sections rather than concatenated.
func assembleVerifyCriticPrompt(rolePrompt string, criteria int) (string, prompt.Report) {
	var sources []prompt.Source
	if strings.TrimSpace(rolePrompt) != "" {
		sources = append(sources, prompt.Static("role-prompt", 10, true, rolePrompt))
	}
	if instr := devcouncil.CriterionVerdictInstruction(criteria); strings.TrimSpace(instr) != "" {
		sources = append(sources, prompt.Static("criterion-verdict", 20, true, instr))
	}
	text, report, _ := assembleSections(sources, 0)
	return text, report
}
