package semver

import (
	"fmt"
	"strings"
)

// Constraint evaluates whether a Version satisfies a comparison expression
// such as ">=1.2.0", "<2.0.0", or "^1.2.3".
type Constraint struct {
	op  string
	ref Version
}

// ParseConstraint parses a single comparison constraint.
func ParseConstraint(expr string) (Constraint, error) {
	s := strings.TrimSpace(expr)
	for _, op := range []string{">=", "<=", ">", "<", "^", "="} {
		if strings.HasPrefix(s, op) {
			v, err := Parse(strings.TrimPrefix(s, op))
			if err != nil {
				return Constraint{}, err
			}
			return Constraint{op: op, ref: v}, nil
		}
	}
	v, err := Parse(s)
	if err != nil {
		return Constraint{}, fmt.Errorf("invalid constraint %q: %w", expr, err)
	}
	return Constraint{op: "=", ref: v}, nil
}

// Check reports whether v satisfies c.
func (c Constraint) Check(v Version) bool {
	cmp := Compare(v, c.ref)
	switch c.op {
	case "=":
		return cmp == 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case "^":
		if cmp < 0 {
			return false
		}
		if c.ref.Major > 0 {
			return v.Major == c.ref.Major
		}
		return v.Major == 0 && v.Minor == c.ref.Minor
	default:
		return false
	}
}
