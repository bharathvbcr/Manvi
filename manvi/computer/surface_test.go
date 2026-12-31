package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestSanitizeSurfaceParityAndFailClosed(t *testing.T) {
	domSurface := DOMFrameSurface("https://bank.example", "frame-main", "Pay synthetic-secret-42")
	domSurface.URL = "https://bank.example/pay?acct=synthetic-secret-42"
	scriptSurface := ScriptContextSurface("node", "ctx-ledger-1", "Run synthetic-secret-42")

	privateVal := "synthetic-secret-42"
	privateID := "acct-synthetic-secret-42"

	domObs := Observation{
		ID:       "obs-dom-1",
		Epoch:    1,
		Complete: true,
		Surface:  domSurface,
		Nodes: []Node{
			{
				ID:         "n0",
				Role:       "text_field",
				Name:       "Member ID",
				Value:      &privateVal,
				Identifier: &privateID,
				Enabled:    true,
				Editable:   true,
				Actions:    []string{"set_value"},
				Handle:     DOMBackendIDHandle(4201),
			},
		},
		Screenshot: nil,
	}

	scriptObs := Observation{
		ID:       "obs-script-1",
		Epoch:    1,
		Complete: true,
		Surface:  scriptSurface,
		Nodes: []Node{
			{
				ID:       "n0",
				Role:     "command",
				Name:     "Ledger step synthetic-secret-42",
				Value:    &privateVal,
				Enabled:  true,
				Editable: false,
				Actions:  []string{"press"},
				Handle:   ScriptKeyHandle("step:synthetic-secret-42"),
			},
		},
		Screenshot: nil,
	}

	// 1. Approved dom_frame without screenshot succeeds and scrubs all sensitive fields.
	domPolicy := PrivacyPolicy{
		Surface:          &domSurface,
		Watched:          []string{privateVal},
		SensitiveTargets: []Selector{{Name: "Member ID"}},
	}
	safeDOM, digestsDOM, err := sanitizeFrame(domObs, domPolicy, true)
	if err != nil {
		t.Fatalf("sanitizeFrame(dom_frame) failed: %v", err)
	}
	if safeDOM.Screenshot != nil {
		t.Fatal("screenshot-free dom_frame observation unexpectedly populated Screenshot")
	}
	if digestsDOM.semantic == ([32]byte{}) || digestsDOM.frame != digestsDOM.semantic {
		t.Fatalf("expected non-zero semantic/frame digests for screenshot-free dom_frame")
	}
	encodedDOM, err := json.Marshal(safeDOM)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedDOM), privateVal) {
		t.Fatalf("sensitive value leaked in sanitized dom_frame observation: %s", encodedDOM)
	}
	if safeDOM.Nodes[0].Value == nil || *safeDOM.Nodes[0].Value != redactedText {
		t.Fatalf("expected sensitive dom_frame node value to be redacted, got %v", safeDOM.Nodes[0].Value)
	}

	// 2. Approved script_context without screenshot succeeds and scrubs title, node text, and script_key.
	scriptPolicy := PrivacyPolicy{
		Surface: &scriptSurface,
		Watched: []string{privateVal},
	}
	safeScript, digestsScript, err := sanitizeFrame(scriptObs, scriptPolicy, true)
	if err != nil {
		t.Fatalf("sanitizeFrame(script_context) failed: %v", err)
	}
	if safeScript.Screenshot != nil {
		t.Fatal("screenshot-free script_context observation unexpectedly populated Screenshot")
	}
	if digestsScript.semantic == ([32]byte{}) || digestsScript.frame != digestsScript.semantic {
		t.Fatalf("expected non-zero semantic/frame digests for screenshot-free script_context")
	}
	encodedScript, err := json.Marshal(safeScript)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedScript), privateVal) {
		t.Fatalf("sensitive value leaked in sanitized script_context observation: %s", encodedScript)
	}

	// 3. Mismatched or invalid surface identities fail closed.
	wrongOrigin := DOMFrameSurface("https://evil.example", "frame-main", "Pay")
	wrongFrame := DOMFrameSurface("https://bank.example", "frame-other", "Pay")
	wrongRuntime := ScriptContextSurface("python", "ctx-ledger-1", "Run")
	wrongCtx := ScriptContextSurface("node", "ctx-other", "Run")
	emptyDOM := DOMFrameSurface("", "frame-main", "Pay")

	mismatchCases := []struct {
		name   string
		obs    Observation
		policy PrivacyPolicy
	}{
		{"dom wrong origin", func() Observation { o := domObs; o.Surface = wrongOrigin; return o }(), domPolicy},
		{"dom wrong frame_id", func() Observation { o := domObs; o.Surface = wrongFrame; return o }(), domPolicy},
		{"dom empty origin", func() Observation { o := domObs; o.Surface = emptyDOM; return o }(), domPolicy},
		{"dom against script policy", domObs, scriptPolicy},
		{"script wrong runtime", func() Observation { o := scriptObs; o.Surface = wrongRuntime; return o }(), scriptPolicy},
		{"script wrong context_id", func() Observation { o := scriptObs; o.Surface = wrongCtx; return o }(), scriptPolicy},
		{"script against dom policy", scriptObs, domPolicy},
		{"empty policy", domObs, PrivacyPolicy{}},
	}
	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			if safe, _, err := sanitizeFrame(tc.obs, tc.policy, true); err == nil || safe.ID != "" {
				t.Fatalf("expected sanitizeFrame to reject %s, got safe=%+v err=%v", tc.name, safe, err)
			}
		})
	}

	// 4. os_window surface without a PNG screenshot still fails closed.
	osObs := observationFixture(t)
	osObs.Screenshot = nil
	if safe, _, err := sanitizeFrame(osObs, PrivacyPolicy{PID: 1, WindowID: 2}, true); err == nil || safe.ID != "" {
		t.Fatalf("expected os_window without screenshot to fail closed, got safe=%+v err=%v", safe, err)
	}

	// 5. Visual anchors still require a PNG screenshot even on non-visual surfaces.
	if _, err := CreateVisualAnchor(domObs, domPolicy, PixelRect{X: 0, Y: 0, Width: 8, Height: 8}, PixelRect{X: 0, Y: 0, Width: 8, Height: 8}, PixelPoint{}); err == nil {
		t.Fatal("expected CreateVisualAnchor to fail on screenshot-free dom_frame")
	}
	visualAnchor, err := CreateVisualAnchor(paintedObservation(t, observationFixture(t)), PrivacyPolicy{PID: 1, WindowID: 2}, PixelRect{X: 60, Y: 40, Width: 8, Height: 8}, PixelRect{X: 60, Y: 40, Width: 8, Height: 8}, PixelPoint{})
	if err != nil {
		t.Fatalf("failed to build reference visual anchor: %v", err)
	}
	if err := validateVisualPrivacy(domObs, domPolicy, &visualAnchor); err == nil {
		t.Fatal("expected validateVisualPrivacy to reject screenshot-free observation")
	}
	var wr workResult
	if _, err := wr.approval(domObs, domPolicy, workflow.Selector{Visual: &visualAnchor}); err == nil {
		t.Fatal("expected approval for visual step to reject screenshot-free observation")
	}
}

// headlessSurfaceWorker is a reference mock worker for non-visual surfaces
// (dom_frame, script_context) that completes observe, resolve, approve, act,
// and human takeover cycles without OS PIDs, window handles, or PNG frames.
type headlessSurfaceWorker struct {
	mu          sync.Mutex
	observation Observation
	obsSeq      int
	focused     int
	acted       int
	humanActed  int
	onFocus     func(*Observation)
	onAct       func(Action, *Observation)
}

func (w *headlessSurfaceWorker) Focus(_ context.Context, s Session) (Session, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.focused++
	if w.onFocus != nil {
		w.onFocus(&w.observation)
	}
	return s, nil
}

func (w *headlessSurfaceWorker) Observe(_ context.Context, s Session) (Observation, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.obsSeq++
	o := ownedObservation(w.observation)
	o.ID = fmt.Sprintf("headless-obs-%d", w.obsSeq)
	o.Epoch = s.Epoch
	return o, nil
}

func (w *headlessSurfaceWorker) Resolve(_ context.Context, _ Session, _ string, sel Selector) (Node, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var matched *Node
	for i := range w.observation.Nodes {
		n := &w.observation.Nodes[i]
		if (sel.Role == "" || n.Role == sel.Role) &&
			(sel.Name == "" || n.Name == sel.Name) &&
			(sel.Identifier == "" || (n.Identifier != nil && *n.Identifier == sel.Identifier)) {
			if matched != nil {
				return Node{}, &BrokerError{Code: "target_ambiguous", Delivery: "not_sent", Message: "ambiguous"}
			}
			matched = n
		}
	}
	if matched == nil {
		return Node{}, &BrokerError{Code: "target_missing", Delivery: "not_sent", Message: "missing"}
	}
	return *matched, nil
}

func (w *headlessSurfaceWorker) Approve(_ context.Context, _ Session, _ Action) (string, error) {
	return "headless-approval-1", nil
}

func (w *headlessSurfaceWorker) Act(_ context.Context, _ Session, a Action) (Receipt, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.acted++
	if w.onAct != nil {
		w.onAct(a, &w.observation)
	}
	return Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
}

func (w *headlessSurfaceWorker) Control(_ context.Context, s Session, _ string) (Session, error) {
	s.Epoch++
	return s, nil
}

func (w *headlessSurfaceWorker) Resume(_ context.Context, s Session, _ string) (Session, error) {
	s.Epoch++
	return s, nil
}

func (w *headlessSurfaceWorker) HumanAct(_ context.Context, _ Session, a Action) (Receipt, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.humanActed++
	return Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
}

func TestHeadlessDOMAndScriptReferenceWorkerLifecycle(t *testing.T) {
	cases := []struct {
		name    string
		surface Surface
		handle  NodeHandle
		app     string
	}{
		{
			name:    "dom_frame",
			surface: DOMFrameSurface("https://app.example", "tab-7", "Checkout"),
			handle:  DOMBackendIDHandle(7001),
			app:     "browser-dom",
		},
		{
			name:    "script_context",
			surface: ScriptContextSurface("bun", "script-ctx-9", "Batch Sync"),
			handle:  ScriptKeyHandle("submit_job"),
			app:     "script-runner",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := workflow.Capability{
				SchemaVersion: 1,
				ID:            "headless." + tc.name,
				Revision:      "1",
				Application:   tc.app,
				Limits:        workflow.DefaultLimits(),
				Targets: map[string]workflow.Selector{
					"submit": {Role: "button", Name: "Submit"},
					"status": {Role: "text_field", Name: "Status"},
				},
				Steps: []workflow.Step{
					{ID: "submit", Target: "submit", Kind: "press", Effect: "read"},
					{ID: "read", Target: "status", Kind: "extract", Effect: "read", Output: "status", OutputType: "string"},
				},
			}
			rawSpec, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			prog, err := workflow.Compile(rawSpec)
			if err != nil {
				t.Fatal(err)
			}

			statusVal := "ok"
			worker := &headlessSurfaceWorker{
				observation: Observation{
					Epoch:    1,
					Complete: true,
					Surface:  tc.surface,
					Nodes: []Node{
						{
							ID:      "n0",
							Role:    "button",
							Name:    "Submit",
							Enabled: true,
							Actions: []string{"press"},
							Handle:  tc.handle,
						},
						{
							ID:      "n1",
							Role:    "text_field",
							Name:    "Status",
							Value:   &statusVal,
							Enabled: true,
							Handle:  tc.handle,
						},
					},
					Screenshot: nil,
				},
			}

			var observedRecords int
			run, err := StartRun(safetyContext(t), RunOptions{
				Program: prog,
				Desktop: worker,
				Session: Session{ID: "sess-" + tc.name, RunID: "run-" + tc.name, Epoch: 1, Surface: tc.surface},
				OnRecord: func(r Record) error {
					if r.Observation != nil {
						observedRecords++
						if r.Observation.Screenshot != nil {
							return errors.New("expected screenshot-free observation")
						}
					}
					return nil
				},
			})
			if err != nil {
				t.Fatalf("StartRun(%s): %v", tc.name, err)
			}
			res, err := run.Wait(safetyContext(t))
			if err != nil {
				t.Fatalf("Wait(%s): %v", tc.name, err)
			}
			if res.State.Phase != workflow.Completed {
				t.Fatalf("expected Completed phase, got %s (reason=%q)", res.State.Phase, res.State.Reason)
			}
			if worker.acted != 1 || observedRecords == 0 {
				t.Fatalf("expected 1 act and >=1 observations, got acted=%d observations=%d", worker.acted, observedRecords)
			}
		})
	}
}

func TestHumanTakeoverRevalidationWithDOMBackendID(t *testing.T) {
	// 1. Direct sameHumanTarget check: inserting an unrelated sibling shifts
	// ephemeral node IDs and traversal position, but keeping dom_backend_id
	// preserves human target identity.
	before := Node{
		ID:      "n1",
		Role:    "button",
		Name:    "Approve Transfer",
		Enabled: true,
		Actions: []string{"press"},
		Handle:  DOMBackendIDHandle(5501),
	}
	afterSiblingInserted := Node{
		ID:      "n2",
		Role:    "button",
		Name:    "Approve Transfer",
		Enabled: true,
		Actions: []string{"press"},
		Handle:  DOMBackendIDHandle(5501),
	}
	if !sameHumanTarget(before, afterSiblingInserted) {
		t.Fatal("sameHumanTarget should pass when DOM node keeps its dom_backend_id after sibling insertion")
	}
	differentBackendID := afterSiblingInserted
	differentBackendID.Handle = DOMBackendIDHandle(9999)
	if sameHumanTarget(before, differentBackendID) {
		t.Fatal("sameHumanTarget must reject a DOM node whose dom_backend_id changed")
	}

	// 2. End-to-end human takeover revalidation on a screenshot-free dom_frame
	// when sibling DOM nodes shift order and get fresh ephemeral IDs.
	domSurface := DOMFrameSurface("https://bank.example", "main", "Transfer")
	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "dom.takeover",
		Revision:      "1",
		Application:   "browser-dom",
		Limits:        workflow.DefaultLimits(),
		Targets: map[string]workflow.Selector{
			"confirm": {Role: "button", Name: "Confirm"},
			"status":  {Role: "text_field", Name: "Status"},
		},
		Steps: []workflow.Step{
			{ID: "confirm", Target: "confirm", Kind: "press", Effect: "change"},
			{ID: "read", Target: "status", Kind: "extract", Effect: "read", Output: "status", OutputType: "string"},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(rawSpec)
	if err != nil {
		t.Fatal(err)
	}

	worker := &headlessSurfaceWorker{
		observation: Observation{
			Epoch:    1,
			Complete: true,
			Surface:  domSurface,
			Nodes: []Node{
				{ID: "n0", Role: "button", Name: "Cancel", Enabled: true, Actions: []string{"press"}, Handle: DOMBackendIDHandle(1001)},
				{ID: "n1", Role: "button", Name: "Confirm", Enabled: true, Actions: []string{"press"}, Handle: DOMBackendIDHandle(2002)},
			},
			Screenshot: nil,
		},
	}

	records := make(chan Record, 64)
	ctx := safetyContext(t)
	run, err := StartRun(ctx, RunOptions{
		Program:  prog,
		Desktop:  worker,
		Session:  Session{ID: "sess-dom", RunID: "run-dom", Epoch: 1, Surface: domSurface},
		OnRecord: func(r Record) error { records <- r; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !run.Snapshot().Terminal() {
			_ = run.Send(safetyContext(t), Control{Kind: "cancel", Epoch: run.Snapshot().Epoch})
		}
		_, _ = run.Wait(safetyContext(t))
	}()

	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	s = waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case rec := <-records:
			if rec.Kind == "observation" && rec.Stage == "refresh" {
				goto refreshed
			}
		case <-ctx.Done():
			t.Fatal("paused refresh observation missing")
		}
	}
refreshed:
	observed := run.Observation()
	// Shift sibling DOM node order and assign fresh ephemeral IDs during focus,
	// while keeping stable dom_backend_id handles.
	worker.mu.Lock()
	worker.onFocus = func(o *Observation) {
		o.Nodes = []Node{
			{ID: "fresh-0", Role: "button", Name: "Confirm", Enabled: true, Actions: []string{"press"}, Handle: DOMBackendIDHandle(2002)},
			{ID: "fresh-1", Role: "button", Name: "Cancel", Enabled: true, Actions: []string{"press"}, Handle: DOMBackendIDHandle(1001)},
		}
	}
	worker.mu.Unlock()

	if err := run.Send(ctx, Control{
		Kind:  "human_act",
		Epoch: s.Epoch,
		Action: Action{
			ActionID:      "human-dom-confirm",
			ObservationID: observed.ID,
			TargetID:      "n1",
			Kind:          "press",
			Effect:        "change",
		},
	}); err != nil {
		t.Fatal(err)
	}

	var receipt *Receipt
	for receipt == nil {
		select {
		case rec := <-records:
			if rec.Kind == "human_action" {
				receipt = rec.Receipt
			}
			if rec.Kind == "human_action_rejected" {
				t.Fatalf("human action unexpectedly rejected: %s", rec.Reason)
			}
		case <-ctx.Done():
			t.Fatal("human_action receipt missing")
		}
	}
	if receipt.Delivery != "sent" || worker.humanActed != 1 {
		t.Fatalf("expected human action sent, got receipt=%+v humanActed=%d", receipt, worker.humanActed)
	}
}

func TestSessionBackwardCompatibility(t *testing.T) {
	legacy := Session{
		ID:    "sess-1",
		RunID: "run-1",
		Epoch: 1,
		Window: Window{
			PID:             42,
			ID:              7,
			Title:           "Jarvis Bank",
			ProcessIdentity: "42:1:2:/bin/bank",
			Bounds:          Bounds{X: 0, Y: 0, Width: 800, Height: 600},
			Foreground:      true,
			Scale:           2,
		},
	}
	surface := legacy.EffectiveSurface()
	if surface.Kind != SurfaceOSWindow || surface.PID != 42 || surface.WindowID != 7 || surface.Title != "Jarvis Bank" {
		t.Fatalf("legacy Session.EffectiveSurface() = %+v, want os_window with PID 42 and WindowID 7", surface)
	}
	if w, ok := surface.OSWindow(); !ok || w.PID != 42 || w.ID != 7 || w.Scale != 2 {
		t.Fatalf("OSWindow() round-trip mismatch: ok=%v w=%+v", ok, w)
	}
}
