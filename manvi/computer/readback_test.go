package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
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

// readbackDesktop answers an action as a broker that did not hide the value.
type readbackDesktop struct {
	*testDesktop
	actions []Action
}

func (d *readbackDesktop) Approve(_ context.Context, _ Session, a Action) (string, error) {
	d.actions = append(d.actions, a)
	return "approval", nil
}

func (d *readbackDesktop) Act(_ context.Context, _ Session, a Action) (Receipt, error) {
	d.actions = append(d.actions, a)
	return Receipt{ActionID: a.ActionID, Delivery: "sent", Readback: &ActionReadback{
		Observed: true, TargetRole: "button", TargetName: "Search",
		TargetValue: strPtr("secret"), PreviousValue: strPtr("secret"), ToggleState: strPtr("on"),
	}}, nil
}

// The policy knows the control only by an identifier that neither the program
// nor the receipt mentions.
func TestRunHidesReadbackOfSensitiveControls(t *testing.T) {
	for _, change := range []bool{false, true} {
		for _, protected := range []bool{false, true} {
			opts, base := runFixture(t, change)
			base.observation.Nodes[0].Identifier = strPtr("pin")
			base.observation.Nodes[0].Bounds = &Bounds{X: 1, Y: 1, Width: 5, Height: 5}
			d := &readbackDesktop{testDesktop: base}
			opts.Desktop = d
			if protected {
				opts.Privacy.SensitiveTargets = []Selector{{Identifier: "pin"}}
			}
			var journal strings.Builder
			opts.OnRecord = func(r Record) error {
				raw, err := json.Marshal(r)
				journal.Write(raw)
				return err
			}
			ctx := safetyContext(t)
			run, err := StartRun(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if change {
				waitPhase(t, ctx, run, workflow.AwaitingApproval)
				s := run.Snapshot()
				if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
					t.Fatal(err)
				}
			}
			result, err := run.Wait(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range d.actions {
				if a.Sensitive != protected {
					t.Errorf("change=%v protected=%v: action %+v", change, protected, a)
				}
			}
			if len(result.Receipts) != 1 || result.LastReceipt == nil {
				t.Fatalf("receipts = %+v (%s: %s %s)", result.Receipts, result.State.Phase, result.State.Reason, result.Error)
			}
			raw, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if leaked := strings.Contains(string(raw)+journal.String(), `"secret"`); leaked == protected {
				t.Errorf("change=%v protected=%v: leaked = %v", change, protected, leaked)
			}
			if rb := result.LastReceipt.Readback; rb.TargetSecure != protected || (rb.ToggleState == nil) != protected {
				t.Errorf("change=%v protected=%v: readback %+v", change, protected, rb)
			}
		}
	}
}

func TestPasswordFieldIsHiddenWhateverTheBrokerSends(t *testing.T) {
	o := observationFixture(t)
	o.Nodes = []Node{{ID: "p", Role: "text_field", Name: "PIN", Password: true, Value: strPtr("1234")}}
	safe, err := Sanitize(o, PrivacyPolicy{Surface: &o.Surface})
	if err != nil {
		t.Fatal(err)
	}
	if v := safe.Nodes[0].Value; v != nil && *v != redactedText {
		t.Errorf("value = %q", *v)
	}
}
