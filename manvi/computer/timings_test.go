package computer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func u64(v uint64) *uint64 { return &v }

func TestObservationAndReceiptTimingsRoundTrip(t *testing.T) {
	obsWithout := Observation{
		ID:               "obs-1",
		Epoch:            1,
		CapturedAtMillis: 100,
		TreeAtMillis:     90,
		Complete:         true,
	}
	rawWithout, err := json.Marshal(obsWithout)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawWithout), `"timings"`) {
		t.Fatalf("nil Observation.Timings should be omitted: %s", rawWithout)
	}
	var decodedWithout Observation
	if err := json.Unmarshal(rawWithout, &decodedWithout); err != nil {
		t.Fatal(err)
	}
	if decodedWithout.Timings != nil {
		t.Fatalf("expected nil timings, got %+v", decodedWithout.Timings)
	}

	obsWith := obsWithout
	obsWith.Timings = &ObservationTimings{
		WorkerSpawnMillis:       u64(12),
		TreeWalk1Millis:         u64(34),
		SettlePauseMillis:       u64(150),
		ScreenshotCaptureMillis: u64(25),
		TreeWalk2Millis:         u64(0),
		SanitizeFrameMillis:     u64(7),
		ResolveMillis:           u64(3),
	}
	rawWith, err := json.Marshal(obsWith)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawWith), `"tree_walk_2_ms":0`) {
		t.Fatalf("zero-valued timing field dropped: %s", rawWith)
	}
	var decodedWith Observation
	if err := json.Unmarshal(rawWith, &decodedWith); err != nil {
		t.Fatal(err)
	}
	if decodedWith.Timings == nil ||
		*decodedWith.Timings.WorkerSpawnMillis != 12 ||
		*decodedWith.Timings.TreeWalk1Millis != 34 ||
		*decodedWith.Timings.SettlePauseMillis != 150 ||
		*decodedWith.Timings.ScreenshotCaptureMillis != 25 ||
		*decodedWith.Timings.TreeWalk2Millis != 0 ||
		*decodedWith.Timings.SanitizeFrameMillis != 7 ||
		*decodedWith.Timings.ResolveMillis != 3 {
		t.Fatalf("Observation.Timings round-trip mismatch: %+v", decodedWith.Timings)
	}

	recWithout := Receipt{ActionID: "act-1", Delivery: "sent", DispatchedAtMillis: 200}
	rawRecWithout, err := json.Marshal(recWithout)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawRecWithout), `"timings"`) {
		t.Fatalf("nil Receipt.Timings should be omitted: %s", rawRecWithout)
	}

	recWith := recWithout
	recWith.Timings = &ReceiptTimings{
		WorkerSpawnMillis: u64(9),
		DispatchMillis:    u64(18),
	}
	rawRecWith, err := json.Marshal(recWith)
	if err != nil {
		t.Fatal(err)
	}
	var decodedRec Receipt
	if err := json.Unmarshal(rawRecWith, &decodedRec); err != nil {
		t.Fatal(err)
	}
	if decodedRec.Timings == nil ||
		*decodedRec.Timings.WorkerSpawnMillis != 9 ||
		*decodedRec.Timings.DispatchMillis != 18 {
		t.Fatalf("Receipt.Timings round-trip mismatch: %+v", decodedRec.Timings)
	}
}

func TestRunnerPopulatesSubPhaseTimingsOnObservationReceiptAndEvents(t *testing.T) {
	obs := observationFixture(t)
	obs.Nodes = append(obs.Nodes, Node{
		ID:      "search-btn",
		Role:    "button",
		Name:    "Search",
		Enabled: true,
		Actions: []string{"press"},
	})
	obs.Timings = &ObservationTimings{
		WorkerSpawnMillis:       u64(11),
		TreeWalk1Millis:         u64(22),
		SettlePauseMillis:       u64(150),
		ScreenshotCaptureMillis: u64(33),
		TreeWalk2Millis:         u64(19),
	}
	desktop := &testDesktop{observation: obs}
	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "timings-test",
		Revision:      "1",
		Application:   "bank",
		Targets: map[string]workflow.Selector{
			"search": {Name: "Search", Role: "button"},
		},
		Steps: []workflow.Step{
			{ID: "click", Kind: "press", Target: "search", Effect: "read"},
			{ID: "verify", Kind: "assert", Target: "search", Effect: "read", Predicate: workflow.Predicate{Op: "exists"}},
		},
		Limits: workflow.DefaultLimits(),
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	program, err := workflow.Compile(rawSpec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var recordedObs []*Observation
	run, err := StartRun(ctx, RunOptions{
		Program: program,
		Desktop: desktop,
		Session: Session{ID: "session-1", RunID: "run-1", Epoch: 1, Surface: obs.Surface},
		OnRecord: func(rec Record) error {
			if rec.Kind == "observation" && rec.Observation != nil {
				recordedObs = append(recordedObs, rec.Observation)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("expected completed phase, got %s (%s)", res.State.Phase, res.Error)
	}
	if len(recordedObs) == 0 {
		t.Fatal("expected recorded observations")
	}
	firstObs := recordedObs[0]
	if firstObs.Timings == nil {
		t.Fatal("expected Observation.Timings to be populated")
	}
	if firstObs.Timings.WorkerSpawnMillis == nil || *firstObs.Timings.WorkerSpawnMillis != 11 ||
		firstObs.Timings.TreeWalk1Millis == nil || *firstObs.Timings.TreeWalk1Millis != 22 ||
		firstObs.Timings.SettlePauseMillis == nil || *firstObs.Timings.SettlePauseMillis != 150 ||
		firstObs.Timings.ScreenshotCaptureMillis == nil || *firstObs.Timings.ScreenshotCaptureMillis != 33 ||
		firstObs.Timings.TreeWalk2Millis == nil || *firstObs.Timings.TreeWalk2Millis != 19 ||
		firstObs.Timings.SanitizeFrameMillis == nil ||
		firstObs.Timings.ResolveMillis == nil {
		t.Fatalf("missing sub-phase timings on observation: %+v", firstObs.Timings)
	}

	var sawObserved, sawReceipt bool
	for _, ev := range res.Events {
		switch ev.Kind {
		case "observed":
			if ev.Timings == nil || ev.Timings.ObserveMillis == nil || ev.Timings.SanitizeFrameMillis == nil {
				t.Fatalf("observed event missing timings: %+v", ev)
			}
			sawObserved = true
		case "receipt":
			if ev.Timings == nil || ev.Timings.DispatchMillis == nil {
				t.Fatalf("receipt event missing dispatch timings: %+v", ev)
			}
			sawReceipt = true
		}
	}
	if !sawObserved || !sawReceipt {
		t.Fatalf("expected both observed and receipt events with timings, got observed=%v receipt=%v", sawObserved, sawReceipt)
	}
}
