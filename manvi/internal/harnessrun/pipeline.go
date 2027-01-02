package harnessrun

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	_ "github.com/bharathvbcr/Manvi/manvi/internal/scriptenv" // the scripts' MANVI_* variables; see the package doc
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// PipelineConfig configures a standalone native tool pipeline for callers such
// as `manvibench` that execute agent.Loop in-process against an isolated
// workspace root.
type PipelineConfig struct {
	Flags                     *flags.Registry
	Root                      string
	ExecContainment           string
	ExecContainmentAllowPaths []string
	ExecContainmentDenyPaths  []string
	ExecContainmentTmpDir     string
	Approver                  ui.Approver
	SubAgent                  devcouncil.SubAgentRunner
	WithholdBatch             bool
	StandaloneTask            *dc.Task
	// DevMapBin, when non-empty, wires a devmap.Client bound to Root into the
	// native devcouncil registry. Empty leaves Map nil (required for devmap-off
	// control arms).
	DevMapBin string
	// GrepBin and VerifierBin are the dcgrep and dcverify programs. Without them
	// the search, listing and verification tools refuse to run.
	GrepBin, VerifierBin string
	// StandaloneLeaseTTL is how long the standalone task's lease lasts. Nothing
	// renews it during an episode, so a host whose episodes can run longer than
	// pipelineLeaseTTL sets it to cover them; a shorter or zero value means
	// pipelineLeaseTTL.
	StandaloneLeaseTTL time.Duration
}

// Pipeline holds the constructed gate, devcouncil native tool registry, and
// tools.Registry pipeline together with a Close teardown hook.
type Pipeline struct {
	Gate          *gate.Gate
	Native        *devcouncil.Registry
	Tools         *tools.Registry
	ClaimVerifier *tools.ClaimVerifier
	Close         func()
}

// BuildFlagRegistry constructs a flags.Registry populated with the DevCouncil
// defaults, Manvi harness extensions, environment variables, and optional
// caller overrides.
func BuildFlagRegistry(overrides map[string]string) (*flags.Registry, error) {
	extra := []flags.Def{
		{
			Key: CoreToolsOnlyKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Offer only the core tool surface on every provider.",
		},
		{
			Key: ToolProfileKey, Kind: flags.KindEnum, Default: string(tools.ProfileMinimal),
			Values:      []string{string(tools.ProfileMinimal), string(tools.ProfileStandard), string(tools.ProfileFull)},
			Mutable:     flags.HumanOnly,
			Description: "Initial tool profile (minimal, standard, full).",
		},
		{
			Key: DynamicToolsKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Enable dynamic on-demand tool loading.",
		},
		{
			Key: AutoCompactKey, Kind: flags.KindBool, Default: "true", Mutable: flags.HumanOnly,
			Description: "Summarize the conversation automatically when it nearly fills the context window.",
		},
		{
			Key: ToolIdleTurnsKey, Kind: flags.KindInt, Default: "6", Mutable: flags.HumanOnly,
			Description: "Turns after which unused extended tools are evicted (0 disables).",
		},
		{
			Key: BedrockRegionKey, Kind: flags.KindString, Default: "us-east-1", Mutable: flags.HumanOnly,
			Description: "AWS region for Bedrock.",
		},
		{
			Key: BedrockModelKey, Kind: flags.KindString, Default: "anthropic.claude-3-7-sonnet-20250219-v1:0", Mutable: flags.HumanOnly,
			Description: "Default model ID for Bedrock.",
		},
	}
	if err := DeclareFlagEnv(extra); err != nil {
		return nil, err
	}
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		return nil, fmt.Errorf("init harness flag registry: %w", err)
	}
	for _, def := range extra {
		if _, exists := reg.Def(def.Key); !exists {
			if err := reg.Define(def); err != nil {
				return nil, fmt.Errorf("register flag %s: %w", def.Key, err)
			}
		}
	}
	if err := reg.LoadEnv(); err != nil {
		return nil, err
	}
	for k, v := range overrides {
		if err := reg.Set(flags.Human, k, v); err != nil {
			return nil, fmt.Errorf("set flag %s=%q: %w", k, v, err)
		}
	}
	return reg, nil
}

// DeclareFlagEnv has flags.NewHarnessRegistry accept the environment variables of
// defs, which are defined on the registry it returns. It reads the environment
// first and refuses a MANVI_ name it does not know, so without this, setting such
// a flag from the environment stops the process at startup.
func DeclareFlagEnv(defs []flags.Def) error {
	names := make([]string, len(defs))
	for i, def := range defs {
		names[i] = flags.EnvKey(def.Key)
	}
	return flags.DeclareRuntimeEnv(names...)
}

// BuildPipeline constructs the gate, devcouncil native tool surface, and
// scrubbed tools.Registry bound to cfg.Root.
func BuildPipeline(ctx context.Context, cfg PipelineConfig) (*Pipeline, error) {
	if cfg.Flags == nil {
		return nil, fmt.Errorf("harnessrun: flags registry is required")
	}
	if cfg.Root == "" {
		return nil, fmt.Errorf("harnessrun: workspace root is required")
	}
	g, err := gate.New(cfg.Flags, cfg.Root, nil)
	if err != nil {
		return nil, fmt.Errorf("harnessrun: build gate: %w", err)
	}
	resolver := credentials.NewResolver()
	scrubber := credentials.NewScrubber()
	scrubber.WatchAll(resolver)
	awsprofile.Redact(scrubber)

	storeDir := cfg.ExecContainmentTmpDir
	ownStoreDir := ""
	if storeDir == "" {
		storeDir = os.TempDir()
		if cfg.StandaloneTask != nil {
			// A standalone task is seeded and leased in this store, so it cannot
			// be the one every pipeline without a private directory shares: a
			// second run would find the item already planned and the lease held.
			dir, err := os.MkdirTemp(storeDir, "manvibench-store-")
			if err != nil {
				return nil, fmt.Errorf("harnessrun: private store directory: %w", err)
			}
			storeDir, ownStoreDir = dir, dir
		}
	}
	removeOwnStoreDir := func() {
		if ownStoreDir != "" {
			_ = os.RemoveAll(ownStoreDir)
		}
	}
	var mapClient *devmap.Client
	if bin := strings.TrimSpace(cfg.DevMapBin); bin != "" {
		mapClient = devmap.New(bin, cfg.Root)
	}
	var grepClient *dcgrep.Client
	if bin := strings.TrimSpace(cfg.GrepBin); bin != "" {
		grepClient = dcgrep.New(bin, cfg.Root)
	}
	// "dcstore" is looked up on PATH, outside the run's repository; a refusal
	// is a path that names no program.
	storeProgram, err := hostprogram.Component{Path: "dcstore"}.For(ctx, cfg.Root)
	// Any other refusal stays in the path, which the store's own error reports.
	var slow *hostprogram.SlowLookup
	if !errors.As(err, &slow) {
		err = ctx.Err()
	}
	if err != nil {
		// Nothing was judged, so no pipeline is built around the answer.
		removeOwnStoreDir()
		return nil, fmt.Errorf("harnessrun: %w", err)
	}
	storeClient := store.New(storeProgram, filepath.Join(storeDir, "manvibench-store.sqlite"))
	// The pipeline owns this client: native.Close does not close it, and an open
	// one keeps a dcstore child alive with the database file held.
	closeStore := func() {
		storeClient.Close()
		removeOwnStoreDir()
	}
	native, err := devcouncil.New(devcouncil.Deps{
		Store:                     storeClient,
		Gate:                      g,
		Root:                      cfg.Root,
		LeaseTTL:                  pipelineLeaseTTL,
		Map:                       mapClient,
		Grep:                      grepClient,
		VerifierBinary:            cfg.VerifierBin,
		Approver:                  cfg.Approver,
		MCP:                       mcp.NewDisabledManager(cfg.Root, "manvibench disables MCP servers"),
		SubagentRegistry:          agents.NewRegistry(),
		SubagentMgr:               agents.NewInstanceManager(),
		SubAgent:                  cfg.SubAgent,
		WithholdBatch:             cfg.WithholdBatch,
		ExecContainment:           cfg.ExecContainment,
		ExecContainmentAllowPaths: cfg.ExecContainmentAllowPaths,
		ExecContainmentDenyPaths:  cfg.ExecContainmentDenyPaths,
		ExecContainmentTmpDir:     cfg.ExecContainmentTmpDir,
		KnownSecret: func(text string) bool {
			return scrubber.Clean(text) != text
		},
		KnownSecretMaxLen: func() int {
			return scrubber.MaxLen()
		},
	})
	if err != nil {
		closeStore()
		return nil, fmt.Errorf("harnessrun: build native tools: %w", err)
	}
	pipeline := tools.NewRegistry(bus.New())
	var cv *tools.ClaimVerifier
	if tools.ClaimVerifyEnabled() {
		var err error
		cv, err = pipeline.EnableClaimVerify(cfg.Root)
		if err != nil {
			native.Close()
			closeStore()
			return nil, fmt.Errorf("harnessrun: enable claim verification: %w", err)
		}
		if cv != nil {
			cv.SetBufferCaps(tools.DefaultMaxProbesPerTurn, tools.DefaultMaxReceiptsPerTurn)
		}
	}
	dcScrubber := &dcredact.Scrubber{}
	pipeline.SetScrubber(func(text string) string {
		return redact.ScrubToolOutput(context.Background(), text, scrubber, dcScrubber)
	})
	if err := native.Register(pipeline); err != nil {
		native.Close()
		closeStore()
		return nil, fmt.Errorf("harnessrun: register native tools: %w", err)
	}
	releaseStandalone := func() {}
	if cfg.StandaloneTask != nil {
		release, err := adoptStandaloneLease(ctx, storeClient, native, cfg.StandaloneTask, max(cfg.StandaloneLeaseTTL, pipelineLeaseTTL))
		if err != nil {
			native.Close()
			closeStore()
			return nil, fmt.Errorf("harnessrun: standalone task: %w", err)
		}
		releaseStandalone = release
	}
	return &Pipeline{
		Gate:          g,
		Native:        native,
		Tools:         pipeline,
		ClaimVerifier: cv,
		Close: func() {
			releaseStandalone()
			native.Close()
			closeStore()
		},
	}, nil
}

// pipelineLeaseTTL is how long a lease taken in a pipeline's store lasts
// without renewal: the one devcouncil_checkout_task takes, and the standalone
// task's.
const pipelineLeaseTTL = 15 * time.Minute

// standaloneStoreBound caps each store call made to set up or give back a
// standalone task's lease: setting up is under BuildPipeline's context and
// Close takes none, and a store that stops answering must not hang the episode.
const standaloneStoreBound = 30 * time.Second

// adoptStandaloneLease plans task as an item of the pipeline's own store,
// takes a real lease on it, and makes the native tools' root session hold that
// lease. The lease is the store's, so every write and verification checks it
// with the store, as they do a lease taken through devcouncil_checkout_task:
// there is no token the tools accept without asking. The returned function
// gives the lease back.
func adoptStandaloneLease(ctx context.Context, client *store.Client, native *devcouncil.Registry, task *dc.Task, ttl time.Duration) (func(), error) {
	id := strings.TrimSpace(task.ID)
	if id == "" {
		return nil, errors.New("a standalone task needs an id")
	}
	// The release outlives the caller's context: a run that was cancelled still
	// gives its lease back.
	parent := context.WithoutCancel(ctx)
	ctx, cancel := context.WithTimeout(ctx, standaloneStoreBound)
	defer cancel()

	repoID, err := client.LocalRepository(ctx)
	if err != nil {
		return nil, fmt.Errorf("store repository: %w", err)
	}
	title := strings.TrimSpace(task.Title)
	if title == "" {
		title = id
	}
	planned := task.PlannedFiles
	if planned == nil {
		planned = []dc.PlannedFile{}
	}
	forbidden := task.ForbiddenChanges
	if forbidden == nil {
		forbidden = []string{}
	}
	item, err := json.Marshal(map[string]any{
		"request_id":            "seed-" + id,
		"id":                    id,
		"expected_revision":     0,
		"title":                 title,
		"status":                "ready",
		"repository_ids":        []string{repoID},
		"primary_repository_id": repoID,
		"scope": map[string]any{
			"planned_files":     planned,
			"forbidden_changes": forbidden,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("encoding task %s: %w", id, err)
	}
	if _, err := client.Workbench(ctx, "items.put", item); err != nil {
		return nil, fmt.Errorf("planning task %s in the store: %w", id, err)
	}
	lease, err := client.Acquire(ctx, store.AcquireRequest{
		TaskID: id, Owner: "manvibench", TTL: ttl,
	})
	if err != nil {
		return nil, fmt.Errorf("leasing task %s: %w", id, err)
	}
	if lease == nil || lease.Token == "" {
		return nil, fmt.Errorf("leasing task %s: the store issued no token", id)
	}
	release := func() {
		releaseCtx, releaseCancel := context.WithTimeout(parent, standaloneStoreBound)
		defer releaseCancel()
		_, _ = client.Release(releaseCtx, lease.TaskID, lease.Token)
	}
	if err := native.AdoptLease(ctx, lease.TaskID, lease.Token); err != nil {
		release()
		return nil, err
	}
	return release, nil
}
