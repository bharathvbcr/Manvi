package computer

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// wireMeaning drops what an absent field means as well.
func wireMeaning(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for name, field := range v {
			switch m := wireMeaning(field).(type) {
			case nil:
			case bool:
				if m {
					out[name] = m
				}
			case string:
				if m != "" {
					out[name] = m
				}
			case []any:
				if len(m) > 0 {
					out[name] = m
				}
			case map[string]any:
				if len(m) > 0 {
					out[name] = m
				}
			default:
				out[name] = m
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = wireMeaning(v[i])
		}
		return out
	}
	return v
}

// The broker's tests/wire.rs reads the same file: a shape both sides read and
// write without a change is one they agree on.
func TestWireFixtures(t *testing.T) {
	raw, err := os.ReadFile("../../native/crates/desktop-core/tests/fixtures/wire.json")
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]func() any{
		"overlay_command":   func() any { return new(OverlayCommand) },
		"overlay_receipt":   func() any { return new(OverlayReceipt) },
		"dom_query_request": func() any { return new(DOMQueryRequest) },
		"dom_query_result":  func() any { return new(DOMQueryResult) },
		"dom_write_request": func() any { return new(DOMWriteRequest) },
		"dom_write_result":  func() any { return new(DOMWriteResult) },
		"readback_result":   func() any { return new(ReadbackResult) },
		"action":            func() any { return new(Action) },
		"receipt":           func() any { return new(Receipt) },
		"selector":          func() any { return new(Selector) },
		"node":              func() any { return new(Node) },
		"observation":       func() any { return new(Observation) },
		"sandbox":           func() any { return new(SandboxManifest) },
		"script_result":     func() any { return new(ScriptExecutionResult) },
		"flow_state":        func() any { return new(FlowStateSnapshot) },
	}
	var fixtures map[string][]json.RawMessage
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	for kind, samples := range fixtures {
		make, ok := types[kind]
		if !ok {
			t.Fatalf("no type for fixture %s", kind)
		}
		for _, sample := range samples {
			value := make()
			dec := json.NewDecoder(bytes.NewReader(sample))
			dec.DisallowUnknownFields()
			if err := dec.Decode(value); err != nil {
				t.Fatalf("%s %s: %v", kind, sample, err)
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(sample, &want); err != nil {
				t.Fatal(err)
			}
			if got, want = wireMeaning(got), wireMeaning(want); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s became %s", kind, sample, encoded)
			}
		}
	}
}

func TestShowOverlayChecksTheReceipt(t *testing.T) {
	ctx := context.Background()
	s := Session{ID: "s", RunID: "r", Epoch: 1, Mode: ModeGuide}
	cmd := OverlayCommand{ActionID: "a", Verb: OverlayHighlight, Bounds: &Bounds{1, 2, 30, 40}}
	for reply, ok := range map[string]bool{
		`{"action_id":"a","verb":"highlight","rendered":true,"click_through":true,"focus_preserved":true}`:  true,
		`{"action_id":"b","verb":"highlight","rendered":true,"click_through":true,"focus_preserved":true}`:  false,
		`{"action_id":"a","verb":"highlight","rendered":false,"click_through":true,"focus_preserved":true}`: false,
		`{"action_id":"a","verb":"highlight","rendered":true,"click_through":false,"focus_preserved":true}`: false,
	} {
		c, _ := recordingClient(t, reply)
		if _, err := c.ShowOverlay(ctx, s, cmd); (err == nil) != ok {
			t.Errorf("%s: %v", reply, err)
		}
	}
	c, _ := recordingClient(t, `{"action_id":"a","verb":"clear","rendered":false,"click_through":true,"focus_preserved":true}`)
	if _, err := c.ShowOverlay(ctx, s, OverlayCommand{ActionID: "a", Verb: OverlayClear}); err != nil {
		t.Error(err)
	}
}
