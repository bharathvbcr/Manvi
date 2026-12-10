package harness

// Built-in opt-in harness spec names registered in DefaultCatalogue.
//
// None of these specs are applied by default: operators opt into them via the
// operator-scoped harness.spec setting, and their sections sit at Order >= 60
// so they never displace essential contract sections.
const (
	BuiltinStructuredWorkflowSpec = "structured-workflow"
	BuiltinAutonomousWorkflowSpec = "autonomous-workflow"
)

func init() {
	for _, spec := range BuiltinSpecs() {
		if err := DefaultCatalogue.Register(spec); err != nil {
			panic(err)
		}
	}
}

// BuiltinSpecs returns fresh copies of the opt-in built-in workflow specs
// registered in DefaultCatalogue.
func BuiltinSpecs() []Spec {
	return []Spec{
		structuredWorkflowSpec(),
		autonomousWorkflowSpec(),
	}
}

func structuredWorkflowSpec() Spec {
	return Spec{
		Name: BuiltinStructuredWorkflowSpec,
		Sections: []Section{
			{
				Name:  "codebase-review",
				Order: 61,
				Text: "Systematic Review & Core Reuse:\n" +
					"Upon initiating any project, systematically review the codebase to comprehend existing\n" +
					"functions, registries, and features. Construct upon them as a deliberate core.\n" +
					"Strictly avoid duplication, parallel abstractions, and bloat: extend existing seams\n" +
					"rather than standing up duplicate implementations.",
			},
			{
				Name:  "mode-guidance",
				Order: 62,
				Text: "Pair Programming & Guidance:\n" +
					"Collaborate transparently with the user. Clearly communicate rationale for non-obvious changes,\n" +
					"design tradeoffs, and verification evidence. For underspecified requirements, formulate structured plans.",
			},
			{
				Name:  "problem-deconstruction",
				Order: 63,
				Text: "Problem Deconstruction & Hypotheses:\n" +
					"Before implementation, deconstruct problems and formulate explicit hypotheses.\n" +
					"Verify completeness by identifying and resolving all gaps.\n" +
					"Break it before you fix it: characterize baseline behavior with tests before modifying code.",
			},
			{
				Name:  "hardening-stress-testing",
				Order: 64,
				Text: "Hardening & Adversarial Stress-Testing:\n" +
					"Guarantee universality and resilience by applying maximal hardening measures: validate boundaries,\n" +
					"fail closed, bound timeouts and retries, and propagate cancellation. Rigorously stress-test and\n" +
					"adversarially probe the solution (empty, nil, boundary, concurrent, and error inputs) to disrupt\n" +
					"existing logic and confirm robustness prior to deployment.",
			},
			{
				Name:  "inquiry-impact",
				Order: 65,
				Text: "Inquiry & Decision Impact:\n" +
					"Prioritize inquiry and clarify the impact of decisions before undertaking complex tasks.\n" +
					"Clarify user intent and surface architectural trade-offs early.",
			},
		},
	}
}

func autonomousWorkflowSpec() Spec {
	spec := structuredWorkflowSpec()
	spec.Name = BuiltinAutonomousWorkflowSpec
	for i := range spec.Sections {
		if spec.Sections[i].Name == "mode-guidance" {
			spec.Sections[i].Text = "Autonomous Execution Mode:\n" +
				"Move fast with decisive, autonomous execution. Take initiative to explore, discover files,\n" +
				"and test hypotheses. When options are ambiguous, proceed with the recommended default."
		}
	}
	return spec
}
