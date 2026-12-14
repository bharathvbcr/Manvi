package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type attachmentPipe struct {
	mu       sync.Mutex
	client   *Client
	replies  []pendingResult
	requests []request
}

func (p *attachmentPipe) Write(raw []byte) (int, error) {
	var r request
	if err := json.Unmarshal(raw, &r); err != nil {
		return 0, err
	}
	p.mu.Lock()
	p.requests = append(p.requests, r)
	index := len(p.requests) - 1
	if index >= len(p.replies) {
		p.mu.Unlock()
		return 0, io.ErrUnexpectedEOF
	}
	reply := p.replies[index]
	p.mu.Unlock()
	p.client.mu.Lock()
	ch := p.client.pending[r.ID]
	p.client.mu.Unlock()
	ch <- reply
	return len(raw), nil
}
func (p *attachmentPipe) Close() error { return nil }

func attachmentClient(replies ...pendingResult) (*Client, *attachmentPipe) {
	p := &attachmentPipe{replies: replies}
	done := make(chan struct{})
	close(done)
	c := &Client{in: p, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: done}
	p.client = c
	return c, p
}

func nativeAttachmentFailure(code, delivery string) pendingResult {
	return pendingResult{response: response{Error: &BrokerError{Code: code, Delivery: delivery}}}
}

func TestAttachmentReadinessRetriesOnlyMissingWindowUntilOneValidSession(t *testing.T) {
	c, p := attachmentClient(nativeAttachmentFailure("window_missing", "not_sent"),
		pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"attached","epoch":1,"window":{"pid":42}}`)}})
	s, admission, err := c.AttachFocusedReady(context.Background(), "run", 42, []Selector{{Role: "button", Name: "Search"}})
	if err != nil || s.ID != "attached" || admission.Attempts != 2 || admission.LastTransientCode != "window_missing" {
		t.Fatalf("readiness failed: %+v %+v %v", s, admission, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) != 2 || p.requests[0].ID == p.requests[1].ID {
		t.Fatal("attempt IDs not unique")
	}
	for _, r := range p.requests {
		var payload struct {
			PID      uint32
			Focus    bool
			ReadOnly []Selector `json:"read_only_targets"`
		}
		if err := json.Unmarshal(r.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if r.Op != "attach" || r.RunID != "run" || r.SessionID != "" || payload.PID != 42 || !payload.Focus || len(payload.ReadOnly) != 1 || payload.ReadOnly[0].Name != "Search" {
			t.Fatalf("readiness changed scope or trusted input policy: %+v", r)
		}
	}
}
func TestAttachWithoutReadOnlyTargetsSendsEmptyArray(t *testing.T) {
	c, p := attachmentClient(pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"attached","epoch":1,"window":{"pid":42}}`)}})
	if _, _, err := c.AttachFocusedReady(context.Background(), "run", 42, nil); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var payload struct {
		ReadOnly json.RawMessage `json:"read_only_targets"`
	}
	if err := json.Unmarshal(p.requests[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload.ReadOnly) != "[]" {
		t.Fatalf("native Vec requires [] for no allowance, got %s", payload.ReadOnly)
	}
}

func TestAttachmentReadinessBoundsPersistentAmbiguity(t *testing.T) {
	calls := 0
	_, admission, err := waitForAttachment(context.Background(), context.Background(), func(context.Context) (Session, error) {
		calls++
		return Session{RunID: "run"}, &BrokerError{Code: "window_ambiguous", Delivery: "not_sent"}
	}, attachmentAttempts, time.Millisecond)
	var native *BrokerError
	if calls != attachmentAttempts || admission.Attempts != attachmentAttempts || !errors.As(err, &native) || native.Code != "window_ambiguous" {
		t.Fatalf("unbounded or incorrectly classified exhaustion: %d %+v %v", calls, admission, err)
	}
}

func TestAttachmentReadinessWaitsForRegistrationButNotDisabledAccessibility(t *testing.T) {
	for _, code := range []string{"accessibility_pending", "accessibility_inactive"} {
		t.Run(code, func(t *testing.T) {
			calls := 0
			s, admission, err := waitForAttachment(context.Background(), context.Background(), func(context.Context) (Session, error) {
				calls++
				if calls == 1 {
					return Session{}, &BrokerError{Code: code, Delivery: "not_sent"}
				}
				return Session{ID: "ready", Epoch: 1}, nil
			}, 3, time.Millisecond)
			if code == "accessibility_pending" {
				if err != nil || s.ID != "ready" || calls != 2 || admission.LastTransientCode != code {
					t.Fatalf("registration readiness: %+v %+v %v", s, admission, err)
				}
			} else if err == nil || calls != 1 {
				t.Fatalf("inactive accessibility retried: calls=%d err=%v", calls, err)
			}
		})
	}
}

// A busy application whose tree never settles used to end as a bare "context
// deadline exceeded": the budget cut the backoff and the last transient reason
// survived only in the diagnostics struct. The error now says why, while it
// still is the context error and is not a *BrokerError, so nothing that matches
// either changes.
func TestAttachmentReadinessNamesTheLastTransientReasonWhenTheBudgetRunsOut(t *testing.T) {
	for _, tc := range []struct {
		code string
		want string
	}{
		{"accessibility_pending", "accessibility tree was not ready"},
		{"window_missing", "window_missing"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			_, admission, err := waitForAttachment(ctx, ctx, func(context.Context) (Session, error) {
				return Session{}, &BrokerError{Code: tc.code, Delivery: "not_sent"}
			}, attachmentAttempts, time.Hour)
			var native *BrokerError
			if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &native) ||
				!strings.Contains(err.Error(), tc.want) || admission.LastTransientCode != tc.code {
				t.Fatalf("budget exhaustion hid the reason: %+v %v", admission, err)
			}
		})
	}
	// Caller cancellation with no transient reason stays the bare context error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := waitForAttachment(ctx, ctx, func(context.Context) (Session, error) {
		return Session{}, nil
	}, 1, time.Hour); err != context.Canceled { //nolint:errorlint // the assertion is that the error is the bare context error, not one wrapped around it
		t.Fatalf("decorated an error with no reason to add: %v", err)
	}
}

func TestAttachmentReadinessCancellationInterruptsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempted := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, _, err := waitForAttachment(ctx, ctx, func(context.Context) (Session, error) {
			close(attempted)
			return Session{}, &BrokerError{Code: "window_missing", Delivery: "not_sent"}
		}, attachmentAttempts, time.Hour)
		finished <- err
	}()
	<-attempted
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(safetyTimeout):
		t.Fatal("cancelled attachment waited for its backoff")
	}
}

func TestAttachmentReadinessNeverRetriesUncertainOrInconsistentResults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply pendingResult
	}{
		{"unknown", nativeAttachmentFailure("window_missing", "unknown")},
		{"sent", nativeAttachmentFailure("window_missing", "sent")},
		{"missing_delivery", nativeAttachmentFailure("window_ambiguous", "")},
		{"permission", nativeAttachmentFailure("accessibility_permission", "not_sent")},
		{"transport", pendingResult{err: io.ErrUnexpectedEOF}},
		{"cancelled", pendingResult{err: context.Canceled}},
		{"invalid_success", pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"possibly-attached","epoch":1,"window":{"pid":99}}`)}}},
		{"contradictory_failure", pendingResult{response: response{Error: &BrokerError{Code: "window_missing", Delivery: "not_sent"}, Result: json.RawMessage(`{"session_id":"possibly-attached"}`)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p := attachmentClient(tc.reply)
			_, admission, err := c.AttachFocusedReady(context.Background(), "run", 42, nil)
			p.mu.Lock()
			defer p.mu.Unlock()
			if err == nil || admission.Attempts != 1 || len(p.requests) != 1 {
				t.Fatalf("retried unsafe outcome: %+v %v", admission, err)
			}
		})
	}
}

func TestAttachmentReadinessHonorsAlreadyCancelledAndShorterDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, p := attachmentClient()
	_, admission, err := c.AttachFocusedReady(ctx, "run", 42, nil)
	if !errors.Is(err, context.Canceled) || admission.Attempts != 0 || len(p.requests) != 0 {
		t.Fatal("cancelled admission dispatched")
	}
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	c, p = attachmentClient(nativeAttachmentFailure("window_missing", "not_sent"))
	_, admission, err = c.AttachFocusedReady(ctx, "run", 42, nil)
	if !errors.Is(err, context.DeadlineExceeded) || admission.Attempts != 1 || len(p.requests) != 1 {
		t.Fatalf("ignored earlier caller deadline: %+v %v", admission, err)
	}
}

func TestStartRunWaitsForAFocusedNativeWindowWhenTheSessionIsUnattached(t *testing.T) {
	c, p := attachmentClient(pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"attached","epoch":1,"window":{"pid":42}}`)}})
	opts, _ := runFixture(t, false)
	opts.Desktop = c
	opts.Session = Session{RunID: "run", Window: Window{PID: 42}}
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := run.Snapshot().SessionID; got != "attached" {
		t.Fatalf("StartRun began without waiting for native attachment: session=%q", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) < 1 || p.requests[0].Op != "attach" {
		t.Fatalf("missing attach: %+v", p.requests)
	}
}

func TestStartRunNamesTheMissingPIDWhenAClientHasNoSession(t *testing.T) {
	c, _ := attachmentClient()
	opts, _ := runFixture(t, false)
	opts.Desktop = c
	opts.Session = Session{RunID: "run"}
	_, err := StartRun(context.Background(), opts)
	if err == nil || err.Error() != "unattached native run requires run identity and target PID" {
		t.Fatalf("got %v", err)
	}
}

func TestStartRunDoesNotInventANativeAttachmentForANonClientDesktop(t *testing.T) {
	opts, _ := runFixture(t, false)
	opts.Session = Session{RunID: "run", Window: Window{PID: 42}}
	_, err := StartRun(context.Background(), opts)
	if err == nil {
		t.Fatal("expected NewState to refuse an unattached non-client run")
	}
}

// slowAttachPipe answers each attach after a delay, as a broker whose helper is
// still settling the tree does. The reply is dropped if nothing waits for it.
type slowAttachPipe struct {
	client *Client
	delay  time.Duration
	reply  pendingResult
}

func (p *slowAttachPipe) Write(raw []byte) (int, error) {
	var r request
	if err := json.Unmarshal(raw, &r); err != nil {
		return 0, err
	}
	p.client.mu.Lock()
	ch := p.client.pending[r.ID]
	p.client.mu.Unlock()
	go func() {
		time.Sleep(p.delay)
		select {
		case ch <- p.reply:
		default:
		}
	}()
	return len(raw), nil
}
func (p *slowAttachPipe) Close() error { return nil }

func slowAttachClient(delay time.Duration, reply pendingResult) *Client {
	p := &slowAttachPipe{delay: delay, reply: reply}
	done := make(chan struct{})
	close(done)
	c := &Client{in: p, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: done}
	p.client = c
	return c
}

func shortenAttachment(t *testing.T, window, grace time.Duration) {
	t.Helper()
	oldWindow, oldGrace := attachmentTimeout, attachmentCallGrace
	attachmentTimeout, attachmentCallGrace = window, grace
	t.Cleanup(func() { attachmentTimeout, attachmentCallGrace = oldWindow, oldGrace })
}

func retired(c *Client) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// perf1109 H2: the window used to cancel the attempt it was waiting for. The
// broker's helper may take 12 s, longer than the 10 s window, and an attach
// cancelled after it was sent retires the broker, so an application whose tree
// never settled lost the broker instead of getting the not-ready answer. An
// attempt in flight when the window closes now finishes, and its answer decides.
func TestAttachmentReadinessLetsTheAttemptInFlightFinishWhenTheWindowCloses(t *testing.T) {
	shortenAttachment(t, 30*time.Millisecond, 5*time.Second)
	c := slowAttachClient(150*time.Millisecond, nativeAttachmentFailure("accessibility_pending", "not_sent"))
	_, admission, err := c.AttachFocusedReady(context.Background(), "run", 42, nil)
	if retired(c) {
		t.Fatalf("the window retired the broker mid-attempt: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || admission.Attempts != 1 || admission.LastTransientCode != "accessibility_pending" ||
		!strings.Contains(err.Error(), "accessibility tree was not ready") {
		t.Fatalf("the finished attempt's answer was lost: %+v %v", admission, err)
	}
}

// The caller's own cancellation still interrupts an attempt in flight, and the
// error says which attempt and keeps the retirement it caused (perf1109 M1).
func TestAttachmentReadinessCallerCancellationInterruptsTheAttemptAndSaysWhich(t *testing.T) {
	shortenAttachment(t, 5*time.Second, 5*time.Second)
	c := slowAttachClient(2*time.Second, nativeAttachmentFailure("window_missing", "not_sent"))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, admission, err := c.AttachFocusedReady(ctx, "run", 42, nil)
	if !errors.Is(err, context.DeadlineExceeded) || admission.Attempts != 1 || !strings.Contains(err.Error(), "attempt 1 was interrupted") {
		t.Fatalf("an interrupted attempt was not named: %+v %v", admission, err)
	}
	if !retired(c) {
		t.Fatal("an attach cut off after it was sent must retire the broker")
	}
}

// A broker that answers within neither the window nor the grace has stopped
// answering; the grace bounds the call and the broker is retired.
func TestAttachmentReadinessGraceBoundsABrokerThatStoppedAnswering(t *testing.T) {
	shortenAttachment(t, 20*time.Millisecond, 60*time.Millisecond)
	c := slowAttachClient(time.Hour, nativeAttachmentFailure("window_missing", "not_sent"))
	start := time.Now()
	_, _, err := c.AttachFocusedReady(context.Background(), "run", 42, nil)
	if elapsed := time.Since(start); elapsed > safetyTimeout {
		t.Fatalf("the call outlived its bound: %s", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "attempt 1 was interrupted") || !retired(c) {
		t.Fatalf("a silent broker was not bounded and retired: %v", err)
	}
}

func TestDeriveReadOnlyTargets(t *testing.T) {
	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "bank.read",
		Revision:      "1",
		Application:   "bank",
		Targets: map[string]workflow.Selector{
			"search": {
				Strategies: []workflow.Selector{
					{Role: "button", Name: "Search"},
					{Role: "button", Identifier: "search-btn"},
				},
				Rationale: "search button ladder",
				Stability: "semantic",
			},
			"submit": {Role: "button", Name: "Submit"},
			"status": {Role: "text_field", Name: "Status"},
			"banner": {
				Strategies: []workflow.Selector{
					{Role: "button", Name: "Close Banner"},
					{Role: "button", Identifier: "banner-close"},
				},
				Rationale: "overlay recovery",
				Stability: "semantic",
			},
		},
		Recoveries: []workflow.Recovery{{
			ID:     "dismiss_banner",
			When:   workflow.RecoveryWhen{Target: "status", Predicate: workflow.Predicate{Op: "exists"}},
			Action: workflow.RecoveryAction{Kind: "press", Target: "banner"},
			Max:    1,
		}},
		Limits: workflow.DefaultLimits(),
		Steps: []workflow.Step{
			{ID: "search1", Kind: "press", Target: "search", Effect: "read"},
			{ID: "search2", Kind: "press", Target: "search", Effect: "read"},
			{ID: "submit", Kind: "press", Target: "submit", Effect: "change"},
			{ID: "check", Kind: "extract", Target: "status", Effect: "read", Output: "status", OutputType: "string"},
		},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}

	got, err := deriveReadOnlyTargets(RunOptions{
		Program:  p,
		Assisted: true,
		ReadOnlyTargets: []Selector{
			{Role: "button", Name: "Search"}, // duplicate of program rung
			{Role: "button", Name: "Refresh"},
			{Visual: &VisualAnchor{SHA256: strings.Repeat("a", 64)}}, // visual must be excluded
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []Selector{
		{Role: "button", Name: "Search"},
		{Role: "button", Identifier: "search-btn"},
		{Role: "button", Name: "Close Banner"},
		{Role: "button", Identifier: "banner-close"},
		{Role: "button", Name: "Back"},
		{Role: "button", Name: "Dismiss"},
		{Role: "button", Name: "Refresh"},
	}
	if len(got) != len(want) {
		t.Fatalf("derived %d targets (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("target[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Without Assisted, Back and Dismiss are not added automatically.
	noAssisted, err := deriveReadOnlyTargets(RunOptions{Program: p})
	if err != nil {
		t.Fatal(err)
	}
	for _, sel := range noAssisted {
		if sel.Name == "Back" || sel.Name == "Dismiss" {
			t.Fatalf("unexpected assisted selector when Assisted=false: %+v", sel)
		}
	}
}

func TestStartRunUnattachedExceeding64ReadOnlyTargetsFailsBeforeAttach(t *testing.T) {
	c, p := attachmentClient()
	opts, _ := runFixture(t, true)
	opts.Desktop = c
	opts.Session = Session{RunID: "run", Window: Window{PID: 42}}
	for i := 0; i < 65; i++ {
		opts.ReadOnlyTargets = append(opts.ReadOnlyTargets, Selector{Role: "button", Name: fmt.Sprintf("Btn-%d", i)})
	}
	_, err := StartRun(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "64") {
		t.Fatalf("expected fail-fast 64-target limit error, got %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) != 0 {
		t.Fatalf("attach was sent despite exceeding 64-target limit: %+v", p.requests)
	}
}

// brokerFaithfulPipe models the native broker's attach allowlist, observe,
// resolve, approve, act, and pause checks over a *Client wire pipe.
type brokerFaithfulPipe struct {
	mu              sync.Mutex
	client          *Client
	observation     Observation
	readOnlyTargets []Selector
	observations    map[string]Observation
	approvals       map[string]string
	session         Session
	captures        int
	approveCalls    int
	actCalls        int
	requests        []request
}

func (p *brokerFaithfulPipe) Write(raw []byte) (int, error) {
	var r request
	if err := json.Unmarshal(raw, &r); err != nil {
		return 0, err
	}
	p.mu.Lock()
	p.requests = append(p.requests, r)
	var reply pendingResult
	switch r.Op {
	case "attach":
		var payload struct {
			PID      uint32     `json:"pid"`
			Focus    bool       `json:"focus"`
			ReadOnly []Selector `json:"read_only_targets"`
		}
		if err := json.Unmarshal(r.Payload, &payload); err != nil {
			reply = pendingResult{response: response{Error: &BrokerError{Code: "invalid_payload", Delivery: "not_sent", Message: err.Error()}}}
		} else if len(payload.ReadOnly) > 64 {
			reply = pendingResult{response: response{Error: &BrokerError{Code: "policy_limit", Delivery: "not_sent", Message: "Too many read-only target selectors"}}}
		} else {
			badVisual := false
			for _, s := range payload.ReadOnly {
				if s.Visual != nil {
					badVisual = true
					break
				}
			}
			if badVisual {
				reply = pendingResult{response: response{Error: &BrokerError{Code: "invalid_policy", Delivery: "not_sent", Message: "Visual input always requires explicit approval"}}}
			} else {
				p.readOnlyTargets = ownedSelectors(payload.ReadOnly)
				win := p.observation.Window
				win.PID = payload.PID
				p.session = Session{ID: "attached-broker", RunID: r.RunID, Epoch: 1, Window: win}
				res, _ := json.Marshal(p.session)
				reply = pendingResult{response: response{OK: true, Result: res}}
			}
		}
	case "observe":
		p.captures++
		o := ownedObservation(p.observation)
		o.ID = fmt.Sprintf("broker-obs-%d", p.captures)
		o.Epoch = p.session.Epoch
		o.Window = p.session.Window
		if p.observations == nil {
			p.observations = make(map[string]Observation)
		}
		p.observations[o.ID] = ownedObservation(o)
		res, _ := json.Marshal(o)
		reply = pendingResult{response: response{OK: true, Result: res}}
	case "resolve":
		var payload struct {
			ObservationID string   `json:"observation_id"`
			Selector      Selector `json:"selector"`
		}
		_ = json.Unmarshal(r.Payload, &payload)
		obs := p.observations[payload.ObservationID]
		if node, ok := resolveSemanticNode(obs.Nodes, payload.Selector); ok {
			res, _ := json.Marshal(struct {
				TargetID string `json:"target_id"`
				Node     Node   `json:"node"`
			}{TargetID: node.ID, Node: node})
			reply = pendingResult{response: response{OK: true, Result: res}}
		} else {
			reply = pendingResult{response: response{Error: &BrokerError{Code: "target_missing", Delivery: "not_sent", Message: "No element matches the selector"}}}
		}
	case "approve":
		var a Action
		_ = json.Unmarshal(r.Payload, &a)
		p.approveCalls++
		if p.approvals == nil {
			p.approvals = make(map[string]string)
		}
		id := fmt.Sprintf("broker-approval-%d", p.approveCalls)
		p.approvals[id] = approvalBinding(p.session, a)
		res, _ := json.Marshal(struct {
			ApprovalID string `json:"approval_id"`
			Epoch      uint64 `json:"epoch"`
			SingleUse  bool   `json:"single_use"`
		}{ApprovalID: id, Epoch: p.session.Epoch, SingleUse: true})
		reply = pendingResult{response: response{OK: true, Result: res}}
	case "act":
		var a Action
		_ = json.Unmarshal(r.Payload, &a)
		obs := p.observations[a.ObservationID]
		needsApproval := a.Effect != "read" || !matchesReadOnlyTargets(obs.Nodes, p.readOnlyTargets, a.TargetID)
		if needsApproval {
			got, ok := p.approvals[a.ApprovalID]
			delete(p.approvals, a.ApprovalID)
			if !ok || a.ApprovalID == "" || got != approvalBinding(p.session, a) {
				reply = pendingResult{response: response{Error: &BrokerError{Code: "approval_required", Delivery: "not_sent", Message: "A single-use approval for this exact action is required"}}}
				break
			}
		}
		p.actCalls++
		res, _ := json.Marshal(Receipt{ActionID: a.ActionID, Delivery: "sent"})
		reply = pendingResult{response: response{OK: true, Result: res}}
	case "pause":
		p.session.Epoch++
		res, _ := json.Marshal(struct {
			Epoch uint64 `json:"epoch"`
		}{Epoch: p.session.Epoch})
		reply = pendingResult{response: response{OK: true, Result: res}}
	default:
		reply = pendingResult{response: response{Error: &BrokerError{Code: "unsupported_op", Delivery: "not_sent", Message: r.Op}}}
	}
	p.mu.Unlock()

	p.client.mu.Lock()
	ch := p.client.pending[r.ID]
	p.client.mu.Unlock()
	ch <- reply
	return len(raw), nil
}
func (p *brokerFaithfulPipe) Close() error { return nil }

func TestStartRunUnattachedBrokerFaithfulCompletesReadEffectSteps(t *testing.T) {
	o := observationFixture(t)
	balance := "$1,250.00"
	id := "search-btn"
	o.Nodes = []Node{
		{ID: "search", Role: "button", Name: "Search", Identifier: &id, Enabled: true, Actions: []string{"press"}},
		{ID: "balance", Role: "text_field", Name: "Balance", Value: &balance, Enabled: true},
	}
	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "bank.unattached",
		Revision:      "1",
		Application:   "bank",
		Targets: map[string]workflow.Selector{
			"search": {
				Strategies: []workflow.Selector{
					{Role: "button", Name: "Search"},
					{Role: "button", Identifier: "search-btn"},
				},
				Rationale: "search ladder",
				Stability: "semantic",
			},
			"balance": {Name: "Balance"},
		},
		Limits: workflow.DefaultLimits(),
		Steps: []workflow.Step{
			{ID: "search", Kind: "press", Target: "search", Effect: "read"},
			{ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
		},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}

	pipe := &brokerFaithfulPipe{observation: o}
	done := make(chan struct{})
	close(done)
	client := &Client{in: pipe, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: done}
	pipe.client = client

	ctx := safetyContext(t)
	run, err := StartRun(ctx, RunOptions{
		Program: prog,
		Desktop: client,
		Session: Session{RunID: "run-unattached", Window: Window{PID: 42}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed || result.State.Outputs["balance"].Integer != 125000 {
		t.Fatalf("unattached broker-faithful run failed: %+v %v", result, err)
	}
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	if pipe.actCalls != 1 || pipe.approveCalls != 0 {
		t.Fatalf("unexpected broker calls: acts=%d approves=%d", pipe.actCalls, pipe.approveCalls)
	}
	if len(pipe.readOnlyTargets) != 2 {
		t.Fatalf("expected 2 derived read_only_targets from ladder, got %+v", pipe.readOnlyTargets)
	}
}
