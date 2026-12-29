package computer

import (
	"encoding/json"
	"testing"
)

func TestOwnedActionClonesModifiersAndSerializesKeyChord(t *testing.T) {
	orig := Action{
		ActionID:      "chord-1",
		ObservationID: "obs-1",
		TargetID:      "node-0",
		Kind:          "key_chord",
		Modifiers:     []string{"meta", "shift"},
		Key:           "z",
		Effect:        "read",
	}
	cloned := ownedAction(orig)
	cloned.Modifiers[0] = "ctrl"
	if orig.Modifiers[0] != "meta" {
		t.Fatal("ownedAction shared Modifiers backing array")
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Action
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Kind != "key_chord" || decoded.Key != "z" || len(decoded.Modifiers) != 2 || decoded.Modifiers[0] != "meta" || decoded.Modifiers[1] != "shift" {
		t.Fatalf("unexpected decoded Action: %+v", decoded)
	}
}
