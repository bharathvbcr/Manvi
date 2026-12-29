package computer

import "testing"

// The runner derives the reuse invariant itself, from what it did to the
// desktop. These cases drive that rule with sequences the reducer is never asked
// about, so a reducer fault cannot make the runner keep a frame that was taken
// right after something that can change the screen.
func TestCaptureKeeperKeepsOnlyAFrameThatFollowsAnotherSinceTheLastScreenChange(t *testing.T) {
	type step string
	const (
		change step = "screen change" // an act, a control, a window activation
		frame  step = "frame"         // a usable capture
		failed step = "failed"        // a capture that produced no frame
	)
	cases := []struct {
		name  string
		steps []step
		kept  bool // is the last frame kept
	}{
		{"the first frame of a run", []step{frame}, false},
		{"a second frame", []step{frame, frame}, true},
		{"the first frame after a screen change", []step{frame, frame, change, frame}, false},
		{"the second frame after a screen change", []step{frame, frame, change, frame, frame}, true},
		{"a failed capture between a change and a frame", []step{frame, frame, change, failed, frame}, false},
		{"a failed capture does not settle the screen", []step{change, failed, failed, frame}, false},
		{"a failed capture between two frames", []step{change, frame, failed, frame}, true},
		{"back to back changes", []step{frame, frame, change, change, frame}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var k captureKeeper
			n := 0
			for _, s := range c.steps {
				switch s {
				case change:
					k.screenChanged()
					if k.kept != nil {
						t.Fatal("a screen change left a capture kept")
					}
				case failed:
					k.captured(nil)
				case frame:
					n++
					k.captured(&retainedObservation{safe: Observation{ID: string(rune('a' + n))}})
				}
			}
			if got := k.kept != nil; got != c.kept {
				t.Fatalf("kept = %v, want %v", got, c.kept)
			}
		})
	}
}

func TestCaptureKeeperRetainsSettledSemanticPostActionObservation(t *testing.T) {
	var k captureKeeper
	k.screenChanged()
	// A settled semantic post-action observation is kept immediately (since == 1).
	semSettled := &retainedObservation{safe: Observation{ID: "sem-after", Mode: ObservationModeSemantic}, settled: true}
	k.captured(semSettled)
	if k.kept != semSettled {
		t.Fatalf("expected settled semantic post-action observation to be kept, got %v", k.kept)
	}

	// An unsettled semantic observation right after a screen change is not kept.
	k.screenChanged()
	k.captured(&retainedObservation{safe: Observation{ID: "sem-unsettled", Mode: ObservationModeSemantic}, settled: false})
	if k.kept != nil {
		t.Fatalf("expected unsettled semantic observation not to be kept, got %v", k.kept)
	}

	// A bracketed observation right after a screen change is never kept on since == 1.
	k.screenChanged()
	k.captured(&retainedObservation{safe: Observation{ID: "brk-after", Mode: ObservationModeBracketed}, settled: true})
	if k.kept != nil {
		t.Fatalf("expected bracketed observation not to be kept on since == 1, got %v", k.kept)
	}
}
