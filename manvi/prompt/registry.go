package prompt

import (
	"fmt"
	"sort"
	"strings"
)

// CapabilitySurface describes the runtime capabilities available to a prompt
// compilation pass. It is defined as a minimal interface in package prompt so
// tools, agents, cmd/manvi, and serve can all compile prompts through one
// registry without introducing circular package dependencies.
type CapabilitySurface interface {
	// Provider returns the active LLM provider name (e.g. "local", "anthropic", "claude").
	Provider() string
	// Density returns the prompt density ("full" or "compact").
	Density() Density
	// HasTool reports whether the named tool is offered on this surface.
	HasTool(name string) bool
	// HasGroup reports whether the named tool group is active on this surface.
	HasGroup(group string) bool
	// CanWrite reports whether mutating tools are permitted on this surface.
	CanWrite() bool
}

// Surface is a concrete CapabilitySurface value for callers that build a
// capability snapshot from a tool registry, role definition, or server endpoint.
type Surface struct {
	ProviderName  string
	PromptDensity Density
	Tools         map[string]bool
	Groups        map[string]bool
	Write         bool
}

// NewSurface constructs a Surface from tool and group name slices.
func NewSurface(provider string, density Density, toolNames, groupNames []string, canWrite bool) Surface {
	s := Surface{
		ProviderName:  provider,
		PromptDensity: density,
		Write:         canWrite,
	}
	if len(toolNames) > 0 {
		s.Tools = make(map[string]bool, len(toolNames))
		for _, name := range toolNames {
			if name != "" {
				s.Tools[name] = true
			}
		}
	}
	if len(groupNames) > 0 {
		s.Groups = make(map[string]bool, len(groupNames))
		for _, group := range groupNames {
			if group != "" {
				s.Groups[strings.ToLower(group)] = true
			}
		}
	}
	return s
}

// Provider returns the configured provider name.
func (s Surface) Provider() string { return s.ProviderName }

// Density returns the configured density, defaulting to compact for "local"
// and full otherwise.
func (s Surface) Density() Density {
	if s.PromptDensity != "" {
		return s.PromptDensity
	}
	if strings.EqualFold(s.ProviderName, "local") {
		return DensityCompact
	}
	return DensityFull
}

// HasTool reports whether name is present in s.Tools.
func (s Surface) HasTool(name string) bool {
	return s.Tools[name]
}

// HasGroup reports whether group is present in s.Groups (case-insensitive).
func (s Surface) HasGroup(group string) bool {
	if s.Groups[group] {
		return true
	}
	return s.Groups[strings.ToLower(group)]
}

// CanWrite reports whether write permissions are enabled on this surface.
func (s Surface) CanWrite() bool { return s.Write }

// CapabilityOmissionPrefix marks Report.Omitted reasons produced by declarative
// capability or provider gating, distinguishing intentional gating from budget
// drops or empty contributions.
const CapabilityOmissionPrefix = "capability: "

// IsCapabilityOmission reports whether an Omitted entry was omitted because its
// declarative capability or provider predicates were not satisfied.
func IsCapabilityOmission(o Omitted) bool {
	return strings.HasPrefix(o.Reason, CapabilityOmissionPrefix)
}

// SectionDescriptor declaratively specifies a prompt section and the runtime
// capabilities required for it to be compiled into a prompt.
type SectionDescriptor struct {
	// Name uniquely identifies the section in the registry and assembly report.
	Name string
	// Order sorts sections deterministically; ties break by Name.
	Order int
	// Essential marks a section that must not be dropped for budget.
	Essential bool
	// RequiresTools lists tool names that must ALL be offered on the surface.
	RequiresTools []string
	// RequiresGroups lists tool groups that must ALL be active on the surface.
	RequiresGroups []string
	// RequiresWrite requires surface.CanWrite() to be true.
	RequiresWrite bool
	// Providers restricts the section to surfaces matching any listed provider
	// (case-insensitive). Empty means all providers.
	Providers []string
	// Text is the static section body used when Render is nil.
	Text string
	// Render computes the section body from the active capability surface.
	// When non-nil, it takes precedence over Text.
	Render func(surface CapabilitySurface) string
}

// unsatisfiedReason returns an empty string when surface satisfies every
// declarative predicate on d, or a human-readable omission reason otherwise.
func (d SectionDescriptor) unsatisfiedReason(surface CapabilitySurface) string {
	if len(d.Providers) > 0 {
		provider := surface.Provider()
		matched := false
		for _, allowed := range d.Providers {
			if strings.EqualFold(provider, allowed) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Sprintf("%sprovider %q does not match required providers [%s]",
				CapabilityOmissionPrefix, provider, strings.Join(d.Providers, ", "))
		}
	}
	if d.RequiresWrite && !surface.CanWrite() {
		return CapabilityOmissionPrefix + "requires write permission"
	}
	for _, tool := range d.RequiresTools {
		if !surface.HasTool(tool) {
			return fmt.Sprintf("%smissing required tool %q", CapabilityOmissionPrefix, tool)
		}
	}
	for _, group := range d.RequiresGroups {
		if !surface.HasGroup(group) {
			return fmt.Sprintf("%smissing required tool group %q", CapabilityOmissionPrefix, group)
		}
	}
	return ""
}

// Registry holds declarative SectionDescriptors and dynamic Sources and compiles
// them against a CapabilitySurface through prompt.Assembler.
type Registry struct {
	descriptors []SectionDescriptor
	names       map[string]struct{}
	sources     []Source
}

// NewRegistry returns an empty prompt Registry.
func NewRegistry() *Registry {
	return &Registry{
		names: make(map[string]struct{}),
	}
}

// Register adds one or more SectionDescriptors to the registry. Duplicate or
// empty names are refused so attribution in Report remains unambiguous.
func (r *Registry) Register(descs ...SectionDescriptor) error {
	for _, d := range descs {
		if d.Name == "" {
			return fmt.Errorf("prompt: a section descriptor must have a name")
		}
		if _, exists := r.names[d.Name]; exists {
			return fmt.Errorf("prompt: section %q is already registered", d.Name)
		}
		r.names[d.Name] = struct{}{}
		r.descriptors = append(r.descriptors, d)
	}
	return nil
}

// AddSource registers dynamic external prompt Sources (such as project
// instructions, skills listings, or harness spec sections) alongside declarative
// descriptors.
func (r *Registry) AddSource(sources ...Source) error {
	for _, s := range sources {
		if s == nil || s.Name() == "" {
			return fmt.Errorf("prompt: a source must have a name")
		}
		if _, exists := r.names[s.Name()]; exists {
			return fmt.Errorf("prompt: source %q is already registered", s.Name())
		}
		r.names[s.Name()] = struct{}{}
		r.sources = append(r.sources, s)
	}
	return nil
}

// Names returns all registered descriptor and source names in sorted order.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.names))
	for name := range r.names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Compile evaluates all registered descriptors against surface, omits any whose
// capability or provider predicates are unsatisfied (recording the reason in
// Report.Omitted), and assembles the surviving sections and sources through
// prompt.Assembler under the given token budget (0 means unbounded).
func (r *Registry) Compile(surface CapabilitySurface, budget int) (string, Report) {
	if surface == nil {
		surface = Surface{}
	}
	assembler := New()
	assembler.MaxTokens = budget

	var gatedOmitted []Omitted
	for _, d := range r.descriptors {
		if reason := d.unsatisfiedReason(surface); reason != "" {
			gatedOmitted = append(gatedOmitted, Omitted{
				Name:   d.Name,
				Source: d.Name,
				Reason: reason,
			})
			continue
		}
		text := d.Text
		if d.Render != nil {
			text = d.Render(surface)
		}
		// Descriptor names are already validated as unique and non-empty in Register.
		_ = assembler.Add(Static(d.Name, d.Order, d.Essential, text))
	}
	for _, src := range r.sources {
		_ = assembler.Add(src)
	}

	text, report := assembler.Assemble()
	if len(gatedOmitted) > 0 {
		sort.SliceStable(gatedOmitted, func(i, j int) bool {
			return gatedOmitted[i].Name < gatedOmitted[j].Name
		})
		report.Omitted = append(report.Omitted, gatedOmitted...)
	}
	return text, report
}
