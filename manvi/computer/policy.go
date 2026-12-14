package computer

import (
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	maxReadOnlyTargets   = 64
	maxSelectorDepth     = 40
	maxSelectorTextBytes = 8192
)

type semanticSelectorKey struct {
	Role         string
	Name         string
	Identifier   string
	AncestorName string
}

func semanticKey(s Selector) semanticSelectorKey {
	return semanticSelectorKey{
		Role:         s.Role,
		Name:         s.Name,
		Identifier:   s.Identifier,
		AncestorName: s.AncestorName,
	}
}

func isActingStepKind(kind string) bool {
	switch kind {
	case "press", "click", "set_value", "type_text", "scroll":
		return true
	default:
		return false
	}
}

func validSemanticSelector(s Selector) bool {
	if s.Visual != nil {
		return false
	}
	if s.Name == "" && s.Identifier == "" {
		return false
	}
	for _, field := range []string{s.Role, s.Name, s.Identifier, s.AncestorName} {
		if field == "" {
			continue
		}
		if strings.TrimSpace(field) == "" || len(field) > maxSelectorTextBytes || strings.ContainsRune(field, '\x00') {
			return false
		}
	}
	return true
}

// ReadOnlyTargets builds the canonical deduplicated semantic read-only target
// allowlist for a compiled workflow program. It collects every locator ladder
// rung from read-effect acting steps and workflow recoveries, optionally adds
// the assisted Back/Dismiss recovery buttons when assisted is true, rejects
// visual targets, and enforces the native broker's 64-selector cap.
func ReadOnlyTargets(p *workflow.Program, assisted bool) ([]Selector, error) {
	if p == nil {
		return nil, errors.New("program required")
	}
	spec := p.Capability()
	out := make([]Selector, 0)
	seen := make(map[semanticSelectorKey]struct{})

	addSelector := func(targetName string, sel Selector) error {
		if sel.Visual != nil {
			return fmt.Errorf("read-only target %q cannot use a visual selector", targetName)
		}
		if !validSemanticSelector(sel) {
			return fmt.Errorf("read-only target %q has an invalid semantic selector", targetName)
		}
		key := semanticKey(sel)
		if _, dup := seen[key]; dup {
			return nil
		}
		if len(out) >= maxReadOnlyTargets {
			return fmt.Errorf("workflow exceeds the %d read-only target selector limit", maxReadOnlyTargets)
		}
		seen[key] = struct{}{}
		out = append(out, Selector{
			Role:         sel.Role,
			Name:         sel.Name,
			Identifier:   sel.Identifier,
			AncestorName: sel.AncestorName,
		})
		return nil
	}

	addTarget := func(targetName string) error {
		target, ok := spec.Targets[targetName]
		if !ok {
			return fmt.Errorf("read-only target %q is not defined in workflow", targetName)
		}
		for _, rung := range target.Ladder() {
			if err := addSelector(targetName, selectorFrom(rung)); err != nil {
				return err
			}
		}
		return nil
	}

	for _, step := range spec.Steps {
		if step.Effect != "read" || !isActingStepKind(step.Kind) {
			continue
		}
		if err := addTarget(step.Target); err != nil {
			return nil, err
		}
	}
	for _, rec := range spec.Recoveries {
		if err := addTarget(rec.Action.Target); err != nil {
			return nil, err
		}
	}
	if assisted {
		for _, name := range []string{"Back", "Dismiss"} {
			if err := addSelector("assisted:"+name, Selector{Role: "button", Name: name}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func validateSessionReadOnlyTargets(p *workflow.Program, s Session) error {
	if s.ReadOnlyTargets == nil {
		return nil
	}
	required, err := ReadOnlyTargets(p, false)
	if err != nil {
		return err
	}
	if len(required) == 0 {
		return nil
	}
	allowed := make(map[semanticSelectorKey]struct{}, len(s.ReadOnlyTargets))
	for _, sel := range s.ReadOnlyTargets {
		if !validSemanticSelector(sel) {
			continue
		}
		allowed[semanticKey(sel)] = struct{}{}
	}
	for _, req := range required {
		if _, ok := allowed[semanticKey(req)]; !ok {
			return fmt.Errorf("session read_only_targets does not cover workflow read-effect target %s", describeSelector(req))
		}
	}
	return nil
}

func cloneReadOnlyTargets(values []Selector) []Selector {
	if values == nil {
		return nil
	}
	if len(values) == 0 {
		return []Selector{}
	}
	return ownedSelectors(values)
}

func describeSelector(s Selector) string {
	var parts []string
	if s.Role != "" {
		parts = append(parts, fmt.Sprintf("role=%q", s.Role))
	}
	if s.Name != "" {
		parts = append(parts, fmt.Sprintf("name=%q", s.Name))
	}
	if s.Identifier != "" {
		parts = append(parts, fmt.Sprintf("identifier=%q", s.Identifier))
	}
	if s.AncestorName != "" {
		parts = append(parts, fmt.Sprintf("ancestor_name=%q", s.AncestorName))
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// targetAllowlisted mirrors the native broker's read_only_targets check: a
// target is allowlisted iff at least one semantic selector in allowlist
// uniquely resolves to targetID in nodes.
func targetAllowlisted(nodes []Node, allowlist []Selector, targetID string) bool {
	if targetID == "" || len(allowlist) == 0 {
		return false
	}
	for _, sel := range allowlist {
		if selectorMatchesTargetUnique(nodes, sel, targetID) {
			return true
		}
	}
	return false
}

func selectorMatchesTargetUnique(nodes []Node, sel Selector, targetID string) bool {
	if !validSemanticSelector(sel) {
		return false
	}
	var matchedID string
	matches := 0
	for i := range nodes {
		if !nodeMatchesSelector(nodes, &nodes[i], sel) {
			continue
		}
		matches++
		if matches > 1 {
			return false
		}
		matchedID = nodes[i].ID
	}
	return matches == 1 && matchedID == targetID
}

func nodeMatchesSelector(nodes []Node, node *Node, sel Selector) bool {
	if sel.Role != "" && node.Role != sel.Role {
		return false
	}
	if sel.Name != "" && node.Name != sel.Name {
		return false
	}
	if sel.Identifier != "" && (node.Identifier == nil || *node.Identifier != sel.Identifier) {
		return false
	}
	if sel.AncestorName != "" {
		parent := node.Parent
		for range maxSelectorDepth {
			if parent == nil {
				return false
			}
			var ancestor *Node
			for i := range nodes {
				if nodes[i].ID == *parent {
					ancestor = &nodes[i]
					break
				}
			}
			if ancestor == nil {
				return false
			}
			if ancestor.Name == sel.AncestorName {
				return true
			}
			parent = ancestor.Parent
		}
		return false
	}
	return true
}
