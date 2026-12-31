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
			rule.Target = ownedSelectors([]Selector{rule.Target})[0]
			out.AutoRecoveries[i] = rule
		}
	}
	return out
}

// hintedLadder is the order in which a command tries the rungs of its target.
// order names each by its place in the compiled ladder; a fallback comes after
// all of those.
type hintedLadder struct {
	target   string
	rungs    []workflow.Selector
	order    []int
	compiled int
}

// apply returns command with the ladder its hints ask for. No compiled rung is
// dropped.
func (h *RuntimeHints) apply(command workflow.Command) (workflow.Command, hintedLadder) {
	name, compiled := command.Step.Target, command.Selector.Ladder()
	out := hintedLadder{target: name, compiled: len(compiled)}
	seen := make([]bool, len(compiled))
	add := func(i int) {
		if i >= 0 && i < len(compiled) && !seen[i] {
			seen[i] = true
			out.rungs, out.order = append(out.rungs, compiled[i]), append(out.order, i)
		}
	}
	if h != nil && name != "" {
		for _, i := range h.TargetOrder[name] {
			add(i)
		}
	}
	for i := range compiled {
		add(i)
	}
	if h == nil || name == "" {
		return command, out
	}
	for j, rung := range h.FallbackSelectors[name] {
		if rung.ValidateFallback(command.Step) == nil {
			out.rungs, out.order = append(out.rungs, rung.Clone()), append(out.order, len(compiled)+j)
		}
	}
	command.Selector = workflow.Selector{Strategies: out.rungs}
	return command, out
}

// index is the compiled place of the rung tried at position i.
func (l hintedLadder) index(i int) int {
	if i < len(l.order) {
		return l.order[i]
	}
	return i
}

// stamp says in o which rung matched, as the reducer counts them.
func (l hintedLadder) stamp(o *workflow.Observation, i int) {
	o.StrategyIndex = l.index(i)
	if o.StrategyIndex >= l.compiled && i < len(l.rungs) {
		rung := l.rungs[i].Clone()
		o.Fallback = &rung
	}
}

func (l hintedLadder) note(r *workResult) { r.target, r.ladderOrder = l.target, l.order }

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
// target is missing and the button is one the host lets a model press.
func tryRuntimeAutoRecovery(ctx context.Context, opts RunOptions, session Session, raw Observation, command workflow.Command) (bool, error) {
	if opts.Hints == nil || opts.autoTracker == nil || !opts.Mode.AllowsInput() {
		return false, nil
	}
	for _, rule := range opts.Hints.AutoRecoveries {
		if rule.ID == "" || (rule.ActionKind != "press" && rule.ActionKind != "click") || !opts.Mode.AllowsActionKind(rule.ActionKind) || !rule.blocked(raw) {
			continue
		}
		node, err := opts.Desktop.Resolve(ctx, session, raw.ID, rule.Target)
		if err != nil {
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
			Sensitive:     opts.Privacy.hidesNode(&node),
		}
		rec := Record{
			Kind: "action_started", Stage: "runtime_recovery", StepKind: rule.ActionKind, ActionID: a.ActionID,
			Actor: "recovery", Epoch: session.Epoch, RecoveryID: rule.ID, Target: command.Step.Target,
		}
		if err := opts.OnRecord(rec); err != nil {
			return false, err
		}
		receipt, actErr := opts.Desktop.Act(ctx, session, a)
		receipt = opts.Privacy.SanitizeReceipt(receipt, &node)
		rec.Kind, rec.Receipt = "receipt", &receipt
		if actErr != nil {
			rec.Reason = actErr.Error()
		}
		if err := opts.OnRecord(rec); err != nil {
			return false, err
		}
		var refused *BrokerError
		if errors.As(actErr, &refused) && refused.Delivery == "not_sent" && receipt.Delivery != "sent" && receipt.Delivery != "unknown" {
			// Nothing was pressed: the step goes on as if there were no rule.
			return false, nil
		}
		return receipt.Delivery == "sent", actErr
	}
	return false, nil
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
