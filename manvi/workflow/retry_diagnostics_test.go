package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWaitBackoffAndStructuredRetryDiagnostics(t *testing.T) {
	c := fixture(t, false).Capability()
	c.Limits.ObservationAttempts = 4
	c.Steps = []Step{{
		ID:        "settle",
		Kind:      "wait",
		Target:    "balance",
		Effect:    "read",
		Predicate: Predicate{Op: "not_equals", Expected: Ref{Source: "literal", Literal: Value{Type: "string", Text: "Ready"}}},
	}}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}

	s := start(t, p)
	wantDelays := []int64{250, 500, 1000}
	for i := 0; i < c.Limits.ObservationAttempts; i++ {
		e := observed(s)
		e.ActionID = s.ActionID(p)
		e.Observation.Value = Value{Type: "string", Text: "Ready"}
		next, cmds, err := Reduce(p, s, e, nil)
		if err != nil {
			t.Fatal(err)
		}
		s = next
		if s.Retry == nil {
			t.Fatalf("attempt %d: expected structured Retry diagnostic", i+1)
		}
		if s.Retry.Step != "settle" || s.Retry.Target != "balance" || s.Retry.Cause != FailureCheckpoint || s.Retry.Attempt != i+1 || s.Retry.Budget != 4 {
			t.Fatalf("attempt %d: unexpected retry diagnostic %+v", i+1, s.Retry)
		}
		if s.Retry.Predicate != "not_equals" || s.Retry.Expected != "Ready" || s.Retry.Observed != "Ready" {
			t.Fatalf("attempt %d: unexpected predicate diagnostic %+v", i+1, s.Retry)
		}
		if !strings.Contains(s.Reason, "wait predicate not yet satisfied") || !strings.Contains(s.Reason, "step=settle") {
			t.Fatalf("attempt %d: unexpected reason %q", i+1, s.Reason)
		}
		assertRoundTrip(t, "waitRetry", s)
		if i < len(wantDelays) {
			if len(cmds) != 1 || cmds[0].DelayMillis != wantDelays[i] {
				t.Fatalf("attempt %d: delay = %v, want %d", i+1, cmds, wantDelays[i])
			}
			if s.Retry.DelayMs != wantDelays[i] {
				t.Fatalf("attempt %d: Retry.DelayMs = %d, want %d", i+1, s.Retry.DelayMs, wantDelays[i])
			}
		} else {
			if s.Phase != Paused || len(cmds) != 0 {
				t.Fatalf("expected Paused at budget exhaustion, got phase=%s cmds=%d", s.Phase, len(cmds))
			}
			if s.Retry.DelayMs != 0 {
				t.Fatalf("paused state should not record next DelayMs, got %d", s.Retry.DelayMs)
			}
			res := ResultFromState(p, s)
			if res.Failure == nil || res.Failure.Step != "settle" || res.Failure.Expected != "Ready" || res.Failure.Code != FailureCheckpoint {
				t.Fatalf("unexpected ResultFromState failure: %+v", res.Failure)
			}
		}
	}

	// Satisfying the wait clears Retry and omits it from JSON.
	s = start(t, p)
	e := observed(s)
	e.ActionID = s.ActionID(p)
	e.Observation.Value = Value{Type: "string", Text: "Ready"}
	s, _, err = Reduce(p, s, e, nil)
	if err != nil || s.Retry == nil {
		t.Fatalf("expected retry diagnostic before satisfaction: %v", err)
	}
	e = observed(s)
	e.ActionID = s.ActionID(p)
	e.Observation.Value = Value{Type: "string", Text: "Member found"}
	s, _, err = Reduce(p, s, e, nil)
	if err != nil || s.Phase != Completed || s.Retry != nil {
		t.Fatalf("expected completed state with cleared Retry: phase=%s retry=%+v err=%v", s.Phase, s.Retry, err)
	}
	encoded, err := json.Marshal(s)
	if err != nil || strings.Contains(string(encoded), `"retry"`) {
		t.Fatalf("expected retry omitted after completion: %s (%v)", encoded, err)
	}
}

func TestWaitRetryRedactsSensitiveParameterValues(t *testing.T) {
	c := fixture(t, false).Capability()
	c.Parameters = []Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	c.Steps = []Step{{
		ID:        "wait_member",
		Kind:      "wait",
		Target:    "balance",
		Effect:    "read",
		Predicate: Predicate{Op: "equals", Expected: Ref{Source: "input", Key: "member_id"}},
	}}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]Value{"member_id": {Type: "string", Text: "SECRET-999"}}
	s, err := NewState(p, "run", "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	s, _, err = Reduce(p, s, inputEvent(s, "start"), inputs)
	if err != nil {
		t.Fatal(err)
	}
	e := observed(s)
	e.ActionID = s.ActionID(p)
	e.Observation.Value = Value{Type: "string", Text: "OTHER-111"}
	s, _, err = Reduce(p, s, e, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.Reason, "SECRET-999") || strings.Contains(s.Reason, "OTHER-111") {
		t.Fatalf("sensitive value leaked into Reason: %q", s.Reason)
	}
	if s.Retry == nil || s.Retry.Expected != "[redacted]" || s.Retry.Observed != "[redacted]" {
		t.Fatalf("expected redacted retry diagnostic, got %+v", s.Retry)
	}
}

func TestRetryDiagnosticsStayShort(t *testing.T) {
	long := strings.Repeat("\u00e9", 1000)
	if got := brief(long); len(got) > 203 || !strings.HasPrefix(long, strings.TrimSuffix(got, "...")) {
		t.Fatalf("brief = %d bytes", len(got))
	}
}
