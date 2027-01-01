package computer

import (
	"strings"
	"testing"
	"time"
)

func TestActionClockComputesSixMonotonicClocks(t *testing.T) {
	base := time.Now()
	clk := NewActionClock("step_01", "live")
	clk.SetLabel("Click Search")
	clk.SetStageTimes(
		base,
		base.Add(12*time.Millisecond),  // captureEnd -> obs=12
		base.Add(15*time.Millisecond),  // requestSent -> transport=3
		base.Add(60*time.Millisecond),  // inferenceEnd -> inference=45
		base.Add(62*time.Millisecond),  // dispatchStart
		base.Add(70*time.Millisecond),  // dispatchEnd -> dispatch=8
		base.Add(95*time.Millisecond),  // appResponse -> app_response=25
		base.Add(100*time.Millisecond), // feedbackEnd -> feedback=5
	)
	got := clk.Build()
	if err := got.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if got.ObservationMS != 12 || got.TransportMS != 3 || got.InferenceMS != 45 ||
		got.DispatchMS != 8 || got.AppResponseMS != 25 || got.FeedbackMS != 5 {
		t.Fatalf("unexpected six clocks: %+v", got)
	}
	if got.LineMS != 98 {
		t.Fatalf("LineMS = %d, want 98", got.LineMS)
	}
	if got.TotalMS != 100 {
		t.Fatalf("TotalMS = %d, want 100", got.TotalMS)
	}
	scrubbed := got.Scrub(func(s string) string { return strings.ReplaceAll(s, "Search", "[redacted]") })
	if scrubbed.Label != "Click [redacted]" {
		t.Fatalf("Scrub label = %q, want %q", scrubbed.Label, "Click [redacted]")
	}
}

func TestActionTimingValidateRejectsNegativeAndNUL(t *testing.T) {
	if err := (ActionTiming{ObservationMS: -1}).Validate(); err == nil {
		t.Fatal("accepted negative duration")
	}
	if err := (ActionTiming{Label: "bad\x00label"}).Validate(); err == nil {
		t.Fatal("accepted NUL byte in label")
	}
}

func TestGuideVerbsAllowlistBlocksMutatingVerbs(t *testing.T) {
	for _, allowed := range []string{"observe", "resolve", "resolve_target", "extract", "wait", "branch", "conclude", "highlight", "pointer", "callout", "clear"} {
		if !IsGuideVerb(allowed) {
			t.Errorf("expected %q to be allowed in guide mode", allowed)
		}
	}
	for _, blocked := range []string{"press", "set_value", "type_text", "click", "scroll", "act", "human_act", "focus"} {
		if IsGuideVerb(blocked) {
			t.Errorf("expected mutating verb %q to be blocked in guide mode", blocked)
		}
	}
}

func TestOverlayCommandValidateAndScrub(t *testing.T) {
	x, y := 12.0, 24.0
	b := &Bounds{X: 10, Y: 20, Width: 100, Height: 40}
	valid := []OverlayCommand{
		{ActionID: "a1", Verb: OverlayHighlight, Bounds: b, Label: "Target"},
		{ActionID: "a2", Verb: OverlayPointer, X: &x, Y: &y},
		{ActionID: "a3", Verb: OverlayCallout, Bounds: b, Label: "Enter Member ID"},
		{ActionID: "a4", Verb: OverlayClear},
	}
	for _, cmd := range valid {
		if err := cmd.Validate(); err != nil {
			t.Errorf("valid command %+v failed validation: %v", cmd, err)
		}
	}
	invalid := []OverlayCommand{
		{ActionID: "", Verb: OverlayClear},
		{ActionID: "a1", Verb: "click", Bounds: b},
		{ActionID: "a2", Verb: OverlayHighlight},
		{ActionID: "a3", Verb: OverlayPointer, X: &x},
		{ActionID: "a4", Verb: OverlayCallout, Bounds: b, Label: "   "},
		{ActionID: "a5", Verb: OverlayHighlight, Bounds: &Bounds{X: 0, Y: 0, Width: 0, Height: 10}},
		{ActionID: "a6", Verb: OverlayCallout, Bounds: b, Label: "secret\x00val"},
	}
	for _, cmd := range invalid {
		if err := cmd.Validate(); err == nil {
			t.Errorf("invalid command %+v unexpectedly passed validation", cmd)
		}
	}
	cmd := OverlayCommand{ActionID: "a7", Verb: OverlayCallout, Bounds: b, Label: "Use M-1001 here"}
	scrubbed := cmd.Scrub(func(s string) string { return strings.ReplaceAll(s, "M-1001", "[redacted]") })
	if strings.Contains(scrubbed.Label, "M-1001") {
		t.Fatalf("overlay label was not scrubbed: %q", scrubbed.Label)
	}
}

func TestOwnedRecordCopiesTiming(t *testing.T) {
	orig := Record{
		SchemaVersion: RecordSchemaV2,
		Kind:          "event",
		ActionID:      "run:step_01",
		Timing:        &ActionTiming{ObservationMS: 10, TotalMS: 10, Label: "ok"},
	}
	copied := ownedRecord(orig)
	copied.Timing.ObservationMS = 999
	if orig.Timing.ObservationMS != 10 {
		t.Fatal("ownedRecord aliased Timing pointer")
	}
}
