package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func chordCapability(version int, steps ...Step) Capability {
	return Capability{
		SchemaVersion: version, ID: "chord.mix", Revision: "1", Application: "bank",
		Targets: map[string]Selector{"window": {Role: "window", Name: "Bank"}},
		Limits:  DefaultLimits(), Steps: steps,
	}
}

func compileChord(t *testing.T, c Capability) (*Program, error) {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return Compile(raw)
}

var (
	chordStep   = Step{ID: "chord", Kind: "key_chord", Target: "window", Effect: "read", Modifiers: []string{"ctrl"}, Key: "tab"}
	checkStep   = Step{ID: "check", Kind: "assert", Target: "window", Effect: "read", Predicate: Predicate{Op: "exists"}}
	fetchStep   = Step{ID: "fetch", Kind: "http_request", Effect: "read", HTTP: &HTTPRequestSpec{Method: "GET", URL: "https://bank.example.com/"}}
	execStep    = Step{ID: "exec", Kind: "exec_script", Effect: "read", Script: &ExecScriptSpec{Binary: "date"}}
	commandStep = Step{ID: "cmd", Kind: "run_command", Effect: "read", Root: "/tmp", Argv: []string{"date"}}
)

// key_chord is a desktop step: schema_version 1 has it, version 2 keeps it, and
// a tier admits it where it admits the desktop.
func TestKeyChordInBothSchemaVersionsAndTiers(t *testing.T) {
	for _, version := range []int{SchemaVersion, SchemaVersionV2} {
		p, err := compileChord(t, chordCapability(version, chordStep, checkStep))
		if err != nil {
			t.Fatalf("schema_version %d: %v", version, err)
		}
		if !p.HasUISteps() {
			t.Fatal("a key chord needs a desktop")
		}
	}
	for kind, want := range map[string]bool{"ui": true, "hybrid": true, "off_desktop": false} {
		c := chordCapability(SchemaVersionV2)
		c.Tiers = []ExecutionTier{{Name: "t", Kind: kind, Steps: []Step{chordStep, checkStep}}}
		p, err := compileChord(t, c)
		if (err == nil) != want {
			t.Fatalf("%s tier: %v", kind, err)
		}
		if err != nil {
			continue
		}
		selected, err := p.SelectTier("t")
		if err != nil {
			t.Fatal(err)
		}
		// Neither the compiled tier nor the selected program shares the slice.
		selected.Capability().Steps[0].Modifiers[0] = "alt"
		p.Capability().Tiers[0].Steps[0].Modifiers[0] = "alt"
		again, err := p.SelectTier("t")
		if err != nil {
			t.Fatal(err)
		}
		if got := selected.Capability().Steps[0].Modifiers[0] + again.Capability().Steps[0].Modifiers[0]; got != "ctrlctrl" {
			t.Fatalf("modifiers were shared: %s", got)
		}
	}
}

func TestKeyChordFieldsBelongToNoOtherKind(t *testing.T) {
	conclude := Step{ID: "end", Kind: "conclude", Outcome: "ok"}
	for _, step := range []Step{fetchStep, execStep, commandStep, checkStep, conclude} {
		for name, mutate := range map[string]func(*Step){
			"key":       func(s *Step) { s.Key = "tab" },
			"modifiers": func(s *Step) { s.Modifiers = []string{"ctrl"} },
		} {
			c := chordCapability(SchemaVersionV2, step)
			c.Outcomes = []OutcomeDef{{ID: "ok", Kind: "success", Description: "ok"}}
			if _, err := compileChord(t, c); err != nil {
				t.Fatalf("%s alone: %v", step.Kind, err)
			}
			mutate(&c.Steps[0])
			if _, err := compileChord(t, c); err == nil || !strings.Contains(err.Error(), "key_chord") {
				t.Fatalf("%s with %s: %v", step.Kind, name, err)
			}
		}
	}
	mixed := chordStep
	mixed.HTTP = fetchStep.HTTP
	if _, err := compileChord(t, chordCapability(SchemaVersionV2, mixed, checkStep)); err == nil {
		t.Fatal("a key chord carried a request")
	}
}

// A planned step moves the plan on, and never produces an output.
func TestReducePlannedOffDesktopStep(t *testing.T) {
	for _, step := range []Step{fetchStep, execStep, commandStep} {
		for _, output := range []string{"", "got"} {
			step.Output = output
			if output != "" {
				step.OutputType = "string"
			}
			p, err := compileChord(t, chordCapability(SchemaVersionV2, step))
			if err != nil {
				t.Fatal(err)
			}
			s, _ := NewState(p, "r", "s", 1)
			send := func(e Event) {
				t.Helper()
				e.Sequence, e.RunID, e.SessionID, e.Epoch = s.Sequence+1, "r", "s", 1
				if s, _, err = Reduce(p, s, e, nil); err != nil {
					t.Fatal(err)
				}
			}
			send(Event{Kind: "start"})
			if step.MayChange() && !step.IsScript() {
				send(Event{Kind: "approve", ActionID: s.ActionID(p), Observation: s.Observation})
			}
			if step.IsScript() {
				send(Event{Kind: "script_checked", ActionID: s.ActionID(p), Delivery: "allow", Observation: Observation{ID: "d", Complete: true}})
			}
			send(Event{Kind: "receipt", ActionID: s.ActionID(p), Delivery: "dry_run", Observation: Observation{Value: Value{Type: "string", Text: "invented"}}})
			want := Completed
			if output != "" {
				want = Failed
			}
			if s.Phase != want || len(s.Outputs) != 0 {
				t.Fatalf("%s output=%q: %+v", step.Kind, output, s)
			}
		}
	}
}
