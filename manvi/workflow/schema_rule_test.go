package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func v2Capability(steps ...Step) Capability {
	return Capability{SchemaVersion: SchemaVersionV2, ID: "v2.rule", Revision: "1", Application: "app", Description: "rule", Steps: steps, Limits: DefaultLimits()}
}

func compileOf(t *testing.T, c Capability) (*Program, error) {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return Compile(raw)
}

func newKindSteps() map[string]Step {
	return map[string]Step{
		"http_request":       {ID: "a", Kind: "http_request", Effect: "read", HTTP: &HTTPRequestSpec{Method: "GET", URL: "https://api.example.com"}},
		"exec_script":        {ID: "a", Kind: "exec_script", Effect: "read", Script: &ExecScriptSpec{Binary: "echo"}},
		"run_command":        {ID: "a", Kind: "run_command", Effect: "read", Root: "/tmp", Argv: []string{"echo"}},
		"run_applescript":    {ID: "a", Kind: "run_applescript", Effect: "read", Root: "/tmp", ScriptText: "return 1"},
		"run_browser_script": {ID: "a", Kind: "run_browser_script", Effect: "read", Root: "/tmp", Origin: "https://example.com", ScriptText: "1"},
	}
}

func TestEveryNewStepKindNeedsSchemaVersion2(t *testing.T) {
	for kind, step := range newKindSteps() {
		c := v2Capability(step)
		if _, err := compileOf(t, c); err != nil {
			t.Errorf("%s under 2: %v", kind, err)
		}
		c.SchemaVersion = SchemaVersion
		if _, err := compileOf(t, c); err == nil {
			t.Errorf("%s compiled under schema_version 1", kind)
		}
	}
}

func TestTierKindsAdmitTheStepsTheyCanRun(t *testing.T) {
	want := map[string]map[string]bool{
		"off_desktop": {"http_request": true, "exec_script": true, "run_command": true},
		"ui":          {},
		"hybrid":      {"http_request": true, "exec_script": true, "run_command": true, "run_applescript": true, "run_browser_script": true},
	}
	for tier, kinds := range want {
		for kind, step := range newKindSteps() {
			c := v2Capability()
			c.Tiers = []ExecutionTier{{Name: "t", Kind: tier, Steps: []Step{step}}}
			if _, err := compileOf(t, c); (err == nil) != kinds[kind] {
				t.Errorf("%s in a %s tier: err=%v", kind, tier, err)
			}
		}
	}
}

func TestAFieldOfAnotherStepKindIsRefused(t *testing.T) {
	steps := newKindSteps()
	mutate := map[string]func() Step{
		"http on run_command":       func() Step { s := steps["run_command"]; s.HTTP = steps["http_request"].HTTP; return s },
		"script on http_request":    func() Step { s := steps["http_request"]; s.Script = steps["exec_script"].Script; return s },
		"command on exec_script":    func() Step { s := steps["exec_script"]; s.Command = "echo"; return s },
		"root on conclude":          func() Step { return Step{ID: "a", Kind: "conclude", Root: "/tmp"} },
		"target on run_command":     func() Step { s := steps["run_command"]; s.Target = "x"; return s },
		"predicate on http_request": func() Step { s := steps["http_request"]; s.Predicate = Predicate{Op: "exists"}; return s },
		"read POST":                 func() Step { s := steps["http_request"]; h := *s.HTTP; h.Method = "POST"; s.HTTP = &h; return s },
		"header with a space": func() Step {
			s := steps["http_request"]
			h := *s.HTTP
			h.Headers = map[string]Ref{"X A": {Source: "literal", Literal: Value{Type: "string", Text: "v"}}}
			s.HTTP = &h
			return s
		},
	}
	for name, make := range mutate {
		if _, err := compileOf(t, v2Capability(make())); err == nil {
			t.Errorf("%s compiled", name)
		}
	}
}

// An artifact cannot say that the host built its command, on any kind of step.
func TestAnArtifactCannotClaimToBeHostBuilt(t *testing.T) {
	for kind, step := range newKindSteps() {
		raw, err := json.Marshal(v2Capability(step))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Compile(raw); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		claimed := strings.Replace(string(raw), `"kind":"`+kind+`"`, `"kind":"`+kind+`","host_built":true`, 1)
		if _, err := Compile([]byte(claimed)); err == nil || !strings.Contains(err.Error(), "host_built") {
			t.Errorf("%s with host_built: %v", kind, err)
		}
	}
}

func TestJSONDataSurvivesEncoding(t *testing.T) {
	for _, raw := range []string{`{"q":"a<b>&c"}`, `"\\u0026"`, "\"\u2028\u2029\"", `["\"\\<"]`, `"\u00e9\n"`} {
		var first, second JSONData
		if err := json.Unmarshal([]byte(raw), &first); err != nil {
			t.Fatal(err)
		}
		enc, err := json.Marshal(first)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(enc, &second); err != nil {
			t.Fatal(err)
		}
		if first != second {
			t.Errorf("%s became %s", first, second)
		}
		if !json.Valid([]byte(second)) {
			t.Errorf("invalid JSON %s", second)
		}
	}
}

func TestOverlayReachesEveryTier(t *testing.T) {
	base := schemaBase(t)
	base.SchemaVersion = SchemaVersionV2
	base.ID, base.Revision = "v2.overlay", "1"
	wide := DefaultLimits()
	base.Limits = wide
	shadow := Selector{Role: "button", Name: "Tier search"}
	base.Tiers = []ExecutionTier{{Name: "ui", Kind: "ui", Steps: cloneSteps(base.Steps), Limits: &wide, Targets: map[string]Selector{"search": shadow}}}
	base.Steps = nil
	narrow := wide
	narrow.MaxActions, narrow.ActiveSeconds = 2, 30
	out, err := ApplyOverlay(base, Overlay{SchemaVersion: 1, CapabilityID: base.ID, Revision: "1", Tenant: "south", Limits: &narrow,
		Targets: map[string]Selector{"search": {Role: "button", Name: "Find"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Tiers[0]; got.Limits.MaxActions != 2 || got.Limits.ActiveSeconds != 30 || got.Targets["search"].Name != "Find" {
		t.Fatalf("the tier kept its own: %+v %+v", got.Limits, got.Targets["search"])
	}
	if base.Tiers[0].Limits.MaxActions != wide.MaxActions || base.Tiers[0].Targets["search"].Name != "Tier search" {
		t.Fatal("the base was changed")
	}
}

func TestOverlayScriptPolicyNeedsSchemaVersion2(t *testing.T) {
	policy := &ScriptPolicyOverlay{AllowedBinaries: []string{"echo"}}
	base := v2Capability(newKindSteps()["run_command"])
	o := Overlay{SchemaVersion: SchemaVersionV2, CapabilityID: base.ID, Revision: "1", Tenant: "south", ScriptPolicy: policy}
	if _, err := ApplyOverlay(base, o); err != nil {
		t.Fatal(err)
	}
	v1 := o
	v1.SchemaVersion = SchemaVersion
	if _, err := ApplyOverlay(base, v1); err == nil || !strings.Contains(err.Error(), "schema_version 2") {
		t.Fatalf("err=%v", err)
	}
	base.SchemaVersion = SchemaVersion
	if _, err := ApplyOverlay(base, o); err == nil {
		t.Fatal("script_policy applied to a schema_version 1 capability")
	}
}

func TestReduceKeepsAScreenOutOfAScriptStep(t *testing.T) {
	p, err := compileOf(t, v2Capability(newKindSteps()["run_command"]))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewState(p, "r", "s", 1)
	if err != nil {
		t.Fatal(err)
	}
	ev := func(kind string) Event {
		return Event{Kind: kind, RunID: "r", SessionID: "s", Epoch: s.Epoch, Sequence: s.Sequence + 1, ActionID: s.ActionID(p)}
	}
	s, cmds, err := Reduce(p, s, ev("start"), nil)
	if err != nil || len(cmds) != 1 || cmds[0].Kind != "check_script" {
		t.Fatalf("%v %+v", err, cmds)
	}
	seen := ev("observed")
	seen.Observation = Observation{ID: "o", Complete: true, Matches: 1, Actionable: true}
	if _, _, err := Reduce(p, s, seen, nil); err == nil {
		t.Fatal("an observation moved a script past its check")
	}
	pause := ev("pause")
	pause.NextEpoch = 2
	if s, _, err = Reduce(p, s, pause, nil); err != nil {
		t.Fatal(err)
	}
	resume := ev("resume")
	resume.NextEpoch = 3
	if _, cmds, err = Reduce(p, s, resume, nil); err != nil || len(cmds) != 1 || cmds[0].Kind != "check_script" {
		t.Fatalf("resume: %v %+v", err, cmds)
	}
}
