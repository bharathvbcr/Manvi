package harnessrun

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	_ "github.com/bharathvbcr/Manvi/manvi/internal/scriptenv" // the scripts' MANVI_* variables; see the package doc
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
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
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		return nil, fmt.Errorf("init harness flag registry: %w", err)
	}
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

// BuildPipeline constructs the gate, devcouncil native tool surface, and
// scrubbed tools.Registry bound to cfg.Root.
func BuildPipeline(cfg PipelineConfig) (*Pipeline, error) {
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
	if storeDir == "" {
		storeDir = os.TempDir()
	}
	native, err := devcouncil.New(devcouncil.Deps{
		Store:                     store.New("dcstore", filepath.Join(storeDir, "manvibench-store.sqlite")),
		Gate:                      g,
		Root:                      cfg.Root,
		LeaseTTL:                  15 * time.Minute,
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
		StandaloneTask:            cfg.StandaloneTask,
		KnownSecret: func(text string) bool {
			return scrubber.Clean(text) != text
		},
		KnownSecretMaxLen: func() int {
			return scrubber.MaxLen()
		},
	})
	if err != nil {
		return nil, fmt.Errorf("harnessrun: build native tools: %w", err)
	}
	pipeline := tools.NewRegistry(bus.New())
	cv, err := pipeline.EnableClaimVerify(cfg.Root)
	if err != nil {
		native.Close()
		return nil, fmt.Errorf("harnessrun: enable claim verification: %w", err)
	}
	if cv != nil {
		cv.SetBufferCaps(tools.DefaultMaxProbesPerTurn, tools.DefaultMaxReceiptsPerTurn)
	}
	pipeline.SetScrubber(func(text string) string {
		return scrubber.Clean(text)
	})
	if err := native.Register(pipeline); err != nil {
		native.Close()
		return nil, fmt.Errorf("harnessrun: register native tools: %w", err)
	}
	return &Pipeline{
		Gate:          g,
		Native:        native,
		Tools:         pipeline,
		ClaimVerifier: cv,
		Close: func() {
			native.Close()
		},
	}, nil
}
