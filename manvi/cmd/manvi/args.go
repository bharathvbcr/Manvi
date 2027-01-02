package main

import (
	"fmt"
	"strings"
)

// globalBoolFlags are the process-wide boolean flags accepted before or after
// a subcommand name (up to the first "--" option terminator).
var globalBoolFlags = []string{
	"--yolo",
	"--allow-unlocked-credentials",
}

// takeGlobalBoolFlag removes every occurrence of flag from args before the
// first "--" option terminator and reports whether one was present. The "--"
// terminator and all subsequent tokens are preserved verbatim.
//
// It returns a fresh slice rather than filtering in place: callers pass
// os.Args[1:], and mutating the process's own argument vector would be a
// surprise nobody reading the call site would expect.
func takeGlobalBoolFlag(args []string, flag string) ([]string, bool) {
	kept := make([]string, 0, len(args))
	found := false
	for i, a := range args {
		if a == "--" {
			kept = append(kept, args[i:]...)
			break
		}
		if a == flag {
			found = true
			continue
		}
		kept = append(kept, a)
	}
	return kept, found
}

// strictFlagSpec describes one CLI option accepted by parseStrictSpecArgs and
// shared with pre-exec option scanners such as scanApproveFD.
type strictFlagSpec struct {
	name       string   // canonical flag name, e.g. "--prompt"
	aliases    []string // optional aliases, e.g. []string{"-p"}
	takesValue bool     // true for value-taking flags, false for boolean flags
	repeatable bool     // true when repeated values accumulate in multiValues
}

func indexStrictFlagSpecs(specs []strictFlagSpec) map[string]strictFlagSpec {
	byFlag := make(map[string]strictFlagSpec, len(specs))
	for _, spec := range specs {
		byFlag[spec.name] = spec
		for _, alias := range spec.aliases {
			byFlag[alias] = spec
		}
	}
	return byFlag
}

// parsedArgs holds the result of strict CLI argument parsing for a subcommand.
type parsedArgs struct {
	bools       map[string]bool
	values      map[string]string
	multiValues map[string][]string
	counts      map[string]int
	positional  []string
}

func commandInvocation(cmd string, from surface) string {
	if from == surfaceSession {
		return "/" + cmd
	}
	return "manvi " + cmd
}

func helpPointer(cmd string, from surface) string {
	return "(see: " + commandInvocation(cmd, from) + " --help)"
}

// parseStrictSpecArgs validates and parses args for cmd against specs. It
// supports flag aliases, repeatable value flags, inline "--flag=value" syntax,
// and "--" as the option terminator: tokens after "--" are recorded verbatim
// as positional arguments. Any unknown option or missing flag value returns an
// error naming the offending token and referencing "manvi <cmd> --help".
func parseStrictSpecArgs(cmd string, args []string, specs []strictFlagSpec) (parsedArgs, error) {
	return parseStrictSpecArgsForSurface(cmd, args, specs, surfaceShell)
}

// parseStrictSpecArgsForSurface is parseStrictSpecArgs with surface-aware help
// pointers ("/<cmd> --help" for surfaceSession, "manvi <cmd> --help" for
// surfaceShell).
func parseStrictSpecArgsForSurface(cmd string, args []string, specs []strictFlagSpec, from surface) (parsedArgs, error) {
	byFlag := indexStrictFlagSpecs(specs)
	res := parsedArgs{
		bools:       make(map[string]bool),
		values:      make(map[string]string),
		multiValues: make(map[string][]string),
		counts:      make(map[string]int),
	}
	rest := args
	for len(rest) > 0 {
		arg := rest[0]
		rest = rest[1:]
		if arg == "--" {
			res.positional = append(res.positional, rest...)
			break
		}
		if spec, ok := byFlag[arg]; ok {
			if !spec.takesValue {
				res.bools[spec.name] = true
				res.counts[spec.name]++
				continue
			}
			if len(rest) == 0 || rest[0] == "" || rest[0] == "--" {
				return parsedArgs{}, fmt.Errorf("option %q requires a value %s", arg, helpPointer(cmd, from))
			}
			val := rest[0]
			rest = rest[1:]
			res.values[spec.name] = val
			res.counts[spec.name]++
			if spec.repeatable {
				res.multiValues[spec.name] = append(res.multiValues[spec.name], val)
			}
			continue
		}
		if name, val, hasEq := strings.Cut(arg, "="); hasEq {
			if spec, ok := byFlag[name]; ok && spec.takesValue {
				if val == "" {
					return parsedArgs{}, fmt.Errorf("option %q requires a value %s", name, helpPointer(cmd, from))
				}
				res.values[spec.name] = val
				res.counts[spec.name]++
				if spec.repeatable {
					res.multiValues[spec.name] = append(res.multiValues[spec.name], val)
				}
				continue
			}
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			return parsedArgs{}, unknownOptionErrorForSurface(cmd, arg, from)
		}
		res.positional = append(res.positional, arg)
	}
	return res, nil
}

// scanStrictFlagValues scans args using specs for all non-empty values passed
// to the canonical target flag before the first "--" option terminator. Unlike
// parseStrictSpecArgs, it tolerates unknown flags and missing values so
// pre-exec scanners can inspect a single flag without pre-empting full
// argument validation.
func scanStrictFlagValues(args []string, specs []strictFlagSpec, target string) []string {
	byFlag := indexStrictFlagSpecs(specs)
	var found []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if spec, ok := byFlag[arg]; ok {
			if spec.takesValue {
				if i+1 >= len(args) || args[i+1] == "--" {
					continue
				}
				i++
				if spec.name == target && args[i] != "" {
					found = append(found, args[i])
				}
			}
			continue
		}
		if name, val, hasEq := strings.Cut(arg, "="); hasEq {
			if spec, ok := byFlag[name]; ok && spec.takesValue {
				if spec.name == target && val != "" {
					found = append(found, val)
				}
			}
		}
	}
	return found
}

// parseStrictArgs validates and parses args for cmd against the explicitly
// allowed boolean flags (e.g. "--json", "--all") and value flags (e.g. "--ttl",
// "--model"). It respects "--" as the option terminator: tokens after "--" are
// recorded verbatim as positional arguments. Any unknown option or missing flag
// value returns an error naming the offending token and referencing
// "manvi <cmd> --help".
func parseStrictArgs(cmd string, args []string, boolFlags []string, valueFlags []string) (parsedArgs, error) {
	return parseStrictArgsForSurface(cmd, args, boolFlags, valueFlags, surfaceShell)
}

func parseStrictArgsForSurface(cmd string, args []string, boolFlags []string, valueFlags []string, from surface) (parsedArgs, error) {
	specs := make([]strictFlagSpec, 0, len(boolFlags)+len(valueFlags))
	for _, f := range boolFlags {
		specs = append(specs, strictFlagSpec{name: f})
	}
	for _, f := range valueFlags {
		specs = append(specs, strictFlagSpec{name: f, takesValue: true})
	}
	return parseStrictSpecArgsForSurface(cmd, args, specs, from)
}

func unknownOptionError(cmd, opt string) error {
	return unknownOptionErrorForSurface(cmd, opt, surfaceShell)
}

func unknownOptionErrorForSurface(cmd, opt string, from surface) error {
	return fmt.Errorf("unknown option %q %s", opt, helpPointer(cmd, from))
}

func unexpectedArgError(cmd, arg string) error {
	return unexpectedArgErrorForSurface(cmd, arg, surfaceShell)
}

func unexpectedArgErrorForSurface(cmd, arg string, from surface) error {
	return fmt.Errorf("unexpected argument %q %s", arg, helpPointer(cmd, from))
}

// requireNoArgs rejects any flag or positional argument for commands that take
// no arguments (respecting "--" as an empty option terminator).
func requireNoArgs(cmd string, args []string) error {
	return requireNoArgsForSurface(cmd, args, surfaceShell)
}

func requireNoArgsForSurface(cmd string, args []string, from surface) error {
	parsed, err := parseStrictArgsForSurface(cmd, args, nil, nil, from)
	if err != nil {
		return err
	}
	if len(parsed.positional) > 0 {
		return unexpectedArgErrorForSurface(cmd, parsed.positional[0], from)
	}
	return nil
}
