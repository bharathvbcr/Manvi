package computer

import (
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// The reply of a broker that predates tagged surfaces and node handles.
const legacyObservation = `{"observation_id":"o1","epoch":1,"captured_at_ms":1,"tree_at_ms":1,"complete":true,
 "window":{"pid":42,"window_id":7,"title":"Bank","process_identity":"p","bounds":{"x":0,"y":0,"width":10,"height":10},"foreground":true,"scale":1},
 "nodes":[{"id":"n1","role":"button","name":"Go","enabled":true,"actions":["press"],"native_path":[0,2]}]}`

func TestObserveAndResolveReadLegacyBrokerIdentity(t *testing.T) {
	c := scriptedBrokerClient(t, func(req request) response {
		if req.Op == "resolve" {
			return response{OK: true, Result: json.RawMessage(`{"target_id":"n1","node":{"id":"n1","role":"button","name":"Go","enabled":true,"native_path":[0,2]}}`)}
		}
		return response{OK: true, Result: json.RawMessage(legacyObservation)}
	})
	s := Session{ID: "s1", Epoch: 1, Window: Window{PID: 42, ID: 7, ProcessIdentity: "p"}}
	o, err := c.Observe(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := o.Surface.OSWindow(); !ok || w.ID != 7 || w.Title != "Bank" {
		t.Fatalf("surface = %+v", o.Surface)
	}
	if !o.Nodes[0].Handle.Equal(OSPathHandle(0, 2)) {
		t.Fatalf("handle = %+v", o.Nodes[0].Handle)
	}
	n, err := c.Resolve(context.Background(), s, o.ID, Selector{Name: "Go"})
	if err != nil || !n.Handle.Equal(OSPathHandle(0, 2)) {
		t.Fatalf("resolved %+v, %v", n, err)
	}
	s.Window.ID = 8
	if _, err := c.Observe(context.Background(), s); err == nil {
		t.Fatal("a legacy observation of another window was accepted")
	}
}

func TestObserveNamesTheFrameItCanPatch(t *testing.T) {
	win := Window{PID: 42, ID: 7, ProcessIdentity: "p", Bounds: Bounds{Width: 8, Height: 8}, Scale: 1}
	frame := solidPNGBase64(t, 8, 8, color.RGBA{R: 1, A: 255})
	var payloads []string
	c := scriptedBrokerClient(t, func(req request) response {
		if req.Op == "act" {
			return response{OK: true, Result: json.RawMessage(`{"action_id":"a1","delivery":"sent"}`)}
		}
		payloads = append(payloads, string(req.Payload))
		raw, _ := json.Marshal(Observation{ID: fmt.Sprintf("obs-%d", len(payloads)), Epoch: 1, Surface: OSWindowSurface(win), Complete: true,
			Screenshot: &Screenshot{MIMEType: "image/png", Base64: frame, Width: 8, Height: 8}})
		return response{OK: true, Result: raw}
	})
	s := Session{ID: "s1", Epoch: 1, Surface: OSWindowSurface(win), ScreenDelta: true}
	observe := func(s Session) {
		t.Helper()
		if _, err := c.Observe(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	observe(s)
	observe(s)
	if _, err := c.Act(context.Background(), s, Action{ActionID: "a1"}); err != nil {
		t.Fatal(err)
	}
	observe(s)
	s.ScreenDelta = false
	observe(s)
	if len(payloads) != 4 {
		t.Fatalf("payloads = %q, want four", payloads)
	}
	if want := []string{`{}`, `{"delta_base":"obs-1"}`, `{}`}; !slices.Equal(payloads[:3], want) {
		t.Fatalf("payloads = %q, want %q", payloads[:3], want)
	}
	if strings.Contains(payloads[3], "delta_base") {
		t.Fatalf("a session without screen.delta sent %q", payloads[3])
	}
}

func TestOnlyAnUnknownFieldRefusalDropsSensitive(t *testing.T) {
	calls := 0
	c := scriptedBrokerClient(t, func(req request) response {
		calls++
		return response{Error: &BrokerError{Code: "invalid_request", Delivery: "not_sent", Message: "sensitive action needs a target"}}
	})
	if _, err := c.Act(context.Background(), Session{ID: "s"}, Action{ActionID: "a1", Sensitive: true}); err == nil || calls != 1 {
		t.Fatalf("err = %v after %d calls; the sensitive mark was dropped", err, calls)
	}
}

func TestSecureAndToggleStateBindRevalidation(t *testing.T) {
	on, off := "on", "off"
	base := Node{ID: "n", Role: "checkbox", Name: "Share", ToggleState: &off, Enabled: true}
	toggled, secured := base, base
	toggled.ToggleState, secured.Secure = &on, true
	digest := func(n Node) [32]byte { return semanticFingerprint(Observation{Nodes: []Node{n}}) }
	for name, changed := range map[string]Node{"toggle": toggled, "secure": secured} {
		if sameHumanTarget(base, changed) {
			t.Errorf("%s: a changed control still passes as the reviewed one", name)
		}
		if digest(base) == digest(changed) {
			t.Errorf("%s: the approval digest did not change", name)
		}
	}
	if same := base; !sameHumanTarget(base, same) {
		t.Error("an unchanged control was refused")
	}
}

func TestNodeMatchesSelectorFollowsTheBroker(t *testing.T) {
	parent, loop := "p", "c"
	nodes := []Node{
		{ID: "p", Name: "Dialog", Parent: &loop, Handle: OSPathHandle(0)},
		{ID: "c", Role: "button", Name: "Close", Parent: &parent, Handle: OSPathHandle(0, 1)},
	}
	for name, tc := range map[string]struct {
		s    Selector
		want bool
	}{
		"name":           {Selector{Name: "Close"}, true},
		"path":           {Selector{NativePath: []uint32{0, 1}}, true},
		"wrong path":     {Selector{Name: "Close", NativePath: []uint32{0, 2}}, false},
		"ancestor":       {Selector{Name: "Close", AncestorName: "Dialog"}, true},
		"wrong ancestor": {Selector{Name: "Close", AncestorName: "Window"}, false},
		"role only":      {Selector{Role: "button"}, false},
		"other backend":  {Selector{Name: "Close", Backend: &workflow.BackendSelector{Kind: "dom", Locator: "#x"}}, false},
	} {
		if got := nodeMatchesSelector(nodes, nodes[1], tc.s); got != tc.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
