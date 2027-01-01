package workflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func fixture(t *testing.T, change bool) *Program {
	t.Helper()
	effect := "read"
	if change {
		effect = "change"
	}
	c := Capability{SchemaVersion: 1, ID: "balance", Revision: "1", Application: "bank", Targets: map[string]Selector{"search": {Role: "button", Name: "Search"}, "balance": {Role: "text_field", Name: "Balance"}}, Limits: DefaultLimits(), Steps: []Step{{ID: "search", Kind: "press", Target: "search", Effect: effect}, {ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"}}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(b)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func inputEvent(s State, kind string) Event {
	actionID := s.RunID + ":search"
	if s.ActionAttempt > 0 {
		actionID += fmt.Sprintf(":attempt:%d", s.ActionAttempt+1)
	}
	if s.DispatchSeq > 0 {
		actionID += fmt.Sprintf(":dispatch:%d", s.DispatchSeq)
	}
	return Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: kind, ElapsedMillis: s.ElapsedMillis, ActionID: actionID}
}
func start(t *testing.T, p *Program) State {
	t.Helper()
	s, err := NewState(p, "run", "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	s, _, err = Reduce(p, s, inputEvent(s, "start"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func observed(s State) Event {
	e := inputEvent(s, "observed")
	e.Observation = Observation{ID: "obs1", TargetID: "node1", Matches: 1, Complete: true, Actionable: true}
	return e
}

func TestApprovalBindsEpochActionAndObservation(t *testing.T) {
	p := fixture(t, true)
	s := start(t, p)
	var err error
	s, _, err = Reduce(p, s, observed(s), nil)
	if err != nil || s.Phase != AwaitingApproval {
		t.Fatalf("%+v %v", s, err)
	}
	for _, mutate := range []func(*Event){func(e *Event) { e.Epoch++ }, func(e *Event) { e.ActionID = "other" }, func(e *Event) { e.Observation.ID = "stale" }, func(e *Event) { e.RunID = "other" }} {
		e := inputEvent(s, "approve")
		e.Observation = s.Observation
		mutate(&e)
		n, commands, err := Reduce(p, s, e, nil)
		if err == nil || n.Phase != s.Phase || len(commands) != 0 {
			t.Fatal("invalid approval dispatched")
		}
	}
	e := inputEvent(s, "approve")
	e.Observation = s.Observation
	n, commands, err := Reduce(p, s, e, nil)
	if err != nil || n.Phase != Acting || len(commands) != 1 {
		t.Fatal("valid approval rejected", err)
	}
	if _, _, err := Reduce(p, n, e, nil); err == nil {
		t.Fatal("approval replay accepted")
	}
}

func TestUnknownDeliveryNeverRetries(t *testing.T) {
	p := fixture(t, false)
	s := start(t, p)
	s, _, _ = Reduce(p, s, observed(s), nil)
	e := inputEvent(s, "receipt")
	e.Delivery = "unknown"
	n, commands, err := Reduce(p, s, e, nil)
	if err != nil || n.Phase != Unknown || len(commands) != 0 {
		t.Fatal("uncertain action retried")
	}
	if _, _, err := Reduce(p, n, inputEvent(n, "resume"), nil); err == nil {
		t.Fatal("unknown outcome silently resumed")
	}
}
func TestPostActionObservationBeforeAdvance(t *testing.T) {
	p := fixture(t, false)
	s := start(t, p)
	s, _, _ = Reduce(p, s, observed(s), nil)
	e := inputEvent(s, "receipt")
	e.Delivery = "sent"
	s, cmds, err := Reduce(p, s, e, nil)
	if err != nil || s.Phase != PostAction || cmds[0].Kind != "observe_after" {
		t.Fatal("receipt treated as success")
	}
	e = observed(s)
	e.Observation.TargetID = ""
	e.Observation.Matches = 0
	s, _, err = Reduce(p, s, e, nil)
	if err != nil || s.StepIndex != 1 {
		t.Fatal("fresh post-action observation rejected", err)
	}
	e = inputEvent(s, "observed")
	e.ActionID = s.ActionID(p)
	e.Observation = Observation{ID: "obs3", TargetID: "balance", Complete: true, Matches: 1, Value: Value{Type: "money", Integer: 125000, Currency: "USD"}}
	s, cmds, err = Reduce(p, s, e, nil)
	if err != nil || s.Phase != Completed || s.Outputs["balance"].Integer != 125000 || len(cmds) != 0 {
		t.Fatal("extraction failed", err)
	}
}
func TestAmbiguousTargetPausesWithoutInput(t *testing.T) {
	p := fixture(t, false)
	s := start(t, p)
	for i := 0; i < 3; i++ {
		e := observed(s)
		e.Observation.Matches = 2
		var cmds []Command
		var err error
		s, cmds, err = Reduce(p, s, e, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, cmd := range cmds {
			if cmd.Kind == "act" {
				t.Fatal("ambiguous action dispatched")
			}
		}
	}
	if s.Phase != Paused {
		t.Fatal("did not bound observation retries")
	}
}
func TestCompileRejectsMalformedAndCyclicArtifacts(t *testing.T) {
	p := fixture(t, false)
	for _, raw := range [][]byte{[]byte(`{"schema_version":1,"schema_version":2}`), append(p.Bytes(), []byte(`{}`)...), []byte(strings.Replace(string(p.Bytes()), `"kind":"press"`, `"kind":"shell"`, 1)), []byte(strings.Replace(string(p.Bytes()), `"effect":"read"`, `"effect":"read","next":"search"`, 1))} {
		if _, err := Compile(raw); err == nil {
			t.Fatal("invalid capability accepted", string(raw))
		}
	}
}
func TestProgramAndStateDoNotAliasCaller(t *testing.T) {
	p := fixture(t, false)
	c := p.Capability()
	c.Targets["search"] = Selector{Name: "changed"}
	c.Steps[0].Kind = "shell"
	if p.Capability().Targets["search"].Name != "Search" || p.Capability().Steps[0].Kind != "press" {
		t.Fatal("program is mutable")
	}
	s := start(t, p)
	s.Outputs["existing"] = Value{Type: "string", Text: "original"}
	n, _, err := Reduce(p, s, observed(s), nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Outputs["existing"] = Value{Type: "string", Text: "mutated"}
	if s.Outputs["existing"].Text != "original" {
		t.Fatal("state aliases previous revision")
	}
}
func TestOfflineReplayReconstructsAndRejectsForeignEvents(t *testing.T) {
	p := fixture(t, false)
	initial, _ := NewState(p, "run", "session", 1)
	event := inputEvent(initial, "start")
	s, err := Replay(p, initial, []Event{event}, nil)
	if err != nil || s.Phase != Observing {
		t.Fatal(err)
	}
	event.SessionID = "foreign"
	if _, err := Replay(p, initial, []Event{event}, nil); err == nil {
		t.Fatal("foreign journal accepted")
	}
}

func TestReduceRejectsNegativeDispatchSeq(t *testing.T) {
	p := fixture(t, false)
	s := start(t, p)
	s.DispatchSeq = -1
	if _, _, err := Reduce(p, s, observed(s), nil); err == nil {
		t.Fatal("negative dispatch_seq accepted")
	}
}

func TestDispatchSeqMonotonicAcrossRecoveriesApprovalsAndRetries(t *testing.T) {
	c := Capability{
		SchemaVersion: 1, ID: "dispatch_seq", Revision: "1", Application: "bank",
		Targets: map[string]Selector{
			"dismiss": {Role: "button", Name: "Dismiss"},
			"search":  {Role: "button", Name: "Search"},
			"submit":  {Role: "button", Name: "Submit"},
			"balance": {Role: "text_field", Name: "Balance"},
		},
		Recoveries: []Recovery{{
			ID:     "dismiss_overlay",
			When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "exists"}},
			Action: RecoveryAction{Kind: "press", Target: "dismiss"},
			Max:    2,
		}},
		Limits: DefaultLimits(),
		Steps: []Step{
			{ID: "search", Kind: "press", Target: "search", Effect: "read"},
			{ID: "submit", Kind: "press", Target: "submit", Effect: "change"},
			{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
			{ID: "ok", Kind: "conclude", Outcome: "success"},
		},
		Outputs:  []OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "balance"}},
		Outcomes: []OutcomeDef{{ID: "success", Kind: "success", Description: "ok", Outputs: []string{"balance"}}},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := start(t, p)
	if s.DispatchSeq != 0 {
		t.Fatalf("expected initial DispatchSeq=0, got %d", s.DispatchSeq)
	}
	seenIDs := map[string]bool{}
	recordAct := func(cmds []Command) {
		t.Helper()
		if len(cmds) != 1 || cmds[0].Kind != "act" {
			t.Fatalf("expected single act command, got %+v", cmds)
		}
		id := cmds[0].ActionID
		if id == "" || len(id) > maxActionIDBytes {
			t.Fatalf("invalid action ID length: %q (%d)", id, len(id))
		}
		if seenIDs[id] {
			t.Fatalf("duplicate act ActionID emitted: %q", id)
		}
		seenIDs[id] = true
	}

	// Two declared recoveries on step "search".
	for i := 1; i <= 2; i++ {
		e := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: fmt.Sprintf("rec-obs-%d", i), Target: "search", Matches: 0, Complete: true, Value: Value{Type: "string", Text: "blocked"}}}
		var cmds []Command
		s, cmds, err = Reduce(p, s, e, nil)
		if err != nil {
			t.Fatalf("recovery %d: %v", i, err)
		}
		if s.DispatchSeq != i {
			t.Fatalf("recovery %d: DispatchSeq=%d, want %d", i, s.DispatchSeq, i)
		}
		recordAct(cmds)

		r := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "receipt", ActionID: cmds[0].ActionID, Delivery: "sent"}
		s, cmds, err = Reduce(p, s, r, nil)
		if err != nil || s.Phase != Observing || len(cmds) != 1 || cmds[0].Kind != "observe" {
			t.Fatalf("recovery %d receipt: %+v %+v %v", i, s, cmds, err)
		}
		if cmds[0].Refocus {
			t.Fatalf("recovery %d reobserve unexpectedly set Refocus", i)
		}
	}

	// Normal step action on "search", then a pre-dispatch not_sent retry.
	obs := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: "search-1", TargetID: "n-search", Matches: 1, Complete: true, Actionable: true}}
	s, cmds, err := Reduce(p, s, obs, nil)
	if err != nil || s.DispatchSeq != 3 {
		t.Fatalf("search act: %+v %v", s, err)
	}
	recordAct(cmds)

	notSent := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "receipt", ActionID: cmds[0].ActionID, Delivery: "not_sent", FailureCode: string(FailureWindowChanged), Reason: "moved"}
	s, cmds, err = Reduce(p, s, notSent, nil)
	if err != nil || s.ActionAttempt != 1 || !cmds[0].Refocus {
		t.Fatalf("not_sent retry should advance ActionAttempt and set Refocus: %+v %+v %v", s, cmds, err)
	}

	// Second attempt on "search" succeeds.
	obs2 := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: "search-2", TargetID: "n-search", Matches: 1, Complete: true, Actionable: true}}
	s, cmds, err = Reduce(p, s, obs2, nil)
	if err != nil || s.DispatchSeq != 4 {
		t.Fatalf("search retry act: %+v %v", s, err)
	}
	recordAct(cmds)

	sent := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "receipt", ActionID: cmds[0].ActionID, Delivery: "sent"}
	s, _, err = Reduce(p, s, sent, nil)
	if err != nil || s.Phase != PostAction {
		t.Fatalf("search sent: %+v %v", s, err)
	}
	post := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: "post-search", Complete: true}}
	s, _, err = Reduce(p, s, post, nil)
	if err != nil || s.StepIndex != 1 || s.DispatchSeq != 4 || s.ActionAttempt != 0 {
		t.Fatalf("advance must preserve DispatchSeq and reset ActionAttempt: %+v %v", s, err)
	}

	// Approved action on "submit".
	obsSubmit := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: "submit-1", TargetID: "n-submit", Matches: 1, Complete: true, Actionable: true}}
	s, cmds, err = Reduce(p, s, obsSubmit, nil)
	if err != nil || s.Phase != AwaitingApproval || s.DispatchSeq != 4 || cmds[0].Kind != "request_approval" {
		t.Fatalf("request_approval: %+v %+v %v", s, cmds, err)
	}
	approve := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "approve", ActionID: s.ActionID(p), Observation: s.Observation}
	s, cmds, err = Reduce(p, s, approve, nil)
	if err != nil || s.DispatchSeq != 5 {
		t.Fatalf("approve act: %+v %v", s, err)
	}
	recordAct(cmds)

	sentSubmit := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "receipt", ActionID: cmds[0].ActionID, Delivery: "sent"}
	s, _, err = Reduce(p, s, sentSubmit, nil)
	if err != nil {
		t.Fatal(err)
	}
	postSubmit := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: "post-submit", Complete: true}}
	s, _, err = Reduce(p, s, postSubmit, nil)
	if err != nil || s.StepIndex != 2 || s.DispatchSeq != 5 {
		t.Fatalf("advance after submit: %+v %v", s, err)
	}

	// Extract and conclude preserve DispatchSeq.
	extract := Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, Kind: "observed", ActionID: s.ActionID(p), Observation: Observation{ID: "bal-1", TargetID: "n-bal", Matches: 1, Complete: true, Value: Value{Type: "money", Integer: 125000, Currency: "USD"}}}
	s, _, err = Reduce(p, s, extract, nil)
	if err != nil || s.Phase != Completed || s.DispatchSeq != 5 {
		t.Fatalf("finishConclude must preserve DispatchSeq: %+v %v", s, err)
	}
	if len(seenIDs) != 5 {
		t.Fatalf("expected 5 unique act ActionIDs, got %d: %v", len(seenIDs), seenIDs)
	}
}

func TestActionIDBoundedAt160Bytes(t *testing.T) {
	longStep := "s" + strings.Repeat("x", 95)
	c := Capability{
		SchemaVersion: 1, ID: "long", Revision: "1", Application: "bank",
		Targets: map[string]Selector{"t": {Role: "button", Name: "T"}},
		Limits:  DefaultLimits(),
		Steps: []Step{
			{ID: longStep, Kind: "press", Target: "t", Effect: "read"},
			{ID: "done", Kind: "assert", Target: "t", Effect: "read", Predicate: Predicate{Op: "exists"}},
		},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewState(p, strings.Repeat("r", 80), "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	s.DispatchSeq = 1
	id1 := s.ActionID(p)
	s.DispatchSeq = 2
	id2 := s.ActionID(p)
	if len(id1) == 0 || len(id1) > maxActionIDBytes || len(id2) == 0 || len(id2) > maxActionIDBytes {
		t.Fatalf("ActionID exceeded 160 bytes: len(%q)=%d, len(%q)=%d", id1, len(id1), id2, len(id2))
	}
	if id1 == id2 {
		t.Fatalf("bounded ActionIDs collided: %q", id1)
	}
}

func TestReplayRejectsMismatchedActionID(t *testing.T) {
	p := fixture(t, false)
	initial, err := NewState(p, "run", "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	events := []Event{
		{Sequence: 1, RunID: "run", SessionID: "session", Epoch: 1, Kind: "start"},
		{Sequence: 2, RunID: "run", SessionID: "session", Epoch: 1, Kind: "observed", ActionID: "run:search", Observation: Observation{ID: "obs1", TargetID: "node1", Matches: 1, Complete: true, Actionable: true}},
		{Sequence: 3, RunID: "run", SessionID: "session", Epoch: 1, Kind: "receipt", ActionID: "run:wrong", Delivery: "sent"},
	}
	if _, err := Replay(p, initial, events, nil); err == nil {
		t.Fatal("replay accepted mismatched action_id")
	}
}

func TestApprovalChangedDedicatedBudgetResumeAndActionLimit(t *testing.T) {
	c := Capability{
		SchemaVersion: 1, ID: "approval.budget", Revision: "1", Application: "bank",
		Targets: map[string]Selector{
			"submit":  {Role: "button", Name: "Submit"},
			"balance": {Role: "text_field", Name: "Balance"},
		},
		Limits: Limits{
			MaxActions:          5,
			ActiveSeconds:       300,
			ObservationAttempts: 4,
			InterventionSeconds: 600,
			MaxApprovalRetries:  2,
		},
		Steps: []Step{
			{ID: "submit", Kind: "press", Target: "submit", Effect: "change"},
			{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
		},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := start(t, p) // Actions=1

	// Helper to drive Observing -> AwaitingApproval -> Acting -> approval_changed.
	triggerDrift := func(cur State) (State, []Command) {
		t.Helper()
		obs := Event{Sequence: cur.Sequence + 1, RunID: cur.RunID, SessionID: cur.SessionID, Epoch: cur.Epoch, Kind: "observed", ActionID: cur.ActionID(p), Observation: Observation{ID: fmt.Sprintf("obs-%d", cur.Sequence), TargetID: "n-submit", Matches: 1, Complete: true, Actionable: true}}
		cur = mustReduce(t, p, cur, obs)
		if cur.Phase != AwaitingApproval {
			t.Fatalf("expected AwaitingApproval, got %+v", cur)
		}
		approve := Event{Sequence: cur.Sequence + 1, RunID: cur.RunID, SessionID: cur.SessionID, Epoch: cur.Epoch, Kind: "approve", ActionID: cur.ActionID(p), Observation: cur.Observation}
		cur = mustReduce(t, p, cur, approve)
		changed := Event{Sequence: cur.Sequence + 1, RunID: cur.RunID, SessionID: cur.SessionID, Epoch: cur.Epoch, Kind: "approval_changed", ActionID: cur.ActionID(p), Reason: "form drifted"}
		next, cmds, err := Reduce(p, cur, changed, nil)
		if err != nil {
			t.Fatalf("approval_changed failed: %v", err)
		}
		return next, cmds
	}

	// Drift 1: ApprovalAttempts=1 (<2), Actions=2, reobserves with DelayMillis=200 and Refocus=true.
	var cmds []Command
	s, cmds = triggerDrift(s)
	if s.Phase != Observing || s.ApprovalAttempts != 1 || s.Actions != 2 || s.ActionAttempt != 0 || s.Cause != FailureStateChanged || s.Observation.ID != "" {
		t.Fatalf("unexpected state after drift 1: %+v", s)
	}
	if len(cmds) != 1 || cmds[0].Kind != "observe" || cmds[0].DelayMillis != 200 || !cmds[0].Refocus {
		t.Fatalf("unexpected command after drift 1: %+v", cmds)
	}

	// Drift 2: hits MaxApprovalRetries=2 -> Paused with ResumePhase=Observing, Cause=FailureStateChanged, ActionAttempt still 0.
	s, cmds = triggerDrift(s)
	if s.Phase != Paused || s.ResumePhase != Observing || s.ApprovalAttempts != 2 || s.Actions != 3 || s.ActionAttempt != 0 || s.Cause != FailureStateChanged || len(cmds) != 0 {
		t.Fatalf("expected pause at approval retry cap, got state=%+v cmds=%+v", s, cmds)
	}

	// ValidateResume allows resume because ActionAttempt was not incremented.
	if err := s.ValidateResume(p); err != nil {
		t.Fatalf("ValidateResume rejected approval-drift pause: %v", err)
	}
	// Out-of-bounds ApprovalAttempts is rejected by Reduce.
	bad := s.Clone()
	bad.ApprovalAttempts = 3
	if _, _, err := Reduce(p, bad, Event{Sequence: bad.Sequence + 1, RunID: bad.RunID, SessionID: bad.SessionID, Epoch: bad.Epoch, Kind: "cancel"}, nil); err == nil {
		t.Fatal("Reduce accepted out-of-bounds ApprovalAttempts")
	}

	// Resume resets ApprovalAttempts to 0 while keeping Actions=3.
	s, cmds, err = Reduce(p, s, Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, NextEpoch: s.Epoch + 1, Kind: "resume"}, nil)
	if err != nil || s.Phase != Observing || s.ApprovalAttempts != 0 || s.Actions != 3 || len(cmds) != 1 || cmds[0].Kind != "observe" {
		t.Fatalf("unexpected state after resume: %+v %+v %v", s, cmds, err)
	}

	// Branch 1: Operator reconciled form -> approval succeeds and advance resets ApprovalAttempts.
	reconciled := s.Clone()
	reconciled, _ = triggerDrift(reconciled) // ApprovalAttempts=1, Actions=4
	obsOK := Event{Sequence: reconciled.Sequence + 1, RunID: reconciled.RunID, SessionID: reconciled.SessionID, Epoch: reconciled.Epoch, Kind: "observed", ActionID: reconciled.ActionID(p), Observation: Observation{ID: "obs-ok", TargetID: "n-submit", Matches: 1, Complete: true, Actionable: true}}
	reconciled = mustReduce(t, p, reconciled, obsOK)
	approveOK := Event{Sequence: reconciled.Sequence + 1, RunID: reconciled.RunID, SessionID: reconciled.SessionID, Epoch: reconciled.Epoch, Kind: "approve", ActionID: reconciled.ActionID(p), Observation: reconciled.Observation}
	reconciled = mustReduce(t, p, reconciled, approveOK)
	sentOK := Event{Sequence: reconciled.Sequence + 1, RunID: reconciled.RunID, SessionID: reconciled.SessionID, Epoch: reconciled.Epoch, Kind: "receipt", ActionID: reconciled.ActionID(p), Delivery: "sent"}
	reconciled = mustReduce(t, p, reconciled, sentOK)
	postOK := Event{Sequence: reconciled.Sequence + 1, RunID: reconciled.RunID, SessionID: reconciled.SessionID, Epoch: reconciled.Epoch, Kind: "observed", ActionID: reconciled.ActionID(p), Observation: Observation{ID: "post-ok", Complete: true}}
	reconciled = mustReduce(t, p, reconciled, postOK)
	if reconciled.StepIndex != 1 || reconciled.ApprovalAttempts != 0 {
		t.Fatalf("advance did not reset ApprovalAttempts: %+v", reconciled)
	}

	// Branch 2: Drift continues across resumes -> Actions exceeds MaxActions=5 and fails with FailureActionLimit.
	s, _ = triggerDrift(s) // ApprovalAttempts=1, Actions=4
	s, _ = triggerDrift(s) // ApprovalAttempts=2, Actions=5 -> Paused
	if s.Phase != Paused || s.Actions != 5 {
		t.Fatalf("expected Paused at Actions=5, got %+v", s)
	}
	s = mustReduce(t, p, s, Event{Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch, NextEpoch: s.Epoch + 1, Kind: "resume"})
	s, cmds = triggerDrift(s) // Actions=6 > MaxActions=5 -> Failed with FailureActionLimit
	if s.Phase != Failed || s.Cause != FailureActionLimit || len(cmds) != 0 {
		t.Fatalf("expected Failed(FailureActionLimit), got state=%+v cmds=%+v", s, cmds)
	}
}

// At the deadline, an act that the host says it did not dispatch is a failure
// and not an open question. Only its own word closes the question.
func TestDeadlineBelievesOnlyItsOwnNotSent(t *testing.T) {
	p := fixture(t, false)
	acting, _, err := Reduce(p, start(t, p), observed(start(t, p)), nil)
	if err != nil || acting.Phase != Acting {
		t.Fatalf("%+v %v", acting, err)
	}
	late := int64(p.Capability().Limits.ActiveSeconds)*1000 + 1
	for _, tc := range []struct {
		kind, delivery string
		foreign        bool
		want           Phase
	}{
		{"receipt", "not_sent", false, Failed},
		{"cancel", "not_sent", false, Failed},
		{"pause", "not_sent", false, Failed},
		{"error", "not_sent", false, Failed},
		{"receipt", "not_sent", true, Unknown},
		{"receipt", "sent", false, Unknown},
		{"receipt", "unknown", false, Unknown},
		{"cancel", "", false, Unknown},
		{"cancel", "unknown", false, Unknown},
		{"error", "", false, Unknown},
	} {
		e := inputEvent(acting, tc.kind)
		e.ElapsedMillis, e.Delivery = late, tc.delivery
		if tc.kind != "receipt" {
			e.ActionID = ""
		}
		if tc.foreign {
			e.ActionID = "run:other"
		}
		s, _, err := Reduce(p, acting, e, nil)
		if err != nil || s.Phase != tc.want || s.Cause != FailureDeadline {
			t.Errorf("%s %q (foreign %v): phase = %s, cause = %s, err = %v, want %s", tc.kind, tc.delivery, tc.foreign, s.Phase, s.Cause, err, tc.want)
		}
	}
}
