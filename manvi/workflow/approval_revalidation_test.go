package workflow

import (
	"fmt"
	"strings"
	"testing"
)

func TestApprovalChangedRetryAccountingAndExhaustion(t *testing.T) {
	p := fixture(t, true)
	limits := p.Capability().Limits
	s := start(t, p)

	for attempt := 1; attempt <= limits.ObservationAttempts; attempt++ {
		var err error
		s, _, err = Reduce(p, s, observed(s), nil)
		if err != nil || s.Phase != AwaitingApproval {
			t.Fatalf("attempt %d observe: phase=%s err=%v", attempt, s.Phase, err)
		}
		approve := inputEvent(s, "approve")
		approve.Observation = s.Observation
		s, _, err = Reduce(p, s, approve, nil)
		if err != nil || s.Phase != Acting {
			t.Fatalf("attempt %d approve: phase=%s err=%v", attempt, s.Phase, err)
		}

		changed := inputEvent(s, "approval_changed")
		changed.Reason = "private form value drifted"
		next, cmds, err := Reduce(p, s, changed, nil)
		if err != nil {
			t.Fatalf("attempt %d approval_changed err: %v", attempt, err)
		}
		s = next

		if s.ActionAttempt != attempt {
			t.Fatalf("attempt %d: ActionAttempt = %d, want %d", attempt, s.ActionAttempt, attempt)
		}
		if s.Observation.ID != "" {
			t.Fatalf("attempt %d: Observation not cleared: %+v", attempt, s.Observation)
		}
		if s.Attempts != 0 || s.ActiveRecovery != "" {
			t.Fatalf("attempt %d: Attempts=%d ActiveRecovery=%q, want 0 and empty", attempt, s.Attempts, s.ActiveRecovery)
		}
		if s.Cause != FailureStateChanged {
			t.Fatalf("attempt %d: Cause = %q, want %q", attempt, s.Cause, FailureStateChanged)
		}

		if attempt < limits.ObservationAttempts {
			if s.Phase != Observing {
				t.Fatalf("attempt %d: Phase = %s, want %s", attempt, s.Phase, Observing)
			}
			if s.Actions != 1+attempt {
				t.Fatalf("attempt %d: Actions = %d, want %d", attempt, s.Actions, 1+attempt)
			}
			if len(cmds) != 1 || cmds[0].Kind != "observe" {
				t.Fatalf("attempt %d: commands = %+v, want single observe", attempt, cmds)
			}
			if cmds[0].DelayMillis != 200 {
				t.Fatalf("attempt %d: DelayMillis = %d, want 200", attempt, cmds[0].DelayMillis)
			}
			if !cmds[0].Refocus {
				t.Fatalf("attempt %d: Refocus = false, want true", attempt)
			}
			wantAttemptTag := fmt.Sprintf(":attempt:%d", attempt+1)
			if cmds[0].ActionID != s.ActionID(p) || !strings.Contains(cmds[0].ActionID, wantAttemptTag) {
				t.Fatalf("attempt %d: ActionID = %q, want %q containing %q", attempt, cmds[0].ActionID, s.ActionID(p), wantAttemptTag)
			}
		} else {
			if s.Phase != Paused {
				t.Fatalf("exhausted: Phase = %s, want %s", s.Phase, Paused)
			}
			if s.ResumePhase != Observing {
				t.Fatalf("exhausted: ResumePhase = %s, want %s", s.ResumePhase, Observing)
			}
			if len(cmds) != 0 {
				t.Fatalf("exhausted: commands = %+v, want none", cmds)
			}
			if err := s.ValidateResume(p); err == nil {
				t.Fatal("ValidateResume accepted approval_changed exhaustion")
			}
			resume := inputEvent(s, "resume")
			resume.NextEpoch = s.Epoch + 1
			if _, _, err := Reduce(p, s, resume, nil); err == nil {
				t.Fatal("Reduce accepted resume after approval_changed exhaustion")
			}
			res := ResultFromState(p, s)
			if res.Kind != ResultRecoverableExhausted || res.Failure == nil || res.Failure.Code != FailureStateChanged {
				t.Fatalf("ResultFromState = %+v, want %s/%s", res, ResultRecoverableExhausted, FailureStateChanged)
			}
		}
	}
}

func TestApprovalChangedEnforcesMaxActions(t *testing.T) {
	p := fixture(t, true)
	s := start(t, p)
	s.Actions = p.Capability().Limits.MaxActions

	var err error
	s, _, err = Reduce(p, s, observed(s), nil)
	if err != nil || s.Phase != AwaitingApproval {
		t.Fatalf("observe: phase=%s err=%v", s.Phase, err)
	}
	approve := inputEvent(s, "approve")
	approve.Observation = s.Observation
	s, _, err = Reduce(p, s, approve, nil)
	if err != nil || s.Phase != Acting {
		t.Fatalf("approve: phase=%s err=%v", s.Phase, err)
	}

	changed := inputEvent(s, "approval_changed")
	changed.Reason = "state changed"
	next, cmds, err := Reduce(p, s, changed, nil)
	if err != nil {
		t.Fatalf("approval_changed err: %v", err)
	}
	if next.Phase != Failed || next.Cause != FailureActionLimit || len(cmds) != 0 {
		t.Fatalf("got phase=%s cause=%q cmds=%+v, want failed/%s/none", next.Phase, next.Cause, cmds, FailureActionLimit)
	}
	res := ResultFromState(p, next)
	if res.Kind != ResultHardFailure || res.Failure == nil || res.Failure.Code != FailureActionLimit {
		t.Fatalf("ResultFromState = %+v, want %s/%s", res, ResultHardFailure, FailureActionLimit)
	}
}
