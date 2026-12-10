package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func cloneDoc(t *testing.T, doc *OpenRPCDoc) *OpenRPCDoc {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var out OpenRPCDoc
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

func TestCanonicalIDLValidatesAndIsSelfCompatible(t *testing.T) {
	idlPath := filepath.Join("..", "..", "..", "contracts", "serve.openrpc.json")
	doc, err := LoadSpec(idlPath)
	if err != nil {
		t.Fatal(err)
	}
	if errs := Validate(doc); len(errs) > 0 {
		t.Fatalf("canonical IDL validation failed: %v", errs)
	}
	if breaks := CheckCompatibility(doc, doc); len(breaks) > 0 {
		t.Fatalf("self-compatibility failed: %v", breaks)
	}
}

func TestCompatRejectsBreakingChangesInProtocolV1(t *testing.T) {
	idlPath := filepath.Join("..", "..", "..", "contracts", "serve.openrpc.json")
	base, err := LoadSpec(idlPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("removing an operation is rejected", func(t *testing.T) {
		head := cloneDoc(t, base)
		head.Methods = head.Methods[1:]
		if breaks := CheckCompatibility(base, head); len(breaks) == 0 {
			t.Fatal("expected breaking change when removing an operation")
		}
	})

	t.Run("removing an error code is rejected", func(t *testing.T) {
		head := cloneDoc(t, base)
		head.ErrorCodes = head.ErrorCodes[1:]
		if breaks := CheckCompatibility(base, head); len(breaks) == 0 {
			t.Fatal("expected breaking change when removing an error code")
		}
	})

	t.Run("removing a field is rejected", func(t *testing.T) {
		head := cloneDoc(t, base)
		delete(head.Components.Schemas["HelloResult"].Properties, "posture")
		if breaks := CheckCompatibility(base, head); len(breaks) == 0 {
			t.Fatal("expected breaking change when removing a field")
		}
	})

	t.Run("making an optional field required is rejected", func(t *testing.T) {
		head := cloneDoc(t, base)
		head.Components.Schemas["HelloParams"].Required = append(head.Components.Schemas["HelloParams"].Required, "host")
		if breaks := CheckCompatibility(base, head); len(breaks) == 0 {
			t.Fatal("expected breaking change when promoting optional field to required")
		}
	})

	t.Run("removing an enum value is rejected", func(t *testing.T) {
		head := cloneDoc(t, base)
		head.Components.Schemas["Posture"].Enum = []string{"host"}
		if breaks := CheckCompatibility(base, head); len(breaks) == 0 {
			t.Fatal("expected breaking change when removing an enum value")
		}
	})

	t.Run("adding an optional field is allowed", func(t *testing.T) {
		head := cloneDoc(t, base)
		head.Components.Schemas["HelloResult"].Properties["future_optional"] = &JSONSchema{Type: "string"}
		if breaks := CheckCompatibility(base, head); len(breaks) > 0 {
			t.Fatalf("unexpected breaking change for additive optional field: %v", breaks)
		}
	})
}
