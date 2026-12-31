package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

func TestReceiptReadbackRoundTripAndOwnership(t *testing.T) {
	c, _ := pipedClient(t, func(op string) string {
		if op == "probe" {
			return `{"protocol_version":1,"action_readback":true,"sensitive_action_hint":true}`
		}
		return `{"action_id":"a1","delivery":"sent","verified":true,"readback":{"observed":true,"changed":true,"waited_ms":50,"target_present":true,"target_role":"text_field","target_name":"Member ID","target_value":"M-1001","previous_value":"","focused":true,"active_menu_layer":false,"window_title":"Bank"}}`
	})
	ctx := context.Background()
	if _, err := c.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.SupportsReadback() {
		t.Fatal("expected SupportsReadback to be true after probe")
	}
	r, err := c.Act(ctx, Session{ID: "s"}, Action{ActionID: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Readback == nil || !r.Readback.Observed || !r.Readback.Changed {
		t.Fatalf("missing readback: %+v", r)
	}
	if r.Readback.TargetValue == nil || *r.Readback.TargetValue != "M-1001" {
		t.Fatalf("unexpected target value: %+v", r.Readback)
	}
	rec := ownedRecord(Record{Kind: "readback", Receipt: &r})
	*r.Readback.TargetValue = "mutated"
	if *rec.Receipt.Readback.TargetValue != "M-1001" {
		t.Fatal("ownedRecord shared Readback.TargetValue pointer")
	}
}

func TestSanitizeReceiptStripsSecureAndWatchedValues(t *testing.T) {
	policy := PrivacyPolicy{
		SensitiveTargets: []Selector{{Role: "text_field", Name: "Member ID"}},
		Watched:          []string{"SUPER-SECRET-42"},
	}
	r := Receipt{
		ActionID: "a1",
		Delivery: "sent",
		Readback: &ActionReadback{
			Observed:      true,
			Changed:       true,
			TargetRole:    "text_field",
			TargetName:    "Member ID",
			TargetValue:   strPtr("SUPER-SECRET-42"),
			PreviousValue: strPtr("old"),
			WindowTitle:   "Bank SUPER-SECRET-42",
		},
	}
	safe := policy.SanitizeReceipt(r, nil)
	if safe.Readback == nil || !safe.Readback.TargetSecure {
		t.Fatalf("expected TargetSecure=true: %+v", safe.Readback)
	}
	if safe.Readback.TargetValue != nil || safe.Readback.PreviousValue != nil {
		t.Fatalf("sensitive value leaked in sanitized receipt: %+v", safe.Readback)
	}
	if strings.Contains(safe.Readback.WindowTitle, "SUPER-SECRET-42") {
		t.Fatalf("watched secret leaked in window title: %q", safe.Readback.WindowTitle)
	}
}

func TestLegacyBrokerOmitsSensitiveFieldWithoutFailing(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{cmd: &exec.Cmd{}, in: reqW, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: make(chan struct{})}
	go c.read(respR)
	var seenSensitive []bool
	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			hasSensitive := strings.Contains(string(req.Payload), `"sensitive"`)
			seenSensitive = append(seenSensitive, hasSensitive)
			var resp response
			if hasSensitive {
				resp = response{
					ID: req.ID,
					OK: false,
					Error: &BrokerError{
						Code:     "invalid_request",
						Message:  "unknown field `sensitive`, expected one of ...",
						Delivery: "not_sent",
					},
				}
			} else {
				resp = response{
					ID:     req.ID,
					OK:     true,
					Result: json.RawMessage(`{"action_id":"a1","delivery":"sent"}`),
				}
			}
			out, _ := json.Marshal(resp)
			if _, err := respW.Write(append(out, '\n')); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close() })

	r, err := c.Act(context.Background(), Session{ID: "s"}, Action{ActionID: "a1", Sensitive: true})
	if err != nil {
		t.Fatalf("legacy fallback failed: %v", err)
	}
	if r.ActionID != "a1" || r.Readback != nil {
		t.Fatalf("unexpected legacy receipt: %+v", r)
	}
	if len(seenSensitive) != 2 || !seenSensitive[0] || seenSensitive[1] {
		t.Fatalf("expected retry without sensitive field, got %v", seenSensitive)
	}
}
