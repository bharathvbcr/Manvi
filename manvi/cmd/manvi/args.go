package main

import (
	"fmt"
	"slices"
	"strings"
)

// parsedArgs holds the result of strict CLI argument parsing for a subcommand.
type parsedArgs struct {
	bools      map[string]bool
	values     map[string]string
	positional []string
}

// parseStrictArgs validates and parses args for cmd against the explicitly
// allowed boolean flags (e.g. "--json", "--all") and value flags (e.g. "--ttl",
// "--model"). It respects "--" as the option terminator: tokens after "--" are
// recorded verbatim as positional arguments. Any unknown option or missing flag
// value returns an error naming the offending token and referencing
// "manvi <cmd> --help".
func parseStrictArgs(cmd string, args []string, boolFlags []string, valueFlags []string) (parsedArgs, error) {
	res := parsedArgs{
		bools:  make(map[string]bool, len(boolFlags)),
		values: make(map[string]string, len(valueFlags)),
	}
	rest := args
	for len(rest) > 0 {
		arg := rest[0]
		rest = rest[1:]
		if arg == "--" {
			res.positional = append(res.positional, rest...)
			break
		}
		if slices.Contains(boolFlags, arg) {
			res.bools[arg] = true
			continue
		}
		if slices.Contains(valueFlags, arg) {
			if len(rest) == 0 || rest[0] == "" || rest[0] == "--" {
				return parsedArgs{}, fmt.Errorf("option %q requires a value (see: manvi %s --help)", arg, cmd)
			}
			res.values[arg] = rest[0]
			rest = rest[1:]
			continue
		}
		if name, val, hasEq := strings.Cut(arg, "="); hasEq && slices.Contains(valueFlags, name) {
			if val == "" {
				return parsedArgs{}, fmt.Errorf("option %q requires a value (see: manvi %s --help)", name, cmd)
			}
			res.values[name] = val
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			return parsedArgs{}, unknownOptionError(cmd, arg)
		}
		res.positional = append(res.positional, arg)
	}
	return res, nil
}

func unknownOptionError(cmd, opt string) error {
	return fmt.Errorf("unknown option %q (see: manvi %s --help)", opt, cmd)
}

func unexpectedArgError(cmd, arg string) error {
	return fmt.Errorf("unexpected argument %q (see: manvi %s --help)", arg, cmd)
}

// requireNoArgs rejects any flag or positional argument for commands that take
// no arguments (respecting "--" as an empty option terminator).
func requireNoArgs(cmd string, args []string) error {
	parsed, err := parseStrictArgs(cmd, args, nil, nil)
	if err != nil {
		return err
	}
	if len(parsed.positional) > 0 {
		return unexpectedArgError(cmd, parsed.positional[0])
	}
	return nil
}
