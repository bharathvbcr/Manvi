package clidocs

import (
	"fmt"
	"strings"
)

// ParsedArgs holds the validated sub-verb, parsed flag values, and positional
// arguments produced by ParseArgs.
type ParsedArgs struct {
	// Subcommand is the matched sub-verb name when CommandSpec.Subcommands is
	// non-empty, or "" for a bare invocation or a command without subcommands.
	Subcommand string
	// BoolFlags records boolean flags that were present, keyed by canonical
	// CLIFlagSpec.Name (without leading dashes).
	BoolFlags map[string]bool
	// StringFlags records value flags that were present, keyed by canonical
	// CLIFlagSpec.Name (without leading dashes). When a flag is repeated, the
	// last value wins.
	StringFlags map[string]string
	// Positional holds the non-flag positional arguments in order, with the
	// "--" option terminator stripped.
	Positional []string
}

// Bool reports whether the named boolean flag (canonical name without leading
// dashes) was supplied.
func (p ParsedArgs) Bool(name string) bool {
	return p.BoolFlags[name]
}

// String returns the value supplied for the named value flag (canonical name
// without leading dashes), or "" if absent.
func (p ParsedArgs) String(name string) string {
	return p.StringFlags[name]
}

// ParseArgs strictly validates args against spec's declarative flag, sub-verb,
// and positional-arity metadata. It respects the "--" option terminator and
// returns a uniform error referencing `manvi <command> --help` on any unknown
// flag, missing flag value, unexpected flag value, unknown subcommand, or
// out-of-range positional argument count.
func ParseArgs(spec CommandSpec, args []string) (ParsedArgs, error) {
	helpHint := fmt.Sprintf("(see: manvi %s --help)", spec.Name)

	flagSpecs := spec.CLIFlags
	minPos := spec.MinPositional
	maxPos := spec.MaxPositional
	usageLine := spec.Usage
	rest := args
	var subcommand string

	if len(spec.Subcommands) > 0 {
		subNames := make([]string, 0, len(spec.Subcommands))
		for _, s := range spec.Subcommands {
			subNames = append(subNames, s.Name)
		}
		if len(args) == 0 {
			if !spec.AllowBare {
				return ParsedArgs{}, fmt.Errorf("%s needs a subcommand: %s %s",
					spec.Name, strings.Join(subNames, ", "), helpHint)
			}
		} else {
			matched := false
			for _, sub := range spec.Subcommands {
				if args[0] == sub.Name {
					subcommand = sub.Name
					flagSpecs = sub.CLIFlags
					minPos = sub.MinPositional
					maxPos = sub.MaxPositional
					usageLine = sub.Usage
					rest = args[1:]
					matched = true
					break
				}
			}
			if !matched {
				if !spec.AllowBare {
					if isFlagToken(args[0]) {
						flagPart, _, _ := strings.Cut(args[0], "=")
						return ParsedArgs{}, fmt.Errorf("unknown flag %q %s", flagPart, helpHint)
					}
					return ParsedArgs{}, fmt.Errorf("unknown %s subcommand %q (%s) %s",
						spec.Name, args[0], strings.Join(subNames, ", "), helpHint)
				}
				if !isFlagToken(args[0]) && args[0] != "--" && spec.MaxPositional == 0 {
					return ParsedArgs{}, fmt.Errorf("unknown %s subcommand %q (%s) %s",
						spec.Name, args[0], strings.Join(subNames, ", "), helpHint)
				}
			}
		}
	}

	lookup := make(map[string]CLIFlagSpec, len(flagSpecs)*2)
	for _, fl := range flagSpecs {
		lookup[fl.Flag()] = fl
		for i := range fl.Aliases {
			lookup[fl.AliasFlag(i)] = fl
		}
	}

	parsed := ParsedArgs{
		Subcommand: subcommand,
	}

	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--" {
			parsed.Positional = append(parsed.Positional, rest[i+1:]...)
			break
		}
		if isFlagToken(arg) {
			flagPart, eqVal, hasEq := strings.Cut(arg, "=")
			fl, ok := lookup[flagPart]
			if !ok {
				return ParsedArgs{}, fmt.Errorf("unknown flag %q %s", flagPart, helpHint)
			}
			if fl.Value == "" {
				if hasEq {
					return ParsedArgs{}, fmt.Errorf("flag %s does not take a value %s", flagPart, helpHint)
				}
				if parsed.BoolFlags == nil {
					parsed.BoolFlags = make(map[string]bool)
				}
				parsed.BoolFlags[fl.Name] = true
				continue
			}
			if hasEq {
				if parsed.StringFlags == nil {
					parsed.StringFlags = make(map[string]string)
				}
				parsed.StringFlags[fl.Name] = eqVal
				continue
			}
			if i+1 >= len(rest) || rest[i+1] == "--" {
				return ParsedArgs{}, fmt.Errorf("flag %s requires a value %s", flagPart, helpHint)
			}
			i++
			if parsed.StringFlags == nil {
				parsed.StringFlags = make(map[string]string)
			}
			parsed.StringFlags[fl.Name] = rest[i]
			continue
		}
		parsed.Positional = append(parsed.Positional, arg)
	}

	if len(parsed.Positional) < minPos {
		if usageLine != "" {
			return ParsedArgs{}, fmt.Errorf("usage: %s %s", usageLine, helpHint)
		}
		return ParsedArgs{}, fmt.Errorf("missing required argument %s", helpHint)
	}
	if maxPos >= 0 && len(parsed.Positional) > maxPos {
		if usageLine != "" {
			return ParsedArgs{}, fmt.Errorf("unexpected argument %q\nusage: %s %s", parsed.Positional[maxPos], usageLine, helpHint)
		}
		return ParsedArgs{}, fmt.Errorf("unexpected argument %q %s", parsed.Positional[maxPos], helpHint)
	}

	return parsed, nil
}

func isFlagToken(arg string) bool {
	return len(arg) > 1 && arg[0] == '-'
}
