package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func compileCapability(t *testing.T, spec workflow.Capability) *workflow.Program {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadOnlyTargetsCanonicalCollectionAndLimits(t *testing.T) {
	if _, err := ReadOnlyTargets(nil, false); err == nil {
		t.Fatal("expected error for nil program")
	}

	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "bank.lookup",
		Revision:      "1",
		Application:   "bank",
		Parameters:    []workflow.Parameter{{Name: "member", Type: "string"}},
		Targets: map[string]workflow.Selector{
			"member_field": {Role: "text_field", Name: "Member ID"},
			"search_btn": {
				Rationale: "prefer stable identifier over label",
				Stability: "identifier",
				Strategies: []workflow.Selector{
					{Role: "button", Identifier: "search_btn"},
					{Role: "button", Name: "Search", Ancestor: "Toolbar"},
				},
			},
			"dup_search": {Role: "button", Identifier: "search_btn"},
			"submit_btn": {Role: "button", Name: "Submit"},
			"banner":     {Role: "text", Name: "Session warning"},
			"dismiss":    {Role: "button", Name: "Dismiss"},
			"balance":    {Role: "text_field", Name: "Balance"},
		},
		Recoveries: []workflow.Recovery{
			{
				ID:     "dismiss_banner",
				When:   workflow.RecoveryWhen{Target: "banner", Predicate: workflow.Predicate{Op: "exists"}},
				Action: workflow.RecoveryAction{Kind: "press", Target: "dismiss"},
				Max:    2,
			},
		},
		Limits: workflow.DefaultLimits(),
		Steps: []workflow.Step{
			{ID: "fill", Kind: "set_value", Target: "member_field", Effect: "read", Input: workflow.Ref{Source: "input", Key: "member"}},
			{ID: "search", Kind: "press", Target: "search_btn", Effect: "read"},
			{ID: "search_again", Kind: "click", Target: "dup_search", Effect: "read"},
			{ID: "submit", Kind: "press", Target: "submit_btn", Effect: "change"},
			{ID: "extract", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "string"},
		},
	}
	p := compileCapability(t, spec)

	got, err := ReadOnlyTargets(p, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []Selector{
		{Role: "text_field", Name: "Member ID"},
		{Role: "button", Identifier: "search_btn"},
		{Role: "button", Name: "Search", AncestorName: "Toolbar"},
		{Role: "button", Name: "Dismiss"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadOnlyTargets(p, false) =\n%+v\nwant:\n%+v", got, want)
	}

	gotAssisted, err := ReadOnlyTargets(p, true)
	if err != nil {
		t.Fatal(err)
	}
	// Dismiss is already present from recovery, so only Back should be appended.
	wantAssisted := append(append([]Selector(nil), want...), Selector{Role: "button", Name: "Back"})
	if !reflect.DeepEqual(gotAssisted, wantAssisted) {
		t.Fatalf("ReadOnlyTargets(p, true) =\n%+v\nwant:\n%+v", gotAssisted, wantAssisted)
	}

	// Enforce 64-selector cap: 64 passes, 65 fails, and 63 + assisted=true (65) fails.
	makeSizedProgram := func(n int) *workflow.Program {
		targets := map[string]workflow.Selector{
			"done": {Role: "text", Name: "Done"},
		}
		steps := make([]workflow.Step, 0, n+1)
		for i := range n {
			name := fmt.Sprintf("t%d", i)
			targets[name] = workflow.Selector{Role: "button", Name: fmt.Sprintf("Button %d", i)}
			steps = append(steps, workflow.Step{ID: fmt.Sprintf("s%d", i), Kind: "press", Target: name, Effect: "read"})
		}
		steps = append(steps, workflow.Step{ID: "check", Kind: "assert", Target: "done", Effect: "read", Predicate: workflow.Predicate{Op: "exists"}})
		return compileCapability(t, workflow.Capability{
			SchemaVersion: 1,
			ID:            "cap.limit",
			Revision:      "1",
			Application:   "app",
			Targets:       targets,
			Limits:        workflow.DefaultLimits(),
			Steps:         steps,
		})
	}

	p64 := makeSizedProgram(64)
	sels64, err := ReadOnlyTargets(p64, false)
	if err != nil || len(sels64) != 64 {
		t.Fatalf("expected 64 selectors to succeed, got len=%d err=%v", len(sels64), err)
	}
	if _, err := ReadOnlyTargets(p64, true); err == nil {
		t.Fatal("expected 64 + assisted selectors to exceed 64 cap")
	}
	p65 := makeSizedProgram(65)
	if _, err := ReadOnlyTargets(p65, false); err == nil {
		t.Fatal("expected 65 selectors to exceed 64 cap")
	}
}

func TestClientAttachReflectsReadOnlyTargets(t *testing.T) {
	c, _ := attachmentClient(
		pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"s1","epoch":1,"window":{"pid":42},"read_only_targets":[{"role":"button","name":"Search"}]}`)}},
		pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"s2","epoch":1,"window":{"pid":42},"read_only_targets":[]}`)}},
		pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"s3","epoch":1,"window":{"pid":42}}`)}},
	)

	s1, err := c.Attach(context.Background(), "run-1", 42, []Selector{{Role: "button", Name: "Search"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s1.ReadOnlyTargets) != 1 || s1.ReadOnlyTargets[0].Role != "button" || s1.ReadOnlyTargets[0].Name != "Search" {
		t.Fatalf("unexpected reflected ReadOnlyTargets: %+v", s1.ReadOnlyTargets)
	}

	s2, err := c.AttachFocused(context.Background(), "run-2", 42, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s2.ReadOnlyTargets == nil || len(s2.ReadOnlyTargets) != 0 {
		t.Fatalf("expected non-nil empty slice for empty read_only_targets, got %#v", s2.ReadOnlyTargets)
	}

	s3, err := c.Attach(context.Background(), "run-3", 42, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s3.ReadOnlyTargets != nil {
		t.Fatalf("expected nil ReadOnlyTargets when omitted by older broker, got %#v", s3.ReadOnlyTargets)
	}
}

func TestStartRunValidatesPreAttachedReadOnlyTargets(t *testing.T) {
	t.Run("incomplete_allowlist_fails_fast_before_desktop_rpc", func(t *testing.T) {
		c, p := attachmentClient()
		opts, _ := runFixture(t, false)
		opts.Desktop = c
		opts.Session = Session{
			ID:              "preattached",
			RunID:           "run",
			Epoch:           1,
			Window:          Window{PID: 42},
			ReadOnlyTargets: []Selector{},
		}
		_, err := StartRun(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "Search") {
			t.Fatalf("expected startup validation error naming missing Search selector, got %v", err)
		}
		p.mu.Lock()
		reqs := len(p.requests)
		p.mu.Unlock()
		if reqs != 0 {
			t.Fatalf("expected zero broker requests on startup validation failure, got %d", reqs)
		}
	})

	t.Run("nil_allowlist_remains_compatible_for_non_client_double", func(t *testing.T) {
		opts, d := runFixture(t, false)
		d.enforcePolicy = false
		opts.Session.ReadOnlyTargets = nil
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatalf("expected nil ReadOnlyTargets on non-Client test double to start cleanly, got %v", err)
		}
		res, err := run.Wait(ctx)
		if err != nil || res.State.Phase != workflow.Completed {
			t.Fatalf("expected run to complete, got phase=%s err=%v", res.State.Phase, err)
		}
	})
}

func TestTestDesktopEnforcesReadOnlyAndSingleUseApproval(t *testing.T) {
	opts, d := runFixture(t, false)
	s := opts.Session
	ctx := context.Background()

	// Allowlisted read target succeeds without ApprovalID.
	if _, err := d.Act(ctx, s, Action{ActionID: "a1", ObservationID: "o1", TargetID: "search", Kind: "press", Effect: "read"}); err != nil {
		t.Fatalf("expected allowlisted read action to succeed, got %v", err)
	}

	// Non-allowlisted read target without ApprovalID is refused.
	nonAllowlistedSession := s
	nonAllowlistedSession.ReadOnlyTargets = []Selector{}
	_, err := d.Act(ctx, nonAllowlistedSession, Action{ActionID: "a2", ObservationID: "o1", TargetID: "search", Kind: "press", Effect: "read"})
	var be *BrokerError
	if !errors.As(err, &be) || be.Code != "approval_required" || be.Delivery != "not_sent" {
		t.Fatalf("expected approval_required/not_sent, got %v", err)
	}

	// Single-use approval succeeds once and cannot be reused.
	act := Action{ActionID: "a3", ObservationID: "o1", TargetID: "search", Kind: "press", Effect: "change"}
	grant, err := d.Approve(ctx, s, act)
	if err != nil {
		t.Fatal(err)
	}
	act.ApprovalID = grant
	if _, err := d.Act(ctx, s, act); err != nil {
		t.Fatalf("expected approved change action to succeed, got %v", err)
	}
	if _, err := d.Act(ctx, s, act); !errors.As(err, &be) || be.Code != "approval_required" {
		t.Fatalf("expected reused approval to fail with approval_required, got %v", err)
	}
}

func TestHumanActAndAssistedActionApproveOnlyWhenNotAllowlisted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		control    string
		allowlist  []Selector
		wantGrants int
	}{
		{
			name:       "human_act_read_allowlisted_skips_approve",
			control:    "human_act",
			allowlist:  []Selector{{Role: "button", Name: "Back"}},
			wantGrants: 0,
		},
		{
			name:       "human_act_read_not_allowlisted_calls_approve",
			control:    "human_act",
			allowlist:  []Selector{},
			wantGrants: 1,
		},
		{
			name:       "assisted_action_allowlisted_skips_approve",
			control:    "assisted_action",
			allowlist:  []Selector{{Role: "button", Name: "Back"}},
			wantGrants: 0,
		},
		{
			name:       "assisted_action_not_allowlisted_calls_approve",
			control:    "assisted_action",
			allowlist:  []Selector{},
			wantGrants: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, base := runFixture(t, true)
			base.observation.Nodes[0].Bounds = &Bounds{X: 5, Y: 5, Width: 20, Height: 10}
			base.observation.Nodes = append(base.observation.Nodes, Node{
				ID:      "back",
				Role:    "button",
				Name:    "Back",
				Enabled: true,
				Actions: []string{"press"},
				Bounds:  &Bounds{X: 30, Y: 5, Width: 20, Height: 10},
			})
			d := &humanAdmissionDesktop{testDesktop: base}
			opts.Desktop = d
			opts.Assisted = true
			opts.Session.ReadOnlyTargets = tc.allowlist
			records := make(chan Record, 64)
			opts.OnRecord = func(r Record) error { records <- r; return nil }
			ctx := safetyContext(t)
			run, err := StartRun(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				s := run.Snapshot()
				if !s.Terminal() {
					_ = run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch})
				}
				_, _ = run.Wait(ctx)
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
				rec := <-records
				if rec.Kind == "observation" && rec.Stage == "refresh" {
					break
				}
			}
			obs := run.Observation()
			a := Action{ActionID: "act-1", ObservationID: obs.ID, TargetID: "back", Kind: "press", Effect: "read"}
			ctrl := Control{Kind: tc.control, Epoch: s.Epoch, ObservationID: obs.ID, ActionID: a.ActionID, Action: a}
			if err := run.Send(ctx, ctrl); err != nil {
				t.Fatal(err)
			}
			var receipt *Receipt
			for receipt == nil {
				select {
				case rec := <-records:
					if rec.Kind == "human_action" {
						receipt = rec.Receipt
					}
				case <-ctx.Done():
					t.Fatal("timed out waiting for human_action receipt")
				}
			}
			if receipt.Delivery != "sent" {
				t.Fatalf("expected sent delivery, got %+v", receipt)
			}
			d.mu.Lock()
			grants, sent := d.grants, d.humanSent
			d.mu.Unlock()
			if grants != tc.wantGrants || sent != 1 {
				t.Fatalf("grants=%d (want %d), sent=%d (want 1)", grants, tc.wantGrants, sent)
			}
		})
	}
}

type failingAssistedDesktop struct {
	*testDesktop
	mu        sync.Mutex
	failErr   error
	failOnce  bool
	humanActs int
}

func (d *failingAssistedDesktop) HumanAct(ctx context.Context, s Session, a Action) (Receipt, error) {
	d.mu.Lock()
	d.humanActs++
	err := d.failErr
	if d.failOnce && err != nil {
		d.failErr = nil
	}
	d.mu.Unlock()
	if err != nil {
		delivery := "unknown"
		var be *BrokerError
		if errors.As(err, &be) && be.Delivery != "" {
			delivery = be.Delivery
		}
		return Receipt{ActionID: a.ActionID, Delivery: delivery}, err
	}
	return d.testDesktop.HumanAct(ctx, s, a)
}

func TestAssistedUsedPreservedOnNotSentAndConsumedOnSentOrUnknown(t *testing.T) {
	t.Run("not_sent_preserves_allowance_and_sent_consumes_it", func(t *testing.T) {
		opts, base := runFixture(t, true)
		base.observation.Nodes = append(base.observation.Nodes, Node{ID: "back", Name: "Back", Role: "button", Enabled: true, Actions: []string{"press"}})
		d := &failingAssistedDesktop{
			testDesktop: base,
			failErr:     &BrokerError{Code: "window_changed", Message: "window moved", Delivery: "not_sent"},
			failOnce:    true,
		}
		opts.Desktop = d
		opts.Assisted = true
		records := make(chan Record, 64)
		opts.OnRecord = func(r Record) error { records <- r; return nil }
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			s := run.Snapshot()
			if !s.Terminal() {
				_ = run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch})
			}
			_, _ = run.Wait(ctx)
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
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "refresh" {
				break
			}
		}

		// First attempt fails with delivery: not_sent -> allowance must be preserved.
		obs := run.Observation()
		a1 := Action{ActionID: "rec-1", ObservationID: obs.ID, TargetID: "back", Kind: "press", Effect: "read"}
		if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: obs.ID, ActionID: a1.ActionID, Action: a1}); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case rec := <-records:
				if rec.Kind == "control_refused" && rec.Actor == "model_recovery" {
					goto retry
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for first assisted_action refusal")
			}
		}
	retry:
		// Refresh to pick up a fresh observation and retry assisted_action.
		if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "refresh" {
				break
			}
		}
		obs = run.Observation()
		a2 := Action{ActionID: "rec-2", ObservationID: obs.ID, TargetID: "back", Kind: "press", Effect: "read"}
		if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: obs.ID, ActionID: a2.ActionID, Action: a2}); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case rec := <-records:
				if rec.Kind == "observation" && rec.Stage == "human_after" && rec.Actor == "model_recovery" {
					goto secondDone
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for retried assisted_action to succeed")
			}
		}
	secondDone:
		// Third attempt must be refused because the second succeeded (delivery: sent).
		obs = run.Observation()
		a3 := Action{ActionID: "rec-3", ObservationID: obs.ID, TargetID: "back", Kind: "press", Effect: "read"}
		if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: obs.ID, ActionID: a3.ActionID, Action: a3}); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case rec := <-records:
				if rec.Kind == "control_refused" && rec.Actor == "model_recovery" && strings.Contains(rec.Reason, "already consumed") {
					return
				}
			case <-ctx.Done():
				t.Fatal("expected third assisted_action to be refused as already consumed")
			}
		}
	})

	t.Run("unknown_delivery_consumes_allowance_and_never_refunds", func(t *testing.T) {
		opts, base := runFixture(t, true)
		base.observation.Nodes = append(base.observation.Nodes, Node{ID: "back", Name: "Back", Role: "button", Enabled: true, Actions: []string{"press"}})
		d := &failingAssistedDesktop{
			testDesktop: base,
			failErr:     &BrokerError{Code: "helper_timeout", Message: "dispatch uncertain", Delivery: "unknown"},
			failOnce:    true,
		}
		opts.Desktop = d
		opts.Assisted = true
		records := make(chan Record, 64)
		opts.OnRecord = func(r Record) error { records <- r; return nil }
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		s = waitPhase(t, ctx, run, workflow.Paused)
		if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "refresh" {
				break
			}
		}
		obs := run.Observation()
		a := Action{ActionID: "rec-unknown", ObservationID: obs.ID, TargetID: "back", Kind: "press", Effect: "read"}
		if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: obs.ID, ActionID: a.ActionID, Action: a}); err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res.State.Phase != workflow.Unknown {
			t.Fatalf("expected outcome_unknown after uncertain delivery, got %s", res.State.Phase)
		}
	})
}

// brokerFaithfulPipe simulates the Rust native broker wire protocol in-process
// behind a real *Client, enforcing attach-time read_only_targets reflection,
// observation/epoch invalidation, and single-use approval admission.
type brokerFaithfulPipe struct {
	mu              sync.Mutex
	client          *Client
	window          Window
	nodes           []Node
	screenshot      Screenshot
	sessionID       string
	runID           string
	epoch           uint64
	paused          bool
	readOnlyTargets []Selector
	obsSeq          uint64
	currentObsID    string
	approvalSeq     uint64
	approvals       map[string]testApprovalBinding
	attachPayloads  [][]Selector
	approveCalls    int
	actCalls        int
	humanActCalls   int
}

func newBrokerFaithfulClient(t *testing.T, o Observation) (*Client, *brokerFaithfulPipe) {
	t.Helper()
	p := &brokerFaithfulPipe{
		window:     o.Window,
		nodes:      ownedObservation(o).Nodes,
		screenshot: o.Screenshot,
	}
	done := make(chan struct{})
	close(done)
	c := &Client{in: p, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: done}
	p.client = c
	return c, p
}

func (p *brokerFaithfulPipe) Close() error { return nil }

func (p *brokerFaithfulPipe) Write(raw []byte) (int, error) {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return 0, err
	}
	reply := p.handle(req)
	p.client.mu.Lock()
	ch := p.client.pending[req.ID]
	p.client.mu.Unlock()
	if ch != nil {
		ch <- reply
	}
	return len(raw), nil
}

func (p *brokerFaithfulPipe) handle(req request) pendingResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	okResp := func(v any) pendingResult {
		b, err := json.Marshal(v)
		if err != nil {
			return pendingResult{err: err}
		}
		return pendingResult{response: response{ID: req.ID, OK: true, Result: b}}
	}
	errResp := func(code, msg string) pendingResult {
		return pendingResult{response: response{ID: req.ID, OK: false, Error: &BrokerError{Code: code, Message: msg, Delivery: "not_sent"}}}
	}

	switch req.Op {
	case "attach":
		var payload struct {
			PID      uint32     `json:"pid"`
			Focus    bool       `json:"focus"`
			ReadOnly []Selector `json:"read_only_targets"`
		}
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return errResp("invalid_request", err.Error())
		}
		if len(payload.ReadOnly) > maxReadOnlyTargets {
			return errResp("policy_limit", "Too many read-only target selectors")
		}
		for _, sel := range payload.ReadOnly {
			if sel.Visual != nil {
				return errResp("invalid_policy", "Visual input always requires explicit approval")
			}
		}
		p.sessionID = "broker-session-1"
		p.runID = req.RunID
		p.epoch = 1
		p.paused = false
		p.approvals = nil
		p.readOnlyTargets = cloneReadOnlyTargets(payload.ReadOnly)
		if p.readOnlyTargets == nil {
			p.readOnlyTargets = []Selector{}
		}
		p.attachPayloads = append(p.attachPayloads, cloneReadOnlyTargets(p.readOnlyTargets))
		return okResp(map[string]any{
			"session_id":        p.sessionID,
			"epoch":             p.epoch,
			"window":            p.window,
			"read_only_targets": p.readOnlyTargets,
		})
	case "focus":
		p.approvals = nil
		p.currentObsID = ""
		return okResp(map[string]any{"window": p.window, "epoch": p.epoch})
	case "observe":
		p.approvals = nil
		p.obsSeq++
		p.currentObsID = fmt.Sprintf("broker-obs-%d", p.obsSeq)
		return okResp(Observation{
			ID:         p.currentObsID,
			Epoch:      p.epoch,
			Window:     p.window,
			Nodes:      ownedObservation(Observation{Nodes: p.nodes}).Nodes,
			Screenshot: p.screenshot,
			Complete:   true,
		})
	case "resolve":
		var payload struct {
			ObservationID string   `json:"observation_id"`
			Selector      Selector `json:"selector"`
		}
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return errResp("invalid_request", err.Error())
		}
		if payload.ObservationID != p.currentObsID {
			return errResp("stale_observation", "observation expired")
		}
		var matched *Node
		for i := range p.nodes {
			if nodeMatchesSelector(p.nodes, &p.nodes[i], payload.Selector) {
				if matched != nil {
					return errResp("target_ambiguous", "multiple nodes match")
				}
				n := p.nodes[i]
				matched = &n
			}
		}
		if matched == nil {
			return errResp("target_missing", "no node matches")
		}
		return okResp(map[string]any{"target_id": matched.ID, "node": matched})
	case "pause":
		p.epoch++
		p.paused = true
		p.approvals = nil
		p.currentObsID = ""
		return okResp(map[string]any{"epoch": p.epoch, "paused": true, "uncertain_delivery": false})
	case "resume":
		p.epoch++
		p.paused = false
		p.approvals = nil
		p.currentObsID = ""
		return okResp(map[string]any{"epoch": p.epoch, "paused": false})
	case "approve":
		var a Action
		if err := json.Unmarshal(req.Payload, &a); err != nil {
			return errResp("invalid_request", err.Error())
		}
		if a.ObservationID != p.currentObsID {
			return errResp("stale_observation", "observation expired")
		}
		p.approveCalls++
		p.approvalSeq++
		id := fmt.Sprintf("broker-approval-%d", p.approvalSeq)
		if p.approvals == nil {
			p.approvals = map[string]testApprovalBinding{}
		}
		p.approvals[id] = makeTestApprovalBinding(Session{ID: p.sessionID, RunID: p.runID, Epoch: p.epoch}, a)
		return okResp(map[string]any{"approval_id": id, "epoch": p.epoch, "single_use": true})
	case "act", "human_act":
		var a Action
		if err := json.Unmarshal(req.Payload, &a); err != nil {
			return errResp("invalid_request", err.Error())
		}
		if req.Op == "act" && p.paused {
			return errResp("human_control", "paused")
		}
		if req.Op == "human_act" && !p.paused {
			return errResp("automation_control", "not paused")
		}
		if a.ObservationID != p.currentObsID {
			return errResp("stale_observation", "observation expired")
		}
		needsApproval := a.Effect == "change" || !targetAllowlisted(p.nodes, p.readOnlyTargets, a.TargetID)
		if needsApproval {
			binding, ok := p.approvals[a.ApprovalID]
			delete(p.approvals, a.ApprovalID)
			expected := makeTestApprovalBinding(Session{ID: p.sessionID, RunID: p.runID, Epoch: p.epoch}, a)
			if !ok || a.ApprovalID == "" || binding != expected {
				return errResp("approval_required", "A single-use approval for this exact action is required")
			}
		}
		if req.Op == "act" {
			p.actCalls++
		} else {
			p.humanActCalls++
		}
		return okResp(Receipt{ActionID: a.ActionID, Delivery: "sent"})
	default:
		return pendingResult{err: io.ErrUnexpectedEOF}
	}
}

func TestEndToEndBrokerFaithfulContractPreAttachedAndUnattached(t *testing.T) {
	makeProgramAndObs := func(t *testing.T) (*workflow.Program, Observation) {
		t.Helper()
		o := observationFixture(t)
		balance := "$1,250.00"
		o.Nodes = []Node{
			{ID: "search", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}, Bounds: &Bounds{X: 5, Y: 5, Width: 20, Height: 10}},
			{ID: "submit", Role: "button", Name: "Submit", Enabled: true, Actions: []string{"press"}, Bounds: &Bounds{X: 30, Y: 5, Width: 20, Height: 10}},
			{ID: "back", Role: "button", Name: "Back", Enabled: true, Actions: []string{"press"}, Bounds: &Bounds{X: 55, Y: 5, Width: 20, Height: 10}},
			{ID: "help", Role: "button", Name: "Help", Enabled: true, Actions: []string{"press"}, Bounds: &Bounds{X: 80, Y: 5, Width: 20, Height: 10}},
			{ID: "balance", Role: "text_field", Name: "Balance", Value: &balance, Enabled: true, Bounds: &Bounds{X: 5, Y: 25, Width: 40, Height: 10}},
		}
		spec := workflow.Capability{
			SchemaVersion: 1,
			ID:            "bank.e2e",
			Revision:      "1",
			Application:   "bank",
			Targets: map[string]workflow.Selector{
				"search":  {Role: "button", Name: "Search"},
				"submit":  {Role: "button", Name: "Submit"},
				"balance": {Role: "text_field", Name: "Balance"},
			},
			Limits: workflow.DefaultLimits(),
			Steps: []workflow.Step{
				{ID: "search", Kind: "press", Target: "search", Effect: "read"},
				{ID: "submit", Kind: "press", Target: "submit", Effect: "change"},
				{ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
			},
		}
		return compileCapability(t, spec), o
	}

	t.Run("unattached_run_sends_canonical_allowlist_and_skips_approve_for_allowlisted_recovery", func(t *testing.T) {
		prog, obs := makeProgramAndObs(t)
		client, pipe := newBrokerFaithfulClient(t, obs)
		records := make(chan Record, 64)
		ctx := safetyContext(t)
		run, err := StartRun(ctx, RunOptions{
			Program:  prog,
			Desktop:  client,
			Assisted: true,
			Session:  Session{RunID: "run-unattached", Window: Window{PID: obs.Window.PID}},
			OnRecord: func(r Record) error { records <- r; return nil },
		})
		if err != nil {
			t.Fatal(err)
		}

		// Step 1 ("search", effect=read) runs automatically without Approve, then Step 2 ("submit", effect=change) awaits approval.
		s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
		pipe.mu.Lock()
		if len(pipe.attachPayloads) != 1 || len(pipe.attachPayloads[0]) != 3 {
			pipe.mu.Unlock()
			t.Fatalf("expected unattached attach to send Search+Back+Dismiss, got %+v", pipe.attachPayloads)
		}
		if pipe.actCalls != 1 || pipe.approveCalls != 0 {
			pipe.mu.Unlock()
			t.Fatalf("expected 1 read act with 0 approvals so far, got acts=%d approves=%d", pipe.actCalls, pipe.approveCalls)
		}
		pipe.mu.Unlock()

		// Pause and execute assisted_action on allowlisted Back -> no Approve needed.
		if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		s = waitPhase(t, ctx, run, workflow.Paused)
		if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "refresh" {
				break
			}
		}
		cur := run.Observation()
		if err := run.Send(ctx, Control{
			Kind:          "assisted_action",
			Epoch:         s.Epoch,
			ObservationID: cur.ID,
			ActionID:      "assisted-1",
			Action:        Action{ActionID: "assisted-1", ObservationID: cur.ID, TargetID: "back", Kind: "press", Effect: "read"},
		}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "human_after" {
				break
			}
		}
		pipe.mu.Lock()
		if pipe.humanActCalls != 1 || pipe.approveCalls != 0 {
			pipe.mu.Unlock()
			t.Fatalf("expected allowlisted assisted_action to skip Approve, got humanActs=%d approves=%d", pipe.humanActCalls, pipe.approveCalls)
		}
		pipe.mu.Unlock()

		// Resume, approve Step 2 ("submit"), and complete.
		if err := run.Send(ctx, Control{Kind: "resume", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		s = waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(prog), ObservationID: s.Observation.ID}); err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(ctx)
		if err != nil || res.State.Phase != workflow.Completed {
			t.Fatalf("expected completed run, got phase=%s err=%v", res.State.Phase, err)
		}
		pipe.mu.Lock()
		defer pipe.mu.Unlock()
		if pipe.approveCalls != 1 || pipe.actCalls != 2 {
			t.Fatalf("expected 1 approve (change step) and 2 acts, got approves=%d acts=%d", pipe.approveCalls, pipe.actCalls)
		}
	})

	t.Run("preattached_run_approves_non_allowlisted_assisted_and_human_read_actions", func(t *testing.T) {
		prog, obs := makeProgramAndObs(t)
		client, pipe := newBrokerFaithfulClient(t, obs)
		ctx := safetyContext(t)

		// Pre-attach with assisted=false (only Search is allowlisted; Back and Help are not).
		allowlist, err := ReadOnlyTargets(prog, false)
		if err != nil {
			t.Fatal(err)
		}
		session, err := client.AttachFocused(ctx, "run-preattached", obs.Window.PID, allowlist)
		if err != nil {
			t.Fatal(err)
		}
		if len(session.ReadOnlyTargets) != 1 || session.ReadOnlyTargets[0].Name != "Search" {
			t.Fatalf("expected reflected Search allowlist, got %+v", session.ReadOnlyTargets)
		}

		records := make(chan Record, 64)
		run, err := StartRun(ctx, RunOptions{
			Program:  prog,
			Desktop:  client,
			Assisted: true,
			Session:  session,
			OnRecord: func(r Record) error { records <- r; return nil },
		})
		if err != nil {
			t.Fatal(err)
		}

		// Pause when Step 2 awaits approval.
		s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		s = waitPhase(t, ctx, run, workflow.Paused)
		if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "refresh" {
				break
			}
		}

		// assisted_action on non-allowlisted Back obtains a single-use Approve grant and succeeds.
		cur := run.Observation()
		if err := run.Send(ctx, Control{
			Kind:          "assisted_action",
			Epoch:         s.Epoch,
			ObservationID: cur.ID,
			ActionID:      "assisted-1",
			Action:        Action{ActionID: "assisted-1", ObservationID: cur.ID, TargetID: "back", Kind: "press", Effect: "read"},
		}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "human_after" {
				break
			}
		}

		// human_act (effect=read) on non-allowlisted Help also obtains a single-use Approve grant and succeeds.
		cur = run.Observation()
		if err := run.Send(ctx, Control{
			Kind:   "human_act",
			Epoch:  s.Epoch,
			Action: Action{ActionID: "human-read-1", ObservationID: cur.ID, TargetID: "help", Kind: "press", Effect: "read"},
		}); err != nil {
			t.Fatal(err)
		}
		for {
			if rec := <-records; rec.Kind == "observation" && rec.Stage == "human_after" {
				break
			}
		}

		pipe.mu.Lock()
		if pipe.humanActCalls != 2 || pipe.approveCalls != 2 {
			pipe.mu.Unlock()
			t.Fatalf("expected 2 human_acts with 2 single-use approvals, got humanActs=%d approves=%d", pipe.humanActCalls, pipe.approveCalls)
		}
		pipe.mu.Unlock()

		// Resume, approve Step 2, and complete.
		if err := run.Send(ctx, Control{Kind: "resume", Epoch: s.Epoch}); err != nil {
			t.Fatal(err)
		}
		s = waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(prog), ObservationID: s.Observation.ID}); err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(ctx)
		if err != nil || res.State.Phase != workflow.Completed {
			t.Fatalf("expected completed run, got phase=%s err=%v", res.State.Phase, err)
		}
	})
}
