package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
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

// cliCommand binds a structured clidocs.CommandSpec to its execution handler
// in cmd/manvi so usage text, preparesRepository, subcommand dispatch, and
// generated CLI docs share one canonical command table.
type cliCommand struct {
	spec clidocs.CommandSpec
	run  func(env *dispatchEnv, cmdName string, args []string) error
}

var cliCommandHandlers = map[string]func(env *dispatchEnv, cmdName string, args []string) error{
	"doctor": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if err := requireNoArgs(cmdName, args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		// Doctor is strictly read-only: never scaffold .devcouncil or mutate
		// .gitignore. Still check the state directory so a committed symlink
		// is reported as a finding without probing through it.
		stateRefusal := env.stateRefusal
		if env.lazyBoot && stateRefusal == nil {
			stateRefusal = verifyStateDir()
		}
		return doctorWithState(env.ctx, env.out, reg, stateRefusal)
	},
	"gusset-check": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if err := requireNoArgs(cmdName, args); err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		return gussetCheck(env.out)
	},
	"flags": func(env *dispatchEnv, _ string, args []string) error {
		if helpRequested(args) {
			_, err := fmt.Fprintln(env.out, flagsUsage)
			return err
		}
		if len(args) == 0 || args[0] != "set" {
			if _, err := parseShowFlagsArgs(args); err != nil {
				return err
			}
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		_, err = flagsCommand(env.out, reg, args, surfaceShell)
		return err
	},
	"lease": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := parseLeaseArgs(args); err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		if preparesRepository(env.fullArgs) {
			if err := env.PrepareRepo(); err != nil {
				return err
			}
		}
		return lease(env.ctx, env.out, args)
	},
	"check": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return withGate(env.ctx, env.out, reg, args, check)
	},
	"allow": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		if preparesRepository(env.fullArgs) {
			if err := env.PrepareRepo(); err != nil {
				return err
			}
		}
		return withGate(env.ctx, env.out, reg, args, allow)
	},
	"tools": func(env *dispatchEnv, _ string, args []string) error {
		// Deliberately excluded from defaultHelp: hosts parse stdout, so
		// anything other than --json is refused with nothing written to stdout
		// (TestAdvB25ToolsRefusesLookAlikeAndFormVariants).
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return toolsCommand(env.out, reg, args)
	},
	"tool": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		if preparesRepository(env.fullArgs) {
			if err := env.PrepareRepo(); err != nil {
				return err
			}
		}
		native, pipeline, err := nativeTools(reg)
		if err != nil {
			return err
		}
		scrubber := newArmedScrubber(nil)
		notes := env.notes
		if notes == nil {
			notes = os.Stderr
		}
		return callCLITool(env.ctx, env.out, notes, scrubber, native, pipeline, args)
	},
	"providers": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if err := requireNoArgs(cmdName, args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return showProviders(env.ctx, env.out, reg)
	},
	"agents": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if err := requireNoArgs(cmdName, args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return showAgents(env.out, reg)
	},
	"tiers": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if err := requireNoArgs(cmdName, args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return showTiers(env.out, reg)
	},
	"budget": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		return budgetCommand(env.ctx, env.out, args)
	},
	"use": func(env *dispatchEnv, _ string, args []string) error {
		return runUseWithLoader(env.out, env.LoadRegistry, args, func() (*flags.Registry, error) { return newRegistry(configPath()) })
	},
	"local": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return showLocal(env.ctx, env.out, reg, args)
	},
	"pull": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
	},
	"push": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
	},
	"issues": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
	},
	"reflect": func(env *dispatchEnv, _ string, args []string) error {
		return reflectCommandWithEnv(env, args)
	},
	"watch": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := parseWatchArgs(args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		if err := env.PrepareRepo(); err != nil {
			return err
		}
		return watch(env.out, reg, args)
	},
	"run": func(env *dispatchEnv, _ string, args []string) error {
		return runHeadlessWithEnv(env, args)
	},
	"review": func(env *dispatchEnv, _ string, args []string) error {
		return reviewCommandWithEnv(env, args)
	},
	"tui": func(env *dispatchEnv, _ string, args []string) error {
		return runTUIWithEnv(env, args)
	},
	"map": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := parseMapArgs(args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		if preparesRepository(env.fullArgs) {
			if err := env.PrepareRepo(); err != nil {
				return err
			}
		}
		return mapCommand(env.ctx, env.out, reg, args)
	},
	"probe": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := parseProbeArgs(args); err != nil {
			return err
		}
		reg, err := env.LoadRegistry()
		if err != nil {
			return err
		}
		return probe(env.ctx, env.out, reg, args)
	},
	"acp": func(env *dispatchEnv, _ string, args []string) error {
		return acpCommandWithEnv(env, os.Stdin, args)
	},
	"serve": func(env *dispatchEnv, _ string, args []string) error {
		return serveCommandRun(env.out, env.notes, env.LoadRegistry, args)
	},
	"logo": func(env *dispatchEnv, cmdName string, args []string) error {
		if handled, err := defaultHelp(env.out, cmdName, args); handled || err != nil {
			return err
		}
		if _, err := env.LoadRegistry(); err != nil {
			return err
		}
		return showLogo(env.out, args)
	},
	"logs": func(env *dispatchEnv, _ string, args []string) error {
		// Answered before the registry loads (see run) so it works when the
		// configuration is what is broken; listed here so this registry stays
		// the complete list of commands.
		return logsCommand(env.out, args)
	},
	"sandbox": func(env *dispatchEnv, _ string, args []string) error {
		return sandboxCommandWithEnv(env, os.Stdin, args)
	},
}

var cliCommands = buildCLICommands()

func buildCLICommands() []cliCommand {
	specs := clidocs.Commands()
	cmds := make([]cliCommand, 0, len(specs))
	for _, spec := range specs {
		cmds = append(cmds, cliCommand{
			spec: spec,
			run:  cliCommandHandlers[spec.Name],
		})
	}
	return cmds
}

func dispatchCommand(env *dispatchEnv, args []string) error {
	for _, cmd := range cliCommands {
		if cmd.spec.Matches(args[0]) && cmd.run != nil {
			return cmd.run(env, args[0], args[1:])
		}
	}
	return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
}
