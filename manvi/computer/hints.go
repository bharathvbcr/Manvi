package computer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// maxAutoRecoveries bounds what every rule together may press in one run.
const maxAutoRecoveries = 10

// RuntimeRecoveryRule is a policy-verified read-only recovery rule graduated
// from runtime memory. Only press/click actions with effect "read" are allowed.
type RuntimeRecoveryRule struct {
	ID           string   `json:"id"`
	BlockingName string   `json:"blocking_name,omitempty"`
	BlockingRole string   `json:"blocking_role,omitempty"`
	ActionKind   string   `json:"action_kind"`
	Target       Selector `json:"target"`
	Max          int      `json:"max,omitempty"`
}

// RuntimeHints supplies optional learned runtime adaptations to StartRun.
// It may only permute compiled rungs, append native_path or visual fallbacks
// after them, wait a bounded time before the first step, or press a button that
// RunOptions.ReadOnlyAllowlist permits.
type RuntimeHints struct {
	MemoryDigest        string                         `json:"memory_digest,omitempty"`
	StartupSettleMillis int64                          `json:"startup_settle_millis,omitempty"`
	TargetOrder         map[string][]int               `json:"target_order,omitempty"`
	FallbackSelectors   map[string][]workflow.Selector `json:"fallback_selectors,omitempty"`
	AutoRecoveries      []RuntimeRecoveryRule          `json:"auto_recoveries,omitempty"`
}

func cloneRuntimeHints(h *RuntimeHints) *RuntimeHints {
	if h == nil {
		return nil
	}
	out := &RuntimeHints{
		MemoryDigest:        h.MemoryDigest,
		StartupSettleMillis: h.StartupSettleMillis,
	}
	if len(h.TargetOrder) > 0 {
		out.TargetOrder = make(map[string][]int, len(h.TargetOrder))
		for k, v := range h.TargetOrder {
			out.TargetOrder[k] = append([]int(nil), v...)
		}
	}
	if len(h.FallbackSelectors) > 0 {
		out.FallbackSelectors = make(map[string][]workflow.Selector, len(h.FallbackSelectors))
		for k, list := range h.FallbackSelectors {
			cp := make([]workflow.Selector, len(list))
			for i, s := range list {
				cp[i] = s.Clone()
			}
			out.FallbackSelectors[k] = cp
		}
	}
	if len(h.AutoRecoveries) > 0 {
		out.AutoRecoveries = make([]RuntimeRecoveryRule, len(h.AutoRecoveries))
		for i, rule := range h.AutoRecoveries {
			rule.Target = ownedSelector(rule.Target)
			out.AutoRecoveries[i] = rule
		}
	}
	return out
}

// orderedLadder permutes compiled rungs according to hints.TargetOrder[targetName]
// and optionally appends policy-verified native_path or visual fallbacks from
// hints.FallbackSelectors[targetName]. It never drops a compiled rung. The second
// result is each rung's compiled index, or len(compiled)+n for fallback n.
func orderedLadder(targetName string, target workflow.Selector, step workflow.Step, hints *RuntimeHints) ([]workflow.Selector, []int) {
	compiled := target.Ladder()
	if hints == nil || targetName == "" {
		order := make([]int, len(compiled))
		for i := range compiled {
			order[i] = i
		}
		return compiled, order
	}
	seen := make([]bool, len(compiled))
	rungs := make([]workflow.Selector, 0, len(compiled))
	order := make([]int, 0, len(compiled))
	for _, idx := range hints.TargetOrder[targetName] {
		if idx < 0 || idx >= len(compiled) || seen[idx] {
			continue
		}
		seen[idx] = true
		rungs = append(rungs, compiled[idx])
		order = append(order, idx)
	}
	for i, rung := range compiled {
		if !seen[i] {
			rungs = append(rungs, rung)
			order = append(order, i)
		}
	}
	for j, fb := range hints.FallbackSelectors[targetName] {
		if fb.ValidateFallback(step) != nil {
			continue
		}
		rungs = append(rungs, fb.Clone())
		order = append(order, len(compiled)+j)
	}
	return rungs, order
}

// fallback returns a copy of target's n-th learned rung, or nil if there is none.
func (h *RuntimeHints) fallback(target string, n int) *workflow.Selector {
	if h == nil {
		return nil
	}
	learned := h.FallbackSelectors[target]
	if n < 0 || n >= len(learned) {
		return nil
	}
	s := learned[n].Clone()
	return &s
}

type autoRecoveryTracker struct {
	mu     sync.Mutex
	counts map[string]int
	seq    int
}

func (t *autoRecoveryTracker) tryAcquire(rule RuntimeRecoveryRule) (int, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts == nil {
		t.counts = map[string]int{}
	}
	maxUses := rule.Max
	if maxUses <= 0 {
		maxUses = 2
	}
	if maxUses > 5 {
		maxUses = 5
	}
	if t.counts[rule.ID] >= maxUses || t.seq >= maxAutoRecoveries {
		return 0, 0, false
	}
	t.counts[rule.ID]++
	t.seq++
	return t.counts[rule.ID], t.seq, true
}

// runtimePress is what one launched command did to the desktop through a runtime
// auto-recovery. The command is an "observe" to the reducer, so the run loop
// learns of the input from here, even if the work never returns its result.
type runtimePress struct {
	mu       sync.Mutex
	closed   bool
	inFlight bool // an input was handed to the desktop and its delivery is not known
	sent     bool
	receipts []Receipt
}

// begin is called just before the input is dispatched. It is false once the run
// loop stopped waiting for the work: nothing may be pressed after that.
func (p *runtimePress) begin() bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.inFlight = true
	return true
}

// finish takes what became of the input: "sent", "not_sent" or, for anything
// that is not certain, "unknown".
func (p *runtimePress) finish(delivery string, receipt Receipt) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inFlight = delivery == "unknown"
	p.sent = p.sent || delivery == "sent"
	if delivery != "not_sent" {
		p.receipts = append(p.receipts, ownedReceipt(receipt))
	}
}

// interrupt closes p to further input and reports whether one is unresolved.
func (p *runtimePress) interrupt() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return p.inFlight
}

// state reports whether the desktop may have received an input, and whether
// that input's delivery is still unknown.
func (p *runtimePress) state() (touched, unresolved bool) {
	if p == nil {
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent || p.inFlight, p.inFlight
}

// takeReceipts returns the receipts not taken before.
func (p *runtimePress) takeReceipts() []Receipt {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.receipts
	p.receipts = nil
	return out
}

// boundedStartupSettle computes the startup settle wait from RuntimeHints,
// strictly bounded by Limits.ActiveSeconds and never widening capability limits.
func boundedStartupSettle(hints *RuntimeHints, limits workflow.Limits) time.Duration {
	if hints == nil || hints.StartupSettleMillis <= 0 {
		return 0
	}
	maxMillis := int64(5000)
	if limits.ActiveSeconds > 0 {
		quarter := int64(limits.ActiveSeconds) * 1000 / 4
		if quarter < maxMillis {
			maxMillis = quarter
		}
	}
	if maxMillis <= 0 {
		return 0
	}
	ms := hints.StartupSettleMillis
	if ms > maxMillis {
		ms = maxMillis
	}
	return time.Duration(ms) * time.Millisecond
}

// tryRuntimeAutoRecovery presses one button that a hint names, if the step's
// target is missing and the button is one the host lets a model press. A press
// that is refused before dispatch changes nothing: the step goes on as if the rule
// had not been there.
func tryRuntimeAutoRecovery(ctx context.Context, opts RunOptions, session Session, raw Observation, command workflow.Command) (bool, error) {
	if opts.Hints == nil || opts.autoTracker == nil || !opts.Mode.AllowsInput() {
		return false, nil
	}
	for _, rule := range opts.Hints.AutoRecoveries {
		if rule.ID == "" || (rule.ActionKind != "press" && rule.ActionKind != "click") || modeRefusesKind(opts.Mode, session, rule.ActionKind) != nil || !rule.blocked(raw) {
			continue
		}
		node, err := opts.Desktop.Resolve(ctx, session, raw.ID, rule.Target)
		if err != nil || !node.Enabled {
			continue
		}
		if _, err := recoverySelector(raw, node.ID, opts.ReadOnlyAllowlist); err != nil {
			continue
		}
		count, seq, ok := opts.autoTracker.tryAcquire(rule)
		if !ok {
			continue
		}
		a := Action{
			ActionID:      fmt.Sprintf("%s:runtime_recovery:%s:%d", session.RunID, rule.ID, seq),
			ObservationID: raw.ID,
			TargetID:      node.ID,
			Kind:          rule.ActionKind,
			Effect:        "read",
			RecoveryScope: fmt.Sprintf("runtime:%s:%d", rule.ID, count),
			Sensitive:     opts.Privacy.protects(node),
		}
		rec := Record{
			Kind: "action_started", Stage: "runtime_recovery", StepKind: rule.ActionKind, ActionID: a.ActionID,
			Actor: "recovery", Epoch: session.Epoch, RecoveryID: rule.ID, Target: command.Step.Target,
		}
		if err := opts.OnRecord(rec); err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !opts.press.begin() {
			return false, context.Canceled
		}
		receipt, actErr := opts.Desktop.Act(ctx, session, a)
		receipt = opts.Privacy.SanitizeReceipt(receipt, &node)
		delivery := pressDelivery(receipt, actErr)
		if receipt.Delivery == "" {
			// An error comes with no receipt of its own.
			receipt.ActionID, receipt.Delivery = a.ActionID, delivery
		}
		opts.press.finish(delivery, receipt)
		if delivery == "unknown" && actErr == nil {
			actErr = &BrokerError{Code: "delivery_unknown", Delivery: "unknown", Message: fmt.Sprintf("recovery press answered %q", receipt.Delivery)}
		}
		rec.Kind, rec.Receipt = "receipt", &receipt
		if actErr != nil {
			rec.Reason = actErr.Error()
		}
		if err := opts.OnRecord(rec); err != nil {
			return false, errors.Join(actErr, err)
		}
		switch delivery {
		case "sent":
			return true, nil
		case "not_sent":
			// Nothing was pressed. Another rule may still fit.
		default:
			return false, errors.Join(actErr, fmt.Errorf("outcome of learned recovery %s is unknown", rule.ID))
		}
	}
	return false, nil
}

// pressDelivery is "sent" or "not_sent" only if the desktop's answer leaves no
// doubt of it, and "unknown" otherwise.
func pressDelivery(receipt Receipt, err error) string {
	if err == nil {
		if receipt.Delivery == "sent" || receipt.Delivery == "not_sent" {
			return receipt.Delivery
		}
		return "unknown"
	}
	var refused *BrokerError
	if errors.As(err, &refused) && refused.Delivery == "not_sent" && receipt.Delivery != "sent" && receipt.Delivery != "unknown" {
		return "not_sent"
	}
	return "unknown"
}

// blocked reports whether o shows what the rule is about.
func (rule RuntimeRecoveryRule) blocked(o Observation) bool {
	if rule.BlockingName == "" && rule.BlockingRole == "" {
		return true
	}
	for _, n := range o.Nodes {
		if (rule.BlockingName == "" || n.Name == rule.BlockingName) && (rule.BlockingRole == "" || n.Role == rule.BlockingRole) {
			return true
		}
	}
	return false
}
