package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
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

type stubTurnStoppingPolicy struct {
	calls  int
	inject string
	got    devcouncil.PathReport
}

func (p *stubTurnStoppingPolicy) OnTurnStopping(_ context.Context, _ *agent.TurnStopping, report devcouncil.PathReport) string {
	p.calls++
	p.got = report
	return p.inject
}

func newSensor(t *testing.T, v pathVerifier) (*sensor, *session.Log) {
	t.Helper()
	log := session.NewLog()
	return &sensor{native: v, log: log, flags: nil}, log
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
	if e.Inject != "" {
		t.Fatalf("a read-only turn was bounced: %q", e.Inject)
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
	if e.Inject != "" {
		t.Fatal("a degraded check bounced the model, which cannot fix a missing file list")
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

// By default (no TurnStoppingPolicy attached), the sensor reports VerifyPaths
// findings in session.VerifyReport without bouncing the turn or auto-spawning
// a critic sub-agent.
func TestSensorDefaultReportsFindingsWithoutBouncingOrCritic(t *testing.T) {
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
	if e.Inject != "" {
		t.Fatalf("default sensor bounced the turn: %q", e.Inject)
	}
	got := reports(t, log)
	if len(got) != 1 || got[0].Verdict != "failed" || len(got[0].Findings) != 1 || got[0].Findings[0] != "a.go: the error is discarded" {
		t.Fatalf("reports = %+v", got)
	}
}

// A pluggable TurnStoppingPolicy receives the structured PathReport and decides
// whether to inject a bounce message.
func TestSensorPluggableTurnStoppingPolicy(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{
		Verdict:  devcouncil.VerdictFailed,
		Findings: []string{"a.go: missing check"},
		Examined: []string{"a.go"},
	}}
	policy := &stubTurnStoppingPolicy{inject: "custom policy bounce"}
	s, log := newSensor(t, v)
	s.policy = policy

	e := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if policy.calls != 1 {
		t.Fatalf("policy calls = %d, want 1", policy.calls)
	}
	if len(policy.got.Findings) != 1 || policy.got.Findings[0] != "a.go: missing check" {
		t.Fatalf("policy received report %+v", policy.got)
	}
	if e.Inject != "custom policy bounce" {
		t.Fatalf("e.Inject = %q, want custom policy bounce", e.Inject)
	}
	if got := reports(t, log); len(got) != 1 || got[0].Verdict != "failed" {
		t.Fatalf("reports = %+v", got)
	}
}

// An operator-selected harness.spec post_turn policy enforces its bounce limit,
// names the declarative review skill on demand, and respects agents.ResolveBounds.
func TestSpecPostTurnPolicyRespectsBounceLimitSkillAndBounds(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{
		Verdict:  devcouncil.VerdictFailed,
		Findings: []string{"a.go: the error is discarded"},
		Examined: []string{"a.go"},
	}}
	reg := registryWith(t, map[string]string{"agents.max_spawn_depth": "0"})
	s, _ := newSensor(t, v)
	s.policy = postTurnPolicyFromSpec(&harness.PostTurnPolicy{
		MaxBounces:  1,
		ReviewSkill: "structured-debate",
	}, reg)

	e := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Bounce: 0}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"the error is discarded",
		"harness",
		`"structured-debate"`,
		"devcouncil_load_skill",
		"agents.max_spawn_depth=0",
	} {
		if !strings.Contains(e.Inject, want) {
			t.Errorf("bounce inject missing %q:\n%s", want, e.Inject)
		}
	}

	// At the configured bounce limit, the policy stops injecting.
	e2 := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Bounce: 1}
	if err := s.check(context.Background(), e2); err != nil {
		t.Fatal(err)
	}
	if e2.Inject != "" {
		t.Fatalf("policy injected past max_bounces=1: %q", e2.Inject)
	}
}

// A truncated answer is not a finished one, whether or not anything was written.
func TestSensorBouncesATruncatedAnswer(t *testing.T) {
	v := &fakeVerifier{}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Truncated: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorFailed {
		t.Fatalf("verdict = %q, want failed", e.Verdict)
	}
	if e.Inject == "" || !strings.Contains(e.Inject, "Do not restate what you already said") {
		t.Fatalf("expected existing truncation continuation prompt, got %q", e.Inject)
	}

	// And only once. The second look does not re-bounce on the same fact — the
	// model has already been told, and the cap is what stops a loop.
	e2 := &agent.TurnStopping{Turn: 1, Truncated: true, Bounce: 1}
	if err := s.check(context.Background(), e2); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e2.Inject, "output limit") {
		t.Fatal("the truncation bounce repeated itself")
	}
	if got := reports(t, log); len(got) == 0 {
		t.Fatal("nothing was recorded")
	}
}

func TestSensorTruncatedEmptyUsesEmptyAwarePrompt(t *testing.T) {
	v := &fakeVerifier{}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Truncated: true, Empty: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorFailed {
		t.Fatalf("verdict = %q, want failed", e.Verdict)
	}
	if !e.Unexamined {
		t.Fatal("expected Unexamined = true on truncated empty turn")
	}
	if e.Inject != agent.EmptyBouncePrompt(true) {
		t.Fatalf("inject = %q, want %q", e.Inject, agent.EmptyBouncePrompt(true))
	}
	if strings.Contains(e.Inject, "Do not restate what you already said") {
		t.Fatalf("truncated empty prompt must not refer to missing visible text: %q", e.Inject)
	}
	got := reports(t, log)
	if len(got) != 1 || got[0].Source != "empty output cap" {
		t.Fatalf("reports = %+v, want one empty output cap report", got)
	}
}

// A non-truncated reasoning-only (empty) response bounces once with a prompt
// asking for a visible answer or tool call, records a distinct VerifyReport,
// and does not re-bounce on Bounce >= 1.
func TestSensorBouncesAnEmptyResponseOnce(t *testing.T) {
	v := &fakeVerifier{}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Empty: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorFailed {
		t.Fatalf("verdict = %q, want failed", e.Verdict)
	}
	if !e.Unexamined {
		t.Fatal("expected Unexamined = true for empty-response bounce")
	}
	if e.Inject == "" || !strings.Contains(e.Inject, "visible answer") {
		t.Fatalf("unexpected empty-response bounce inject: %q", e.Inject)
	}
	if v.calls != 0 {
		t.Fatalf("verifier ran %d times on an empty-response bounce", v.calls)
	}

	// Second look on Bounce == 1 must not re-bounce; non-mutating turn skips.
	e2 := &agent.TurnStopping{Turn: 1, Empty: true, Bounce: 1}
	if err := s.check(context.Background(), e2); err != nil {
		t.Fatal(err)
	}
	if e2.Verdict != agent.SensorSkipped {
		t.Fatalf("second-look verdict = %q, want skipped", e2.Verdict)
	}
	if e2.Inject != "" {
		t.Fatalf("empty-response bounce repeated itself: %q", e2.Inject)
	}

	got := reports(t, log)
	if len(got) != 2 {
		t.Fatalf("reports = %+v, want 2 records", got)
	}
	if got[0].Verdict != string(agent.SensorFailed) || got[0].Source != "empty response" || len(got[0].Findings) == 0 {
		t.Fatalf("first report = %+v, want failed empty response with finding", got[0])
	}
	if got[1].Verdict != string(agent.SensorSkipped) {
		t.Fatalf("second report = %+v, want skipped", got[1])
	}
}

// A truncated reasoning-only response bounces once with an empty-aware prompt
// that does not reference prior visible text, and records a distinct source.
func TestSensorBouncesATruncatedEmptyResponseWithEmptyAwarePrompt(t *testing.T) {
	v := &fakeVerifier{}
	s, log := newSensor(t, v)

	e := &agent.TurnStopping{Turn: 1, Truncated: true, Empty: true}
	if err := s.check(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if e.Verdict != agent.SensorFailed || !e.Unexamined {
		t.Fatalf("verdict=%q unexamined=%v, want failed + unexamined", e.Verdict, e.Unexamined)
	}
	if !strings.Contains(e.Inject, "output limit") || !strings.Contains(e.Inject, "visible answer") {
		t.Fatalf("expected empty-aware output-cap prompt, got %q", e.Inject)
	}
	if strings.Contains(e.Inject, "already said") {
		t.Fatalf("truncated empty prompt must not reference prior visible text: %q", e.Inject)
	}

	got := reports(t, log)
	if len(got) != 1 || got[0].Source != "empty output cap" || len(got[0].Findings) == 0 {
		t.Fatalf("reports = %+v, want single empty output cap report with finding", got)
	}
}

// A Final check never injects even if Empty or Truncated is set.
func TestSensorFinalCheckNeverBouncesEmptyOrTruncated(t *testing.T) {
	for _, tc := range []struct {
		name      string
		truncated bool
		empty     bool
	}{
		{"empty", false, true},
		{"truncated", true, false},
		{"truncated and empty", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}}
			s, _ := newSensor(t, v)
			e := &agent.TurnStopping{
				Turn: 1, Mutated: true, Wrote: []string{"a.go"},
				Truncated: tc.truncated, Empty: tc.empty, Final: true,
			}
			if err := s.check(context.Background(), e); err != nil {
				t.Fatal(err)
			}
			if e.Inject != "" {
				t.Fatalf("final check injected %q", e.Inject)
			}
			if v.calls != 1 {
				t.Fatalf("verifier calls = %d, want 1 on final mutated check", v.calls)
			}
		})
	}
}

// A mutated turn whose final response is empty bounces once before verification
// runs, and runs verification on the subsequent look.
func TestSensorBouncesMutatedEmptyTurnBeforeVerification(t *testing.T) {
	v := &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed, Examined: []string{"a.go"}}}
	s, _ := newSensor(t, v)

	e1 := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Empty: true, Bounce: 0}
	if err := s.check(context.Background(), e1); err != nil {
		t.Fatal(err)
	}
	if e1.Verdict != agent.SensorFailed || !e1.Unexamined || e1.Inject == "" {
		t.Fatalf("step 1: verdict=%q unexamined=%v inject=%q", e1.Verdict, e1.Unexamined, e1.Inject)
	}
	if v.calls != 0 {
		t.Fatalf("verifier ran %d times before recovery bounce", v.calls)
	}

	e2 := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Empty: false, Bounce: 1}
	if err := s.check(context.Background(), e2); err != nil {
		t.Fatal(err)
	}
	if e2.Verdict != agent.SensorPassed || e2.Unexamined || e2.Inject != "" {
		t.Fatalf("step 2: verdict=%q unexamined=%v inject=%q", e2.Verdict, e2.Unexamined, e2.Inject)
	}
	if v.calls != 1 {
		t.Fatalf("verifier calls = %d, want 1", v.calls)
	}
}

// Per-turn empty and truncated bounce flags reset when e.Turn advances, so a
// bounce on turn 1 does not suppress recovery on turn 2.
func TestSensorPerTurnBounceFlagsResetOnNewTurn(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		v := &fakeVerifier{}
		s, _ := newSensor(t, v)

		e1 := &agent.TurnStopping{Turn: 1, Empty: true}
		if err := s.check(context.Background(), e1); err != nil {
			t.Fatal(err)
		}
		if e1.Inject == "" {
			t.Fatal("turn 1 first empty response did not bounce")
		}

		// Same turn does not repeat.
		e1Repeat := &agent.TurnStopping{Turn: 1, Empty: true, Bounce: 1}
		if err := s.check(context.Background(), e1Repeat); err != nil {
			t.Fatal(err)
		}
		if e1Repeat.Inject != "" {
			t.Fatalf("turn 1 repeated empty bounce: %q", e1Repeat.Inject)
		}

		// Advancing to turn 2 resets the flag and allows one bounce again.
		e2 := &agent.TurnStopping{Turn: 2, Empty: true}
		if err := s.check(context.Background(), e2); err != nil {
			t.Fatal(err)
		}
		if e2.Verdict != agent.SensorFailed || !e2.Unexamined || e2.Inject != agent.EmptyBouncePrompt(false) {
			t.Fatalf("turn 2 empty: verdict=%q unexamined=%v inject=%q", e2.Verdict, e2.Unexamined, e2.Inject)
		}
	})

	t.Run("truncated", func(t *testing.T) {
		v := &fakeVerifier{}
		s, _ := newSensor(t, v)

		e1 := &agent.TurnStopping{Turn: 1, Truncated: true}
		if err := s.check(context.Background(), e1); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(e1.Inject, "Do not restate what you already said") {
			t.Fatalf("turn 1 truncated inject = %q", e1.Inject)
		}

		e1Repeat := &agent.TurnStopping{Turn: 1, Truncated: true, Bounce: 1}
		if err := s.check(context.Background(), e1Repeat); err != nil {
			t.Fatal(err)
		}
		if e1Repeat.Inject != "" {
			t.Fatalf("turn 1 repeated truncated bounce: %q", e1Repeat.Inject)
		}

		e2 := &agent.TurnStopping{Turn: 2, Truncated: true}
		if err := s.check(context.Background(), e2); err != nil {
			t.Fatal(err)
		}
		if e2.Verdict != agent.SensorFailed || !e2.Unexamined || !strings.Contains(e2.Inject, "Do not restate what you already said") {
			t.Fatalf("turn 2 truncated: verdict=%q unexamined=%v inject=%q", e2.Verdict, e2.Unexamined, e2.Inject)
		}
	})

	t.Run("truncated empty blocks subsequent empty and truncated on same turn then resets", func(t *testing.T) {
		v := &fakeVerifier{}
		s, _ := newSensor(t, v)

		e1 := &agent.TurnStopping{Turn: 1, Truncated: true, Empty: true}
		if err := s.check(context.Background(), e1); err != nil {
			t.Fatal(err)
		}
		if e1.Inject != agent.EmptyBouncePrompt(true) {
			t.Fatalf("turn 1 truncated-empty inject = %q", e1.Inject)
		}

		e1Empty := &agent.TurnStopping{Turn: 1, Empty: true, Bounce: 1}
		if err := s.check(context.Background(), e1Empty); err != nil {
			t.Fatal(err)
		}
		if e1Empty.Inject != "" {
			t.Fatalf("turn 1 empty bounce fired after truncated-empty: %q", e1Empty.Inject)
		}

		e1Trunc := &agent.TurnStopping{Turn: 1, Truncated: true, Bounce: 1}
		if err := s.check(context.Background(), e1Trunc); err != nil {
			t.Fatal(err)
		}
		if e1Trunc.Inject != "" {
			t.Fatalf("turn 1 truncated bounce fired after truncated-empty: %q", e1Trunc.Inject)
		}

		e2 := &agent.TurnStopping{Turn: 2, Truncated: true, Empty: true}
		if err := s.check(context.Background(), e2); err != nil {
			t.Fatal(err)
		}
		if e2.Inject != agent.EmptyBouncePrompt(true) {
			t.Fatalf("turn 2 truncated-empty inject = %q", e2.Inject)
		}
	})
}

// A prior verification bounce on the same turn (Bounce > 0) must not prevent a
// single empty-response recovery bounce, and path verification stays deferred
// until the bounced step emits visible text.
func TestSensorAllowsEmptyBounceAfterPriorVerificationBounce(t *testing.T) {
	v := &fakeVerifier{
		queue: []devcouncil.PathReport{
			{Verdict: devcouncil.VerdictFailed, Findings: []string{"a.go: missing check"}, Examined: []string{"a.go"}},
			{Verdict: devcouncil.VerdictPassed, Examined: []string{"a.go"}},
		},
	}
	policy := &stubTurnStoppingPolicy{inject: "fix a.go"}
	s, log := newSensor(t, v)
	s.policy = policy

	// Step 1: verification fails and policy bounces the turn.
	e1 := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Bounce: 0}
	if err := s.check(context.Background(), e1); err != nil {
		t.Fatal(err)
	}
	if e1.Inject != "fix a.go" || v.calls != 1 {
		t.Fatalf("step 1: inject=%q verifier calls=%d", e1.Inject, v.calls)
	}

	// Step 2: model emits a reasoning-only empty response on Bounce == 1.
	// sensor.check must bounce once for empty without running path verification.
	e2 := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Empty: true, Bounce: 1}
	if err := s.check(context.Background(), e2); err != nil {
		t.Fatal(err)
	}
	if e2.Verdict != agent.SensorFailed || !e2.Unexamined || e2.Inject != agent.EmptyBouncePrompt(false) {
		t.Fatalf("step 2: verdict=%q unexamined=%v inject=%q", e2.Verdict, e2.Unexamined, e2.Inject)
	}
	if v.calls != 1 {
		t.Fatalf("verifier ran during empty bounce after verification bounce: calls=%d, want 1", v.calls)
	}

	// Step 3: model emits visible text; path verification runs and passes.
	e3 := &agent.TurnStopping{Turn: 1, Mutated: true, Wrote: []string{"a.go"}, Empty: false, Bounce: 2}
	if err := s.check(context.Background(), e3); err != nil {
		t.Fatal(err)
	}
	if e3.Verdict != agent.SensorPassed || e3.Unexamined || e3.Inject != "" {
		t.Fatalf("step 3: verdict=%q unexamined=%v inject=%q", e3.Verdict, e3.Unexamined, e3.Inject)
	}
	if v.calls != 2 {
		t.Fatalf("verifier calls = %d, want 2", v.calls)
	}

	got := reports(t, log)
	if len(got) != 3 || got[1].Source != "empty response" || got[2].Verdict != string(agent.SensorPassed) {
		t.Fatalf("reports = %+v, want [failed, empty response, passed]", got)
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

// A failed check bounces and the loop re-checks inside the same turn, with no
// new TurnStarting. The baseline belongs to the turn, not to the first read:
// consumed on read, the re-check ran with "no pre-turn baseline was recorded"
// and could never be anything but degraded.
func TestBounceRecheckKeepsTheTurnsBaseline(t *testing.T) {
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
	for bounce := 0; bounce < 2; bounce++ {
		e := &agent.TurnStopping{Turn: 1, Bounce: bounce, Mutated: true, Wrote: []string{"a.go"}}
		if err := s.check(context.Background(), e); err != nil {
			t.Fatal(err)
		}
		if v.gotBaseline.Tree != "deadbeef" {
			t.Fatalf("check %d (bounce %d, same turn) ran against baseline %+v, want the turn's captured tree",
				bounce+1, bounce, v.gotBaseline)
		}
		if bounce == 1 && e.Verdict != agent.SensorPassed {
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
