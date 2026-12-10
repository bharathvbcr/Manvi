package workflow

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func schemaBase(t *testing.T) Capability {
	t.Helper()
	return Capability{
		SchemaVersion: 1,
		ID:            "schema.probe",
		Revision:      "1",
		Application:   "bank",
		Targets: map[string]Selector{
			"search":  {Role: "button", Name: "Search"},
			"balance": {Role: "text_field", Name: "Balance"},
			"status":  {Role: "text_field", Name: "Status"},
			"dismiss": {Role: "button", Name: "Dismiss"},
		},
		Outputs: []OutputDecl{
			{Name: "balance", Type: "money", Currency: "USD", Description: "Verified USD balance"},
		},
		Outcomes: []OutcomeDef{
			{ID: "success", Kind: "success", Description: "Member balance retrieved", Outputs: []string{"balance"}},
			{ID: "not_found", Kind: "business", Description: "Member not found", Outputs: []string{}},
		},
		Limits: DefaultLimits(),
		Steps: []Step{
			{ID: "search", Kind: "press", Target: "search", Effect: "read"},
			{ID: "route", Kind: "branch", Target: "status", Effect: "read", Predicate: Predicate{Op: "equals", Expected: Ref{Source: "literal", Literal: Value{Type: "string", Text: "Member found"}}}, Next: "balance", Otherwise: "missing"},
			{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD", Next: "ok"},
			{ID: "ok", Kind: "conclude", Outcome: "success"},
			{ID: "missing", Kind: "conclude", Outcome: "not_found"},
		},
	}
}

func mustCompile(t *testing.T, c Capability) *Program {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCompileRejectsConcludeCycles(t *testing.T) {
	c := schemaBase(t)
	c.Steps = []Step{
		{ID: "a", Kind: "conclude", Outcome: "success", Next: "b"},
		{ID: "b", Kind: "conclude", Outcome: "not_found", Next: "a"},
	}
	if err := compileCapability(c); err == nil {
		t.Fatal("conclude cycle compiled")
	}
}

func TestCompileRejectsMixedLadderAndFlatSelector(t *testing.T) {
	c := schemaBase(t)
	c.Targets["search"] = Selector{
		Role:       "button",
		Name:       "Search",
		Strategies: []Selector{{Role: "button", Name: "Search"}},
		Rationale:  "primary search control",
		Stability:  "semantic",
	}
	if err := compileCapability(c); err == nil {
		t.Fatal("mixed ladder/flat selector compiled")
	}
}

func TestCompileRejectsEmptyLadder(t *testing.T) {
	c := schemaBase(t)
	c.Targets["search"] = Selector{
		Strategies: []Selector{},
		Rationale:  "empty",
		Stability:  "semantic",
	}
	if err := compileCapability(c); err == nil {
		t.Fatal("empty ladder compiled")
	}
}

func TestCompileRejectsNestedStrategiesOnRungs(t *testing.T) {
	c := schemaBase(t)
	c.Targets["search"] = Selector{
		Strategies: []Selector{{
			Role:       "button",
			Name:       "Search",
			Strategies: []Selector{{Role: "button", Name: "Find"}},
			Rationale:  "nested",
			Stability:  "semantic",
		}},
		Rationale: "search control",
		Stability: "semantic",
	}
	if err := compileCapability(c); err == nil {
		t.Fatal("nested strategies compiled")
	}
}

func TestCompileRejectsWrongTypeOutputsOnSuccessPath(t *testing.T) {
	c := schemaBase(t)
	c.Outputs = []OutputDecl{{Name: "balance", Type: "string", Description: "wrong declared type"}}
	if err := compileCapability(c); err == nil {
		t.Fatal("wrong-type output contract compiled")
	}
}

func TestCompileAcceptsLadderTargetsAndShorthand(t *testing.T) {
	c := schemaBase(t)
	c.Targets["search"] = Selector{
		Strategies: []Selector{{Role: "button", Name: "Search"}, {Identifier: "search.button"}},
		Rationale:  "semantic first, identifier fallback",
		Stability:  "semantic",
	}
	if err := compileCapability(c); err != nil {
		t.Fatal(err)
	}
	// Existing fixtures stay valid via flat shorthand.
	if err := compileCapability(fixture(t, false).Capability()); err != nil {
		t.Fatal(err)
	}
}

func pressThenPostObserve(t *testing.T, p *Program, s State) State {
	t.Helper()
	e := observed(s)
	e.Observation.Target = p.spec.Steps[s.StepIndex].Target
	var err error
	s, _, err = Reduce(p, s, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	e = inputEvent(s, "receipt")
	e.Delivery = "sent"
	s, _, err = Reduce(p, s, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	e = observed(s)
	e.ActionID = s.ActionID(p)
	s, _, err = Reduce(p, s, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBusinessConcludeIsNotFailed(t *testing.T) {
	p := mustCompile(t, schemaBase(t))
	s := pressThenPostObserve(t, p, start(t, p))
	e := observed(s)
	e.ActionID = s.ActionID(p)
	e.Observation = Observation{ID: "obs2", TargetID: "status", Target: "status", Matches: 1, Complete: true, Value: Value{Type: "string", Text: "Member not found"}}
	s, cmds, err := Reduce(p, s, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != Concluded || s.Outcome != "not_found" || len(cmds) != 0 {
		t.Fatalf("business conclude wrong state: %+v cmds=%v", s, cmds)
	}
	if s.Phase == Failed {
		t.Fatal("business outcome reported as failed")
	}
	result := ResultFromState(p, s)
	if result.Kind != ResultBusinessOutcome || result.Outcome != "not_found" {
		t.Fatalf("result=%+v", result)
	}
}

func TestSuccessConcludeCompletesWithOutputs(t *testing.T) {
	p := mustCompile(t, schemaBase(t))
	s := pressThenPostObserve(t, p, start(t, p))
	e := observed(s)
	e.ActionID = s.ActionID(p)
	e.Observation = Observation{ID: "obs2", TargetID: "status", Target: "status", Matches: 1, Complete: true, Value: Value{Type: "string", Text: "Member found"}}
	var err error
	s, _, err = Reduce(p, s, e, nil)
	if err != nil || s.Phase != Observing {
		t.Fatalf("branch to extract failed: %+v %v", s, err)
	}
	e = observed(s)
	e.ActionID = s.ActionID(p)
	e.Observation = Observation{ID: "obs3", TargetID: "bal", Target: "balance", Matches: 1, Complete: true, StrategyIndex: 0, Value: Value{Type: "money", Integer: 125000, Currency: "USD"}}
	s, cmds, err := Reduce(p, s, e, nil)
	if err != nil || s.Phase != Completed || s.Outcome != "success" || s.Outputs["balance"].Integer != 125000 || len(cmds) != 0 {
		t.Fatalf("success conclude failed: %+v cmds=%v err=%v", s, cmds, err)
	}
	result := ResultFromState(p, s)
	if result.Kind != ResultSuccess {
		t.Fatalf("result=%+v", result)
	}
}

func TestRecoveryMaxBoundPreventsLoops(t *testing.T) {
	c := schemaBase(t)
	c.Recoveries = []Recovery{{
		ID:     "dismiss_overlay",
		When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "equals", Expected: Ref{Source: "literal", Literal: Value{Type: "string", Text: "blocked"}}}},
		Action: RecoveryAction{Kind: "press", Target: "dismiss"},
		Max:    1,
	}}
	c.Steps = []Step{
		{ID: "search", Kind: "press", Target: "search", Effect: "read"},
		{ID: "ok", Kind: "conclude", Outcome: "success"},
	}
	c.Outputs = nil
	c.Outcomes = []OutcomeDef{{ID: "success", Kind: "success", Description: "ok", Outputs: []string{}}}
	p := mustCompile(t, c)
	s := start(t, p)

	applyBlocked := func(state State) (State, []Command) {
		e := observed(state)
		e.Observation = Observation{
			ID: "obs", TargetID: "node", Target: "search", Matches: 0, Complete: true,
			Value: Value{Type: "string", Text: "blocked"},
		}
		next, cmds, err := Reduce(p, state, e, nil)
		if err != nil {
			t.Fatal(err)
		}
		return next, cmds
	}

	stepActionID := s.ActionID(p)
	s, cmds := applyBlocked(s)
	if s.Phase != Acting || s.ActiveRecovery != "dismiss_overlay" || len(cmds) != 1 || cmds[0].RecoveryID != "dismiss_overlay" {
		t.Fatalf("recovery not applied: %+v %+v", s, cmds)
	}
	if cmds[0].ActionID != s.ActionID(p) || cmds[0].ActionID == stepActionID {
		t.Fatalf("recovery command did not use recovery-scoped ActionID: cmd=%q state=%q step=%q", cmds[0].ActionID, s.ActionID(p), stepActionID)
	}
	e := inputEvent(s, "receipt")
	e.ActionID = cmds[0].ActionID
	e.Delivery = "sent"
	s, cmds, err := Reduce(p, s, e, nil)
	if err != nil || s.Phase != Observing || s.ActiveRecovery != "" || s.StepIndex != 0 || len(cmds) != 1 || cmds[0].Kind != "observe" {
		t.Fatalf("recovery receipt did not reobserve: %+v %+v %v", s, cmds, err)
	}
	if cmds[0].ActionID != stepActionID || cmds[0].Refocus || s.ActionAttempt != 0 {
		t.Fatalf("post-recovery observe did not restore step ActionID without refocus/attempt bump: cmd=%+v state=%+v", cmds[0], s)
	}
	s, cmds = applyBlocked(s)
	if s.ActiveRecovery != "" || s.RecoveryCounts["dismiss_overlay"] != 1 {
		t.Fatalf("recovery exceeded max: %+v cmds=%v", s, cmds)
	}
	// Without another recovery, unresolved observation retries then pauses.
	for s.Phase == Observing {
		s, cmds = applyBlocked(s)
		if s.ActiveRecovery != "" {
			t.Fatal("recovery looped past max")
		}
		if len(cmds) == 0 {
			break
		}
	}
	if s.Phase != Paused {
		t.Fatalf("expected pause after recovery max + retries, got %+v", s)
	}
}

func TestStrategyIndexOutOfRangeRejected(t *testing.T) {
	c := schemaBase(t)
	c.Targets["search"] = Selector{
		Strategies: []Selector{{Role: "button", Name: "Search"}},
		Rationale:  "one rung",
		Stability:  "semantic",
	}
	c.Steps = []Step{
		{ID: "search", Kind: "press", Target: "search", Effect: "read"},
		{ID: "ok", Kind: "conclude", Outcome: "success"},
	}
	c.Outputs = nil
	c.Outcomes = []OutcomeDef{{ID: "success", Kind: "success", Description: "ok", Outputs: []string{}}}
	p := mustCompile(t, c)
	s := start(t, p)
	e := observed(s)
	e.Observation.Target = "search"
	e.Observation.StrategyIndex = 3
	if _, _, err := Reduce(p, s, e, nil); err == nil {
		t.Fatal("out-of-range strategy_index accepted")
	}
}

func TestResultKinds(t *testing.T) {
	p := mustCompile(t, schemaBase(t))
	cases := []struct {
		phase   Phase
		outcome string
		want    ResultKind
	}{
		{Completed, "success", ResultSuccess},
		{Concluded, "not_found", ResultBusinessOutcome},
		{Failed, "", ResultHardFailure},
		{Cancelled, "", ResultCancelled},
		{Unknown, "", ResultOutcomeUnknown},
		{Paused, "", ResultRecoverableExhausted},
	}
	for _, tc := range cases {
		s := State{Phase: tc.phase, Outcome: tc.outcome, CapabilitySHA256: p.Digest(), Outputs: map[string]Value{}}
		got := ResultFromState(p, s)
		if got.Kind != tc.want || got.Outcome != tc.outcome {
			t.Fatalf("phase=%s got=%+v want kind=%s", tc.phase, got, tc.want)
		}
	}
}

func TestTargetAliasKeepsSelectorMapsCompatible(t *testing.T) {
	var _ map[string]Target = map[string]Selector{"x": {Name: "X"}}
	var _ map[string]Selector = map[string]Target{"x": {Name: "X"}}
	s := Selector{Strategies: []Selector{{Name: "A"}, {Name: "B"}}, Rationale: "r", Stability: "semantic"}
	if s.Primary().Name != "A" || len(s.Ladder()) != 2 {
		t.Fatal("primary/ladder mismatch")
	}
	flat := Selector{Name: "Only"}
	if flat.Primary().Name != "Only" || len(flat.Ladder()) != 1 {
		t.Fatal("shorthand ladder mismatch")
	}
	cloned := s.Clone()
	cloned.Strategies[0].Name = "mutated"
	if s.Strategies[0].Name != "A" {
		t.Fatal("Clone did not deep-copy strategies")
	}
}

func TestMigratedExampleShapeCompilesAtSchemaVersion1(t *testing.T) {
	raw := []byte(`{
  "schema_version":1,"id":"bank.balance","revision":"1","application":"jarvis-bank",
  "parameters":[{"name":"member_id","type":"string","sensitive":true}],
  "targets":{
    "member":{"strategies":[{"role":"text_field","name":"Member ID"}],"rationale":"member field","stability":"semantic"},
    "search":{"strategies":[{"role":"button","name":"Search"}],"rationale":"search","stability":"semantic"},
    "status":{"strategies":[{"role":"text_field","name":"Status"}],"rationale":"status","stability":"semantic"},
    "balance":{"strategies":[{"role":"text_field","name":"Balance"}],"rationale":"balance","stability":"semantic"}
  },
  "outputs":[{"name":"balance","type":"money","currency":"USD","description":"USD balance"}],
  "outcomes":[
    {"id":"success","kind":"success","description":"found","outputs":["balance"]},
    {"id":"not_found","kind":"business","description":"missing","outputs":[]}
  ],
  "steps":[
    {"id":"member","kind":"set_value","target":"member","effect":"read","input":{"source":"input","key":"member_id"}},
    {"id":"search","kind":"press","target":"search","effect":"read"},
    {"id":"settle","kind":"wait","target":"status","effect":"read","predicate":{"op":"contains","expected":{"source":"literal","literal":{"type":"string","text":"Member"}}}},
    {"id":"route","kind":"branch","target":"status","effect":"read","predicate":{"op":"equals","expected":{"source":"literal","literal":{"type":"string","text":"Member found"}}},"next":"balance","otherwise":"not_found"},
    {"id":"balance","kind":"extract","target":"balance","effect":"read","output":"balance","output_type":"money","currency":"USD","next":"ok"},
    {"id":"ok","kind":"conclude","outcome":"success"},
    {"id":"not_found","kind":"conclude","outcome":"not_found"}
  ],
  "limits":{"max_actions":40,"active_seconds":300,"observation_attempts":3,"intervention_seconds":600}
}`)
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.Capability().SchemaVersion != 1 {
		t.Fatal("schema_version must stay 1")
	}
}

func TestRecoveryActionIDScopingSentAndNotSentReceipts(t *testing.T) {
	c := schemaBase(t)
	c.Targets["banner"] = Selector{Role: "button", Name: "Close"}
	c.Recoveries = []Recovery{
		{
			ID:     "dismiss_overlay",
			When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "equals", Expected: Ref{Source: "literal", Literal: Value{Type: "string", Text: "overlay"}}}},
			Action: RecoveryAction{Kind: "press", Target: "dismiss"},
			Max:    2,
		},
		{
			ID:     "close_banner",
			When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "equals", Expected: Ref{Source: "literal", Literal: Value{Type: "string", Text: "banner"}}}},
			Action: RecoveryAction{Kind: "press", Target: "banner"},
			Max:    1,
		},
	}
	c.Steps = []Step{
		{ID: "search", Kind: "press", Target: "search", Effect: "read"},
		{ID: "ok", Kind: "conclude", Outcome: "success"},
	}
	c.Outputs = nil
	c.Outcomes = []OutcomeDef{{ID: "success", Kind: "success", Description: "ok", Outputs: []string{}}}
	p := mustCompile(t, c)

	s := start(t, p)
	stepID := s.ActionID(p)
	if stepID != "run:search" {
		t.Fatalf("unexpected step ActionID: %q", stepID)
	}

	seen := map[string]bool{stepID: true}
	trigger := func(state State, text string) (State, Command) {
		t.Helper()
		e := observed(state)
		e.ActionID = state.ActionID(p)
		e.Observation = Observation{
			ID: "obs", TargetID: "node", Target: "search", Matches: 0, Complete: true,
			Value: Value{Type: "string", Text: text},
		}
		next, cmds, err := Reduce(p, state, e, nil)
		if err != nil || len(cmds) != 1 {
			t.Fatalf("trigger %q failed: state=%+v cmds=%+v err=%v", text, next, cmds, err)
		}
		return next, cmds[0]
	}

	// 1) First recovery: overlay #1.
	s, cmd1 := trigger(s, "overlay")
	if cmd1.Kind != "act" || cmd1.RecoveryID != "dismiss_overlay" || cmd1.ActionID != s.ActionID(p) {
		t.Fatalf("unexpected first recovery command: %+v state=%+v", cmd1, s)
	}
	if seen[cmd1.ActionID] {
		t.Fatalf("first recovery reused ActionID %q", cmd1.ActionID)
	}
	seen[cmd1.ActionID] = true

	// Step-scoped receipt must be rejected while recovery is active.
	wrongReceipt := inputEvent(s, "receipt")
	wrongReceipt.ActionID = stepID
	wrongReceipt.Delivery = "sent"
	if _, _, err := Reduce(p, s, wrongReceipt, nil); err == nil {
		t.Fatal("accepted step-scoped receipt during active recovery")
	}

	// Recovery-scoped sent receipt clears ActiveRecovery without advancing ActionAttempt or Refocus.
	recReceipt := inputEvent(s, "receipt")
	recReceipt.ActionID = cmd1.ActionID
	recReceipt.Delivery = "sent"
	var cmds []Command
	var err error
	s, cmds, err = Reduce(p, s, recReceipt, nil)
	if err != nil || s.Phase != Observing || s.ActiveRecovery != "" || s.ActionAttempt != 0 {
		t.Fatalf("sent recovery receipt failed: state=%+v cmds=%+v err=%v", s, cmds, err)
	}
	if len(cmds) != 1 || cmds[0].Kind != "observe" || cmds[0].ActionID != stepID || cmds[0].Refocus {
		t.Fatalf("post-recovery observe mismatch: %+v", cmds)
	}

	// 2) Same recovery fires a second time -> distinct ActionID.
	s, cmd2 := trigger(s, "overlay")
	if cmd2.ActionID != s.ActionID(p) || seen[cmd2.ActionID] {
		t.Fatalf("second recovery did not produce distinct ActionID: %q", cmd2.ActionID)
	}
	seen[cmd2.ActionID] = true

	recReceipt = inputEvent(s, "receipt")
	recReceipt.ActionID = cmd2.ActionID
	recReceipt.Delivery = "sent"
	s, cmds, err = Reduce(p, s, recReceipt, nil)
	if err != nil || len(cmds) != 1 || cmds[0].ActionID != stepID {
		t.Fatalf("second recovery sent receipt failed: state=%+v cmds=%+v err=%v", s, cmds, err)
	}

	// 3) Second distinct recovery fires and fails with recoverable not_sent (window_changed).
	s, cmd3 := trigger(s, "banner")
	if cmd3.RecoveryID != "close_banner" || cmd3.ActionID != s.ActionID(p) || seen[cmd3.ActionID] {
		t.Fatalf("distinct recovery did not produce distinct ActionID: %+v", cmd3)
	}
	seen[cmd3.ActionID] = true

	notSent := inputEvent(s, "receipt")
	notSent.ActionID = cmd3.ActionID
	notSent.Delivery = "not_sent"
	notSent.FailureCode = string(FailureWindowChanged)
	notSent.Reason = "window moved"
	s, cmds, err = Reduce(p, s, notSent, nil)
	if err != nil || s.Phase != Observing || s.ActiveRecovery != "" || s.ActionAttempt != 1 {
		t.Fatalf("recoverable not_sent recovery receipt failed: state=%+v cmds=%+v err=%v", s, cmds, err)
	}
	wantAttempt2 := "run:search:attempt:2"
	if len(cmds) != 1 || cmds[0].Kind != "observe" || cmds[0].ActionID != wantAttempt2 || !cmds[0].Refocus {
		t.Fatalf("post not_sent observe mismatch: %+v", cmds)
	}

	// 4) Step now observes its target cleanly and dispatches step act with attempt:2 ActionID.
	obs := observed(s)
	obs.ActionID = wantAttempt2
	obs.Observation.Target = "search"
	s, cmds, err = Reduce(p, s, obs, nil)
	if err != nil || s.Phase != Acting || len(cmds) != 1 || cmds[0].Kind != "act" || cmds[0].ActionID != wantAttempt2 {
		t.Fatalf("step act after recovery failed: state=%+v cmds=%+v err=%v", s, cmds, err)
	}
}

func TestRecoveryActionIDBoundedAtMaxLengths(t *testing.T) {
	maxStepID := "s" + strings.Repeat("a", 95)
	maxRecID1 := "r" + strings.Repeat("b", 95)
	maxRecID2 := "r" + strings.Repeat("c", 95)

	c := schemaBase(t)
	c.Recoveries = []Recovery{
		{
			ID:     maxRecID1,
			When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "exists"}},
			Action: RecoveryAction{Kind: "press", Target: "dismiss"},
			Max:    5,
		},
		{
			ID:     maxRecID2,
			When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "exists"}},
			Action: RecoveryAction{Kind: "press", Target: "dismiss"},
			Max:    5,
		},
	}
	c.Steps = []Step{
		{ID: maxStepID, Kind: "press", Target: "search", Effect: "read"},
		{ID: "ok", Kind: "conclude", Outcome: "success"},
	}
	c.Outputs = nil
	c.Outcomes = []OutcomeDef{{ID: "success", Kind: "success", Description: "ok", Outputs: []string{}}}
	p := mustCompile(t, c)

	runIDs := []string{
		strings.Repeat("x", 160),
		strings.Repeat("é", 80), // 160 bytes of 2-byte UTF-8 runes
	}
	for _, runID := range runIDs {
		seen := map[string]bool{}
		for _, attempt := range []int{0, 1, 2} {
			for _, recID := range []string{maxRecID1, maxRecID2} {
				for count := 1; count <= 5; count++ {
					s := State{
						RunID:          runID,
						StepIndex:      0,
						ActionAttempt:  attempt,
						ActiveRecovery: recID,
						RecoveryCounts: map[string]int{recID: count},
					}
					got := s.ActionID(p)
					if got == "" || len(got) > maxActionIDBytes {
						t.Fatalf("recovery ActionID out of bounds: len=%d id=%q", len(got), got)
					}
					if !utf8.ValidString(got) {
						t.Fatalf("recovery ActionID is invalid UTF-8: %q", got)
					}
					if got != s.ActionID(p) {
						t.Fatalf("recovery ActionID is not deterministic: %q", got)
					}
					if seen[got] {
						t.Fatalf("duplicate bounded recovery ActionID: %q", got)
					}
					seen[got] = true
				}
			}
		}
	}
}
