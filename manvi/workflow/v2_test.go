package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSchemaV2OffDesktopAndMultiTierCompile(t *testing.T) {
	cap := Capability{
		SchemaVersion: SchemaVersionV2,
		ID:            "bank.balance.v2",
		Revision:      "2",
		Application:   "jarvis-bank",
		Description:   "Multi-tier balance lookup with API and UI fallback",
		Parameters:    []Parameter{{Name: "member_id", Type: "string", Sensitive: true}},
		Outputs:       []OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "Member balance"}},
		Outcomes:      []OutcomeDef{{ID: "success", Kind: "success", Description: "Done", Outputs: []string{"balance"}}},
		Tiers: []ExecutionTier{
			{
				Name: "api",
				Kind: "off_desktop",
				Steps: []Step{
					{
						ID:         "fetch",
						Kind:       "http_request",
						Effect:     "read",
						HTTP:       &HTTPRequestSpec{Method: "GET", URL: "https://bank.internal/api/balance", Headers: map[string]Ref{"X-Member": {Source: "input", Key: "member_id"}}, ExtractPath: "balance"},
						Output:     "balance",
						OutputType: "money",
						Currency:   "USD",
						Next:       "ok",
					},
					{ID: "ok", Kind: "conclude", Outcome: "success"},
				},
			},
			{
				Name: "ui",
				Kind: "ui",
				Targets: map[string]Selector{
					"member":  {Role: "text_field", Name: "Member ID"},
					"balance": {Role: "text_field", Name: "Balance"},
				},
				Steps: []Step{
					{ID: "enter", Kind: "set_value", Target: "member", Effect: "read", Input: Ref{Source: "input", Key: "member_id"}},
					{ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD", Next: "done"},
					{ID: "done", Kind: "conclude", Outcome: "success"},
				},
			},
		},
		Limits: DefaultLimits(),
	}
	raw, err := json.Marshal(cap)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatalf("Compile v2 multi-tier failed: %v", err)
	}
	if got := p.TierNames(); len(got) != 2 || got[0] != "api" || got[1] != "ui" {
		t.Fatalf("TierNames = %v", got)
	}
	apiProg, err := p.SelectTier("api")
	if err != nil {
		t.Fatal(err)
	}
	if apiProg.Digest() != p.Digest() {
		t.Fatalf("SelectTier changed digest: %s vs %s", apiProg.Digest(), p.Digest())
	}
	if apiProg.HasUISteps() {
		t.Fatal("api off_desktop tier reported HasUISteps=true")
	}
	uiProg, err := p.SelectTier("ui")
	if err != nil {
		t.Fatal(err)
	}
	if !uiProg.HasUISteps() {
		t.Fatal("ui tier reported HasUISteps=false")
	}
	if _, err := p.SelectTier("missing"); err == nil {
		t.Fatal("SelectTier accepted unknown tier name")
	}
}

func TestSchemaV1RejectsV2Features(t *testing.T) {
	v1WithHTTP := `{
		"schema_version": 1,
		"id": "bad.v1",
		"revision": "1",
		"application": "jarvis-bank",
		"description": "v1 cannot use http_request",
		"parameters": [],
		"targets": {"t": {"role": "text_field", "name": "Status"}},
		"steps": [
			{"id": "s1", "kind": "http_request", "effect": "read", "http": {"method": "GET", "url": "https://example.com"}}
		],
		"limits": {"max_actions": 10, "active_seconds": 60, "observation_attempts": 3, "intervention_seconds": 60}
	}`
	if _, err := Compile([]byte(v1WithHTTP)); err == nil {
		t.Fatal("schema_version 1 accepted http_request step")
	}

	v1WithTiers := `{
		"schema_version": 1,
		"id": "bad.v1.tiers",
		"revision": "1",
		"application": "jarvis-bank",
		"description": "v1 cannot use tiers",
		"parameters": [],
		"targets": {"t": {"role": "text_field", "name": "Status"}},
		"steps": [{"id": "s1", "kind": "extract", "target": "t", "effect": "read", "output": "x", "output_type": "string"}],
		"tiers": [{"name": "api", "kind": "off_desktop", "steps": [{"id": "s1", "kind": "exec_script", "effect": "read", "script": {"binary": "echo"}}]}],
		"limits": {"max_actions": 10, "active_seconds": 60, "observation_attempts": 3, "intervention_seconds": 60}
	}`
	if _, err := Compile([]byte(v1WithTiers)); err == nil {
		t.Fatal("schema_version 1 accepted tiers")
	}
}

func TestSchemaV2ValidationRejectsInvalidSpecsAndCycles(t *testing.T) {
	cases := []struct {
		name string
		cap  Capability
	}{
		{
			name: "off_desktop_tier_with_ui_step",
			cap: Capability{
				SchemaVersion: SchemaVersionV2, ID: "bad.tier", Revision: "1", Application: "app", Description: "d",
				Targets: map[string]Selector{"t": {Role: "button", Name: "Go"}},
				Tiers: []ExecutionTier{{
					Name: "fast", Kind: "off_desktop",
					Steps: []Step{{ID: "s1", Kind: "press", Target: "t", Effect: "read"}},
				}},
				Limits: DefaultLimits(),
			},
		},
		{
			name: "ui_tier_with_off_desktop_step",
			cap: Capability{
				SchemaVersion: SchemaVersionV2, ID: "bad.ui", Revision: "1", Application: "app", Description: "d",
				Tiers: []ExecutionTier{{
					Name: "ui", Kind: "ui",
					Steps: []Step{{ID: "s1", Kind: "exec_script", Effect: "read", Script: &ExecScriptSpec{Binary: "echo"}}},
				}},
				Limits: DefaultLimits(),
			},
		},
		{
			name: "invalid_http_url_scheme",
			cap: Capability{
				SchemaVersion: SchemaVersionV2, ID: "bad.url", Revision: "1", Application: "app", Description: "d",
				Steps:  []Step{{ID: "s1", Kind: "http_request", Effect: "read", HTTP: &HTTPRequestSpec{Method: "GET", URL: "file:///etc/passwd"}}},
				Limits: DefaultLimits(),
			},
		},
		{
			name: "invalid_script_sha256",
			cap: Capability{
				SchemaVersion: SchemaVersionV2, ID: "bad.sha", Revision: "1", Application: "app", Description: "d",
				Steps:  []Step{{ID: "s1", Kind: "exec_script", Effect: "read", Script: &ExecScriptSpec{Binary: "echo", SHA256: "not-hex"}}},
				Limits: DefaultLimits(),
			},
		},
		{
			name: "cycle_in_off_desktop_steps",
			cap: Capability{
				SchemaVersion: SchemaVersionV2, ID: "bad.cycle", Revision: "1", Application: "app", Description: "d",
				Steps: []Step{
					{ID: "s1", Kind: "exec_script", Effect: "read", Script: &ExecScriptSpec{Binary: "echo"}, Next: "s2"},
					{ID: "s2", Kind: "exec_script", Effect: "read", Script: &ExecScriptSpec{Binary: "echo"}, Next: "s1"},
				},
				Limits: DefaultLimits(),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.cap)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Compile(raw); err == nil {
				t.Fatalf("expected compile failure for %s", tc.name)
			}
		})
	}
}

func TestReduceOffDesktopApprovalAndReadFlow(t *testing.T) {
	cap := Capability{
		SchemaVersion: SchemaVersionV2,
		ID:            "bank.transfer.v2",
		Revision:      "1",
		Application:   "jarvis-bank",
		Description:   "Change-effect off-desktop step requires approval",
		Outputs:       []OutputDecl{{Name: "receipt_id", Type: "string", Description: "Receipt"}},
		Outcomes:      []OutcomeDef{{ID: "success", Kind: "success", Description: "Done", Outputs: []string{"receipt_id"}}},
		Steps: []Step{
			{
				ID:         "submit",
				Kind:       "http_request",
				Effect:     "change",
				HTTP:       &HTTPRequestSpec{Method: "POST", URL: "https://bank.internal/api/transfer"},
				Output:     "receipt_id",
				OutputType: "string",
				Next:       "done",
			},
			{ID: "done", Kind: "conclude", Outcome: "success"},
		},
		Limits: DefaultLimits(),
	}
	raw, _ := json.Marshal(cap)
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewState(p, "run-1", "run-1:headless", 1)
	if err != nil {
		t.Fatal(err)
	}
	s, cmds, err := Reduce(p, s, Event{Sequence: 1, RunID: "run-1", SessionID: "run-1:headless", Epoch: 1, Kind: "start"}, map[string]Value{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != AwaitingApproval || len(cmds) != 1 || cmds[0].Kind != "request_approval" {
		t.Fatalf("expected AwaitingApproval, got phase=%s cmds=%+v", s.Phase, cmds)
	}
	// Denial fails closed.
	denied, _, err := Reduce(p, s, Event{Sequence: 2, RunID: "run-1", SessionID: "run-1:headless", Epoch: 1, Kind: "deny", ActionID: cmds[0].ActionID}, map[string]Value{})
	if err != nil {
		t.Fatal(err)
	}
	if denied.Phase != Cancelled || denied.Cause != FailureHumanDenied {
		t.Fatalf("expected Cancelled/human_denied, got phase=%s cause=%s", denied.Phase, denied.Cause)
	}
	// Approval dispatches act, receipt binds output and concludes.
	s, cmds, err = Reduce(p, s, Event{Sequence: 2, RunID: "run-1", SessionID: "run-1:headless", Epoch: 1, Kind: "approve", ActionID: cmds[0].ActionID, Observation: Observation{ID: cmds[0].ObservationID}}, map[string]Value{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != Acting || len(cmds) != 1 || cmds[0].Kind != "act" {
		t.Fatalf("expected Acting/act, got phase=%s cmds=%+v", s.Phase, cmds)
	}
	s, _, err = Reduce(p, s, Event{
		Sequence: 3, RunID: "run-1", SessionID: "run-1:headless", Epoch: 1,
		Kind: "receipt", ActionID: cmds[0].ActionID, Delivery: "sent",
		Observation: Observation{ID: "obs-1", Complete: true, Value: Value{Type: "string", Text: "TX-99"}},
	}, map[string]Value{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != Completed || s.Outputs["receipt_id"].Text != "TX-99" {
		t.Fatalf("expected Completed with TX-99, got phase=%s outputs=%+v reason=%s", s.Phase, s.Outputs, strings.TrimSpace(s.Reason))
	}
}
