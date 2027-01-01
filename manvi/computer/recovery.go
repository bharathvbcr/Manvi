package computer

import (
	"errors"
	"slices"
)

// nodeMatchesSelector reports whether n, one of nodes, is what s names. It
// applies the rules of the broker's resolver and of Diagnose.
func nodeMatchesSelector(nodes []Node, n Node, s Selector) bool {
	if s.Visual != nil || s.Backend != nil || (s.Name == "" && s.Identifier == "" && len(s.NativePath) == 0) {
		return false
	}
	if s.Role != "" && n.Role != s.Role || s.Name != "" && n.Name != s.Name {
		return false
	}
	if s.Identifier != "" && (n.Identifier == nil || *n.Identifier != s.Identifier) {
		return false
	}
	if len(s.NativePath) > 0 && !slices.Equal(n.Handle.osPath(), s.NativePath) {
		return false
	}
	return s.AncestorName == "" || hasAncestorNamed(nodes, n, s.AncestorName)
}

func hasAncestorNamed(nodes []Node, n Node, name string) bool {
	// The bound ends the walk on a cyclic parent chain.
	for range nodes {
		if n.Parent == nil {
			return false
		}
		i := slices.IndexFunc(nodes, func(p Node) bool { return p.ID == *n.Parent })
		if i < 0 {
			return false
		}
		if n = nodes[i]; n.Name == name {
			return true
		}
	}
	return false
}

func validateRecovery(c Control, o *Observation, enabled, used bool, allowlist ...Selector) (Selector, error) {
	if !enabled || used {
		return Selector{}, errors.New("assisted recovery is disabled or already consumed")
	}
	a := c.Action
	if o == nil || o.ID == "" || c.ObservationID != o.ID || a.ObservationID != o.ID || c.Epoch != o.Epoch || a.ActionID == "" || c.ActionID != a.ActionID {
		return Selector{}, errors.New("assisted recovery requires the current observation and action identity")
	}
	if a.Effect != "read" || (a.Kind != "press" && a.Kind != "click") || a.Text != nil || a.X != nil || a.Y != nil || a.ScrollY != nil || a.Key != "" || len(a.Modifiers) != 0 || a.ApprovalID != "" {
		return Selector{}, errors.New("assisted recovery only permits semantic read-only button input")
	}
	return recoverySelector(*o, a.TargetID, allowlist)
}

// recoverySelector is the selector that lets a recovery press the button id
// without approval: one the host's allowlist has, or Back and Dismiss when it
// has none.
func recoverySelector(o Observation, id string, allowlist []Selector) (Selector, error) {
	i := slices.IndexFunc(o.Nodes, func(n Node) bool { return n.ID == id })
	if i < 0 || !o.Nodes[i].Enabled || o.Nodes[i].Role != "button" {
		return Selector{}, errors.New("recovery target is not an enabled button")
	}
	if len(allowlist) == 0 {
		allowlist = []Selector{{Role: "button", Name: "Back"}, {Role: "button", Name: "Dismiss"}}
	}
	for _, allowed := range allowlist {
		if allowed.Name == "" && allowed.Identifier == "" {
			// The broker refuses the same as a read_only_targets entry: a position
			// in the tree does not say what the button there does.
			continue
		}
		matches := func(n Node) bool {
			return n.Enabled && n.Role == "button" && nodeMatchesSelector(o.Nodes, n, allowed)
		}
		if !matches(o.Nodes[i]) {
			continue
		}
		unique := 0
		for _, n := range o.Nodes {
			if matches(n) {
				unique++
			}
		}
		if unique == 1 {
			return allowed, nil
		}
	}
	return Selector{}, errors.New("recovery target is not a unique button the read-only allowlist permits")
}
