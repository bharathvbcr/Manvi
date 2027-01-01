package computer

import "testing"

// A tree position does not say what a control does, so an allowlist entry that
// gives nothing else lets no recovery press the button there. The broker refuses
// the same selector as a read_only_targets entry.
func TestRecoveryAllowlistNeedsANameOrAnIdentifier(t *testing.T) {
	id := "back"
	o := Observation{ID: "o1", Nodes: []Node{
		{ID: "b", Role: "button", Name: "Delete account", Identifier: &id, Enabled: true, Handle: OSPathHandle(0, 1)},
	}}
	if got, err := recoverySelector(o, "b", []Selector{{Role: "button", NativePath: []uint32{0, 1}}}); err == nil {
		t.Fatalf("a position alone allowed %+v", got)
	}
	for _, allowed := range []Selector{
		{Role: "button", Identifier: "back", NativePath: []uint32{0, 1}},
		{Role: "button", Name: "Delete account"},
	} {
		if _, err := recoverySelector(o, "b", []Selector{allowed}); err != nil {
			t.Fatalf("%+v: %v", allowed, err)
		}
	}
}
