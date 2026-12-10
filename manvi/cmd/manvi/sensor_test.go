package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// fakeVerifier stands in for the repository-backed check so these tests can be
// about the sensor's decisions — when to skip, when to bounce, when to escalate,
// what to record — rather than about git and a Rust binary.
type fakeVerifier struct {
	report devcouncil.PathReport
	// queue, when non-empty, is consumed one report per call before report is
	// used.
	queue   []devcouncil.PathReport
	missing []string
	// gotPaths records what the check was actually handed, which is how the
	// filtering assertions are made.
	gotPaths []string
	gotCmd   string
	calls    int
	// gotBaseline records the baseline the sensor handed over, so a test can
	// assert that the tree recorded at turn start is the one the check used.
	gotBaseline devcouncil.Baseline
	// baseline is what CaptureBaseline hands back.
	baseline devcouncil.Baseline
	captures int
}

func (f *fakeVerifier) CaptureBaseline(_ context.Context) devcouncil.Baseline {
	f.captures++
	return f.baseline
}

func (f *fakeVerifier) VerifyPaths(_ context.Context, paths []string, command string, baseline devcouncil.Baseline) devcouncil.PathReport {
	f.calls++
	f.gotPaths = append([]string(nil), paths...)
	f.gotCmd = command
	f.gotBaseline = baseline
	// A queue models a check whose answer changes between looks, which is the
	// ordinary case the bounce exists for: it fails, the model fixes it, it
	// passes. A single fixed report cannot express that.
	if len(f.queue) > 0 {
		next := f.queue[0]
		f.queue = f.queue[1:]
		return next
	}
	return f.report
}

func (f *fakeVerifier) ExistingPaths(paths []string) (present, missing []string) {
	for _, p := range paths {
		if contains(f.missing, p) {
			continue
		}
		present = append(present, p)
	}
	return present, f.missing
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func newSensor(t *testing.T, v pathVerifier) (*sensor, *session.Log) {
	t.Helper()
	log := session.NewLog()
	return &sensor{native: v, log: log}, log
}

func reports(t *testing.T, log *session.Log) []session.VerifyReportData {
	t.Helper()
	var out []session.VerifyReportData
	for _, e := range log.Events() {
		if e.Type != session.VerifyReport {
			continue
		}
		var d session.VerifyReportData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatalf("decode verify report: %v", err)
		}
		out = append(out, d)
	}
	return out
}

// A turn that changed nothing is not verified, and says so. The distinction
// this pins is the one the whole design turns on: "not owed" is recorded, so a
// reader can tell it from "did not happen".
func TestSensorSkipsATurnThatChangedNothing(t *testing.T) {
	v := &fakeVerifier{}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorSkipped {
		t.Fatalf("verdict = %q, want skipped", e.Verdict)
	}
	if v.calls != 0 {
		t.Fatalf("the verifier ran %d times on a turn that changed nothing", v.calls)
	}
	if got := reports(t, log); len(got) != 1 || got[0].Verdict != "skipped" {
		t.Fatalf("reports = %+v, want one skipped record", got)
	}
}

// The bit that made this worth building. A turn that ran a mutating tool and
// wrote no file — a shell command — must not be reported as verified.
func TestSensorDegradesWhenItCannotSeeWhatChanged(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Mutated: true, UnenumeratedEffects: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorDegraded {
		t.Fatalf("verdict = %q, want degraded: nothing named a file, so nothing was examined", e.Verdict)
	}
	got := reports(t, log)
	if len(got) != 1 || len(got[0].Degraded) == 0 {
		t.Fatalf("reports = %+v, want a recorded degradation", got)
	}
}

// The same case with an operator command configured: now something did check
// the change, so the pass is real.
func TestSensorUsesTheOperatorCommandWhenNoPathsAreKnown(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{
		Verdict: devcouncil.VerdictPassed, Source: "operator verification command",
	}}
	s, _ := newSensor(t, v)
	s.command = "go test ./..."

	e := &agent.TurnStopping{Turn: 1, Mutated: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorPassed {
		t.Fatalf("verdict = %q, want passed", e.Verdict)
	}
	if v.gotCmd != "go test ./..." {
		t.Fatalf("the verifier was handed command %q", v.gotCmd)
	}
}

// A failure records the findings in session.VerifyReport and sets Verdict to
// SensorFailed without spawning any critic subagent or bouncing.
func TestSensorRecordsFailedFindingsWithoutAutoCritic(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{
		Verdict:  devcouncil.VerdictFailed,
		Findings: []string{"a.go: the error is discarded"},
		Examined: []string{"a.go"},
	}}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorFailed {
		t.Fatalf("verdict = %q, want failed", e.Verdict)
	}
	got := reports(t, log)
	if len(got) != 1 || got[0].Verdict != "failed" {
		t.Fatalf("reports = %+v", got)
	}
	if len(got[0].Findings) != 1 || got[0].Findings[0] != "a.go: the error is discarded" {
		t.Fatalf("findings = %+v, want recorded finding", got[0].Findings)
	}
}

// A truncated answer is not a finished one, whether or not anything was written.
func TestSensorRecordsATruncatedAnswer(t *testing.T) {
	v := &fakeVerifier{}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Truncated: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorFailed {
		t.Fatalf("verdict = %q, want failed", e.Verdict)
	}
	if !e.Unexamined {
		t.Fatal("expected Unexamined=true for truncated answer")
	}
	got := reports(t, log)
	if len(got) != 1 || got[0].Source != "output cap" {
		t.Fatalf("reports = %+v, want one output cap report", got)
	}
}

// A deleted path cannot be read by a content gate. It must be excluded from the
// examined set and named as an exclusion.
func TestSensorSeparatesDeletedPaths(t *testing.T) {
	v := &fakeVerifier{
		report:  devcouncil.PathReport{Verdict: devcouncil.VerdictPassed},
		missing: []string{"gone.go"},
	}
	s, _ := newSensor(t, v)

	e := &agent.TurnStopping{
		Turn: 1, Mutated: true, Wrote: []string{"kept.go", "gone.go"},
	}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if len(v.gotPaths) != 1 || v.gotPaths[0] != "kept.go" {
		t.Fatalf("the verifier was handed %v, want only the paths still on disk", v.gotPaths)
	}
}

// An incomplete path list is a check with a hole in it, and the hole travels
// into the record whatever the verdict was.
func TestSensorRecordsATruncatedPathList(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{
		Turn: 1, Mutated: true, Wrote: []string{"a.go"}, WroteTruncated: true,
	}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	got := reports(t, log)
	if len(got) != 1 {
		t.Fatalf("reports = %+v", got)
	}
	var found bool
	for _, d := range got[0].Degraded {
		if strings.Contains(d, "incomplete") {
			found = true
		}
	}
	if !found {
		t.Fatalf("a truncated path list left no trace: %+v", got[0])
	}
}

// A verdict this build does not recognise is not evidence that anything passed.
func TestSensorTreatsAnUnknownVerdictAsDegraded(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{Verdict: "something-new"}}
	s, _ := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorDegraded {
		t.Fatalf("verdict = %q, want degraded for an unrecognised result", e.Verdict)
	}
}

// With no verifier attached at all, the answer is degraded — never a pass.
func TestSensorWithNoVerifierIsDegraded(t *testing.T) {
	s := &sensor{log: session.NewLog()}
	e := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorDegraded {
		t.Fatalf("verdict = %q with no verifier attached, want degraded", e.Verdict)
	}
}

// Repeated checks within the same turn keep the turn's captured baseline.
func TestRecheckKeepsTheTurnsBaseline(t *testing.T) {
	v := &fakeVerifier{
		queue: []devcouncil.PathReport{
			{Verdict: devcouncil.VerdictFailed, Findings: []string{"x"}},
			{Verdict: devcouncil.VerdictPassed},
		},
		baseline: devcouncil.Baseline{Tree: "deadbeef"},
	}
	s, _ := newSensor(t, v)
	if err := s.begin(context.Background(), &agent.TurnStarting{Turn: 1}); err != nil {
		t.Fatal(err)
	}
	for check := 0; check < 2; check++ {
		e := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}}
		if err := s.check(context.Background(), e); err != nil {
			t.Fatal(err)
		}
		if v.gotBaseline.Tree != "deadbeef" {
			t.Fatalf("check %d (same turn) ran against baseline %+v, want the turn's captured tree",
				check+1, v.gotBaseline)
		}
		if check == 1 && e.Verdict != agent.SensorPassed {
			t.Fatalf("re-check verdict = %q, want passed", e.Verdict)
		}
	}
}

// A new TurnStarting replaces the baseline; a turn that never started has none
// even when an earlier turn did.
func TestBaselineFollowsTheTurnNumber(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed},
		baseline: devcouncil.Baseline{Tree: "turn1"}}
	s, _ := newSensor(t, v)
	_ = s.begin(context.Background(), &agent.TurnStarting{Turn: 1})
	// Turn 1's recording runs beside the test; it is awaited before the fake it
	// reads is changed for turn 2.
	if _, err := s.await(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	v.baseline = devcouncil.Baseline{Tree: "turn2"}
	_ = s.begin(context.Background(), &agent.TurnStarting{Turn: 2})
	_ = s.check(context.Background(), &agent.TurnStopping{Turn: 2, Mutated: true, Wrote: []string{"a.go"}})
	if v.gotBaseline.Tree != "turn2" {
		t.Fatalf("turn 2 checked against %+v", v.gotBaseline)
	}
	_ = s.check(context.Background(), &agent.TurnStopping{Turn: 3, Mutated: true, Wrote: []string{"a.go"}})
	if v.gotBaseline.Captured() || v.gotBaseline.Note == "" {
		t.Fatalf("turn 3 never started and must not inherit a baseline: %+v", v.gotBaseline)
	}
}
