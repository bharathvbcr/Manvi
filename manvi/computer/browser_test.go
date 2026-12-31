package computer

import (
	"encoding/json"
	"testing"
)

func TestDOMBudgetClamping(t *testing.T) {
	def := DefaultDOMBudget()
	if def.MaxDepth != 4 || def.MaxNodes != 15000 || def.MaxMs != 200 {
		t.Fatalf("unexpected default budget: %+v", def)
	}
	over := DOMBudget{MaxDepth: 99, MaxNodes: 999999, MaxMs: 5000}.Clamped()
	if over != def {
		t.Fatalf("clamped over-budget = %+v; want %+v", over, def)
	}
	zero := DOMBudget{}.Clamped()
	if zero != def {
		t.Fatalf("clamped zero budget = %+v; want %+v", zero, def)
	}
	narrow := DOMBudget{MaxDepth: 2, MaxNodes: 500, MaxMs: 50}.Clamped()
	if narrow.MaxDepth != 2 || narrow.MaxNodes != 500 || narrow.MaxMs != 50 {
		t.Fatalf("clamped narrow budget altered values: %+v", narrow)
	}
}

func TestValidateLoopbackEndpoint(t *testing.T) {
	valid := []string{
		"ws://127.0.0.1:9222/devtools/browser/abc",
		"http://127.0.0.1:9222/json/version",
		"ws://localhost:9222/session",
		"ws://[::1]:9222/devtools/page/1",
		"https://127.0.0.2:9443/bidi",
	}
	for _, u := range valid {
		if err := ValidateLoopbackEndpoint(u); err != nil {
			t.Errorf("ValidateLoopbackEndpoint(%q) unexpectedly failed: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"ws://0.0.0.0:9222/devtools/browser/abc",
		"ws://[::]:9222/devtools/browser/abc",
		"ws://192.168.1.10:9222/devtools/browser/abc",
		"ws://10.0.0.5:9222/devtools/browser/abc",
		"ws://example.com:9222/devtools/browser/abc",
		"ws://127.0.0.1.evil.com:9222/devtools/browser/abc",
		"file:///tmp/socket",
		"ws://user:pass@127.0.0.1:9222/devtools/browser/abc",
	}
	for _, u := range invalid {
		if err := ValidateLoopbackEndpoint(u); err == nil {
			t.Errorf("ValidateLoopbackEndpoint(%q) succeeded; want rejection", u)
		}
	}
}

func TestFlowHaltReasonsAndDOMSelectorValidation(t *testing.T) {
	reasons := []FlowHaltReason{
		HaltFinalSubmit, HaltMissedFields, HaltFileMissing, HaltValidationError,
		HaltMFAOrCaptcha, HaltNoAdvanceButton, HaltAmbiguousAdvanceButtons,
		HaltStagnation, HaltMaxSteps, HaltOriginChanged, HaltUserStopped,
		HaltFillError, HaltExpired,
	}
	for _, r := range reasons {
		if !ValidFlowHaltReason(r) {
			t.Errorf("ValidFlowHaltReason(%q) = false", r)
		}
	}
	if ValidFlowHaltReason("unknown_reason") {
		t.Fatal("ValidFlowHaltReason accepted unknown reason")
	}

	if err := (DOMSelector{}).Validate(); err == nil {
		t.Fatal("empty DOMSelector validated")
	}
	tooDeep := DOMSelector{CSSSelector: "input", ShadowPath: []string{"a", "b", "c", "d", "e"}}
	if err := tooDeep.Validate(); err == nil {
		t.Fatal("over-deep shadow_path validated")
	}
	sel := DOMSelector{CSSSelector: "input[name='email']", ShadowPath: []string{"x-host"}}
	if err := sel.Validate(); err != nil {
		t.Fatalf("valid DOMSelector failed: %v", err)
	}
	raw, err := json.Marshal(sel)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip DOMSelector
	if err := json.Unmarshal(raw, &roundtrip); err != nil {
		t.Fatal(err)
	}
	if roundtrip.CSSSelector != sel.CSSSelector || len(roundtrip.ShadowPath) != 1 {
		t.Fatalf("DOMSelector roundtrip mismatch: %+v", roundtrip)
	}
}
