package workflow

import "testing"

// Every tier has the artifact's digest and bytes, so a run says which one it was
// on: its journal replays from the bytes alone, and no other tier continues it.
func TestARunBelongsToItsTier(t *testing.T) {
	c := chordCapability(SchemaVersionV2)
	c.Steps = nil
	first, second := fetchStep, fetchStep
	first.ID, second.ID = "first", "second"
	c.Tiers = []ExecutionTier{
		{Name: "one", Kind: "off_desktop", Steps: []Step{first}},
		{Name: "two", Kind: "off_desktop", Steps: []Step{first, second}},
	}
	whole, err := compileChord(t, c)
	if err != nil {
		t.Fatal(err)
	}
	one, err := whole.SelectTier("one")
	if err != nil {
		t.Fatal(err)
	}
	two, err := whole.SelectTier("two")
	if err != nil {
		t.Fatal(err)
	}
	initial, err := NewState(two, "r", "s", 1)
	if err != nil {
		t.Fatal(err)
	}
	s := initial
	var events []Event
	for _, e := range []Event{{Kind: "start"}, {Kind: "receipt", Delivery: "sent"}, {Kind: "receipt", Delivery: "sent"}} {
		e.Sequence, e.RunID, e.SessionID, e.Epoch = s.Sequence+1, "r", "s", 1
		if e.Kind == "receipt" {
			e.ActionID = s.ActionID(two)
		}
		if _, _, err := Reduce(one, s, e, nil); err == nil {
			t.Fatalf("another tier accepted %s", e.Kind)
		}
		if s, _, err = Reduce(two, s, e, nil); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	if s.Phase != Completed {
		t.Fatalf("%+v", s)
	}
	recompiled, err := Compile(two.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]*Program{"tier": two, "bytes": recompiled} {
		if got, err := Replay(p, initial, events, nil); err != nil || got.Phase != Completed {
			t.Errorf("replay from the %s: %s %v", name, got.Phase, err)
		}
	}
	if _, err := Replay(one, initial, events, nil); err == nil {
		t.Error("another tier replayed the run")
	}
}
