package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type testDesktop struct {
	mu              sync.Mutex
	observation     Observation
	observations    map[string]Observation
	readOnlyTargets []Selector
	approvals       map[string]string
	approvalSeq     uint64
	acts            int
	block           bool
	entered         chan struct{}
	paused          bool
	captures        uint64
}

func approvalBinding(s Session, a Action) string {
	a = ownedAction(a)
	a.ApprovalID = ""
	raw, err := json.Marshal(struct {
		Session string `json:"session"`
		Run     string `json:"run"`
		Epoch   uint64 `json:"epoch"`
		Action  Action `json:"action"`
	}{
		Session: s.ID,
		Run:     s.RunID,
		Epoch:   s.Epoch,
		Action:  a,
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func resolveSemanticNode(nodes []Node, sel Selector) (Node, bool) {
	if sel.Visual != nil || (sel.Name == "" && sel.Identifier == "") {
		return Node{}, false
	}
	var matched Node
	count := 0
	for _, n := range nodes {
		if sel.Role != "" && n.Role != sel.Role {
			continue
		}
		if sel.Name != "" && n.Name != sel.Name {
			continue
		}
		if sel.Identifier != "" && (n.Identifier == nil || *n.Identifier != sel.Identifier) {
			continue
		}
		if sel.AncestorName != "" {
			foundAncestor := false
			parent := n.Parent
			for depth := 0; depth < 40 && parent != nil; depth++ {
				var ancestor *Node
				for i := range nodes {
					if nodes[i].ID == *parent {
						ancestor = &nodes[i]
						break
					}
				}
				if ancestor == nil {
					break
				}
				if ancestor.Name == sel.AncestorName {
					foundAncestor = true
					break
				}
				parent = ancestor.Parent
			}
			if !foundAncestor {
				continue
			}
		}
		matched = n
		count++
		if count > 1 {
			return Node{}, false
		}
	}
	if count != 1 {
		return Node{}, false
	}
	return matched, true
}

func matchesReadOnlyTargets(nodes []Node, allowlist []Selector, targetID string) bool {
	for _, sel := range allowlist {
		if node, ok := resolveSemanticNode(nodes, sel); ok && node.ID == targetID {
			return true
		}
	}
	return false
}

func (d *testDesktop) checkApprovalLocked(s Session, a Action) error {
	nodes := d.observation.Nodes
	if observed, ok := d.observations[a.ObservationID]; ok {
		nodes = observed.Nodes
	}
	semantic := false
	for _, n := range nodes {
		if n.ID == a.TargetID {
			semantic = true
			break
		}
	}
	needsApproval := !semantic || a.Effect != "read" || !matchesReadOnlyTargets(nodes, d.readOnlyTargets, a.TargetID)
	if !needsApproval {
		return nil
	}
	expected := approvalBinding(s, a)
	got, ok := d.approvals[a.ApprovalID]
	delete(d.approvals, a.ApprovalID)
	if !ok || a.ApprovalID == "" || got != expected {
		return &BrokerError{
			Code:     "approval_required",
			Delivery: "not_sent",
			Message:  "A single-use approval for this exact action is required",
		}
	}
	return nil
}

func (d *testDesktop) Observe(ctx context.Context, s Session) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	o := ownedObservation(d.observation)
	d.captures++
	o.ID = fmt.Sprintf("test-observation-%d", d.captures)
	o.Epoch = s.Epoch
	if d.observations == nil {
		d.observations = make(map[string]Observation)
	}
	d.observations[o.ID] = ownedObservation(o)
	return o, nil
}
func (d *testDesktop) Resolve(_ context.Context, _ Session, _ string, selector Selector) (Node, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.observation.Nodes {
		if n.Name == selector.Name {
			return n, nil
		}
	}
	return Node{}, &BrokerError{Code: "target_missing", Delivery: "not_sent"}
}
func (d *testDesktop) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	d.mu.Lock()
	if err := d.checkApprovalLocked(s, a); err != nil {
		d.mu.Unlock()
		return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, err
	}
	d.acts++
	block := d.block
	entered := d.entered
	d.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block {
		<-ctx.Done()
		return Receipt{}, ctx.Err()
	}
	return Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}
func (d *testDesktop) Approve(_ context.Context, s Session, a Action) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.approvals == nil {
		d.approvals = make(map[string]string)
	}
	d.approvalSeq++
	id := fmt.Sprintf("approval-%d", d.approvalSeq)
	d.approvals[id] = approvalBinding(s, a)
	return id, nil
}
func (d *testDesktop) Control(_ context.Context, s Session, op string) (Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paused = op == "pause"
	s.Epoch++
	return s, nil
}
func (d *testDesktop) Resume(_ context.Context, s Session, _ string) (Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.paused {
		return s, errors.New("not paused")
	}
	d.paused = false
	s.Epoch++
	return s, nil
}
func (d *testDesktop) HumanAct(ctx context.Context, s Session, a Action) (Receipt, error) {
	return d.Act(ctx, s, a)
}

func (d *testDesktop) Focus(_ context.Context, s Session) (Session, error) { return s, nil }

func attachReadOnlyTargets(t *testing.T, d *testDesktop, opts RunOptions) {
	t.Helper()
	readOnly, err := deriveReadOnlyTargets(opts)
	if err != nil {
		t.Fatal(err)
	}
	d.readOnlyTargets = readOnly
}

func runFixture(t *testing.T, change bool) (RunOptions, *testDesktop) {
	t.Helper()
	o := observationFixture(t)
	balance := "$1,250.00"
	o.Nodes = []Node{{ID: "search", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}}, {ID: "balance", Role: "text_field", Name: "Balance", Value: &balance, Enabled: true}}
	effect := "read"
	if change {
		effect = "change"
	}
	spec := workflow.Capability{SchemaVersion: 1, ID: "bank", Revision: "1", Application: "bank", Targets: map[string]workflow.Selector{"search": {Name: "Search"}, "balance": {Name: "Balance"}}, Limits: workflow.DefaultLimits(), Steps: []workflow.Step{{ID: "search", Kind: "press", Target: "search", Effect: effect}, {ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"}}}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	d := &testDesktop{observation: o}
	opts := RunOptions{Program: p, Desktop: d, Session: Session{ID: "session", RunID: "run", Epoch: 1, Window: o.Window}}
	attachReadOnlyTargets(t, d, opts)
	return opts, d
}

func TestRunnerCompletesWithFreshObservationAndNoModel(t *testing.T) {
	opts, d := runFixture(t, false)
	var records []Record
	opts.OnRecord = func(r Record) error { records = append(records, r); return nil }
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed || result.State.Outputs["balance"].Integer != 125000 {
		t.Fatalf("%+v %v", result, err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.acts != 1 {
		t.Fatal("unexpected input dispatch count")
	}
	post := false
	for _, r := range records {
		if r.Stage == "observe_after" {
			post = true
		}
	}
	if !post {
		t.Fatal("missing post-action capture")
	}
}

func TestPauseRemainsResponsiveDuringBlockedAction(t *testing.T) {
	opts, d := runFixture(t, false)
	d.block = true
	d.entered = make(chan struct{}, 1)
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.entered:
	case <-ctx.Done():
		t.Fatal("action did not start")
	}
	if err := run.Send(ctx, Control{Kind: "pause", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.State.Phase != workflow.Unknown {
		t.Fatal("possible input was not classified uncertain", result.State.Phase)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.paused || d.acts != 1 {
		t.Fatal("broker was not fenced")
	}
}

func TestApprovalIsRequiredAndOldEpochCannotDispatch(t *testing.T) {
	opts, d := runFixture(t, true)
	refused := make(chan Record, 1)
	opts.OnRecord = func(r Record) error {
		if r.Kind == "control_refused" {
			select {
			case refused <- r:
			default:
			}
		}
		return nil
	}
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for run.Snapshot().Phase != workflow.AwaitingApproval {
		select {
		case <-time.After(time.Millisecond):
		case <-ctx.Done():
			t.Fatal("approval not reached")
		}
	}
	s := run.Snapshot()
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: 0, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); !errors.Is(err, ErrStaleControlEpoch) {
		t.Fatalf("stale approval returned %v, want ErrStaleControlEpoch", err)
	}
	// The run records the refusal in the same step that drops the control, so
	// waiting for that record (not for time to pass) is what proves the fence
	// ran; without it the check below would also pass on a slow runner that has
	// not yet looked at the control.
	select {
	case r := <-refused:
		if r.Reason != "stale control epoch" {
			t.Fatalf("control refused for %q, want the stale-epoch fence", r.Reason)
		}
	case <-ctx.Done():
		t.Fatal("the stale-epoch approval was never refused by the epoch fence")
	}
	d.mu.Lock()
	acts := d.acts
	d.mu.Unlock()
	if acts != 0 {
		t.Fatal("stale approval dispatched")
	}
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed {
		t.Fatal("approved run failed", err, result.State)
	}
}

func TestMoneyParsingUsesIntegerMinorUnits(t *testing.T) {
	for text, want := range map[string]int64{"$1,250.00": 125000, "840.50 USD": 84050, "-1.25": -125} {
		got, err := ParseValue(text, "money", "USD")
		if err != nil || got.Integer != want {
			t.Fatalf("%s: %+v %v", text, got, err)
		}
	}
	for _, text := range []string{"1.234", "1e4", "12,34.00", "NaN", "9223372036854775807.00"} {
		if _, err := ParseValue(text, "money", "USD"); err == nil {
			t.Fatalf("accepted %s", text)
		}
	}
}

func TestAutomatedReadStepOutsideAllowlistNeverSelfApproves(t *testing.T) {
	opts, d := runFixture(t, false)
	d.readOnlyTargets = nil
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.State.Phase != workflow.Failed {
		t.Fatalf("expected failed phase when read target is not allowlisted, got %s", result.State.Phase)
	}
	d.mu.Lock()
	approvalSeq := d.approvalSeq
	acts := d.acts
	d.mu.Unlock()
	if approvalSeq != 0 || acts != 0 {
		t.Fatalf("automated read step self-approved or dispatched: approvals=%d acts=%d", approvalSeq, acts)
	}
	sawApprovalRequired := false
	for _, ev := range result.Events {
		if ev.Kind == "receipt" && ev.FailureCode == "approval_required" && ev.Delivery == "not_sent" {
			sawApprovalRequired = true
			break
		}
	}
	if !sawApprovalRequired {
		t.Fatalf("expected approval_required receipt event, got %+v", result.Events)
	}
}
