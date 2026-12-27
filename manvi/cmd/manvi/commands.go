package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// dispatchEnv carries the shared runtime dependencies for every CLI command
// handler registered in cliCommands.
type dispatchEnv struct {
	// ctx is the root context run originates for the command; handlers pass it
	// on rather than minting a detached one, so cancellation reaches them.
	ctx          context.Context
	out          io.Writer
	notes        io.Writer
	reg          *flags.Registry
	stateRefusal error

	// Lazy boot state set by run() so subcommands parse arguments and answer
	// -h/--help before env validation, config loading, --yolo sealing, or
	// repository scaffolding run.
	yolo       bool
	fullArgs   []string
	lazyBoot   bool
	booted     bool
	bootErr    error
	prepared   bool
	prepareErr error
}

// LoadRegistry performs environment validation, config loading, --yolo conflict
// checking and override, and registry sealing on first demand. If a registry
// was already supplied (such as in direct unit tests), it is returned as-is.
func (e *dispatchEnv) LoadRegistry() (*flags.Registry, error) {
	if e.reg != nil {
		return e.reg, nil
	}
	if e.booted {
		return e.reg, e.bootErr
	}
	e.booted = true

	// A setting that no longer applies must not look like a setting that did.
	// This harness was called devharness until it was named manvi, and every
	// variable it reads was renamed with it; an environment still exporting the
	// old names would otherwise be silently ignored — including the safety
	// flags, which is the one class of setting whose silent loss is worst.
	if stale := flags.StaleEnv(os.Environ()); len(stale) > 0 {
		var b strings.Builder
		b.WriteString("these environment variables use the old prefix and are no longer read:\n")
		for _, v := range stale {
			fmt.Fprintf(&b, "  %s\t→ %s\n", v.Old, v.New)
		}
		b.WriteString("rename them, or unset them to accept the defaults")
		e.bootErr = errors.New(b.String())
		return nil, e.bootErr
	}

	// The same failure with the current prefix. A key removed from the
	// catalogue stops being read by LoadEnv, which iterates the flags that are
	// defined — so MANVI_LLM_PROVIDER_LOCAL_ENABLED would go from doing nothing
	// silently to doing nothing silently, and the operator who set it would
	// have no way to learn that the setting is gone or what replaced it.
	if retired := flags.RetiredEnv(os.Environ()); len(retired) > 0 {
		var b strings.Builder
		b.WriteString("these environment variables set settings this harness no longer has:\n")
		for _, r := range retired {
			fmt.Fprintf(&b, "  %s\t— %s\n", r.Env, r.Why)
		}
		b.WriteString("unset them")
		e.bootErr = errors.New(b.String())
		return nil, e.bootErr
	}

	reg, err := newRegistry(configPath())
	if err != nil {
		e.bootErr = err
		return nil, err
	}

	if err := validateYoloPermissionModeConflict(e.yolo, e.fullArgs); err != nil {
		e.bootErr = err
		return nil, err
	}

	// On human authority, because a command line is a human at a keyboard —
	// and because the posture is human-only precisely so that nothing the
	// model emits can take this path. The registry records the origin as an
	// override, which is what doctor, `manvi flags`, and the WEAKENED list
	// then report.
	if e.yolo {
		if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureYolo); err != nil {
			e.bootErr = err
			return nil, err
		}
	}

	// Boot is over: the config file, the environment, and --yolo have all had
	// their say. Sealing freezes the startup flags, which is what the Startup
	// mutability has always claimed and what nothing enforced — Seal had no
	// production caller at all, so 'fixed once Boot completes' was true only of
	// flags nobody could move anyway. Two of the four are safety flags
	// (policy.hard_rules.enabled, log.model_visible_assert), and both become
	// reachable the moment 'flags set' exists. Sealing here is what keeps
	// "hard rules cannot be switched off mid-run" a fact rather than a comment.
	reg.Seal()
	e.reg = reg
	return reg, nil
}

// PrepareRepo verifies the state directory and runs idempotent repository
// scaffolding for commands that keep state. When dispatchEnv was constructed
// directly by a unit test (lazyBoot == false), this is a no-op.
func (e *dispatchEnv) PrepareRepo() error {
	if !e.lazyBoot {
		return nil
	}
	if e.prepared {
		return e.prepareErr
	}
	e.prepared = true

	reg, err := e.LoadRegistry()
	if err != nil {
		e.prepareErr = err
		return err
	}
	// Before scaffolding, which creates directories and writes files through
	// whatever the state path names: a repository that commits it as a link
	// out of the tree is refused here, by name, not discovered afterwards.
	if err := verifyStateDir(); err != nil {
		e.prepareErr = err
		return err
	}
	report, err := scaffold(reg)
	if err != nil {
		e.prepareErr = err
		return err
	}
	if e.notes != nil {
		for _, line := range report.Lines() {
			_, _ = fmt.Fprintf(e.notes, "manvi: %s\n", line)
		}
	}
	return nil
}

// defaultHelp answers -h/--help for simple commands that do not own a dedicated
// usage block, before lazy config boot or repository scaffolding runs.
func defaultHelp(out io.Writer, cmdName string, args []string) (bool, error) {
	if !helpRequested(args) {
		return false, nil
	}
	if lines := clidocs.FormatCommandUsage(cmdName); lines != "" {
		_, err := fmt.Fprint(out, "usage:\n"+lines)
		return true, err
	}
	return false, nil
}

// commandLifecycle defines the explicit dispatch stages for a CLI subcommand.
// runCommandLifecycle executes these stages in strict order:
//  1. Default -h/--help handling (unless skipDefaultHelp is set).
//  2. validate: parse and validate arguments before loading config or preparing
//     the repository. Returning handled=true stops dispatch cleanly.
//  3. env.LoadRegistry() (unless skipRegistry is set).
//  4. prePrepare: optional read-only checks against loaded config/registries
//     that must succeed before mutating the working tree.
//  5. env.PrepareRepo(): executed only when the command's CommandSpec prepares
//     the repository and stages 1–4 succeeded.
//  6. run: execute the command body.
type commandLifecycle struct {
	skipDefaultHelp bool
	skipRegistry    bool
	validate        func(env *dispatchEnv, cmdName string, args []string) (state any, handled bool, err error)
	prePrepare      func(env *dispatchEnv, reg *flags.Registry, state any) (any, error)
	run             func(env *dispatchEnv, reg *flags.Registry, cmdName string, args []string, state any) error
}

type toolDispatchState struct {
	parsed   toolArgs
	native   *devcouncil.Registry
	pipeline *tools.Registry
}

// cliCommand binds a structured clidocs.CommandSpec to its staged lifecycle
// handler in cmd/manvi so usage text, preparesRepository, subcommand dispatch,
// and generated CLI docs share one canonical command table.
type cliCommand struct {
	spec    clidocs.CommandSpec
	handler *commandLifecycle
}

var cliCommandHandlers = map[string]*commandLifecycle{
	"doctor": {
		validate: func(_ *dispatchEnv, cmdName string, args []string) (any, bool, error) {
			return nil, false, requireNoArgs(cmdName, args)
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, _ any) error {
			// Doctor is strictly read-only: never scaffold .devcouncil or mutate
			// .gitignore. Still check the state directory so a committed symlink
			// is reported as a finding without probing through it.
			stateRefusal := env.stateRefusal
			if env.lazyBoot && stateRefusal == nil {
				stateRefusal = verifyStateDir()
			}
			return doctorWithState(env.ctx, env.out, reg, stateRefusal)
		},
	},
	"gusset-check": {
		validate: func(_ *dispatchEnv, cmdName string, args []string) (any, bool, error) {
			return nil, false, requireNoArgs(cmdName, args)
		},
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, _ []string, _ any) error {
			return gussetCheck(env.out)
		},
	},
	"flags": {
		skipDefaultHelp: true,
		validate: func(env *dispatchEnv, _ string, args []string) (any, bool, error) {
			if helpRequested(args) {
				_, err := fmt.Fprintln(env.out, flagsUsage)
				return nil, true, err
			}
			if len(args) == 0 || args[0] != "set" {
				if _, err := parseShowFlagsArgs(args); err != nil {
					return nil, false, err
				}
			}
			return nil, false, nil
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			_, err := flagsCommand(env.out, reg, args, surfaceShell)
			return err
		},
	},
	"lease": {
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			_, err := parseLeaseArgs(args)
			return nil, false, err
		},
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return lease(env.ctx, env.out, args)
		},
	},
	"check": {
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return withGate(env.ctx, env.out, reg, args, check)
		},
	},
	"allow": {
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			_, err := parseAllowArgs(args)
			return nil, false, err
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return withGate(env.ctx, env.out, reg, args, allow)
		},
	},
	"tools": {
		// Deliberately excluded from defaultHelp: hosts parse stdout, so
		// anything other than --json is refused with nothing written to stdout
		// (TestAdvB25ToolsRefusesLookAlikeAndFormVariants).
		skipDefaultHelp: true,
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return toolsCommand(env.ctx, env.out, reg, args)
		},
	},
	"tool": {
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			parsed, err := parseToolArgs(args)
			if err != nil {
				return nil, false, err
			}
			return parsed, false, nil
		},
		prePrepare: func(env *dispatchEnv, reg *flags.Registry, state any) (any, error) {
			parsed, err := stateOf[toolArgs](state)
			if err != nil {
				return nil, err
			}
			native, pipeline, err := nativeTools(env.ctx, reg)
			if err != nil {
				return nil, err
			}
			if !pipeline.Has(parsed.name) {
				return nil, fmt.Errorf("no native tool %q (see: manvi tools)", parsed.name)
			}
			return toolDispatchState{
				parsed:   parsed,
				native:   native,
				pipeline: pipeline,
			}, nil
		},
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, _ []string, state any) error {
			st, err := stateOf[toolDispatchState](state)
			if err != nil {
				return err
			}
			scrubber := newArmedScrubber(nil)
			notes := env.notes
			if notes == nil {
				notes = os.Stderr
			}
			return runParsedTool(env.ctx, env.out, notes, scrubber, st.native, st.pipeline, st.parsed, true)
		},
	},
	"providers": {
		validate: func(_ *dispatchEnv, cmdName string, args []string) (any, bool, error) {
			return nil, false, requireNoArgs(cmdName, args)
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, _ any) error {
			return showProviders(env.ctx, env.out, reg)
		},
	},
	"agents": {
		validate: func(_ *dispatchEnv, cmdName string, args []string) (any, bool, error) {
			return nil, false, requireNoArgs(cmdName, args)
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, _ any) error {
			return showAgents(env.out, reg)
		},
	},
	"tiers": {
		validate: func(_ *dispatchEnv, cmdName string, args []string) (any, bool, error) {
			return nil, false, requireNoArgs(cmdName, args)
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, _ any) error {
			return showTiers(env.out, reg)
		},
	},
	"budget": {
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return budgetCommand(env.ctx, env.out, args)
		},
	},
	"use": {
		skipDefaultHelp: true,
		skipRegistry:    true,
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return runUseWithLoader(env.out, env.LoadRegistry, args, func() (*flags.Registry, error) { return newRegistry(configPath()) })
		},
	},
	"local": {
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return showLocal(env.ctx, env.out, reg, args)
		},
	},
	"pull": {
		run: func(env *dispatchEnv, _ *flags.Registry, cmdName string, args []string, _ any) error {
			return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
		},
	},
	"push": {
		run: func(env *dispatchEnv, _ *flags.Registry, cmdName string, args []string, _ any) error {
			return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
		},
	},
	"issues": {
		run: func(env *dispatchEnv, _ *flags.Registry, cmdName string, args []string, _ any) error {
			return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
		},
	},
	"reflect": {
		skipDefaultHelp: true,
		validate: func(env *dispatchEnv, _ string, args []string) (any, bool, error) {
			return validateReflectArgs(env, args)
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, state any) error {
			opts, err := stateOf[reflectOptions](state)
			if err != nil {
				return err
			}
			return reflectCommandOpts(env.ctx, env.out, env.notes, reg, opts)
		},
	},
	"watch": {
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			_, err := parseWatchArgs(args)
			return nil, false, err
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return watch(env.ctx, env.out, reg, args)
		},
	},
	"run": {
		skipDefaultHelp: true,
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			opts, err := parseRunArgs(nil, args, os.Stdin)
			if err != nil {
				return nil, false, err
			}
			return opts, false, nil
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, state any) error {
			opts, err := stateOf[runOptions](state)
			if err != nil {
				return err
			}
			if opts.maxSteps == 0 {
				opts.maxSteps = maxSteps(reg)
			}
			return runHeadlessOpts(env.out, env.notes, reg, opts)
		},
	},
	"review": {
		skipDefaultHelp: true,
		skipRegistry:    true,
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return reviewCommandWithEnv(env, args)
		},
	},
	"tui": {
		skipDefaultHelp: true,
		validate: func(env *dispatchEnv, _ string, args []string) (any, bool, error) {
			opts, err := parseTUIArgs(args)
			if err != nil {
				return nil, false, err
			}
			if opts.showHelp {
				_, writeErr := fmt.Fprint(env.out, tuiUsage)
				return nil, true, writeErr
			}
			return opts, false, nil
		},
		run: func(_ *dispatchEnv, reg *flags.Registry, _ string, _ []string, state any) error {
			opts, err := stateOf[tuiOptions](state)
			if err != nil {
				return err
			}
			return runTUIOpts(reg, opts)
		},
	},
	"map": {
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			_, err := parseMapArgs(args)
			return nil, false, err
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return mapCommand(env.ctx, env.out, reg, args)
		},
	},
	"probe": {
		validate: func(_ *dispatchEnv, _ string, args []string) (any, bool, error) {
			_, err := parseProbeArgs(args)
			return nil, false, err
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, args []string, _ any) error {
			return probe(env.ctx, env.out, reg, args)
		},
	},
	"acp": {
		skipDefaultHelp: true,
		validate: func(env *dispatchEnv, _ string, args []string) (any, bool, error) {
			opts, showHelp, err := parseACPArgs(args)
			if err != nil {
				return nil, false, err
			}
			if showHelp {
				_, writeErr := io.WriteString(env.out, acpUsage)
				return nil, true, writeErr
			}
			if !opts.stdio {
				return nil, false, errors.New("manvi acp: only --stdio transport is supported")
			}
			return opts, false, nil
		},
		run: func(env *dispatchEnv, reg *flags.Registry, _ string, _ []string, state any) error {
			opts, err := stateOf[acpOptions](state)
			if err != nil {
				return err
			}
			return acpCommandOpts(os.Stdin, env.out, env.notes, reg, opts)
		},
	},
	"serve": {
		skipDefaultHelp: true,
		skipRegistry:    true,
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return serveCommandRun(env.out, env.notes, env.LoadRegistry, args)
		},
	},
	"logo": {
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return showLogo(env.out, args)
		},
	},
	"logs": {
		// Answered before the registry loads (see run) so it works when the
		// configuration is what is broken; listed here so this registry stays
		// the complete list of commands.
		skipDefaultHelp: true,
		skipRegistry:    true,
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return logsCommand(env.out, args)
		},
	},
	"demo": {
		// No registry: a recording must not depend on, or show, the settings
		// of whoever made it.
		skipDefaultHelp: true,
		skipRegistry:    true,
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return demoCommand(env.ctx, os.Stdin, env.out, env.notes, args)
		},
	},
	"sandbox": {
		skipDefaultHelp: true,
		skipRegistry:    true,
		run: func(env *dispatchEnv, _ *flags.Registry, _ string, args []string, _ any) error {
			return sandboxCommandWithEnv(env, os.Stdin, args)
		},
	},
}

var cliCommands = sync.OnceValue(buildCLICommands)

func buildCLICommands() []cliCommand {
	specs := clidocs.Commands()
	cmds := make([]cliCommand, 0, len(specs))
	for _, spec := range specs {
		cmds = append(cmds, cliCommand{
			spec:    spec,
			handler: cliCommandHandlers[spec.Name],
		})
	}
	return cmds
}

func runCommandLifecycle(env *dispatchEnv, spec clidocs.CommandSpec, h *commandLifecycle, cmdName string, args []string) error {
	if !h.skipDefaultHelp {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
	}

	var state any
	if h.validate != nil {
		var handled bool
		var err error
		state, handled, err = h.validate(env, cmdName, args)
		if handled || err != nil {
			return err
		}
	}

	var reg *flags.Registry
	if !h.skipRegistry {
		var err error
		reg, err = env.LoadRegistry()
		if err != nil {
			return err
		}
	}

	if h.prePrepare != nil {
		var err error
		state, err = h.prePrepare(env, reg, state)
		if err != nil {
			return err
		}
	}

	if spec.Prepare != clidocs.PrepareNever && preparesRepository(env.fullArgs) {
		if err := env.PrepareRepo(); err != nil {
			return err
		}
	}

	return h.run(env, reg, cmdName, args, state)
}

func dispatchTUI(env *dispatchEnv, args []string) error {
	for _, cmd := range cliCommands() {
		if cmd.spec.Name == "tui" && cmd.handler != nil {
			return runCommandLifecycle(env, cmd.spec, cmd.handler, "tui", args)
		}
	}
	return fmt.Errorf("unknown command %q\n\n%s", "tui", usage())
}

func dispatchCommand(env *dispatchEnv, args []string) error {
	for _, cmd := range cliCommands() {
		if cmd.spec.Matches(args[0]) && cmd.handler != nil {
			return runCommandLifecycle(env, cmd.spec, cmd.handler, args[0], args[1:])
		}
	}
	return fmt.Errorf("unknown command %q\n\n%s", args[0], usage())
}

// stateOf is the value a command's validate or prePrepare step handed on. The
// table carries it as any, so a command whose steps disagree about its type is
// reported by name rather than as a panic.
func stateOf[T any](state any) (T, error) {
	v, ok := state.(T)
	if !ok {
		return v, fmt.Errorf("internal error: command state is %T, want %T", state, v)
	}
	return v, nil
}
