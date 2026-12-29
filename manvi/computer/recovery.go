package computer

import (
	"errors"
	"slices"
)

func nodeMatchesSelector(n Node, s Selector) bool {
	if s.Visual != nil {
		return false
	}
	if s.Role != "" && n.Role != s.Role {
		return false
	}
	if s.Name != "" && n.Name != s.Name {
		return false
	}
	if s.Identifier != "" && (n.Identifier == nil || *n.Identifier != s.Identifier) {
		return false
	}
	if len(s.NativePath) > 0 && !slices.Equal(n.NativePath, s.NativePath) {
		return false
	}
	return s.Name != "" || s.Identifier != "" || len(s.NativePath) > 0
}

func validateRecovery(c Control, o *Observation, enabled, used bool, allowlist ...Selector) (Selector, error) {
	if !enabled || used {
		return Selector{}, errors.New("assisted recovery is disabled or already consumed")
	}
	a := c.Action
	if o == nil || o.ID == "" || c.ObservationID != o.ID || a.ObservationID != o.ID || c.Epoch != o.Epoch || a.ActionID == "" || c.ActionID != a.ActionID {
		return Selector{}, errors.New("assisted recovery requires the current observation and action identity")
	}
	if a.Effect != "read" || (a.Kind != "press" && a.Kind != "click") || a.Text != nil || a.X != nil || a.Y != nil || a.ScrollY != nil || a.ApprovalID != "" {
		return Selector{}, errors.New("assisted recovery only permits semantic read-only button input")
	}
	var target *Node
	for i := range o.Nodes {
		if o.Nodes[i].ID == a.TargetID {
			target = &o.Nodes[i]
			break
		}
	}
	if target == nil || !target.Enabled {
		return Selector{}, errors.New("assisted recovery target is missing or disabled")
	}
	if len(allowlist) > 0 {
		for _, allowed := range allowlist {
			if allowed.Role != "" && allowed.Role != "button" {
				continue
			}
			if target.Role != "button" {
				continue
			}
			if !nodeMatchesSelector(*target, allowed) {
				continue
			}
			// Require the allowed selector to match uniquely in the current observation.
			matches := 0
			for _, n := range o.Nodes {
				if n.Enabled && nodeMatchesSelector(n, allowed) {
					matches++
				}
			}
			if matches == 1 {
				return allowed, nil
			}
		}
		return Selector{}, errors.New("assisted recovery target is not a unique enabled policy read-only button")
	}
	if target.Role == "button" && (target.Name == "Back" || target.Name == "Dismiss") {
		return Selector{Role: "button", Name: target.Name}, nil
	}
	return Selector{}, errors.New("assisted recovery target is not an enabled Back/Dismiss button")
}
