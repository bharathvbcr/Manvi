package main

import (
	"context"
	"fmt"
	"io"
	"os"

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
}

// helpResolver inspects subcommand arguments (excluding the subcommand name)
// before environment validation, config loading, or repository scaffolding.
//
// Return values:
//   - (true, nil):  help was printed to out; caller should return nil.
//   - (true, err):  a pre-help argument error occurred; caller should return err.
//   - (false, nil): not a help request; continue normal startup and dispatch.
type helpResolver func(out io.Writer, args []string) (handled bool, err error)

// cliCommand binds a structured clidocs.CommandSpec to its execution handler
// in cmd/manvi so usage text, preparesRepository, subcommand dispatch, and
// generated CLI docs share one canonical command table.
type cliCommand struct {
	spec clidocs.CommandSpec
	run  func(env *dispatchEnv, cmdName string, args []string) error
	help helpResolver
}

var cliCommandHandlers = map[string]func(env *dispatchEnv, cmdName string, args []string) error{
	"doctor": func(env *dispatchEnv, _ string, _ []string) error {
		return doctorWithState(env.ctx, env.out, env.reg, env.stateRefusal)
	},
	"gusset-check": func(env *dispatchEnv, _ string, _ []string) error {
		return gussetCheck(env.out)
	},
	"flags": func(env *dispatchEnv, _ string, args []string) error {
		_, err := flagsCommand(env.out, env.reg, args, surfaceShell)
		return err
	},
	"lease": func(env *dispatchEnv, _ string, args []string) error {
		return lease(env.ctx, env.out, args)
	},
	"check": func(env *dispatchEnv, _ string, args []string) error {
		return withGate(env.ctx, env.out, env.reg, args, check)
	},
	"allow": func(env *dispatchEnv, _ string, args []string) error {
		return withGate(env.ctx, env.out, env.reg, args, allow)
	},
	"tools": func(env *dispatchEnv, _ string, args []string) error {
		return toolsCommand(env.out, env.reg, args)
	},
	"tool": func(env *dispatchEnv, _ string, args []string) error {
		native, pipeline, err := nativeTools(env.reg)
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
	"providers": func(env *dispatchEnv, _ string, _ []string) error {
		return showProviders(env.ctx, env.out, env.reg)
	},
	"agents": func(env *dispatchEnv, _ string, _ []string) error {
		return showAgents(env.out, env.reg)
	},
	"tiers": func(env *dispatchEnv, _ string, _ []string) error {
		return showTiers(env.out, env.reg)
	},
	"budget": func(env *dispatchEnv, _ string, args []string) error {
		return budgetCommand(env.ctx, env.out, args)
	},
	"use": func(env *dispatchEnv, _ string, args []string) error {
		return runUse(env.out, env.reg, args, func() (*flags.Registry, error) { return newRegistry(configPath()) })
	},
	"local": func(env *dispatchEnv, _ string, args []string) error {
		return showLocal(env.ctx, env.out, env.reg, args)
	},
	"pull": func(env *dispatchEnv, cmdName string, args []string) error {
		return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
	},
	"push": func(env *dispatchEnv, cmdName string, args []string) error {
		return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
	},
	"issues": func(env *dispatchEnv, cmdName string, args []string) error {
		return runQuickAction(env.ctx, env.out, projectRoot(), cmdName, args, osQuickCommandRunner{})
	},
	"reflect": func(env *dispatchEnv, _ string, args []string) error {
		return reflectCommand(env.ctx, env.out, env.notes, env.reg, args)
	},
	"watch": func(env *dispatchEnv, _ string, args []string) error {
		return watch(env.out, env.reg, args)
	},
	"run": func(env *dispatchEnv, _ string, args []string) error {
		return runHeadless(env.out, env.notes, env.reg, args)
	},
	"review": func(env *dispatchEnv, _ string, args []string) error {
		return reviewCommand(env.ctx, env.out, env.notes, env.reg, args)
	},
	"tui": func(env *dispatchEnv, _ string, args []string) error {
		return runTUI(env.reg, args)
	},
	"map": func(env *dispatchEnv, _ string, args []string) error {
		return mapCommand(env.ctx, env.out, env.reg, args)
	},
	"probe": func(env *dispatchEnv, _ string, args []string) error {
		return probe(env.ctx, env.out, env.reg, args)
	},
	"acp": func(env *dispatchEnv, _ string, args []string) error {
		return acpCommand(os.Stdin, env.out, env.notes, env.reg, args)
	},
	"serve": func(env *dispatchEnv, _ string, args []string) error {
		return serveCommandNotes(env.out, env.notes, env.reg, args)
	},
	"logo": func(env *dispatchEnv, _ string, args []string) error {
		return showLogo(env.out, args)
	},
	"logs": func(env *dispatchEnv, _ string, args []string) error {
		// Answered before the registry loads (see run) so it works when the
		// configuration is what is broken; listed here so this registry stays
		// the complete list of commands.
		return logsCommand(env.out, args)
	},
	"sandbox": func(env *dispatchEnv, _ string, args []string) error {
		return sandboxCommand(env.ctx, os.Stdin, env.out, env.notes, args)
	},
}

// cliCommandHelpResolvers overrides pre-config help resolution for commands
// that own dedicated usage text, custom flag-order validation, or opt out of
// pre-dispatch help. Commands absent from this map receive defaultHelpResolver.
var cliCommandHelpResolvers = map[string]helpResolver{
	"review":  staticHelpResolver(reviewUsage),
	"logs":    staticHelpWordResolver(logsUsage),
	"acp":     staticHelpResolver(acpUsage),
	"run":     resolveRunHelp,
	"reflect": staticHelpResolver(reflectUsage),
	"serve":   staticHelpWordResolver(serveUsage),
	"use":     resolveUseHelp,
	"sandbox": resolveSandboxHelp,
	"tui":     resolveTUIHelp,
	// `tools` stdout is parsed by hosts, so anything other than `--json` is
	// refused with nothing written (TestAdvB25ToolsRefusesLookAlikeAndFormVariants).
	"tools": nil,
}

func staticHelpResolver(text string) helpResolver {
	return func(out io.Writer, args []string) (bool, error) {
		if !helpRequested(args) {
			return false, nil
		}
		_, err := fmt.Fprint(out, text)
		return true, err
	}
}

func staticHelpWordResolver(text string) helpResolver {
	return func(out io.Writer, args []string) (bool, error) {
		if !helpRequestedOrWord(args) {
			return false, nil
		}
		_, err := fmt.Fprint(out, text)
		return true, err
	}
}

func helpRequestedOrWord(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "--help", "help":
			return true
		}
	}
	return false
}

func resolveUseHelp(out io.Writer, args []string) (bool, error) {
	if !helpRequested(args) && !(len(args) == 1 && args[0] == "help") {
		return false, nil
	}
	_, err := fmt.Fprintln(out, useUsage)
	return true, err
}

func defaultHelpResolver(spec clidocs.CommandSpec) helpResolver {
	return func(out io.Writer, args []string) (bool, error) {
		if !helpRequested(args) {
			return false, nil
		}
		if lines := clidocs.FormatCommandUsage(spec.Name); lines != "" {
			_, err := fmt.Fprint(out, "usage:\n"+lines)
			return true, err
		}
		return false, nil
	}
}

var cliCommands = buildCLICommands()

func buildCLICommands() []cliCommand {
	specs := clidocs.Commands()
	cmds := make([]cliCommand, 0, len(specs))
	for _, spec := range specs {
		resolver, ok := cliCommandHelpResolvers[spec.Name]
		if !ok {
			resolver = defaultHelpResolver(spec)
		}
		cmds = append(cmds, cliCommand{
			spec: spec,
			run:  cliCommandHandlers[spec.Name],
			help: resolver,
		})
	}
	return cmds
}

func resolveCommandHelp(out io.Writer, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	if isLeadingTUIFlag(args[0]) {
		return resolveTUIHelp(out, args)
	}
	if len(args) < 2 {
		return false, nil
	}
	for _, cmd := range cliCommands {
		if cmd.spec.Matches(args[0]) {
			if cmd.help == nil {
				return false, nil
			}
			return cmd.help(out, args[1:])
		}
	}
	return false, nil
}

func dispatchCommand(env *dispatchEnv, args []string) error {
	for _, cmd := range cliCommands {
		if cmd.spec.Matches(args[0]) && cmd.run != nil {
			return cmd.run(env, args[0], args[1:])
		}
	}
	return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
}
